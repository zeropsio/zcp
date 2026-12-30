package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// poolMemoryClient answers the pool with the scale it was last sent, and
// records how many containers the orchestrator was asked for before each raise.
type poolMemoryClient struct {
	*platform.Mock
	orch    *warmOrch
	refused error
	sent    []platform.AutoscalingParams
	asked   int
}

func (c *poolMemoryClient) SetAutoscaling(_ context.Context, _ string, p platform.AutoscalingParams) (*platform.Process, error) {
	if c.refused != nil {
		return nil, c.refused
	}
	c.sent = append(c.sent, p)
	c.asked += c.orch.acquires + len(c.orch.creates)
	c.WithService(poolOfMemory(*p.VerticalMinRAM))
	return nil, nil //nolint:nilnil // the platform answers a synchronous change with no process
}

func poolOfMemory(minRAM float64) *platform.ServiceStack {
	svc := poolService("svc-pool", testPoolHost)
	svc.CustomAutoscaling = &platform.CustomAutoscaling{MinRAM: minRAM, MaxRAM: 8, HorizontalMaxCount: 4}
	return &svc
}

// witness: internal/ops/pool_memory.go | if scale.MinRAM >= want { → if scale.MinRAM >= want || scale.MinRAM > 0 {
func TestLeaseAcquire_LPPoolMemory_RaisedBeforeAContainerIsAskedFor(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name          string
		minRAM        float64
		refused       error
		raises, calls int
	}{
		{name: "lower", minRAM: 0.125, raises: 1, calls: 2},
		{name: "at the minimum", minRAM: 0.5, calls: 2},
		{name: "higher", minRAM: 4, calls: 2},
		{name: "lower, the raise refused", minRAM: 0.125, refused: errors.New("the platform refused")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			orch := newWarmOrch(4)
			wf := newWarmFixture(t, orch)
			pool := poolOfMemory(tt.minRAM)
			client := &poolMemoryClient{Mock: platform.NewMock().
				WithProject(&platform.Project{ID: "p1", Name: "proj"}).
				WithServices([]platform.ServiceStack{*pool}).WithService(pool).
				WithServiceEnv("svc-pool", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: testPoolToken, Sensitive: true}}),
				orch: orch, refused: tt.refused}
			wf.deps.Client = client
			wf.deps.SSH = newSupervisedSSH(map[string]*supervisedContainer{
				"devpool-3": {installed: imageSupervisorVersion},
			})

			_, err := LeaseAcquire(t.Context(), wf.deps, testPoolHost, testRepo, "feature")
			if !errors.Is(err, tt.refused) {
				t.Fatalf("acquire: %v, want %v", err, tt.refused)
			}
			if got := orch.acquires + len(orch.creates); got != tt.calls {
				t.Errorf("the orchestrator was asked %d times, want %d", got, tt.calls)
			}
			if len(client.sent) != tt.raises || client.asked != 0 {
				t.Fatalf("raises = %+v after %d asks, want %d before any", client.sent, client.asked, tt.raises)
			}
			for _, sent := range client.sent {
				if *sent.VerticalMinRAM != 0.5 || *sent.VerticalMaxRAM != 8 || *sent.HorizontalMaxCount != 4 {
					t.Errorf("sent %+v, want minRam 0.5 with maxRam 8 and 4 containers kept", sent)
				}
			}
		})
	}
}

// writerCoresClient records the minCpu the pool is sent, and whether a
// container had been asked for by then. Like Zerops, it refuses a startCpu
// below it.
type writerCoresClient struct {
	*platform.Mock
	orch    *warmOrch
	refused error
	minCPU  []int32
	asked   int
}

func (c *writerCoresClient) SetAutoscaling(_ context.Context, _ string, p platform.AutoscalingParams) (*platform.Process, error) {
	if p.VerticalStartCPU == nil || *p.VerticalStartCPU < *p.VerticalMinCPU {
		return nil, errors.New("startCpuCoreCount: must not be less than minResource.cpuCoreCount")
	}
	c.minCPU = append(c.minCPU, *p.VerticalMinCPU)
	c.asked += c.orch.acquires + len(c.orch.creates)
	return nil, c.refused
}

// witness: internal/ops/pool_memory.go | want := writerMinCPU → want := 1
func TestLeaseAcquireForMate_LPWriterCores_RaisedBeforeAContainerIsAskedFor(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		scale   platform.CustomAutoscaling
		person  bool
		refused error
		sent    []int32
	}{
		{name: "one core, two at the start", scale: platform.CustomAutoscaling{MinCPU: 1, MaxCPU: 8, StartCPUCoreCount: 2}, sent: []int32{4}},
		{name: "a lower maximum", scale: platform.CustomAutoscaling{MinCPU: 1, MaxCPU: 3}, sent: []int32{3}},
		{name: "enough", scale: platform.CustomAutoscaling{MinCPU: 6, MaxCPU: 8}},
		{name: "dedicated", scale: platform.CustomAutoscaling{CPUMode: cpuModeDedicated, MinCPU: 1, MaxCPU: 8}},
		{name: "an agent's own copy", scale: platform.CustomAutoscaling{MinCPU: 1, MaxCPU: 8}, person: true},
		{name: "refused", scale: platform.CustomAutoscaling{MinCPU: 1, MaxCPU: 8}, refused: errors.New("the platform refused"), sent: []int32{4}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			orch := newWarmOrch(4)
			wf := newWarmFixture(t, orch)
			pool := poolOfMemory(1)
			tt.scale.MinRAM, tt.scale.MaxRAM, tt.scale.HorizontalMaxCount = 1, 8, 4
			pool.CustomAutoscaling = &tt.scale
			client := &writerCoresClient{Mock: platform.NewMock().
				WithProject(&platform.Project{ID: "p1", Name: "proj"}).
				WithServices([]platform.ServiceStack{*pool}).WithService(pool).
				WithServiceEnv("svc-pool", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: testPoolToken, Sensitive: true}}),
				orch: orch, refused: tt.refused}
			wf.deps.Client = client
			wf.deps.SSH = newSupervisedSSH(map[string]*supervisedContainer{
				"devpool-3": {installed: imageSupervisorVersion},
			})

			var change LeaseChange
			var err error
			if tt.person {
				change, err = LeaseAcquireGroupChange(t.Context(), wf.deps, []string{testPoolHost}, testRepo, "feature")
			} else {
				change, err = LeaseAcquireForMate(t.Context(), wf.deps, testPoolHost, testRepo, "crewtree/ada", time.Time{})
			}
			if err != nil {
				t.Fatalf("acquire: %v", err)
			}
			if !slices.Equal(client.minCPU, tt.sent) || client.asked != 0 {
				t.Errorf("minCpu sent %v after %d asks, want %v before any", client.minCPU, client.asked, tt.sent)
			}
			if noted := strings.Contains(fmt.Sprintf("%+v", change), "the platform refused"); noted != (tt.refused != nil) {
				t.Errorf("the refusal is noted: %v in %+v", noted, change)
			}
		})
	}
}

