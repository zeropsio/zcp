package tools

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/platform"
)

// readersMock is a project of three runtimes and a database: api reads the
// Shared FOO and db's password, worker reads api's own TOKEN through
// `${api_TOKEN}`, web reads nothing, and zcp (the service running this
// session) reads FOO too.
func readersMock() *platform.Mock {
	runtime := func(id, name string) platform.ServiceStack {
		return platform.ServiceStack{ID: id, Name: name, Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"},
			ActiveAppVersion:     &platform.ActiveAppVersionDigest{ID: "av-" + name}}
	}
	return platform.NewMock().
		WithProject(&platform.Project{ID: "proj-1", Name: "p", Status: "ACTIVE"}).
		WithServices([]platform.ServiceStack{
			runtime("svc-api", "api"),
			runtime("svc-worker", "worker"),
			runtime("svc-web", "web"),
			runtime("svc-zcp", "zcp"),
			{ID: "svc-db", Name: "db", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "postgresql@17", ServiceStackTypeCategoryName: "STANDARD"}},
		}).
		WithServiceEnv("svc-api", []platform.ServiceEnvVar{{ID: "u-tok", Key: "TOKEN", Content: "t", Sensitive: true}}).
		WithServiceEnv("svc-db", []platform.ServiceEnvVar{{ID: "u-pw", Key: "password", Content: "p"}}).
		WithAppVersionUserData("av-api", []platform.ServiceEnvVar{
			{Key: "FOO_URL", Content: "https://${FOO}/x"},
			{Key: "DB_PASS", Content: "${db_password}"},
		}).
		WithAppVersionUserData("av-worker", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: "${api_TOKEN}"}}).
		WithAppVersionUserData("av-web", []platform.ServiceEnvVar{{Key: "NODE_ENV", Content: "production"}}).
		WithAppVersionUserData("av-zcp", []platform.ServiceEnvVar{{Key: "F", Content: "${FOO}"}}).
		WithProjectEnv([]platform.ProjectEnvVar{{ID: "pe-foo", Key: "FOO", Content: "old"}}).
		WithProcess(&platform.Process{ID: "proc-projenvset", Status: platform.ProcessStatusFinished}).
		WithProcess(&platform.Process{ID: "proc-envset-svc-api", Status: platform.ProcessStatusFinished}).
		WithProcess(&platform.Process{ID: "proc-envset-svc-web", Status: platform.ProcessStatusFinished}).
		WithProcess(&platform.Process{ID: "proc-projenvdel-pe-foo", Status: platform.ProcessStatusFinished}).
		WithProcess(&platform.Process{ID: "proc-restart-svc-api", Status: platform.ProcessStatusFinished}).
		WithProcess(&platform.Process{ID: "proc-restart-svc-worker", Status: platform.ProcessStatusFinished}).
		WithProcess(&platform.Process{ID: "proc-restart-svc-web", Status: platform.ProcessStatusFinished})
}

type envChangeWire struct {
	RestartedServices []string            `json:"restartedServices"`
	RestartWarnings   []string            `json:"restartWarnings"`
	RestartSkipped    bool                `json:"restartSkipped"`
	Readers           map[string][]string `json:"readers"`
	NextActions       string              `json:"nextActions"`
}

