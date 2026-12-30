package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// The Mate releases leases through `zcp lease release` (DP-35 and DP-40).
// Its answer is a contract the Mate decodes by exit code.

// The exit codes of `zcp lease release`.
const (
	LeaseReleaseExitReleased = 0
	LeaseReleaseExitFailed   = 1
	LeaseReleaseExitRefused  = 3
)

// LeaseReleaseAnswer is `zcp lease release --json`'s answer. Exactly one of
// its shapes is written (MarshalJSON): released, refused, or error — an error
// beside the leases the call did release when the orchestrator would not
// release one of them.
type LeaseReleaseAnswer struct {
	Released []LeaseReleasedEntry
	Refused  []LeaseRefusedEntry
	// Error is the failure's message; "" when the call did not fail.
	Error string
	// None names earlier returns or explains why an ID matched no lease.
	None string
	// Failure is the rest of the failure's wire beside Error
	// (LeaseReleaseFailedAnswer sets both).
	Failure *LeaseReleaseFailure
}

// LeaseReleaseFailure is the error wire of a failed release beside its
// message: the code, the suggestion, the source's whole output as diagnostic
// and the failure's class (platform.ClassOf) — so the Mate reads the cause,
// never the message alone.
type LeaseReleaseFailure struct {
	Code       string              `json:"code,omitempty"`
	Suggestion string              `json:"suggestion,omitempty"`
	APICode    string              `json:"apiCode,omitempty"`
	Diagnostic string              `json:"diagnostic,omitempty"`
	Class      platform.ErrorClass `json:"class,omitempty"`
}

// LeaseReleaseFailedAnswer is the answer of a call err failed: its message,
// and the rest of its wire as convertError writes it.
func LeaseReleaseFailedAnswer(err error) LeaseReleaseAnswer {
	var a LeaseReleaseAnswer
	a.Error, a.Failure = leaseReleaseFailure(err)
	return a
}

// leaseReleaseFailure is err's message and the rest of its wire.
func leaseReleaseFailure(err error) (string, *LeaseReleaseFailure) {
	var pe *platform.PlatformError
	if !errors.As(err, &pe) {
		pe = platform.NewPlatformError(platform.ErrUnknown, err.Error(), "")
	}
	w := platformErrorToWire(pe)
	return w.Error, &LeaseReleaseFailure{Code: w.Code, Suggestion: w.Suggestion, APICode: w.APICode, Diagnostic: w.Diagnostic, Class: platform.ClassOf(err)}
}

// LeaseReleasedEntry is a lease the call released and what became of its
// container (ops.LeaseView.ReleaseOutcome: kept-warm, removed, reset or lost).
type LeaseReleasedEntry struct {
	Lease    string `json:"lease"`
	Outcome  string `json:"outcome"`
	Recovery string `json:"recovery,omitempty"`
}

// LeaseRefusedEntry is a lease that keeps its branch: the unsaved work a
// release would lose, or how many other live sessions use it.
type LeaseRefusedEntry struct {
	Lease   string             `json:"lease"`
	Unsaved *LeaseUnsavedEntry `json:"unsaved,omitempty"`
	InUse   *LeaseInUseEntry   `json:"inUse,omitempty"`
}

// LeaseUnsavedEntry is a lease's unsaved work: its uncommitted and untracked
// files (`git status --porcelain` lines) and the ignored ones only it holds
// ("!! <path>"), its commits on no remote branch ("<short sha> <subject>") and
// its stashes ("stash@{0}: …"), the first 20 of each.
type LeaseUnsavedEntry struct {
	Files   []string `json:"files"`
	Commits []string `json:"commits"`
}

// LeaseInUseEntry is how many live zcp sessions other than the lease's
// acquirer reused it.
type LeaseInUseEntry struct {
	Sessions int `json:"sessions"`
}

