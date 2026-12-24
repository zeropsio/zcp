package ops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
)

// LeaseTargetInfo names the container a lease alias reaches: what deploy, dev
// servers and verify need to address a lease instead of a service. It never
// carries the lease string.
type LeaseTargetInfo struct {
	MateHeld bool `json:"-"`
	// Crew is the crew whose worktree a Mate-held copy backs, "" for any
	// other lease.
	Crew              string `json:"-"`
	Alias             string
	Pool              string
	PoolServiceID     string
	ContainerHostname string
	Branch            string
	// Repo is the canonical repository the lease checked out, "" when its
	// record predates keeping it.
	Repo string
	HQ   *hq.RepoRef
	Task string
	// Parked: the pool's orchestrator lists the lease's container stopped
	// (or stopping, or starting) and reserved (DP-28), so nothing answers on
	// it until an unpark. Only LeaseTargetChecked asks it; LeaseTarget, which
	// reads zcp's records alone, never knows it and leaves it false.
	Parked bool
	// StableNumber is the container's ZEROPS_StableNumber as the checkout
	// read it, 0 when the record does not know it.
	StableNumber int
	// AppVersionID is the pool version the container was created from, "" when
	// the record predates keeping it.
	AppVersionID string
	// AcquiredAt is when the acquire that took the lease answered (RFC 3339,
	// UTC), as zcp's record keeps it.
	AcquiredAt string
	// Caller: zcp holds the lease for a Draft's caller (DP-44).
	Caller bool
	// CutBranch: the agent's acquire of the copy made the branch, so all that
	// happened to the branch is younger than the copy.
	CutBranch bool
	// TakenOverAt is when an agent's acquire took a caller's copy over,
	// "" for a copy acquired as the agent's.
	TakenOverAt string
	// Calls are the parts of its Draft's affected set its part calls
	// (RecordDraftCalls).
	Calls []string
}

// AcquiredAfter reports whether the lease became the agent's after at (RFC
// 3339, UTC): its acquire answered then, or the agent took a caller's copy
// over then; a record that keeps no time is no later.
func (l LeaseTargetInfo) AcquiredAfter(at string) bool {
	since := cmp.Or(l.TakenOverAt, l.AcquiredAt)
	return since != "" && compareLeaseAcquiredAt(since, at) > 0
}

// crew is the crew whose worktree the Mate-held copy backs, "" for any other
// lease.
func (r leaseRecord) crew() string {
	if r.HolderID == "" {
		return ""
	}
	handle, backs := strings.CutPrefix(r.Branch, "crewtree/")
	if !backs {
		return ""
	}
	return handle
}

// targetInfo is the record as a lease target: never the lease.
func (r leaseRecord) targetInfo() LeaseTargetInfo {
	return LeaseTargetInfo{
		MateHeld:          r.HolderID != "",
		Crew:              r.crew(),
		Alias:             r.alias(),
		Pool:              r.PoolHostname,
		PoolServiceID:     r.PoolServiceID,
		ContainerHostname: r.ContainerHostname,
		Branch:            r.Branch,
		Repo:              r.Repo,
		HQ:                r.HQ,
		Task:              r.Task,
		StableNumber:      r.StableNumber,
		AppVersionID:      r.AppVersionID,
		AcquiredAt:        r.AcquiredAt,
		Caller:            r.Caller,
		CutBranch:         r.Base != "" && r.TakenOverAt == "",
		TakenOverAt:       r.TakenOverAt,
		Calls:             r.Calls,
	}
}

// MigrateLeasePlacement is the release's move of zcp's lease records: a
// record an older zcp kept with its Git address alone, on this Mate's HQ at
// origin, gets its HQ repository (DP-3a), as an acquire places it today. It
// runs at zcp's start in a Mate, before anything reads the records, and is a
// no-op once each is placed. A placed lease moves from its repository's group
// to its application's (leaseGroupKey), so it holds both groups' locks before
// writing.
func MigrateLeasePlacement(ctx context.Context, stateDir, origin string) error {
	if origin == "" {
		return nil
	}
	records, err := readLeaseRecords(stateDir)
	if err != nil {
		return fmt.Errorf("read leases for HQ placement: %w", err)
	}
	var failure error
	for _, rec := range records {
		if rec.HQ != nil || rec.Repo == "" {
			continue
		}
		app, repo, ok := hq.RepoOfURL(origin, rec.Repo)
		if !ok {
			continue
		}
		if err := placeLease(ctx, stateDir, rec, hq.RepoRef{AppID: app, Repo: repo}); err != nil {
			failure = errors.Join(failure, fmt.Errorf("place %s in HQ: %w", rec.alias(), err))
		}
	}
	return failure
}

func placeLease(ctx context.Context, stateDir string, rec leaseRecord, ref hq.RepoRef) error {
	unlockGroup, err := lockRecordGroup(ctx, stateDir, rec)
	if err != nil {
		return fmt.Errorf("lock branch: %w", err)
	}
	defer unlockGroup()
	unlockApp, err := lockLeaseGroup(ctx, stateDir, leaseGroupKey(rec.Repo, &ref), recordBranch(rec))
	if err != nil {
		return fmt.Errorf("lock the application's branch: %w", err)
	}
	defer unlockApp()
	unlock, err := lockLeaseRecord(stateDir, rec.alias())
	if err != nil {
		return fmt.Errorf("lock record: %w", err)
	}
	defer unlock()
	current, found, kept := leaseRecordToKeep(stateDir, rec)
	if kept != "" || !found || current.HQ != nil {
		return nil
	}
	current.HQ = &ref
	return writeLeaseRecordLocked(stateDir, current)
}

