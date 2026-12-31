package main

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
)

// RP-STOPPED: the list of repositories names the address a repository comes from only while HQ reaches it; breaks: the agent reads from an address HQ was cut off from as if it were current.
// witness: cmd/zcp/repo.go | repo.Origin != nil && !repo.Origin.Stopped() → repo.Origin != nil
func TestRepoList_RPStopped_AStoppedConnectionNamesNoSource(t *testing.T) {
	t.Parallel()
	const url = "https://github.com/acme/app"
	for main, named := range map[string]bool{"copied": true, hq.OriginMainStopped: false} {
		text := repoListText([]hq.MateRepo{{Name: "app", Origin: &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: main}}})
		if strings.Contains(text, url) != named {
			t.Errorf("main %q: %s", main, text)
		}
	}
}
