const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');

// These Go harnesses delegate to the actual JS files. Repeating their packages
// after ./... repeats every delegated file, even with a different -run filter.
test('CI runs delegated JS files once with dependencies required', () => {
  const workflow = fs.readFileSync(path.join(__dirname, '../workflows/tests.yml'), 'utf8');
  const runs = workflow.split(/\n      - /).filter(step => /go test\b/.test(step.replace(/^\s*#.*$/gm, '')));
  // One go test invocation and no other: a second, under its own build tags, compiles the race
  // build of its packages again (the livegit step did, 54 s) and repeats any delegated JS file.
  const delegated = runs;
  assert.equal(delegated.length, 1, 'one Go test invocation owns the delegated JS files');
  assert.match(delegated[0], /ZCP_JS_REQUIRED: ['"]?1['"]?/, 'the first invocation requires node and jsdom');
  // Each shard runs its own packages of go list ./..., every package in exactly one shard
  // (test-shard.cjs refuses any other split).
  assert.match(delegated[0], /PACKAGES: \$\{\{ steps\.shard\.outputs\.packages \}\}/);
  assert.match(delegated[0], /go test -race \$PACKAGES -count=1/);
  assert.match(workflow, /go list \.\/\.\.\. \| node \.github\/scripts\/test-shard\.cjs \$\{\{ strategy\.job-total \}\} \$\{\{ matrix\.shard \}\}/);
  for (const dir of ['internal/dataconsole/console/webui', 'internal/content/welcomejs']) {
    const install = workflow.indexOf(`npm ci --prefix ${dir}`);
    assert.ok(install >= 0 && install < workflow.indexOf('go test -race'), `${dir}'s dependencies precede the tests`);
  }
});
