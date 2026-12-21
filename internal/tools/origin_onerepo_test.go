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
		"Nothing was asked: the person is already asked where the code at https://github.com/acme/app is kept, for repository \"web\"",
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

// OR-HEAD — Code a followed origin brings in without a named branch is
// fetched by the origin's HEAD and taken from FETCH_HEAD, never from a
// remote-tracking upstream/main: the origin's default branch may be master
// or trunk.
// witness: internal/tools/origin.go | 		ref = symbolicHeadRef → 		ref = hqBase
func TestOriginRequest_ORHead_TheFollowedDefaultBranchIsFetchedByHead(t *testing.T) {
	for _, url := range []string{"https://github.com/acme/app", "https://gitlab.com/acme/app"} {
		t.Run(url, func(t *testing.T) {
			srv, _ := originHQ(t, `[]`)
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
