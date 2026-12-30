package ops

import (
	"context"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/env.go | if err := refuseOpenService(hostname, svc.ServiceStackTypeInfo.ServiceStackTypeVersionName, → if err := refuseOpenService(hostname, "nodejs@24",
// witness: internal/ops/env.go | if err := refuseOpenProject(pairs); err != nil { → if err := refuseOpenProject(nil); err != nil {
// witness: internal/ops/import.go | if err := refuseOpenServices(doc); err != nil { → if err := refuseOpenServices(nil); err != nil {
// witness: internal/ops/env_isolation.go | value = item["value"] → value = item["content"]
// witness: internal/ops/env_isolation.go | case strings.HasPrefix(serviceType, zcpTypePrefix): → case serviceType == zcpTypePrefix:
// witness: internal/ops/import.go | if sent == nil { → if sent != nil && sent == nil {
func TestImport_IMOpenPool_APoolIsNeverOpenedToTheWholeProject(t *testing.T) {
	t.Parallel()
	services := []platform.ServiceStack{
		{ID: "svc-1", Name: "webpool", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}},
		{ID: "svc-2", Name: "db", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "postgresql@18"}},
		{ID: "svc-3", Name: "zcp", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "zcp@1"}},
	}
	for _, tc := range []struct {
		name, host, typ, rules string // host "" is the project
		opened                 string // the secret the refusal names, "" for none
	}{
		{"open pool", "webpool", "swarm@1", "none", "ADMIN_TOKEN"},
		{"open pool that blocks one service", "webpool", "swarm@1", "none -service@api", "ADMIN_TOKEN"},
		{"pool shared with one service", "webpool", "swarm@1", "service service@api", ""},
		{"zcp's own service open", "zcp", "zcp@1", "none", "ZCP_API_KEY"},
		{"open database", "db", "postgresql@18", "none", ""},
		{"open project", "", "", "none", "ADMIN_TOKEN"},
		{"open project that blocks one service", "", "", "none -service@api", "ADMIN_TOKEN"},
		{"project shared with one service", "", "", "service service@api", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			check := func(what string, client *platform.Mock, err error) {
				t.Helper()
				if tc.opened == "" {
					if err != nil && strings.Contains(err.Error(), "nothing was changed") {
						t.Errorf("%s: refused with %v, want it through", what, err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.opened) {
					t.Errorf("%s: err = %v, want a refusal naming %s", what, err, tc.opened)
				}
				if err != nil && strings.Contains(err.Error(), "may be written already") {
					t.Errorf("%s: err = %v, says a value may be written where none was sent", what, err)
				}
				if len(client.CapturedProjectEnvCreations) != 0 {
					t.Errorf("%s: the value beside it was written: %+v", what, client.CapturedProjectEnvCreations)
				}
			}
			client := platform.NewMock().WithServices(services)
			_, err := EnvSet(context.Background(), client, "proj", tc.host, tc.host == "", []string{"BESIDE=1", "envIsolation=" + tc.rules}, nil)
			check("env set", client, err)

			head := "services:\n  - hostname: " + tc.host + "\n    type: " + tc.typ + "\n    "
			fields := []string{"envIsolation: " + tc.rules, "vault:\n      envIsolation: " + tc.rules, "envSecrets:\n      envIsolation: {value: " + tc.rules + "}"}
			if tc.host == "" {
				head = "project:\n  "
				fields = []string{"envVariables:\n    BESIDE: 1\n    envIsolation: " + tc.rules, "vault:\n    BESIDE: 1\n    envIsolation: {value: " + tc.rules + "}"}
			}
			for _, field := range fields {
				client := platform.NewMock()
				_, err := Import(context.Background(), client, "proj", head+field+"\n", "", "")
				check("import of\n"+head+field, client, err)
			}
		})
	}
}

// witness: internal/ops/env.go | if held.Type == platform.ProjectEnvSystem { → if held.Type == "" {
// witness: internal/ops/env.go | held.Type == platform.ProjectEnvSystem && !held.Editable → held.Type == ""
func TestImport_IMSystemKey_AKeyZeropsMadeIsUpdatedOrNothingIsWritten(t *testing.T) {
	t.Parallel()
	project := func() *platform.Mock {
		return platform.NewMock().
			WithProjectEnv([]platform.ProjectEnvVar{
				{ID: "env-iso", Key: "envIsolation", Content: "service", Type: platform.ProjectEnvSystem, Editable: true, Sensitive: true},
				{ID: "env-host", Key: "zeropsSubdomainHost", Content: "abc", Type: platform.ProjectEnvSystem},
			}).
			WithError("DeleteProjectEnv", platform.NewPlatformError(platform.ErrInvalidParameter, "Deleting system userData is forbidden", ""))
	}

	client := project()
	result, err := EnvSet(t.Context(), client, "proj", "", true, []string{"BESIDE=1", "envIsolation=service service@api"}, nil)
	if err != nil || len(result.Stored) != 2 || !result.Stored[1].Replaced {
		t.Errorf("set beside envIsolation = %+v, %v; want both stored", result, err)
	}
	if envs, _ := client.GetProjectEnv(t.Context(), "proj"); envs[0].Content != "service service@api" || !envs[0].Sensitive {
		t.Errorf("envIsolation = %+v, want the new rules in its own entry with its own flag", envs[0])
	}

	client = project()
	if _, err := EnvSet(t.Context(), client, "proj", "", true, []string{"BESIDE=1", "zeropsSubdomainHost=x"}, nil); err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("a key nobody can change: err = %v, want a refusal", err)
	}
	if len(client.CapturedProjectEnvCreations) != 0 {
		t.Errorf("the value beside a refused key was written: %+v", client.CapturedProjectEnvCreations)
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
