const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs/promises');
const path = require('node:path');
const os = require('node:os');
const { Bridge, serverKey, serverOrigin, serverSocket } = require('./bridge');
const { snapshot } = require('./history');

test('retries after lost desktop replies never redispatch a visible user message', async t => {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'runweft-replay-'));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  await fs.mkdir(path.join(dir, 'messages'));
  const id = 'a'.repeat(32);
  const save = (file, data) => fs.writeFile(path.join(dir, file), JSON.stringify(data));
  const user = (key, text) => save('messages/' + key + '.json', {
    id: key, role: 'user', extra: JSON.stringify({ sourceContentBlocks: [{ type: 'text', text }] })
  });
  for (const finalState of ['complete', 'completed']) {
    for (const polls of [0, 1, 3]) {
      for (const previous of [0, 1, 4]) {
        const store = new Map();
        let sends = 0;
        const content = 'same text ' + previous;
        const entries = Array.from({ length: previous + 1 }, (_, i) => ({
          id: String(i).padStart(32, '0'), role: 'user', isComplete: true
        }));
        for (const { id } of entries.slice(0, -1)) await user(id, content);
        const next = entries.at(-1).id;
        const index = { messages: entries, requests: [{ id: 'r', state: finalState, messages: [next] }] };
        await save('index.json', { messages: entries.slice(0, -1), requests: [] });
        const host = {
          get: k => store.get(k), save: (k, v) => store.set(k, v), active: () => id,
          send: async () => {
            sends++;
            await fs.writeFile(path.join(dir, 'index.json'), '{"messages":[');
            throw new Error('IDE reply lost');
          }
        };
        const open = () => new Bridge({ connectorId: 'local' }, { id, dir }, host);
        const bridge = open();
        const [session] = bridge.sessions.values();
        const params = { sessionId: session.sid, externalSessionId: id, clientMessageId: 'm1', content };
        const send = b => b.handle('session.send_message', params);
        await assert.rejects(send(bridge), /未确认发送/);
        // Force a retry outside the grace period while the index is still partial.
        store.get(session.journalKey).at = 0;
        await assert.rejects(send(bridge), /稍候/);
        await user(next, content);
        await save('index.json', index);
        const reopened = open();
        const [restored] = reopened.sessions.values();
        const notices = [];
        const poll = () => restored.sync(batch => notices.push(...batch));
        for (let i = 0; i < polls; i++) await poll();
        assert.ok((await send(reopened)).ok);
        await poll();
        await poll();
        assert.equal(sends, 1);
        assert.deepEqual(notices.filter(n => n.params.item?.source.clientMessageId === 'm1')
          .map(n => n.params.item.id), [next]);
        assert.equal(notices.filter(n => n.method === 'session.turnEnded').length, 1);
      }
    }
  }
});

test('partial streams tolerate unknown blocks, preserve identity and settle on completion', async t => {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'runweft-stream-'));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  await fs.mkdir(path.join(dir, 'messages'));
  const id = 'b'.repeat(32);
  const file = path.join(dir, 'messages', id + '.json');
  const blocks = [{ type: 'text', text: 'reply' }, { type: 'reasoning', text: 'why' },
    { type: 'future-tool', name: 'shell', input: { command: 'pwd' }, id: 'call-1' }];
  for (const waiting of ['waiting', 'waiting_approval', 'pending_user_input']) {
    const index = state => fs.writeFile(path.join(dir, 'index.json'), JSON.stringify({
      messages: [{ id, role: 'assistant' }], requests: [{ state, messages: [id] }]
    }));
    await index(waiting);
    for (let slot = 0; slot <= blocks.length; slot++) {
      const content = blocks.slice();
      content.splice(slot, 0, null, { type: 'future' }, { type: 'text', text: 'hidden', _meta: { displayAsContext: true } });
      const row = JSON.stringify({ id, role: 'assistant', message: { content } });
      await fs.writeFile(file, row.slice(0, 1 + slot * 11));
      assert.deepEqual((await snapshot(dir, 's')).items, []);
      await fs.writeFile(file, row);
      const live = await snapshot(dir, 's');
      assert.ok(live.waiting);
      assert.deepEqual(live.items.map(i => i.type), ['message', 'system', 'tool']);
      assert.equal(live.items[0].content.text, 'reply');
      assert.equal(live.items[0].status, 'running');
      await index('completed');
      const done = await snapshot(dir, 's');
      assert.deepEqual(done.items.map(i => i.id), live.items.map(i => i.id));
      assert.equal(done.items[0].status, 'done');
      assert.ok(!done.busy && !done.waiting);
      await index(waiting);
    }
  }
});

test('server changes isolate credentials and preserve the selected port', () => {
  for (let i = 0; i < 100; i++) {
    const url = serverOrigin('https://host-' + i + '.example:' + (8000 + i) + '/');
    assert.equal(serverSocket(url), url.replace('https:', 'wss:') + '/api/v2/connector/ws');
    for (const key of ['token', 'device', 'createdSessions'])
      assert.notEqual(serverKey(url, key), serverKey(serverOrigin('https://other-' + i + '.example'), key));
  }
});
