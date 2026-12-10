const vscode = require('vscode');
const path = require('node:path');
const fs = require('node:fs/promises');
const { locate, snapshot } = require('./history');
const { Bridge, post, origin, serverOrigin, serverKey, delay, samePath } = require('./bridge');

const active = () => vscode.commands.executeCommand('genie.chat.getActiveConversationId');
const modelsCommand = 'runweft.codebuddy.nativeModels';
const selectCommand = 'runweft.codebuddy.nativeSelectModel';
const commandPrefix = 'tencentcloud.codingcopilot.';
const startChat = commandPrefix + 'chat.startNewChat';
const getContext = commandPrefix + 'getContext';
const busyCommand = commandPrefix + 'isAgentBusy';
const historyRoot = () => path.join(process.env.LOCALAPPDATA, 'CodeBuddyExtension', 'Data');

async function localWorkspace() {
  const folders = vscode.workspace.workspaceFolders || [];
  if (!vscode.workspace.isTrusted || folders.length !== 1 || folders[0].uri.scheme !== 'file')
    throw new Error('请打开一个受信任的本机项目文件夹');
  return fs.realpath(folders[0].uri.fsPath);
}

async function newConversation(signal) {
  const context = await vscode.commands.executeCommand(getContext, { ensureConversation: true });
  if (!context?.authenticated || !/^[a-f0-9]{32}$/i.test(context.conversationId || ''))
    throw new Error('请先在 CodeBuddy 桌面登录并打开聊天面板');
  const before = context.conversationId;
  if ((await vscode.commands.executeCommand(busyCommand, before))?.busy !== false)
    throw new Error('请等待 CodeBuddy 当前对话空闲');
  if (signal.aborted) throw new Error('共享已停止');
  await vscode.commands.executeCommand(startChat);
  const deadline = Date.now() + 8000;
  while (!signal.aborted && Date.now() < deadline) {
    const id = await active();
    if (id !== before && /^[a-f0-9]{32}$/i.test(id || '')) {
      const current = await vscode.commands.executeCommand(getContext);
      const dir = await locate(historyRoot(), id).catch(() => undefined);
      if (dir && current?.conversationId === id) {
        const data = await snapshot(dir, 'preview');
        if (data.messageCount || data.requests.length)
          throw new Error('检测到桌面对话已切换，请检查后重试');
        return { id, dir };
      }
    }
    await delay(200);
  }
  throw new Error('未收到 CodeBuddy 的新对话确认，请检查桌面窗口');
}
let bridge;
let pairing;
function stop() {
  pairing?.abort();
  pairing = undefined;
  bridge?.stop();
  bridge = undefined;
}