// LeaseTarget reports whether host is the alias of a lease zcp holds (a
// record in <stateDir>/leases), and which pool and container it reaches.
// A host with the alias shape but no record is not a lease: only zcp's own
// records make an alias addressable (DP-1, DP-2).
func LeaseTarget(stateDir, host string) (LeaseTargetInfo, bool, error) {
	rec, ok, err := leaseTargetRecord(stateDir, host)
	if !ok || err != nil {
		return LeaseTargetInfo{}, false, err
	}
	return rec.targetInfo(), true, nil
}

// leaseTargetRecord is LeaseTarget's record of host, the zero record when
// host is no lease zcp holds.
func leaseTargetRecord(stateDir, host string) (leaseRecord, bool, error) {
	if stateDir == "" || !isLeaseAliasShape(host) {
		return leaseRecord{}, false, nil
	}
	records, err := readLeaseRecords(stateDir)
	if err != nil {
		return leaseRecord{}, false, err
	}
	for _, r := range records {
		if r.alias() == host {
			return r, true, nil
		}
	}
	return leaseRecord{}, false, nil
}

// LeaseTargetChecked is LeaseTarget for a call that reaches the lease's
// container over ssh or sshfs — a dev server, a verify, a deploy from it, a
// mount, zcp init's remount (docs/spec-workflows.md §8 DP-2): it asks the
// pool's orchestrator, once, with the record's own lease, whether the
// container is still this lease's (readLeaseOwnership). One that is not —
// gone, being deleted, free, another holder's — is refused as lost
// (IsLeaseLost) naming the release that drops its record; one the
// orchestrator does not answer about, or that this zcp cannot ask (no
// orchestrator wired), is refused with why; either way nothing reaches the
// container. what is what the call would have done with it ("verified",
// "deployed from", …). A lease the orchestrator gives zcp is returned parked
// when it lists its container stopped (DP-28). ok is false
// when host is no lease zcp holds.
func LeaseTargetChecked(ctx context.Context, d LeaseDeps, host, what string) (LeaseTargetInfo, bool, error) {
	if d.StateDir == "" || !isLeaseAliasShape(host) {
		return LeaseTargetInfo{}, false, nil
	}
	records, err := readLeaseRecords(d.StateDir)
	if err != nil {
		return LeaseTargetInfo{}, false, err
	}
	for _, rec := range records {
		if rec.alias() != host {
			continue
		}
		info := rec.targetInfo()
		if d.Swarm == nil {
			return info, true, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
				fmt.Sprintf("Lease %s was not %s: this zcp cannot ask the pool's orchestrator whether its container is still this lease's, so it read nothing from it and sent nothing to it", host, what),
				unverifiedRemedy)
		}
		v := readLeaseOwnership(ctx, d, rec)
		switch {
		case v.own.lost():
			refusal := platform.NewPlatformError(platform.ErrPrerequisiteMissing,
				fmt.Sprintf("Lease %s cannot be %s: %s; zcp does not re-lease it, and nothing reached its container", host, what, v.why),
				rec.releaseCall()+" drops the record")
			refusal.Cause = &leaseLostError{why: v.why}
			return info, true, refusal
		case v.own == leaseUnverified:
			return info, true, unverifiedLeaseRefusal(host, what, v)
		}
		info.Parked = parkedContainer(v.container)
		return info, true, nil
	}
	return LeaseTargetInfo{}, false, nil
}

// leaseLostError is the cause LeaseTargetChecked's refusal of a lost lease
// carries, so a caller tells it apart from one of a lease the orchestrator
// did not answer about (IsLeaseLost).
type leaseLostError struct{ why string }

func (e *leaseLostError) Error() string { return "the lease is lost: " + e.why }

// IsLeaseLost reports whether err is LeaseTargetChecked's refusal of a lease
// that is no longer zcp's — its container gone, being deleted, free or another
// holder's — whose record only its release drops; false for any other error,
// the refusal of a lease the orchestrator did not answer about, or that this
// zcp cannot ask, among them (docs/spec-workflows.md §8 DP-2).
func IsLeaseLost(err error) bool {
	var lost *leaseLostError
	return errors.As(err, &lost)
}

// leaseGroupWithout is the group of the lease addressed by alias once the
// leases in leaving (aliases) have left — a rewire computes the overlay of a
// release's other leases before the release drops its record (DP-26): the
// leases zcp holds of its application (leaseGroupKey) and branch, across the
// application's repositories, one per pool (onePerPool), earliest acquired
// first (docs/spec-workflows.md §8 DP-17). It reads zcp's records only, never
// the orchestrator. A record that names no repository is a group of one.
func leaseGroupWithout(stateDir, alias string, leaving map[string]bool) ([]LeaseTargetInfo, error) {
	rec, err := loadLeaseRecord(stateDir, alias)
	if err != nil {
		return nil, err
	}
	key := rec.groupKey()
	if key == "" {
		return []LeaseTargetInfo{rec.targetInfo()}, nil
	}
	group, err := leaseGroupRecords(stateDir, key, recordBranch(rec))
	if err != nil {
		return nil, err
	}
	return onePerPool(rec, group, leaving), nil
}

// onePerPool is group (records, earliest acquired first) as rec, a lease of
// it, sees it once the leases in leaving have left: rec on its own pool, the
// earliest acquired on every other.
func onePerPool(rec leaseRecord, group []leaseRecord, leaving map[string]bool) []LeaseTargetInfo {
	taken := map[string]bool{rec.PoolHostname: true}
	members := make([]LeaseTargetInfo, 0, len(group))
	for _, r := range group {
		switch {
		case r.alias() == rec.alias():
		case leaving[r.alias()] || taken[r.PoolHostname]:
			continue
		default:
			taken[r.PoolHostname] = true
		}
		members = append(members, r.targetInfo())
	}
	return members
}
