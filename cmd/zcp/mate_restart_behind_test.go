package main

import "testing"

// witness: cmd/zcp/mate_restart.go | return update.Due(latest, installed, "", false, pinned) → return update.Due(latest, installed, "", false, false)
func TestMateStatus_MSTPin_ZCPBehindUnderPin(t *testing.T) {
	tests := []struct {
		installed, latest string
		pinned, behind    bool
	}{
		{"v9.389.0", "v9.390.0", false, true},
		{"v9.389.0", "v9.390.0", true, true},
		{"v9.389.0-3-gabc1234", "v9.390.0", false, true},
		{"v9.389.0-3-gabc1234", "v9.389.0", false, true},
		{"v9.391.0-3-gabc1234", "v9.390.0", false, true},
		{"v9.389.0-3-gabc1234", "v9.390.0", true, false},
		{"v9.390.0", "v9.390.0", false, false},
		{"v9.390.0", "", false, false},
	}
	for _, tt := range tests {
		if got := zcpBehind(tt.installed, tt.latest, tt.pinned); got != tt.behind {
			t.Errorf("zcpBehind(%q, %q, %v) = %v, want %v", tt.installed, tt.latest, tt.pinned, got, tt.behind)
		}
	}
}
