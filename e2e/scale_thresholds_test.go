//go:build e2e

// Tests for: e2e — a scale of a database takes the new values and keeps the
// database's scaling profile. SP-KEEP (internal/ops) proves the request zcp
// sends; only Zerops shows what it does with it.
//
// Run: go test ./e2e/ -tags e2e -count=1 -v -run TestE2E_Scale_KeepsProfile -timeout 900s

package e2e_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/manage.go | p.Profile, p.ProfileOverrides = svc.Profile, svc.ProfileOverrides → _ = svc.Profile
func TestE2E_Scale_KeepsProfile(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()

	const profile = "oltp-production"
	host := "zcpscl" + randomSuffix()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
		defer cancel()
		cleanupServices(ctx, h.client, h.projectID, host)
	})
	imported, err := h.client.ImportServices(ctx, h.projectID, fmt.Sprintf(`services:
  - hostname: %s
    type: postgresql:single@18
    profile: %s
`, host, profile))
	if err != nil {
		t.Fatalf("import %s: %v", host, err)
	}
	if len(imported.ServiceStacks) != 1 {
		t.Fatalf("import %s: %+v", host, imported.ServiceStacks)
	}
	id := imported.ServiceStacks[0].ID
	for _, p := range imported.ServiceStacks[0].Processes {
		waitForProcessDirect(ctx, h.client, p.ID)
	}
	born := mustActiveService(ctx, t, h, id)
	if born.Profile != profile {
		t.Fatalf("profile after the import = %q, want %q", born.Profile, profile)
	}

	minRAM, freeRAM, freePct := 3.0, 0.25, 15.0
	result, err := ops.Scale(ctx, h.client, h.projectID, host, ops.ScaleParams{
		MinRAM: &minRAM, MinFreeRAMGB: &freeRAM, MinFreeRAMPercent: &freePct,
	})
	if err != nil {
		t.Fatalf("scale %s: %v", host, err)
	}
	if result.Process != nil {
		waitForProcessDirect(ctx, h.client, result.Process.ID)
	}

	scaled := mustActiveService(ctx, t, h, id)
	if scaled.Profile != profile {
		t.Errorf("profile after the scale = %q, want %q", scaled.Profile, profile)
	}
	a := scaled.CurrentAutoscaling
	if a == nil {
		t.Fatal("no autoscaling after the scale")
	}
	if a.MinRAM != minRAM || a.MinFreeRAMGB != freeRAM || a.MinFreeRAMPercent != freePct {
		t.Errorf("after the scale minRam=%v minFreeRamGB=%v minFreeRamPercent=%v, want %v, %v, %v",
			a.MinRAM, a.MinFreeRAMGB, a.MinFreeRAMPercent, minRAM, freeRAM, freePct)
	}
}

// mustActiveService reads the service by its id until it is active.
func mustActiveService(ctx context.Context, t *testing.T, h *e2eHarness, id string) *platform.ServiceStack {
	t.Helper()
	for {
		svc, err := h.client.GetService(ctx, id)
		if err != nil {
			t.Fatalf("read service %s: %v", id, err)
		}
		if svc.Status.Word() == platform.ServiceStatusActive {
			return svc
		}
		select {
		case <-ctx.Done():
			t.Fatalf("service %s is %s, not active in time", id, svc.Status.Word())
		case <-time.After(3 * time.Second):
		}
	}
}
