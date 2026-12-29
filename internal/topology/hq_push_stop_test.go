package topology

import (
	"strings"
	"testing"
)

// witness: internal/topology/hq_push_stop.go | return hqStorageFull{used: figures[0], proposed: figures[1], limit: figures[2]}, true → return hqStorageFull{used: figures[0], proposed: figures[2], limit: figures[1]}, true
func TestHQStorageLimit_LPHQFull_ReadsTheThreeFiguresOrNothing(t *testing.T) {
	t.Parallel()
	const line = "!\trefs/heads/feat:refs/heads/feat\t[remote rejected] "
	tests := []struct {
		name string
		said string
		want hqStorageFull
		ok   bool
	}{
		{"the three figures", line + "(storage_limit used_bytes=5261334938 proposed_bytes=5583457484 limit_bytes=5368709120)", hqStorageFull{used: 5261334938, proposed: 5583457484, limit: 5368709120}, true},
		{"the first of two refs", line + "(storage_limit used_bytes=1 proposed_bytes=3 limit_bytes=2)\n" + line + "(storage_limit used_bytes=4 proposed_bytes=6 limit_bytes=5)", hqStorageFull{used: 1, proposed: 3, limit: 2}, true},
		{"a cut line", line + "(storage_limit used_bytes=5261334938 proposed_bytes=5583457484", hqStorageFull{}, false},
		{"a figure no int64 holds", line + "(storage_limit used_bytes=99999999999999999999 proposed_bytes=3 limit_bytes=2)", hqStorageFull{}, false},
		{"another word", line + "(storage_unavailable)", hqStorageFull{}, false},
		{"nothing", "", hqStorageFull{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got, ok := hqStorageLimit(tt.said); got != tt.want || ok != tt.ok {
				t.Errorf("hqStorageLimit(%q) = %+v, %v, want %+v, %v", tt.said, got, ok, tt.want, tt.ok)
			}
		})
	}
}

// witness: internal/topology/hq_push_stop.go | hqObjectLimitPattern.String(), hqPushMemoryPattern.String() → hqPushMemoryPattern.String()
// witness: internal/topology/hq_push_stop.go | match[1], match[2]), Way: pushObjectWay} → match[1], match[2]), Way: pushLimitWay}
func TestHQPushStopped_LPHQStop_EachRefusalForGoodSaysItsOwnWay(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, said, why, way string
	}{
		{"no room", "(storage_limit used_bytes=5261334938 proposed_bytes=5583457484 limit_bytes=5368709120)", "4.9 of 5 GiB", "Owner or Admin"},
		{"a file over the limit", "error: remote unpack failed: object of 120.1 MiB exceeds the 100 MiB limit", "a file of 120.1 MiB, and HQ takes none over 100 MiB", "Take that file out of every commit"},
		{"too much memory", "! [remote rejected] feat -> feat (push needs 1712.4 MiB of git box memory)", "needs 1712.4 MiB of memory", "a part at a time"},
		{"too large for the address", "error: RPC failed; HTTP 413 curl 22 The requested URL returned error: 413", "HTTP 413", "a part at a time"},
		{"over HQ's own push limit", "remote: Git push exceeds limit (5000000000 bytes)", "HTTP 413", "a part at a time"},
		{"later", "! [remote rejected] feat -> feat (repo_unavailable: Git workspace is full, try again in a minute)", "", ""},
		{"HQ's branch rule", "! [remote rejected] feat -> feat (pre-receive hook declined)", "", ""},
		{"no answer", "fatal: unable to access 'https://hq.example/': The requested URL returned error: 503", "", ""},
	}
	for _, tt := range tests {
		stop, ok := HQPushStopped(tt.said)
		if ok != (tt.why != "") || !strings.Contains(stop.Why, tt.why) || !strings.Contains(stop.Way, tt.way) {
			t.Errorf("%s: %+v, %v, want why %q and way %q", tt.name, stop, ok, tt.why, tt.way)
		}
		if found, _ := HQPushStopped(HQPushStopPattern.FindString(tt.said)); found != stop {
			t.Errorf("%s: the pattern's match reads as %+v, want %+v", tt.name, found, stop)
		}
	}
}
