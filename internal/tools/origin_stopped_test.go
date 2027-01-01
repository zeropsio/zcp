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
	suspended := func(string) ([]hq.AppRepo, error) {
		return []hq.AppRepo{{Name: "app", Remote: &hq.RepoRemote{Via: hq.RemoteViaApp}, Connection: connectionSays("suspended", "Suspended", "GitHub suspended the app. An Owner or Admin resumes it.", "")}}, nil
	}
	for _, tc := range []struct {
		name, repo string
		remotes    func(string) ([]hq.AppRepo, error)
		requested  bool
		want       []string
	}{
		{"the repository itself", "app", archived, true, []string{"HQ cannot reach " + url, "a person unarchives it there", "send this same request again", `action="withdraw"`, "parts go to the Draft"}},
		{"the remote unread", "app", nil, true, []string{"a person restores it in Mate"}},
		{"a suspended app", "app", suspended, true, []string{"is kept: GitHub suspended the app. An Owner or Admin resumes it. Tell the person"}},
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
			if !tc.requested && strings.Contains(got.NextActions, "Plan your parts") {
				t.Error("an outstanding reconnect directs work into the stopped repository")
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

// witness: internal/workflow/hq_origin_ask.go | if other.Repo != "" { → if false {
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
	if strings.Contains(got.NextActions, "where the code of web is kept: ") {
		t.Errorf("app's stopped connection reads as web's: %s", got.NextActions)
	}
	reconnect := func() originAnswer {
		answer, err := originAnswerOf(ops.OriginRequest{URL: url, Repo: "app"}, state, hq.Client{}, nil, dir)
		if err != nil {
			t.Fatal(err)
		}
		return answer
	}
	pending := reconnect()
	if pending.Requested == nil {
		t.Fatal("missing reconnect before web records its ask")
	}
	if err := keepOriginAsk(dir, got); err != nil {
		t.Fatal(err)
	}
	if a := reconnect(); a.Asked == nil || a.Asked.Repo != "web" || a.Requested != nil {
		t.Errorf("reconnect ignored web's open ask: %+v", a)
	}
	if err := keepOriginAsk(dir, pending); err == nil {
		t.Error("both interleaved requests recorded the same address")
	}
	for _, name := range []string{"app", "web"} {
		ask, open, err := workflow.ReadHQOriginAsk(dir, name)
		if err != nil || open != (name == "web") || open && ask.URL != url {
			t.Errorf("%s ask = %+v, open %v, error %v", name, ask, open, err)
		}
	}
}

// The connection is made while the first copy runs or main is held back: the
// answer says so and sends nobody to pick a repository that is picked.
//
// witness: internal/tools/mirror.go | github.Stands == hq.GitHubWorks && complete → github.Stands == hq.GitHubWorks || complete
// witness: internal/tools/mirror.go | case origin.Main == "copying": → case origin.Main == "copyings":
// witness: internal/tools/mirror.go | case origin.Main == mainRefused: → case origin.Main == "refusals":
func TestMirror_ORMirror_OnlyCopiedMainEndsTheAsk(t *testing.T) {
	t.Parallel()
	const url = "https://github.com/example/app"
	repos := []hq.AppRepo{{Name: "app", Remote: &hq.RepoRemote{URL: url, Via: hq.RemoteViaApp}}}
	for _, main := range []string{"copying", "refused", "paused", "stopped", "copied", ""} {
		repo := &hq.MateRepo{Name: "app", Origin: &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: main}}
		answer, err := mirrorAnswerOf(ops.MirrorRequest{Repo: "app"}, repos, repo)
		connected := main == "" || main == "copied" || main == "paused"
		if err != nil || (answer.Connected != nil) != connected || (answer.Requested != nil) == connected {
			t.Errorf("main %q: connected %v, requested %v (%v)", main, answer.Connected != nil, answer.Requested != nil, err)
		}
		if own := map[string]string{"copying": "the first copy", "refused": "was held back"}[main]; own != "" && (!strings.Contains(answer.NextActions, own) || strings.Contains(answer.NextActions, "where they pick")) {
			t.Errorf("main %q is answered as a repository still to be picked: %s", main, answer.NextActions)
		}
	}
}

