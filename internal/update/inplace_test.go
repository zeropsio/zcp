package update

import (
	"testing"
	"time"
)

// A serving Mate that runs the wrong version is moved at most once per boot and only until the
// judge's deadline: the drained boot exits once, the next boot is drained again, and a deadline gone
// ends judging in a roll-back and rolling back in a clear.
// witness: internal/update/inplace.go | 	case r.What == WhatZCP && m.Reloaded, m.Exited: → 	case r.What == WhatZCP && m.Reloaded:
func TestInplace_IPBound_ServingWrongVersionEndsAtTheDeadline(t *testing.T) {
	t.Parallel()
	judging := Record{Phase: PhaseJudging, To: "9.2.0", DrainBootID: "m1"}
	rolling := Record{Phase: PhaseRollingBack, To: "9.2.0", DrainBootID: "m1"}
	serving := func(boot string, gone bool) Facts {
		return Facts{BinIsLastGood: true, LastGood: "9.1.0", Mate: MateServing, MateBoot: boot, MateRuns: "9.1.0", DeadlineGone: gone}
	}
	tests := []struct {
		name string
		r    Record
		f    Facts
		m    Memory
		want Action
	}{
		{"judging: the drained boot exits", judging, serving("m1", false), Memory{}, ActExit},
		{"judging: an exit sent waits for the next boot", judging, serving("m1", false), Memory{Exited: true}, ActWait},
		{"judging: a refused exit drains again", judging, serving("m1", false), Memory{ExitRefused: true}, ActDrain},
		{"judging: a new boot is drained", judging, serving("m2", false), Memory{Exited: true}, ActDrain},
		{"judging: the deadline rolls back", judging, serving("m1", true), Memory{}, ActRollBack},
		{"rolling back: the drained boot exits", rolling, Facts{BinIsLastGood: true, LastGood: "9.1.0", Mate: MateServing, MateBoot: "m1", MateRuns: "9.2.0"}, Memory{}, ActExit},
		{"rolling back: the deadline clears", rolling, Facts{BinIsLastGood: true, LastGood: "9.1.0", Mate: MateServing, MateBoot: "m1", MateRuns: "9.2.0", DeadlineGone: true}, Memory{}, ActClear},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := Next(tt.r, tt.f, tt.m); got != tt.want {
				t.Errorf("Next = %v, want %v", got, tt.want)
			}
		})
	}
}

// A zcp update reloads the supervisor under the running server: the reload waits for a drain this run
// saw answer yes (its hold is the reload's fence), is sent once per phase, and a Mate update still exits.
// witness: internal/update/inplace.go | 	case r.What == WhatZCP && !m.Drained: → 	case false:
func TestInplace_IPReload_ZCPUpdateKeepsTheServer(t *testing.T) {
	t.Parallel()
	judging := Record{Phase: PhaseJudging, What: WhatZCP, To: "9.2.0", DrainBootID: "m1"}
	rolling := Record{Phase: PhaseRollingBack, What: WhatZCP, To: "9.2.0", DrainBootID: "m1"}
	mateJudging := Record{Phase: PhaseJudging, What: WhatMate, To: "0.16.2", DrainBootID: "m1"}
	serving := func(boot, runs string) Facts {
		return Facts{BinIsLastGood: true, LastGood: "9.1.0", Mate: MateServing, MateBoot: boot, MateRuns: runs}
	}
	drained := Memory{Drained: true}
	tests := []struct {
		name string
		r    Record
		f    Facts
		m    Memory
		want Action
	}{
		{"judging: an earlier run's drain is drained again", judging, serving("m1", "9.1.0"), Memory{}, ActDrain},
		{"judging: this run's drain reloads", judging, serving("m1", "9.1.0"), drained, ActReload},
		{"judging: a reload sent waits", judging, serving("m1", "9.1.0"), Memory{Drained: true, Reloaded: true}, ActWait},
		{"judging: another boot is drained", judging, serving("m2", "9.1.0"), drained, ActDrain},
		{"judging: the reloaded candidate is judged", judging, Facts{BinIsLastGood: true, LastGood: "9.1.0", Mate: MateServing, MateBoot: "m1", MateRuns: "9.2.0", Healthy: true}, drained, ActLink},
		{"rolling back: this run's drain reloads last-good", rolling, serving("m1", "9.2.0"), drained, ActReload},
		{"rolling back: last-good runs", rolling, serving("m1", "9.1.0"), Memory{Drained: true, Reloaded: true}, ActClear},
		{"a Mate update exits", mateJudging, Facts{BinIsLastGood: true, LastGood: "0.16.1", Mate: MateServing, MateBoot: "m1", MateRuns: "0.16.1"}, drained, ActExit},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := Next(tt.r, tt.f, tt.m); got != tt.want {
				t.Errorf("Next = %v, want %v", got, tt.want)
			}
		})
	}
}

