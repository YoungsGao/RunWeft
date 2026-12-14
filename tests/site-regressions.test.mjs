import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { runInNewContext } from 'node:vm';

const read = path => readFile(new URL('../' + path, import.meta.url), 'utf8');

test('all existing requirement links survive initial load and repeated same-page hash changes', async () => {
  const home = await read('index.html');
  const script = [...home.matchAll(/<script>([\s\S]*?)<\/script>/g)]
    .find(match => match[1].includes('hashchange'))[1];
  const { requirements } = JSON.parse(await read('docs/prd/requirements.json'));
  assert.ok(requirements.length);
  const hashes = [
    ...['overview', 'requirements', 'architecture', 'roadmap', 'acceptance'].map(x => '#' + x),
    ...requirements.map(({ id }) => '#requirements/' + id)
  ];
  for (const hash of hashes) {
    const visits = [];
    const location = { hash, replace: text => visits.push(text) };
    const handlers = new Map();
    runInNewContext(script, { location, window: { addEventListener: (type, cb) => handlers.set(type, cb) } });
    location.hash = '#requirementsExtra/' + hash.slice(1);
    handlers.get('hashchange')();
    location.hash = hash;
    handlers.get('hashchange')();
    assert.deepEqual(visits, ['./docs/prd/' + hash, './docs/prd/' + hash]);
  }
});

test('every CodeBuddy runtime dependency is locked and installed before the bridge suite', async () => {
  const root = 'integrations/codebuddy-desktop/';
  const manifest = JSON.parse(await read(root + 'package.json'));
  const lock = JSON.parse(await read(root + 'package-lock.json'));
  assert.deepEqual(lock.packages[''].dependencies, manifest.dependencies);
  for (const name of Object.keys(manifest.dependencies)) {
    const entry = lock.packages['node_modules/' + name];
    assert.ok(entry?.version && entry.integrity, name);
  }
  const workflow = await read('.github/workflows/quality.yml');
  const install = workflow.search(/working-directory: integrations\/codebuddy-desktop\s+run: npm ci/);
  assert.ok(install >= 0 && install < workflow.indexOf('run: npm test'));
});

test('release sources are complete UTF-8 text without NUL padding', async () => {
  const files = ['index.html', 'docs/prd/index.html', 'docs/prd/spec.md', 'docs/prd/requirements.json',
    'docs/portfolio.css', 'README.md', 'CONTRIBUTING.md', 'CHANGELOG.md',
    'connector/UPSTREAM-README.md', 'integrations/codebuddy-desktop/README.md', 'scripts/sync-spec.mjs'];
  for (const path of files) {
    const data = await readFile(new URL('../' + path, import.meta.url));
    assert.ok(!data.includes(0), path);
    const text = new TextDecoder('utf8', { fatal: true }).decode(data).trim();
    assert.ok(text.length, path);
    if (path.endsWith('.html')) assert.match(text, /<\/html>$/i, path);
  }
});
