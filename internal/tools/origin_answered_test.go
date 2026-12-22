package tools

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/workflow"
)

// OR-ANSWERED — The Mate's tell that the person answered an origin ask
// outside GitHub ends zcp's open ask of that address and keeps the answer,
// so a plan the ask held, or whose task names the address (in a bootstrap
// started after the answer too), goes on while HQ records no origin; the
// answer outlives the agent's withdrawal, before or after the tell, the
// repository may be any HQ name, and a self-hosted address named with .git
// counts; the same tell again ends nothing and is no error, a GitHub address
// is refused (HQ's record ends that ask), and an open ask of another address
// stays open.
// witness: internal/tools/origin_answered.go | if err := workflow.EndHQOriginAsk(stateDir, ask.Repo); err != nil { → if err := error(nil); err != nil {
// witness: internal/tools/pooled_part.go | if l.At.Before(since) && !l.Answered { → if l.At.Before(since) {
// witness: internal/workflow/hq_origin_ask.go | answered = answered || l.Answered → answered = answered && l.Answered
// witness: internal/tools/pooled_part.go | if topology.SameRepoURL(l.URL, a.URL) { → if false {
func TestOrigin_ORAnswered_TheMatesAnswerEndsTheAskOutsideGitHub(t *testing.T) {
	t.Parallel()
	const gitlab = "https://gitlab.com/acme/shop"
	unanswered := stateReadRepos{read: hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: "app"}}})}
	withdraw := func(t *testing.T, stateDir, repo, url string) {
		t.Helper()
		if err := letGoOf(stateDir, workflow.HQOriginAsk{URL: url, Repo: repo}, false); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name     string
		repo     string
		asked    string
		told     string
		task     string
		before   func(t *testing.T, stateDir string)
		after    func(t *testing.T, stateDir string)
		refused  string
		ended    bool
		openLeft bool
		goesOn   bool
	}{
		{name: "kept in Mate outside GitHub", asked: gitlab, told: gitlab + ".git", ended: true, goesOn: true},
		{name: "withdrawn after the answer", asked: gitlab, told: gitlab, ended: true, goesOn: true,
			after: func(t *testing.T, d string) { t.Helper(); withdraw(t, d, "app", gitlab) }},
		{name: "withdrawn before the tell", told: gitlab, goesOn: true,
			before: func(t *testing.T, d string) { t.Helper(); withdraw(t, d, "app", gitlab) }},
		{name: "an HQ name with a hyphen", repo: "shop-api", asked: gitlab, told: gitlab, ended: true, goesOn: true},
		{name: "self-hosted, named with .git", asked: "https://git.example.com/acme/shop", told: "https://git.example.com/acme/shop",
			task: "Bring in the code from https://git.example.com/acme/shop.git", ended: true, goesOn: true},
		{name: "on GitHub", asked: "https://github.com/acme/shop", told: "https://github.com/acme/shop", refused: originAnsweredOnGitHub, openLeft: true},
		{name: "another address asked", asked: "https://gitlab.com/acme/other", told: gitlab, refused: originAnsweredAskDiffers, openLeft: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			repo := tt.repo
			if repo == "" {
				repo = "app"
			}
			if tt.asked != "" {
				if err := workflow.RecordHQOriginAsk(stateDir, workflow.HQOriginAsk{URL: tt.asked, Repo: repo}); err != nil {
					t.Fatal(err)
				}
			}
			if tt.before != nil {
				tt.before(t, stateDir)
			}
			got, err := OriginAnswered(stateDir, tt.told, repo)
			var refusal *OriginAnsweredRefusalError
			if tt.refused != "" {
				if !errors.As(err, &refusal) || refusal.Code != tt.refused {
					t.Fatalf("err = %v, want refusal %s", err, tt.refused)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got.Ended != tt.ended || got.Repo != repo {
				t.Errorf("answer %+v, want ended %v of %s", got, tt.ended, repo)
			}
			if again, err := OriginAnswered(stateDir, tt.told, repo); tt.refused == "" && (err != nil || again.Ended) {
				t.Errorf("told again: %+v, %v; want ended false and no error", again, err)
			}
			if tt.after != nil {
				tt.after(t, stateDir)
			}
			if _, open, _ := workflow.ReadHQOriginAsk(stateDir, repo); open != tt.openLeft {
				t.Fatalf("the ask open = %v, want %v", open, tt.openLeft)
			}
			if !tt.goesOn {
				return
			}
			if err := awaitOriginAnswer(stateDir, unanswered, "app-1/"+repo, repo); err != nil {
				t.Errorf("the plan is still held by the ask: %v", err)
			}
			task := tt.task
			if task == "" {
				task = "Bring in the code from " + tt.told
			}
			named := repositoryAddresses(task)
			if len(named) == 0 {
				t.Fatalf("the task %q names no address", task)
			}
			later := time.Now().Add(time.Minute) // a bootstrap started after the answer
			if err := originNamedFirst(stateDir, unanswered, repo, named, later); err != nil {
				t.Errorf("the plan naming %s is still held: %v", tt.told, err)
			}
		})
	}
}

