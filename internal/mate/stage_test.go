package mate_test

import (
	"testing"

	"github.com/zeropsio/zcp/internal/mate"
)

type stageCase struct {
	name         string
	flag, up     bool
	link, reason string
}

func checkStages(t *testing.T, want mate.Stage, cases []stageCase) {
	t.Helper()
	for _, c := range cases {
		if got := mate.StageOf(c.flag, c.up, c.link, c.reason); got != want {
			t.Errorf("%s: StageOf(%v, %v, %q, %q) = %q, want %q", c.name, c.flag, c.up, c.link, c.reason, got, want)
		}
	}
}

// witness: internal/mate/stage.go | case !flag: → case !flag && !up:
func TestStageOf_StagePlain_FlagOffIsNoMate(t *testing.T) {
	checkStages(t, mate.StagePlain, []stageCase{
		{"an earlier Mate's linked server", false, true, "linked", ""},
		{"nothing", false, false, "", ""},
	})
}

// witness: internal/mate/stage.go | case !up || reason == reasonStopped: → case reason == reasonStopped:
func TestStageOf_StageInstalling_ServerNotUpInThisStart(t *testing.T) {
	checkStages(t, mate.StageInstalling, []stageCase{
		{"an earlier start's linked file", true, false, "linked", ""},
		{"no file yet", true, false, "", ""},
		{"the server stopped", true, true, "not-linked", "stopped"},
	})
}

// witness: internal/mate/stage.go | return StageUnclaimed → return StageLinking
func TestStageOf_StageUnclaimed_WaitingForAKey(t *testing.T) {
	checkStages(t, mate.StageUnclaimed, []stageCase{
		{"no key", true, true, "not-linked", "no_key"},
	})
}

// witness: internal/mate/stage.go | return StageLinking → return StageUnclaimed
func TestStageOf_StageLinking_KeyWithoutAnOpenLink(t *testing.T) {
	checkStages(t, mate.StageLinking, []stageCase{
		{"starting", true, true, "not-linked", "starting"},
		{"closed", true, true, "not-linked", "closed"},
		{"no link named yet", true, true, "", ""},
	})
}

// witness: internal/mate/stage.go | return StageRefused → return StageLinking
func TestStageOf_StageRefused_KeyRefused(t *testing.T) {
	checkStages(t, mate.StageRefused, []stageCase{
		{"key refused", true, true, "not-linked", "key_refused"},
		{"key without its project", true, true, "not-linked", "key_without_project"},
	})
}

// witness: internal/mate/stage.go | case link == linkLinked: → case link == linkLinked && reason != "":
func TestStageOf_StageMate_Linked(t *testing.T) {
	checkStages(t, mate.StageMate, []stageCase{
		{"linked", true, true, "linked", ""},
	})
}
