const WebSocket = require('ws');
const { hash, snapshot } = require('./history');

const origin = 'http://127.0.0.1:8080';
const runtime = 'codebuddy-desktop';
const delay = ms => new Promise(resolve => setTimeout(resolve, ms));

function serverOrigin(value) {
  let url;
  try { url = new URL(typeof value === 'string' ? value.trim() : ''); } catch {}
  const local = url && ['localhost', '127.0.0.1', '[::1]'].includes(url.hostname);
  if (!url || url.username || url.password || url.pathname !== '/' || url.search || url.hash ||
      (url.protocol !== 'https:' && !(url.protocol === 'http:' && local))) {
    throw new Error('请输入 HTTPS 服务地址，例如 https://runweft.example.com。HTTP 仅用于本机测试。');
  }
  return url.origin;
}

function serverKey(address, key) {
  return address === origin ? key : `server:${address}:${key}`;
}

function serverSocket(address) {
  const url = new URL('/api/v2/connector/ws', address);
  url.protocol = url.protocol === 'https:' ? 'wss:' : 'ws:';
  return url.href;
}

function runtimeState(data) {
  const lastRequest = data.requests.at(-1);
  // A fast turn can start and finish between polls. Its final idle state
  // must still differ from the previous turn's idle state on the server.
  return { status: data.waiting ? 'waiting_approval' : data.busy ? 'running' : 'idle',
    selections: data.modelId ? { model: data.modelId } : {},
    metadata: { nativeRequestId: lastRequest?.id || null } };
}
async function post(address, route, data, authorization, signal) {
  const response = await fetch(address + '/api/v2' + route, {
    method: 'POST', redirect: 'error', signal: signal
      ? AbortSignal.any([signal, AbortSignal.timeout(8000)]) : AbortSignal.timeout(8000),
    headers: { 'Content-Type': 'application/json', ...(authorization && { Authorization: authorization }) },
    body: JSON.stringify(data)
  });
  if (!response.ok) {
    throw Object.assign(new Error(route + ' HTTP ' + response.status), { route, status: response.status });
  }
  return response.json();
}

