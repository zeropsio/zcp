// Tests for: plans/analysis/ops.md § import
package ops

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/platform"
)

// importMock returns a mock with a standard successful import result.
func importMock() *platform.Mock {
	return platform.NewMock().
		WithImportResult(&platform.ImportResult{
			ProjectID:   "proj-1",
			ProjectName: "myproject",
			ServiceStacks: []platform.ImportedServiceStack{
				{
					ID:   "svc-1",
					Name: "api",
					Processes: []platform.Process{
						{
							ID:         "proc-1",
							ActionName: "serviceStackImport",
							Status:     "PENDING",
						},
					},
				},
			},
		})
}

func TestImport_Success(t *testing.T) {
	t.Parallel()
	content := `services:
  - hostname: api
    type: nodejs@22
    mode: NON_HA
`
	mock := importMock()

	result, err := Import(context.Background(), mock, "proj-1", content, "", false, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.ProjectID != "proj-1" {
		t.Errorf("expected projectId=proj-1, got %s", result.ProjectID)
	}
	if result.ProjectName != "myproject" {
		t.Errorf("expected projectName=myproject, got %s", result.ProjectName)
	}
	if len(result.Processes) != 1 {
		t.Fatalf("expected 1 process, got %d", len(result.Processes))
	}
	p := result.Processes[0]
	if p.ProcessID != "proc-1" {
		t.Errorf("expected processId=proc-1, got %s", p.ProcessID)
	}
	if p.Service != "api" {
		t.Errorf("expected service=api, got %s", p.Service)
	}
	if p.ServiceID != "svc-1" {
		t.Errorf("expected serviceId=svc-1, got %s", p.ServiceID)
	}
	if len(result.Warnings) != 0 {
		t.Errorf("expected no warnings, got %v", result.Warnings)
	}
}

// Recipe import templates carry a top-level `project:` block (used by the
// create-new-project flow). When an agent copies that template into
// zerops_import within an existing project, the preflight rejects with
// IMPORT_HAS_PROJECT. The recovery hint must explicitly name the env-var
// fallback path because most occurrences of `project:` carry envVariables
// the agent needs to preserve — surfaced by Tier-2 eval
// `bootstrap-user-forces-classic` (2026-04-30): agent stripped the block
// but then asked what to do with the project-level envVariables.
func TestImport_RejectsProjectBlockWithDirectiveHint(t *testing.T) {
	t.Parallel()
	content := `project:
  name: myproject
  envVariables:
    APP_KEY: <@generateRandomString(<32>)>
services:
  - hostname: api
    type: nodejs@22
    mode: NON_HA
`
	mock := platform.NewMock()
	_, err := Import(context.Background(), mock, "proj-1", content, "", false, "")
	if err == nil {
		t.Fatal("expected IMPORT_HAS_PROJECT rejection")
	}
	pe, ok := err.(*platform.PlatformError)
	if !ok {
		t.Fatalf("expected *PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrImportHasProject {
		t.Errorf("expected code %s, got %s", platform.ErrImportHasProject, pe.Code)
	}
	for _, want := range []string{
		"zerops_env",      // names the recovery tool
		`scope="project"`, // names the right scope (raw string — actual hint is unescaped)
		"preprocessor",    // explains directives are passed literally
	} {
		if !strings.Contains(pe.Suggestion, want) {
			t.Errorf("suggestion missing %q; got %q", want, pe.Suggestion)
		}
	}
}

// TestImport_ProjectEnvVariablesOnly_AppliedInline verifies the whitelist
// behavior: project.envVariables in import YAML is applied via the
// project-env channel (EnvSet) before service creation, eliminating the
// historical 2-step "set project envs, then import services" workflow.
// See plans/multi-runtime-audit-followup.md §5 Fix B1.
// TestImport_ProjectEnvVariables_ExpressionsShareOneStore: project
// envVariables go through zerops_env set's path, in key order, so a variable
// one sets reaches the next, and a key pair's other half is there.
func TestImport_ProjectEnvVariables_ExpressionsShareOneStore(t *testing.T) {
	t.Parallel()
	mock := importMock()
	content := `project:
  envVariables:
    A_JWT_PUB: <@generateRSA2048Key(<jwt>)>
    B_JWT_PRIV: <@getVar(jwtPrivate)>
    C_TOKEN: <@generateRandomStringVar(<tok>, <24>)>
    D_TOKEN_UPPER: <@getVar(tok)|upper>
    E_PLAIN: Xy<9z
services:
  - hostname: api
    type: nodejs@22
    mode: NON_HA
`
	if _, err := Import(context.Background(), mock, "proj-1", content, "", false, ""); err != nil {
		t.Fatalf("Import: %v", err)
	}
	got := map[string]string{}
	for _, c := range mock.CapturedProjectEnvCreations {
		got[c.Key] = c.Content
	}
	if !strings.Contains(got["A_JWT_PUB"], "PUBLIC KEY") || !strings.Contains(got["B_JWT_PRIV"], "PRIVATE KEY") {
		t.Errorf("want both halves of the key pair, got %q / %q", got["A_JWT_PUB"], got["B_JWT_PRIV"])
	}
	if got["D_TOKEN_UPPER"] != strings.ToUpper(got["C_TOKEN"]) || len(got["C_TOKEN"]) != 24 {
		t.Errorf("D_TOKEN_UPPER = %q, want C_TOKEN %q in upper case", got["D_TOKEN_UPPER"], got["C_TOKEN"])
	}
	if got["E_PLAIN"] != "Xy<9z" {
		t.Errorf("E_PLAIN = %q, want Xy<9z", got["E_PLAIN"])
	}
}

func TestImport_ProjectEnvVariablesOnly_AppliedInline(t *testing.T) {
	t.Parallel()

	mock := importMock()

	content := `project:
  envVariables:
    APP_KEY: secret123
    DB_PASSWORD: hunter2
services:
  - hostname: api
    type: nodejs@22
    mode: NON_HA
`
	result, err := Import(context.Background(), mock, "proj-1", content, "", false, "")
	if err != nil {
		t.Fatalf("expected success, got error: %v", err)
	}

	wantKeys := []string{"APP_KEY", "DB_PASSWORD"}
	if !reflect.DeepEqual(result.ProjectEnvsSet, wantKeys) {
		t.Errorf("ProjectEnvsSet = %v, want %v", result.ProjectEnvsSet, wantKeys)
	}

	if len(mock.CapturedProjectEnvCreations) != 2 {
		t.Fatalf("expected 2 project env creations, got %d: %+v", len(mock.CapturedProjectEnvCreations), mock.CapturedProjectEnvCreations)
	}
	gotValues := map[string]string{}
	for _, c := range mock.CapturedProjectEnvCreations {
		if c.ProjectID != "proj-1" {
			t.Errorf("expected projectID=proj-1 on env creation, got %s", c.ProjectID)
		}
		gotValues[c.Key] = c.Content
	}
	if gotValues["APP_KEY"] != "secret123" || gotValues["DB_PASSWORD"] != "hunter2" {
		t.Errorf("unexpected env values captured: %+v", gotValues)
	}

	// The 'project:' block must not reach the API call — services-only YAML.
	if strings.Contains(mock.CapturedImportYAML, "project:") {
		t.Errorf("expected 'project:' stripped from the YAML sent to ImportServices, got:\n%s", mock.CapturedImportYAML)
	}
}

// TestImport_ProjectNonEnvFields_Rejected pins the whitelist boundary: any
// project.* field OTHER than envVariables still hard-rejects with
// ErrImportHasProject, naming the offending key, and does so BEFORE any
// env writes happen (reject-before-mutate — a partially-applied project
// block would be worse than the old blanket rejection). Full project YAML
// (preprocessor, scaling, name, ...) belongs to project creation (zcli or
// web UI), not zerops_import which operates inside an existing project.
func TestImport_ProjectNonEnvFields_Rejected(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock()

	content := `project:
  envVariables:
    APP_KEY: secret
  preprocessor:
    enabled: true
services:
  - hostname: db
    type: postgresql@17
    mode: NON_HA
`
	_, err := Import(context.Background(), mock, "proj-1", content, "", false, "")
	if err == nil {
		t.Fatal("expected rejection for project.preprocessor, got success")
	}
	pe, ok := err.(*platform.PlatformError)
	if !ok {
		t.Fatalf("expected *PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrImportHasProject {
		t.Errorf("expected code %s, got %s", platform.ErrImportHasProject, pe.Code)
	}
	if !strings.Contains(pe.Message, "project.preprocessor") {
		t.Errorf("error message should name the offending key, got: %v", pe.Message)
	}
	if len(mock.CapturedProjectEnvCreations) != 0 {
		t.Errorf("expected no project env writes on rejection (reject-before-mutate), got %+v", mock.CapturedProjectEnvCreations)
	}
}

func TestImport_NoInput(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock()
	_, err := Import(context.Background(), mock, "proj-1", "", "", false, "")
	if err == nil {
		t.Fatal("expected error when neither content nor filePath provided")
	}
	pe, ok := err.(*platform.PlatformError)
	if !ok {
		t.Fatalf("expected *PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrInvalidUsage {
		t.Errorf("expected code %s, got %s", platform.ErrInvalidUsage, pe.Code)
	}
}

func TestImport_BothInputs(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock()
	_, err := Import(context.Background(), mock, "proj-1", "content", "/some/path", false, "")
	if err == nil {
		t.Fatal("expected error when both content and filePath provided")
	}
	pe, ok := err.(*platform.PlatformError)
	if !ok {
		t.Fatalf("expected *PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrInvalidUsage {
		t.Errorf("expected code %s, got %s", platform.ErrInvalidUsage, pe.Code)
	}
}

func TestImport_FileNotFound(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock()
	_, err := Import(context.Background(), mock, "proj-1", "", "/nonexistent/file.yml", false, "")
	if err == nil {
		t.Fatal("expected error for missing file")
	}
	pe, ok := err.(*platform.PlatformError)
	if !ok {
		t.Fatalf("expected *PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrFileNotFound {
		t.Errorf("expected code %s, got %s", platform.ErrFileNotFound, pe.Code)
	}
}

func TestImport_FileRead(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fp := filepath.Join(dir, "import.yml")
	content := `services:
  - hostname: cache
    type: valkey@7.2
    mode: NON_HA
`
	if err := os.WriteFile(fp, []byte(content), 0o644); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	mock := platform.NewMock().
		WithImportResult(&platform.ImportResult{
			ProjectID:   "proj-1",
			ProjectName: "myproject",
			ServiceStacks: []platform.ImportedServiceStack{
				{
					ID:   "svc-cache",
					Name: "cache",
					Processes: []platform.Process{
						{ID: "proc-cache", ActionName: "serviceStackImport", Status: "PENDING"},
					},
				},
			},
		})

	result, err := Import(context.Background(), mock, "proj-1", "", fp, false, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Processes) != 1 {
		t.Fatalf("expected 1 process, got %d", len(result.Processes))
	}
}

// Version/mode warning tests were removed in W6 of
// plans/api-validation-plumbing.md. Those duplicated what the Zerops API
// catches at import time; field-level detail now reaches the LLM via
// PlatformError.APIMeta rather than ZCP-side warnings.

// TestImport_ServiceEnvVariables_WarnsPlainNotDropped — a service-level
// `envVariables` block is deprecated, not dropped: the import creates its
// values as the service's env, every one plain (docs/spec-zerops-env-lifecycle.md
// §8b). The warning says exactly that, never that the values are dropped,
// names the secret-shaped keys it stores readable (a reference-only value
// holds no secret of its own), and the block reaches the API as written.
func TestImport_ServiceEnvVariables_WarnsPlainNotDropped(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		block     string
		wantKeys  []string
		wantNamed []string
		notNamed  []string
	}{
		{
			name:     "plain config",
			block:    "      MY_VAR: hello\n",
			wantKeys: []string{"MY_VAR"},
			notNamed: []string{"MY_VAR"},
		},
		{
			name:      "secret-shaped names",
			block:     "      DB_PASSWORD: pw\n      API_KEY: abc\n      MY_VAR: hello\n",
			wantKeys:  []string{"API_KEY", "DB_PASSWORD", "MY_VAR"},
			wantNamed: []string{"API_KEY, DB_PASSWORD"},
			notNamed:  []string{"MY_VAR"},
		},
		{
			name:     "secret name wired by reference",
			block:    "      DB_PASSWORD: ${db_password}\n",
			wantKeys: []string{"DB_PASSWORD"},
			notNamed: []string{"DB_PASSWORD"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			content := "services:\n  - hostname: app\n    type: nodejs@22\n    envVariables:\n" + tt.block
			mock := importMock()
			result, err := Import(context.Background(), mock, "proj-1", content, "", false, "")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var envWarnings []string
			for _, w := range result.Warnings {
				if strings.Contains(w, "envVariables") {
					envWarnings = append(envWarnings, w)
				}
			}
			if len(envWarnings) != 1 {
				t.Fatalf("want one envVariables warning, got: %v", result.Warnings)
			}
			w := envWarnings[0]
			for _, never := range []string{"dropped", "discard", "ignored"} {
				if strings.Contains(strings.ToLower(w), never) {
					t.Errorf("warning claims the values are %s: %q", never, w)
				}
			}
			for _, want := range append([]string{`"app"`, "deprecated", "vault", "plain"}, tt.wantNamed...) {
				if !strings.Contains(w, want) {
					t.Errorf("warning lacks %q: %q", want, w)
				}
			}
			for _, key := range tt.notNamed {
				if strings.Contains(w, key) {
					t.Errorf("warning names %s, which is not a secret stored readable: %q", key, w)
				}
			}

			var sent map[string]any
			if err := yaml.Unmarshal([]byte(mock.CapturedImportYAML), &sent); err != nil {
				t.Fatalf("sent YAML: %v", err)
			}
			svc := sent["services"].([]any)[0].(map[string]any)
			block, _ := svc["envVariables"].(map[string]any)
			if gotKeys := slices.Sorted(maps.Keys(block)); !slices.Equal(gotKeys, tt.wantKeys) {
				t.Errorf("envVariables sent to the API = %v, want %v as written", gotKeys, tt.wantKeys)
			}
		})
	}
}

func TestImport_NilTypes_NoWarnings(t *testing.T) {
	t.Parallel()
	content := `services:
  - hostname: api
    type: ruby@3.2
`
	mock := importMock()
	result, err := Import(context.Background(), mock, "proj-1", content, "", false, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Warnings) != 0 {
		t.Errorf("expected no warnings with nil types, got: %v", result.Warnings)
	}
}

func TestImport_DeletingServiceConflict_WaitsAndSucceeds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		callCount := 0
		mock := &deletingMock{
			Mock: importMock(),
			listServicesFunc: func() []platform.ServiceStack {
				callCount++
				if callCount <= 2 {
					// First 2 polls: service still DELETING.
					return []platform.ServiceStack{
						{ID: "svc-old", Name: "api", Status: platform.ReadServiceStatus("DELETING")},
					}
				}
				// After 2 polls: service gone.
				return []platform.ServiceStack{}
			},
		}

		content := `services:
  - hostname: api
    type: nodejs@22
    mode: NON_HA
`
		result, err := Import(context.Background(), mock, "proj-1", content, "", false, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result.ProjectID != "proj-1" {
			t.Errorf("expected projectId=proj-1, got %s", result.ProjectID)
		}
		if callCount < 3 {
			t.Errorf("expected at least 3 ListServices calls (2 DELETING + 1 clear), got %d", callCount)
		}
	})
}

func TestImport_DeletingServiceConflict_Timeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mock := &deletingMock{
			Mock: importMock(),
			listServicesFunc: func() []platform.ServiceStack {
				// Always DELETING — never clears.
				return []platform.ServiceStack{
					{ID: "svc-old", Name: "api", Status: platform.ReadServiceStatus("DELETING")},
				}
			},
		}

		content := `services:
  - hostname: api
    type: nodejs@22
    mode: NON_HA
`
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, err := Import(ctx, mock, "proj-1", content, "", false, "")
		if err == nil {
			t.Fatal("expected timeout error for stuck DELETING service")
		}

		pe, ok := err.(*platform.PlatformError)
		if !ok {
			t.Fatalf("expected *PlatformError, got %T: %v", err, err)
		}
		if pe.Code != platform.ErrAPITimeout {
			t.Errorf("expected code %s, got %s", platform.ErrAPITimeout, pe.Code)
		}
	})
}

