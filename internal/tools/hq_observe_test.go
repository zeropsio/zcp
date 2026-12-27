package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/runtime"
)

// witness: internal/tools/hq_observe.go | case refused.Reason == hq.ReasonNoTargetAccess: → case false:
// witness: internal/hq/observation.go | && reason != ReasonNoCredential { → {
// witness: internal/tools/hq_observe.go | case refused.Reason == hq.ReasonUnauthorized: → case false:
// witness: internal/hq/observation.go | %w", ErrObserveCredentialRefused) → %w", ErrNoObserveCredential)
// witness: internal/tools/hq_observe.go | in.ProjectID = env.ProjectID → in.ProjectID = env.Name[:0]
func TestObserve_UnderTheKey_ReadsAndFailures(t *testing.T) {
	// non-parallel: the Mate's identity is the process environment.
	ctx := context.Background()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	RegisterObserve(srv, nil, "P_MATE", t.TempDir(), runtime.Info{InContainer: true, MateEnabled: true})
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	listed, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil || len(listed.Tools) != 1 {
		t.Fatalf("list observe tool: result=%+v err=%v", listed, err)
	}
	tool := listed.Tools[0]
	wantDescription := "Read stage/production status, processes, versions and complete native logs through HQ with automatic ZCP profile authorization and current target permissions. For failed builds, follow process.versionId to build_logs for build/preparation; active runtime is separate. Log from/till accept record IDs or ISO timestamps. environments includes known changes; absent/changesAsLastRead means unknown, so refresh before merge advice. Errors distinguish input, unavailability and refusal."
	if tool == nil || tool.Description != wantDescription {
		t.Fatalf("observe tool = %+v, want description %q", tool, wantDescription)
	}
	schemaJSON, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(schemaJSON, &schema); err != nil {
		t.Fatal(err)
	}
	if len(schema.Properties) != 9 {
		t.Fatalf("observe schema has unexpected authority/transport inputs: %s", schemaJSON)
	}
	for _, name := range []string{"action", "projectId", "serviceId", "processId", "versionId", "limit", "from", "till", "values"} {
		if _, ok := schema.Properties[name]; !ok {
			t.Fatalf("missing fixed input %s", name)
		}
	}
	for _, name := range []string{"from", "till"} {
		property, ok := schema.Properties[name].(map[string]any)
		if !ok || property["type"] != "string" {
			t.Fatalf("native log boundary %s must be a string input", name)
		}
	}
	for _, tt := range []struct {
		name, action, project, service, path, body string
		status                                     int
		// want is the failure's words.
		want string
	}{
		{"environments", "environments", "", "", "/api/mate/observe", `{"appId":"a1","environments":[{"projectId":"P_STAGE","name":"stage","tier":"stage"}]}`, 200, ""},
		{"status", "status", "P_STAGE", "", "/api/mate/observe", `{"environment":{"projectId":"P_STAGE","name":"stage","tier":"stage"},"services":[{"id":"S1","name":"web","status":"ACTIVE","activeVersion":{"id":"V1","activatedAt":null}}]}`, 200, ""},
		{"logs", "logs", "P_STAGE", "S1", "/api/mate/observe", `{"projectId":"P_STAGE","serviceId":"S1","entries":[{"timestamp":"now","severity":"info","message":"serving"}]}`, 200, ""},
		{"forbidden", "status", "P_STAGE", "", "/api/mate/observe", `{"code":"observation_refused","reason":"forbidden"}`, 403,
			"HQ refused this: forbidden."},
		{"unavailable", "status", "P_STAGE", "", "/api/mate/observe", `{"code":"zerops_unavailable"}`, 503,
			"HQ could not read Zerops right now; try again later — nothing to fix on your side."},
		{"a reader without access to the environment is told to ask an Admin for read access", "logs", "P_STAGE", "S1", "/api/mate/observe", `{"code":"observation_refused","reason":"no_target_access"}`, 403,
			"HQ refused this: this Mate reads Stage and Production with its owner's access, and its owner has none to this environment. An Owner or Admin of the organization gives them read access; the owner asks for it in Mate, on this environment in the project's places. Tell the person; calling again before that answers the same."},
		{"an environment HQ holds no deploy key for is a person's to set up, not an outage", "status", "P_STAGE", "", "/api/mate/observe", `{"code":"zerops_unavailable","reason":"no_credential"}`, 503,
			"HQ holds no deploy key for this environment, so it reads nothing there. Only a person fixes it: someone with at least Basic user access to that environment's Zerops project, or an Owner or Admin of the organization, gives HQ a key in Mate, on this environment in the project. Tell the person; calling again before that answers the same."},
		{"a deploy key Zerops refuses is a person's to key again", "status", "P_STAGE", "", "/api/mate/observe", `{"code":"zerops_refused","reason":"unauthorized"}`, 403,
			"Zerops refused the deploy key HQ holds for this environment, so HQ reads nothing there. Only a person fixes it: someone with at least Basic user access to that environment's Zerops project, or an Owner or Admin of the organization, renews the key in Mate, on this environment in the project. Tell the person; calling again before that answers the same."},
		{"a credential HQ no longer accepts is tried once more, then the person authorizes again", "status", "P_STAGE", "", "/api/mate/observe", `{"code":"observation_refused"}`, 401,
			"HQ did not accept this Mate's access to Stage and Production; it may have been renewing it, so call once more. If HQ refuses again, only a person fixes it: its owner opens this Mate in the Mate app, which gives it their access; if this Mate still cannot read them, someone who works on it allows it on the Mate's page. Nothing restarts."},
		{"an environment HQ does not know is named as HQ's refusal", "logs", "P_GONE", "S1", "/api/mate/observe", `{"code":"observation_refused","reason":"forbidden"}`, 403,
			"HQ refused this: forbidden."},
		{"a standby HQ asks the agent to try again later with nothing to fix", "environments", "", "", "/api/mate/observe", `{"code":"unavailable"}`, 503,
			"HQ is not serving right now; try again later — nothing to fix on your side."},
		{"an HQ that drops the call asks the agent to try again later with nothing to fix", "status", "P_STAGE", "", "/api/mate/observe", "", 0,
			"HQ is not serving right now; try again later — nothing to fix on your side."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var reads atomic.Int32
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if observeAnswersState(w, r) {
					return
				}
				reads.Add(1)
				if r.Method != http.MethodPost || r.URL.String() != tt.path || r.Header.Get("Authorization") != "Observe "+observeTestToken {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				if tt.status == 0 {
					conn, _, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					_ = conn.Close()
					return
				}
				w.WriteHeader(tt.status)
				if _, err := w.Write([]byte(observeTestWire(t, tt.action, tt.body, tt.status))); err != nil {
					t.Error(err)
				}
			}))
			defer fake.Close()
			hqtest.Link(t, fake.URL, "P_MATE", "good")
			observeTestProfile(t)
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			RegisterObserve(srv, fake.Client(), "P_MATE", t.TempDir(), runtime.Info{InContainer: true, MateEnabled: true})
			result := callTool(t, srv, "zerops_observe", map[string]any{"action": tt.action, "projectId": tt.project, "serviceId": tt.service, "limit": 2})
			if reads.Load() != 1 {
				t.Fatalf("reads = %d, want one attempt", reads.Load())
			}
			if result.StructuredContent != nil {
				t.Fatal("typed content must stay nil")
			}
			text := result.Content[0].(*mcp.TextContent).Text
			if strings.Contains(text, "good") {
				t.Fatal("key leaked")
			}
			if tt.status == 200 {
				if result.IsError || !json.Valid([]byte(text)) {
					t.Fatalf("success: %+v", result)
				}
			} else if !result.IsError || refusalText(result) != tt.want {
				t.Fatalf("failure = %q (error %v), want %q", text, result.IsError, tt.want)
			}
		})
	}
	observeReadsWithoutProjectID(t)
}

