package ops

import (
	"context"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/env.go | if err := refuseOpenPool(hostname, svc.ServiceStackTypeInfo.ServiceStackTypeVersionName, → if err := refuseOpenPool(hostname, "nodejs@24",
// witness: internal/ops/import.go | if err := refuseOpenPools(doc); err != nil { → if err := refuseOpenPools(nil); err != nil {
// witness: internal/ops/env_isolation.go | value = item["value"] → value = item["content"]
func TestImport_IMOpenPool_APoolIsNeverOpenedToTheWholeProject(t *testing.T) {
	t.Parallel()
	services := []platform.ServiceStack{
		{ID: "svc-1", Name: "webpool", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}},
		{ID: "svc-2", Name: "db", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "postgresql@18"}},
	}
	for _, tc := range []struct {
		name, host, typ, rules string
		refused                bool
	}{
		{"open pool", "webpool", "swarm@1", "none", true},
		{"open pool that blocks one service", "webpool", "swarm@1", "none -service@api", true},
		{"pool shared with one service", "webpool", "swarm@1", "service service@api", false},
		{"open database", "db", "postgresql@18", "none", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := platform.NewMock().WithServices(services)
			_, err := EnvSet(context.Background(), client, "proj", tc.host, false, []string{"envIsolation=" + tc.rules}, nil)
			if refused := err != nil && strings.Contains(err.Error(), "ADMIN_TOKEN"); refused != tc.refused {
				t.Errorf("env set: err = %v, refused want %v", err, tc.refused)
			}
			for _, field := range []string{"envIsolation: " + tc.rules, "vault:\n      envIsolation: " + tc.rules, "envSecrets:\n      envIsolation: {value: " + tc.rules + "}"} {
				doc := "services:\n  - hostname: " + tc.host + "\n    type: " + tc.typ + "\n    " + field + "\n"
				_, err := Import(context.Background(), platform.NewMock(), "proj", doc, "", false, "")
				if refused := err != nil && strings.Contains(err.Error(), "ADMIN_TOKEN"); refused != tc.refused {
					t.Errorf("import of\n%s\nerr = %v, refused want %v", doc, err, tc.refused)
				}
			}
		})
	}
}

// witness: internal/ops/env_isolation.go | return strings.Join(append(rules, grant), " "), false, false → return grant, false, false
func TestAdmitContainerToProjectEnv_ProjectNotAdmittingTheContainer_GainsItKeepingEveryOtherRule(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, before, after string
		changed, refused    bool
	}{
		{name: "default isolation gains the container", before: "service", after: "service service@zcp", changed: true},
		{name: "other grants and blocks are kept", before: "service service@api -service@worker", after: "service service@api -service@worker service@zcp", changed: true},
		{name: "already admitted is not written", before: "service service@zcp", after: "service service@zcp"},
		{name: "open project admits the container", before: "none -service@api", after: "none -service@api"},
		{name: "a block on the container is kept and refused", before: "none -service@zcp", after: "none -service@zcp", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := platform.NewMock().WithProjectEnv([]platform.ProjectEnvVar{
				{ID: "env-ssh", Key: "sshIsolation", Content: "vpn service@zcp", Type: platform.ProjectEnvSystem, Editable: true},
				{ID: "env-iso", Key: "envIsolation", Content: tc.before, Type: platform.ProjectEnvSystem, Editable: true},
			})
			got, err := AdmitContainerToProjectEnv(context.Background(), client, "proj", "zcp")
			if (err != nil) != tc.refused {
				t.Fatalf("err = %v, refused want %v", err, tc.refused)
			}
			if got.Changed != tc.changed {
				t.Fatalf("Changed = %v, want %v", got.Changed, tc.changed)
			}
			envs, _ := client.GetProjectEnv(context.Background(), "proj")
			if envs[1].Content != tc.after || envs[0].Content != "vpn service@zcp" {
				t.Fatalf("project env = %q / %q, want envIsolation %q and sshIsolation untouched", envs[1].Content, envs[0].Content, tc.after)
			}
		})
	}
}
