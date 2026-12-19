// The Tests workflow's shards (tests.yml): one list, so every test runs in exactly one shard.
// A group names its packages; a split package's two shards take its tests by one -run pattern
// and its -skip; the last shard runs every package no group names, a new package included.
// The layout follows measured times: a package gets a group of its own when it is the slowest.
const { execFileSync } = require('node:child_process');

const GROUPS = [
  // About half of internal/tools' time: its group recipe cases drive real Git repositories.
  { split: './internal/tools', pattern: '^TestGroupRecipe', names: ['tools group recipe', 'tools'] },
  // The in-place updater's exhaustive model and the operations package, with the live Git bounds.
  { name: 'update and ops', packages: ['./internal/update', './internal/ops'], livegit: true },
];

// shards answers the matrix: each shard's name, its go test arguments and its extras.
function shards(groups, listPackages) {
  const named = new Map();
  const claim = (pkg, group) => {
    if (named.has(pkg)) throw new Error(`${pkg} is named by two groups`);
    named.set(pkg, group);
  };
  const out = [];
  for (const g of groups) {
    if (g.split) {
      claim(g.split, g.names[0]);
      out.push({ name: g.names[0], args: ['-run', g.pattern, g.split] });
      out.push({ name: g.names[1], args: ['-skip', g.pattern, g.split] });
      continue;
    }
    g.packages.forEach(pkg => claim(pkg, g.name));
    out.push({ name: g.name, args: [...g.packages], livegit: Boolean(g.livegit) });
  }
  const all = listPackages();
  const known = new Set(all);
  for (const pkg of named.keys()) {
    if (!known.has(pkg)) throw new Error(`${pkg} is no package of the module`);
  }
  const rest = all.filter(pkg => !named.has(pkg));
  if (!rest.length) throw new Error('the last shard has no package');
  out.push({ name: 'the rest', args: rest, rest: true });
  return out;
}

// Packages as ./relative paths, the form a group names them in.
function goPackages() {
  const module = execFileSync('go', ['list', '-m'], { encoding: 'utf8' }).trim();
  return execFileSync('go', ['list', './...'], { encoding: 'utf8' }).trim().split('\n')
    .map(pkg => pkg === module ? '.' : './' + pkg.slice(module.length + 1));
}

module.exports = { GROUPS, shards };

if (require.main === module) {
  const [command, name] = process.argv.slice(2);
  const all = shards(GROUPS, goPackages);
  if (command === 'matrix') {
    process.stdout.write(JSON.stringify(all.map(({ name, livegit, rest }) => ({ name, livegit: !!livegit, rest: !!rest }))));
  } else if (command === 'args') {
    const shard = all.find(item => item.name === name);
    if (!shard) throw new Error(`no shard ${name}`);
    process.stdout.write(shard.args.join('\n') + '\n');
  } else {
    throw new Error('usage: test-shards.cjs matrix | args <shard name>');
  }
}
