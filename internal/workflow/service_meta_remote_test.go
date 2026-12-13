package workflow

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/workflow/service_meta.go | dropRemoteCredential(&meta) →
func TestListServiceMetas_METANOCREDREAD_RecordAndEnvelopeCarryNoCredential(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, stored, want string
	}{
		{"https token with a user", "https://x-access-token:FAKE_TOKEN@github.com/acme/app.git", "https://github.com/acme/app.git"},
		{"https token alone", "https://FAKE_TOKEN@github.com/acme/app", "https://github.com/acme/app"},
		{"ssh password", "ssh://git:FAKE_TOKEN@github.com/acme/app.git", "ssh://git@github.com/acme/app.git"},
		{"an address a parser refuses", "https://x:FAKE_TOKEN%zz@github.com/acme/app", "https://github.com/acme/app"},
		{"ssh login alone", "ssh://git@github.com/acme/app.git", "ssh://git@github.com/acme/app.git"},
		{"scp form", "git@github.com:acme/app.git", "git@github.com:acme/app.git"},
		{"no credential", "https://github.com/acme/app.git", "https://github.com/acme/app.git"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			record, err := json.Marshal(map[string]any{
				"hostname": "appdev", "mode": "standard", "stages": []map[string]string{{"hostname": "appstage"}},
				"gitPushState": "configured", "remoteUrl": tt.stored,
				"bootstrapSession": "s", "bootstrappedAt": "2026-12-13",
			})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "services", "appdev.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, record, 0o600); err != nil {
				t.Fatal(err)
			}
			metas, err := ListServiceMetas(dir)
			if err != nil || len(metas) != 1 {
				t.Fatalf("ListServiceMetas = %v, %v", metas, err)
			}
			if metas[0].RemoteURL != tt.want {
				t.Errorf("the record reads remote %q, want %q", metas[0].RemoteURL, tt.want)
			}
			runtime := platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}
			snaps := buildServiceSnapshots([]platform.ServiceStack{{Name: "appdev", Status: "ACTIVE", ServiceStackTypeInfo: runtime}}, metas, nil, "")
			wire, err := json.Marshal(snaps)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(wire), "FAKE_TOKEN") {
				t.Errorf("the envelope carries the credential: %s", wire)
			}
			if want := `"remoteUrl":"` + tt.want + `"`; !strings.Contains(string(wire), want) {
				t.Errorf("the envelope lacks %s: %s", want, wire)
			}
		})
	}
}

// witness: internal/workflow/service_meta.go | dropRemoteCredential(meta) →
func TestWriteServiceMeta_METANOCREDWRITE_StoresNoCredential(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	meta := NewServiceMeta("appdev", topology.PlanModeStandard)
	meta.BootstrappedAt = "2026-12-13"
	meta.RemoteURL = "https://x-access-token:FAKE_TOKEN@github.com/acme/app.git"
	if err := WriteServiceMeta(dir, meta); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "services", "appdev.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "FAKE_TOKEN") {
		t.Errorf("the stored record holds the credential:\n%s", data)
	}
	if !strings.Contains(string(data), `"remoteUrl": "https://github.com/acme/app.git"`) {
		t.Errorf("the stored record lacks the address without its credential:\n%s", data)
	}
	if meta.RemoteURL != "https://github.com/acme/app.git" {
		t.Errorf("the writer's copy holds %q", meta.RemoteURL)
	}
}
