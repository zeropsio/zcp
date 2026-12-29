package topology

import "testing"

// witness: internal/topology/hq_not_now.go | return HQStorageFull{Used: figures[0], Proposed: figures[1], Limit: figures[2]}, true → return HQStorageFull{Used: figures[0], Proposed: figures[2], Limit: figures[1]}, true
func TestHQStorageLimit_LPHQFull_ReadsTheThreeFiguresOrNothing(t *testing.T) {
	t.Parallel()
	const line = "!\trefs/heads/feat:refs/heads/feat\t[remote rejected] "
	tests := []struct {
		name string
		said string
		want HQStorageFull
		ok   bool
	}{
		{"the three figures", line + "(storage_limit used_bytes=5261334938 proposed_bytes=5583457484 limit_bytes=5368709120)", HQStorageFull{Used: 5261334938, Proposed: 5583457484, Limit: 5368709120}, true},
		{"the first of two refs", line + "(storage_limit used_bytes=1 proposed_bytes=3 limit_bytes=2)\n" + line + "(storage_limit used_bytes=4 proposed_bytes=6 limit_bytes=5)", HQStorageFull{Used: 1, Proposed: 3, Limit: 2}, true},
		{"a cut line", line + "(storage_limit used_bytes=5261334938 proposed_bytes=5583457484", HQStorageFull{}, false},
		{"a figure no int64 holds", line + "(storage_limit used_bytes=99999999999999999999 proposed_bytes=3 limit_bytes=2)", HQStorageFull{}, false},
		{"another word", line + "(storage_unavailable)", HQStorageFull{}, false},
		{"nothing", "", HQStorageFull{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got, ok := HQStorageLimit(tt.said); got != tt.want || ok != tt.ok {
				t.Errorf("HQStorageLimit(%q) = %+v, %v, want %+v, %v", tt.said, got, ok, tt.want, tt.ok)
			}
		})
	}
}
