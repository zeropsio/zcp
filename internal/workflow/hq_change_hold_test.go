package workflow

import "testing"

// witness: internal/workflow/hq_change_hold.go | return holder == HQChangeHeldByPass || holder == "" → return holder != HQChangeHeldByClose
func TestHQChangeHold_HHWait_ADescribeOrCloseWaitsOnlyForAPass(t *testing.T) {
	t.Parallel()
	tests := []struct {
		by, holder HQChangeHolder
		want       bool
	}{
		{HQChangeHeldByDescribe, HQChangeHeldByPass, true},
		{HQChangeHeldByDescribe, "", true},
		{HQChangeHeldByDescribe, HQChangeHeldByDescribe, false},
		{HQChangeHeldByDescribe, HQChangeHeldByClose, false},
		{HQChangeHeldByClose, HQChangeHeldByPass, true},
		{HQChangeHeldByClose, "", true},
		{HQChangeHeldByClose, HQChangeHeldByDescribe, false},
		{HQChangeHeldByClose, HQChangeHeldByClose, false},
		{HQChangeHeldByPass, HQChangeHeldByPass, false},
		{HQChangeHeldByPass, "", false},
		{HQChangeHeldByPass, HQChangeHeldByDescribe, false},
		{HQChangeHeldByPass, HQChangeHeldByClose, false},
	}
	for _, tt := range tests {
		if got := waitsForHolder(tt.by, tt.holder); got != tt.want {
			t.Errorf("a %s meeting a hold by %q waits = %v, want %v", tt.by, tt.holder, got, tt.want)
		}
	}
}
