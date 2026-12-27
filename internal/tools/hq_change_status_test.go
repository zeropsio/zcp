package tools

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/workflow"
)

// recordedNow is three hours after HQ's recordings' instant, when each
// recorded change says it was updated 3 h ago.
var recordedNow = time.Date(2026, 11, 28, 15, 0, 0, 0, time.UTC)

// statusWithStanding is the status line of change #7 as HQ recorded it in
// the Mate's state, before Accept or at its first Accepted version, in the
// given state, Accepted version and HQ's recorded standing; an open
// versioned change also conflicts with main, is behind it, and its checks fail.
func statusWithStanding(t *testing.T, state string, version int, standing string) workflow.HQChangeLine {
	t.Helper()
	entry := "state.change.unaccepted"
	if version > 0 {
		entry = "state.change.accepted"
	}
	var change hq.MateChange
	if err := json.Unmarshal([]byte(hqtest.Change(t, entry)), &change); err != nil {
		t.Fatal(err)
	}
	change.Standing = hq.ChangeStanding{}
	if err := json.Unmarshal([]byte(standing), &change.Standing); err != nil {
		t.Fatal(err)
	}
	change.State, change.AcceptedVersion = state, version
	if draft := change.Standing.Draft; draft == nil || draft.Kind != hq.DraftReady {
		change.Next = nil
	}
	if version > 0 && state == hq.ChangeOpen {
		change.Repos[0].Mergeability, change.Repos[0].Behind, change.Repos[0].Checks = string(hq.StandingConflict), true, "failing"
	}
	app := "app"
	var ledger []workflow.HQChange
	if state != hq.ChangeOpen {
		ledger = append(ledger, workflow.HQChange{AppID: app, Repos: []string{"code"}, Number: 7, Branch: "feature"})
	}
	repos := hqChangesStatus(ledger, nil, nil, recordedNow, statePtr(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{change}}))
	if len(repos) != 1 || len(repos[0].Changes) != 1 {
		t.Fatalf("status lacks the HQ change: %+v", repos)
	}
	return repos[0].Changes[0]
}

// witness: internal/workflow/hq_changes_status.go | labels = append(labels, words) → _ = words
// witness: internal/workflow/hq_changes_status.go | if standing.Draft != nil { → if standing.Draft != nil && standing.Change == nil {
func TestStatus_HCStanding_ReportsHQsTwoSides(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, state, standing string
		version               int
		labels                []string
	}{
		{"working", "open", "draft.working", 0, []string{"draft working"}},
		{"ready", "open", "draft.ready", 0, []string{"draft ready", "next: its author accepts it"}},
		{"after failure", "open", "draft.ready.after-failure", 0, []string{"draft ready (after failure)", "next: its author accepts it"}},
		{"stopped", "open", "draft.ready.stopped", 0, []string{"draft ready (stopped)", "next: its author accepts it"}},
		{"could not build", "open", "draft.ready.could-not-build", 0, []string{"draft ready (could not build)", "next: its author accepts it"}},
		{"building", "open", "draft.accepting.building", 0, []string{"draft accepting (building)"}},
		{"offline", "open", "draft.accepting.waiting", 0, []string{"draft accepting (waiting, offline)"}},
		{"retryAt", "open", "draft.accepting.unavailable", 0, []string{"draft accepting (unavailable, 2026-11-28T12:00:00Z)"}},
		{"failed", "open", "draft.failed", 0, []string{"draft failed"}},
		{"blocked", "open", "draft.blocked.holds-other-work", 0, []string{"draft blocked (holds other work)"}},
		{"merged in Mate", "merged", "change.merged.in-mate", 2, []string{"accepted version 2", "change merged (in Mate)"}},
		{"merged on GitHub", "merged", "change.merged.on-github", 1, []string{"accepted version 1", "change merged (on GitHub)"}},
		{"merged as part", "merged", "change.merged.as-part-of", 1, []string{"accepted version 1", "change merged (as part of)"}},
		{"dropped", "closed", "change.dropped.in-mate", 0, []string{"change dropped (in Mate)"}},
		{"merge claimed", "open", "change.merging.claimed", 1, []string{"accepted version 1", "change merging (claimed)"}},
		{"merge outcome unknown", "open", "change.merging.unknown", 1, []string{"accepted version 1", "change merging (unknown)"}},
		{"send pending", "open", "change.sending.pending", 1, []string{"accepted version 1", "change sending (pending)"}},
		{"send behind", "open", "change.sending.behind", 1, []string{"accepted version 1", "change sending (behind)"}},
		{"send diverged", "open", "change.sending.diverged", 1, []string{"accepted version 1", "change sending (diverged)"}},
		{"conflict", "open", "change.conflict", 1, []string{"accepted version 1", "change conflict"}},
		{"rebuild failed", "open", "change.rebuild-failed", 1, []string{"accepted version 1", "change Preview rebuild failed"}},
		{"waiting for checks", "open", "change.github-wait.checks", 1, []string{"accepted version 1", "change waiting for GitHub (checks)"}},
		{"waiting for review", "open", "change.github-wait.review", 1, []string{"accepted version 1", "change waiting for GitHub (review)"}},
		{"newer work on both sides despite conflict and failing checks fields", "open", "change.newer-work", 1, []string{"draft ready", "accepted version 1", "change with a newer draft", "next: nobody until HQ judges it"}},
		{"mergeable with notes", "open", "change.mergeable", 2, []string{"accepted version 2", "change mergeable (checks state (failing))"}},
		{"neither side", "open", "neither", 3, []string{"accepted version 3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			want := tc.labels
			if tc.state == hq.ChangeOpen {
				want = append(want, "updated 3 h ago")
			}
			if got := statusWithStanding(t, tc.state, tc.version, hqtest.Standing(t, tc.standing)); !slices.Equal(got.Labels, want) {
				t.Errorf("standing labels = %q, want %q", got.Labels, want)
			}
		})
	}
}

// witness: internal/workflow/hq_changes_status.go | label := subject + " " + kind → label := subject + " " + strings.ReplaceAll(kind, "-", " ")
func TestStatus_HCUnknown_RetainsTheWireKind(t *testing.T) {
	t.Parallel()
	got := statusWithStanding(t, "open", 4, `{"draft":null,"change":{"kind":"future-standing","note":"reported by HQ"}}`)
	want := []string{"accepted version 4", "change future-standing (reported by HQ)", "updated 3 h ago"}
	if !slices.Equal(got.Labels, want) {
		t.Fatalf("standing labels = %q, want %q", got.Labels, want)
	}
}

// statePtr is a state whose every fact was read as facts gives them.
func statePtr(facts hq.MateFacts) *hq.MateState {
	state := hq.NewMateState(facts)
	return &state
}
