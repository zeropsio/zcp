package tools

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
)

// OR-REALIGN — The answer that an asked GitHub address already is the
// repository's origin carries the realignment when HQ's remote of it, read
// then, says GitHub's default branch and HQ's main diverged; in step, kept
// in Mate or unread, it carries none, and an unread one points at develop's
// start.
// witness: internal/tools/origin.go | if r.Name == repo && r.Remote != nil && r.Remote.Via == hq.RemoteViaApp && r.Remote.DivergedSince != "" { → if false {
func TestOriginAnswer_ORRealign_ConnectedCarriesTheRealignment(t *testing.T) {
	t.Parallel()
	hqc, err := hq.Open(http.DefaultClient, hq.Identity{Origin: "https://hq.example", Key: "k", ProjectID: "p1", OrgID: "org"})
	if err != nil {
		t.Fatal(err)
	}
	const url = "https://github.com/acme/later"
	diverged := []hq.AppRepo{{Name: "app", Remote: &hq.RepoRemote{URL: url, Via: hq.RemoteViaApp, DivergedSince: "2026-12-12T14:47:58.000Z"}}}
	inStep := []hq.AppRepo{{Name: "app", Remote: &hq.RepoRemote{URL: url, Via: hq.RemoteViaApp}}}
	other := []hq.AppRepo{{Name: "web", Remote: diverged[0].Remote}}
	read := func(repos []hq.AppRepo, err error) func(string) ([]hq.AppRepo, error) {
		return func(string) ([]hq.AppRepo, error) { return repos, err }
	}
	route := repoRoute{pool: "apppool"}
	const command = "merge --allow-unrelated-histories refs/remotes/hq/main"
	tests := []struct {
		name    string
		mode    string
		remotes func(string) ([]hq.AppRepo, error)
		want    string
	}{
		{"kept on GitHub, diverged", hq.OriginOnGitHub, read(diverged, nil), command},
		{"kept on GitHub, in step", hq.OriginOnGitHub, read(inStep, nil), ""},
		{"another repository diverged", hq.OriginOnGitHub, read(other, nil), ""},
		{"kept in Mate", hq.OriginFollowed, read(diverged, nil), ""},
		{"unread", hq.OriginOnGitHub, read(nil, errors.New("unavailable")), "start develop"},
		{"no read", hq.OriginOnGitHub, nil, ""},
	}
	for _, tt := range tests {
		got := connectedRealignment(hqc, tt.remotes, "a1", "app", tt.mode, route, mergeGuidance{known: true})
		if tt.want == "" && got != "" || tt.want != "" && !strings.Contains(got, tt.want) {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}