func TestImport_DeletingServiceNoConflict(t *testing.T) {
	t.Parallel()

	callCount := 0
	mock := &deletingMock{
		Mock: importMock(),
		listServicesFunc: func() []platform.ServiceStack {
			callCount++
			// DELETING service has different hostname — no conflict.
			return []platform.ServiceStack{
				{ID: "svc-old", Name: "other", Status: platform.ReadServiceStatus("DELETING")},
			}
		},
	}

	content := `services:
  - hostname: api
    type: nodejs@22
    mode: NON_HA
`
	result, err := Import(context.Background(), mock, "proj-1", content, "", false, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.ProjectID != "proj-1" {
		t.Errorf("expected projectId=proj-1, got %s", result.ProjectID)
	}
	// Should check only once — no conflict, no polling.
	if callCount != 1 {
		t.Errorf("expected 1 ListServices call (no conflict), got %d", callCount)
	}
}

func TestExtractHostnames(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		doc  map[string]any
		want []string
	}{
		{
			name: "single service",
			doc: map[string]any{
				"services": []any{
					map[string]any{"hostname": "api", "type": "nodejs@22"},
				},
			},
			want: []string{"api"},
		},
		{
			name: "multiple services",
			doc: map[string]any{
				"services": []any{
					map[string]any{"hostname": "api", "type": "nodejs@22"},
					map[string]any{"hostname": "db", "type": "postgresql@16"},
				},
			},
			want: []string{"api", "db"},
		},
		{
			name: "no services key",
			doc:  map[string]any{},
			want: nil,
		},
		{
			name: "services without hostname",
			doc: map[string]any{
				"services": []any{
					map[string]any{"type": "nodejs@22"},
				},
			},
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := extractHostnames(tt.doc)
			if len(got) != len(tt.want) {
				t.Fatalf("extractHostnames() = %v, want %v", got, tt.want)
			}
			for i, h := range got {
				if h != tt.want[i] {
					t.Errorf("hostname[%d] = %s, want %s", i, h, tt.want[i])
				}
			}
		})
	}
}

