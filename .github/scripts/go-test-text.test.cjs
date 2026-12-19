const assert = require('node:assert/strict');
const test = require('node:test');
const { spawnSync } = require('node:child_process');
const { join } = require('node:path');

const ev = (o) => JSON.stringify(o);
const cli = (lines) => spawnSync(process.execPath, [join(__dirname, 'go-test-text.cjs')],
  { input: lines.join('\n') + '\n', encoding: 'utf8' }).stdout;

// The Test step keeps -json for timings and still shows the plain go test text,
// read line by line from the pipe as the workflow runs it.
test('a failing test shows its whole output, a passing one only its package line', () => {
  const out = cli([
    ev({ Action: 'start', Package: 'p' }),
    ev({ Action: 'run', Package: 'p', Test: 'TestOK' }),
    ev({ Action: 'output', Package: 'p', Test: 'TestOK', Output: '=== RUN   TestOK\n' }),
    ev({ Action: 'output', Package: 'p', Test: 'TestOK', Output: '--- PASS: TestOK (0.00s)\n' }),
    ev({ Action: 'pass', Package: 'p', Test: 'TestOK' }),
    ev({ Action: 'run', Package: 'p', Test: 'TestBad' }),
    ev({ Action: 'output', Package: 'p', Test: 'TestBad', Output: '=== RUN   TestBad\n' }),
    ev({ Action: 'output', Package: 'p', Test: 'TestBad', Output: '    x_test.go:9: want 2, got 3\n' }),
    ev({ Action: 'output', Package: 'p', Test: 'TestBad', Output: '--- FAIL: TestBad (0.00s)\n' }),
    ev({ Action: 'fail', Package: 'p', Test: 'TestBad' }),
    ev({ Action: 'output', Package: 'p', Output: 'FAIL\n' }),
    ev({ Action: 'output', Package: 'p', Output: 'FAIL\tp\t0.01s\n' }),
    ev({ Action: 'fail', Package: 'p' }),
    'go: downloading example.com/m v1.0.0',
  ]);
  assert.equal(out, '=== RUN   TestBad\n    x_test.go:9: want 2, got 3\n--- FAIL: TestBad (0.00s)\nFAIL\nFAIL\tp\t0.01s\ngo: downloading example.com/m v1.0.0\n');
});

test('a test binary that dies mid-test still shows the running test output', () => {
  const out = cli([
    ev({ Action: 'run', Package: 'q', Test: 'TestDies' }),
    ev({ Action: 'output', Package: 'q', Test: 'TestDies', Output: '=== RUN   TestDies\n' }),
    ev({ Action: 'output', Package: 'q', Test: 'TestDies', Output: 'fatal error: concurrent map writes\n' }),
    ev({ Action: 'output', Package: 'q', Output: 'FAIL\tq\t0.02s\n' }),
    ev({ Action: 'fail', Package: 'q' }),
  ]);
  assert.equal(out, '=== RUN   TestDies\nfatal error: concurrent map writes\nFAIL\tq\t0.02s\n');
});