// After the fenced exit the updater restarts the unit the moment systemd holds off its next start
// (auto-restart), waits while the drained boot still stops, and leaves a unit that started again or
// stopped to itself.
// witness: internal/update/inplace.go | 	case sub == "auto-restart": → 	case false:
func TestInplace_IPPrompt_ExitedMateStartsWithoutThePause(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		sub  string
		pid  int
		want AfterExit
	}{
		{"the drained boot still runs", "running", 41, AfterExitWait},
		{"the drained boot stops", "stop-sigterm", 41, AfterExitWait},
		{"systemd holds off the next start", "auto-restart", 0, AfterExitRestart},
		{"systemd started it again", "running", 77, AfterExitDone},
		{"an operator stopped it", "dead", 0, AfterExitDone},
		{"it failed", "failed", 0, AfterExitDone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := StartAfterExit(tt.sub, tt.pid, 41); got != tt.want {
				t.Errorf("StartAfterExit(%q, %d) = %v, want %v", tt.sub, tt.pid, got, tt.want)
			}
		})
	}
}

// A Mate's loop is counted from NRestarts as the updater read it, also after its own restart following
// the fenced exit: a container whose unit was restarted 15 times before is not looping at 15, and is
// at three more.
// witness: internal/update/inplace.go | func (c *LoopCount) From(n int) { c.from, c.set = n, true } → func (c *LoopCount) From(n int) { c.from, c.set = 0, true }
func TestInplace_IPLoop_CountedFromTheUnitsOwnRestarts(t *testing.T) {
	t.Parallel()
	var c LoopCount
	c.Read(15) // the run's first read, in judging
	c.From(15) // the updater restarted the unit after the fenced exit
	c.Read(15)
	if c.Looping(15) {
		t.Fatal("a Mate restarted 15 times before the update is looping right after the updater's restart")
	}
	if c.Looping(17) {
		t.Fatal("two restarts are a loop")
	}
	if !c.Looping(18) {
		t.Fatal("three restarts past the count are not a loop")
	}
	c.Forget() // the phase changed: it counts its own restarts
	c.Read(18)
	if c.Looping(18) {
		t.Fatal("restarts of the phase before count in the next one")
	}
}

// IP-NOTNOW: a not now ends a person's request with the offer it started: the next drain asks
// with the policy and unforced, while the versions asked for, the failed marks and the reason
// stay; a phase past draining keeps the request's modes.
// witness: internal/update/inplace.go | 		Want: r.Want, WantMate: r.WantMate, → 		Want: r.Want, WantMate: r.WantMate, Attended: r.Attended,
func TestNotNow_IPNotNow_EndsTheRequestWithItsOffer(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 13, 18, 7, 39, 0, time.UTC)
	tests := []struct {
		name string
		r    Record
		want Record
	}{
		{
			"an attended offer turns idle and automatic",
			Record{Phase: PhaseDraining, What: WhatMate, To: "0.16.611", Attended: true, WantMate: "0.16.611-dev.1", FailedMate: "0.16.610"},
			Record{Phase: PhaseIdle, WantMate: "0.16.611-dev.1", FailedMate: "0.16.610", Postponed: "a turn runs", PostponedAt: at, PostponedFor: "mate 0.16.611"},
		},
		{
			"a forced offer turns idle and unforced",
			Record{Phase: PhaseDraining, What: WhatZCP, To: "v9.4.0", Attended: true, Force: true, Want: "v9.4.0"},
			Record{Phase: PhaseIdle, Want: "v9.4.0", Postponed: "a turn runs", PostponedAt: at, PostponedFor: "zcp v9.4.0"},
		},
		{
			"rolling back keeps its phase and the request's modes",
			Record{Phase: PhaseRollingBack, What: WhatMate, To: "0.16.611", Attended: true, DrainBootID: "b1"},
			Record{Phase: PhaseRollingBack, What: WhatMate, To: "0.16.611", Attended: true, DrainBootID: "b1", Postponed: "a turn runs", PostponedAt: at, PostponedFor: "mate 0.16.611"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := NotNow(tt.r, "a turn runs", at); got != tt.want {
				t.Errorf("NotNow = %+v, want %+v", got, tt.want)
			}
		})
	}
}