// MarshalJSON writes the answer's one shape: {"error": …} (with "released"
// when some leases went), {"refused": […]}, or {"released": […]} — an empty
// list, with "none" saying so, when a release by id matched no lease.
func (a LeaseReleaseAnswer) MarshalJSON() ([]byte, error) {
	switch {
	case a.Error != "":
		failure := a.Failure
		if failure == nil {
			failure = &LeaseReleaseFailure{}
		}
		out := struct {
			Error string `json:"error"`
			*LeaseReleaseFailure
			Released []LeaseReleasedEntry `json:"released,omitempty"`
		}{a.Error, failure, a.Released}
		return json.Marshal(out)
	case len(a.Refused) > 0:
		return json.Marshal(struct {
			Refused []LeaseRefusedEntry `json:"refused"`
		}{a.Refused})
	}
	released := a.Released
	if released == nil {
		released = []LeaseReleasedEntry{}
	}
	return json.Marshal(struct {
		Released []LeaseReleasedEntry `json:"released"`
		None     string               `json:"none,omitempty"`
	}{released, a.None})
}

// ReleaseLeaseBranchAnswer is `zcp lease release`'s release of branch of repo
// over deps, and its exit code.
func ReleaseLeaseBranchAnswer(ctx context.Context, deps ops.LeaseDeps, repo, branch string) (LeaseReleaseAnswer, int) {
	return releaseLeaseBranchAnswer(ctx, deps, repo, branch, workflow.ProcessAlive)
}

// releaseLeaseBranchAnswer is ReleaseLeaseBranchAnswer, alive telling a live
// zcp session from an ended one.
func releaseLeaseBranchAnswer(ctx context.Context, deps ops.LeaseDeps, repo, branch string, alive func(pid int, start string) bool) (LeaseReleaseAnswer, int) {
	group, err := ops.LeaseBranchGroup(deps.StateDir, repo, branch)
	if err != nil {
		// A branch zcp holds no lease of, or only the Mate's (DP-40), fails
		// saying so, naming the Mate's leases: never an empty success while
		// a container stays held.
		return LeaseReleaseFailedAnswer(err), LeaseReleaseExitFailed
	}
	var inUse []LeaseRefusedEntry
	for _, l := range group {
		if n := leaseSessionsSharing(deps.StateDir, l, alive); n > 0 {
			inUse = append(inUse, LeaseRefusedEntry{Lease: l.Alias, InUse: &LeaseInUseEntry{Sessions: n}})
		}
	}
	if len(inUse) > 0 {
		slices.SortFunc(inUse, func(a, b LeaseRefusedEntry) int { return strings.Compare(a.Lease, b.Lease) })
		return LeaseReleaseAnswer{Refused: inUse}, LeaseReleaseExitRefused
	}
	change, err := ReleaseLeaseBranch(ctx, deps, repo, branch)
	forgetLeaseSessions(deps.StateDir, change.Leases)
	return releaseLeaseAnswer(change, err, branch)
}

// ReleaseLeaseIDAnswer releases one holding. Agent leases keep the same
// sharing refusal as branch release.
func ReleaseLeaseIDAnswer(ctx context.Context, deps ops.LeaseDeps, id string) (LeaseReleaseAnswer, int) {
	return releaseLeaseIDAnswer(ctx, deps, id, workflow.ProcessAlive)
}

func releaseLeaseIDAnswer(ctx context.Context, deps ops.LeaseDeps, id string, alive func(pid int, start string) bool) (LeaseReleaseAnswer, int) {
	var refused []LeaseRefusedEntry
	change, err := ops.LeaseReleaseByID(ctx, deps, id, func(lease ops.LeaseTargetInfo) bool {
		if lease.MateHeld {
			return true
		}
		n := leaseSessionsSharing(deps.StateDir, lease, alive)
		if n > 0 {
			refused = append(refused, LeaseRefusedEntry{Lease: lease.Alias, InUse: &LeaseInUseEntry{Sessions: n}})
		}
		return n == 0
	})
	if len(refused) != 0 {
		return LeaseReleaseAnswer{Refused: refused}, LeaseReleaseExitRefused
	}
	forgetLeaseSessions(deps.StateDir, change.Leases)
	answer, code := releaseLeaseAnswer(change, leaseBranchReleaseError(err), "")
	if code == LeaseReleaseExitReleased && len(answer.Released) == 0 && answer.None == "" {
		// The Mate reads an id it no longer holds as a holding already
		// ended (DP-40); the answer still says that nothing matched.
		answer.None = leaseIDNone
	}
	return answer, code
}

