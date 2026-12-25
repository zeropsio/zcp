package topology

import "strings"

// HQNotNow is whether git said that HQ cannot serve the repository for now and
// the same call passes later: HQ puts its code repo_unavailable before its
// words.
func HQNotNow(said string) bool {
	return strings.Contains(said, "repo_unavailable")
}
