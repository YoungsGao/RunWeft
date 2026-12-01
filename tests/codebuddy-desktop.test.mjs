import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtemp, mkdir, writeFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import path from 'node:path';
import history from '../integrations/codebuddy-desktop/history.js';

test('desktop history resolves the selected session and publishes only visible final text', async t => {
  const root = await mkdtemp(path.join(tmpdir(), 'cb-history-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const id = 'a'.repeat(32), user = 'b'.repeat(32), assistant = 'c'.repeat(32);
  const dir = path.join(root, 'account', 'CodeBuddyIDE', 'profile', 'history', 'workspace', id);
  await mkdir(path.join(dir, 'messages'), { recursive: true });
  await writeFile(path.join(dir, '..', 'index.json'),
    JSON.stringify({ conversations: [{ id, selectedModelId: 'hy4flash-free' }] }));
  const save = (name, data) => writeFile(path.join(dir, name), JSON.stringify(data));
  const entries = [{ id: user, role: 'user', isComplete: true }, { id: assistant, role: 'assistant', isComplete: false }];
  await save('messages/' + user + '.json', { id: user, role: 'user',
    extra: JSON.stringify({ sourceContentBlocks: [{ type: 'text', text: 'hello' },
      { type: 'text', text: 'private context', _meta: { displayAsContext: true } }] }) });
  await save('messages/' + assistant + '.json', { id: assistant, role: 'assistant',
    message: JSON.stringify({ content: [{ type: 'reasoning', text: 'private' }, { type: 'text', text: 'hi' }] }) });
  const index = state => ({ messages: entries, requests: [{ state, messages: [user, assistant] }] });
  await save('index.json', index('running'));
  assert.equal(await history.locate(root, id), dir);
  assert.deepEqual((await history.snapshot(dir, 's')).items.map(i => i.content.text), ['hello']);
  await save('index.json', index('complete'));
  const complete = await history.snapshot(dir, 's');
  assert.deepEqual(complete.items.map(i => i.content.text), ['hello', 'hi']);
  assert.equal(complete.modelId, 'hy4flash-free');
  await mkdir(path.join(root, 'other', 'CodeBuddyIDE', 'profile', 'history', 'workspace', id), { recursive: true });
  await writeFile(path.join(root, 'other', 'CodeBuddyIDE', 'profile', 'history', 'workspace', id, 'index.json'), '{}');
  await assert.rejects(history.locate(root, id), /唯一/);
});
