package devsup

import "testing"

// witness: internal/devsup/oom.go | return read && exit != nil && exit.Signal == "SIGKILL" && after > before → return read && exit != nil && exit.Signal == "SIGKILL"
func TestOOM_OMKilled_ASigkillWhileTheCgroupsOOMKillsRoseIsAnOOMKill(t *testing.T) {
	t.Parallel()
	events := []byte("low 0\nhigh 0\nmax 2588\noom 1\noom_kill 3\noom_group_kill 0\n")
	n, ok := oomKillsIn(events)
	if !ok || n != 3 {
		t.Fatalf("oomKillsIn = %d %v, want 3", n, ok)
	}
	if _, ok := oomKillsIn([]byte("low 0\n")); ok {
		t.Error("a file without oom_kill read a count")
	}
	kill := &Exit{Code: -1, Signal: "SIGKILL"}
	cases := []struct {
		name          string
		exit          *Exit
		before, after int64
		read, want    bool
	}{
		{"rose", kill, 2, 3, true, true},
		{"same count", kill, 3, 3, true, false},
		{"not read", kill, 2, 3, false, false},
		{"exit code", &Exit{Code: 137}, 2, 3, true, false},
		{"term", &Exit{Code: -1, Signal: "SIGTERM"}, 2, 3, true, false},
	}
	for _, tc := range cases {
		if got := oomKilled(tc.exit, tc.before, tc.after, tc.read); got != tc.want {
			t.Errorf("%s: oomKilled = %v, want %v", tc.name, got, tc.want)
		}
	}
}
