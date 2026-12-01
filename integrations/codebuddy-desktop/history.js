const fs = require('node:fs/promises');
const path = require('node:path');
const { createHash } = require('node:crypto');

const nativeId = /^[0-9a-f]{32}$/i;
const hash = text => createHash('sha256').update(text).digest('hex');
const read = async file => JSON.parse(await fs.readFile(file, 'utf8'));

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
  if (matches.length !== 1) throw new Error('无法唯一定位当前对话的本机记录。请先在桌面完成一轮对话。');
  return matches[0];
}

function visibleText(row) {
  const blocks = row.role === 'user'
    ? JSON.parse(row.extra || '{}').sourceContentBlocks
    : JSON.parse(row.message).content;
  if (!Array.isArray(blocks)) return '';
  return blocks.filter(b => b.type === 'text' && typeof b.text === 'string' && !b._meta?.displayAsContext)
    .map(b => b.text).join('\n');
}

async function snapshot(dir, sessionId) {
  const index = await read(path.join(dir, 'index.json'));
  const completed = new Set(index.requests.filter(r => r.state === 'complete').flatMap(r => r.messages));
  const items = [];
  for (const [position, entry] of index.messages.entries()) {
    if (!nativeId.test(entry.id) || !['user', 'assistant'].includes(entry.role)) continue;
    if (!entry.isComplete && !completed.has(entry.id)) continue;
    const file = path.join(dir, 'messages', entry.id + '.json');
    const row = await read(file);
    if (row.id !== entry.id || row.role !== entry.role) continue;
    const text = visibleText(row);
    if (!text) continue;
    items.push({ id: entry.id, sessionId, type: 'message', role: row.role, status: 'done',
      orderSeq: position + 1, revision: Math.max(1, Math.floor((await fs.stat(file)).mtimeMs)),
      contentHash: hash(text), content: { text }, source: { runtime: 'codebuddy-desktop', itemId: entry.id } });
  }
  const overview = await read(path.join(dir, '..', 'index.json')).catch(err => {
    if (err.code !== 'ENOENT') throw err;
    return {};
  });
  const conversation = overview.conversations?.find(row => row.id === path.basename(dir));
  return { items, requests: index.requests, modelId: conversation?.selectedModelId ||
    conversation?.modelMap?.[conversation.chatMode || conversation.type], busy: index.requests.some(r =>
    !['complete', 'completed', 'failed', 'cancelled', 'canceled', 'interrupted'].includes(r.state)) };
}

module.exports = { locate, snapshot, hash };
