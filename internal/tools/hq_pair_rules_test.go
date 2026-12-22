// Tests for: tools/hq_pair.go — what a Mate keeping its code in HQ plans,
// launches and hands over.
package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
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
	text := hqLaunchProductionNextStep(lab.hq.client(), lab.rt, lab.stateDir)
	if !strings.Contains(text, "out of what is merged to main") || strings.Contains(text, "branch of your own") || strings.Contains(text, "merge ") {
		t.Fatalf("the guidance forgot the work HQ has merged: %s", text)
	}
	if !strings.Contains(text, "on the project's card in Mate") || strings.Contains(text, "both offered in this conversation") {
		t.Fatalf("production setup belongs to the project, not the change review: %s", text)
	}
}

// TestProduction_HCProdLanded_KnowsWorkLandedInAChangeThatClosed: a change whose Merge
// landed this repository (its mergedSha) and then closed — refused in
// another of its repositories and dropped — left that work on main, so the
// guidance reads it as work on main, never as none of the Mate's work there.
// witness: internal/tools/hq_pair.go | if change.OnMain() || slices.Contains(hq.LandedRepos(change.Repos), repo.Repo) { → if change.OnMain() {
func TestProduction_HCProdLanded_KnowsWorkLandedInAChangeThatClosed(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.wire()
	lab.write(map[string]string{"index.js": "the app\n"})
	lab.openChange()
	lab.hq.merge()
	lab.hq.mu.Lock()
	lab.hq.find(labApp, "appdev", 1, "").State = hq.ChangeClosed
	lab.hq.mu.Unlock()
	lab.snapshotMate(t.Context())
	text := hqLaunchProductionNextStep(lab.hq.client(), lab.rt, lab.stateDir)
	if !strings.Contains(text, "out of what is merged to main") || strings.Contains(text, "none of this Mate's work") {
		t.Fatalf("the guidance forgot the work that landed before the change closed: %s", text)
	}
}
