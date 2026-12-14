const fs = require('node:fs/promises');
const path = require('node:path');
const { createHash } = require('node:crypto');

const nativeId = /^[0-9a-f]{32}$/i;
const idToken = /^[\w.:-]{1,96}$/;
const hash = text => createHash('sha256').update(text).digest('hex');
const read = async file => JSON.parse(await fs.readFile(file, 'utf8'));
// IDE 写文件不是原子的：半截 JSON 或暂时缺失时跳过本轮，下一轮再读。
const soft = async (file, fallback) => read(file).catch(err => {
  if (err.code === 'ENOENT' || err instanceof SyntaxError) return fallback;
  throw err;
});
const blocksOf = row => {
  try {
    const raw = row.role === 'user'
      ? JSON.parse(row.extra || '{}').sourceContentBlocks
      : typeof row.message === 'string' ? JSON.parse(row.message || '{}').content : row?.message?.content;
    return Array.isArray(raw) ? raw : [];
  } catch { return []; }
};
const textOf = block => typeof block?.text === 'string' ? block.text : '';
const visible = block => block?.type === 'text' && !block._meta?.displayAsContext;

async function directories(root) {
  return (await fs.readdir(root, { withFileTypes: true }))
    .filter(entry => entry.isDirectory()).map(entry => path.join(root, entry.name));
}

// The desktop index is namespaced by account, product, and workspace.
async function locate(root, id) {
  if (!nativeId.test(id)) throw new Error('请先打开一段已有的 CodeBuddy 原生对话。');
  const matches = [];
  for (const account of await directories(root)) {
    let profiles;
    try { profiles = await directories(path.join(account, 'CodeBuddyIDE')); }
    catch (err) { if (err.code === 'ENOENT') continue; throw err; }
    for (const profile of profiles) {
      let workspaces;
      try { workspaces = await directories(path.join(profile, 'history')); }
      catch (err) { if (err.code === 'ENOENT') continue; throw err; }
      for (const workspace of workspaces) {
        const dir = path.join(workspace, id);
        try { await fs.access(path.join(dir, 'index.json')); matches.push(dir); }
        catch (err) { if (err.code !== 'ENOENT') throw err; }
      }
    }
  }
  if (matches.length !== 1) {
    throw new Error(matches.length > 1
      ? '无法唯一定位这段对话：它在 ' + matches.length + ' 处出现本机记录，请在对话所属工作目录的窗口连接。'
      : '无法唯一定位当前对话的本机记录。请先在桌面完成一轮对话。');
  }
  return matches[0];
}

function visibleText(row) {
  return blocksOf(row).filter(visible).map(textOf).join('\n');
}

// 工具块没有公开 schema，按字段探测：具名且带结构化参数的非文本块视为工具调用。
const knownTool = /^(tool_use|tool_call|tool_use_result|tool_result|tool-use|tool-result)$/i;
function isTool(block) {
  if (!block || typeof block !== 'object') return false;
  if (knownTool.test(block.type || '')) return true;
  return typeof block.name === 'string' && block.input && typeof block.input === 'object'
    && block.type !== 'reasoning' && block.type !== 'text';
}
function toolKind(name, input) {
  const n = String(name || '').toLowerCase();
  if (/shell|bash|terminal|exec|command|run/.test(n)) return 'command';
  if (/edit|write|create|apply|patch|replace|insert|delete_file/.test(n)) return 'file_change';
  return 'tool';
}
function toolContent(block) {
  const name = block.name ?? block.toolName ?? block.tool ?? block.type;
  const input = block.input ?? block.arguments ?? block.parameters ?? {};
  const content = { kind: toolKind(name, input), toolName: name, input };
  const output = block.output ?? block.result ?? (Array.isArray(block.content) ? null : block.content);
  if (output !== undefined && output !== null) {
    content.output = typeof output === 'string' ? output : JSON.stringify(output);
  }
  if (content.kind === 'command' && typeof input?.command === 'string') content.command = input.command;
  if (content.kind === 'file_change') {
    const changes = Array.isArray(block.changes) ? block.changes
      : Array.isArray(input?.changes) ? input.changes
        : typeof input?.file_path === 'string' || typeof input?.path === 'string'
          ? [{ path: input.file_path || input.path }] : null;
    if (changes) content.changes = changes.map(change => ({
      path: String(change?.path || change?.filePath || ''), kind: change?.kind || 'update',
      diff: typeof change?.diff === 'string' ? change.diff : undefined
    }));
  }
  return content;
}
const statusOf = block => ({
  pending: 'pending', running: 'running', in_progress: 'running',
  completed: 'done', done: 'done', failed: 'failed', error: 'failed', cancelled: 'cancelled'
}[block.status] || 'done');