type stageMemoryClient struct {
	*platform.Mock
	requested platform.AutoscalingParams
	applied   platform.AutoscalingParams
	stageMin  float64
}

func (c *stageMemoryClient) SetAutoscaling(ctx context.Context, id string, params platform.AutoscalingParams) (*platform.Process, error) {
	c.requested = params
	return c.Mock.SetAutoscaling(ctx, id, params)
}

func (c *stageMemoryClient) GetProcess(ctx context.Context, id string) (*platform.Process, error) {
	process, err := c.Mock.GetProcess(ctx, id)
	if err == nil && process.Status == platform.ProcessStatusFinished {
		c.applied = c.requested
		c.stageMin = *c.applied.VerticalMinRAM
	}
	return process, err
}

func (c *stageMemoryClient) BuildAndDeployAppVersion(ctx context.Context, id, config, setup string) (*platform.Process, error) {
	if c.stageMin < 0.5 {
		return nil, errors.New("the stage started below 0.5 GB")
	}
	return c.Mock.BuildAndDeployAppVersion(ctx, id, config, setup)
}

type stageMemorySource struct{}

func (stageMemorySource) Open(context.Context, string, string) (CommitSource, error) {
	return CommitSource{Archive: io.NopCloser(strings.NewReader("source"))}, nil
}

// witness: internal/ops/commit_deploy.go | if err := holdStageMemory(ctx, r.client, service); err != nil { → if err := holdStageMemory(ctx, r.client, service); err != nil && platform.ClassOf(err) == platform.ClassRefused {
func TestCommitDeploy_SVStageMemory_UndersizedStage_ScalesBeforeDeploy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                    string
		minRAM, maxRAM, wantMax float64
		scaleStatus             string
		wantDeploy              bool
	}{
		{name: "platform default", minRAM: 0.125, maxRAM: 6, scaleStatus: platform.ProcessStatusFinished, wantDeploy: true},
		{name: "low custom cap", minRAM: 0.125, maxRAM: 0.25, wantMax: 0.5, scaleStatus: platform.ProcessStatusFinished, wantDeploy: true},
		{name: "already large enough", minRAM: 2, maxRAM: 6, wantDeploy: true},
		{name: "raise failed", minRAM: 0.125, maxRAM: 6, scaleStatus: platform.ProcessStatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stage := &platform.ServiceStack{
				ID: "stage", ProjectID: "project", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "ubuntu/nodejs@24"},
				CurrentAutoscaling:   &platform.CustomAutoscaling{MinRAM: tc.minRAM, MaxRAM: tc.maxRAM, MinCPU: 2},
				CustomAutoscaling:    &platform.CustomAutoscaling{MaxRAM: tc.wantMax / 2, MinCPU: 2},
			}
			client := &stageMemoryClient{Mock: platform.NewMock().WithService(stage), stageMin: tc.minRAM}
			if tc.scaleStatus != "" {
				proc := &platform.Process{ID: "scale", Status: tc.scaleStatus}
				client.WithAutoscalingProcess(proc).WithProcess(proc)
			}
			res, err := CommitDeploy(t.Context(), client, stageMemorySource{}, CommitDeployRequest{
				ServiceID: stage.ID, Hostname: stage.Name, Setup: "app", Repository: "app/code", Commit: "abc123",
			})
			if (err == nil) != tc.wantDeploy || res.BuildRequested != tc.wantDeploy {
				t.Fatalf("deploy = %+v, %v, want submitted %t", res, err, tc.wantDeploy)
			}
			if tc.minRAM >= 0.5 {
				if client.stageMin != tc.minRAM || client.requested.VerticalMinRAM != nil {
					t.Errorf("stage minimum changed from %g to %g", tc.minRAM, client.stageMin)
				}
			} else if tc.wantDeploy {
				applied := client.applied
				if applied.VerticalMinRAM == nil || *applied.VerticalMinRAM != 0.5 || applied.VerticalMinCPU == nil || *applied.VerticalMinCPU != 2 {
					t.Fatalf("applied scale = %+v, want minRam 0.5 and minCpu 2", applied)
				}
				if got := applied.VerticalMaxRAM; got == nil && tc.wantMax != 0 || got != nil && *got != tc.wantMax {
					t.Errorf("applied maxRam = %v, want %g (zero means platform default)", got, tc.wantMax)
				}
			}
		})
	}
}
