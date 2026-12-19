"use strict";
// Runs every *.dom.test.js in this one node process, one file after another:
// jsdom loads once instead of once per file (42 node processes cost some 180 s
// of CPU in CI). A file that exports its main runs here; a file that does not
// (harness-completion, which checks how a process drains) runs as its own
// process. The first failure ends the run, naming its file: a failed file can
// leave work pending that would hide a later file's stall.
const fs = require("node:fs");
const path = require("node:path");
const { spawnSync } = require("node:child_process");

async function run() {
  const files = fs.readdirSync(__dirname).filter((f) => f.endsWith(".dom.test.js")).sort();
  if (files.length === 0) throw new Error("no *.dom.test.js in " + __dirname);
  for (const f of files) {
    const file = path.join(__dirname, f);
    // Read before require: requiring a file that does not export its main
    // would run it here as well as in its own process.
    const exportsMain = /module\.exports\s*=\s*main\b/.test(fs.readFileSync(file, "utf8"));
    if (exportsMain) {
      const main = require(file);
      if (typeof main !== "function") {
        console.error("FAIL " + f + ": module.exports is not its main function");
        process.exit(1);
      }
      try {
        await main();
      } catch (e) {
        console.error("FAIL " + f + ": " + (e && e.stack ? e.stack : e));
        process.exit(1);
      }
      continue;
    }
    const child = spawnSync(process.execPath, [file], { cwd: __dirname, encoding: "utf8" });
    process.stdout.write(child.stdout || "");
    if (child.status !== 0) {
      console.error("FAIL " + f + " (own process, exit " + child.status + "): " + (child.stderr || child.error || ""));
      process.exit(1);
    }
  }
  console.log("domtest: " + files.length + " files OK");
  process.exit(0);
}

run().catch((e) => { console.error(e && e.stack ? e.stack : e); process.exit(1); });
