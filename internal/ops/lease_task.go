package ops

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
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
func BindLeaseTask(ctx context.Context, stateDir, address, id, task string, onBound func(context.Context, LeaseTargetInfo) (LeaseTaskChange, error)) (LeaseTaskResult, error) {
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
	}
	if appID, repo, ok := hq.RepoOfURL(address, candidate.Repo); ok && repo != hq.RecipeRepo {
		unlockOpen, err := LockHQOpenBranch(ctx, stateDir, appID, repo, candidate.Branch)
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

// LeaseTaskOnHQBranch reads the task under the caller's HQ branch lock.
// An addressed lease carries its own task. A branch alone can name the task
// shared by the leases that have been told one.
func LeaseTaskOnHQBranch(stateDir, address, appID, repo, branch, alias string) (string, error) {
	leases, err := LeaseBranches(stateDir)
	if err != nil {
		return "", fmt.Errorf("read leases for the HQ branch: %w", err)
	}
	var task string
	for _, lease := range leases {
		if lease.Branch != branch || lease.Task == "" || (alias != "" && lease.Alias != alias) {
			continue
		}
		leaseApp, leaseRepo, ok := hq.RepoOfURL(address, lease.Repo)
		if !ok || leaseApp != appID || leaseRepo != repo {
			continue
		}
		if task != "" && task != lease.Task {
			return "", platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("Leases of %q hold different tasks.", branch), "Pass the alias of the lease holding this work as service.")
		}
		task = lease.Task
	}
	return task, nil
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