// OR-ONCE — An origin ask outside GitHub the person already answered asks
// nothing and goes on with the stored answer.
// witness: internal/tools/origin.go | 	if answered { → 	if answered && false {
// witness: internal/tools/origin.go | return l.Answered && l.Ref == req.Ref && topology.SameRepoURL(l.URL, req.URL) → return l.Ref == req.Ref && topology.SameRepoURL(l.URL, req.URL)
// witness: internal/tools/origin.go | return l.Answered && l.Ref == req.Ref && topology.SameRepoURL(l.URL, req.URL) → return l.Answered && topology.SameRepoURL(l.URL, req.URL)
// witness: internal/tools/origin.go | 		return workflow.EndHQOriginAsk(stateDir, req.Repo) → 		return nil
// witness: internal/workflow/hq_origin_ask.go | if withdrawn && l.Answered { → if withdrawn && l.Answered && false {
func TestOrigin_OROnce_AnAnsweredAskIsNotAskedAgain(t *testing.T) {
	t.Parallel()
	const gitlab = "https://gitlab.com/acme/shop"
	app := "a1"
	state := hq.NewMateState(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "app"}, {Name: "docs"}}})
	for _, tc := range []struct {
		name      string
		withdrawn bool
		then      *workflow.HQOriginAsk // an ask withdrawn after the answer
		again     ops.OriginRequest
		asks      bool
	}{
		{name: "the same ask", again: ops.OriginRequest{URL: gitlab, Repo: "app"}},
		{name: "another branch", again: ops.OriginRequest{URL: gitlab, Repo: "app", Ref: "develop"}, asks: true},
		{name: "another repository", again: ops.OriginRequest{URL: gitlab, Repo: "docs"}, asks: true},
		{name: "the same ask, another branch's withdrawn since", then: &workflow.HQOriginAsk{URL: gitlab, Repo: "app", Ref: "develop"},
			again: ops.OriginRequest{URL: gitlab, Repo: "app"}},
		{name: "another branch, its ask withdrawn", then: &workflow.HQOriginAsk{URL: gitlab, Repo: "app", Ref: "develop"},
			again: ops.OriginRequest{URL: gitlab, Repo: "app", Ref: "develop"}, asks: true},
		{name: "withdrawn, never answered", withdrawn: true, again: ops.OriginRequest{URL: gitlab, Repo: "app"}, asks: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			ask := workflow.HQOriginAsk{URL: gitlab, Repo: "app"}
			if err := workflow.RecordHQOriginAsk(dir, ask); err != nil {
				t.Fatal(err)
			}
			if tc.withdrawn {
				if err := letGoOf(dir, ask, true); err != nil {
					t.Fatal(err)
				}
			} else if _, err := OriginAnswered(dir, gitlab, "app"); err != nil {
				t.Fatal(err)
			}
			if tc.then != nil {
				if err := letGoOf(dir, *tc.then, true); err != nil {
					t.Fatal(err)
				}
			}
			got, err := originAnswerOf(tc.again, state, hq.Client{}, nil, dir)
			if err != nil {
				t.Fatal(err)
			}
			if asks := got.Requested != nil; asks != tc.asks || (got.Answered != nil) == tc.asks {
				t.Fatalf("answer = %+v, want asked %v", got, tc.asks)
			}
			if tc.asks {
				return
			}
			if want := "go on with it now and never ask them again"; !strings.Contains(got.NextActions, want) {
				t.Errorf("next actions lack %q: %s", want, got.NextActions)
			}
			// An ask an older zcp opened again would hold the birth.
			if err := workflow.RecordHQOriginAsk(dir, ask); err != nil {
				t.Fatal(err)
			}
			if err := keepOriginAsk(dir, got); err != nil {
				t.Fatal(err)
			}
			if _, open, err := workflow.ReadHQOriginAsk(dir, "app"); err != nil || open {
				t.Errorf("the ask open = %v (%v), want it ended", open, err)
			}
		})
	}
}
