// Reads `go test -json` on stdin and prints what `go test` prints without
// -json and -v: each package's result line, and the whole output of every
// failing test; a passing test's output is dropped. A test binary that dies
// (os.Exit, a fatal error, the -timeout panic) ends its package with a fail
// before its running tests end: their held output is printed then. A line that
// is not JSON (a toolchain message) is printed as it came.
const readline = require('node:readline');

// goTestText returns the reader of one stream: call it with each line in turn.
function goTestText(write) {
  const held = new Map(); // package -> test -> output
  return (line) => {
    let e;
    try { e = JSON.parse(line); } catch { write(line + '\n'); return; }
    if (!e || typeof e !== 'object') { write(line + '\n'); return; }
    const pkg = e.Package || '';
    if (!held.has(pkg)) held.set(pkg, new Map());
    const tests = held.get(pkg);
    if (!e.Test) {
      // The package's FAIL lines come before its fail event: what its tests
      // still hold goes first.
      if (e.Action === 'fail' || /^FAIL(\s|$)/.test(e.Output || '')) { for (const out of tests.values()) write(out); tests.clear(); }
      if (typeof e.Output === 'string') write(e.Output);
      return;
    }
    if (e.Action === 'output') tests.set(e.Test, (tests.get(e.Test) || '') + e.Output);
    else if (e.Action === 'fail') { write(tests.get(e.Test) || ''); tests.delete(e.Test); }
    else if (e.Action === 'pass' || e.Action === 'skip') tests.delete(e.Test);
  };
}

if (require.main === module) {
  const read = goTestText((s) => process.stdout.write(s));
  readline.createInterface({ input: process.stdin, crlfDelay: Infinity }).on('line', read);
}

module.exports = { goTestText };