// deletingMock wraps platform.Mock but overrides ListServices to simulate DELETING services.
type deletingMock struct {
	*platform.Mock
	listServicesFunc func() []platform.ServiceStack
}

func (d *deletingMock) ListServices(_ context.Context, _ string) ([]platform.ServiceStack, error) {
	return d.listServicesFunc(), nil
}

// TestImport_InvalidHostname was removed in W6 — the API now validates
// hostname format server-side (`serviceStackNameInvalid`). The LLM
// receives the rule via the bootstrap-provision-rules atom (W7) before
// generating the YAML. Coverage for the API's rejection shape lives in
// internal/platform/zerops_errors_test.go and in the server E2E pair.

func TestImport_ServiceError_Surfaced(t *testing.T) {
	t.Parallel()
	content := `services:
  - hostname: api
    type: nodejs@22
    mode: NON_HA
`
	mock := platform.NewMock().
		WithImportResult(&platform.ImportResult{
			ProjectID:   "proj-1",
			ProjectName: "myproject",
			ServiceStacks: []platform.ImportedServiceStack{
				{
					ID:   "svc-1",
					Name: "api",
					Error: &platform.APIError{
						Code:    "SERVICE_LIMIT_REACHED",
						Message: "maximum number of services reached",
					},
				},
			},
		})

	result, err := Import(context.Background(), mock, "proj-1", content, "", false, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.ServiceErrors) != 1 {
		t.Fatalf("expected 1 service error, got %d", len(result.ServiceErrors))
	}
	se := result.ServiceErrors[0]
	if se.Service != "api" {
		t.Errorf("expected service=api, got %s", se.Service)
	}
	if se.Code != "SERVICE_LIMIT_REACHED" {
		t.Errorf("expected code=SERVICE_LIMIT_REACHED, got %s", se.Code)
	}
	if se.Message != "maximum number of services reached" {
		t.Errorf("expected message='maximum number of services reached', got %s", se.Message)
	}
}