// TestEnvChange_RestartsOnlyReaders — a set or delete restarts the runtimes
// whose deployed run entries read the key (directly, through a chain, or as
// `${host_KEY}`), never one that does not reference it, never the service
// running this session. One that has the key only by its name is named and not
// restarted, since a restart stops the agent's dev servers.
func TestEnvChange_RestartsOnlyReaders(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		args          map[string]any
		mock          func(*platform.Mock) *platform.Mock
		wantRestarted []string
		wantReaders   map[string][]string
		wantNext      []string
		rejectNext    string
		wantWarn      []string
		wantSkipped   bool
	}{
		{
			name:          "Shared key restarts its readers only",
			args:          map[string]any{"action": "set", "project": true, "variables": []any{"FOO=new"}},
			wantRestarted: []string{"api"},
			wantReaders:   map[string][]string{"FOO": {"api", "zcp"}},
			wantWarn:      []string{"zcp"},
		},
		{
			name:          "service key restarts the services that reference it",
			args:          map[string]any{"action": "set", "serviceHostname": "api", "variables": []any{"TOKEN=new"}},
			wantRestarted: []string{"worker"},
			wantReaders:   map[string][]string{"TOKEN": {"worker"}},
			wantNext:      []string{"api has it only by its own name"},
		},
		{
			name:          "a service restarted for one key is not named as one to restart for another",
			args:          map[string]any{"action": "set", "project": true, "variables": []any{"FOO=new", "UNUSED=x"}},
			wantRestarted: []string{"api"},
			wantReaders:   map[string][]string{"FOO": {"api", "zcp"}, "UNUSED": nil},
			wantNext:      []string{"worker, web have it only by its own name"},
			rejectNext:    "api, worker",
			wantWarn:      []string{"zcp"},
		},
		{
			name:        "envIsolation is read by the platform and needs no line in zerops.yaml",
			args:        map[string]any{"action": "set", "project": true, "variables": []any{"envIsolation=service"}},
			wantReaders: map[string][]string{"envIsolation": nil},
			wantNext:    []string{"envIsolation is read by the platform itself", "needs no line in zerops.yaml"},
			rejectNext:  "run.envVariables",
		},
		{
			name:        "a Shared key nothing references restarts nothing and names who has it by name",
			args:        map[string]any{"action": "set", "project": true, "variables": []any{"UNUSED=x"}},
			wantReaders: map[string][]string{"UNUSED": nil},
			wantNext:    []string{"No zerops.yaml entry references UNUSED yet", "NAME: ${UNUSED}", "deploy", "api, worker, web have it only by its own name", "nothing restarted it"},
		},
		{
			name:        "a service's own key needs no line and names the service to restart",
			args:        map[string]any{"action": "set", "serviceHostname": "web", "variables": []any{"SIGNING=x"}},
			wantReaders: map[string][]string{"SIGNING": nil},
			wantNext:    []string{"SIGNING needs no line in zerops.yaml", "${web_SIGNING}", "web has it only by its own name"},
		},
		{
			name:          "delete restarts readers and warns they now read the literal",
			args:          map[string]any{"action": "delete", "project": true, "variables": []any{"FOO"}},
			wantRestarted: []string{"api"},
			wantReaders:   map[string][]string{"FOO": {"api", "zcp"}},
			wantWarn:      []string{"${FOO}", "literal"},
		},
		{
			name: "delete of a service's own key says nothing on how to get it",
			args: map[string]any{"action": "delete", "serviceHostname": "web", "variables": []any{"SIGNING"}},
			mock: func(m *platform.Mock) *platform.Mock {
				return m.WithServiceEnv("svc-web", []platform.ServiceEnvVar{{ID: "u-sign", Key: "SIGNING", Content: "s"}})
			},
			wantReaders: map[string][]string{"SIGNING": nil},
			wantNext:    []string{"web has it only by its own name"},
			rejectNext:  "needs no line",
		},
		{
			name:        "skipRestart reports readers and restarts nothing",
			args:        map[string]any{"action": "set", "project": true, "variables": []any{"FOO=new"}, "skipRestart": true},
			wantReaders: map[string][]string{"FOO": {"api", "zcp"}},
			wantSkipped: true,
			wantNext:    []string{"api"},
		},
		{
			name: "a service whose rows cannot be read is restarted in case it reads",
			args: map[string]any{"action": "set", "project": true, "variables": []any{"FOO=new"}},
			mock: func(m *platform.Mock) *platform.Mock {
				return m.WithError("GetAppVersionUserData", errors.New("vpn down"))
			},
			wantRestarted: []string{"api", "web", "worker"},
			wantReaders:   map[string][]string{"FOO": nil},
			wantWarn:      []string{"could not read", "api"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock := readersMock()
			if tt.mock != nil {
				mock = tt.mock(mock)
			}
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterEnv(srv, mock, "proj-1", "zcp")
			args := map[string]any{}
			maps.Copy(args, tt.args)
			result := callTool(t, srv, "zerops_env", args)
			text := getTextContent(t, result)
			if result.IsError {
				t.Fatalf("unexpected IsError: %s", text)
			}
			var got envChangeWire
			if err := json.Unmarshal([]byte(text), &got); err != nil {
				t.Fatalf("parse result: %v", err)
			}
			slices.Sort(got.RestartedServices)
			if !slices.Equal(got.RestartedServices, tt.wantRestarted) {
				t.Errorf("restarted = %v, want %v (%s)", got.RestartedServices, tt.wantRestarted, text)
			}
			for key, want := range tt.wantReaders {
				readers, ok := got.Readers[key]
				if !ok {
					t.Errorf("readers lack %s: %s", key, text)
				}
				if !slices.Equal(readers, want) {
					t.Errorf("readers[%s] = %v, want %v", key, readers, want)
				}
			}
			if tt.rejectNext != "" && strings.Contains(got.NextActions, tt.rejectNext) {
				t.Errorf("nextActions says %q: %s", tt.rejectNext, got.NextActions)
			}
			for _, want := range tt.wantNext {
				if !strings.Contains(got.NextActions, want) {
					t.Errorf("nextActions miss %q: %s", want, got.NextActions)
				}
			}
			warns := strings.Join(got.RestartWarnings, "\n")
			for _, want := range tt.wantWarn {
				if !strings.Contains(warns, want) {
					t.Errorf("restartWarnings miss %q: %v", want, got.RestartWarnings)
				}
			}
			if got.RestartSkipped != tt.wantSkipped {
				t.Errorf("restartSkipped = %v, want %v", got.RestartSkipped, tt.wantSkipped)
			}
		})
	}
}

