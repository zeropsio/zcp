package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/workflow"
)

// OR-ONEREPO — An origin ask whose address another open ask names for another
// repository asks nothing: its answer names that repository, the one the
// address's code comes into, has the agent plan its parts into it and names
// the withdrawal of that ask; zcp records no second ask, and the same
// repository asked again is asked again.
// witness: internal/tools/origin.go | if ask.Repo != req.Repo && topology.SameRepoURL(ask.URL, req.URL) { → if false {
func TestOriginRequest_OROneRepo_OneAddressIsAskedForOneRepository(t *testing.T) {
	stateDir := t.TempDir()
	if err := workflow.RecordHQOriginAsk(stateDir, workflow.HQOriginAsk{URL: "https://github.com/acme/app", Repo: "web"}); err != nil {
		t.Fatal(err)
	}
	srv, _, _ := originHQIn(t, stateDir, `[{"name":"web"},{"name":"appdev"}]`)

	answer, text := originAnswerTo(t, srv, "https://github.com/Acme/App.git")

	if answer.Requested != nil || answer.Connected != nil || answer.Asked == nil || answer.Asked.Repo != "web" {
		t.Fatalf("want asked for web only: %s", text)
	}
	for _, want := range []string{
		"Nothing was asked: an ask of where the code at https://github.com/acme/app is kept, for repository \"web\", is open",
		"Should that ask be answered already, asked in another conversation,",
		"Plan your parts into repository \"web\"",
		"never ask for the same code in \"appdev\"",
		"zerops_origin action=\"withdraw\" url=\"https://github.com/acme/app\" repo=\"web\"",
	} {
		if !strings.Contains(answer.NextActions, want) {
			t.Errorf("nextActions lacks %q: %s", want, answer.NextActions)
		}
	}
	if _, open, _ := workflow.ReadHQOriginAsk(stateDir, "appdev"); open {
		t.Error("a second ask of the address was recorded")
	}

	if err := workflow.EndHQOriginAsk(stateDir, "web"); err != nil {
		t.Fatal(err)
	}
	if err := workflow.RecordHQOriginAsk(stateDir, workflow.HQOriginAsk{URL: "https://github.com/acme/app", Repo: "appdev"}); err != nil {
		t.Fatal(err)
	}
	if again, text := originAnswerTo(t, srv, "https://github.com/acme/app"); again.Requested == nil {
		t.Fatalf("the same repository asked again was not asked: %s", text)
	}
}

// OR-ASKREF — The open ask naming another branch than the request is told,
// so the ref asked for is reconciled by asking again, never dropped.
// witness: internal/tools/origin.go | 	if asked.Ref == req.Ref { → 	if true {
func TestOriginRequest_ORAskRef_AnotherRefIsToldNotDropped(t *testing.T) {
	stateDir := t.TempDir()
	if err := workflow.RecordHQOriginAsk(stateDir, workflow.HQOriginAsk{URL: "https://github.com/acme/app", Repo: "web"}); err != nil {
		t.Fatal(err)
	}
	srv, _, _ := originHQIn(t, stateDir, `[{"name":"web"},{"name":"appdev"}]`)

	answer, text := originAnswerTo(t, srv, "https://github.com/acme/app/tree/develop")

	if answer.Asked == nil {
		t.Fatalf("want asked: %s", text)
	}
	if want := "That ask brings the default branch, not \"develop\" you asked for: if you need \"develop\", withdraw it and ask again naming it."; !strings.Contains(answer.NextActions, want) {
		t.Errorf("nextActions lacks %q: %s", want, answer.NextActions)
	}
}

// OR-ASKENDS — An ask HQ's state shows answered (its address the origin of
// the repository it named) ends whichever repository asks now, so it never
// holds a later ask of the address.
// witness: internal/tools/origin.go | 	case answer.Connected != nil: → 	case answer.Connected != nil && answer.Connected.Repo == answer.Connected.Origin.Repo:
func TestOriginRequest_ORAskEnds_AnAnsweredAskEnds(t *testing.T) {
	stateDir := t.TempDir()
	if err := workflow.RecordHQOriginAsk(stateDir, workflow.HQOriginAsk{URL: "https://github.com/acme/app", Repo: "web"}); err != nil {
		t.Fatal(err)
	}
	srv, _, _ := originHQIn(t, stateDir, `[{"name":"web","origin":{"url":"https://github.com/acme/app","mode":"follow"}},{"name":"appdev"}]`)

	if answer, text := originAnswerTo(t, srv, "https://github.com/acme/app"); answer.Connected == nil || answer.Connected.Repo != "web" {
		t.Fatalf("want connected to web: %s", text)
	}
	if _, open, _ := workflow.ReadHQOriginAsk(stateDir, "web"); open {
		t.Error("the answered ask of web stayed open")
	}
}

// OR-HEAD — Code a followed origin brings in without a named branch is
// fetched by the origin's HEAD and taken from FETCH_HEAD, never from a
// remote-tracking upstream/main: the origin's default branch may be master
// or trunk.
// witness: internal/tools/origin.go | 		ref = symbolicHeadRef → 		ref = hqBase
func TestOriginRequest_ORHead_TheFollowedDefaultBranchIsFetchedByHead(t *testing.T) {
	for _, url := range []string{"https://github.com/acme/app", "https://gitlab.com/acme/app"} {
		t.Run(url, func(t *testing.T) {
			srv, _, _ := originHQIn(t, originPairState(t), `[{"name":"appdev"}]`)
			answer, _ := originAnswerTo(t, srv, url)
			if !strings.Contains(answer.NextActions, "`zcp git appdev fetch upstream HEAD && zcp git appdev merge FETCH_HEAD`") {
				t.Errorf("new work is not fetched by HEAD: %s", answer.NextActions)
			}
			if strings.Contains(answer.NextActions, "upstream/") {
				t.Errorf("a remote-tracking upstream branch is named: %s", answer.NextActions)
			}
		})
	}
}
