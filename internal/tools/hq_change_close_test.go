// Tests for: tools/hq_change_close.go — a Mate closes its own abandoned open
// change, by branch — run against a fake HQ that serves real git (hq_lab_test.go).
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// closeChange is zerops_workflow action="close-change" in the lab.
func (l *hqLab) closeChange(service, branch string) (changeCloseResult, string, bool) {
	l.t.Helper()
	res, typed, err := handleCloseChange(context.Background(), l.hq.client(), ops.LeaseDeps{StateDir: l.stateDir}, l.rt, serverWork{}, WorkflowInput{Service: service, Branch: branch})
	if err != nil {
		l.t.Fatalf("handleCloseChange: %v", err)
	}
	if typed != nil {
		l.t.Error("a handler's typed output must stay nil — machine state rides in the text")
	}
	text := resultText(l.t, res)
	var answer changeCloseResult
	if !res.IsError {
		if err := json.Unmarshal([]byte(text), &answer); err != nil {
			l.t.Fatalf("answer is not JSON: %v\n%s", err, text)
		}
	}
	return answer, text, res.IsError
}

// TestCloseChange_OwnByBranch: on an HQ that lets a Mate close its own open
// change, close-change by branch — or by a lease of it — closes that change
// alone, forgets it, and says its branch and leases stay; a branch with no
// open change of this Mate's — another Mate's — closes nothing.
func TestCloseChange_OwnByBranch(t *testing.T) {
	lab := describedChanges(t)
	lab.hq.openForAnotherMate("appdev", "shared")
	alias := lab.leaseOf("hqpool", 4, "fix-login")

	answer, text, isError := lab.closeChange("", "add-signup")

	if isError || !answer.Closed || answer.PullRequest != 2 || answer.Branch != "add-signup" {
		t.Fatalf("want change #2 on add-signup closed: %s", text)
	}
	if !strings.Contains(answer.Message, "branch stays") {
		t.Errorf("the answer does not say the branch stays: %s", answer.Message)
	}
	if c := lab.hq.change(2); c.State != hq.ChangeClosed {
		t.Errorf("change #2 in HQ = %+v, want closed", c)
	}
	if c := lab.hq.change(1); c.State != hq.ChangeOpen {
		t.Errorf("closing #2 closed #1: %+v", c)
	}
	// The ledger forgets the close once the Mate hears HQ's state after it.
	lab.passReport()
	if got := branchesOf(lab.ledger()); got != "#1@fix-login" {
		t.Errorf("ledger = %s, want #1@fix-login", got)
	}

	answer, text, isError = lab.closeChange(alias, "")
	if isError || !answer.Closed || answer.PullRequest != 1 || !strings.Contains(answer.Message, alias) {
		t.Errorf("closing by the lease = %s, want #1 closed with its lease named", text)
	}

	answer, text, isError = lab.closeChange("", "shared")
	if isError || answer.Closed || !strings.Contains(answer.Message, "This Mate has no work open") {
		t.Errorf("closing another Mate's change = %s, want nothing closed", text)
	}
	closes := 0
	for _, n := range []int{1, 2} {
		closes += lab.hq.callCount(fmt.Sprintf("POST /api/mate/changes/%d/close", n))
	}
	if all := closeCalls(lab.hq); all != closes {
		t.Errorf("HQ was asked to close %d change(s) besides this Mate's #1 and #2", all-closes)
	}
}

// TestCloseChange_NamesItsBranch: close-change never infers which change —
// not even the only open one: it names a branch, or a lease of it.
func TestCloseChange_NamesItsBranch(t *testing.T) {
	lab := newHQLab(t)
	lab.wire()
	if answer, text, isError := lab.openChangeFrom("fix-login", "Fix the login"); isError || !answer.Created {
		t.Fatalf("open: %s", text)
	}

	_, text, isError := lab.closeChange("", "")

	if !isError || !strings.Contains(text, "branch=") {
		t.Errorf("want a refusal asking for branch=, got: %s", text)
	}
	if c := lab.hq.change(1); c.State != hq.ChangeOpen {
		t.Errorf("change #1 = %+v, want open", c)
	}
}

