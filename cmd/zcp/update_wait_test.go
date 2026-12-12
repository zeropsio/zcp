package main

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/update"
)

// witness: cmd/zcp/update_run.go | case to != "" && lastGood == to && whole: → case to != "" && lastGood == to:
func TestUpdate_IPWAIT_Verdict(t *testing.T) {
	t.Parallel()
	idle := update.Record{Schema: 1, Phase: update.PhaseIdle}
	cases := []struct {
		name     string
		what, to string
		rec      update.Record
		lastGood string
		whole    bool
		code     int
		says     string
	}{
		{"zcp committed and installed", update.WhatZCP, "v1.0.0-dev.abc", idle, "v1.0.0-dev.abc", true, 0, "committed zcp v1.0.0-dev.abc"},
		{"zcp linked but not installed", update.WhatZCP, "v1.0.0-dev.abc", idle, "v1.0.0-dev.abc", false, 3, "not taken"},
		{"mate committed", update.WhatMate, "0.16.1-dev.abc", idle, "0.16.1-dev.abc", true, 0, "committed mate 0.16.1-dev.abc"},
		{"rolled back", update.WhatZCP, "v1.0.0-dev.abc", update.Record{Phase: update.PhaseIdle, FailedZCP: "v1.0.0-dev.abc"}, "v0.9.0", true, 1, "rolled back zcp v1.0.0-dev.abc"},
		{"the other part's mark is no rollback", update.WhatZCP, "0.16.1", update.Record{Phase: update.PhaseIdle, FailedMate: "0.16.1"}, "v0.9.0", true, 3, "not taken"},
		{"postponed", update.WhatMate, "0.16.1-dev.abc", update.Record{Phase: update.PhaseIdle, Postponed: "a turn runs", PostponedFor: "mate 0.16.1-dev.abc"}, "0.16.0", true, 3, "postponed mate 0.16.1-dev.abc: a turn runs"},
		{"in flight", update.WhatZCP, "v1.0.0-dev.abc", update.Record{Phase: update.PhaseJudging, What: update.WhatZCP, To: "v1.0.0-dev.abc"}, "v0.9.0", true, 3, "in flight: judging"},
		{"newest release committed", update.WhatZCP, "", idle, "v1.0.0", true, 0, "committed zcp v1.0.0"},
		{"not taken", update.WhatZCP, "v1.0.0-dev.abc", idle, "v0.9.0", true, 3, "not taken: zcp last-good is v0.9.0"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			code, line := waitVerdict(c.what, c.to, c.rec, c.lastGood, c.whole)
			if code != c.code || !strings.Contains(line, c.says) {
				t.Errorf("waitVerdict = %d %q, want %d containing %q", code, line, c.code, c.says)
			}
		})
	}
}
