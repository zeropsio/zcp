# How a deploy ends, as each door tells it

One line per sentence; its `Test*` is in `deploy_end_test.go`.

- DE-CAUSE — A deploy that failed is told with the class of the phase that failed and that phase's log by every door, and a cancelled one with no class. Breaks: after a failed migration the agent searches a build log where nothing failed.
- DE-WHY — A failed build is told with its log's last lines and the one that names the cause, however far above them it stands. Breaks: the agent reads a package manager's manual and guesses.
- DE-LEFT — A deploy from the person's machine that failed names what git ignores and it did not send, with what to do. Breaks: the build looks for a file that never left the machine, and the agent reads only the build's words.
- DE-TABLE — For each way a deploy can end, every door that sends code or puts a version up answers and records what `testdata/deploy_ends.jsonl` stores, also when another zcp took it up. Breaks: the same failed migration is told as a failed build by one door and as a lost connection by the next.
