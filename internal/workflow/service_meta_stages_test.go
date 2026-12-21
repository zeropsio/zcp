package workflow

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/topology"
)

func threeStagePair() *ServiceMeta {
	m := NewServiceMeta("appdev", topology.PlanModeStandard)
	m.PrimarySetupName = "dev"
	m.Stages = []topology.StageRef{
		{Hostname: "webstage", SetupName: "web"},
		{Hostname: "apistage", SetupName: "api"},
		{Hostname: "workerstage"},
	}
	m.BootstrappedAt = "2026-10-14T00:00:00Z"
	return m
}

// witness: internal/workflow/service_meta.go | if raw["stages"], err = json.Marshal([]topology.StageRef{stage}); err != nil { → if _, err = json.Marshal([]topology.StageRef{stage}); err != nil {
func TestMigrateServiceMetas_METASTAGEKEYS_OldKeysBecomeStagesAndGo(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		json      string
		want      []topology.StageRef
		untouched bool
	}{
		{
			name: "an old pair meta gets its one stage with the same hostname and setup",
			json: `{"hostname":"appdev","mode":"standard","stageHostname":"appstage","primarySetupName":"dev","stageSetupName":"prod","bootstrapSession":"s","bootstrappedAt":"t"}`,
			want: []topology.StageRef{{Hostname: "appstage", SetupName: "prod"}},
		},
		{
			name: "an old pair meta without a recorded stage setup gets one stage with no setup",
			json: `{"hostname":"appdev","mode":"standard","stageHostname":"appstage","bootstrapSession":"s","bootstrappedAt":"t"}`,
			want: []topology.StageRef{{Hostname: "appstage"}},
		},
		{
			name: "stages win over the keys written beside them",
			json: `{"hostname":"appdev","mode":"standard","stages":[{"hostname":"webstage","setupName":"web"},{"hostname":"apistage"}],"stageHostname":"oldstage","stageSetupName":"old","bootstrapSession":"s","bootstrappedAt":"t"}`,
			want: []topology.StageRef{{Hostname: "webstage", SetupName: "web"}, {Hostname: "apistage"}},
		},
		{
			name:      "a meta without the old keys is not written",
			json:      `{"hostname":"appdev","mode":"simple","bootstrapSession":"s","bootstrappedAt":"t"}`,
			untouched: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "services", "appdev.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tt.json), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := MigrateServiceMetas(dir); err != nil {
				t.Fatalf("MigrateServiceMetas: %v", err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if tt.untouched && string(data) != tt.json {
				t.Errorf("a meta without the old keys was rewritten:\n%s", data)
			}
			if strings.Contains(string(data), `"stageHostname"`) || strings.Contains(string(data), `"stageSetupName"`) {
				t.Errorf("the migrated meta keeps an old key:\n%s", data)
			}
			got, err := ReadServiceMeta(dir, "appdev")
			if err != nil {
				t.Fatalf("ReadServiceMeta: %v", err)
			}
			if !slices.Equal(got.Stages, tt.want) {
				t.Errorf("Stages = %+v, want %+v", got.Stages, tt.want)
			}
			if err := UpdateServiceMeta(dir, "appdev", func(m *ServiceMeta) error {
				m.FirstDeployedAt = "2026-12-11T00:00:00Z"
				return nil
			}); err != nil {
				t.Fatalf("UpdateServiceMeta: %v", err)
			}
			if data, err = os.ReadFile(path); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), `"stageHostname"`) || strings.Contains(string(data), `"stageSetupName"`) {
				t.Errorf("a meta write carries an old key:\n%s", data)
			}
		})
	}
}

