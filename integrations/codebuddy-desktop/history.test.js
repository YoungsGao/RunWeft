const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs/promises');
const path = require('node:path');
const os = require('node:os');
const { snapshot, toolContent, isTool } = require('./history');

const id = n => String(n).repeat(32).slice(0, 32);

async function workspace(t) {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'runweft-history-'));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  await fs.mkdir(path.join(dir, 'messages'));
  return dir;
}
const save = (dir, name, data) => fs.writeFile(path.join(dir, name), JSON.stringify(data));

test('projects running assistants with revision deltas and settles when complete', async t => {
  const dir = await workspace(t);
  const user = id('b'), assistant = id('c');
  await save(dir, 'messages/' + user + '.json', { id: user, role: 'user',
    extra: JSON.stringify({ sourceContentBlocks: [{ type: 'text', text: 'hello' }] }) });
  const reply = { id: assistant, role: 'assistant',
    message: JSON.stringify({ content: [{ type: 'text', text: 'partial' }] }) };
  await save(dir, 'messages/' + assistant + '.json', reply);
  await save(dir, 'index.json', { messages: [
    { id: user, role: 'user', isComplete: true }, { id: assistant, role: 'assistant' }],
    requests: [{ id: 'r1', state: 'running', messages: [user, assistant] }] });
  const first = await snapshot(dir, 's');
  assert.equal(first.busy, true);
  const running = first.items.find(item => item.id === assistant);
  assert.equal(running.status, 'running');
  assert.equal(running.content.text, 'partial');
  await new Promise(resolve => setTimeout(resolve, 12));
  reply.message = JSON.stringify({ content: [{ type: 'text', text: 'complete reply' }] });
  await save(dir, 'messages/' + assistant + '.json', reply);
  await save(dir, 'index.json', { messages: [
    { id: user, role: 'user', isComplete: true }, { id: assistant, role: 'assistant', isComplete: true }],
    requests: [{ id: 'r1', state: 'complete', messages: [user, assistant] }] });
  const second = await snapshot(dir, 's');
  assert.equal(second.busy, false);
  const done = second.items.find(item => item.id === assistant);
  assert.equal(done.status, 'done');
  assert.equal(done.content.text, 'complete reply');
  assert.ok(done.revision > running.revision, 'content change must bump revision');
});

test('publishes reasoning as system markers and detected tool blocks as tool items', async t => {
  const dir = await workspace(t);
  const user = id('d'), assistant = id('e');
  await save(dir, 'messages/' + user + '.json', { id: user, role: 'user',
    extra: JSON.stringify({ sourceContentBlocks: [{ type: 'text', text: 'fix it' }] }) });
  await save(dir, 'messages/' + assistant + '.json', { id: assistant, role: 'assistant',
    message: JSON.stringify({ content: [
      { type: 'reasoning', text: 'checking the file' },
      { type: 'text', text: 'done' },
      { name: 'read_file', input: { file_path: 'README.md' }, status: 'running' }] }) });
  await save(dir, 'index.json', { messages: [
    { id: user, role: 'user', isComplete: true }, { id: assistant, role: 'assistant', isComplete: true }],
    requests: [{ id: 'r1', state: 'complete', messages: [user, assistant] }] });
  const data = await snapshot(dir, 's');
  const reasoning = data.items.find(item => item.type === 'system');
  assert.equal(reasoning.content.kind, 'reasoning');
  assert.equal(reasoning.content.text, 'checking the file');
  const tool = data.items.find(item => item.type === 'tool');
  assert.equal(tool.content.toolName, 'read_file');
  assert.equal(tool.status, 'running');
  const message = data.items.find(item => item.id === assistant && item.type === 'message');
  assert.equal(message.content.text, 'done');
  assert.ok(message.orderSeq < tool.orderSeq, 'message precedes tools within a turn');
});

test('keeps waiting state and tolerates partial or missing files', async t => {
  const dir = await workspace(t);
  await fs.writeFile(path.join(dir, 'index.json'), '{"messages": [');
  const partial = await snapshot(dir, 's');
  assert.deepEqual(partial.items, []);
  assert.equal(partial.busy, false);
  await save(dir, 'index.json', { messages: [], requests: [{ id: 'r1', state: 'waiting_approval', messages: [] }] });
  const waiting = await snapshot(dir, 's');
  assert.equal(waiting.waiting, true);
});

test('tool content maps commands and file changes to the timeline schema', () => {
  const command = toolContent({ name: 'Bash', input: { command: 'npm test' }, output: 'ok' });
  assert.equal(command.kind, 'command');
  assert.equal(command.command, 'npm test');
  assert.equal(command.output, 'ok');
  const edit = toolContent({ name: 'apply_patch', input: { path: 'src/a.js' } });
  assert.equal(edit.kind, 'file_change');
  assert.deepEqual(edit.changes, [{ path: 'src/a.js', kind: 'update', diff: undefined }]);
  assert.equal(isTool({ type: 'reasoning', text: 'x' }), false);
  assert.equal(isTool({ type: 'diff', path: 'a' }), false);
  assert.equal(isTool({ name: 'list_dir', input: {} }), true);
});
