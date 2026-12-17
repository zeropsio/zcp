package devsup

import (
	"strconv"
	"strings"
)

// oomKilled is whether exit was an out-of-memory kill: a SIGKILL while the
// cgroup's oom_kill count, which counts the kills of its own processes,
// rose from before (read at the start) to after (read at the exit). Both
// reads must have answered.
func oomKilled(exit *Exit, before, after int64, read bool) bool {
	return read && exit != nil && exit.Signal == "SIGKILL" && after > before
}

// oomKillsIn is the oom_kill count of a cgroup v2 memory.events file.
func oomKillsIn(events []byte) (int64, bool) {
	for line := range strings.SplitSeq(string(events), "\n") {
		if v, ok := strings.CutPrefix(line, "oom_kill "); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}
