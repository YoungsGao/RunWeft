const vscode = require('vscode');
const path = require('node:path');
const { locate, snapshot } = require('./history');
const { Bridge, post, origin, delay } = require('./bridge');

const active = () => vscode.commands.executeCommand('genie.chat.getActiveConversationId');
const modelsCommand = 'runweft.codebuddy.nativeModels';
const selectCommand = 'runweft.codebuddy.nativeSelectModel';
let bridge;
let pairing;
function stop() {
  pairing?.abort();
  bridge?.stop();
  bridge = undefined;
}

function activate(context) {
  const output = vscode.window.createOutputChannel('RunWeft');
  const state = context.workspaceState;
  const host = {
    active, log: message => output.appendLine(message),
    get: key => state.get(key), save: (key, value) => state.update(key, value),
    async supportsModels() {
      const commands = await vscode.commands.getCommands(true);
      return commands.includes(modelsCommand) && commands.includes(selectCommand);
    },
    models: id => vscode.commands.executeCommand(modelsCommand, id),
    selectModel: (id, model) => vscode.commands.executeCommand(selectCommand, id, model),
    send: (conversationId, message) => vscode.commands.executeCommand('tencentcloud.codingcopilot.chat.sendMessage',
      { message, options: { conversationId, prefillOnly: false } })
  };
  function start(config, binding) {
    bridge?.stop();
    bridge = new Bridge(config, binding, host);
    void bridge.run().catch(err => output.appendLine(err.message));
  }
  async function connect(requested) {
    if (pairing) return;
    const controller = new AbortController();
    pairing = controller;
    try {
      const current = await active().catch(() => undefined);
      const id = requested || current || await vscode.window.showInputBox({
        prompt: '输入要共享的 CodeBuddy 原生对话 ID（32 位十六进制）',
        validateInput: value => /^[a-f0-9]{32}$/i.test(value) ? null : '请输入完整的对话 ID'
      });
      if (!id) return;
      const dir = await locate(path.join(process.env.LOCALAPPDATA, 'CodeBuddyExtension', 'Data'), id);
      const { items } = await snapshot(dir, 'preview');
      const cwd = vscode.workspace.workspaceFolders?.[0]?.uri.fsPath;
      const binding = { id, dir, cwd, explicit: id !== current };
      const label = '共享此对话';
      if (await vscode.window.showInformationMessage(
        '将当前 CodeBuddy 对话（' + id.slice(-8) + '）的 ' + items.length +
        ' 条记录（含思考与工具调用）同步到本机 RunWeft，允许已配对账号向此对话发送文字。', { modal: true }, label) !== label) return;
      let config;
      const saved = state.get('device');
      if (saved) {
        const connectorToken = await context.secrets.get(saved);
        if (connectorToken) config = { connectorId: saved, connectorToken };
      }
      if (!config) {
        const ticket = await post('/pairing/start', { serverUrl: origin }, undefined, controller.signal);
        config = await vscode.window.withProgress({
          location: vscode.ProgressLocation.Notification, cancellable: true,
          title: 'Agents Anywhere → 设备 ＋ → 使用配对码 ' + ticket.code
        }, async (_, cancellation) => {
          const listener = cancellation.onCancellationRequested(() => controller.abort());
          try {
            while (!controller.signal.aborted && Date.now() < Date.parse(ticket.expiresAt)) {
              const result = await post('/pairing/poll', { pairingId: ticket.pairingId }, undefined, controller.signal);
              if (result.config) return result.config;
              if (result.status !== 'pending') break;
              await delay(1800);
            }
            throw new Error('配对已结束，请重新连接');
          } finally { listener.dispose(); }
        });
        await context.secrets.store(config.connectorId, config.connectorToken);
        await state.update('device', config.connectorId);
      }
      if (controller.signal.aborted) return;
      await state.update('binding', binding);
      start(config, binding);
      vscode.window.showInformationMessage('已绑定。请在 Agents Anywhere 中打开 CodeBuddy 桌面会话并接管。');
    } catch (err) {
      if (!controller.signal.aborted) vscode.window.showErrorMessage('RunWeft · ' + err.message);
    } finally { pairing = undefined; }
  }
  context.subscriptions.push(output,
    vscode.commands.registerCommand('runweft.connect', () => connect()),
    vscode.window.registerUriHandler({ handleUri: uri => {
      const id = new URLSearchParams(uri.query).get('id');
      if (uri.path === '/connect' && /^[a-f0-9]{32}$/i.test(id || '')) return connect(id);
    } }),
    vscode.commands.registerCommand('runweft.stop', async () => {
      stop();
      await state.update('binding', undefined);
      vscode.window.showInformationMessage('已停止桌面对话共享。');
    }));
  const binding = state.get('binding'), device = state.get('device');
  if (binding && device) context.secrets.get(device).then(token => {
    if (token && state.get('binding')?.id === binding.id && !bridge)
      start({ connectorId: device, connectorToken: token }, binding);
  });
}
module.exports = { activate, deactivate: stop };
