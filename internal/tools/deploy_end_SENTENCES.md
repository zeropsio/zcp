# How a deploy ends, as each door tells it

One line per sentence; its `Test*` is in `deploy_end_test.go`.

- DE-TABLE — For each way a deploy can end, every door that sends code or puts a version up answers and records what `testdata/deploy_ends.jsonl` stores, also when another zcp took it up. Breaks: the same failed migration is told as a failed build by one door and as a lost connection by the next.
