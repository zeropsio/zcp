package workflow

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/workflow/service_meta.go | 		meta.CloseDeployMode = topology.CloseModeManual → 		meta.CloseDeployMode = topology.CloseModeAuto
func TestMigrateServiceMetas_METACLOSEFOLD_RetiredGitPushCloseModeIsWrittenAgain(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		mode string
		want string
	}{
		{"a standard pair on git-push becomes auto", "standard", "auto"},
		{"a local-only service on git-push becomes manual", "local-only", "manual"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "services", "app.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			stored := `{"hostname":"app","mode":"` + tt.mode + `","closeDeployMode":"git-push","closeDeployModeConfirmed":true,"bootstrapSession":"s","bootstrappedAt":"t"}`
			if err := os.WriteFile(path, []byte(stored), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := MigrateServiceMetas(dir); err != nil {
				t.Fatalf("MigrateServiceMetas: %v", err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var raw struct {
				CloseDeployMode string `json:"closeDeployMode"`
			}
			if err := json.Unmarshal(data, &raw); err != nil {
				t.Fatal(err)
			}
			if raw.CloseDeployMode != tt.want {
				t.Errorf("stored closeDeployMode = %q, want %q", raw.CloseDeployMode, tt.want)
			}
		})
	}
}

// witness: internal/workflow/service_meta.go | 			rec.Intent = topology.PublicAccessNone → 			rec.Intent = topology.PublicAccessAuto
// witness: internal/workflow/service_meta.go | && !carriesRecordedDomain(clean) { → && carriesRecordedDomain(clean) {
func TestMigrateServiceMetas_METAOLDDOMAIN_ARecordedDomainIsWrittenAsClosed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "services", "appdev.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	stored := `{"hostname":"appdev","mode":"standard","stages":[{"hostname":"appstage"}],"publicAccess":{"appdev":{"intent":"auto"},"appstage":{"intent":"domain"}},"bootstrapSession":"s","bootstrappedAt":"t"}`
	if err := os.WriteFile(path, []byte(stored), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MigrateServiceMetas(dir); err != nil {
		t.Fatalf("MigrateServiceMetas: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		PublicAccess map[string]topology.PublicAccessRecord `json:"publicAccess"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if raw.PublicAccess["appstage"].Intent != "none" || raw.PublicAccess["appdev"].Intent != "auto" {
		t.Errorf("stored public access = %+v, want the stage's none and the dev's auto", raw.PublicAccess)
	}
}
