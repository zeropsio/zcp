package ops

import (
	"fmt"
	"slices"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// LeaseStartRequest is the agent's starting-base input for a new branch.
// A non-nil zero Base names main. A nil Base leaves the choice open.
type LeaseStartRequest struct {
	Base    *topology.ChangeVersion
	Ask     *LeaseStartAsk
	Combine []int
	Place   *LeasePlace
}

// The agent's reasons for its likely base: the new work touches the files of
// a listed change, or shares nothing with any of them.
const (
	StartSameFiles       = "same-files"
	StartNothingInCommon = "nothing-in-common"
)

// LeaseStartAsk is the agent's ask for the person's choice of base. Work
// names the new work the question is about, as its change will likely be
// titled. One with nothing in common starts from main and asks nobody.
type LeaseStartAsk struct {
	Work   string
	Likely int // Zero names main.
	Reason string
}

type leaseStartHead struct {
	Branch string `json:"branch"`
	Head   string `json:"head"`
}

type leaseStartDecision struct {
	Start *topology.LeaseStart
	Head  string
	Merge []leaseStartHead
	Ask   bool
	// Said is the placement's one sentence to the agent (decidePlace).
	Said string
	// Waits is what the agent is told of a new Draft HQ would not open now
	// outside a task (newDraftWaits).
	Waits string
}

func decideStart(candidates []hq.StartCandidate, setting string, request LeaseStartRequest, repo string, own []hq.MateChange) (leaseStartDecision, error) {
	if request.Combine != nil {
		return decideCombine(candidates, request.Combine, repo, own)
	}
	if request.Base != nil {
		if request.Base.Number == 0 {
			return startOn(candidates, nil), nil
		}
		i := startCandidate(candidates, request.Base.Number)
		if i < 0 || candidates[i].AcceptedVersion != request.Base.Version {
			return leaseStartDecision{}, LeaseBaseMoved()
		}
		return startOn(candidates, &candidates[i]), nil
	}
	if request.Ask != nil && request.Ask.Likely != 0 && startCandidate(candidates, request.Ask.Likely) < 0 {
		return leaseStartDecision{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("Change #%d is not a starting candidate.", request.Ask.Likely), "Acquire again to read the current choices, including main; new work beside an open Draft of this Mate states place instead.")
	}
	switch {
	case len(candidates) == 0:
		return startOn(candidates, nil), nil
	case setting == hq.NewWorkMain:
		return startOn(candidates, nil), nil
	case setting == hq.NewWorkNewest:
		return startOn(candidates, &candidates[0]), nil
	case len(candidates) == 1 && candidates[0].Own && candidates[0].MergesByItself:
		return startOn(candidates, &candidates[0]), nil
	case request.Ask != nil && request.Ask.Reason == StartNothingInCommon:
		// Work that shares nothing with any waiting change has one answer:
		// main. Only work that touches a change's files is the person's call.
		return startOn(candidates, nil), nil
	default:
		return leaseStartDecision{Ask: true}, nil
	}
}

func startCandidate(candidates []hq.StartCandidate, number int) int {
	return slices.IndexFunc(candidates, func(c hq.StartCandidate) bool { return c.Number == number })
}

func startOn(candidates []hq.StartCandidate, candidate *hq.StartCandidate) leaseStartDecision {
	decision := leaseStartDecision{Start: &topology.LeaseStart{Without: make([]int, 0, len(candidates))}}
	if candidate != nil {
		decision.Start.Base = &topology.ChangeVersion{Number: candidate.Number, Version: candidate.AcceptedVersion}
		decision.Head = candidate.AcceptedHead
	}
	for _, c := range candidates {
		if candidate == nil || c.Number != candidate.Number {
			decision.Start.Without = append(decision.Start.Without, c.Number)
		}
	}
	return decision
}

// decideCombine merges each named open change's head in repo, the
// repository the new branch is in.
func decideCombine(candidates []hq.StartCandidate, numbers []int, repo string, own []hq.MateChange) (leaseStartDecision, error) {
	if len(numbers) == 0 {
		return leaseStartDecision{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			"Combine needs at least one change number.", "Name open changes of this Mate in this repository.")
	}
	decision := startOn(candidates, nil)
	for _, number := range numbers {
		i := slices.IndexFunc(own, func(c hq.MateChange) bool {
			return c.Number == number && hq.ChangeIsOpen(c.State)
		})
		var in hq.ChangeRepo
		if i >= 0 {
			in, _ = own[i].In(repo)
		}
		if i < 0 || own[i].Number <= 0 || in.Head == nil || !topology.IsCommitID(*in.Head) || validateLeaseBranch(own[i].Branch) != nil {
			return leaseStartDecision{}, platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("Change #%d is not an open change with a working head of this Mate in the repository.", number),
				"Combine only this Mate's own open changes with pushed work.")
		}
		head := leaseStartHead{Branch: own[i].Branch, Head: *in.Head}
		if !slices.Contains(decision.Merge, head) {
			decision.Merge = append(decision.Merge, head)
		}
	}
	decision.Start.Without = slices.DeleteFunc(decision.Start.Without, func(n int) bool { return slices.Contains(numbers, n) })
	decision.Start.Combine = slices.Compact(slices.Sorted(slices.Values(numbers)))
	return decision, nil
}

// LeaseBaseMoved is the shared refusal at checkout and when HQ rejects an open.
func LeaseBaseMoved() *platform.PlatformError {
	return platform.NewPlatformError(platform.ErrLeaseBaseMoved, "The chosen Accepted version no longer works as the starting base.",
		"Acquire again without base to read the current choices and ask again if needed.")
}

// LeaseStartRefused is LeaseBaseMoved for a branch whose open HQ refused: its
// leases keep the refusal, so the same branch never starts again.
func LeaseStartRefused() *platform.PlatformError {
	refusal := LeaseBaseMoved()
	refusal.Suggestion = "Acquire under a new branch name without base to read the current choices and ask again if needed. Keep any pushed work on the original branch."
	return refusal
}
