package ops

import (
	"context"
	"fmt"
	"slices"
	"strings"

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

// BindLeaseTask records the Mate server's task for this holding. The branch
// group lock orders the first bind and its reconciliation with change opens
// on this branch. The alias lock protects the record mutation itself.
func BindLeaseTask(ctx context.Context, stateDir, id, task string, onBound func(context.Context, LeaseTargetInfo) (*LeaseTaskChange, error)) (LeaseTaskResult, error) {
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
	unlock, err := lockRecordGroup(ctx, stateDir, candidate)
	if err != nil {
		return LeaseTaskResult{}, fmt.Errorf("hold lease branch for task binding: %w", err)
	}
	defer unlock()

	rec, bound, err := bindLeaseRecordTask(stateDir, candidate.alias(), id, task)
	if err != nil {
		return LeaseTaskResult{}, fmt.Errorf("bind the lease's task: %w", err)
	}
	result := LeaseTaskResult{LeaseID: id, Task: rec.Task}
	if bound && onBound != nil {
		opened, err := onBound(ctx, rec.targetInfo())
		if err != nil {
			result.Error = err.Error()
		} else {
			result.Opened = opened
		}
	}
	return result, nil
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
