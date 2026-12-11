package updater

import "testing"

// witness: internal/updater/updater.go | return !pinned && update.Newer(want, lastGood) && want != failed → return update.Newer(want, lastGood) && want != failed
func TestUpdater_IPPin_ZCPDue(t *testing.T) {
	tests := []struct {
		name                   string
		want, lastGood, failed string
		pinned, due            bool
	}{
		{"a newer release replaces a release", "v9.390.0", "v9.389.0", "", false, true},
		{"the same release is not offered", "v9.390.0", "v9.390.0", "", false, false},
		{"a release that failed is not offered again", "v9.390.0", "v9.389.0", "v9.390.0", false, false},
		{"a pinned dev build cut at a release tag stays", "v9.390.0", "v9.389.0", "", true, false},
		{"a pinned git-describe dev build stays", "v9.390.0", "v9.389.0-3-gabc1234", "", true, false},
		{"an unpinned git-describe dev build is no release to compare", "v9.390.0", "v9.389.0-3-gabc1234", "", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := zcpDue(tt.want, tt.lastGood, tt.failed, tt.pinned); got != tt.due {
				t.Errorf("zcpDue(%q, %q, %q, %v) = %v, want %v", tt.want, tt.lastGood, tt.failed, tt.pinned, got, tt.due)
			}
		})
	}
}
