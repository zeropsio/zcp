package tools

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/workflow"
)

func statusWithStanding(t *testing.T, state string, version int, standing string) workflow.HQChangeLine {
	t.Helper()
	accepted, versioned := hqtest.ChangeLinkUnaccepted, ""
	if version > 0 {
		accepted, versioned = hqtest.ChangeLinkAccepted, fmt.Sprintf(hqtest.ChangeLinkVersion, version)
		if state == hq.ChangeOpen {
			accepted += hqtest.ChangeLinkChecks
		}
	}
	var change hq.MateChange
	if err := json.Unmarshal(fmt.Appendf(nil, hqtest.ChangeLinkEntry, accepted, state, standing, versioned), &change); err != nil {
		t.Fatal(err)
	}
	app := "app"
	var ledger []workflow.HQChange
	if state != hq.ChangeOpen {
		ledger = append(ledger, workflow.HQChange{AppID: app, Repos: []string{"code"}, Number: 7, Branch: "feature"})
	}
	repos := hqChangesStatus(ledger, nil, nil, time.Time{}, statePtr(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{change}}))
	if len(repos) != 1 || len(repos[0].Changes) != 1 {
		t.Fatalf("status lacks the HQ change: %+v", repos)
	}
	return repos[0].Changes[0]
}

// witness: internal/workflow/hq_changes_status.go | if standing.Draft != nil { → if standing.Draft != nil && standing.Change == nil {
func TestStatus_HCStanding_ReportsHQsTwoSides(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, state, standing string
		version               int
		labels                []string
	}{
		{"working", "open", hqtest.ChangeDraftWorking, 0, []string{"draft working"}},
		{"ready", "open", hqtest.ChangeDraftReady, 0, []string{"draft ready"}},
		{"after failure", "open", hqtest.ChangeDraftAfterFailure, 0, []string{"draft ready (after failure)"}},
		{"stopped", "open", hqtest.ChangeDraftStopped, 0, []string{"draft ready (stopped)"}},
		{"could not build", "open", hqtest.ChangeDraftUnavailable, 0, []string{"draft ready (could not build)"}},
		{"building", "open", hqtest.ChangeDraftBuilding, 0, []string{"draft accepting (building)"}},
		{"offline", "open", hqtest.ChangeDraftWaitOffline, 0, []string{"draft accepting (waiting, offline)"}},
		{"stage", "open", hqtest.ChangeDraftWaitStage, 0, []string{"draft accepting (waiting, stage)"}},
		{"retryAt", "open", hqtest.ChangeDraftRetry, 0, []string{"draft accepting (unavailable, 2026-11-28T12:00:00Z)"}},
		{"failed", "open", hqtest.ChangeDraftFailed, 0, []string{"draft failed"}},
		{"blocked", "open", hqtest.ChangeDraftBlocked, 0, []string{"draft blocked (not your Mate)"}},
		{"merged in Mate", "merged", hqtest.ChangeMergedHere, 2, []string{"accepted version 2", "change merged (in Mate)"}},
		{"merged on GitHub", "merged", hqtest.ChangeMergedGitHub, 1, []string{"accepted version 1", "change merged (on GitHub)"}},
		{"merged as part", "merged", hqtest.ChangeCarried, 1, []string{"accepted version 1", "change merged (as part of)"}},
		{"dropped", "closed", hqtest.ChangeDropped, 0, []string{"change dropped (in Mate)"}},
		{"merge claimed", "open", hqtest.ChangeMergingClaimed, 1, []string{"accepted version 1", "change merging (claimed)"}},
		{"merge outcome unknown", "open", hqtest.ChangeMergingUnknown, 1, []string{"accepted version 1", "change merging (unknown)"}},
		{"send pending", "open", hqtest.ChangeSendingPending, 1, []string{"accepted version 1", "change sending (pending)"}},
		{"send behind", "open", hqtest.ChangeSendingBehind, 1, []string{"accepted version 1", "change sending (behind)"}},
		{"send diverged", "open", hqtest.ChangeSendingDiverged, 1, []string{"accepted version 1", "change sending (diverged)"}},
		{"conflict", "open", hqtest.ChangeConflict, 1, []string{"accepted version 1", "change conflict"}},
		{"rebuild failed", "open", hqtest.ChangeRebuildFailed, 1, []string{"accepted version 1", "change Preview rebuild failed"}},
		{"waiting for checks", "open", hqtest.ChangeGitHubChecks, 1, []string{"accepted version 1", "change waiting for GitHub (checks)"}},
		{"waiting for review", "open", hqtest.ChangeGitHubReview, 1, []string{"accepted version 1", "change waiting for GitHub (review)"}},
		{"newer work", "open", hqtest.ChangeNewerWork, 1, []string{"accepted version 1", "change with a newer draft"}},
		{"mergeable with notes", "open", hqtest.ChangeMergeable, 2, []string{"accepted version 2", "change mergeable (main moved, checks state (failing))"}},
		{"both sides despite conflict and failing checks fields", "open", hqtest.ChangeDraftAndVersion, 3, []string{"draft ready", "accepted version 3", "change mergeable"}},
		{"neither side", "open", hqtest.ChangeNeitherSide, 3, []string{"accepted version 3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := statusWithStanding(t, tc.state, tc.version, tc.standing); !slices.Equal(got.Labels, tc.labels) {
				t.Errorf("standing labels = %q, want %q", got.Labels, tc.labels)
			}
		})
	}
}

// witness: internal/workflow/hq_changes_status.go | label := subject + " " + kind → label := subject + " " + strings.ReplaceAll(kind, "-", " ")
func TestStatus_HCUnknown_RetainsTheWireKind(t *testing.T) {
	t.Parallel()
	got := statusWithStanding(t, "open", 4, hqtest.ChangeUnknownStanding)
	want := []string{"accepted version 4", "change future-standing (reported by HQ)"}
	if !slices.Equal(got.Labels, want) {
		t.Fatalf("standing labels = %q, want %q", got.Labels, want)
	}
}

// statePtr is a state whose every fact was read as facts gives them.
func statePtr(facts hq.MateFacts) *hq.MateState {
	state := hq.NewMateState(facts)
	return &state
}
