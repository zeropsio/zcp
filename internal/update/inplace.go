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

// Record is update.json, the one durable state of the updater. It is written (temp, rename, fsync)
// before each side effect, so the disk always names a state the next run can finish.
type Record struct {
	Schema      int       `json:"schema"`
	Phase       Phase     `json:"phase"`
	To          string    `json:"to,omitempty"`
	ToSha       string    `json:"toSha,omitempty"`
	Boot        string    `json:"boot,omitempty"`        // the container boot the candidate is in flight for
	DrainBootID string    `json:"drainBootId,omitempty"` // the Mate boot whose drain said yes
	Failed      string    `json:"failed,omitempty"`
	At          time.Time `json:"at,omitzero"` // the judging write: the judge's deadline counts from it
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
	Opened      bool // the commit's cancel was posted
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
	ActRestartMate               // a hanging candidate serves nothing: restart its unit
	ActLink                      // last-good := to
	ActInstall                   // copy last-good over /usr/local/bin/zcp (the commit's rename)
	ActOpen                      // POST cancel: the committed candidate opens admission
	ActClear                     // write idle, keeping failed
	ActRollBack                  // write rolling_back{failed: to}: from here the exec rule names last-good
)

// ExecTarget is the exec rule of zerops@mate's ExecStart (last-good's zcp): it names the candidate to
// exec only while the record holds it in flight for this container boot, else "" (last-good runs).
func ExecTarget(r Record, boot, lastGood string) string {
	if r.Phase == PhaseJudging && r.Boot == boot && r.To != "" && r.To != lastGood && r.To != r.Failed {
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
			if f.MateBoot == r.DrainBootID && !m.ExitRefused {
				return ActExit
			}
			return ActDrain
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
			switch {
			case f.MateRuns == f.LastGood:
				return ActClear
			case f.MateBoot == r.DrainBootID && !m.ExitRefused:
				return ActExit
			}
			return ActDrain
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