func TestImport_ServiceError_MetaPropagated(t *testing.T) {
	t.Parallel()
	// When the API rejects a specific service-stack with field-level detail
	// in Meta, that detail must reach the LLM via ImportResult.ServiceErrors.
	// Regression guard: silent-drop of Meta was the root cause of F#7.
	content := `services:
  - hostname: storage
    type: object-storage
    mode: NON_HA
    objectStorageSize: 1
    objectStoragePolicy: private
`
	mock := platform.NewMock().
		WithImportResult(&platform.ImportResult{
			ProjectID:   "proj-1",
			ProjectName: "myproject",
			ServiceStacks: []platform.ImportedServiceStack{
				{
					ID:   "svc-storage",
					Name: "storage",
					Error: &platform.APIError{
						Code:    "projectImportInvalidParameter",
						Message: "Invalid parameter provided.",
						Meta: []platform.APIMetaItem{
							{
								Code:  "projectImportInvalidParameter",
								Error: "Invalid parameter provided.",
								Metadata: map[string][]string{
									"storage.mode": {"mode not supported"},
								},
							},
						},
					},
				},
			},
		})

	result, err := Import(context.Background(), mock, "proj-1", content, "", false, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.ServiceErrors) != 1 {
		t.Fatalf("expected 1 service error, got %d", len(result.ServiceErrors))
	}
	se := result.ServiceErrors[0]
	if len(se.Meta) != 1 {
		t.Fatalf("expected 1 meta item, got %d", len(se.Meta))
	}
	got := se.Meta[0].Metadata["storage.mode"]
	if len(got) != 1 || got[0] != "mode not supported" {
		t.Errorf("storage.mode meta = %v, want [\"mode not supported\"]", got)
	}
	if se.Meta[0].Code != "projectImportInvalidParameter" {
		t.Errorf("meta.Code = %q, want projectImportInvalidParameter", se.Meta[0].Code)
	}
}

func TestImport_MixedSuccessAndError(t *testing.T) {
	t.Parallel()
	content := `services:
  - hostname: api
    type: nodejs@22
    mode: NON_HA
  - hostname: db
    type: postgresql@16
    mode: NON_HA
`
	mock := platform.NewMock().
		WithImportResult(&platform.ImportResult{
			ProjectID:   "proj-1",
			ProjectName: "myproject",
			ServiceStacks: []platform.ImportedServiceStack{
				{
					ID:   "svc-1",
					Name: "api",
					Processes: []platform.Process{
						{ID: "proc-1", ActionName: "serviceStackImport", Status: "PENDING"},
					},
				},
				{
					ID:   "svc-2",
					Name: "db",
					Error: &platform.APIError{
						Code:    "QUOTA_EXCEEDED",
						Message: "disk quota exceeded",
					},
				},
			},
		})

	result, err := Import(context.Background(), mock, "proj-1", content, "", false, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Processes) != 1 {
		t.Fatalf("expected 1 process, got %d", len(result.Processes))
	}
	if len(result.ServiceErrors) != 1 {
		t.Fatalf("expected 1 service error, got %d", len(result.ServiceErrors))
	}
	if result.ServiceErrors[0].Service != "db" {
		t.Errorf("expected error service=db, got %s", result.ServiceErrors[0].Service)
	}
}

