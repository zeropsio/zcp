package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// recordedStandings is every standing HQ recorded for zcp (standings.json).
func recordedStandings(t *testing.T) []string {
	t.Helper()
	names := hqtest.Standings(t)
	if len(names) < 50 {
		t.Fatalf("HQ recorded %d standings, want its whole set", len(names))
	}
	return names
}

// witness: internal/tools/hq_change_step.go | change := mateEditChange(state, s, repo) → change := mateEditChange(state, hq.MateChange{Number: s.Number, Repos: s.Repos}, repo)
// witness: internal/tools/hq_change_step.go | step.Copy, step.Lease = leases[0], true → step.Copy = leases[0]
func TestChangeStep_HCOneStep_EveryAnswerSaysTheSame(t *testing.T) {
	t.Parallel()
	const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const older = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	mateNext := func(move string) *hq.ChangeNext {
		return &hq.ChangeNext{Move: move, Who: hq.NextWho{Mate: true, Group: "mate"}}
	}
	type row struct {
		name     string
		standing hq.ChangeStanding
		next     *hq.ChangeNext
		person   bool
		accepted string
		action   string // "" not pinned here
	}
	standings := recordedStandings(t)
	rows := make([]row, 0, 3*len(standings)+7)
	for _, name := range standings {
		standing := recordedStanding(t, name)
		accepted := ""
		if standing.Change != nil {
			accepted = head
		}
		for _, next := range []*hq.ChangeNext{nil, mateNext(hq.NextDescribe), mateNext(hq.NextMergeMain)} {
			label := name
			if next != nil {
				label += ", next " + next.Move
			}
			rows = append(rows, row{name: label, standing: standing, next: next, accepted: accepted})
		}
	}
	told := recordedStanding(t, "change.conflict")
	side := *told.Change
	side.Notice = "taken"
	told.Change = &side
	toldDraft := recordedStanding(t, "draft.ready")
	toldDraft.Change = &side
	rows = append(rows,
		row{name: "a clash of an accepted change", standing: told, next: mateNext(hq.NextMergeMain), accepted: head, action: "repair conflict"},
		row{name: "a clash of a Draft", standing: toldDraft, next: mateNext(hq.NextMergeMain), action: "repair conflict"},
		row{name: "a failed check", standing: recordedStanding(t, "draft.failed"), next: mateNext(hq.NextDescribe), action: "repair failed Preview"},
		row{name: "a failed rebuild", standing: recordedStanding(t, "change.rebuild-failed"), next: mateNext(hq.NextDescribe), accepted: head, action: "repair failed Preview"},
		row{name: "a merging Draft", standing: recordedStanding(t, "draft.accepting.then-merges"), action: workflow.EditAccepting},
		row{name: "new work on an accepted change", standing: recordedStanding(t, "change.mergeable"), next: mateNext(hq.NextDescribe), accepted: older, action: "describe change"},
		row{name: "a person's push", standing: recordedStanding(t, "draft.working"), next: mateNext(hq.NextDescribe), person: true},
	)
	for _, tt := range rows {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			at, acceptedHead := head, (*string)(nil)
			current := &hq.Change{Number: 7, Branch: "feature", Standing: tt.standing, Next: tt.next, Repos: []hq.ChangeRepo{{Repo: "code", Head: &at}}}
			listed := hq.MateChange{Number: 7, State: hq.ChangeOpen, Branch: "feature", Standing: tt.standing, Next: tt.next}
			if tt.accepted != "" {
				acceptedHead = &tt.accepted
				current.AcceptedVersion = &hq.AcceptedVersion{Repos: []hq.AcceptedRepo{{Repo: "code", Head: tt.accepted}}}
				listed.AcceptedVersion = 1
			}
			if tt.person {
				listed.DraftReason = hq.DraftPushedByPerson
			}
			listed.Repos = []hq.ChangeRepo{{Repo: "code", Head: &at, AcceptedHead: acceptedHead}}
			app := labApp
			state := hq.NewMateState(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{listed}})
			mate := func() *hq.MateState { return &state }
			stateDir := t.TempDir()
			writeHQLeaseRecord(t, stateDir, "pool", 1, "https://hq.example/git/"+labOrg+"/"+labApp+"/code.git", "feature")

			facts := workflow.WhereFacts{Copies: []workflow.WhereCopy{{Name: "pool-1", Branch: "feature", Lease: true, State: ops.LeaseStateHeld, HasHQ: true}}}
			planWhereEdits(&facts, map[string]string{"pool-1": "code"}, map[string]whereEvent{"pool-1": {value: "feature", head: head}},
				map[string]whereEvent{"pool-1": {ref: &topology.BranchRef{Head: head, Published: true}}}, map[string]whereEvent{"pool-1": {change: current}}, mate)
			where := *facts.Copies[0].Step

			body, err := json.Marshal(map[string]*hq.Change{"change": current})
			if err != nil {
				t.Fatal(err)
			}
			hqc, err := hq.Open(checkLogDoer(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			}), hq.Identity{Origin: "https://hq.example", ProjectID: labMate, Key: "unit-key"})
			if err != nil {
				t.Fatal(err)
			}
			deps := ops.LeaseDeps{StateDir: stateDir,
				SSH: &stubSSHWithCommands{statusOutput: []byte("checkout-head:" + head + "\ncheckout-branch:feature\ncheckout-clean\n")},
				GitRelay: func(context.Context, string, ...string) ([]byte, error) {
					return []byte(head + "\trefs/heads/feature\n"), nil
				}}
			describe, _, _ := readHandoverStep(t.Context(), deps, hqc, changeTarget{AppID: labApp, Repo: "code", Branch: "feature"},
				descriptionCopy{name: "pool-1", root: ops.LeaseWorkDir, branch: "feature", head: head, lease: true}, mate)

			pass := openChangeStep(stateDir, labApp, state, listed, "code", "feature", nil, nil)

			if tt.action != "" && where.Action != tt.action {
				t.Errorf("step %q, want %q", where.Action, tt.action)
			}
			if describe != where {
				t.Errorf("describe decides %+v\nwhere decides %+v", describe, where)
			}
			// Where's copy holds a person's push already; the pass, which reads
			// no checkout, tells to take it.
			if !tt.person && (pass.Action != where.Action || pass.Words() != where.Words()) {
				t.Errorf("the pass says %q\nwhere says %q", pass.Words(), where.Words())
			}
			told, _ := hqChangeStanding(workflow.HQChange{AppID: labApp, Repos: []string{"code"}, Number: 7, Branch: "feature"}, listed, pass, repoRoute{}, []string{"pool-1"})
			if pass.Told() && told != pass.Words() {
				t.Errorf("the pass tells %q, want %q", told, pass.Words())
			}
			status := askedWords(stateDir, &state, hqChangesStatus(nil, nil, nil, recordedNow, &state), nil, "")
			if pass.Asks() && (len(status) != 1 || status[0] != pass.Words()) {
				t.Errorf("status asks %q, want %q", status, pass.Words())
			}
		})
	}
}
