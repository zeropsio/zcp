package update

import "time"

// The in-place updater's record (docs/spec-mate.md §2.1e; design mate-dev
// notes/designs/2026-12-10-zcp-inplace-update.md §2.0-2.5). The updater is gone from this zcp: the
// release loader decides the versions, and this zcp reads the record an older one left, for the exec
// rule (ExecTarget) and the crossing.

// RecordSchema is the newest shape of update.json this binary reads.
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

// Record is update.json, the one durable state of the in-place updater, as an older zcp wrote it.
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
	// asks the drain as the person asked (docs/spec-mate.md §2.1d).
	Attended bool `json:"attended,omitempty"`
	Force    bool `json:"force,omitempty"`
	// Postponed is the Mate's "not now" to the last drain, until the next offer or commit.
	Postponed    string    `json:"postponed,omitempty"`
	PostponedAt  time.Time `json:"postponedAt,omitzero"`
	PostponedFor string    `json:"postponedFor,omitempty"` // the part and version the Mate postponed
}

// ExecTarget is the exec rule of zerops@mate's ExecStart (last-good's zcp) and of the Mate's start
// job: it names the candidate of part what (WhatZCP, WhatMate) to start only while the record holds it
// in flight for this container boot, else "" (that part's last-good runs).
func ExecTarget(r Record, what, boot, lastGood string) string {
	if r.Phase == PhaseJudging && r.What == what && r.Boot == boot && r.To != "" && r.To != lastGood && r.To != r.Failed {
		return r.To
	}
	return ""
}
