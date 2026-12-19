const assert = require('node:assert/strict');
const test = require('node:test');
const { GROUPS, shards } = require('./test-shards.cjs');

const packages = ['.', './cmd/zcp', './internal/ops', './internal/tools', './internal/update', './internal/new'];

// Each test of each package runs in exactly one shard: a split package's two shards take
// complementary halves, a named package one shard, every other package the last shard.
test('every package runs in exactly one shard, a new package in the last', () => {
  const all = shards(GROUPS, () => packages);
  const whole = new Map();
  const halves = new Map();
  for (const shard of all) {
    let filter = null;
    for (let i = 0; i < shard.args.length; i++) {
      const arg = shard.args[i];
      if (arg === '-run' || arg === '-skip') {
        filter = arg + ' ' + shard.args[++i];
        continue;
      }
      if (filter) halves.set(arg, [...(halves.get(arg) ?? []), filter]);
      else whole.set(arg, [...(whole.get(arg) ?? []), shard.name]);
    }
  }
  for (const pkg of packages) {
    const w = whole.get(pkg) ?? [];
    const h = halves.get(pkg) ?? [];
    assert.ok(w.length === 1 && h.length === 0 || w.length === 0 && h.length === 2, `${pkg}: ${w} ${h}`);
    if (h.length) {
      const [run, skip] = h.map(f => f.split(' '));
      assert.deepEqual([run[0], skip[0], run[1]], ['-run', '-skip', skip[1]], `${pkg} halves complement`);
    }
  }
  assert.ok(all.at(-1).rest && all.at(-1).args.includes('./internal/new'));
});

test('a package two groups name, or no package of the module, is refused', () => {
  assert.throws(() => shards([{ name: 'a', packages: ['./x'] }, { name: 'b', packages: ['./x'] }], () => ['./x', './y']), /two groups/);
  assert.throws(() => shards([{ name: 'a', packages: ['./gone'] }], () => ['./x']), /no package/);
});
