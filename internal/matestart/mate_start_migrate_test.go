package matestart

import (
	"slices"
	"strings"
	"testing"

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
