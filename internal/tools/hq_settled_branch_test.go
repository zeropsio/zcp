package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/workflow"
)

// The ledger still keeps #3 on the leased branch, which is how both reads
// met it: three finished Drafts' copies held for six hours under "no change
// yet", and a gone Draft listed as if it were open.
// witness: internal/tools/hq_change_status.go | return outcome == changeUnlisted || outcome == changeClosed && leased → return outcome == changeClosed && leased
// witness: internal/tools/hq_change_status.go | return outcome == changeUnlisted || outcome == changeClosed && leased → return outcome == changeUnlisted
// witness: internal/tools/hq_change_status.go | last = answer.State → _ = answer.State
func TestStatus_HCSettledBranch_SaysWhatBecameOfTheLastChange(t *testing.T) {
	t.Parallel()
	const release = "zerops_lease action=release branch=feature"
	app := "app"
	on := func(number int, state, branch string) hq.MateChange {
		return hq.MateChange{Number: number, State: state, Branch: branch, Repos: []hq.ChangeRepo{{Repo: "code"}}}
	}
	carried := on(3, hq.ChangeClosed, "feature")
	carried.LandedWith = 8
	answered := func(state string) []hq.InventoryBranch {
		return []hq.InventoryBranch{{Repo: "code", Branch: "feature", State: state}}
	}
	for _, tc := range []struct {
		name     string
		changes  []hq.MateChange
		branches []hq.InventoryBranch
		other    bool // the state is another application's
		want     []string
		never    []string
	}{
		{name: "merged past the list", branches: answered(hq.ChangeMerged), want: []string{"its change merged", release}, never: []string{"#3", "no change yet"}},
		{name: "closed past the list", branches: answered(hq.ChangeClosed), want: []string{"its change closed", release, "open-change opens a new one"}, never: []string{"#3", "without merging", "no change yet"}},
		{name: "closed, listed", changes: []hq.MateChange{on(3, hq.ChangeClosed, "feature")}, want: []string{"change #3 closed", release}, never: []string{"no change yet"}},
		{name: "merged, listed", changes: []hq.MateChange{on(3, hq.ChangeMerged, "feature")}, want: []string{"merged", "release"}, never: []string{"no change yet"}},
		{name: "carried by another, listed", changes: []hq.MateChange{carried}, want: []string{"merged as part of #8"}, never: []string{"closed", "no change yet"}},
		{name: "never had one", branches: answered(hq.InventoryBranchUnknown), want: []string{"no change yet"}, never: []string{"#3", "release"}},
		{name: "the branch not answered yet", want: []string{"HQ has not said yet"}, never: []string{"#3", "no change yet"}},
		{name: "a new one open after it", changes: []hq.MateChange{on(9, hq.ChangeOpen, "feature")}, branches: answered(hq.ChangeOpen), want: []string{"9"}, never: []string{"#3", "merged", "closed", "no change yet"}},
		{name: "another application's state", branches: answered(hq.ChangeMerged), other: true, want: []string{"3"}, never: []string{"merged", "no change yet"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger := []workflow.HQChange{{AppID: app, Repos: []string{"code"}, Number: 3, Branch: "feature"}}
			lease := hqLeaseBranch{alias: "pool-1", appID: app, repo: "code", branch: "feature"}
			heard := app
			if tc.other {
				heard = "other"
			}
			state := statePtr(hq.MateFacts{AppID: &heard, Changes: tc.changes, InventoryBranches: tc.branches})

			status := workflow.RenderStatus(workflow.Response{Envelope: workflow.StateEnvelope{Phase: workflow.PhaseIdle,
				HQChanges: hqChangesStatus(ledger, []hqLeaseBranch{lease}, nil, recordedNow, state)}})
			words, landed, _ := groupChange(ledger, state, lease, true)
			if landed != nil {
				words = landedSaid(*landed) + " release"
			}

			for read, said := range map[string]string{"status": status, "lease guidance": words} {
				for _, want := range tc.want {
					if !strings.Contains(said, want) {
						t.Errorf("%s lacks %q:\n%s", read, want, said)
					}
				}
				for _, never := range tc.never {
					if strings.Contains(said, never) {
						t.Errorf("%s says %q:\n%s", read, never, said)
					}
				}
			}
		})
	}
}
