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

// OR-ONCE — An address outside GitHub is asked about at no time: zcp records
// it as kept in Mate for the repository, with the branch or tag named, ends an
// open ask of it, and names the repository it already comes into instead of a
// second one; the address requested last is the one that comes in, and an open
// ask of another address is named. The agent's withdrawal, with the repository
// or without it, takes back what zcp recorded, and the person's answer stays.
// witness: internal/tools/origin.go | 		if err := workflow.RecordHQOriginKept( → 		if err := workflow.RecordHQOriginAsk(
// witness: internal/tools/origin.go | 		if !k.Unasked { → 		if true {
// witness: internal/tools/origin.go | (k.Unasked || slices.ContainsFunc(repos, → (!k.Unasked || slices.ContainsFunc(repos,
// witness: internal/tools/origin.go | if open && other.URL != "" && → if open && other.URL == "" &&
// witness: internal/workflow/hq_origin_ask.go | if l.URL != ask.URL && !topology.SameRepoURL(l.URL, ask.URL) { → if l.URL != ask.URL {
// witness: internal/tools/origin.go | 		return workflow.EndHQOriginAsk(stateDir, req.Repo) → 		return nil
// witness: internal/workflow/hq_origin_ask.go | if l.Answered && topology.SameRepoURL(l.URL, url) { → if false {
// witness: internal/workflow/hq_origin_ask.go | unasked = unasked && (!l.Answered || l.Unasked) → unasked = unasked && true
// witness: internal/workflow/hq_origin_ask.go | 		if withdrawn && l.Unasked { → 		if false {
func TestOrigin_OROnce_AnAnsweredAskIsNotAskedAgain(t *testing.T) {
	t.Parallel()
	const gitlab, other = "https://gitlab.com/acme/shop", "https://codeberg.org/acme/other"
	app := "a1"
	state := hq.NewMateState(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "app"}, {Name: "docs"}}})
	personFor := func(repo string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			t.Helper()
			if _, err := OriginAnswered(dir, gitlab, repo); err != nil {
				t.Fatal(err)
			}
		}
	}
	person := personFor("app")
	request := func(t *testing.T, dir, url, repo, ref string) originAnswer {
		t.Helper()
		got, err := originAnswerOf(ops.OriginRequest{URL: url, Repo: repo, Ref: ref}, state, hq.Client{}, nil, dir)
		if err != nil {
			t.Fatal(err)
		}
		if got.Requested != nil {
			t.Fatalf("asked the person: %+v", got)
		}
		if err := keepOriginAsk(dir, got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	for _, tc := range []struct {
		name      string
		before    func(*testing.T, string)
		repo, ref string
		into      string // the repository the address already comes into
		withdraw  ops.OriginWithdrawal
		kept      bool
	}{
		{name: "the first request", repo: "app", kept: true},
		{name: "with its branch", repo: "app", ref: "develop", kept: true},
		{name: "the person answered an older zcp's card", before: person, repo: "app", kept: true},
		{name: "another branch than the person answered", before: person, repo: "app", ref: "develop", kept: true},
		{name: "another repository than zcp recorded", repo: "docs", into: "app",
			before: func(t *testing.T, dir string) { t.Helper(); request(t, dir, gitlab, "app", "") }},
		{name: "another repository than the person answered", before: person, repo: "docs", into: "app"},
		{name: "the person answered for a repository HQ no longer has", before: personFor("gone"), repo: "app", kept: true},
		{name: "another address requested in between", repo: "app", kept: true, before: func(t *testing.T, dir string) {
			t.Helper()
			request(t, dir, gitlab, "app", "")
			request(t, dir, other, "app", "")
		}},
		{name: "withdrawn", repo: "app", withdraw: ops.OriginWithdrawal{URL: gitlab, Repo: "app"}},
		{name: "withdrawn without its repository", repo: "app", withdraw: ops.OriginWithdrawal{URL: gitlab}},
		{name: "withdrawn in other letters", repo: "app", withdraw: ops.OriginWithdrawal{URL: "https://gitlab.com/Acme/Shop", Repo: "app"}},
		{name: "the person's answer, withdrawn without its repository", before: person, repo: "app", withdraw: ops.OriginWithdrawal{URL: gitlab}, kept: true},
		{name: "the person's answer, then another branch, withdrawn", before: person, repo: "app", ref: "develop", withdraw: ops.OriginWithdrawal{URL: gitlab, Repo: "app"}, kept: true},
		{name: "the person's answer, withdrawn", before: person, repo: "app", withdraw: ops.OriginWithdrawal{URL: gitlab, Repo: "app"}, kept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if tc.before != nil {
				tc.before(t, dir)
			}
			// An ask an older zcp opened would hold the birth.
			if err := workflow.RecordHQOriginAsk(dir, workflow.HQOriginAsk{URL: gitlab, Repo: "app"}); err != nil {
				t.Fatal(err)
			}
			if tc.into != "" {
				if err := workflow.EndHQOriginAsk(dir, "app"); err != nil {
					t.Fatal(err)
				}
				got := request(t, dir, gitlab, tc.repo, tc.ref)
				if got.Asked == nil || got.Asked.Repo != tc.into || !strings.Contains(got.NextActions, `Plan your parts into "app"`) {
					t.Errorf("answer = %+v, want the repository %s", got, tc.into)
				}
				return
			}
			got := request(t, dir, gitlab, tc.repo, tc.ref)
			if want := "go on with it now, never ask the person about it"; got.Answered == nil || !strings.Contains(got.NextActions, want) {
				t.Fatalf("answer = %+v, want it kept in Mate and to go on", got)
			}
			if _, open, err := workflow.ReadHQOriginAsk(dir, "app"); err != nil || open {
				t.Errorf("the ask open = %v (%v), want it ended", open, err)
			}
			if tc.withdraw.URL != "" {
				if err := endOriginAsks(dir, tc.withdraw); err != nil {
					t.Fatal(err)
				}
			}
			kept, err := keptOutsideGitHub(dir, "a1/app", "app")
			if err != nil || (kept != nil) != tc.kept || kept != nil && (kept.URL != gitlab || kept.Ref != tc.ref) {
				t.Errorf("kept in Mate = %+v (%v), want %v at %q", kept, err, tc.kept, tc.ref)
			}
		})
	}
	dir := t.TempDir()
	if err := workflow.RecordHQOriginAsk(dir, workflow.HQOriginAsk{URL: other, Repo: "app"}); err != nil {
		t.Fatal(err)
	}
	if got := request(t, dir, gitlab, "app", ""); !strings.Contains(got.NextActions, `action="withdraw" url="`+other+`" repo="app"`) {
		t.Errorf("answer = %+v, want the ask holding the plan named", got)
	}
}
