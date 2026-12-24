package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/workflow"
)

// The ledger still keeps #3 on the leased branch, which is how both reads
// met it: three finished Drafts' copies held for six hours under "no change
// yet", and a gone Draft listed as if it were open.
// witness: internal/tools/hq_change_status.go | return outcome == changeUnlisted || outcome == changeClosed && leased → return outcome == changeClosed && leased
// witness: internal/tools/hq_change_status.go | return outcome == changeUnlisted || outcome == changeClosed && leased → return outcome == changeUnlisted
// witness: internal/tools/hq_change_status.go | last = answer.State → _ = answer.State
// witness: internal/tools/hq_change_status.go | if last == "" && l.backing { → if false {
// witness: internal/tools/hq_change_status.go | held.named = l.Repo → _ = held.named
// witness: internal/tools/hq_change_status.go | g = leases[i] → _ = leases[i]
func TestStatus_HCSettledBranch_SaysWhatBecameOfTheLastChange(t *testing.T) {
	t.Parallel()
	const release, clone = "zerops_lease action=release branch=feature", "https://hq.example.com/git/org/app/"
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
		again    bool // zcp holds the branch in another repository too
		crew     bool // the copy is a crew's backing one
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
		{name: "closed past the list, its branch held in two repositories", again: true, branches: answered(hq.ChangeClosed), want: []string{release + " repo=" + clone + "code"}},
		{name: "merged, listed, its branch held in two repositories", again: true, changes: []hq.MateChange{on(3, hq.ChangeMerged, "feature")}, want: []string{release + " repo=" + clone + "code"}},
		{name: "a crew's backing copy, which HQ is not told of", crew: true, want: []string{"no change yet"}, never: []string{"HQ has not said"}},
		{name: "another application's state", branches: answered(hq.ChangeMerged), other: true, want: []string{"3"}, never: []string{"merged", "no change yet"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger := []workflow.HQChange{{AppID: app, Repos: []string{"code"}, Number: 3, Branch: "feature"}}
			stateDir, branch := t.TempDir(), "feature"
			if tc.crew {
				branch = "crewtree/anna"
			}
			writeHQLeaseRecord(t, stateDir, "code", 1, clone+"code.git", branch)
			if tc.crew {
				record := filepath.Join(stateDir, "leases", "code-1.json")
				raw, err := os.ReadFile(record)
				if err == nil {
					err = os.WriteFile(record, []byte(strings.Replace(string(raw), "{", `{"holderId":"anna",`, 1)), 0o600)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if tc.again {
				writeHQLeaseRecord(t, stateDir, "docs", 1, clone+"docs.git", branch)
			}
			lease := hqLeaseBranches(stateDir)[0]
			heard := app
			if tc.other {
				heard = "other"
			}
			state := statePtr(hq.MateFacts{AppID: &heard, Changes: tc.changes, InventoryBranches: tc.branches})

			status := workflow.RenderStatus(workflow.Response{Envelope: workflow.StateEnvelope{Phase: workflow.PhaseIdle,
				HQChanges: hqChangesStatus(ledger, []hqLeaseBranch{lease}, nil, recordedNow, state)}})
			reads := map[string]string{"status": status, "lease guidance": groupChangeWords(ledger, hqLeaseBranches(stateDir), state, lease)}
			if tc.again {
				delete(reads, "status") // of a listed merge it names no call
				reads["a release"] = leaseReleaseChanges(stateDir, []ops.LeaseView{{Branch: branch, HQ: &hq.RepoRef{AppID: app, Repo: "code"}}},
					func() hq.MateRead { return hq.HeardState(*state) })
				reads["a close"] = releaseCalls(leasesOnBranch(stateDir, app, []string{"code", "docs"}, branch))
			}

			for read, said := range reads {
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
