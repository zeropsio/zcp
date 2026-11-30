package ops

import (
	"context"
	"errors"
	"testing"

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
			wf.deps.SSH = newReleaseLeaseSSH(map[string]*releaseLeaseContainer{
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
