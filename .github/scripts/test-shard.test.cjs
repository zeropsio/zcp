const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const { shard, partitionErrors, relative, weightsOf, LINK_S, UNKNOWN_S } = require('./test-shard.cjs');

const weights = { 'internal/tools': 66, 'internal/ops': 53, 'cmd/zcp': 38, 'internal/update': 26, a: 3, b: 2, c: 1 };
const pkgs = [...Object.keys(weights), 'new/pkg'];
const load = (list) => list.reduce((s, p) => s + (weights[p] ?? UNKNOWN_S) + LINK_S, 0);

test('every package runs in exactly one shard', () => {
  for (const n of [1, 2, 3]) {
    const all = Array.from({ length: n }, (_, k) => shard(pkgs, weights, n, k + 1)).flat();
    assert.deepEqual([...all].sort(), [...pkgs].sort(), `${n} shards`);
  }
});

test('shards are balanced by measured time and list the heaviest first', () => {
  const [one, two] = [shard(pkgs, weights, 2, 1), shard(pkgs, weights, 2, 2)];
  const heaviest = Math.max(...pkgs.map((p) => (weights[p] ?? UNKNOWN_S) + LINK_S));
  assert.ok(Math.abs(load(one) - load(two)) <= heaviest, `loads ${load(one)} and ${load(two)}`);
  for (const list of [one, two]) {
    const w = list.map((p) => weights[p] ?? UNKNOWN_S);
    assert.deepEqual(w, [...w].sort((x, y) => y - x));
  }
  assert.deepEqual(one.slice(0, 1), ['internal/tools']);
  assert.deepEqual(two.slice(0, 2), ['internal/ops', 'cmd/zcp']);
});

test('a shard number outside the shards is refused', () => {
  assert.throws(() => shard(pkgs, weights, 2, 3), /shard 3 of 2/);
  assert.throws(() => shard(pkgs, weights, 2, 0), /shard 0 of 2/);
});

test('a package in no shard, in two or not listed is named', () => {
  assert.deepEqual(partitionErrors(['a', 'b'], [['a'], ['a', 'c']]),
    ['c is in a shard but not in go list', 'a is in 2 shards', 'b is in no shard']);
  assert.deepEqual(partitionErrors(['a', 'b'], [['b'], ['a']]), []);
});

test('go list paths become paths under the module', () => {
  assert.deepEqual(relative(['m/x', 'm', 'm/x/y'], 'm'), ['./x', '.', './x/y']);
});

test('weights are each package\'s median elapsed over the runs given', () => {
  const ev = (pkg, s, test) => JSON.stringify({ Action: 'pass', Package: pkg, Test: test, Elapsed: s });
  const run = (a, b) => [ev('m/x', a), ev('m/x', 99, 'TestY'), ev('m/z', b), 'ok m/x'].join('\n');
  assert.deepEqual(weightsOf([run(1, 4), run(3, 4), run(10, 4)], 'm'), { x: 3, z: 4 });
  assert.deepEqual(weightsOf([run(1, 4), run(2, 4)], 'm'), { x: 1.5, z: 4 });
});

test('the weights file holds a number per package', () => {
  const w = JSON.parse(fs.readFileSync(path.join(__dirname, 'test-weights.json'), 'utf8'));
  assert.ok(Object.keys(w).length > 10);
  for (const [p, s] of Object.entries(w)) assert.ok(typeof s === 'number' && s >= 0 && !p.startsWith('github.com/'), p);
});
