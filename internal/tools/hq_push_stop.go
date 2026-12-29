package tools

import (
	"strings"

	"github.com/zeropsio/zcp/internal/topology"
)

// afterPushStop is next, the sentence that sends a call again. When said, what
// git answered the call's push, is a refusal for good
// (topology.HQPushStopped), what makes the push pass comes first.
func afterPushStop(said, next string) string {
	stop, stopped := topology.HQPushStopped(said)
	if !stopped {
		return next
	}
	return stop.Way + " Then " + strings.ToLower(next[:1]) + next[1:]
}
