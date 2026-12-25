package topology

import "strings"

// HQNotNow is whether git said that HQ cannot serve the repository for now and
// the same call passes later: HQ puts its code repo_unavailable before its
// words, and an HQ from before the code says only that its Git workspace has
// no room.
func HQNotNow(said string) bool {
	said = strings.ToLower(said)
	return strings.Contains(said, "repo_unavailable") || strings.Contains(said, "git workspace is")
}