// TestEnvChange_Pool_NeverRestarted_LeasesReadIt — a Swarm pool's service env
// reaches its containers' ssh sessions as it is (docs/spec-workflows.md §8 DP),
// which is where a lease clones and pushes with GIT_TOKEN: a set on a pool
// never restarts it (that would restart containers others hold), and its
// nextActions say the leases read it, never "reference it and deploy".
func TestEnvChange_Pool_NeverRestarted_LeasesReadIt(t *testing.T) {
	t.Parallel()
	for _, readsIt := range []bool{false, true} {
		mock := platform.NewMock().
			WithProject(&platform.Project{ID: "proj-1", Name: "p", Status: "ACTIVE"}).
			WithServices([]platform.ServiceStack{{ID: "svc-pool", Name: "devpool", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1", ServiceStackTypeCategoryName: "USER"},
				ActiveAppVersion:     &platform.ActiveAppVersionDigest{ID: "av-pool"}}}).
			WithProcess(&platform.Process{ID: "proc-envset-svc-pool", Status: platform.ProcessStatusFinished}).
			WithProcess(&platform.Process{ID: "proc-restart-svc-pool", Status: platform.ProcessStatusFinished})
		if readsIt {
			mock = mock.WithAppVersionUserData("av-pool", []platform.ServiceEnvVar{{Key: "TOKEN_FOR_APP", Content: "${GIT_TOKEN}"}})
		}
		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
		RegisterEnv(srv, mock, "proj-1", "zcp")
		result := callTool(t, srv, "zerops_env", map[string]any{"action": "set", "serviceHostname": "devpool", "variables": []any{"GIT_TOKEN=secret-value"}, "sensitive": true})
		text := getTextContent(t, result)
		if result.IsError {
			t.Fatalf("reads %v: set failed: %s", readsIt, text)
		}
		var resp envChangeWire
		if err := json.Unmarshal([]byte(text), &resp); err != nil {
			t.Fatalf("parse: %v\n%s", err, text)
		}
		if len(resp.RestartedServices) != 0 || mock.CallCounts["RestartService"] != 0 {
			t.Errorf("reads %v: a pool was restarted: %v", readsIt, resp.RestartedServices)
		}
		if !strings.Contains(resp.NextActions, "lease") || strings.Contains(resp.NextActions, "then deploy") {
			t.Errorf("reads %v: nextActions %q should say the pool's leases read it, not ask for a deploy", readsIt, resp.NextActions)
		}
		if strings.Contains(text, "secret-value") {
			t.Errorf("reads %v: the value is echoed: %s", readsIt, text)
		}
	}
}

// boxEnvMock is a project of one runtime and a Zerops Box: api reads the
// Shared FOO and the Box's workspace API key as `${box_ZBOX_WORKSPACE_API_KEY}`.
func boxEnvMock() *platform.Mock {
	return platform.NewMock().
		WithProject(&platform.Project{ID: "proj-1", Name: "p", Status: "ACTIVE"}).
		WithServices([]platform.ServiceStack{
			{ID: "svc-api", Name: "api", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"},
				ActiveAppVersion:     &platform.ActiveAppVersionDigest{ID: "av-api"}},
			{ID: "svc-box", Name: "box", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "ubuntu/zbox@1", ServiceStackTypeCategoryName: "STANDARD"}},
		}).
		WithServiceEnv("svc-box", []platform.ServiceEnvVar{{ID: "u-key", Key: "ZBOX_WORKSPACE_API_KEY", Content: "old-key", Sensitive: true}}).
		WithAppVersionUserData("av-api", []platform.ServiceEnvVar{
			{Key: "FOO_URL", Content: "https://${FOO}/x"},
			{Key: "BOX_API_KEY", Content: "${box_ZBOX_WORKSPACE_API_KEY}"},
		}).
		WithProjectEnv([]platform.ProjectEnvVar{{ID: "pe-foo", Key: "FOO", Content: "old"}}).
		WithProcess(&platform.Process{ID: "proc-projenvset", Status: platform.ProcessStatusFinished}).
		WithProcess(&platform.Process{ID: "proc-envset-svc-box", Status: platform.ProcessStatusFinished}).
		WithProcess(&platform.Process{ID: "proc-restart-svc-api", Status: platform.ProcessStatusFinished}).
		WithProcess(&platform.Process{ID: "proc-restart-svc-box", Status: platform.ProcessStatusFinished})
}

