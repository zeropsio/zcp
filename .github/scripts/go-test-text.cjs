// Reads `go test -json` on stdin and prints what `go test` prints without
// -json and -v: each package's result line, and the whole output of every
// failing test; a passing test's output is dropped. A line that is not JSON
// (a toolchain message) is printed as it came.
const readline = require('node:readline');

function goTestText(lines, write) {
  const held = new Map();
  for (const line of lines) {
    let e;
    try { e = JSON.parse(line); } catch { write(line + '\n'); continue; }
    if (!e || typeof e !== 'object') { write(line + '\n'); continue; }
    if (!e.Test) {
      if (typeof e.Output === 'string') write(e.Output);
      continue;
    }
    const key = (e.Package || '') + ' ' + e.Test;
    if (e.Action === 'output') held.set(key, (held.get(key) || '') + e.Output);
    else if (e.Action === 'fail') { write(held.get(key) || ''); held.delete(key); }
    else if (e.Action === 'pass' || e.Action === 'skip') held.delete(key);
  }
}

if (require.main === module) {
  const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
  rl.on('line', (l) => goTestText([l], (s) => process.stdout.write(s)));}

module.exports = { goTestText };