func TestObserve_InvalidInputOrNoKey_NoRequest(t *testing.T) {
	// non-parallel: the Mate's identity is the process environment.
	hqtest.Link(t, "", "", "")
	for _, args := range []map[string]any{
		{"action": "status"}, {"action": "logs", "projectId": "P"}, {"action": "delete", "projectId": "P"},
		{"action": "logs", "projectId": "P", "serviceId": "S", "limit": 101}, {"action": "status", "projectId": "../P"},
		{"action": "environments"},
	} {
		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		RegisterObserve(srv, nil, "P_MATE", t.TempDir(), runtime.Info{InContainer: true, MateEnabled: true})
		result := callTool(t, srv, "zerops_observe", args)
		if !result.IsError {
			t.Errorf("input %v should fail visibly", args)
		}
	}
}

func TestObserve_InputError_AsksToFixAndCallAgain(t *testing.T) {
	t.Parallel()
	t.Run("a mistyped action asks the agent to fix it and call zerops_observe again", func(t *testing.T) {
		t.Parallel()
		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		RegisterObserve(srv, nil, "P_MATE", t.TempDir(), runtime.Info{InContainer: true, MateEnabled: true})
		result := callTool(t, srv, "zerops_observe", map[string]any{"action": "delete", "projectId": "P"})
		want := "Unknown observation action; fix it and call zerops_observe again."
		if text := refusalText(result); !result.IsError || text != want {
			t.Fatalf("failure = %q (error %v), want %q", text, result.IsError, want)
		}
	})
}