// ReleaseLeaseHeldAnswer is `zcp lease release --pool --branch --if-held`:
// the release of the Mate's holding of branch of repo on pool by its holder
// id (ReleaseLeaseIDAnswer), or, when the Mate holds none, an empty released
// list with its "none" sentence. It never acquires: finding no holding
// reserves nothing and wakes no pool (ops.LeaseMateHolding).
func ReleaseLeaseHeldAnswer(ctx context.Context, deps ops.LeaseDeps, pool, repo, branch string) (LeaseReleaseAnswer, int) {
	id, err := ops.LeaseMateHolding(ctx, deps, pool, repo, branch)
	if err != nil {
		return LeaseReleaseFailedAnswer(err), LeaseReleaseExitFailed
	}
	if id == "" {
		return LeaseReleaseAnswer{None: leaseHeldNone}, LeaseReleaseExitReleased
	}
	return ReleaseLeaseIDAnswer(ctx, deps, id)
}

// leaseHeldNone is the answer's word when the Mate holds no lease of the
// pool and branch a release --if-held names.
const leaseHeldNone = "This zcp holds no lease of that branch on that pool for the Mate, so nothing was released."

// leaseIDNone is the answer's word when a release by id matched no lease.
const leaseIDNone = "This zcp holds no lease of that id, so nothing was released."

func releaseLeaseAnswer(change ops.LeaseChange, err error, branch string) (LeaseReleaseAnswer, int) {
	var unsaved *ops.LeaseUnsavedError
	switch {
	case errors.As(err, &unsaved):
		refused := make([]LeaseRefusedEntry, 0, len(unsaved.Leases))
		for _, l := range unsaved.Leases {
			refused = append(refused, LeaseRefusedEntry{Lease: l.Alias, Unsaved: &LeaseUnsavedEntry{Files: nonNil(l.Files), Commits: nonNil(l.Commits)}})
		}
		return LeaseReleaseAnswer{Refused: refused}, LeaseReleaseExitRefused
	case err != nil:
		return LeaseReleaseFailedAnswer(err), LeaseReleaseExitFailed
	}
	var answer LeaseReleaseAnswer
	var failed []string
	var first error
	for _, v := range change.Leases {
		if v.Error != "" {
			failed = append(failed, fmt.Sprintf("%s: %s", v.Alias, v.Error))
			if first == nil {
				first = v.Failure
			}
			continue
		}
		outcome := v.ReleaseOutcome()
		if outcome == ops.LeaseOutcomeReturned {
			answer.None = joinNext(answer.None, strings.TrimSpace(v.Alias+" was already returned. "+v.Recovery))
			continue
		}
		answer.Released = append(answer.Released, LeaseReleasedEntry{Lease: v.Alias, Outcome: outcome, Recovery: v.Recovery})
	}
	// By alias: a group's leases are acquired at once, each stamped to the
	// second its own reservation answered, so their acquire order is the
	// clock's — the answer is not.
	slices.SortFunc(answer.Released, func(a, b LeaseReleasedEntry) int { return strings.Compare(a.Lease, b.Lease) })
	if len(failed) > 0 {
		// The wire is the first failed lease's error, whole (code, output,
		// class: ops.LeaseView.Failure); the message names every lease that
		// stays.
		_, answer.Failure = leaseReleaseFailure(first)
		answer.Error = "not every lease of branch " + branch + " was released (" + strings.Join(failed, "; ") + "); the same call again releases what is left"
		return answer, LeaseReleaseExitFailed
	}
	return answer, LeaseReleaseExitReleased
}

// nonNil is list, or an empty list for none: the contract's lists are never
// null.
func nonNil(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}