// OR-STOPLINE: Why a repository on GitHub cannot be reached is HQ's own sentence wherever HQ gives one, and zcp's words only without it; breaks: an agent sends the person to unarchive a repository while HQ says the app was removed.
// witness: internal/hq/repos.go | Word: word, Why: cmp.Or(line, r.Remote.unusable(), gitHubStopUnnamed) → Word: word, Why: cmp.Or(r.Remote.unusable(), line, gitHubStopUnnamed)
// witness: internal/hq/repos.go | case origin.Stopped() || r.Remote.InvalidSince != "": → case r.Remote.InvalidSince != "":
// witness: internal/tools/mirror.go | case github.Stands == hq.GitHubStopped: → case github.Stands == hq.GitHubOff:
// witness: internal/tools/mirror.go | case github.Stands == hq.GitHubUnknown: → case github.Stands == hq.GitHubOff:
func TestOriginStopWhy_ORStopLine_PrefersHQsSentence(t *testing.T) {
	t.Parallel()
	const url, line = "https://github.com/example/app", "This GitHub app was deleted on GitHub."
	archived := &hq.RepoRemote{URL: url, Via: hq.RemoteViaApp, InvalidSince: "2026-12-29T10:00:00Z", GitHubState: hq.GitHubArchived}
	mirrored := &hq.RepoRemote{URL: url, Via: hq.RemoteViaApp}
	for _, tc := range []struct {
		name       string
		remote     *hq.RepoRemote
		connection *hq.Connection
		want       string
	}{
		{"HQ says why", archived, connectionSays("app_forgotten", "Removed", line, ""), "This GitHub app was deleted on GitHub"},
		{"a word of tomorrow", mirrored, connectionSays("resting", "Resting", line, ""), "This GitHub app was deleted on GitHub"},
		{"HQ says nothing", archived, nil, "a person unarchives it there"},
		{"HQ says the connection moves", mirrored, connectionSays("catching_up", "Catching up", "Mate sends main.", ""), "a person restores it in Mate"},
	} {
		repos := []hq.AppRepo{{Name: "app", Remote: tc.remote, Connection: tc.connection}}
		why := gitHubOf(func(string) ([]hq.AppRepo, error) { return repos, nil }, "a1", "app", &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: hq.OriginMainStopped}).Say()
		if !strings.Contains(why, tc.want) || strings.HasSuffix(why, ".") {
			t.Errorf("%s: %q, want %q", tc.name, why, tc.want)
		}
		answer, err := mirrorAnswerOf(ops.MirrorRequest{Repo: "app"}, repos, &hq.MateRepo{Name: "app", Origin: &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: hq.OriginMainStopped}})
		if err != nil || answer.Requested == nil || !strings.Contains(answer.NextActions, tc.want) || strings.Contains(answer.NextActions, "where they pick") {
			t.Errorf("%s: the mirror ask is answered %q (%v)", tc.name, answer.NextActions, err)
		}
	}
	refused := connectionSays("content_refused", "Files refused", "Mate could not take in the files.", "")
	suspended := connectionSays("suspended", "Suspended", "GitHub suspended the app.", hq.TurnStructureWriters)
	unclear := connectionSays("unknown", "Connection unclear", "Mate cannot tell whether GitHub still allows access.", "")
	for _, tc := range []struct {
		main       string
		connection *hq.Connection
		want       string
	}{
		{"copying", refused, "Mate could not take in the files"},
		{"copied", suspended, "GitHub suspended the app; an Owner or Admin restores it in Mate"},
		{"copied", unclear, "Mate cannot tell whether GitHub still allows access"},
	} {
		repos := []hq.AppRepo{{Name: "app", Remote: mirrored, Connection: tc.connection}}
		answer, err := mirrorAnswerOf(ops.MirrorRequest{Repo: "app"}, repos, &hq.MateRepo{Name: "app", Origin: &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: tc.main}})
		if err != nil || answer.Connected != nil || !strings.Contains(answer.NextActions, tc.want) || strings.Contains(answer.NextActions, "nobody has to do anything") {
			t.Errorf("main %s, connection %s: %q (%v)", tc.main, tc.connection.Stands.Word, answer.NextActions, err)
		}
	}
	held := []hq.AppRepo{{Name: "app", Remote: mirrored, Connection: connectionSays("held_for_release", "Held", "GitHub is behind until the release ends.", "")}}
	answer, err := mirrorAnswerOf(ops.MirrorRequest{Repo: "app"}, held, &hq.MateRepo{Name: "app", Origin: &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: "refused"}})
	if err != nil || !strings.Contains(answer.NextActions, "GitHub is behind until the release ends") || strings.Contains(answer.NextActions, "GitHub refused main") {
		t.Errorf("a main HQ holds is answered %q (%v)", answer.NextActions, err)
	}
	held[0].Connection = nil
	answer, err = mirrorAnswerOf(ops.MirrorRequest{Repo: "app"}, held, &hq.MateRepo{Name: "app", Origin: &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: "refused"}})
	if err != nil || answer.Requested == nil || strings.Contains(answer.NextActions, "GitHub refused") || !strings.Contains(answer.NextActions, "has not reached GitHub") {
		t.Errorf("a main that did not land, HQ not saying why, is answered %q (%v)", answer.NextActions, err)
	}
}
