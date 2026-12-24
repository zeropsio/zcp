// Tests for: tools/workflow_rollback_status.go — the platform-read wiring
// behind the envelope's per-service rollback block (docs/spec-workflows.md
// §8 R2 generalised / §12.6 GF-8). workflow.ApplyRollbackInfo itself is
// unit-tested in the workflow package; this covers only attachRollbackInfo's
// gating and the hostname -> serviceID resolution.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

func TestAttachRollbackInfo_NilClient_NoOp(t *testing.T) {
	t.Parallel()
	services := []workflow.ServiceSnapshot{{Hostname: "appstage", RuntimeClass: topology.RuntimeDynamic}}
	attachRollbackInfo(context.Background(), services, nil, "proj-1")
	if services[0].Rollback != nil {
		t.Errorf("Rollback = %+v, want nil without a platform client", services[0].Rollback)
	}
}

// WIRE-ROLLBACK — After a rollback to 1 and a new deploy, the version that ran
// before is 1, not the higher number that was rolled away from.
// witness: internal/ops/deploy_rollback.go | id == "" || at.After(last) → id == "" || at.Before(last)
// witness: internal/ops/deploy_rollback.go | KeptAt:   v.LastUpdate, → KeptAt:   v.Created,
func TestAttachRollbackInfo_WIRERollback_RunningPreviousAndCount(t *testing.T) {
	t.Parallel()
	backup := platform.BuildStatusBackup.Status()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "s1", Name: "appstage"}}).
		WithServiceAppVersions("s1", []platform.AppVersionEvent{
			{ID: "av-4", ServiceStackID: "s1", Status: platform.AppVersionStatusActive.Status(), Sequence: 4, Created: "2026-12-24T04:00:00Z", LastUpdate: "2026-12-24T04:01:00Z"},
			{ID: "av-3", ServiceStackID: "s1", Status: backup, Sequence: 3, Created: "2026-12-24T03:00:00Z", LastUpdate: "2026-12-24T03:30:00Z"},
			{ID: "av-2", ServiceStackID: "s1", Status: backup, Sequence: 2, Created: "2026-12-24T02:00:00Z", LastUpdate: "2026-12-24T03:01:00Z"},
			{ID: "av-1", ServiceStackID: "s1", Status: backup, Sequence: 1, Created: "2026-12-24T01:00:00Z", LastUpdate: "2026-12-24T04:01:00Z"},
		})
	services := []workflow.ServiceSnapshot{{Hostname: "appstage", RuntimeClass: topology.RuntimeDynamic}}

	attachRollbackInfo(context.Background(), services, mock, "proj-1")

	wire, err := json.Marshal(services[0].Rollback)
	if want := `{"active":"av-4","previous":"av-1","kept":3}`; err != nil || string(wire) != want {
		t.Errorf("rollback = %s (%v), want %s", wire, err, want)
	}
}

func TestAttachRollbackInfo_ManagedService_StaysNil(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "s1", Name: "db"}}).
		WithServiceAppVersions("s1", []platform.AppVersionEvent{
			{ID: "av-new", ServiceStackID: "s1", Status: platform.AppVersionStatusActive.Status(), Sequence: 1},
		})
	services := []workflow.ServiceSnapshot{{Hostname: "db", RuntimeClass: topology.RuntimeManaged}}

	attachRollbackInfo(context.Background(), services, mock, "proj-1")

	if services[0].Rollback != nil {
		t.Errorf("Rollback = %+v, want nil for a managed service", services[0].Rollback)
	}
}

func TestAttachRollbackInfo_UnknownHostname_StaysNil(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "s1", Name: "otherhost"}})
	services := []workflow.ServiceSnapshot{{Hostname: "appstage", RuntimeClass: topology.RuntimeDynamic}}

	attachRollbackInfo(context.Background(), services, mock, "proj-1")

	if services[0].Rollback != nil {
		t.Errorf("Rollback = %+v, want nil when no live service matches the snapshot hostname", services[0].Rollback)
	}
}

func TestAttachRollbackInfo_NeverDeployed_StaysNil(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "s1", Name: "appstage"}}).
		WithServiceAppVersions("s1", []platform.AppVersionEvent{})
	services := []workflow.ServiceSnapshot{{Hostname: "appstage", RuntimeClass: topology.RuntimeDynamic}}

	attachRollbackInfo(context.Background(), services, mock, "proj-1")

	if services[0].Rollback != nil {
		t.Errorf("Rollback = %+v, want nil for a service with no app-version history", services[0].Rollback)
	}
}

