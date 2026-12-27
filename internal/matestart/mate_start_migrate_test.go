package matestart

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/matestart/mate_start_migrate.go | 		if !topology.IsPoolType(s.ServiceStackTypeInfo.ServiceStackTypeVersionName) { → 		if !topology.IsPoolType(s.ServiceStackTypeInfo.ServiceStackTypeVersionName) && false {
func TestMigrateAtMateStart_MSPoolBearers_EachPoolOnceAndNoOtherService(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-pool", Name: "devpool", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}},
			{ID: "svc-api", Name: "api", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		}).
		WithServiceEnv("svc-zcp", nil).
		WithProcess(&platform.Process{ID: "proc-envset-svc-zcp", Status: platform.ProcessStatusFinished})
	var said []string
	log := func(line string) { said = append(said, line) }
	writePoolBearers(t.Context(), mock, "proj-1", "svc-zcp", log)
	writePoolBearers(t.Context(), mock, "proj-1", "svc-zcp", log)
	envs, _ := mock.GetServiceEnv(t.Context(), "svc-zcp")
	keys := make([]string, 0, len(envs))
	for _, e := range envs {
		keys = append(keys, e.Key+"="+e.Content)
	}
	if want := []string{"devpool_LEASE_TOKEN=${devpool_API_TOKEN}"}; !slices.Equal(keys, want) {
		t.Errorf("zcp's service holds %v, want %v", keys, want)
	}
	if len(said) != 1 || !strings.Contains(said[0], "wrote the bearer reference devpool_LEASE_TOKEN") {
		t.Errorf("said %q, want one line for the one write", said)
	}
}

// witness: internal/matestart/mate_start_migrate.go | ops.MigrateLeasePlacement(ctx, stateDir, mate.HQIdentity(lookup).Origin) → ops.MigrateLeasePlacement(ctx, stateDir, "")
func TestMigrateAtMateStart_MSOldLease_GetsItsHQRepository(t *testing.T) {
	t.Parallel()
	const origin = "https://hq.example.test"
	stateDir := t.TempDir()
	dir := filepath.Join(stateDir, "leases")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw := `{"poolHostname":"webpool","poolServiceId":"svc-webpool","containerId":"c-webpool-3","containerNumber":3,
"containerHostname":"node-id-3.runtime.webpool.zerops","lease":"lease-secret","branch":"fix-header",
"repo":"` + origin + `/git/org-1/app-1/apps","acquiredAt":"2026-12-02T10:00:00Z","stableNumber":3}`
	if err := os.WriteFile(filepath.Join(dir, "webpool-3.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	live := map[string]string{"serviceId": "svc-zcp", "projectId": "proj-1", "ZCP_MATE_ENABLED": "1", hq.EnvOrigin: origin}
	env := func() func(string) string { return func(k string) string { return live[k] } }
	MigrateAtMateStart(t.Context(), env, stateDir, func(string) {})
	target, held, err := ops.LeaseTarget(stateDir, "webpool-3")
	if err != nil || !held {
		t.Fatalf("lease held = %v, error = %v", held, err)
	}
	if target.HQ == nil || target.HQ.AppID != "app-1" || target.HQ.Repo != "apps" || target.Branch != "fix-header" {
		t.Errorf("target = %+v, HQ = %+v, want app-1/apps on fix-header", target, target.HQ)
	}
}
