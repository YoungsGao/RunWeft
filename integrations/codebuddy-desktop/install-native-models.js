const fs = require('node:fs');
const path = require('node:path');
const { createHash } = require('node:crypto');
const { spawnSync } = require('node:child_process');

// Bind only to the verified CodeBuddy CN 1.106.1 / coding-copilot 3.10.0 build.
const originalHash = '72213c5771558dd730738bb558e09911b0cc81017ced21a1b160ffe4aacef833';
const digest = data => createHash('sha256').update(data).digest('hex');
const anchor = 'await doActivate(ir,rn)}async function doActivate';

function registerModels(context, container, load) {
  const commands = require('vscode').commands;
  const product = container.get(load(929449).ProductManager);
  const conversations = container.get(load(302351).ConversationManagerToken);

  async function selection(id) {
    if (typeof id !== 'string' || !/^[a-f0-9]{32}$/i.test(id)) throw new Error('无效的 CodeBuddy 对话 ID');
    return conversations.getConversationSelection(id);
  }
  function list() {
    const rows = (product.getCurrentConfiguration()?.models || []).filter(model => model.id);
    return rows.map(model => {
      const name = model.name || model.id;
      const duplicate = rows.some(other => other.id !== model.id && other.name === name);
      return { id: model.id, name: duplicate ? name + ' · ' + model.id : name,
        isDefault: model.isDefault === true, enabled: model.disabled !== true };
    });
  }
  context.subscriptions.push(
    commands.registerCommand('runweft.codebuddy.nativeModels', async id => {
      await selection(id);
      return list();
    }),
    commands.registerCommand('runweft.codebuddy.nativeSelectModel', async (id, modelId) => {
      const current = await selection(id);
      if (!list().some(model => model.id === modelId && model.enabled))
        throw new Error('此模型在 CodeBuddy 当前账号中不可用');
      return conversations.updateConversationSelection(id, { modelId, expectedRevision: current.revision });
    })
  );
}

function patched(original) {
  if (digest(original) !== originalHash) throw new Error('CodeBuddy 插件版本与补丁不匹配');
  const source = original.toString('utf8');
  if (source.split(anchor).length !== 2) throw new Error('找不到唯一的 CodeBuddy 激活入口');
  return Buffer.from(source.replace(anchor, 'await doActivate(ir,rn);(' + registerModels.toString() +
    ')(ir,container,__webpack_require__)}async function doActivate'), 'utf8');
}

function main() {
  const [root, mode] = process.argv.slice(2);
  if (!root || ![undefined, '--restore'].includes(mode)) throw new Error('用法: node install-native-models.js <CodeBuddy CN 安装目录> [--restore]');
  const target = path.join(root, 'resources', 'app', 'extensions', 'genie', 'out', 'extension', 'index.js');
  const backup = target + '.runweft-original';
  const current = fs.readFileSync(target);
  const original = fs.existsSync(backup) ? fs.readFileSync(backup) : current;
  const updated = patched(original);
  if (current.equals(mode ? original : updated)) return;
  if (!current.equals(original) && !current.equals(updated)) throw new Error('安装文件已变化，已停止修改');
  if (!fs.existsSync(backup)) fs.writeFileSync(backup, original, { flag: 'wx' });
  const temp = target + '.runweft-' + process.pid + '.js';
  fs.writeFileSync(temp, mode ? original : updated, { flag: 'wx' });
  try {
    if (spawnSync(process.execPath, ['--check', temp], { stdio: 'inherit' }).status !== 0)
      throw new Error('修改后的插件未通过语法检查');
    fs.renameSync(temp, target);
  } finally { if (fs.existsSync(temp)) fs.unlinkSync(temp); }
  console.log(mode ? '已还原内置插件' : '已应用模型补丁，原文件已备份到 ' + backup);
}

try { main(); }
catch (err) { console.error(err.message); process.exitCode = 1; }
