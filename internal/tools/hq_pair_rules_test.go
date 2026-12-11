// Tests for: tools/hq_pair.go — what a Mate keeping its code in HQ plans,
// launches and hands over.
package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq/hqtest"
)

// linkAs leaves this test's container without a key for HQ ("missing") or
// holding one ("kept"). Callers redirect HOME first, and the test is not
// parallel: the identity is the process environment.
func linkAs(t *testing.T, state string) {
	t.Helper()
	switch state {
	case "missing":
		hqtest.Link(t, "", "", "")
	case "kept":
		hqtest.Link(t, "https://hq.example", "p1", "c")
	default:
		t.Fatalf("unknown link state %q", state)
	}
}

// HQ owns the merged history: a merged change the pair holds no record of
// still reads as work on main.
func TestProductionKnowsMergedWorkThePairHoldsNoRecordOf(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.wire()
	lab.write(map[string]string{"index.js": "the app\n"})
	lab.openChange()
	lab.hq.merge()
	lab.snapshotMate(t.Context())
	if kept := lab.ledger(); len(kept) != 0 {
		t.Fatalf("the ledger keeps %+v; want no record", kept)
	}
	text := hqLaunchProductionNextStep(lab.hq.srv.Client(), lab.rt, lab.stateDir)
	if !strings.Contains(text, "Put it live") || strings.Contains(text, "branch of your own") || strings.Contains(text, "merge ") {
		t.Fatalf("the guidance forgot the work HQ has merged: %s", text)
	}
	if !strings.Contains(text, "Put it live on the project's card") || strings.Contains(text, "both offered in this conversation") {
		t.Fatalf("production setup belongs to the project, not the change review: %s", text)
	}
}
