package update

import "time"

// In-place update of zcp in a Mate container (docs/spec-mate.md §2.1e; design mate-dev
// notes/designs/2026-12-10-zcp-inplace-update.md §2.0-2.5). One unit, zcp-update.service, runs the
// updater; every run reads the record and the facts, asks Next for one step, performs it and asks again.
// Next is pure, so the exhaustive model in inplace_model_test.go runs this very function.

// RecordSchema is the shape of update.json this binary reads and writes.
const RecordSchema = 1

// Phase is where the transaction in update.json stands.
type Phase string

const (
	PhaseIdle        Phase = "idle"
	PhaseDraining    Phase = "draining"     // a release is offered; the Mate is asked to drain
	PhaseJudging     Phase = "judging"      // the candidate is in flight for one container boot
	PhaseRollingBack Phase = "rolling_back" // the candidate is marked failed; last-good is brought back
)

// What a transaction updates: zcp itself or the Mate server (design §2.2, one machine for both).
const (
	WhatZCP  = "zcp"
	WhatMate = "mate"
)

// CandidateEnv marks a Mate server's boot under judgement (docs/mate-contract.md, the updater seam): it admits no
// work until the commit's cancel.
const CandidateEnv = "ZCP_UPDATE_CANDIDATE"

// Record is update.json, the one durable state of the updater. It is written (temp, rename, fsync)
// before each side effect, so the disk always names a state the next run can finish.
type Record struct {
	Schema      int       `json:"schema"`
	Phase       Phase     `json:"phase"`
	What        string    `json:"what,omitempty"` // WhatZCP or WhatMate while a transaction is in flight
	To          string    `json:"to,omitempty"`
	ToSha       string    `json:"toSha,omitempty"`
	Boot        string    `json:"boot,omitempty"`        // the container boot the candidate is in flight for
	DrainBootID string    `json:"drainBootId,omitempty"` // the Mate boot whose drain said yes
	Failed      string    `json:"failed,omitempty"`
	At          time.Time `json:"at,omitzero"` // the last phase write: the judge's deadline counts from judging's
	// FailedZCP and FailedMate are every rollback's mark per part, written in the same write as Failed,
	// so staging never offers a marked version again (INV3) whichever part the next transaction moves.
	FailedZCP  string `json:"failedZcp,omitempty"`
	FailedMate string `json:"failedMate,omitempty"`
	// Want is the version a request named (a test prerelease); "" offers the newest release.
	Want string `json:"want,omitempty"`
	// WantMate is the Mate build a request named (a dev build `zcp mate update <tarball>` placed).
	WantMate string `json:"wantMate,omitempty"`
	// Attended and Force are the requests' modes, kept until the transaction ends so a restarted run
	// asks the drain as the person asked (docs/spec-mate.md §2.1d); a not now ends it (NotNow).
	Attended bool `json:"attended,omitempty"`
	Force    bool `json:"force,omitempty"`
	// Postponed is the Mate's "not now" to the last drain, until the next offer or commit.
	Postponed    string    `json:"postponed,omitempty"`
	PostponedAt  time.Time `json:"postponedAt,omitzero"`
	PostponedFor string    `json:"postponedFor,omitempty"` // the part and version the Mate postponed
}

// JudgeDeadline bounds a candidate that neither answers nor exits; its miss is a slow but good candidate
// rolled back.
const JudgeDeadline = 5 * time.Minute

// MateState is what the updater observes of zerops@mate.
type MateState uint8

const (
	MateWait    MateState = iota // starting, restarting or migrating: wait for its next event
	MateStopped                  // the unit is inactive: nothing in it holds work
	MateServing                  // the loopback readiness route answers (MateBoot, MateRuns)
	MateLooping                  // restarted three times since the updater's exit with no answer
	MateHanging                  // the candidate runs, never answers, and the judge's deadline passed
)

// Facts are read afresh before every step.
type Facts struct {
	Boot          string // this container's boot id
	BinIsLastGood bool   // /usr/local/bin/zcp is last-good's binary
	LastGood      string
	Offer         string // the newest zcp release, staged ("" when none is known)
	Mate          MateState
	MateBoot      string // the boot id the serving Mate answered with
	MateRuns      string // the zcp version the serving unit's main process runs
	Healthy       bool   // the serving candidate passed the judge's checks
	DeadlineGone  bool   // JudgeDeadline passed since Record.At
}

