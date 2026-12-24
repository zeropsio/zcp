package tools

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
)

// sentence: HC-SHAREDFILES
//
// witness: internal/tools/hq_change_description.go | read := hqc.ReadMate(hq.MatePartChanges, hq.MatePartRepos) → read := hqc.ReadMate(hq.MatePartChanges, hq.MatePartRepos, hq.MatePartStartCandidates)
// witness: internal/tools/hq_change_shared.go | c.MateProjectID == state.ProjectID() || → false ||
// witness: internal/tools/hq_change_shared.go | carried = append(carried, h.Number) → _ = h
// witness: internal/tools/hq_change_shared.go | if slices.Contains(c.Files, f) { → if len(c.Files) > 0 {
func TestDescribeChange_HCSharedFiles_AHandoverNamesTheAcceptedChangesItMeets(t *testing.T) {
	t.Parallel()
	const none = ""
	for _, tc := range []struct {
		name, candidate, holds string
		diffFails, unread      bool
		want                   string
	}{
		{name: "another Mate's accepted change", candidate: `"mateProjectId":"other","files":["src/menu.tsx","docs/a.md"]`, want: "#9 (Menu) in src/menu.tsx of code. Tell the person"},
		{name: "this Mate's own", candidate: `"mateProjectId":"project","files":["src/menu.tsx"]`, want: none},
		{name: "one this change carries", candidate: `"mateProjectId":"other","files":["src/menu.tsx"]`, holds: `"holds":[{"number":9}],`, want: none},
		{name: "other files", candidate: `"mateProjectId":"other","files":["docs/a.md"]`, want: none},
		{name: "files not counted", candidate: `"mateProjectId":"other","files":null`, want: none},
		{name: "the branch's files unread", candidate: `"mateProjectId":"other","files":["src/menu.tsx"]`, diffFails: true, want: none},
		{name: "the accepted changes unread", candidate: `"mateProjectId":"other","files":["src/menu.tsx"]`, unread: true, want: none},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
				return previewTestAnswer(hqtest.Change(t, "edit.handover")), nil
			})
			state := strings.Replace(hqtest.DraftState("code"), `"changes":[{`, `"startCandidates":{"code":[{"number":9,"title":"Menu","acceptedVersion":1,`+tc.candidate+`}]},"changes":[{`+tc.holds, 1)
			rig.d.rt.HQ.HTTP.(*stateAnswerHQ).set(state)
			if tc.unread {
				rig.d.rt.HQ.HTTP.(*stateAnswerHQ).refused = hq.MatePartStartCandidates
			}
			rig.d.ssh.(*leaseStubSSH).fn = func(command string) ([]byte, error) {
				if strings.Contains(command, "diff --name-only") {
					if tc.diffFails {
						return nil, fmt.Errorf("exit 3")
					}
					return []byte("src/menu.tsx\nsrc/own.tsx\n"), nil
				}
				return draftCheckout{}.checkout(command)
			}
			body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true})
			var answer changeDescriptionResult
			if err := json.Unmarshal([]byte(body), &answer); err != nil || failed || answer.Handover == nil {
				t.Fatalf("handover = %s, want it handed over", body)
			}
			if said := strings.Contains(answer.Message, "Accepted changes of other Mates"); said != (tc.want != none) || !strings.Contains(answer.Message, tc.want) {
				t.Errorf("message = %s, want %q", answer.Message, tc.want)
			}
		})
	}
}

// sentence: HC-STARTFILES
//
// witness: internal/tools/lease.go | if toAgent { → if toAgent || true {
// witness: internal/tools/lease.go | c.FilesTruncated || shown < len(c.Files) → c.FilesTruncated
func TestLeaseStart_HCStartFiles_TheChoicesNameTheFilesAndTheCardDoesNot(t *testing.T) {
	t.Parallel()
	many := make([]string, startFilesShown+1)
	for i := range many {
		many[i] = fmt.Sprintf("src/%d.ts", i)
	}
	offer := &ops.LeaseStartOffer{Repo: "web", Candidates: []hq.StartCandidate{
		{Number: 8, Files: []string{"src/menu.tsx"}}, {Number: 6, Files: many}, {Number: 5, Files: []string{"a"}, FilesTruncated: true}, {Number: 4}}}
	var answer struct {
		Candidates map[string]leaseStartChoices `json:"candidates"`
		Next       string                       `json:"nextActions"`
	}
	if err := json.Unmarshal([]byte(resultText(t, leaseStartOffer(offer))), &answer); err != nil {
		t.Fatal(err)
	}
	got := answer.Candidates["start"].Candidates
	if len(got) != 4 || len(got[0].Files) != 1 || got[0].FilesCut || len(got[1].Files) != startFilesShown || !got[1].FilesCut ||
		!got[2].FilesCut || got[3].Files != nil || !strings.Contains(answer.Next, "no files that they were not counted") {
		t.Fatalf("choices = %+v, next %q", got, answer.Next)
	}
	offer.Ask = &ops.LeaseStartAsk{Reason: ops.StartNothingInCommon, Work: "Menu"}
	if card := resultText(t, leaseStartOffer(offer)); strings.Contains(card, "files") {
		t.Fatalf("card = %s, want no files in it", card)
	}
}
