package update

import "testing"

// A dev zcp placed under an active dev pin (docs/spec-mate.md §2.1a) is kept: an idle run neither
// puts last-good back over it nor stops at it, so a Mate release is still offered, and a Mate update's
// commit leaves it in place. Without the pin the foreign write is undone (INV-F).
// witness: internal/update/inplace.go | 	case !f.BinIsLastGood && !f.DevKept: → 	case !f.BinIsLastGood:
func TestInplace_DevPin_KeepsAHandPlacedZCP(t *testing.T) {
	t.Parallel()
	idle := Record{Phase: PhaseIdle}
	mateCommit := Record{Phase: PhaseJudging, What: WhatMate, To: "0.16.2"}
	tests := []struct {
		name string
		r    Record
		f    Facts
		want Action
	}{
		{"idle, no pin: put back", idle, Facts{Mate: MateServing}, ActPutBack},
		{"idle, pinned dev zcp: done", idle, Facts{Mate: MateServing, DevKept: true}, ActDone},
		{"idle, pinned dev zcp, a Mate release: offer", idle, Facts{Mate: MateServing, DevKept: true, Offer: "0.16.2", LastGood: "0.16.1"}, ActOffer},
		{"a Mate commit, no pin: install last-good", mateCommit, Facts{Mate: MateServing, LastGood: "0.16.2"}, ActInstall},
		{"a Mate commit, pinned dev zcp: open", mateCommit, Facts{Mate: MateServing, LastGood: "0.16.2", DevKept: true}, ActOpen},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := Next(tt.r, tt.f, Memory{}); got != tt.want {
				t.Errorf("Next = %v, want %v", got, tt.want)
			}
		})
	}
}
