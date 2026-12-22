package ops

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// LeaseTaskResult acknowledges the persisted task and any open HQ answered
// when the task was first bound.
type LeaseTaskResult struct {
	LeaseID string           `json:"leaseId"`
	Task    string           `json:"task"`
	Opened  *LeaseTaskChange `json:"opened,omitempty"`
	Error   string           `json:"error,omitempty"`
}

type LeaseTaskChange struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
}

type LeaseTaskRefusalError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *LeaseTaskRefusalError) Error() string { return e.Message }

// BindLeaseTask records the Mate server's task for this holding. The lease
// group lock orders it with release, and the HQ branch lock orders the bind
// and its reconciliation with opens of the change.
func BindLeaseTask(ctx context.Context, stateDir, id, task string, onBound func(context.Context, LeaseTargetInfo) (LeaseTaskChange, error)) (LeaseTaskResult, error) {
	if id == "" || task == "" {
		return LeaseTaskResult{}, platform.NewPlatformError(platform.ErrInvalidParameter, "A lease id and task are required", "")
	}
	records, err := readLeaseRecords(stateDir)
	if err != nil {
		return LeaseTaskResult{}, fmt.Errorf("read leases for task binding: %w", err)
	}
	i := slices.IndexFunc(records, func(r leaseRecord) bool { return r.matchesTaskLeaseID(id) })
	if i < 0 {
		return LeaseTaskResult{}, leaseTaskNotFound()
	}
	candidate := records[i]
	if recordRepo(candidate) != "" {
		unlock, err := lockRecordGroup(ctx, stateDir, candidate)
		if err != nil {
			return LeaseTaskResult{}, fmt.Errorf("hold lease branch for task binding: %w", err)
		}
		defer unlock()
		current, found, err := readLeaseRecord(stateDir, candidate.alias())
		if err != nil {
			return LeaseTaskResult{}, fmt.Errorf("read the lease for task binding: %w", err)
		}
		if !found || !current.matchesTaskLeaseID(id) {
			return LeaseTaskResult{}, leaseTaskNotFound()
		}
		candidate = current
	}
	if ref := candidate.HQ; ref != nil && ref.Repo != hq.RecipeRepo {
		unlockOpen, err := LockHQOpenBranch(ctx, stateDir, ref.AppID, ref.Repo, candidate.Branch)
		if err != nil {
			return LeaseTaskResult{}, fmt.Errorf("hold HQ branch for task binding: %w", err)
		}
		defer unlockOpen()
	}

	rec, bound, err := bindLeaseRecordTask(stateDir, candidate.alias(), id, task)
	if err != nil {
		return LeaseTaskResult{}, fmt.Errorf("bind the lease's task: %w", err)
	}
	result := LeaseTaskResult{LeaseID: id, Task: rec.Task}
	if bound && onBound != nil {
		opened, err := onBound(ctx, rec.targetInfo())
		if err != nil {
			result.Error = err.Error()
		} else if opened.Number > 0 {
			result.Opened = &opened
		}
	}
	return result, nil
}

// LockHQOpenBranch orders opens and task binds across zcp processes. HQ's
// repository identity keys the lock even before the branch has a lease.
func LockHQOpenBranch(ctx context.Context, stateDir, appID, repo, branch string) (func(), error) {
	if stateDir == "" {
		return nil, fmt.Errorf("lock HQ open: no state directory")
	}
	dir := filepath.Join(stateDir, leaseLocksDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create HQ branch lock directory: %w", err)
	}
	key := sha256.Sum256([]byte(appID + "\x00" + repo + "\x00" + branch))
	unlock, err := lockKey(ctx, filepath.Join(dir, fmt.Sprintf("hq-open-%x.lock", key[:16])), "HQ open", nil)
	if err != nil {
		return nil, fmt.Errorf("lock HQ open on %q: %w", branch, err)
	}
	return unlock, nil
}

// HoldHQLeaseOpening uses the same order as a task bind: group, then HQ
// branch. The group is the application's (leaseGroupKey); no remote holds none.
func HoldHQLeaseOpening(ctx context.Context, stateDir, remote, appID, repo, branch string) (func(), error) {
	unlockGroup, err := lockLeaseGroup(ctx, stateDir, leaseGroupKey(remote, &hq.RepoRef{AppID: appID, Repo: repo}), branch)
	if err != nil {
		return nil, fmt.Errorf("hold the lease group for opening: %w", err)
	}
	unlockOpen, err := LockHQOpenBranch(ctx, stateDir, appID, repo, branch)
	if err != nil {
		unlockGroup()
		return nil, fmt.Errorf("hold the HQ branch for opening: %w", err)
	}
	return sync.OnceFunc(func() {
		unlockOpen()
		unlockGroup()
	}), nil
}

