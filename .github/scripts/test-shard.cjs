// Splits the Tests packages over the test job's shards by measured time: the
// heaviest package goes to the shard with the least load so far (longest
// processing time first), so the shards end near each other. Each shard lists
// its packages heaviest first, since go test starts test binaries in the order
// it lists them. Weights are seconds per package from the go-test-json
// artifacts of sharded Tests runs (test-weights.json); a package without one
// is new or has no tests. A runner's packages share its CPUs, so equal sums
// end near each other. A stale weight only unbalances the shards: which
// packages run is go list's answer, never the weights'.
//
// CLI: go list ./... | node .github/scripts/test-shard.cjs <shards> <shard>
// prints the packages of shard <shard> (1-based) as ./relative paths, after
// checking that every listed package is in exactly one shard.
// node .github/scripts/test-shard.cjs weights <go-test.json>... prints the
// weights file: each package's median elapsed seconds over the runs given
// (all shards of each run).
const fs = require('node:fs');
const path = require('node:path');

const LINK_S = 2; // each test binary's link and start: the gap between package starts in go-test-json
const UNKNOWN_S = 1;

// shards splits pkgs into n lists by weight.
function shards(pkgs, weights, n) {
  if (!Number.isInteger(n) || n < 1) throw new Error(`${n} shards: want at least 1`);
  const w = (p) => (weights[p] ?? UNKNOWN_S) + LINK_S;
  const sorted = [...new Set(pkgs)].sort((a, b) => w(b) - w(a) || a.localeCompare(b));
  const load = Array(n).fill(0);
  const out = Array.from({ length: n }, () => []);
  for (const p of sorted) {
    let k = 0;
    for (let j = 1; j < n; j++) if (load[j] < load[k]) k = j;
    load[k] += w(p);
    out[k].push(p);
  }
  return out;
}

// partitionErrors names every package of pkgs in no list or in several, and
// every listed package go list did not name.
function partitionErrors(pkgs, lists) {
  const count = new Map(pkgs.map((p) => [p, 0]));
  const errors = [];
  for (const p of lists.flat()) {
    if (!count.has(p)) errors.push(`${p} is in a shard but not in go list`);
    else count.set(p, count.get(p) + 1);
  }
  for (const [p, c] of count) {
    if (c === 0) errors.push(`${p} is in no shard`);
    if (c > 1) errors.push(`${p} is in ${c} shards`);
  }
  return errors;
}

// shard returns shard i (1-based) of n, refusing a split that leaves a
// package out or runs one twice.
function shard(pkgs, weights, n, i) {
  if (!Number.isInteger(i) || i < 1 || i > n) throw new Error(`shard ${i} of ${n}: want 1 <= shard <= shards`);
  const lists = shards(pkgs, weights, n);
  const errors = partitionErrors(pkgs, lists);
  if (errors.length) throw new Error(`shards of ${pkgs.length} packages: ${errors.join('; ')}`);
  return lists[i - 1];
}

// relative turns go list's import paths into ./paths under the module.
function relative(importPaths, module) {
  return importPaths.map((p) => (p === module ? '.' : p.startsWith(module + '/') ? './' + p.slice(module.length + 1) : p));
}

// weightsOf reads go test -json streams and answers each package's median
// elapsed seconds, rounded to tenths, keyed by its path under the module.
function weightsOf(streams, module) {
  const seen = {};
  for (const text of streams) {
    for (const line of text.split('\n')) {
      if (!line.startsWith('{')) continue;
      const e = JSON.parse(line);
      if (e.Test || !e.Package || !['pass', 'fail', 'skip'].includes(e.Action)) continue;
      (seen[relative([e.Package], module)[0].replace(/^\.\//, '')] ??= []).push(e.Elapsed ?? 0);
    }
  }
  const out = {};
  for (const p of Object.keys(seen).sort()) {
    const v = seen[p].sort((a, b) => a - b);
    const m = v.length % 2 ? v[(v.length - 1) / 2] : (v[v.length / 2 - 1] + v[v.length / 2]) / 2;
    out[p] = Math.round(m * 10) / 10;
  }
  return out;
}

if (require.main === module && process.argv[2] === 'weights') {
  const root = path.join(__dirname, '../..');
  const module = /^module\s+(\S+)/m.exec(fs.readFileSync(path.join(root, 'go.mod'), 'utf8'))[1];
  const streams = process.argv.slice(3).map((f) => fs.readFileSync(f, 'utf8'));
  process.stdout.write(JSON.stringify(weightsOf(streams, module), null, 1) + '\n');
} else if (require.main === module) {
  const [n, i] = process.argv.slice(2).map(Number);
  const root = path.join(__dirname, '../..');
  const module = /^module\s+(\S+)/m.exec(fs.readFileSync(path.join(root, 'go.mod'), 'utf8'))[1];
  const weights = JSON.parse(fs.readFileSync(path.join(__dirname, 'test-weights.json'), 'utf8'));
  const pkgs = relative(fs.readFileSync(0, 'utf8').split('\n').map((s) => s.trim()).filter(Boolean), module)
    .map((p) => p.replace(/^\.\//, ''));
  if (!pkgs.length) { console.error('go list named no packages'); process.exit(1); }
  const mine = shard(pkgs, weights, n, i).map((p) => (p === '.' ? '.' : './' + p));
  if (!mine.length) { console.error(`shard ${i} of ${n} has no packages`); process.exit(1); }
  process.stdout.write(mine.join(' ') + '\n');
}

module.exports = { shard, shards, partitionErrors, relative, weightsOf, LINK_S, UNKNOWN_S };