// HQ answers a running version as Zerops reads it, `{id, activatedAt}` with
// no name; the agent receives exactly that, the timestamp kept or null.
func TestObserve_StatusActiveVersion_PassesIDAndActivationThrough(t *testing.T) {
	// non-parallel: the Mate's identity is the process environment.
	for _, tt := range []struct {
		name, version string
	}{
		{"an activated version keeps its activation time", `{"id":"V1","activatedAt":"2026-10-16T08:43:10.000Z"}`},
		{"a version not yet activated keeps a null activation time", `{"id":"V1","activatedAt":null}`},
		{"a service without a running version stays null", `null`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			legacyBody := `{"environment":{"projectId":"P_STAGE","name":"stage","tier":"stage"},"services":[{"id":"S1","name":"web","status":"ACTIVE","activeVersion":` + tt.version + `}]}`
			body := observeTestWire(t, "status", legacyBody, 200)
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if _, err := w.Write([]byte(body)); err != nil {
					t.Error(err)
				}
			}))
			defer fake.Close()
			hqtest.Link(t, fake.URL, "P_MATE", "good")
			observeTestProfile(t)
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			RegisterObserve(srv, fake.Client(), "P_MATE", t.TempDir(), runtime.Info{InContainer: true, MateEnabled: true})
			result := callTool(t, srv, "zerops_observe", map[string]any{"action": "status", "projectId": "P_STAGE"})
			if text := result.Content[0].(*mcp.TextContent).Text; result.IsError || text != body {
				t.Fatalf("status = %q (error %v), want %q", text, result.IsError, body)
			}
		})
	}
}

// A project integration key does not prove personal observe authorization,
// and a damaged or unreadable credential names the press that writes it again.
// witness: internal/tools/hq_observe.go | damaged || unreadable { → (damaged || unreadable) && false {
func TestObserve_MissingCredential_ProjectKeyCannotAuthorize(t *testing.T) {
	// non-parallel: isolates the fixed profile path and project environment.
	for _, tc := range []struct {
		name, code, press string
		credential        func(t *testing.T, path string)
	}{
		{name: "A Mate with no credential says whose access it needs and who gives it", code: "observe_authorization_required", press: "its owner opens this Mate in the Mate app"},
		{name: "A damaged credential asks a person to restart the Mate, which HQ answers with a fresh copy", code: "observe_authorization_invalid", press: "someone who works on this Mate restarts it in Mate", credential: func(t *testing.T, path string) {
			t.Helper()
			hqtest.GitCredential(t, path, "corrupt")
		}},
		{name: "An unreadable credential asks a person to restart the Mate, which HQ answers with a fresh copy", code: "observe_authorization_unreadable", press: "someone who works on this Mate restarts it in Mate", credential: func(t *testing.T, path string) {
			t.Helper()
			if os.Geteuid() == 0 {
				t.Skip("root reads a file whatever its mode")
			}
			hqtest.GitCredential(t, path, observeTestToken)
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			if tc.credential != nil {
				tc.credential(t, hq.ObserveCredentialPath())
			}
			var reads atomic.Int32
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads.Add(1)
				writeHQJSON(w, http.StatusOK, map[string]any{"appId": "a1", "environments": []any{}})
			}))
			defer fake.Close()
			hqtest.Link(t, fake.URL, "P_MATE", "good")
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			RegisterObserve(srv, fake.Client(), "P_MATE", t.TempDir(), runtime.Info{InContainer: true, MateEnabled: true})
			result := callTool(t, srv, "zerops_observe", map[string]any{"action": "environments"})
			if !result.IsError || reads.Load() != 0 {
				t.Fatalf("a credential it cannot use must fail closed before HTTP; error=%v requests=%d", result.IsError, reads.Load())
			}
			if text := result.Content[0].(*mcp.TextContent).Text; !strings.Contains(text, tc.code) || !strings.Contains(text, tc.press) || strings.Contains(text, "good") || strings.Contains(text, "corrupt") {
				t.Fatalf("want %s naming %s without exposing a key: %q", tc.code, tc.press, text)
			}
		})
	}
}

const observeTestToken = "zobs.org.AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

func observeTestProfile(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	hqtest.GitCredential(t, hq.ObserveCredentialPath(), observeTestToken)
}