// closeCalls is how many closes of any change HQ was asked for.
func closeCalls(f *fakeHQ) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, "POST /api/mate/changes/") && strings.HasSuffix(c, "/close") {
			n++
		}
	}
	return n
}

// TestCloseChange_RefusedKey_SaysSoAndNoRetry: HQ answering this Mate's
// close 401 key_refused is a known answer, not HQ silent — close-change
// names the refused key, closes nothing and advises no retry, since asking
// again closes nothing until the key is renewed. Run in-process: the Mate's
// state names its change open on the branch, and HQ's answer is the 401
// {"code":"key_refused"} it gives every call of a revoked key.
// witness: internal/tools/hq_change_close.go | if refusal := accessRefusal(err); refusal != "" { → if refusal := ""; refusal != "" {
func TestCloseChange_RefusedKey_SaysSoAndNoRetry(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	writeWiredPair(t, stateDir, "appdev", "appdev")
	mate := `{"rev":1,"projectId":"` + labMate + `","appId":"` + labApp + `","repos":[],"chief":null,` +
		`"changes":[{"number":1,"repos":[{"repo":"appdev","head":null,"mergedSha":null,"landedHead":null}],"title":"Fix the login","state":"open","branch":"fix-login"}]}`
	rt := runtime.Info{OrgID: labOrg, HQ: &runtime.HQLink{Origin: "https://hq.example.invalid", ProjectID: labMate, Key: labKey,
		StatePath: filepath.Join(t.TempDir(), "state.json"), HTTP: hqtest.StateHQ(mate, nil)}}
	refusing := refusingDoer{status: http.StatusUnauthorized, body: `{"code":"key_refused"}`}

	res, _, err := handleCloseChange(context.Background(), refusing, ops.LeaseDeps{StateDir: stateDir}, rt, serverWork{}, WorkflowInput{Branch: "fix-login"})
	if err != nil {
		t.Fatalf("handleCloseChange: %v", err)
	}
	text := resultText(t, res)
	var answer changeCloseResult
	if res.IsError || json.Unmarshal([]byte(text), &answer) != nil {
		t.Fatalf("want an answer naming the refused key, got: %s", text)
	}
	if answer.Closed || !strings.Contains(answer.Message, "HQ refused this Mate's key (401 key_refused)") || !strings.Contains(answer.Message, "will not help until") {
		t.Errorf("want nothing closed, the refused key named and no retry: %s", answer.Message)
	}
	if strings.Contains(answer.Message, "once HQ answers") {
		t.Errorf("the answer advises a retry: %s", answer.Message)
	}
}

// refusingDoer answers every request in-process with status and body.
type refusingDoer struct {
	status int
	body   string
}

func (d refusingDoer) Do(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: d.status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(d.body)), Request: req}, nil
}

// witness: internal/tools/hq_change_close.go | if i < 0 { → if i >= 0 {
func TestCloseChange_HCSlotOpen_OpensTheWaitingBranchInTheFreedSlot(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.wire()
	for i := 1; i <= labOpenCap; i++ {
		if answer, text, isError := lab.openChangeFrom(fmt.Sprintf("work-%d", i), fmt.Sprintf("Work %d", i)); isError || !answer.Created {
			t.Fatalf("open #%d: %s", i, text)
		}
	}
	if _, text, isError := lab.openChangeFrom("guestbook", "Sign the guestbook"); !isError {
		t.Fatalf("want the open past the limit refused: %s", text)
	}

	answer, text, isError := lab.closeChange("", "work-1")

	if isError || !answer.Closed || len(answer.Opened) == 0 {
		t.Fatalf("want work-1 closed and the waiting branch opened: %s", text)
	}
	var opened changeOpenResult
	if err := json.Unmarshal(answer.Opened, &opened); err != nil || !opened.Created || opened.Branch != "guestbook" {
		t.Fatalf("opened = %s (%v); want a new draft on guestbook", answer.Opened, err)
	}
	if c := lab.hq.change(opened.PullRequest); c == nil || c.Title != "Sign the guestbook" || c.State != hq.ChangeOpen {
		t.Fatalf("HQ's change #%d = %+v; want it open with the waiting title", opened.PullRequest, c)
	}
	if waiting := workflow.ListHQWaitingOpens(lab.stateDir); len(waiting) != 0 {
		t.Fatalf("waiting opens = %+v; want none once it opened", waiting)
	}

	// A branch that only waits is let go by close-change, which closes
	// nothing.
	if _, text, isError := lab.openChangeFrom("later", "Later work"); !isError {
		t.Fatalf("want the next open past the limit refused: %s", text)
	}
	answer, text, isError = lab.closeChange("", "later")
	if isError || answer.Closed || len(answer.Opened) != 0 || len(workflow.ListHQWaitingOpens(lab.stateDir)) != 0 {
		t.Fatalf("want the waiting branch let go and nothing closed: %s", text)
	}
}

