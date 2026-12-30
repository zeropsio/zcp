# How a deploy ends, as each door tells it

One line per sentence; its `Test*` is in `deploy_end_test.go` or `deploy_ends_test.go`.

- DE-CAUSE — A deploy that failed is told with the class of the phase that failed and that phase's log by every door, and a cancelled one with no class. Breaks: after a failed migration the agent searches a build log where nothing failed.
- DE-WHY — A failed build is told with its log's last lines and the one that names the cause, however far above them it stands. Breaks: the agent reads a package manager's manual and guesses.
- DE-LEFT — A deploy from the person's machine that failed names what git ignores and it did not send, with what to do. Breaks: the build looks for a file that never left the machine, and the agent reads only the build's words.
- DE-TABLE — For each way a deploy can end, every door that sends code or puts a version up answers and records what `testdata/deploy_ends.jsonl` stores, also when another zcp took it up. Breaks: the same failed migration is told as a failed build by one door and as a lost connection by the next.
- DE-MIXED — One call that sends several services tells each one's end, and a build that still runs is no failure of the call. Breaks: "1 failed" of a service whose build lands a minute later.
- DE-PUSHED — A push whose services end differently names the failed one with its cause, and the one not seen as not known, in whatever order they are named. Breaks: the first service's silence hides the second's failure.
- DE-SUPERVISOR — A dev server whose redeploy still builds is answered as waiting, not as failed. Breaks: the agent fixes a dev setup that has nothing wrong.
- DE-KEPT — A deploy that a zcp of the version before began is told and marked by this one. Breaks: an update of zcp loses the deploy it met.
- DE-PUTLOST — After a lost answer, the deploy follows its process or stays open in the session for `record-deploy`. Breaks: the agent asks for the same rollback again while the first one runs.
- DE-PUTUNSAVED — If the session holds no attempt after a lost answer, recovery checks the requested version in the service's events. Breaks: the newest build passes for a successful rollback.
- DE-ADDRESS — A service's first deploy brings its public address also when Zerops shows the version's port only a moment after the build ended, and a version without an HTTP port holds the answer 5 s at most. Breaks: the person gets a running page with no address and no word why.