// barrierAppVersionsClient holds platform reads until their entry receipts
// prove the service reads overlap.
type barrierAppVersionsClient struct {
	platform.Client
	barrier *readBarrier
}

func (c *barrierAppVersionsClient) ListServiceAppVersions(ctx context.Context, serviceID string) ([]platform.AppVersionEvent, error) {
	if err := c.barrier.enter(ctx); err != nil {
		return nil, fmt.Errorf("app versions read barrier: %w", err)
	}
	return c.Client.ListServiceAppVersions(ctx, serviceID)
}

func TestAttachRollbackInfo_ManyServices_ReadsRunConcurrently(t *testing.T) {
	t.Parallel()
	barrier := &readBarrier{entered: make(chan struct{}, 5), release: make(chan struct{})}
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "s1", Name: "svc1"},
			{ID: "s2", Name: "svc2"},
			{ID: "s3", Name: "svc3"},
			{ID: "s4", Name: "svc4"},
			{ID: "s5", Name: "svc5"},
		})
	for _, id := range []string{"s1", "s2", "s3", "s4", "s5"} {
		mock.WithServiceAppVersions(id, []platform.AppVersionEvent{
			{ID: "av-" + id, ServiceStackID: id, Status: platform.AppVersionStatusActive.Status(), Sequence: 1},
		})
	}
	client := &barrierAppVersionsClient{Client: mock, barrier: barrier}
	services := []workflow.ServiceSnapshot{
		{Hostname: "svc1", RuntimeClass: topology.RuntimeDynamic},
		{Hostname: "svc2", RuntimeClass: topology.RuntimeDynamic},
		{Hostname: "svc3", RuntimeClass: topology.RuntimeDynamic},
		{Hostname: "svc4", RuntimeClass: topology.RuntimeDynamic},
		{Hostname: "svc5", RuntimeClass: topology.RuntimeDynamic},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		attachRollbackInfo(context.Background(), services, client, "proj-1")
	}()
	for range services {
		<-barrier.entered
	}
	close(barrier.release)
	<-done
	for _, svc := range services {
		if svc.Rollback == nil || svc.Rollback.Active == "" {
			t.Errorf("service %s: Rollback = %+v, want Active set", svc.Hostname, svc.Rollback)
		}
	}
}

// appVersionReadCounter counts the app-version history reads that reach the
// platform.
type appVersionReadCounter struct {
	platform.Client
	reads atomic.Int32
}

func (c *appVersionReadCounter) ListServiceAppVersions(ctx context.Context, serviceID string) ([]platform.AppVersionEvent, error) {
	c.reads.Add(1)
	return c.Client.ListServiceAppVersions(ctx, serviceID) //nolint:wrapcheck // test double
}

// TestAttachRollbackInfo_PoolAndSandbox_NeverRead pins that a pool or a Box
// gets no app-version history read: neither carries the app's versions
// (docs/spec-workflows.md §8 PS-3).
func TestAttachRollbackInfo_PoolAndSandbox_NeverRead(t *testing.T) {
	t.Parallel()
	for _, class := range []topology.RuntimeClass{topology.RuntimePool, topology.RuntimeSandbox} {
		t.Run(string(class), func(t *testing.T) {
			t.Parallel()
			counter := &appVersionReadCounter{Client: platform.NewMock().
				WithServices([]platform.ServiceStack{{ID: "s1", Name: "box"}}).
				WithServiceAppVersions("s1", []platform.AppVersionEvent{
					{ID: "av-new", ServiceStackID: "s1", Status: platform.AppVersionStatusActive.Status(), Sequence: 1},
				})}
			services := []workflow.ServiceSnapshot{{Hostname: "box", RuntimeClass: class}}

			attachRollbackInfo(context.Background(), services, counter, "proj-1")

			if n := counter.reads.Load(); n != 0 {
				t.Errorf("app-version reads = %d, want 0 for class %q", n, class)
			}
			if services[0].Rollback != nil {
				t.Errorf("Rollback = %+v, want nil for class %q", services[0].Rollback, class)
			}
		})
	}
}