func TestServiceMeta_ThreeStagePair_EveryStageIsAHalfOfThePair(t *testing.T) {
	t.Parallel()
	m := threeStagePair()

	if got, want := m.Hostnames(), []string{"appdev", "webstage", "apistage", "workerstage"}; !slices.Equal(got, want) {
		t.Errorf("Hostnames() = %v, want %v", got, want)
	}
	for _, tt := range []struct {
		host      string
		role      topology.Mode
		mode      topology.Mode
		setup     string
		pushCheck topology.PushSourceResult
	}{
		{"appdev", topology.DeployRoleDev, topology.ModeStandard, "dev", topology.PushSourceOK},
		{"webstage", topology.DeployRoleStage, topology.ModeStage, "web", topology.PushSourceIsStageHalf},
		{"apistage", topology.DeployRoleStage, topology.ModeStage, "api", topology.PushSourceIsStageHalf},
		{"workerstage", topology.DeployRoleStage, topology.ModeStage, "", topology.PushSourceIsStageHalf},
		{"other", "", "", "", topology.PushSourceUnknownHost},
	} {
		if got := m.RoleFor(tt.host); got != tt.role {
			t.Errorf("RoleFor(%q) = %q, want %q", tt.host, got, tt.role)
		}
		if got := m.ModeFor(tt.host); got != tt.mode {
			t.Errorf("ModeFor(%q) = %q, want %q", tt.host, got, tt.mode)
		}
		if got := m.SetupNameFor(tt.host); got != tt.setup {
			t.Errorf("SetupNameFor(%q) = %q, want %q", tt.host, got, tt.setup)
		}
		if got := m.PushSourceCheckFor(tt.host); got != tt.pushCheck {
			t.Errorf("PushSourceCheckFor(%q) = %v, want %v", tt.host, got, tt.pushCheck)
		}
	}

	idx := ManagedRuntimeIndex([]*ServiceMeta{m})
	for _, h := range []string{"appdev", "webstage", "apistage", "workerstage"} {
		if idx[h] != m {
			t.Errorf("ManagedRuntimeIndex[%q] does not resolve to the pair", h)
		}
	}

	dir := t.TempDir()
	if err := WriteServiceMeta(dir, m); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"webstage", "apistage", "workerstage"} {
		found, err := FindServiceMeta(dir, h)
		if err != nil || found == nil || found.Hostname != "appdev" {
			t.Errorf("FindServiceMeta(%q) = %v, %v; want the appdev pair", h, found, err)
		}
		if !IsKnownService(dir, h) {
			t.Errorf("IsKnownService(%q) = false, want true", h)
		}
	}
	if deleted := PruneServiceMetas(dir, map[string]bool{"apistage": true}); len(deleted) != 0 {
		t.Errorf("PruneServiceMetas removed %v while one of its stages is live", deleted)
	}
}

func TestResolveCanonicalSetup_StageOfThreeStagePair_RecordsThatStagesSetup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	m := threeStagePair()
	if err := WriteServiceMeta(dir, m); err != nil {
		t.Fatal(err)
	}
	yaml := "zerops:\n  - setup: dev\n  - setup: web\n  - setup: api\n  - setup: worker\n  - setup: workerstage\n"
	got, err := ResolveCanonicalSetup(t.Context(), nil, ResolveCanonicalSetupInput{
		StateDir: dir, TargetHostname: "workerstage", Mode: topology.ModeStage, LocalYAMLBody: yaml,
	})
	if err != nil || got != "workerstage" {
		t.Fatalf("ResolveCanonicalSetup = %q, %v; want workerstage", got, err)
	}
	// The cache now answers for that stage, and only that stage changed.
	got, err = ResolveCanonicalSetup(t.Context(), nil, ResolveCanonicalSetupInput{StateDir: dir, TargetHostname: "workerstage"})
	if err != nil || got != "workerstage" {
		t.Fatalf("cached ResolveCanonicalSetup = %q, %v; want workerstage", got, err)
	}
	read, err := ReadServiceMeta(dir, "appdev")
	if err != nil {
		t.Fatal(err)
	}
	want := []topology.StageRef{{Hostname: "webstage", SetupName: "web"}, {Hostname: "apistage", SetupName: "api"}, {Hostname: "workerstage", SetupName: "workerstage"}}
	if !slices.Equal(read.Stages, want) {
		t.Errorf("Stages = %+v, want %+v", read.Stages, want)
	}
	if read.PrimarySetupName != "dev" {
		t.Errorf("PrimarySetupName = %q, want dev", read.PrimarySetupName)
	}
}