function activate(context) {
  const output = vscode.window.createOutputChannel('RunWeft');
  const state = context.workspaceState;
  const address = () => serverOrigin(vscode.workspace.getConfiguration('runweft').inspect('serverUrl')?.globalValue ?? origin);
  const read = (server, key) => state.get(serverKey(server, key));
  const write = (server, key, value) => state.update(serverKey(server, key), value);
  const tokenKey = (server, device) => serverKey(server, device);
  const host = {
    active, newConversation, log: message => output.appendLine(message),
    async workspace(approved) {
      const current = await localWorkspace();
      if (!samePath(current, approved)) throw new Error('当前窗口的工作区未经授权，请在 CodeBuddy 重新启用');
      return current;
    },
    credentialRejected() {
      const repair = '重新配对原设备';
      void vscode.window.showWarningMessage('RunWeft 的设备凭据已失效，重新配对后可恢复原会话。', repair)
        .then(choice => { if (choice === repair) void vscode.commands.executeCommand('runweft.repair'); });
    },
    async supportsModels() {
      const commands = await vscode.commands.getCommands(true);
      return commands.includes(modelsCommand) && commands.includes(selectCommand);
    },
    models: id => vscode.commands.executeCommand(modelsCommand, id),
    selectModel: (id, model) => vscode.commands.executeCommand(selectCommand, id, model),
    send: (conversationId, message) => vscode.commands.executeCommand('tencentcloud.codingcopilot.chat.sendMessage',
      { message, options: { conversationId, prefillOnly: false } })
  };
  function start(server, config, binding, workspace = read(server, 'creationWorkspace')) {
    bridge?.stop();
    bridge = new Bridge({ ...config, serverUrl: server }, binding, {
      ...host, get: key => read(server, key), save: (key, value) => write(server, key, value)
    }, workspace);
    void bridge.run().catch(err => output.appendLine(err.message));
  }
  async function pairDevice(server, saved, controller) {
    const ticket = await post(server, '/pairing/start', { serverUrl: server }, undefined, controller.signal);
    const location = saved ? 'Agents Anywhere → 原设备 → 重新连接 → 使用配对码' : 'Agents Anywhere → 设备 ＋ → 使用配对码';
    const config = await vscode.window.withProgress({
      location: vscode.ProgressLocation.Notification, cancellable: true,
      title: location + ' ' + ticket.code
    }, async (_, cancellation) => {
      const listener = cancellation.onCancellationRequested(() => controller.abort());
      try {
        while (!controller.signal.aborted && Date.now() < Date.parse(ticket.expiresAt)) {
          const result = await post(server, '/pairing/poll', { pairingId: ticket.pairingId }, undefined, controller.signal);
          if (result.config) return result.config;
          if (result.status !== 'pending') break;
          await delay(1800);
        }
        throw new Error('配对已结束，请重新连接');
      } finally { listener.dispose(); }
    });
    if (saved && config.connectorId !== saved)
      throw new Error('请选择原设备的重新连接入口，再输入新配对码。');
    if (controller.signal.aborted) throw new Error('配对已取消');
    await context.secrets.store(tokenKey(server, config.connectorId), config.connectorToken);
    await write(server, 'device', config.connectorId);
    return config;
  }

  async function savedConfig(server, device) {
    const connectorToken = device && await context.secrets.get(tokenKey(server, device));
    if (connectorToken) return { connectorId: device, connectorToken };
  }

  async function connect(requested, mode = 'share') {
    if (pairing) return;
    const controller = new AbortController();
    pairing = controller;
    try {
      const server = address();
      const saved = read(server, 'device');
      if (mode === 'repair') {
        const binding = read(server, 'binding');
        if (!saved || (!binding && !read(server, 'creationWorkspace'))) throw new Error('此工作区没有已配对的桌面设备。');
        const config = await pairDevice(server, saved, controller);
        if (!controller.signal.aborted) {
          start(server, config, binding);
          vscode.window.showInformationMessage('RunWeft 已更新原设备的配对凭据。');
        }
        return;
      }
      if (mode === 'create') {
        const cwd = await localWorkspace();
        const commands = await vscode.commands.getCommands(true);
        if (![startChat, getContext, busyCommand].every(command => commands.includes(command)))
          throw new Error('当前 CodeBuddy 版本未提供所需的聊天命令');
        const label = '允许远程新建';
        if (await vscode.window.showInformationMessage(
          '允许已配对账号在 ' + cwd + ' 中创建 CodeBuddy 桌面对话并发送消息，随后同步这些新对话到 ' + server + '。请先发送或保存输入框中的草稿。',
          { modal: true }, label) !== label || controller.signal.aborted) return;
        const config = await savedConfig(server, saved) || await pairDevice(server, saved, controller);
        if (controller.signal.aborted) return;
        await host.workspace(cwd);
        await write(server, 'creationWorkspace', cwd);
        if (controller.signal.aborted) return;
        start(server, config, read(server, 'binding'), cwd);
        vscode.window.showInformationMessage('已启用。请在 Agents Anywhere 的设备详情添加 CodeBuddy 桌面 Runtime，再新建会话。');
        return;
      }
      const current = await active().catch(() => undefined);
      const id = requested || current || await vscode.window.showInputBox({
        prompt: '输入要共享的 CodeBuddy 原生对话 ID（32 位十六进制）',
        validateInput: value => /^[a-f0-9]{32}$/i.test(value) ? null : '请输入完整的对话 ID'
      });
      if (!id) return;
      const dir = await locate(historyRoot(), id);
      const { items } = await snapshot(dir, 'preview');
      const cwd = vscode.workspace.workspaceFolders?.[0]?.uri.fsPath;
      const binding = { id, dir, cwd, explicit: id !== current };
      const label = '共享此对话';
      if (await vscode.window.showInformationMessage(
        '将当前 CodeBuddy 对话（' + id.slice(-8) + '）的 ' + items.length +
        ' 条记录（含思考与工具调用）同步到 ' + server + '，允许已配对账号向此对话发送文字。', { modal: true }, label) !== label) return;
      if (controller.signal.aborted) return;
      const config = await savedConfig(server, saved) || await pairDevice(server, saved, controller);
      if (controller.signal.aborted) return;
      await write(server, 'binding', binding);
      if (controller.signal.aborted) return;
      start(server, config, binding);
      vscode.window.showInformationMessage('已绑定。请在 Agents Anywhere 中打开 CodeBuddy 桌面会话并接管。');
    } catch (err) {
      if (!controller.signal.aborted) vscode.window.showErrorMessage('RunWeft · ' + err.message);
    } finally { if (pairing === controller) pairing = undefined; }
  }
  async function restore() {
    try {
      const server = address();
      const binding = read(server, 'binding'), device = read(server, 'device');
      const workspace = read(server, 'creationWorkspace');
      if (!binding && !workspace) return;
      const config = await savedConfig(server, device);
      if (config && address() === server && read(server, 'binding')?.id === binding?.id &&
          read(server, 'creationWorkspace') === workspace && !pairing && !bridge)
        start(server, config, binding, workspace);
    } catch (err) { output.appendLine(err.message); }
  }
  context.subscriptions.push(output,
    vscode.commands.registerCommand('runweft.connect', () => connect()),
    vscode.commands.registerCommand('runweft.enableCreation', () => connect(undefined, 'create')),
    vscode.commands.registerCommand('runweft.repair', () => connect(undefined, 'repair')),
    vscode.workspace.onDidChangeConfiguration(event => {
      if (!event.affectsConfiguration('runweft.serverUrl')) return;
      stop();
      void restore();
    }),
    vscode.window.registerUriHandler({ handleUri: uri => {
      const id = new URLSearchParams(uri.query).get('id');
      if (uri.path === '/connect' && /^[a-f0-9]{32}$/i.test(id || '')) return connect(id);
    } }),
    vscode.commands.registerCommand('runweft.stop', async () => {
      stop();
      try {
        const server = address();
        await write(server, 'creationWorkspace', undefined);
        await write(server, 'binding', undefined);
      }
      catch (err) { output.appendLine(err.message); }
      vscode.window.showInformationMessage('已停止桌面对话共享。');
    }));
  void restore();
}
module.exports = { activate, deactivate: stop };
