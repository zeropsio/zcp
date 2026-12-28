package ops

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zeropsio/zcp/internal/state/leases"
)

const taskTestAcquiredAt = "2026-10-23T10:00:00Z"

// seedLeaseRecord puts rec on disk without a lock, as it lay there before the
// test began.
func seedLeaseRecord(t *testing.T, stateDir string, rec leases.Record) {
	t.Helper()
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stateDir, "leases"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "leases", rec.Alias()+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeTaskTestLease(t *testing.T, stateDir, pool, holderID, task string) leases.Record {
	t.Helper()
	r := leases.Record{
		PoolHostname: pool, PoolServiceID: "svc-" + pool, ContainerNumber: 3, ContainerID: "c-" + pool,
		ContainerHostname: "node-id-3.runtime." + pool + ".zerops", Lease: testLease,
		Repo: testRepo, Branch: "feature", AcquiredAt: taskTestAcquiredAt, HolderID: holderID, Task: task,
	}
	if err := writeLeaseRecord(stateDir, r); err != nil {
		t.Fatal(err)
	}
	return r
}

// witness: internal/ops/lease.go | Task: r.Task, State: state → State: state
func TestLeaseTask_LPTaskBind_OnlyTheToldLeaseCarriesTheTask(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, id, holderID string
		legacy             bool
	}{
		{name: "agent", id: "webpool-3/" + taskTestAcquiredAt},
		{name: "crew writer", id: "writer-id", holderID: "writer-id"},
		{name: "before records kept their repository", id: "webpool-3/" + taskTestAcquiredAt, legacy: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			lease := writeTaskTestLease(t, dir, "webpool", tt.holderID, "")
			if tt.legacy {
				lease.Repo = ""
				if err := writeLeaseRecord(dir, lease); err != nil {
					t.Fatal(err)
				}
			}
			writeTaskTestLease(t, dir, "apipool", "", "")
			got, err := BindLeaseTask(t.Context(), dir, tt.id, "task-1", nil)
			if err != nil || got.LeaseID != tt.id || got.Task != "task-1" {
				t.Fatalf("tell = %+v, %v", got, err)
			}
			for _, view := range []struct{ alias, jsonTask string }{{"webpool-3", `"task-1"`}, {"apipool-3", ""}} {
				rec, err := loadLeaseRecord(dir, view.alias)
				if err != nil {
					t.Fatal(err)
				}
				data, err := json.Marshal(leaseView(rec, LeaseStateHeld))
				if err != nil {
					t.Fatal(err)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(data, &fields); err != nil {
					t.Fatal(err)
				}
				if string(fields["task"]) != view.jsonTask {
					t.Errorf("%s: task = %s, want %q", view.alias, fields["task"], view.jsonTask)
				}
			}
		})
	}
}

// witness: internal/ops/lease_task.go | return rec, false, nil → return rec, true, nil
func TestLeaseTask_LPTaskRepeat_SameTaskKeepsTheRecord(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	r := writeTaskTestLease(t, dir, "webpool", "", "task-1")
	path := filepath.Join(leaseDir(dir), r.Alias()+".json")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	id := "webpool-3/" + taskTestAcquiredAt
	got, err := BindLeaseTask(t.Context(), dir, id, "task-1", func(context.Context, LeaseTargetInfo) (LeaseTaskChange, error) {
		return LeaseTaskChange{Repo: "web", Number: 7}, nil
	})
	if err != nil || got.Task != "task-1" || got.LeaseID != id || got.Opened != nil || got.Error != "" {
		t.Fatalf("repeated tell = %+v, %v", got, err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("same tell replaced the record: %v", err)
	}
}

// witness: internal/ops/lease_task.go | case rec.Task != "": → case rec.Task != "" && rec.Task == task:
func TestLeaseTask_LPTaskDiffers_OtherTaskIsRefused(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeTaskTestLease(t, dir, "webpool", "", "task-1")
	_, err := BindLeaseTask(t.Context(), dir, "webpool-3/"+taskTestAcquiredAt, "task-2", nil)
	assertTaskRefusal(t, err, "task_differs")
	rec, err := loadLeaseRecord(dir, "webpool-3")
	if err != nil || rec.Task != "task-1" {
		t.Fatalf("lease task after refusal = %q, %v", rec.Task, err)
	}
}

// witness: internal/state/leases/record.go | && r.AcquiredAt == acquiredAt → && r.AcquiredAt != ""
func TestLeaseTask_LPTaskMissing_OnlyTheCurrentHoldingCanBeTold(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, id string
		held     bool
	}{
		{"unknown", "otherpool-3/" + taskTestAcquiredAt, true},
		{"released", "webpool-3/" + taskTestAcquiredAt, false},
		{"reacquired", "webpool-3/2026-10-23T09:00:00Z", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if tt.held {
				writeTaskTestLease(t, dir, "webpool", "", "")
			}
			_, err := BindLeaseTask(t.Context(), dir, tt.id, "task-1", nil)
			assertTaskRefusal(t, err, "lease_not_found")
		})
	}
}

// witness: internal/ops/lease.go | rec.Task = current.Task → if rec.Task != "" { rec.Task = current.Task }
func TestLeaseTask_LPTaskRewrite_OlderCheckoutKeepsTheCurrentTask(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	old := writeTaskTestLease(t, dir, "webpool", "", "")
	if _, err := BindLeaseTask(t.Context(), dir, "webpool-3/"+taskTestAcquiredAt, "task-1", nil); err != nil {
		t.Fatal(err)
	}
	old.StableNumber = 5
	if kept, err := rewriteLeaseRecord(dir, old); err != nil || kept != "" {
		t.Fatalf("rewrite = %q, %v", kept, err)
	}
	got, err := loadLeaseRecord(dir, "webpool-3")
	if err != nil || got.Task != "task-1" || got.StableNumber != 5 {
		t.Fatalf("rewritten record: task %q, stable number %d, error %v", got.Task, got.StableNumber, err)
	}
}

func assertTaskRefusal(t *testing.T, err error, want string) {
	t.Helper()
	var got *LeaseTaskRefusalError
	if !errors.As(err, &got) || got.Code != want {
		t.Fatalf("tell error = %v, want %s", err, want)
	}
}