func TestImport_AllErrors(t *testing.T) {
	t.Parallel()
	content := `services:
  - hostname: api
    type: nodejs@22
    mode: NON_HA
`
	mock := platform.NewMock().
		WithImportResult(&platform.ImportResult{
			ProjectID:   "proj-1",
			ProjectName: "myproject",
			ServiceStacks: []platform.ImportedServiceStack{
				{
					ID:   "svc-1",
					Name: "api",
					Error: &platform.APIError{
						Code:    "ERR1",
						Message: "error one",
					},
				},
				{
					ID:   "svc-2",
					Name: "db",
					Error: &platform.APIError{
						Code:    "ERR2",
						Message: "error two",
					},
				},
			},
		})

	result, err := Import(context.Background(), mock, "proj-1", content, "", false, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Processes) != 0 {
		t.Errorf("expected 0 processes, got %d", len(result.Processes))
	}
	if len(result.ServiceErrors) != 2 {
		t.Fatalf("expected 2 service errors, got %d", len(result.ServiceErrors))
	}
}

func TestImport_FailReason_Mapped(t *testing.T) {
	t.Parallel()
	content := `services:
  - hostname: api
    type: nodejs@22
    mode: NON_HA
`
	reason := "build compilation error"
	mock := platform.NewMock().
		WithImportResult(&platform.ImportResult{
			ProjectID:   "proj-1",
			ProjectName: "myproject",
			ServiceStacks: []platform.ImportedServiceStack{
				{
					ID:   "svc-1",
					Name: "api",
					Processes: []platform.Process{
						{
							ID:         "proc-1",
							ActionName: "serviceStackImport",
							Status:     "FAILED",
							FailReason: &reason,
						},
					},
				},
			},
		})

	result, err := Import(context.Background(), mock, "proj-1", content, "", false, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Processes) != 1 {
		t.Fatalf("expected 1 process, got %d", len(result.Processes))
	}
	p := result.Processes[0]
	if p.FailReason == nil {
		t.Fatal("expected failReason to be mapped, got nil")
	}
	if *p.FailReason != reason {
		t.Errorf("expected failReason=%q, got %q", reason, *p.FailReason)
	}
}

