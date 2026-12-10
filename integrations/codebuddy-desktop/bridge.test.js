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
  const [session] = bridge.sessions.values();
  const before = [];
  await session.sync(batch => before.push(...batch));
  assert.equal(before.at(-1).params.state.status, 'idle');
  const args = { sessionId: session.sid, externalSessionId: id, content: 'continue', clientMessageId: 'msg1' };
  assert.equal((await bridge.handle('runtime.modelCatalog', { sessionId: session.sid })).catalog.models[0].selectionId, 'demo');
  assert.ok((await bridge.handle('session.capabilities', args)).capabilitySet.capabilities.some(c => c.capabilityId === 'catalog.model'));
  const choice = await bridge.handle('session.selections.update', { ...args, selections: { model: 'demo' } });
  assert.equal(choice.state.selections.model, 'demo');
  await assert.rejects(bridge.handle('session.send_message', args), /打开绑定的对话/);
  active = id;
  await assert.rejects(bridge.handle('session.send_message', { ...args, externalSessionId: 'other' }), /绑定/);
  await bridge.handle('session.send_message', args);
  const notices = [];
  await session.sync(batch => notices.push(...batch));
  assert.equal(notices[0].params.item.source.clientMessageId, 'msg1');
  assert.equal(notices[1].params.item.content.text, 'reply');
  assert.deepEqual(notices[2].params, { sessionId: session.sid, turnId: 'msg1', outcome: 'completed' });
  await session.sync(batch => notices.push(...batch));
  await bridge.handle('session.send_message', args);
  assert.equal(notices[3].method, 'session.state.updated');
  assert.equal(notices[3].params.state.status, 'idle');
  assert.notDeepEqual(notices[3].params.state, before.at(-1).params.state);
  assert.deepEqual((await bridge.handle('session.state', args)).state, notices[3].params.state);
  assert.equal(notices.length, 4);
  assert.equal(dispatches, 1);
});

test('starts a new native conversation once in the authorized project and restores its binding', async t => {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'runweft-create-'));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  await fs.mkdir(path.join(dir, 'messages'));
  const cwd = 'E:/work/demo';
  const original = 'a'.repeat(32), native = 'b'.repeat(32), user = 'c'.repeat(32);
  const store = new Map();
  let current = original, created = 0, sent = 0;
  const host = {
    get: key => store.get(key), save: (key, value) => store.set(key, value),
    workspace: authorized => { assert.equal(authorized, cwd); return cwd; },
    active: () => current,
    newConversation: async () => {
      created++;
      current = native;
      return { id: native, dir };
    },
    send: async (target, content) => {
      assert.equal(target, native);
      assert.equal(content, 'first message');
      sent++;
      await fs.writeFile(path.join(dir, 'messages', user + '.json'), JSON.stringify({ id: user, role: 'user',
        extra: JSON.stringify({ sourceContentBlocks: [{ type: 'text', text: content }] }) }));
      await fs.writeFile(path.join(dir, 'index.json'), JSON.stringify({ messages: [{ id: user, role: 'user' }],
        requests: [{ id: 'request', messages: [user], state: 'complete' }] }));
      return { id: native };
    }
  };
  const config = { connectorId: 'device' };
  const binding = { id: original, cwd };
  const bridge = new Bridge(config, binding, host, cwd);
  const runtime = { runtime: 'codebuddy-desktop', runtimeId: 'rti_desktop' };
  assert.equal((await bridge.handle('runtime.discover', {})).runtimeTypes[0].runtimeType, runtime.runtime);
  assert.equal((await bridge.handle('runtime.validateConfig', { ...runtime, config: {} })).valid, true);
  assert.equal((await bridge.handle('runtime.start', runtime)).status, 'running');
  assert.equal((await bridge.handle('fs.readDir', { path: '~' })).path, cwd);
  await assert.rejects(bridge.handle('fs.readDir', { path: 'E:/work' }), /只能选择/);

  const request = { ...runtime, sessionId: 'sess_new', clientMessageId: 'first', content: '  first message  ' };
  await assert.rejects(bridge.handle('session.create', { ...request, cwd: 'E:/other' }), /选择已授权/);
  await assert.rejects(bridge.handle('session.create', { ...request, cwd, attachments: [{}] }), /支持发送文字/);
  assert.equal(created, 0);
  const result = await bridge.handle('session.create', { ...request, cwd: 'e:\\WORK\\demo' });
  assert.equal(result.externalSessionId, native);
  assert.equal(bridge.sessions.size, 2);
  const restored = new Bridge(config, binding, host, cwd);
  assert.deepEqual(await restored.handle('session.create', { ...request, cwd }), result);
  assert.equal(created, 1);
  assert.equal(sent, 1);
  const notices = [];
  await restored.sessions.get(request.sessionId).publish(batch => notices.push(...batch));
  assert.equal(notices[0].params.runtimeId, runtime.runtimeId);
  assert.equal(notices[0].params.externalSessionId, native);
  assert.equal(notices[1].params.item.source.clientMessageId, request.clientMessageId);
  assert.equal(notices[2].params.outcome, 'completed');
});