// Original fact fixtures retain their scenario values inside the new HQ envelope.
func observeTestWire(t *testing.T, action, body string, status int) string {
	t.Helper()
	if status != http.StatusOK {
		return body
	}
	var facts map[string]any
	if err := json.Unmarshal([]byte(body), &facts); err != nil {
		t.Fatal(err)
	}
	facts["action"] = action
	if _, ok := facts["appId"]; !ok {
		facts["appId"] = "a1"
	}
	if environment, ok := facts["environment"].(map[string]any); ok {
		facts["projectId"] = environment["projectId"]
		delete(facts, "environment")
	}
	if _, ok := facts["projectId"]; !ok {
		facts["projectId"] = nil
	}
	delete(facts, "serviceId")
	if environments, ok := facts["environments"].([]any); ok {
		for _, v := range environments {
			environment := v.(map[string]any)
			environment["kind"] = environment["tier"]
			delete(environment, "tier")
		}
	}
	truncated, _ := facts["truncated"].(bool)
	delete(facts, "truncated")
	facts["coverage"] = map[string]any{"source": "hq", "observedAt": "2026-10-29T12:00:00Z", "freshness": "fresh", "scope": "authorized current facts", "truncated": truncated}
	encoded, err := json.Marshal(facts)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// observeAnswersState answers the Mate's state read the environments action
// makes after its observation, kept apart from the observation requests.
func observeAnswersState(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet || r.URL.Path != "/api/mate/state" {
		return false
	}
	writeHQJSON(w, http.StatusOK, map[string]any{"mate": map[string]any{"rev": 1, "projectId": "P_MATE", "repos": []any{}, "changes": []any{}, "chief": nil}})
	return true
}

func TestObserve_AllActions_FixedInputsAndCredentialRotationReachMCP(t *testing.T) {
	// non-parallel: fixed profile HOME and project identity are process state.
	observeTestProfile(t)
	var expectedAuthorization string
	var expectedParent string
	var requests int
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if observeAnswersState(w, r) {
			return
		}
		requests++
		if r.Method != http.MethodPost || r.URL.Path != "/api/mate/observe" || r.Header.Get("Authorization") != expectedAuthorization || r.Header.Get("X-Api-Key") != expectedParent {
			t.Error("wrong observation route or authority")
		}
		var in map[string]any
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		action, _ := in["action"].(string)
		field := map[string]string{"environments": "environments", "status": "services", "variables": "variables", "deployments": "deployments", "processes": "processes", "process": "processes", "versions": "versions", "version": "versions", "logs": "entries", "build_logs": "entries"}[action]
		if field == "" {
			t.Error("unknown action reached HQ")
			return
		}
		if in["limit"] != float64(100) {
			t.Error("default limit was not normalized")
		}
		if _, ok := in["credential"]; ok {
			t.Error("credential entered input")
		}
		out := map[string]any{"action": action, "appId": "a1", "projectId": in["projectId"], "coverage": map[string]any{"source": "hq", "observedAt": "2026-10-29T12:00:00Z", "freshness": "fresh", "scope": "visible current facts", "truncated": false}, field: []any{}}
		if action == "process" {
			out[field] = []any{map[string]any{"id": "PR1", "status": "ACTIVE"}}
		}
		if action == "version" {
			out[field] = []any{map[string]any{"id": "V1", "status": "ACTIVE"}}
		}
		writeHQJSON(w, 200, out)
	}))
	defer fake.Close()
	hqtest.Link(t, fake.URL, "P_MATE", "")
	t.Setenv(hq.EnvKey, "native-project-key")
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	RegisterObserve(srv, fake.Client(), "P_MATE", t.TempDir(), runtime.Info{InContainer: true, MateEnabled: true})
	for _, action := range []string{"environments", "status", "variables", "deployments", "processes", "process", "versions", "version", "logs", "build_logs"} {
		// Replacing the profile file changes authority on the same registered tool.
		token := "zobs.org." + strings.Repeat("A", 43)
		if requests%2 == 1 {
			token = "zobs.org." + strings.Repeat("B", 42) + "A"
		}
		hqtest.GitCredential(t, hq.ObserveCredentialPath(), token)
		expectedAuthorization = "Observe " + token
		expectedParent = "native-parent-" + action
		t.Setenv(hq.EnvKey, expectedParent)
		args := map[string]any{"action": action}
		if action != "environments" && action != "deployments" {
			args["projectId"] = "P_STAGE"
		}
		if action == "logs" || action == "versions" {
			args["serviceId"] = "S1"
		}
		if action == "process" {
			args["processId"] = "PR1"
		}
		if action == "version" || action == "build_logs" {
			args["versionId"] = "V1"
		}
		result := callTool(t, srv, "zerops_observe", args)
		text := result.Content[0].(*mcp.TextContent).Text
		if result.IsError || result.StructuredContent != nil || strings.Contains(text, token) || strings.Contains(text, expectedParent) {
			t.Fatalf("%s did not deliver safe text facts: %s", action, text)
		}
		var got struct {
			Action string `json:"action"`
			AppID  string `json:"appId"`
		}
		if err := json.Unmarshal([]byte(text), &got); err != nil || got.Action != action || got.AppID != "a1" {
			t.Fatalf("%s facts changed: %s", action, text)
		}
	}
	if requests != 10 {
		t.Fatalf("requests=%d want exactly 10", requests)
	}
	t.Setenv(hq.EnvKey, "")
	result := callTool(t, srv, "zerops_observe", map[string]any{"action": "status", "projectId": "P_STAGE"})
	if !result.IsError || requests != 10 {
		t.Fatalf("removing the current parent must refuse without reusing a cached key: error=%v requests=%d", result.IsError, requests)
	}
}

