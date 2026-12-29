package topology

import "strings"

// HQNotNow is whether git said that HQ cannot serve the repository for now and
// the same call passes later: HQ's code is repo_unavailable, or
// storage_unavailable when the object storage did not answer.
func HQNotNow(said string) bool {
	return strings.Contains(said, "repo_unavailable") || strings.Contains(said, "storage_unavailable")
}