func TestImport_ZeropsYamlPassthrough(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		content string
	}{
		{
			name: "zeropsYaml as string passes through",
			content: `services:
  - hostname: app
    type: nodejs@22
    verticalAutoscaling: {minRam: 0.5}
    mode: NON_HA
    zeropsYaml: |
      zerops:
        - setup: app
          run:
            start: node index.js
`,
		},
		{
			name: "zeropsYaml as nested map passes through",
			content: `services:
  - hostname: app
    type: nodejs@22
    verticalAutoscaling: {minRam: 0.5}
    mode: NON_HA
    zeropsYaml:
      zerops:
        - setup: app
          run:
            start: node index.js
`,
		},
		{
			name: "zeropsYaml as nested map with complex shell commands",
			content: `services:
  - hostname: app
    type: nodejs@22
    verticalAutoscaling: {minRam: 0.5}
    mode: NON_HA
    zeropsYaml:
      zerops:
        - setup: app
          build:
            buildCommands:
              - node -e "console.log('hello: world')"
          run:
            start: node index.js
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock := importMock()
			_, err := Import(context.Background(), mock, "proj-1", tt.content, "", false, "")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			// YAML must be passed through byte-for-byte — no re-serialization.
			if mock.CapturedImportYAML != tt.content {
				t.Errorf("YAML was modified during import.\nInput:  %q\nOutput: %q", tt.content, mock.CapturedImportYAML)
			}
		})
	}
}

func TestImport_Override_InjectsFlag(t *testing.T) {
	t.Parallel()
	content := `services:
  - hostname: appdev
    type: php-nginx@8.4
    startWithoutCode: true
  - hostname: db
    type: postgresql@18
`
	mock := platform.NewMock().
		WithImportResult(&platform.ImportResult{
			ProjectID:   "proj-1",
			ProjectName: "myproject",
			ServiceStacks: []platform.ImportedServiceStack{
				{ID: "svc-1", Name: "appdev", Processes: []platform.Process{{ID: "proc-1", ActionName: "serviceStackImport", Status: "PENDING"}}},
				{ID: "svc-2", Name: "db", Processes: []platform.Process{{ID: "proc-2", ActionName: "serviceStackImport", Status: "PENDING"}}},
			},
		})

	if _, err := Import(context.Background(), mock, "proj-1", content, "", true, ""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	captured := mock.CapturedImportYAML
	if !strings.Contains(captured, "override: true") {
		t.Errorf("expected 'override: true' in captured YAML, got:\n%s", captured)
	}
	// Both services must carry the flag.
	if strings.Count(captured, "override: true") < 2 {
		t.Errorf("expected override:true on every service (2), got %d occurrences in:\n%s",
			strings.Count(captured, "override: true"), captured)
	}
}

func TestImport_Override_Disabled_Passthrough(t *testing.T) {
	t.Parallel()
	content := `services:
  - hostname: appdev
    type: php-nginx@8.4
    verticalAutoscaling: {minRam: 0.5}
`
	mock := importMock()
	if _, err := Import(context.Background(), mock, "proj-1", content, "", false, ""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if mock.CapturedImportYAML != content {
		t.Errorf("YAML must pass through byte-for-byte when override=false.\nInput:  %q\nOutput: %q", content, mock.CapturedImportYAML)
	}
}

// TestImport_Override_ReplacementWarning pins B10: when override=true is
// used and one or more target hostnames already exist in the project, the
// response Warnings explicitly name the replaced services. The replacement
// is destructive (container, deployed code, env vars, SSHFS mount all torn
// down) — leaving it silent let the agent in `develop-ambiguous-state`
// blow away their scaffolded zerops.yaml + index.php without notice.
func TestImport_Override_ReplacementWarning(t *testing.T) {
	t.Parallel()
	content := `services:
  - hostname: appdev
    type: php-nginx@8.4
    startWithoutCode: true
  - hostname: brandnew
    type: nodejs@22
`
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "appdev", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")},
		}).
		WithImportResult(&platform.ImportResult{
			ProjectID:   "proj-1",
			ProjectName: "myproject",
			ServiceStacks: []platform.ImportedServiceStack{
				{ID: "svc-1", Name: "appdev"},
				{ID: "svc-2", Name: "brandnew"},
			},
		})

	result, err := Import(context.Background(), mock, "proj-1", content, "", true, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var found string
	for _, w := range result.Warnings {
		if strings.Contains(w, "override=true REPLACED") {
			found = w
			break
		}
	}
	if found == "" {
		t.Fatalf("expected destructive-replacement warning when override=true hits a pre-existing service.\nWarnings: %+v", result.Warnings)
	}
	if !strings.Contains(found, "appdev") {
		t.Errorf("warning must name the replaced hostname (appdev), got: %s", found)
	}
	// `brandnew` is not pre-existing — it's a fresh import with override=true (a
	// no-op for that service), so it must NOT appear in the warning.
	if strings.Contains(found, "brandnew") {
		t.Errorf("warning must NOT name brand-new hostnames (no replacement happened for them), got: %s", found)
	}
}

// TestImport_Override_NoExistingServices_NoWarning pins the inverse: when
// override=true is set but NONE of the target hostnames pre-exist, no
// destructive warning fires (the override flag is a no-op for those calls).
func TestImport_Override_NoExistingServices_NoWarning(t *testing.T) {
	t.Parallel()
	content := `services:
  - hostname: freshapp
    type: nodejs@22
    startWithoutCode: true
`
	mock := platform.NewMock().
		WithImportResult(&platform.ImportResult{
			ProjectID:   "proj-1",
			ProjectName: "myproject",
			ServiceStacks: []platform.ImportedServiceStack{
				{ID: "svc-1", Name: "freshapp"},
			},
		})

	result, err := Import(context.Background(), mock, "proj-1", content, "", true, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, w := range result.Warnings {
		if strings.Contains(w, "override=true REPLACED") {
			t.Errorf("must not emit destructive warning when no service was actually replaced, got: %s", w)
		}
	}
}

func TestImport_APIError(t *testing.T) {
	t.Parallel()
	content := `services:
  - hostname: api
    type: nodejs@22
    mode: NON_HA
`
	mock := platform.NewMock().
		WithError("ImportServices", &platform.PlatformError{
			Code:    platform.ErrAPIError,
			Message: "import failed",
		})

	_, err := Import(context.Background(), mock, "proj-1", content, "", false, "")
	if err == nil {
		t.Fatal("expected error from API")
	}
	pe, ok := err.(*platform.PlatformError)
	if !ok {
		t.Fatalf("expected *PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrAPIError {
		t.Errorf("expected code %s, got %s", platform.ErrAPIError, pe.Code)
	}
}

// TestImport_ProjectVault_AppliedWithEachValuesFlag — the import schema's project `vault:` takes a
// plain `KEY: value` or `KEY: {value, sensitive}`. zcp applies it like project.envVariables, each
// value with its own flag: the one written, else the name rule (DefaultSensitive).
func TestImport_ProjectVault_AppliedWithEachValuesFlag(t *testing.T) {
	t.Parallel()
	mock := importMock()
	content := `project:
  vault:
    JWT_SECRET: abc
    SMTP_HOST: mailpit
    SUPERADMIN_PASSWORD: pw
    STRIPE_PUBLISHABLE_KEY:
      value: pk
    LOG_LEVEL:
      value: debug
      sensitive: true
    API_TOKEN:
      value: tok
      sensitive: false
services:
  - hostname: api
    type: nodejs@22
`
	result, err := Import(context.Background(), mock, "proj-1", content, "", false, "")
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	want := map[string]bool{
		"JWT_SECRET":             true,
		"SMTP_HOST":              false,
		"SUPERADMIN_PASSWORD":    true,
		"STRIPE_PUBLISHABLE_KEY": false,
		"LOG_LEVEL":              true,
		"API_TOKEN":              false,
	}
	got := map[string]bool{}
	for _, c := range mock.CapturedProjectEnvCreations {
		got[c.Key] = c.Sensitive
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("sensitive by key = %v, want %v", got, want)
	}
	wantKeys := []string{"API_TOKEN", "JWT_SECRET", "LOG_LEVEL", "SMTP_HOST", "STRIPE_PUBLISHABLE_KEY", "SUPERADMIN_PASSWORD"}
	if !reflect.DeepEqual(result.ProjectEnvsSet, wantKeys) {
		t.Errorf("ProjectEnvsSet = %v, want %v", result.ProjectEnvsSet, wantKeys)
	}
	if strings.Contains(mock.CapturedImportYAML, "project:") {
		t.Errorf("project: must not reach the API, got:\n%s", mock.CapturedImportYAML)
	}
}

// TestImport_ServiceSecrets_FollowTheNameRule — an app's own values reach Zerops through the
// import itself, so zcp writes the name rule into them: a secret-shaped name in `vault:` or
// `envSecrets` goes in as `{value, sensitive: true}` unless the YAML says otherwise, and
// `envSecrets` (deprecated) moves into `vault:`.
func TestImport_ServiceSecrets_FollowTheNameRule(t *testing.T) {
	t.Parallel()
	mock := importMock()
	content := `services:
  - hostname: api
    type: nodejs@22
    vault:
      APP_SECRET: s1
      PORT_NAME: web
      ADMIN_PASSWORD: pw
      KEEP_TOKEN:
        value: t
        sensitive: false
    envSecrets:
      DB_PASSWORD: s2
      LOG_LEVEL: info
`
	if _, err := Import(context.Background(), mock, "proj-1", content, "", false, ""); err != nil {
		t.Fatalf("Import: %v", err)
	}
	var sent map[string]any
	if err := yaml.Unmarshal([]byte(mock.CapturedImportYAML), &sent); err != nil {
		t.Fatalf("sent YAML: %v", err)
	}
	svc := sent["services"].([]any)[0].(map[string]any)
	if _, has := svc["envSecrets"]; has {
		t.Errorf("envSecrets must move into vault, got %v", svc["envSecrets"])
	}
	vault := svc["vault"].(map[string]any)
	sensitive := func(key string) any {
		item, ok := vault[key].(map[string]any)
		if !ok {
			return nil
		}
		return item["sensitive"]
	}
	for key, want := range map[string]any{
		"APP_SECRET":     true,
		"DB_PASSWORD":    true,
		"KEEP_TOKEN":     false,
		"PORT_NAME":      nil,
		"ADMIN_PASSWORD": true,
		"LOG_LEVEL":      nil,
	} {
		if got := sensitive(key); got != want {
			t.Errorf("%s sensitive = %v, want %v (vault %v)", key, got, want, vault[key])
		}
	}
	if vault["PORT_NAME"] != "web" || vault["LOG_LEVEL"] != "info" {
		t.Errorf("plain values stay plain: PORT_NAME=%v LOG_LEVEL=%v", vault["PORT_NAME"], vault["LOG_LEVEL"])
	}
}

// TestImport_Rewrite_KeepsThePreprocessorHeader — a YAML zcp rewrites (project block stripped,
// override, secrets marked) keeps its preprocessor first line, in either spelling the
// platform reads (`#zeropsPreprocessor=on`, what recipes and zcp's own bundles write, or
// `#yamlPreprocessor=on`), or every `<@…>` in it would be stored as literal text.
func TestImport_Rewrite_KeepsThePreprocessorHeader(t *testing.T) {
	t.Parallel()
	for _, header := range []string{"#zeropsPreprocessor=on", "#yamlPreprocessor=on"} {
		mock := importMock()
		content := header + `
project:
  vault:
    A: b
services:
  - hostname: api
    type: nodejs@22
    vault:
      APP_SECRET: <@generateRandomString(<32>)>
`
		if _, err := Import(context.Background(), mock, "proj-1", content, "", false, ""); err != nil {
			t.Fatalf("Import: %v", err)
		}
		if !strings.HasPrefix(mock.CapturedImportYAML, header+"\n") {
			t.Errorf("want %s first, got:\n%s", header, mock.CapturedImportYAML)
		}
	}
}

// TestImport_ServiceSecrets_WiringStaysReadable — a service value made only of references
// (`DB_PASSWORD: ${db_password}`) holds no secret of its own: zcp leaves it plain.
func TestImport_ServiceSecrets_WiringStaysReadable(t *testing.T) {
	t.Parallel()
	mock := importMock()
	content := `services:
  - hostname: api
    type: nodejs@22
    vault:
      DB_PASSWORD: ${db_password}
      APP_SECRET: s1
`
	if _, err := Import(context.Background(), mock, "proj-1", content, "", false, ""); err != nil {
		t.Fatalf("Import: %v", err)
	}
	var sent map[string]any
	if err := yaml.Unmarshal([]byte(mock.CapturedImportYAML), &sent); err != nil {
		t.Fatalf("sent YAML: %v", err)
	}
	vault := sent["services"].([]any)[0].(map[string]any)["vault"].(map[string]any)
	if vault["DB_PASSWORD"] != "${db_password}" {
		t.Errorf("DB_PASSWORD = %v, want the plain reference", vault["DB_PASSWORD"])
	}
	if item, ok := vault["APP_SECRET"].(map[string]any); !ok || item["sensitive"] != true {
		t.Errorf("APP_SECRET = %v, want sensitive", vault["APP_SECRET"])
	}
}

// witness: internal/ops/import.go | if entry, ok := raw.(map[string]any); ok && bundle.ApplyRuntimeResourceFloor(entry) { → if entry, ok := raw.(map[string]any); ok && override && bundle.ApplyRuntimeResourceFloor(entry) {
func TestImport_IMRuntimeRAM_RuntimeWithoutTier_IsBornAtTheFloor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, serviceType, vertical string
		wantMin, wantMax, wantCPU   float64
	}{
		{name: "plan stage", serviceType: "ubuntu/nodejs@24", wantMin: 0.5},
		{name: "runtime with lower cap", serviceType: "php-nginx@8.4", vertical: "{minRam: 0.125, maxRam: 0.25, minCpu: 2}", wantMin: 0.5, wantMax: 0.5, wantCPU: 2},
		{name: "runtime already sized", serviceType: "alpine/python@3.13", vertical: "{minRam: 1, maxRam: 4}", wantMin: 1, wantMax: 4},
		{name: "static", serviceType: "static@1", vertical: "{minRam: 0.125}", wantMin: 0.125},
		{name: "nginx", serviceType: "nginx@1.30", vertical: "{minRam: 0.125}", wantMin: 0.125},
		{name: "managed", serviceType: "postgresql:single@18", vertical: "{minRam: 0.25}", wantMin: 0.25},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mock := importMock()
			content := "services:\n  - hostname: appstage\n    type: " + tc.serviceType + "\n"
			if tc.vertical != "" {
				content += "    verticalAutoscaling: " + tc.vertical + "\n"
			}
			if _, err := Import(t.Context(), mock, "proj", content, "", false, ""); err != nil {
				t.Fatal(err)
			}
			var doc struct {
				Services []struct {
					Vertical map[string]float64 `yaml:"verticalAutoscaling"`
				} `yaml:"services"`
			}
			if err := yaml.Unmarshal([]byte(mock.CapturedImportYAML), &doc); err != nil || len(doc.Services) != 1 {
				t.Fatalf("import did not send one service: %v", err)
			}
			scale := doc.Services[0].Vertical
			if scale["minRam"] != tc.wantMin || scale["maxRam"] != tc.wantMax || scale["minCpu"] != tc.wantCPU {
				t.Errorf("sent scaling = %v, want RAM %g..%g and minCpu %g", scale, tc.wantMin, tc.wantMax, tc.wantCPU)
			}
		})
	}
}