// Memory is what one run learned that the disk does not hold; a new run starts without it.
type Memory struct {
	ExitRefused bool // the Mate refused the fenced exit: its drain no longer holds, so drain again
	Opened      bool // the commit's cancel was answered
	Exited      bool // the fenced exit (or a protocol-1 restart) was sent to the drained boot: wait for its next boot
	// Drained is this run's own drain answered yes. Its hold keeps admission closed far longer than a
	// run takes from the yes to its reload (the drain's deadline, 10 minutes), so it is the reload's fence.
	Drained bool
	// Reloaded is the reload sent toward this phase's version: wait for the supervisor to run it.
	Reloaded bool
}

// Action is one step of a run.
type Action uint8

const (
	ActDone        Action = iota // the run ends
	ActWait                      // wait for the Mate's next event, then read the facts again
	ActStartMate                 // start the stopped unit
	ActPutBack                   // copy last-good over /usr/local/bin/zcp (temp + rename)
	ActOffer                     // write draining{to: Facts.Offer}
	ActDrain                     // ask the drain; yes writes drainBootId, not now ends the run (from draining: idle)
	ActJudge                     // write judging{boot, at}: the one write that is the whole swap
	ActExit                      // POST exit {drainBootId}; a refusal sets Memory.ExitRefused
	ActReload                    // SIGHUP to the unit's main process: zcp execs the exec rule's zcp, the server runs on
	ActRestartMate               // a hanging candidate serves nothing: restart its unit
	ActLink                      // last-good := to
	ActInstall                   // copy last-good over /usr/local/bin/zcp (the commit's rename)
	ActOpen                      // POST cancel: the committed candidate opens admission
	ActClear                     // write idle, keeping failed
	ActRollBack                  // write rolling_back{failed: to}: from here the exec rule names last-good
)

// ExecTarget is the exec rule of zerops@mate's ExecStart (last-good's zcp) and of the Mate's start
// job: it names the candidate of part what (WhatZCP, WhatMate) to start only while the record holds it
// in flight for this container boot, else "" (that part's last-good runs).
func ExecTarget(r Record, what, boot, lastGood string) string {
	if r.Phase == PhaseJudging && r.What == what && r.Boot == boot && r.To != "" && r.To != lastGood && r.To != r.Failed {
		return r.To
	}
	return ""
}

// Next is the updater's whole decision: the one step to take from this record and these facts.
func Next(r Record, f Facts, m Memory) Action {
	if f.Mate == MateStopped {
		return ActStartMate // an operator's stop: an inactive unit holds no work
	}
	switch r.Phase {
	case PhaseDraining:
		switch {
		case f.Mate == MateServing && r.DrainBootID != "" && r.DrainBootID == f.MateBoot:
			return ActJudge
		case f.Mate == MateServing:
			return ActDrain
		case f.Mate == MateLooping || f.Mate == MateHanging:
			return ActJudge // not there: nothing to drain
		}
		return ActWait
	case PhaseJudging:
		switch {
		case r.To == f.LastGood:
			return finishCommit(f, m)
		case r.Boot != f.Boot:
			return ActRollBack // the container restarted under the candidate: marked, never retried here
		}
		switch f.Mate {
		case MateServing:
			if f.MateRuns == r.To {
				if f.Healthy {
					return ActLink
				}
				return ActRollBack
			}
			if f.DeadlineGone {
				return ActRollBack // the starts never ran the candidate: no endless drain and exit
			}
			return exitOrDrain(r, f, m)
		case MateLooping, MateHanging:
			return ActRollBack
		case MateWait, MateStopped:
		}
		if f.DeadlineGone {
			return ActRollBack
		}
		return ActWait
	case PhaseRollingBack:
		switch f.Mate {
		case MateServing:
			if f.MateRuns == f.LastGood || f.DeadlineGone {
				return ActClear // a Mate that never comes back on last-good is left as it runs, marked failed
			}
			return exitOrDrain(r, f, m)
		case MateHanging:
			return ActRestartMate
		case MateWait, MateStopped, MateLooping:
		}
		return ActWait // systemd's next start runs last-good
	case PhaseIdle:
	}
	switch {
	case !f.BinIsLastGood:
		return ActPutBack // a foreign write is undone, never judged
	case f.Offer != "" && f.Offer != f.LastGood && f.Offer != r.Failed:
		return ActOffer
	}
	return ActDone
}