// TestCloseChange_HCHeldClose_AHeldChangeIsAFinalAnswer: #4 was folded into
// #5, which holds it, so HQ refuses the close change_held; a change on a
// task HQ refuses change_on_task. Each answer closes nothing and says what
// holds the change, with no retry advised.
// witness: internal/tools/hq_change_close.go | cmp.Or(refused.HeldBy, changeHolder(state, pick.Number)) → cmp.Or(0, changeHolder(state, pick.Number))
// witness: internal/tools/hq_change_close.go | case *accepted: → case !*accepted:
// witness: internal/tools/hq_change_close.go | if c.State == hq.ChangeOpen && slices.ContainsFunc(c.Holds, → if false && slices.ContainsFunc(c.Holds,
func TestCloseChange_HCHeldClose_AHeldChangeIsAFinalAnswer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, reason, fields string
		want                 string
	}{
		{"an HQ that names no holder", "change_held", "", `#5 carries the work of draft #4 on "fix-login", and HQ closes it as carried when #5 is merged: leave it open, as asking again closes nothing.`},
		{"holder not accepted", "change_held", `,"heldBy":6,"heldByAccepted":false`, "the person can drop it in its card and its work stays in #6, but only until #6 is accepted"},
		{"holder accepted", "change_held", `,"heldBy":6,"heldByAccepted":true`, "Do not ask the person to drop it: that would block the Merge of #6"},
		{"on a task", "change_on_task", "", "It belongs to a task, which a person decides with the task. Ask the person to close draft #4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			writeWiredPair(t, stateDir, "appdev", "appdev")
			mate := `{"rev":1,"projectId":"` + labMate + `","appId":"` + labApp + `","repos":[],"chief":null,"changes":[` +
				`{"number":4,"repos":[{"repo":"appdev","head":null,"mergedSha":null,"landedHead":null}],"title":"Fix the login","state":"open","branch":"fix-login"},` +
				`{"number":5,"repos":[{"repo":"appdev","head":null,"mergedSha":null,"landedHead":null}],"title":"Sign-in","state":"open","branch":"sign-in","holds":[{"number":4,"admitted":"2026-12-16T10:00:00Z"}]}]}`
			rt := runtime.Info{OrgID: labOrg, HQ: &runtime.HQLink{Origin: "https://hq.example.invalid", ProjectID: labMate, Key: labKey,
				StatePath: filepath.Join(t.TempDir(), "state.json"), HTTP: hqtest.StateHQ(mate, nil)}}
			refusing := refusingDoer{status: http.StatusConflict, body: `{"code":"conflict","reason":"` + tc.reason + `"` + tc.fields + `}`}

			res, _, err := handleCloseChange(context.Background(), refusing, ops.LeaseDeps{StateDir: stateDir}, rt, serverWork{}, WorkflowInput{Branch: "fix-login"})
			if err != nil {
				t.Fatalf("handleCloseChange: %v", err)
			}
			text := resultText(t, res)
			var answer changeCloseResult
			if res.IsError || json.Unmarshal([]byte(text), &answer) != nil {
				t.Fatalf("want a final answer, got: %s", text)
			}
			if answer.Closed || !strings.Contains(answer.Message, tc.want) || strings.Contains(answer.Message, "close-change\" again") {
				t.Errorf("message = %s, want nothing closed, %q and no retry", answer.Message, tc.want)
			}
		})
	}
}
