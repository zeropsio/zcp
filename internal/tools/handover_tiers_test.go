package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/runtime"
)

// sentence: HC-TIERSREFUSED
//
// witness: internal/tools/hq_change_description.go | refusedAfter(err, append(callerLines, included.line)) → err
// witness: internal/tools/hq_change_description.go | after.Message += said → _ = said
func TestHandoverTiers_HCTiersRefused_ARefusalSaysWhatWasWrittenBeforeIt(t *testing.T) {
	t.Parallel()
	lab, hqc, draft, head, _ := takeOutLab(t)
	const leased = "apipool-2 now serves this branch."

	_, err := handoverTiers(t.Context(), hqc, ops.LeaseDeps{StateDir: lab.stateDir}, lab.hq.client(), runtime.Info{}, serverWork{},
		changeTarget{AppID: labApp, Repo: "app"}, hq.NewMateState(hq.MateFacts{Changes: []hq.MateChange{}}), draft.Change.Number+1, "take-press",
		&handoverAsk{Handover: true, Heads: map[string]string{"app": head}}, []string{leased})

	if err == nil || !strings.Contains(err.Error(), "Nothing was handed over") || !strings.HasSuffix(err.Error(), " "+leased) {
		t.Fatalf("refusal = %v, want it to end with %q", err, leased)
	}
}
