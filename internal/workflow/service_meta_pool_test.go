package workflow

import (
	"testing"

	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/workflow/bootstrap_outputs.go | meta.DevPool.ServiceID != existing.DevPool.ServiceID → meta.DevPool.ServiceID == existing.DevPool.ServiceID
func TestAdoptPoolPair_METAPOOLSTAMP_APoolBornAgainTakesTheFreshEntry(t *testing.T) {
	t.Parallel()
	const stamp = "2026-12-13T16:54:03Z"
	stamped := topology.PublicAccessRecord{Intent: topology.PublicAccessAuto, SubdomainEnabledByZcpAt: stamp}
	tests := []struct {
		name         string
		recorded     topology.PublicAccessRecord
		secondPoolID string
		want         topology.PublicAccessRecord
	}{
		{"born again: the old pool's stamp is not carried", stamped, "pool-new", topology.PublicAccessRecord{Intent: topology.PublicAccessAuto}},
		{"born again: the none the old stamp reconciled to is not carried", topology.PublicAccessRecord{Intent: topology.PublicAccessNone}, "pool-new", topology.PublicAccessRecord{Intent: topology.PublicAccessAuto}},
		{"the same pool recorded again keeps its entry", stamped, "pool-old", stamped},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			target := BootstrapTarget{Runtime: RuntimeTarget{
				DevHostname: "apppool", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage",
			}}
			if err := AdoptPoolPair(dir, target, "pool-old", "2026-12-13"); err != nil {
				t.Fatalf("first adopt: %v", err)
			}
			if err := UpsertServiceMeta(dir, "apppool", func(m *ServiceMeta, _ bool) error {
				m.SetPublicAccess("apppool", tt.recorded)
				m.SetPublicAccess("appstage", stamped)
				return nil
			}); err != nil {
				t.Fatalf("record: %v", err)
			}
			if err := AdoptPoolPair(dir, target, tt.secondPoolID, "2026-12-13"); err != nil {
				t.Fatalf("second adopt: %v", err)
			}
			meta, err := ReadServiceMeta(dir, "apppool")
			if err != nil || meta == nil {
				t.Fatalf("ReadServiceMeta: %v, %v", meta, err)
			}
			if got := meta.PublicAccess["apppool"]; got != tt.want {
				t.Errorf("the pool's entry = %+v, want %+v: an entry of another service keeps the acquire from enabling the subdomain, and the preview answers 502", got, tt.want)
			}
			if got := meta.PublicAccess["appstage"]; got != stamped {
				t.Errorf("the stage's entry = %+v, want %+v: the stage is the same service", got, stamped)
			}
			if meta.DevPool == nil || meta.DevPool.ServiceID != tt.secondPoolID {
				t.Errorf("devPool = %+v, want service %q", meta.DevPool, tt.secondPoolID)
			}
		})
	}
}
