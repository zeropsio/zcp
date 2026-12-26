const { test } = require('node:test');
const assert = require('node:assert/strict');
const { spawnSync } = require('node:child_process');
const { mkdtempSync, mkdirSync, readFileSync, writeFileSync, rmSync } = require('node:fs');
const { tmpdir } = require('node:os');
const { join } = require('node:path');

// The release's real publication step, run against a gh that keeps its releases in a file.
const workflow = readFileSync(join(__dirname, '../workflows/release.yml'), 'utf8');
const script = workflow.split('      - name: Create GitHub release\n')[1].split('        run: |\n')[1]
  .split('\n').map(line => line.slice(10)).join('\n');

const GH = `#!/usr/bin/env node
const { readFileSync, writeFileSync } = require('node:fs');
const file = process.env.GH_STATE;
const state = JSON.parse(readFileSync(file, 'utf8'));
const [, verb, ...rest] = process.argv.slice(2);
const tag = rest[0];
const has = flag => rest.includes(flag);
const save = () => writeFileSync(file, JSON.stringify(state));
state.calls.push(verb);
if (state.fails === verb) { save(); process.exit(1); }
if (verb === 'view') {
  if (!state.releases[tag]) process.exit(1);
  console.log(state.releases[tag] === 'draft');
}
if (verb === 'delete') delete state.releases[tag];
if (verb === 'create') state.releases[tag] = 'draft';
if (verb === 'upload') state.assets = rest.slice(1).filter(arg => arg.startsWith('./'));
if (process.argv[2] === 'api') console.log(state.latest);
if (verb === 'list') console.log(Object.keys(state.releases).filter(name => state.releases[name] === 'published').join('\\n'));
if (verb === 'edit') {
  const newer = state.meanwhile?.shift();
  if (newer) { state.releases[newer] = 'published'; state.latest = newer; }
  if (has('--draft=false')) state.releases[tag] = 'published';
  if (has('--latest') || has('--latest=true')) state.latest = tag;
}
save();
`;

function publish(t, tag, state) {
  const root = mkdtempSync(join(tmpdir(), 'zcp-publish-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  mkdirSync(join(root, 'builds'));
  writeFileSync(join(root, 'builds/zcp-linux-amd64'), 'binary');
  writeFileSync(join(root, 'install.sh'), '');
  writeFileSync(join(root, 'gh'), GH, { mode: 0o755 });
  writeFileSync(join(root, 'state.json'), JSON.stringify({ calls: [], ...state }));
  const result = spawnSync('bash', ['-e', '-c', script], { cwd: root, encoding: 'utf8',
    env: { ...process.env, PATH: `${root}:${process.env.PATH}`, GH_STATE: join(root, 'state.json'), TAG: tag, GH_REPO: 'zeropsio/zcp' } });
  return { ...result, ...JSON.parse(readFileSync(join(root, 'state.json'), 'utf8')) };
}

const published = (...tags) => Object.fromEntries(tags.map(tag => [tag, 'published']));

test('The newest version is published whole and becomes Latest', t => {
  const result = publish(t, 'v9.10.0', { releases: published('v9.9.0'), latest: 'v9.9.0' });
  assert.equal(result.status, 0, result.stderr);
  assert.deepEqual([result.releases['v9.10.0'], result.latest], ['published', 'v9.10.0']);
  assert.deepEqual(result.assets, ['./builds/zcp-linux-amd64', './install.sh']);
});

test('An older version that finishes after a newer one, or a backport, is published and leaves Latest', t => {
  const result = publish(t, 'v9.724.1', { releases: published('v9.724.0', 'v9.725.0'), latest: 'v9.725.0' });
  assert.equal(result.status, 0, result.stderr);
  assert.deepEqual([result.releases['v9.724.1'], result.latest], ['published', 'v9.725.0']);
});

test('A published release that is no version does not count as newer', t => {
  const result = publish(t, 'v9.725.0', { releases: published('v9.724.0', 'zcp-tools', 'weekly'), latest: 'v9.724.0' });
  assert.equal(result.latest, 'v9.725.0');
});

test('A manual patch of the newest version becomes Latest', t => {
  const result = publish(t, 'v9.725.1', { releases: published('v9.724.0', 'v9.725.0'), latest: 'v9.725.0' });
  assert.equal(result.latest, 'v9.725.1');
});

test('A newer version published between the read and the publication keeps Latest', t => {
  const result = publish(t, 'v9.724.1', { releases: published('v9.724.0'), latest: 'v9.724.0', meanwhile: ['v9.725.0'] });
  assert.equal(result.status, 0, result.stderr);
  assert.deepEqual([result.releases['v9.724.1'], result.latest], ['published', 'v9.725.0']);
});

test('A version published while Latest is handed over gets it', t => {
  const result = publish(t, 'v9.724.1', { releases: published('v9.724.0'), latest: 'v9.724.0', meanwhile: ['v9.725.0', 'v9.726.0'] });
  assert.equal(result.latest, 'v9.726.0');
});

test('A re-run finishes a handover of Latest that failed', t => {
  const result = publish(t, 'v9.724.1', { releases: published('v9.724.1', 'v9.725.0'), latest: 'v9.724.1' });
  assert.deepEqual([result.status, result.latest], [0, 'v9.725.0']);
});

test('A halted newer version, a pre-release, does not keep the next one from Latest', t => {
  const result = publish(t, 'v9.724.1', { releases: { ...published('v9.724.0'), 'v9.725.0': 'prerelease' }, latest: 'v9.724.0' });
  assert.equal(result.latest, 'v9.724.1');
});

test('Unreadable releases or a failed upload leave the release a draft', t => {
  for (const fails of ['list', 'upload']) {
    const result = publish(t, 'v9.725.0', { releases: published('v9.724.0'), latest: 'v9.724.0', fails });
    assert.notEqual(result.status, 0);
    assert.deepEqual([result.releases['v9.725.0'], result.latest], ['draft', 'v9.724.0']);
  }
});

test('A re-run makes a draft again and leaves a published release as it is', t => {
  const redone = publish(t, 'v9.725.0', { releases: { 'v9.725.0': 'draft' } });
  assert.deepEqual([redone.releases['v9.725.0'], redone.latest], ['published', 'v9.725.0']);
  const kept = publish(t, 'v9.724.0', { releases: published('v9.724.0', 'v9.725.0'), latest: 'v9.725.0' });
  assert.deepEqual([kept.status, kept.releases['v9.724.0'], kept.latest], [0, 'published', 'v9.725.0']);
});
