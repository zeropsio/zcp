// Tests for: tools/hq_change_description.go — a describe holds its change,
// run against a fake HQ that serves real git (hq_lab_test.go).
package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/hq_change_hold.go | why = heldChangeWords(held.By) → why = heldChangeWords("")
func TestDescribeChange_HCHold_AnotherDescribeIsNamedAtOnceAPassIsWaitedFor(t *testing.T) {
	lab := openedLab(t)
	pair, err := workflow.LockPair(t.Context(), lab.stateDir, "appdev", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pair()
	other, err := workflow.HoldHQChange(t.Context(), lab.stateDir, labApp, 1, workflow.HQChangeHeldByDescribe)
	if err != nil {
		t.Fatal(err)
	}
	text, _ := lab.describeTitled("", "A footer on every page", describedWords)
	for _, want := range []string{"Nothing was written", "#1", "another describe-change call"} {
		if !strings.Contains(text, want) {
			t.Errorf("a describe meeting another describe of its change misses %q:\n%s", want, text)
		}
	}
	if change := lab.hq.change(1); change.Body != "" || change.Title == "A footer on every page" {
		t.Errorf("a describe wrote onto change #1 while another describe held it: %+v", change)
	}
	other()

	pass, err := workflow.HoldHQChange(t.Context(), lab.stateDir, labApp, 1, workflow.HQChangeHeldByPass)
	if err != nil {
		t.Fatal(err)
	}
	type answer struct {
		text    string
		isError bool
	}
	done := make(chan answer, 1)
	go func() {
		text, isError := lab.describeTitled("", "A footer on every page", describedWords)
		done <- answer{text, isError}
	}()
	pass()
	if got := <-done; got.isError || !strings.Contains(got.text, `"described":true`) {
		t.Errorf("a describe that met a pass lands once the pass lets go — its pair held or not:\n%s", got.text)
	}
}