func TestObserve_InvalidFixedSelectors_NoHTTPRequest(t *testing.T) {
	// non-parallel: profile path and project configuration are process state.
	observeTestProfile(t)
	var requests atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1) }))
	defer fake.Close()
	hqtest.Link(t, fake.URL, "P_MATE", "project-key")
	for _, args := range []map[string]any{
		{"action": "process", "projectId": "P"},
		{"action": "version", "projectId": "P"},
		{"action": "build_logs", "projectId": "P"},
		{"action": "versions", "projectId": "P"},
		{"action": "processes", "projectId": "P/Q"},
		{"action": "logs", "projectId": "P", "serviceId": "S", "limit": -1},
		{"action": "environments", "versionId": "../escape"},
		{"action": "status", "projectId": "P", "from": "record-id"},
		{"action": "processes", "projectId": "P", "till": "2026-10-29T12:00:00Z"},
		{"action": "logs", "projectId": "P", "serviceId": "S", "from": ""},
		{"action": "logs", "projectId": "P", "serviceId": "S", "till": ""},
		{"action": "logs", "projectId": "P", "serviceId": "S", "from": "line\nbreak"},
		{"action": "logs", "projectId": "P", "serviceId": "S", "till": "control\x7f"},
		{"action": "logs", "projectId": "P", "serviceId": "S", "from": "nonascii-é"},
		{"action": "build_logs", "projectId": "P", "versionId": "V", "till": strings.Repeat("r", 257)},
		{"action": "logs", "projectId": "P", "serviceId": "S", "from": nil},
		{"action": "logs", "projectId": "P", "serviceId": "S", "till": nil},
	} {
		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		RegisterObserve(srv, fake.Client(), "P_MATE", t.TempDir(), runtime.Info{InContainer: true, MateEnabled: true})
		if result := callTool(t, srv, "zerops_observe", args); !result.IsError {
			t.Errorf("invalid input accepted: %v", args)
		}
	}
	if requests.Load() != 0 {
		t.Fatalf("invalid selectors reached HTTP %d times", requests.Load())
	}
}

func TestObserve_AuthorizedLogs_PreserveHQCoverageAndOpaqueRecordsThroughMCP(t *testing.T) {
	// non-parallel: profile HOME and project identity are process state.
	observeTestProfile(t)
	for _, action := range []string{"logs", "build_logs"} {
		for _, scenario := range []string{"HQ log coverage", "opaque source record", "escaped opaque source record"} {
			t.Run(action+"/"+scenario, func(t *testing.T) {
				body := `{"action":"` + action + `","appId":"app","projectId":"target","coverage":{"source":"zerops_logger","observedAt":"2026-10-29T12:00:00Z","freshness":"fresh","scope":"authorized service","truncated":false},"entries":[]}`
				if scenario == "HQ log coverage" {
					body = strings.Replace(body, `"truncated":false`, `"truncated":false,"logWindow":{"rawCount":0,"rawLimit":100,"rawWindowFull":false,"nextPage":false}`, 1)
				} else {
					record := `{"id":"native-record-1","tag":"zbuilder/version","hostname":"web","content":"` + observeTestToken + strings.Repeat("x", 5000) + `","structuredData":{"vendor":{"nested":[false,null,42]}},"arbitrarySourceField":"unchanged"}`
					if scenario == "escaped opaque source record" {
						record = strings.Replace(record, "zobs.", `zobs\u002e`, 1)
					}
					body = strings.Replace(body, `"entries":[]`, `"entries":[`+record+`]`, 1)
				}
				fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(body))
				}))
				defer fake.Close()
				hqtest.Link(t, fake.URL, "P_MATE", "")
				t.Setenv(hq.EnvKey, "native-project-key")
				srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
				RegisterObserve(srv, fake.Client(), "P_MATE", t.TempDir(), runtime.Info{InContainer: true, MateEnabled: true})
				result := callTool(t, srv, "zerops_observe", map[string]any{"action": action, "projectId": "target", "serviceId": "service", "versionId": "version"})
				text := result.Content[0].(*mcp.TextContent).Text
				if result.IsError || result.StructuredContent != nil || text != body {
					t.Fatalf("authorized HQ log page must reach MCP unchanged: error=%v unchanged=%v", result.IsError, text == body)
				}
			})
		}
	}
}