// exitOrDrain moves a serving Mate that runs the wrong version: the boot the drain bound exits once,
// then the updater waits for its next boot; any other boot is drained first. A zcp update never ends
// the server: the supervisor reloads itself under it (docs/mate-contract.md, the updater seam), and a supervisor that
// crashes instead takes the unit down, so the reload waits for a drain this run saw answer yes.
func exitOrDrain(r Record, f Facts, m Memory) Action {
	switch {
	case f.MateBoot != r.DrainBootID || m.ExitRefused:
		return ActDrain
	case r.What == WhatZCP && !m.Drained:
		return ActDrain
	case r.What == WhatZCP && m.Reloaded, m.Exited:
		return ActWait
	case r.What == WhatZCP:
		return ActReload
	}
	return ActExit
}

// NotNow is the record the Mate's not now to a drain leaves, postponed for why at at. A draining
// offer's transaction ends there: the record turns idle with only what outlives it (the failed marks,
// the versions asked for), and a request's modes end with it, so the next offer asks with the
// organization's policy rather than closing a busy Mate at once again (docs/spec-mate.md §2.1d).
// Any other phase's transaction goes on as it was asked.
func NotNow(r Record, why string, at time.Time) Record {
	next := r
	next.Postponed, next.PostponedAt, next.PostponedFor = why, at, r.What+" "+r.To
	if r.Phase != PhaseDraining {
		return next
	}
	return Record{Phase: PhaseIdle, Failed: r.Failed, FailedZCP: r.FailedZCP, FailedMate: r.FailedMate,
		Want: r.Want, WantMate: r.WantMate,
		Postponed: why, PostponedAt: at, PostponedFor: next.PostponedFor}
}

// LoopCount is where the updater counts a Mate's loop from: a Mate that does not answer is looping once
// its unit's NRestarts is three past the count. The count is read from the unit, never assumed:
// NRestarts keeps every restart since the container booted, and the updater's own restart after the
// fenced exit neither flushes nor adds to it (systemd 255), so a count assumed to start from zero
// judges every Mate restarted three times before as looping.
type LoopCount struct {
	from int
	set  bool
}

// Read takes n, the unit's NRestarts, as the count unless one is held.
func (c *LoopCount) Read(n int) {
	if !c.set {
		c.from, c.set = n, true
	}
}

// From counts from n, the unit's NRestarts read before the updater restarted it.
func (c *LoopCount) From(n int) { c.from, c.set = n, true }

// Forget drops the count, so the next Read takes it: a phase counts only its own restarts.
func (c *LoopCount) Forget() { c.set = false }

// Looping says whether NRestarts n is three restarts past the count.
func (c LoopCount) Looping(n int) bool { return c.set && n-c.from >= 3 }

// AfterExit is what the updater does with the Mate's unit once the fenced exit was accepted.
type AfterExit uint8

const (
	AfterExitWait    AfterExit = iota // the drained boot is still stopping
	AfterExitRestart                  // systemd holds off the next start: restart the unit now
	AfterExitDone                     // the unit started again or stopped by itself: leave it
)

// StartAfterExit reads the unit after the fenced exit by its sub-state and main pid. A Mate that ended
// for the update is started at once: systemd's RestartSec pause (3 s) is a crash loop's brake, and a
// manual restart skips it. Only the exit's own holdoff is cut; a crash keeps the pause.
func StartAfterExit(sub string, pid, exitedPID int) AfterExit {
	switch {
	case sub == "auto-restart":
		return AfterExitRestart
	case sub == "dead" || sub == "failed" || (pid > 0 && pid != exitedPID):
		return AfterExitDone
	}
	return AfterExitWait
}

// finishCommit finishes a commit whose link is written; each of its steps is idempotent.
func finishCommit(f Facts, m Memory) Action {
	switch {
	case !f.BinIsLastGood:
		return ActInstall
	case !m.Opened:
		return ActOpen
	}
	return ActClear
}
