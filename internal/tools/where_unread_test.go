package tools

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// failingServices fails the first fails reads of the project's services.
type failingServices struct {
	*platform.Mock
	fails, reads atomic.Int32
	err          error
}

func (f *failingServices) ListServicesDirect(ctx context.Context, projectID string) ([]platform.ServiceStack, error) {
	if f.reads.Add(1) <= f.fails.Load() {
		return nil, f.err
	}
	return f.Mock.ListServicesDirect(ctx, projectID)
}

// witness: internal/tools/where.go | for err != nil && whereAsksAgain(err) && → for false &&
// witness: internal/tools/where.go | errors.As(err, &pe) && pe.Code != platform.ErrAPIRateLimited → errors.As(err, &pe)
// witness: internal/tools/where.go | (!workingCopy.HasHQ && change.Open) → false
// witness: internal/workflow/where.go | whereClip(reason, 160) → reason
// witness: internal/tools/where.go | g.projectUnread(whereReason(event.err.Error())) → _ = event.err
// witness: internal/tools/where.go | workflow.RecordedEnvelope(g.deps.StateDir, → workflow.RecordedEnvelope("",
// witness: internal/workflow/where.go | if facts.ProjectUnread != "" { → if facts.ProjectUnread == "never" {
func TestWhere_WGUnread_AnswersWithWhatIsKnown(t *testing.T) {
	t.Parallel()
	unanswered := platform.NewPlatformError(platform.ErrNetworkError, "connection refused", "")
	limited := platform.NewPlatformError(platform.ErrAPIRateLimited, "too many calls", "")
	page := platform.NewPlatformError(platform.ErrPermissionDenied, strings.Repeat("a page of a gateway ", 60), "")
	refused := platform.NewPlatformError(platform.ErrPermissionDenied, "no right to it", "")
	held := workflow.StateEnvelope{Leases: &[]workflow.LeaseSnapshot{{Alias: "devpool-3", Pool: "devpool", Branch: "feat-x", State: "recorded", Unverified: true, HQ: &hq.RepoRef{Repo: "app"}}}}
	open := []workflow.HQRepoChanges{{Repo: "app", Changes: []workflow.HQChangeLine{{Number: 7, Branch: "feat-x", Open: true}}}}
	if got := workflow.RenderWhere(whereFacts(held, nil, nil, nil, nil, open, runtime.Info{MateEnabled: true}, []string{"devpool-3"}, time.Time{}, nil, nil, nil)); !strings.Contains(got, "change #7") {
		t.Errorf("the copy's open change is left out: %q", got)
	}
	for _, tc := range []struct {
		name  string
		err   error
		fails int32
		reads int32
		want  []string
		not   string
	}{
		{"one read unanswered", unanswered, 1, 0, []string{"stage appstage"}, "were not read"},
		{"none answered", unanswered, 1 << 30, 0, []string{"services were not read", "devpool-3 (this conversation's)", "branch feat-x"}, workflow.WhereNoPart},
		{"refused", refused, 1 << 30, 1, []string{"services were not read", "no right to it", "devpool-3"}, workflow.WhereNoPart},
		{"a limit reached", limited, 1 << 30, 1, []string{"services were not read", "too many calls"}, workflow.WhereNoPart},
		{"a long refusal", page, 1 << 30, 1, []string{"services were not read", "a page of a gateway"}, workflow.WhereNoPart},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeLeaseRecordFile(t, dir, "devpool", "svc-pool", "c-abc", 3, "feat-x")
			if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "appdev", Mode: topology.PlanModeStandard, BootstrappedAt: "2026-11-25",
				Stages: []topology.StageRef{{Hostname: "appstage", SetupName: "app"}}}); err != nil {
				t.Fatal(err)
			}
			client := &failingServices{err: tc.err, Mock: platform.NewMock().WithProject(&platform.Project{ID: "proj-1", Name: "proj"}).
				WithServices([]platform.ServiceStack{{ID: "svc-stage", Name: "appstage"}, {ID: "svc-dev", Name: "appdev"}})}
			client.fails.Store(tc.fails)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				deps := ops.LeaseDeps{Client: client, ProjectID: "proj-1", StateDir: dir,
					Swarm: func(string, string) ops.SwarmAPI { return retireSwarm{} }}
				got, err := WhereAnswer(ctx, deps, runtime.Info{}, []string{"devpool-3"}, time.Now())
				if err != nil {
					t.Fatalf("where: %v", err)
				}
				for _, want := range tc.want {
					if !strings.Contains(got, want) {
						t.Errorf("answer %q lacks %q", got, want)
					}
				}
				if strings.Contains(got, tc.not) {
					t.Errorf("answer %q says %q", got, tc.not)
				}
				if len(got) > workflow.WhereBudgetBytes {
					t.Errorf("answer of %d bytes, want %d at most: %q", len(got), workflow.WhereBudgetBytes, got)
				}
				if tc.reads != 0 && client.reads.Load() != tc.reads {
					t.Errorf("services read %d times, want %d", client.reads.Load(), tc.reads)
				}
			})
		})
	}
}