func TestObserve_FailedAttempt_ExactVersionBuildLogsSeparateFromActiveRuntime(t *testing.T) {
	// non-parallel: profile HOME and project identity are process state.
	observeTestProfile(t)
	var requests int
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/api/mate/observe" || r.Header.Get("Authorization") != "Observe "+observeTestToken {
			t.Error("wrong flow route or authority")
		}
		var in map[string]any
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		if in["projectId"] != "target" {
			t.Error("flow left the target project")
		}
		action, _ := in["action"].(string)
		var body string
		switch action {
		case "status":
			body = `{"projectId":"target","services":[{"id":"service","status":"ACTIVE","activeVersion":{"id":"old-active-version"}}]}`
		case "processes":
			body = `{"projectId":"target","processes":[{"id":"failed-process","serviceId":"service","status":"FAILED","versionId":"failed-version"}]}`
		case "version":
			if in["versionId"] != "failed-version" {
				t.Error("version detail substituted active runtime for failed attempt")
			}
			body = `{"projectId":"target","versions":[{"id":"failed-version","status":"BUILD_FAILED"}]}`
		case "build_logs":
			if in["versionId"] != "failed-version" {
				t.Error("build log substituted active runtime for failed attempt")
			}
			body = `{"projectId":"target","entries":[{"id":"prepare-record","tag":"zbuilder@failed-version","hostname":"prepare-runtime","content":"failure in preparation","structuredData":{"native":true}}]}`
		default:
			t.Error("unexpected flow action")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(observeTestWire(t, action, body, http.StatusOK)))
	}))
	defer fake.Close()
	hqtest.Link(t, fake.URL, "P_MATE", "")
	t.Setenv(hq.EnvKey, "native-project-key")
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	RegisterObserve(srv, fake.Client(), "P_MATE", t.TempDir(), runtime.Info{InContainer: true, MateEnabled: true})
	read := func(action, versionID string) map[string]json.RawMessage {
		t.Helper()
		result := callTool(t, srv, "zerops_observe", map[string]any{"action": action, "projectId": "target", "versionId": versionID})
		if result.IsError || result.StructuredContent != nil {
			t.Fatal("failed-attempt navigation did not return text facts")
		}
		var facts map[string]json.RawMessage
		if err := json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &facts); err != nil {
			t.Fatal(err)
		}
		return facts
	}
	var services []struct {
		ActiveVersion struct {
			ID string `json:"id"`
		} `json:"activeVersion"`
	}
	if err := json.Unmarshal(read("status", "")["services"], &services); err != nil || len(services) != 1 || services[0].ActiveVersion.ID != "old-active-version" {
		t.Fatal("active runtime identity was lost")
	}
	var processes []struct {
		ID        string `json:"id"`
		Status    string `json:"status"`
		VersionID string `json:"versionId"`
	}
	if err := json.Unmarshal(read("processes", "")["processes"], &processes); err != nil || len(processes) != 1 || processes[0].VersionID != "failed-version" || processes[0].Status != "FAILED" {
		t.Fatal("failed process must retain its exact versionId")
	}
	var versions []struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(read("version", processes[0].VersionID)["versions"], &versions); err != nil || len(versions) != 1 || versions[0].ID != "failed-version" || versions[0].Status != "BUILD_FAILED" {
		t.Fatal("failed version detail must stay separate from active runtime")
	}
	var entries []struct {
		ID       string `json:"id"`
		Tag      string `json:"tag"`
		Hostname string `json:"hostname"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal(read("build_logs", versions[0].ID)["entries"], &entries); err != nil || len(entries) != 1 || entries[0].Tag != "zbuilder@failed-version" || entries[0].Content != "failure in preparation" || entries[0].Hostname != "prepare-runtime" {
		t.Fatal("exact failed attempt did not retain its preparation log record")
	}
	if requests != 4 {
		t.Fatalf("flow requests=%d, want 4", requests)
	}
}

func TestObserve_LogBounds_NativePaginationReachesMCP(t *testing.T) {
	// non-parallel: profile HOME and project identity are process state.
	observeTestProfile(t)
	for _, action := range []string{"logs", "build_logs"} {
		t.Run(action, func(t *testing.T) {
			var requests int
			var expectedTill = "2026-10-29T13:00:00Z"
			bodies := []string{
				`{"action":"` + action + `","appId":"app","projectId":"target","coverage":{"source":"zerops_logger","observedAt":"2026-10-29T12:00:00Z","freshness":"fresh","scope":"authorized source","truncated":true,"logWindow":{"rawCount":1,"rawLimit":1,"rawWindowFull":true,"nextPage":true}},"entries":[{"id":"page-1","content":"first","sourceExtra":{"n":1}}]}`,
				`{"action":"` + action + `","appId":"app","projectId":"target","coverage":{"source":"zerops_logger","observedAt":"2026-10-29T12:00:00Z","freshness":"fresh","scope":"authorized source","truncated":false,"logWindow":{"rawCount":1,"rawLimit":1,"rawWindowFull":true,"nextPage":false}},"entries":[{"id":"page-2","content":"last","sourceExtra":{"n":2}}]}`,
			}
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var in map[string]any
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
					t.Error(err)
					return
				}
				if in["action"] != action || in["from"] != "2026-10-29T11:00:00Z" || in["till"] != expectedTill || in["limit"] != float64(1) || r.Header.Get("Authorization") != "Observe "+observeTestToken {
					t.Error("native page bounds or authorization were not forwarded exactly")
				}
				if requests >= len(bodies) {
					t.Error("unexpected page request")
					return
				}
				_, _ = w.Write([]byte(bodies[requests]))
				requests++
			}))
			defer fake.Close()
			hqtest.Link(t, fake.URL, "P_MATE", "")
			t.Setenv(hq.EnvKey, "native-project-key")
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			RegisterObserve(srv, fake.Client(), "P_MATE", t.TempDir(), runtime.Info{InContainer: true, MateEnabled: true})
			for page := range bodies {
				result := callTool(t, srv, "zerops_observe", map[string]any{"action": action, "projectId": "target", "serviceId": "service", "versionId": "version", "limit": 1, "from": "2026-10-29T11:00:00Z", "till": expectedTill})
				if result.IsError || result.StructuredContent != nil {
					t.Fatal("native log page failed to reach MCP as text")
				}
				text := result.Content[0].(*mcp.TextContent).Text
				if text != bodies[page] {
					t.Fatal("native records or boolean nextPage changed in MCP output")
				}
				var out struct {
					Entries []struct {
						ID string `json:"id"`
					} `json:"entries"`
				}
				if err := json.Unmarshal([]byte(text), &out); err != nil || len(out.Entries) != 1 {
					t.Fatal("page lost its native continuation record ID")
				}
				expectedTill = out.Entries[0].ID
			}
			if requests != 2 {
				t.Fatalf("page requests=%d, want 2", requests)
			}
		})
	}
}

func TestObserve_ReflectedToken_FailedResponsesDoNotReachMCP(t *testing.T) {
	// non-parallel: profile HOME and project identity are process state.
	observeTestProfile(t)
	for _, tt := range []struct {
		name, body string
		status     int
	}{
		{"reflected auth", `{"code":"` + observeTestToken + `","reason":"` + observeTestToken + `"}`, http.StatusUnauthorized},
		{"reflected parent", `{"code":"native-project-key","reason":"native-project-key"}`, http.StatusForbidden},
		{"reflected denial", `{"code":"forbidden","reason":"` + observeTestToken + `"}`, http.StatusForbidden},
		{"reflected unavailable", `{"code":"` + observeTestToken + `"}`, http.StatusServiceUnavailable},
		{"invalid success", `{"entries":[{"content":"` + observeTestToken + `"}]}`, http.StatusOK},
		{"oversized source record", `{"action":"logs","appId":"app","projectId":"target","coverage":{"source":"zerops_logger","observedAt":"2026-10-29T12:00:00Z","freshness":"fresh","scope":"authorized source","truncated":false},"entries":[{"content":"` + observeTestToken + strings.Repeat("x", hq.ObserveOutputLimit) + `"}]}`, http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer fake.Close()
			hqtest.Link(t, fake.URL, "P_MATE", "")
			t.Setenv(hq.EnvKey, "native-project-key")
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			RegisterObserve(srv, fake.Client(), "P_MATE", t.TempDir(), runtime.Info{InContainer: true, MateEnabled: true})
			result := callTool(t, srv, "zerops_observe", map[string]any{"action": "logs", "projectId": "target", "serviceId": "service"})
			text := result.Content[0].(*mcp.TextContent).Text
			if !result.IsError || result.StructuredContent != nil || strings.Contains(text, observeTestToken) || strings.Contains(text, "native-project-key") || strings.Contains(text, `"content"`) {
				t.Fatal("failed or invalid HQ response must expose no source body or reflected token")
			}
		})
	}
}

func TestObserve_OutputTooLarge_NarrowsSourceBoundsWithoutLeakingThroughMCP(t *testing.T) {
	// non-parallel: profile HOME and project identity are process state.
	observeTestProfile(t)
	for _, action := range []string{"logs", "build_logs"} {
		t.Run(action, func(t *testing.T) {
			var reads atomic.Int32
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads.Add(1)
				var in map[string]any
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
					t.Error(err)
				}
				if in["action"] != action || in["limit"] != float64(2) || in["from"] != "2026-10-29T11:00:00Z" || in["till"] != "native-last-record" {
					t.Error("resource refusal must follow the requested source bounds")
				}
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_, _ = w.Write([]byte(`{"code":"observation_output_too_large","reason":"` + observeTestToken + `","content":"private source content"}`))
			}))
			defer fake.Close()
			hqtest.Link(t, fake.URL, "P_MATE", "")
			t.Setenv(hq.EnvKey, "native-project-key")
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			RegisterObserve(srv, fake.Client(), "P_MATE", t.TempDir(), runtime.Info{InContainer: true, MateEnabled: true})
			result := callTool(t, srv, "zerops_observe", map[string]any{"action": action, "projectId": "target", "serviceId": "service", "versionId": "failed-version", "limit": 2, "from": "2026-10-29T11:00:00Z", "till": "native-last-record"})
			text := result.Content[0].(*mcp.TextContent).Text
			want := "HQ refused the observation: its output is too large; reduce limit or narrow from/till and try zerops_observe again. A single record over the output limit cannot be returned."
			if !result.IsError || result.StructuredContent != nil || reads.Load() != 1 || refusalText(result) != want {
				t.Fatalf("resource refusal must explain bounded recovery through MCP: error=%v reads=%d text=%q", result.IsError, reads.Load(), text)
			}
			if strings.Contains(text, observeTestToken) || strings.Contains(text, "private source content") {
				t.Fatal("resource refusal exposed failed response content or authorization")
			}
		})
	}
}

func TestObserve_MissingParent_ChildCannotAuthorize(t *testing.T) {
	// non-parallel: the fixed credential and current parent follow HOME and environment.
	observeTestProfile(t)
	var calls atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer fake.Close()
	hqtest.Link(t, fake.URL, "P_MATE", "")
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	RegisterObserve(srv, fake.Client(), "P_MATE", t.TempDir(), runtime.Info{InContainer: true, MateEnabled: true})
	result := callTool(t, srv, "zerops_observe", map[string]any{"action": "status", "projectId": "target"})
	text := result.Content[0].(*mcp.TextContent).Text
	if !result.IsError || calls.Load() != 0 || !strings.Contains(text, "ZCP_API_KEY") || strings.Contains(text, observeTestToken) {
		t.Fatalf("child alone must fail safely before HTTP: error=%v calls=%d", result.IsError, calls.Load())
	}
}

// observeReadsWithoutProjectID: a platform read without a projectId reads the
// application's only environment or names each.
func observeReadsWithoutProjectID(t *testing.T) {
	t.Helper()
	for _, tt := range []struct {
		name, envs string
		asked      []string
		refusal    []string
	}{
		{name: "status without a projectId reads the application's only stage",
			envs:  `{"environments":[{"projectId":"P_STAGE","name":"stage","tier":"stage"}],"siblingMates":[]}`,
			asked: []string{"environments", "status P_STAGE"}},
		{name: "status without a projectId names each of two environments by id and name",
			envs:    `{"environments":[{"projectId":"P_STAGE","name":"stage","tier":"stage"},{"projectId":"P_PROD","name":"production","tier":"production"}],"siblingMates":[]}`,
			asked:   []string{"environments"},
			refusal: []string{"needs a projectId", `stage "stage" (projectId P_STAGE)`, `production "production" (projectId P_PROD)`}},
		{name: "status without a projectId names two stages HQ named alike by their own names",
			envs:    `{"environments":[{"projectId":"P_QA","name":"qa-stage","tier":"stage"},{"projectId":"P_DEMO","name":"demo-stage","tier":"stage"}],"siblingMates":[]}`,
			asked:   []string{"environments"},
			refusal: []string{`stage "qa-stage" (projectId P_QA)`, `stage "demo-stage" (projectId P_DEMO)`}},
		{name: "status without a projectId says the application has no stage or production",
			envs:    `{"environments":[],"siblingMates":[]}`,
			asked:   []string{"environments"},
			refusal: []string{"no stage or production listed"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake, asked := appObserveHQ(t, tt.envs)
			hqtest.Link(t, fake.URL, "P_MATE", "good")
			observeTestProfile(t)
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			RegisterObserve(srv, fake.Client(), "P_MATE", t.TempDir(), runtime.Info{InContainer: true, MateEnabled: true})
			result := callTool(t, srv, "zerops_observe", map[string]any{"action": "status"})
			text := result.Content[0].(*mcp.TextContent).Text
			if result.IsError {
				text = refusalText(result)
			}
			if result.IsError != (len(tt.refusal) > 0) {
				t.Fatalf("answer %q (error %v)", text, result.IsError)
			}
			for _, want := range tt.refusal {
				if !strings.Contains(text, want) {
					t.Errorf("refusal %q lacks %q", text, want)
				}
			}
			if got := asked(); !slices.Equal(got, tt.asked) {
				t.Errorf("asked HQ %v, want %v", got, tt.asked)
			}
		})
	}
}