// importTimesOut is a platform that never answers an import within its bound.
type importTimesOut struct {
	*platform.Mock
	imports int
}

func (c *importTimesOut) ImportServices(context.Context, string, string) (*platform.ImportResult, error) {
	c.imports++
	return nil, platform.NewPlatformError(platform.ErrZeropsWriteUncertain, "Zerops did not answer \"import services into project p\" (API request timed out): it may or may not have been done", "")
}

// TestImport_IMReadBack_ATimedOutImportIsReadBackNeverSentAgain: an import the
// platform did not answer in time is read back from the project once and never
// sent again. Each service it made — a process created on it since the import
// was sent — answers with those processes, ended ones too, to be polled as the
// import's answer would be; one listed with none was there before it and one
// not listed was not made, each named.
// witness: internal/ops/import.go | if platform.IsUncertain(err) { → if false {
func TestImport_IMReadBack_ATimedOutImportIsReadBackNeverSentAgain(t *testing.T) {
	t.Parallel()
	content := "services:\n  - hostname: api\n    type: nodejs@22\n  - hostname: db\n    type: postgresql@16\n    mode: NON_HA\n  - hostname: web\n    type: nodejs@22\n"
	t.Run("some services there", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			now, before := time.Now().UTC().Format(time.RFC3339Nano), time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
			on := func(id, name string) []platform.ServiceStackRef {
				return []platform.ServiceStackRef{{ID: id, Name: name}}
			}
			client := &importTimesOut{Mock: platform.NewMock().
				WithServicesDirect([]platform.ServiceStack{{ID: "svc-api", Name: "api", Status: platform.ReadServiceStatus("CREATING")}, {ID: "svc-web", Name: "web", Status: platform.ReadServiceStatus("ACTIVE")}}).
				WithProjectProcesses([]platform.Process{
					{ID: "proc-create", ActionName: "stack.create", Status: platform.ProcessStatusFailed, Created: now, ServiceStacks: on("svc-api", "api")},
					{ID: "proc-earlier", ActionName: "stack.create", Status: platform.ProcessStatusFinished, Created: before, ServiceStacks: on("svc-api", "api")},
					{ID: "proc-web", ActionName: "stack.restart", Status: platform.ProcessStatusRunning, Created: now, ServiceStacks: on("svc-web", "web")},
				})}
			result, err := Import(t.Context(), client, "proj-1", content, "", false, "")
			if err != nil {
				t.Fatalf("a timed-out import that made api failed: %v", err)
			}
			if client.imports != 1 {
				t.Errorf("imports sent = %d, want 1", client.imports)
			}
			want := []ImportProcessOutput{{ProcessID: "proc-create", ActionName: "stack.create", Status: platform.ProcessStatusFailed, Service: "api", ServiceID: "svc-api"}}
			if !reflect.DeepEqual(result.Processes, want) {
				t.Errorf("processes = %+v, want %+v", result.Processes, want)
			}
			var named []string
			for _, se := range result.ServiceErrors {
				if se.Code == platform.ErrAPITimeout {
					named = append(named, se.Service)
				}
			}
			if !slices.Equal(named, []string{"db", "web"}) {
				t.Errorf("service errors = %+v, want db (not made) and web (there before) named", result.ServiceErrors)
			}
		})
	})
	t.Run("nothing there", func(t *testing.T) {
		t.Parallel()
		client := &importTimesOut{Mock: platform.NewMock()}
		_, err := Import(t.Context(), client, "proj-1", content, "", false, "")
		var pe *platform.PlatformError
		if !errors.As(err, &pe) || pe.Code != platform.ErrZeropsWriteUncertain || !strings.Contains(pe.Message, "api, db, web") {
			t.Fatalf("err = %v, want ZEROPS_WRITE_UNCERTAIN naming api, db, web as not made", err)
		}
		if client.imports != 1 {
			t.Errorf("imports sent = %d, want 1", client.imports)
		}
	})
}

