package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A stopped connection releases its address, but an open ask still prevents a duplicate.
// witness: internal/hq/self.go | o.Main == OriginMainStopped → o.Main == ""
func TestOriginRequest_ORStopped_TheAskStaysUntilAPersonReconnects(t *testing.T) {
	t.Parallel()
	const url = "https://github.com/acme/app"
	app := "a1"
	state := hq.NewMateState(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{
		{Name: "app", Origin: &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: hq.OriginMainStopped}}, {Name: "web"},
	}})
	archived := func(string) ([]hq.AppRepo, error) {
		return []hq.AppRepo{{Name: "app", Remote: &hq.RepoRemote{Via: hq.RemoteViaApp, GitHubState: hq.GitHubArchived, InvalidSince: "2026-12-29T10:00:00Z"}}}, nil
	}
	for _, tc := range []struct {
		name, repo string
		remotes    func(string) ([]hq.AppRepo, error)
		requested  bool
		want       []string
	}{
		{"the repository itself", "app", archived, true, []string{"HQ cannot reach " + url, "a person unarchives it there", "send this same request again", `action="withdraw"`, "parts go to the Draft"}},
		{"the remote unread", "app", nil, true, []string{"a person reconnects it in Mate"}},
		{"another repository", "web", archived, false, []string{`repository "app", is open`, `action="withdraw"`, `repo="app"`, "ask again"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			if err := workflow.RecordHQOriginAsk(stateDir, workflow.HQOriginAsk{URL: url, Repo: "app"}); err != nil {
				t.Fatal(err)
			}
			got, err := originAnswerOf(ops.OriginRequest{URL: url, Repo: tc.repo}, state, hq.Client{}, tc.remotes, stateDir)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.requested && (got.Asked == nil || got.Asked.Repo != "app") {
				t.Error("missing the open ask for app")
			}
			if got.Connected != nil || (got.Requested != nil) != tc.requested {
				t.Errorf("answer = %+v, want requested %v and never connected", got, tc.requested)
			}
			for _, want := range tc.want {
				if !strings.Contains(got.NextActions, want) {
					t.Errorf("next actions lack %q: %s", want, got.NextActions)
				}
			}
			if err := keepOriginAsk(stateDir, got); err != nil {
				t.Fatal(err)
			}
			if _, open, _ := workflow.ReadHQOriginAsk(stateDir, "app"); !open {
				t.Error("the ask ended while HQ cannot reach the repository")
			}
		})
	}
}

// OR-OTHERMAIN — A request for an address that is the repository's origin on
// GitHub is answered as connected, and its ask ends, at every word HQ says of
// main but stopped, and from an HQ that says none.
// witness: internal/hq/self.go | o.Main == OriginMainStopped → o.Main != ""
func TestOriginRequest_OROtherMain_IsConnected(t *testing.T) {
	t.Parallel()
	const url = "https://github.com/acme/app"
	for _, main := range []string{"", "copying", "refused", "paused", "copied"} {
		t.Run("main "+main, func(t *testing.T) {
			t.Parallel()
			app, stateDir := "a1", t.TempDir()
			if err := workflow.RecordHQOriginAsk(stateDir, workflow.HQOriginAsk{URL: url, Repo: "app"}); err != nil {
				t.Fatal(err)
			}
			state := hq.NewMateState(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "app", Origin: &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: main}}}})
			got, err := originAnswerOf(ops.OriginRequest{URL: url, Repo: "app"}, state, hq.Client{}, nil, stateDir)
			if err != nil {
				t.Fatal(err)
			}
			if got.Connected == nil {
				t.Fatalf("answer = %+v, want connected", got)
			}
			if err := keepOriginAsk(stateDir, got); err != nil {
				t.Fatal(err)
			}
			if _, open, _ := workflow.ReadHQOriginAsk(stateDir, "app"); open {
				t.Error("a connected answer left the ask open")
			}
		})
	}
}

// witness: internal/tools/origin.go | if holder == "" && originSelects(repo.Origin, req.URL) { → if holder == "" {
func TestOriginRequest_ORReused_AnotherRepositoryCanAskAfterWithdrawal(t *testing.T) {
	t.Parallel()
	const url = "https://github.com/example/app"
	app, dir := "a1", t.TempDir()
	state := hq.NewMateState(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "app", Origin: &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: hq.OriginMainStopped}}, {Name: "web"}}})
	if err := workflow.RecordHQOriginAsk(dir, workflow.HQOriginAsk{URL: url, Repo: "app"}); err != nil {
		t.Fatal(err)
	}
	if err := endOriginAsks(dir, ops.OriginWithdrawal{URL: url, Repo: "app"}); err != nil {
		t.Fatal(err)
	}
	got, err := originAnswerOf(ops.OriginRequest{URL: url, Repo: "web"}, state, hq.Client{}, nil, dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Requested == nil || got.Requested.Origin.Repo != "web" || got.Asked != nil || got.Connected != nil {
		t.Fatalf("expected a fresh request for web, got asked=%+v connected=%+v", got.Asked, got.Connected)
	}
}
