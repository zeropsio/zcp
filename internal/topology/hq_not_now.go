package topology

import (
	"regexp"
	"strconv"
	"strings"
)

// HQNotNow is whether git said that HQ cannot serve the repository for now and
// the same call passes later: HQ's code is repo_unavailable, or
// storage_unavailable when the object storage did not answer.
func HQNotNow(said string) bool {
	return strings.Contains(said, "repo_unavailable") || strings.Contains(said, "storage_unavailable")
}

// HQStorageFull is HQ's count, in bytes, for a push that does not fit under the
// repository's limit. Proposed is what the repository would hold with the push.
type HQStorageFull struct{ Used, Proposed, Limit int64 }

var hqStorageLimitPattern = regexp.MustCompile(`storage_limit used_bytes=(\d+) proposed_bytes=(\d+) limit_bytes=(\d+)`)

// HQStorageLimit is HQ's refusal of a push for the repository's limit, the
// first one that git said; false when the code or one of its figures is missing.
func HQStorageLimit(said string) (full HQStorageFull, ok bool) {
	match := hqStorageLimitPattern.FindStringSubmatch(said)
	if match == nil {
		return HQStorageFull{}, false
	}
	var figures [3]int64
	for i := range figures {
		figure, err := strconv.ParseInt(match[i+1], 10, 64)
		if err != nil {
			return HQStorageFull{}, false
		}
		figures[i] = figure
	}
	return HQStorageFull{Used: figures[0], Proposed: figures[1], Limit: figures[2]}, true
}