// LeaseOpening is the task of an addressed lease and the accepted base of its branch.
type LeaseOpening struct {
	Task string
	Base *topology.ChangeVersion
	// Combine is the open changes the branch was cut to carry as one Draft.
	Combine []int
	group   []leaseRecord
}

// ReadLeaseOpening reads under the branch's opening lock. A branch alone can
// name the task shared by the leases that have been told one.
func ReadLeaseOpening(stateDir, appID, repo, branch, alias string) (LeaseOpening, error) {
	records, err := readLeaseRecords(stateDir)
	if err != nil {
		return LeaseOpening{}, fmt.Errorf("read leases for the HQ branch: %w", err)
	}
	var opening LeaseOpening
	for _, r := range records {
		if r.Branch != branch || r.HQ == nil || *r.HQ != (hq.RepoRef{AppID: appID, Repo: repo}) {
			continue
		}
		if r.HolderID == "" {
			if r.StartRefused {
				return LeaseOpening{}, LeaseStartRefused()
			}
			opening.group = append(opening.group, r)
			if r.Start != nil && r.Start.Base != nil {
				opening.Base = r.Start.Base
			}
			if r.Start != nil && len(r.Start.Combine) > 0 {
				opening.Combine = r.Start.Combine
			}
		}
		if r.Task == "" || (alias != "" && r.alias() != alias) {
			continue
		}
		if opening.Task != "" && opening.Task != r.Task {
			return LeaseOpening{}, platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("Leases of %q hold different tasks.", branch), "Pass the alias of the lease holding this work as service.")
		}
		opening.Task = r.Task
	}
	if opening.Base == nil && opening.Combine == nil {
		// Its leases released (or none ever cut it here), the branch's
		// placement is the one kept past them (LP-PLACE-KEPT).
		kept, found, err := readLeasePlacement(stateDir, appID, repo, branch)
		if err != nil {
			return LeaseOpening{}, err
		}
		if found {
			opening.Base, opening.Combine = kept.Base, kept.Combine
		}
	}
	return opening, nil
}

// MarkBaseRefused is called before unlocking an opening HQ definitively
// refused. If a release guard keeps work, the same base cannot be sent again.
func (o LeaseOpening) MarkBaseRefused(stateDir string) error {
	var failure error
	for _, r := range o.group {
		r.StartRefused = true
		if _, err := rewriteLeaseRecord(stateDir, r); err != nil {
			failure = errors.Join(failure, fmt.Errorf("record refused base for %s: %w", r.alias(), err))
		}
	}
	return failure
}

// ReleaseRefusedBase uses the ordinary release guard on the captured holdings.
// It neither removes the pushed branch nor releases a subsequent reservation.
func (o LeaseOpening) ReleaseRefusedBase(ctx context.Context, d LeaseDeps) (LeaseChange, error) {
	if len(o.group) == 0 {
		return LeaseChange{}, nil
	}
	return LeaseReleaseGroupConfirmed(ctx, d, o.group[0].Repo, o.group[0].Branch, func(targets []LeaseTargetInfo) bool {
		for _, target := range targets {
			if !slices.ContainsFunc(o.group, func(r leaseRecord) bool {
				return target.Alias == r.alias() && target.AcquiredAt == r.AcquiredAt
			}) {
				return false
			}
		}
		return true
	})
}

func (r leaseRecord) matchesTaskLeaseID(id string) bool {
	if alias, acquiredAt, agentID := strings.Cut(id, "/"); agentID {
		return r.alias() == alias && acquiredAt != "" && r.AcquiredAt == acquiredAt
	}
	return r.HolderID != "" && r.HolderID == id
}

func leaseTaskNotFound() *LeaseTaskRefusalError {
	return &LeaseTaskRefusalError{Code: "lease_not_found", Message: "This lease is no longer held."}
}

func bindLeaseRecordTask(stateDir, alias, id, task string) (leaseRecord, bool, error) {
	unlock, err := lockLeaseRecord(stateDir, alias)
	if err != nil {
		return leaseRecord{}, false, fmt.Errorf("lock lease record: %w", err)
	}
	defer unlock()
	rec, found, err := readLeaseRecord(stateDir, alias)
	if err != nil {
		return leaseRecord{}, false, fmt.Errorf("read lease record: %w", err)
	}
	switch {
	case !found || !rec.matchesTaskLeaseID(id):
		return leaseRecord{}, false, leaseTaskNotFound()
	case rec.Task == task:
		return rec, false, nil
	case rec.Task != "":
		return leaseRecord{}, false, &LeaseTaskRefusalError{Code: "task_differs", Message: "This lease already holds another task."}
	}
	rec.Task = task
	if err := writeLeaseRecordLocked(stateDir, rec); err != nil {
		return leaseRecord{}, false, fmt.Errorf("write lease task: %w", err)
	}
	return rec, true, nil
}