class Bridge {
  constructor(config, binding, host) {
    this.config = config;
    this.address = serverOrigin(config.serverUrl ?? origin);
    this.binding = binding;
    this.host = host;
    this.sid = 'sess_cbdesktop_' + hash(config.connectorId + ':' + binding.id).slice(0, 24);
    this.abort = new AbortController();
    this.seen = new Map();
    this.journalKey = 'turn:' + this.sid;
  }
  stop() {
    this.abort.abort();
    this.ws?.terminate();
  }
  async run() {
    while (!this.abort.signal.aborted) {
      try { await this.connect(); }
      catch (err) {
        if (this.abort.signal.aborted) return;
        this.host.log?.(err.message);
        if (err.route === '/connector/auth' && err.status === 401) {
          this.host.credentialRejected?.();
          return;
        }
      }
      if (!this.abort.signal.aborted) await delay(2500);
    }
  }
  async connect() {
    const { connectorId, connectorToken } = this.config;
    const signal = this.abort.signal;
    const auth = await post(this.address, '/connector/auth', {}, 'Connector ' + connectorId + ':' + connectorToken, signal);
    const bearer = 'Bearer ' + auth.accessToken;
    const ws = new WebSocket(serverSocket(this.address), {
      headers: { Authorization: bearer }, handshakeTimeout: 6000, maxPayload: 1024 * 1024
    });
    this.ws = ws;
    ws.on('error', err => { if (this.host.log) this.host.log(err.message); });
    try {
      await new Promise((resolve, reject) => {
        ws.once('open', resolve);
        ws.once('error', reject);
        ws.once('close', () => reject(new Error('设备连接关闭')));
        ws.on('message', raw => this.reply(ws, raw));
      });
      const ingest = async notifications => {
        const result = await post(this.address, '/connector/ingest', { notifications }, bearer, signal);
        if (result.accepted !== notifications.length) throw new Error('同步失败 ' + (result.rejected?.[0]?.code || ''));
      };
      await ingest([{ method: 'session.meta.upsert', params: {
        sessionId: this.sid, externalSessionId: this.binding.id, runtime, runtimeId: runtime,
        title: 'CodeBuddy 桌面 · ' + this.binding.id.slice(-8),
        cwd: this.binding.cwd || '/CodeBuddy Desktop'
      } }]);
      this.seen.clear();
      this.publishedState = undefined;
      this.failures = 0;
      while (!signal.aborted && ws.readyState === WebSocket.OPEN) {
        try { await this.sync(ingest); this.failures = 0; }
        catch (err) {
          // 历史文件暂时缺失或 IDE 正在写入时，连接保持，下一轮重试。
          if ((this.failures = (this.failures || 0) + 1) === 1 && this.host.log) this.host.log('同步重试：' + err.message);
          if (this.failures >= 10) throw err;
        }
        await delay(1200);
      }
    } finally { ws.terminate(); }
  }
  async sync(ingest) {
    const data = await snapshot(this.binding.dir, this.sid);
    const { items, requests } = data;
    const turn = this.host.get(this.journalKey);
    const arrive = turn && !turn.arrived && items.find(i =>
      i.role === 'user' && i.orderSeq > turn.after && i.contentHash === turn.hash);
    if (arrive) {
      arrive.source.clientMessageId = turn.client;
      await this.host.save(this.journalKey, { ...turn, arrived: true });
    }
    const user = arrive || (turn && items.find(i =>
      i.role === 'user' && i.contentHash === turn.hash && (i.source?.clientMessageId === turn.client ||
        (turn.arrived && i.orderSeq > turn.after))));
    const changed = items.filter(i => this.seen.get(i.id) !== i.revision);
    for (let n = 0; n < changed.length; n += 30) {
      const batch = changed.slice(n, n + 30);
      await ingest(batch.map(item => ({ method: 'timeline.itemUpsert', params: { sessionId: this.sid, item } })));
      for (const item of batch) this.seen.set(item.id, item.revision);
    }
    if (turn && !turn.done && user) {
      const req = requests.find(r => (r.messages || []).includes(user.id));
      const outcome = { complete: 'completed', completed: 'completed', cancelled: 'cancelled', canceled: 'cancelled',
        interrupted: 'interrupted', failed: 'failed' }[req?.state] ||
        (req && !data.busy && !data.waiting ? 'completed' : null);
      if (outcome) {
        await ingest([{ method: 'session.turnEnded', params: { sessionId: this.sid, turnId: turn.client, outcome } }]);
        await this.host.save(this.journalKey, { ...turn, done: true });
      }
    }
    const state = runtimeState(data);
    const signature = JSON.stringify(state);
    if (signature !== this.publishedState) {
      await ingest([{ method: 'session.state.updated', params: { sessionId: this.sid, state } }]);
      this.publishedState = signature;
    }
  }
  async reply(ws, raw) {
    let req;
    try { req = JSON.parse(raw); } catch { return; }
    if (req.type !== 'request' || !req.id) return;
    let frame;
    try { frame = { ok: true, result: await this.handle(req.method, req.params || {}) }; }
    catch (err) { frame = { ok: false, error: { code: 'desktop_bridge_error', message: err.message } }; }
    if (ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: 'response', id: req.id, ...frame }));
  }
  async handle(method, p) {
    if (method === 'connector.deviceSettings.apply') return { applied: true };
    if (method === 'runtime.discover') return { runtimeTypes: [] };
    const externalMatches = p.externalSessionId === this.binding.id ||
      (method === 'runtime.modelCatalog' && p.externalSessionId === undefined);
    if (p.sessionId !== this.sid || !externalMatches || this.abort.signal.aborted)
      throw new Error('只可操作本窗口绑定的会话');
    if (method === 'session.capabilities') {
      const modelSupport = await this.host.supportsModels?.();
      const ids = modelSupport ? ['session.send_message', 'catalog.model'] : ['session.send_message'];
      return { capabilitySet: { revision: modelSupport ? 2 : 1, capabilities: ids.map(capabilityId => ({
        capabilityId, version: '1', scope: 'runtime', supported: true, available: true, allowed: true
      })) } };
    }
    if (method === 'runtime.modelCatalog') {
      const models = await this.host.models(this.binding.id);
      return { catalog: { runtime, runtimeId: runtime, revision: 1, models: models.map(model => ({
        id: model.id, selectionId: model.id, displayName: model.name, default: model.isDefault,
        reasoningItems: [], metadata: { enabled: model.enabled }
      })) } };
    }
    if (method === 'session.selections.update') {
      const model = p.selections?.model;
      if (typeof model !== 'string' || !model || Object.keys(p.selections).length !== 1)
        throw new Error('仅支持选择 CodeBuddy 模型');
      if (this.dispatching) throw new Error('请等待当前操作结束');
      this.dispatching = true;
      try {
        const data = await snapshot(this.binding.dir, this.sid);
        const turn = this.host.get(this.journalKey);
        if (data.busy || data.waiting || (turn && !turn.done)) throw new Error('请等待这一轮回复完成后再切换模型');
        const selection = await this.host.selectModel(this.binding.id, model);
        if (selection.modelId !== model) throw new Error('CodeBuddy 未确认模型切换');
        return { ok: true, state: runtimeState({ ...data, modelId: selection.modelId }) };
      } finally { this.dispatching = false; }
    }
    if (method === 'session.state') {
      const data = await snapshot(this.binding.dir, this.sid);
      return { state: runtimeState(data) };
    }
    if (method !== 'session.send_message') throw new Error('桌面桥接不支持该操作');
    if (!p.clientMessageId || typeof p.content !== 'string' || !p.content.trim()) throw new Error('仅支持文字消息');
    if (p.attachments?.length) throw new Error('桌面续聊暂不支持附件：请把图片或文件放入项目目录，让助手直接读取');
    if (this.dispatching) throw new Error('上一条消息正在派发');
    this.dispatching = true;
    try {
      const prior = this.host.get(this.journalKey);
      if (prior?.client === p.clientMessageId) {
        if (prior.hash !== hash(p.content)) throw new Error('已有派发记录，请检查桌面会话');
        if (prior.done || prior.arrived) return { ok: true };
        // 已尝试派发但桌面始终没有出现这条消息：核对后重发，桥接与桌面的
        // file lock 保证同一时刻只有一个窗口写入。
        if (prior.sent && Date.now() - prior.at < 15000) throw new Error('消息正在派发，请稍候');
      }
      const waiting = prior && !prior.done && !prior.arrived && prior.client !== p.clientMessageId;
      if (waiting) throw new Error('请等待上一轮桌面对话完成');
      const data = await snapshot(this.binding.dir, this.sid);
      if (data.busy || data.waiting || (!this.binding.explicit && await this.host.active() !== this.binding.id))
        throw new Error('请在桌面打开绑定的对话并等待空闲');
      if (this.abort.signal.aborted) throw new Error('共享已停止');
      const journal = { client: p.clientMessageId, hash: hash(p.content),
        after: data.items.filter(i => i.role === 'user').at(-1)?.orderSeq || 0, done: false, arrived: false, sent: false, at: Date.now() };
      await this.host.save(this.journalKey, journal);
      let result;
      try {
        await this.host.save(this.journalKey, { ...journal, sent: true, at: Date.now() });
        result = await this.host.send(this.binding.id, p.content);
      } catch (err) {
        // 发送结果未知：保留 journal，重试同一消息时先观察是否已到达桌面。
        await this.host.save(this.journalKey, journal);
        throw new Error('桌面未确认发送（' + err.message + '）。稍后重试同一条消息会先核对是否已到达');
      }
      if (result?.error === 'conversation_not_found') {
        await this.host.save(this.journalKey, prior);
        throw new Error('这个 IDE 窗口无法打开所选对话，请从对话所属工作目录连接');
      }
      if (result?.id !== this.binding.id) throw new Error('桌面未确认目标会话，请核对桌面记录');
      return { ok: true };
    } finally { this.dispatching = false; }
  }
}
module.exports = { origin, serverOrigin, serverKey, serverSocket, post, Bridge, delay };