// TestEnvChange_Box_NeverRestarted — a Zerops Box is one VM whose restart
// parks every running sandbox
// (zerops-docs zbox/workspace-service.mdx, Service lifecycle). Its ordinary
// variables apply at once, and ZBOX_WORKSPACE_API_KEY applies on a reload,
// which keeps the sandboxes (spec-workflows.md §8 PS-8). So no env change
// restarts a Box — not as a reader, not when the project's env or the Box's
// rows cannot be read — and a change to its own variables says what applies
// it, never "reference it and deploy".
func TestEnvChange_Box_NeverRestarted(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		args          map[string]any
		mock          func(*platform.Mock) *platform.Mock
		wantRestarted []string
		wantNext      []string
		wantSkipped   bool
	}{
		{
			name:     "an ordinary Box variable applies at once, with no restart",
			args:     map[string]any{"action": "set", "serviceHostname": "box", "variables": []any{"STRIPE_KEY=sk-secret-value"}},
			wantNext: []string{"STRIPE_KEY", "box", "at once", "no restart"},
		},
		{
			name:          "the API key applies on the Box's reload, its readers restart",
			args:          map[string]any{"action": "set", "serviceHostname": "box", "variables": []any{"ZBOX_WORKSPACE_API_KEY=new-key-secret-value"}},
			wantRestarted: []string{"api"},
			wantNext:      []string{`zerops_manage action=reload serviceHostname="box"`, "keeps", "old key"},
		},
		{
			name:        "skipRestart on the API key still names the reload",
			args:        map[string]any{"action": "set", "serviceHostname": "box", "variables": []any{"ZBOX_WORKSPACE_API_KEY=new-key-secret-value"}, "skipRestart": true},
			wantSkipped: true,
			wantNext:    []string{`zerops_manage action=reload serviceHostname="box"`},
		},
		{
			name: "the project's env cannot be read — the fallback restarts no Box",
			args: map[string]any{"action": "set", "serviceHostname": "box", "variables": []any{"STRIPE_KEY=sk-secret-value"}},
			mock: func(m *platform.Mock) *platform.Mock {
				return m.WithError("GetProjectEnv", errors.New("vpn down"))
			},
			wantNext: []string{"STRIPE_KEY", "at once"},
		},
		{
			name: "a Box whose rows cannot be read is not restarted in case it reads",
			args: map[string]any{"action": "set", "project": true, "variables": []any{"FOO=new"}},
			mock: func(m *platform.Mock) *platform.Mock {
				return m.WithError("GetServiceEnv", errors.New("vpn down"))
			},
			wantRestarted: []string{"api"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock := boxEnvMock()
			if tt.mock != nil {
				mock = tt.mock(mock)
			}
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterEnv(srv, mock, "proj-1", "zcp")
			result := callTool(t, srv, "zerops_env", tt.args)
			text := getTextContent(t, result)
			if result.IsError {
				t.Fatalf("unexpected IsError: %s", text)
			}
			var got envChangeWire
			if err := json.Unmarshal([]byte(text), &got); err != nil {
				t.Fatalf("parse result: %v", err)
			}
			slices.Sort(got.RestartedServices)
			if !slices.Equal(got.RestartedServices, tt.wantRestarted) {
				t.Errorf("restarted = %v, want %v (%s)", got.RestartedServices, tt.wantRestarted, text)
			}
			if slices.Contains(got.RestartedServices, "box") {
				t.Errorf("a Box was restarted for an env change: %s", text)
			}
			for _, want := range tt.wantNext {
				if !strings.Contains(got.NextActions, want) {
					t.Errorf("nextActions miss %q: %s", want, got.NextActions)
				}
			}
			for _, bad := range []string{"then deploy", "run.envVariables"} {
				if tt.args["serviceHostname"] == "box" && strings.Contains(got.NextActions, bad) {
					t.Errorf("nextActions %q asks a Box for %q — it has no zerops.yml", got.NextActions, bad)
				}
			}
			if got.RestartSkipped != tt.wantSkipped {
				t.Errorf("restartSkipped = %v, want %v", got.RestartSkipped, tt.wantSkipped)
			}
			for _, secret := range []string{"sk-secret-value", "new-key-secret-value"} {
				if strings.Contains(text, secret) {
					t.Errorf("the value %q is echoed: %s", secret, text)
				}
			}
		})
	}
}
