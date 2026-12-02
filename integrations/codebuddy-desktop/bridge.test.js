const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs/promises');
const path = require('node:path');
const os = require('node:os');
const { Bridge, origin, post, serverKey, serverOrigin, serverSocket } = require('./bridge');

test('uses the configured HTTPS server for HTTP and WebSocket without reusing local credentials', async t => {
  const address = serverOrigin('https://runweft.example.com:9443/');
  assert.equal(serverSocket(address), 'wss://runweft.example.com:9443/api/v2/connector/ws');
  assert.equal(serverSocket(origin), 'ws://127.0.0.1:8080/api/v2/connector/ws');
  assert.equal(serverKey(origin, 'device'), 'device');
  assert.notEqual(serverKey(address, 'device'), serverKey(origin, 'device'));
  assert.notEqual(serverKey(address, 'token'), serverKey('https://other.example.com', 'token'));
  for (const invalid of ['http://runweft.example.com', 'https://user@runweft.example.com',
    'https://runweft.example.com/path', 'https://runweft.example.com/?foo=bar'])
    assert.throws(() => serverOrigin(invalid), /HTTPS/);
  t.mock.method(globalThis, 'fetch', async (url, options) => {
    assert.equal(url, address + '/api/v2/connector/auth');
    assert.equal(options.redirect, 'error');
    assert.equal(options.headers.Authorization, 'Connector fixture');
    return { ok: true, json: async () => ({ accessToken: 'fixture-token' }) };
  });
  assert.deepEqual(await post(address, '/connector/auth', {}, 'Connector fixture'), { accessToken: 'fixture-token' });
});

test('notifies once and stops reconnecting when the device credential is rejected', async () => {
  let attempts = 0;
  let notifications = 0;
  const bridge = new Bridge({ connectorId: 'test' }, { id: 'session' }, {
    credentialRejected: () => { notifications++; }
  });
  bridge.connect = async () => {
    attempts++;
    throw Object.assign(new Error('credential rejected'), { route: '/connector/auth', status: 401 });
  };
  await bridge.run();
  assert.equal(attempts, 1);
  assert.equal(notifications, 1);
});

test('binds a phone request to the original conversation and acknowledges its native reply', async t => {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'runweft-dispatch-'));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  await fs.mkdir(path.join(dir, 'messages'));
  const save = (name, data) => fs.writeFile(path.join(dir, name), JSON.stringify(data));
  const id = 'a'.repeat(32), u = 'b'.repeat(32), a = 'c'.repeat(32), store = new Map();
  await save('index.json', { messages: [], requests: [] });
  let dispatches = 0, active = 'another conversation';
  const host = {
    get: key => store.get(key), save: (key, value) => store.set(key, value),
    supportsModels: () => true,
    models: async target => {
      assert.equal(target, id);
      return [{ id: 'demo', name: 'Demo', enabled: true }];
    },
    selectModel: async (target, modelId) => {
      assert.equal(target, id);
      assert.equal(modelId, 'demo');
      return { modelId };
    },
    active: () => active, send: async (target, message) => {
      assert.equal(target, id);
      dispatches++;
      await save('messages/' + u + '.json', { role: 'user', id: u,
        extra: JSON.stringify({ sourceContentBlocks: [{ type: 'text', text: message }] }) });
      await save('messages/' + a + '.json', { role: 'assistant', id: a,
        message: JSON.stringify({ content: [{ type: 'text', text: 'reply' }] }) });
      await save('index.json', { messages: [{ role: 'user', id: u }, { role: 'assistant', id: a }],
        requests: [{ id: 'native-second', state: 'complete', messages: [u, a] }] });
      return { id };
    }
  };
  const bridge = new Bridge({ connectorId: 'test' }, { id, dir }, host);
  const before = [];
  await bridge.sync(batch => before.push(...batch));
  assert.equal(before.at(-1).params.state.status, 'idle');
  const args = { sessionId: bridge.sid, externalSessionId: id, content: 'continue', clientMessageId: 'msg1' };
  assert.equal((await bridge.handle('runtime.modelCatalog', { sessionId: bridge.sid })).catalog.models[0].selectionId, 'demo');
  assert.ok((await bridge.handle('session.capabilities', args)).capabilitySet.capabilities.some(c => c.capabilityId === 'catalog.model'));
  const choice = await bridge.handle('session.selections.update', { ...args, selections: { model: 'demo' } });
  assert.equal(choice.state.selections.model, 'demo');
  await assert.rejects(bridge.handle('session.send_message', args), /打开绑定的对话/);
  active = id;
  await assert.rejects(bridge.handle('session.send_message', { ...args, externalSessionId: 'other' }), /绑定/);
  await bridge.handle('session.send_message', args);
  const notices = [];
  await bridge.sync(batch => notices.push(...batch));
  assert.equal(notices[0].params.item.source.clientMessageId, 'msg1');
  assert.equal(notices[1].params.item.content.text, 'reply');
  assert.deepEqual(notices[2].params, { sessionId: bridge.sid, turnId: 'msg1', outcome: 'completed' });
  await bridge.sync(batch => notices.push(...batch));
  await bridge.handle('session.send_message', args);
  assert.equal(notices[3].method, 'session.state.updated');
  assert.equal(notices[3].params.state.status, 'idle');
  assert.notDeepEqual(notices[3].params.state, before.at(-1).params.state);
  assert.deepEqual((await bridge.handle('session.state', args)).state, notices[3].params.state);
  assert.equal(notices.length, 4);
  assert.equal(dispatches, 1);
});