// witness: internal/ops/import.go | 	if selfID == "" { → 	if true {
func TestImport_IMPoolBearer_AMateWritesTheBearerOfEachPoolItCreates(t *testing.T) {
	t.Parallel()
	content := `services:
  - hostname: devpool
    type: swarm@1
  - hostname: api
    type: nodejs@22
  - hostname: refusedpool
    type: swarm-vm@1
`
	stack := func(id, name string) platform.ImportedServiceStack {
		return platform.ImportedServiceStack{ID: id, Name: name, Processes: []platform.Process{{ID: "proc-" + id, ActionName: "serviceStackImport", Status: "PENDING"}}}
	}
	result := &platform.ImportResult{ProjectID: "proj-1", ServiceStacks: []platform.ImportedServiceStack{
		stack("svc-pool", "devpool"), stack("svc-api", "api"),
		{Name: "refusedpool", Error: &platform.APIError{Code: "serviceStackNameUnavailable", Message: "taken"}},
	}}
	for _, tc := range []struct {
		name     string
		bearerOn string
		failing  bool
		want     []string
		warning  string
	}{
		{name: "in a Mate", bearerOn: zcpServiceID, want: []string{"devpool_LEASE_TOKEN"}},
		{name: "outside a Mate"},
		{name: "a failed write is a warning", bearerOn: zcpServiceID, failing: true, warning: "devpool_LEASE_TOKEN was not written"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mock := bearerWriteMock().WithImportResult(result)
			if tc.failing {
				mock.WithError("CreateServiceEnvVar", errors.New("platform down"))
			}
			got, err := Import(t.Context(), mock, "proj-1", content, "", false, tc.bearerOn)
			if err != nil {
				t.Fatal(err)
			}
			envs, _ := mock.GetServiceEnv(t.Context(), zcpServiceID)
			keys := make([]string, 0, len(envs))
			for _, e := range envs {
				keys = append(keys, e.Key)
			}
			if !slices.Equal(keys, tc.want) {
				t.Errorf("zcp's service holds %v, want %v", keys, tc.want)
			}
			if warned := slices.ContainsFunc(got.Warnings, func(w string) bool { return strings.Contains(w, tc.warning) }); tc.warning != "" && !warned {
				t.Errorf("warnings %v miss %q", got.Warnings, tc.warning)
			}
		})
	}
}