async function snapshot(dir, sessionId) {
  const index = await soft(path.join(dir, 'index.json'), null);
  let incomplete = !Array.isArray(index?.messages);
  const requests = Array.isArray(index?.requests) ? index.requests.filter(r => r && typeof r === 'object') : [];
  const completed = new Set(requests.filter(r => ['complete', 'completed'].includes(r.state)).flatMap(r => r.messages || []));
  const items = [];
  let position = 0;
  for (const entry of incomplete ? [] : index.messages) {
    position += 1;
    if (!nativeId.test(entry?.id || '') || !['user', 'assistant'].includes(entry.role)) continue;
    const settled = entry.isComplete || completed.has(entry.id);
    if (!settled && entry.role !== 'assistant') { incomplete = true; continue; }
    const file = path.join(dir, 'messages', entry.id + '.json');
    const row = await soft(file, null);
    if (!row || row.id !== entry.id || row.role !== entry.role) {
      if (entry.role === 'user') incomplete = true;
      continue;
    }
    let mtime = Date.now();
    try { mtime = Math.floor((await fs.stat(file)).mtimeMs); } catch {}
    const revision = Math.max(1, mtime);
    const base = Math.min(position * 1000, 2147483000);
    const status = settled ? 'done' : 'running';
    const push = (slot, item) => items.push({ sessionId, status, revision, ...item, orderSeq: Math.min(base + slot, 2147483647) });
    const blocks = blocksOf(row);
    const text = blocks.filter(visible).map(textOf).join('\n');
    if (row.role === 'user' && text) {
      push(1, { id: entry.id, type: 'message', role: 'user', contentHash: hash(text),
        content: { text }, source: { runtime: 'codebuddy-desktop', itemId: entry.id } });
    }
    if (row.role === 'assistant') {
      if (text) push(1, { id: entry.id, type: 'message', role: 'assistant', contentHash: hash(text),
        content: { text }, source: { runtime: 'codebuddy-desktop', itemId: entry.id } });
      let reasoning = 0, tools = 0;
      for (const block of blocks) {
        if (block?.type === 'reasoning' && textOf(block)) {
          reasoning += 1;
          const body = textOf(block);
          push(2 + Math.min(reasoning, 400), { id: entry.id + '-reasoning-' + reasoning, type: 'system',
            contentHash: hash(body), status: 'done',
            content: { kind: 'reasoning', text: body }, source: { runtime: 'codebuddy-desktop', itemId: entry.id + ':reasoning:' + reasoning } });
        } else if (isTool(block)) {
          tools += 1;
          const native = String(block.id ?? block.tool_use_id ?? block.toolCallId ?? '');
          const key = idToken.test(native) ? 'cb-tool-' + native : entry.id + '-tool-' + tools;
          const content = toolContent(block);
          push(420 + Math.min(tools, 500), { id: key, type: 'tool', role: 'tool', status: statusOf(block),
            contentHash: hash(JSON.stringify(content)), content,
            source: { runtime: 'codebuddy-desktop', itemId: key } });
        }
      }
    }
  }
  const overview = await soft(path.join(dir, '..', 'index.json'), {});
  const conversation = (overview.conversations || []).find(row => row.id === path.basename(dir));
  const states = requests.map(r => r.state);
  const finished = ['complete', 'completed', 'failed', 'cancelled', 'canceled', 'interrupted'];
  return { items, requests, incomplete, messageCount: index?.messages?.length || 0, modelId: conversation?.selectedModelId ||
    conversation?.modelMap?.[conversation.chatMode || conversation.type],
  busy: states.some(state => !finished.includes(state)),
  waiting: states.some(state => ['waiting', 'waiting_approval', 'pending_user_input'].includes(state)) };
}

module.exports = { locate, snapshot, hash, visibleText, toolContent, isTool };
