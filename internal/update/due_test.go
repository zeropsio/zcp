package update_test

import (
	"testing"

	"github.com/zeropsio/zcp/internal/update"
)

// IP-PIN: one rule for every build the updater offers, zcp or the Mate.
// witness: internal/update/store.go | 	return !IsRelease(lastGood) || Newer(want, lastGood) → 	return Newer(want, lastGood)
func TestDue_IPPin_APinKeepsADevBuildAndOnlyThePinKeepsIt(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                   string
		want, lastGood, failed string
		pinned, due            bool
	}{
		{"a newer release replaces a release", "v9.390.0", "v9.389.0", "", false, true},
		{"the same release is not offered", "v9.390.0", "v9.390.0", "", false, false},
		{"an older release is not offered", "v9.389.0", "v9.390.0", "", false, false},
		{"a release that failed is not offered again", "v9.390.0", "v9.389.0", "v9.390.0", false, false},
		{"an unpinned dev zcp gives way to the newest release", "v9.390.0", "v9.389.0-3-gabc1234", "", false, true},
		{"an unpinned dev zcp cut after the newest release gives way to it", "v9.390.0", "v9.391.0-1-gabc1234", "", false, true},
		{"an unpinned dev Mate gives way to the newest release", "0.16.5", "0.16.5-dev.abc1234", "", false, true},
		{"a pinned dev zcp stays", "v9.390.0", "v9.389.0-3-gabc1234", "", true, false},
		{"a pinned dev Mate stays", "0.16.6", "0.16.5-dev.abc1234", "", true, false},
		{"a pin keeps no release: a release part still updates", "0.16.6", "0.16.5", "", true, true},
		{"no release known offers nothing", "", "v9.389.0-3-gabc1234", "", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := update.Due(tt.want, tt.lastGood, tt.failed, tt.pinned); got != tt.due {
				t.Errorf("Due(%q, %q, %q, %v) = %v, want %v", tt.want, tt.lastGood, tt.failed, tt.pinned, got, tt.due)
			}
		})
	}
}
