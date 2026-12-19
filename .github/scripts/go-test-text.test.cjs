const assert = require('node:assert/strict');
const test = require('node:test');
const { goTestText } = require('./go-test-text.cjs');

const ev = (o) => JSON.stringify(o);

// The Test step keeps -json for timings and still shows the plain go test text.
test('a failing test shows its whole output, a passing one only its package line', () => {
  const lines = [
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
  ];
  let out = '';
  goTestText(lines, (s) => { out += s; });
  assert.equal(out, '=== RUN   TestBad\n    x_test.go:9: want 2, got 3\n--- FAIL: TestBad (0.00s)\nFAIL\nFAIL\tp\t0.01s\ngo: downloading example.com/m v1.0.0\n');
});
