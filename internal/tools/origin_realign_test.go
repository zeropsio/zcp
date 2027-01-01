package tools

import (
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/testhttp"
)

// OR-REALIGN — The answer that an asked GitHub address already is the
// repository's origin carries the realignment when HQ's remote of it, read
// then, says GitHub's default branch and HQ's main diverged; in step, kept
// in Mate or unread, it carries none, and an unread one points at develop's
// start.
// witness: internal/tools/origin.go | if r.Name == repo && r.Remote.DivergedSince != "" { → if false {
func TestOriginAnswer_ORRealign_ConnectedCarriesTheRealignment(t *testing.T) {
	t.Parallel()
	hqc, err := hq.Open(testhttp.Own(t), hq.Identity{Origin: "https://hq.example", Key: "k", ProjectID: "p1", OrgID: "org"})
	if err != nil {
		t.Fatal(err)
	}
	const url = "https://github.com/acme/later"
	diverged := []hq.AppRepo{{Name: "app", Remote: &hq.RepoRemote{URL: url, Via: hq.RemoteViaApp, DivergedSince: "2026-12-12T14:47:58.000Z"}}}
	inStep := []hq.AppRepo{{Name: "app", Remote: &hq.RepoRemote{URL: url, Via: hq.RemoteViaApp}}}
	other := []hq.AppRepo{{Name: "web", Remote: diverged[0].Remote}}
	stopped := []hq.AppRepo{{Name: "app", Remote: diverged[0].Remote, Connection: connectionSays("suspended", "Suspended", "GitHub suspended the app.", hq.TurnStructureWriters)}}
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
		{"stopped", hq.OriginOnGitHub, read(stopped, nil), "GitHub suspended the app; an Owner or Admin restores it in Mate"},
		{"unread", hq.OriginOnGitHub, read(nil, errors.New("unavailable")), "start develop"},
		{"no read", hq.OriginOnGitHub, nil, ""},
	}
	for _, tt := range tests {
		got, _ := connectedGitHub(hqc, tt.remotes, "a1", "app", &hq.RepoOrigin{URL: url, Mode: tt.mode}, route, mergeGuidance{known: true})
		if tt.want == "" && got != "" || tt.want != "" && !strings.Contains(got, tt.want) {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

// OR-REFWORKS — The connected answer for a branch or tag names the fetch from GitHub only while GitHub answers one, also where refused files hold merging, which it says, else that it can be asked for again; breaks: the agent runs a fetch GitHub refuses and reports a missing branch.
// witness: internal/hq/repos.go | a.Stands == GitHubWorks || a.Word == "content_refused" → a.Stands == GitHubWorks
// witness: internal/tools/origin.go | if !works && req.Ref != "" { → if works && req.Ref == "" {
func TestOriginAnswer_ORRefWorks_AFetchOnlyWhileItWorks(t *testing.T) {
	t.Parallel()
	const url = "https://github.com/acme/later"
	app := "a1"
	state := hq.NewMateState(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "app", Origin: &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: "copied"}}}})
	for word, works := range map[string]bool{"in_step": true, "content_refused": true, "suspended": false, "unknown": false} {
		remotes := func(string) ([]hq.AppRepo, error) {
			return []hq.AppRepo{{Name: "app", Remote: &hq.RepoRemote{URL: url, Via: hq.RemoteViaApp}, Connection: connectionSays(word, "x", "A sentence.", "")}}, nil
		}
		got, err := originAnswerOf(ops.OriginRequest{URL: url, Repo: "app", Ref: "next"}, state, hq.Client{}, remotes, t.TempDir())
		if err != nil || got.Connected == nil {
			t.Fatalf("%s: %+v, %v", word, got, err)
		}
		if strings.Contains(got.NextActions, "fetch "+url) != works || strings.Contains(got.NextActions, "again once its GitHub connection works") == works {
			t.Errorf("%s: works %v, said %s", word, works, got.NextActions)
		}
		if strings.Contains(got.NextActions, "Merging waits: A sentence.") != (word == "content_refused") {
			t.Errorf("%s: whether merging waits reads %s", word, got.NextActions)
		}
		other, err := originAnswerOf(ops.OriginRequest{URL: url, Repo: "web", Ref: "next"}, state, hq.Client{}, remotes, t.TempDir())
		if err != nil || strings.Contains(other.NextActions, "fetch "+url) != works || strings.Contains(other.NextActions, "again once its GitHub connection works") == works {
			t.Errorf("%s, the address is another repository's: works %v, said %s, %v", word, works, other.NextActions, err)
		}
		if !works && strings.Contains(got.NextActions+other.NextActions, "origin/main") {
			t.Errorf("%s: work is started from main in place of the branch asked for: %s / %s", word, got.NextActions, other.NextActions)
		}
	}
	unread := func(string) ([]hq.AppRepo, error) { return nil, errors.New("timed out") }
	got, err := originAnswerOf(ops.OriginRequest{URL: url, Repo: "app", Ref: "next"}, state, hq.Client{}, unread, t.TempDir())
	if err != nil || got.Connected == nil || got.Connected.Origin.Ref != "next" || strings.Contains(got.NextActions, "origin/main") || !strings.Contains(got.NextActions, `Ask for "next" again`) {
		t.Errorf("the list of repositories unread: %+v, %v", got, err)
	}
}
