// Tests for: BootstrapTarget types, StageHostname derivation, and ValidateBootstrapTargets.
package workflow

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
)

func TestValidatePlanHostname(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		hostname string
		wantErr  string // empty = no error expected
	}{
		{"valid_lowercase", "appdev", ""},
		{"valid_with_digits", "app1dev2", ""},
		{"single_char", "a", ""},
		{"max_length_25", strings.Repeat("a", 25), ""},
		{"leading_digit", "3test", "invalid hostname"},
		{"all_digits", "123", "invalid hostname"},
		{"has_hyphen", "my-app", "invalid hostname"},
		{"has_underscore", "my_app", "invalid hostname"},
		{"has_uppercase", "AppDev", "invalid hostname"},
		{"too_long", strings.Repeat("a", 41), "invalid hostname"},
		{"empty", "", "empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := ValidatePlanHostname(tt.hostname)
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("expected no error, got: %v", err)
				}
			} else {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("error %q should contain %q", err.Error(), tt.wantErr)
				}
			}
		})
	}
}

// stageHostnameOf is the plan target's stage hostnames joined — the one
// stage hostname for a single-stage pair, empty when it has none.
func stageHostnameOf(rt RuntimeTarget) string {
	return strings.Join(rt.StageHostnames(), ",")
}

func TestStageHostname_Standard(t *testing.T) {
	t.Parallel()
	// ExplicitStage is the only source of a stage hostname. Standard
	// mode without ExplicitStage returns empty (caught by
	// ValidateBootstrapTargets as a hard error).
	rt := RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"}
	if got := stageHostnameOf(rt); got != "appstage" {
		t.Errorf("StageHostname with ExplicitStage: want %q, got %q", "appstage", got)
	}

	rtMissing := RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard"}
	if got := stageHostnameOf(rtMissing); got != "" {
		t.Errorf("StageHostname without ExplicitStage: want empty (no heuristic), got %q", got)
	}
}

func TestStageHostname_Simple(t *testing.T) {
	t.Parallel()
	rt := RuntimeTarget{DevHostname: "myapp", Type: "nodejs@22", BootstrapMode: "simple"}
	got := stageHostnameOf(rt)
	if got != "" {
		t.Errorf("StageHostname for simple mode: want empty, got %q", got)
	}
}

func TestStageHostname_Dev(t *testing.T) {
	t.Parallel()
	rt := RuntimeTarget{DevHostname: "myappdev", Type: "nodejs@22", BootstrapMode: "dev"}
	got := stageHostnameOf(rt)
	if got != "" {
		t.Errorf("StageHostname for dev mode: want empty, got %q", got)
	}
}

func TestEffectiveMode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		mode topology.Mode
		want topology.Mode
	}{
		{"empty_stays_empty", "", ""}, // required: validator catches empty; no implicit default
		{"explicit_standard", "standard", "standard"},
		{"dev_mode", "dev", "dev"},
		{"simple_mode", "simple", "simple"},
		{"invalid_mode_passes_through", "foobar", "foobar"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rt := RuntimeTarget{DevHostname: "app", Type: "nodejs@22", BootstrapMode: tt.mode}
			if got := rt.EffectiveMode(); got != tt.want {
				t.Errorf("EffectiveMode: want %q, got %q", tt.want, got)
			}
		})
	}
}

func TestValidateBootstrapTargets_InvalidBootstrapMode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		mode       topology.Mode
		wantErr    bool
		errMustHas string // substring required in the error message
	}{
		{"empty_required", "", true, "required"}, // empty is rejected, not defaulted
		{"valid_standard", "standard", false, ""},
		{"valid_dev", "dev", false, ""},
		{"valid_simple", "simple", false, ""},
		{"invalid_foobar", "foobar", true, "invalid bootstrapMode"},
		{"invalid_STANDARD_uppercase", "STANDARD", true, "invalid bootstrapMode"},
		{"invalid_mixed_case", "Dev", true, "invalid bootstrapMode"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			hostname := "appdev"
			explicitStage := "appstage"
			if tt.mode == "simple" || tt.mode == "dev" {
				hostname = "myapp"
				explicitStage = "" // non-standard modes ignore ExplicitStage
			}
			targets := []BootstrapTarget{
				{Runtime: RuntimeTarget{DevHostname: hostname, Type: "nodejs@22", BootstrapMode: tt.mode, ExplicitStage: explicitStage}},
			}
			_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error for mode %q, got nil", tt.mode)
				}
				if !strings.Contains(err.Error(), tt.errMustHas) {
					t.Errorf("error %q should contain %q", err.Error(), tt.errMustHas)
				}
			} else if err != nil {
				t.Fatalf("unexpected error for mode %q: %v", tt.mode, err)
			}
		})
	}
}

func TestStageHostname_NoExplicit(t *testing.T) {
	t.Parallel()
	// Standard mode without ExplicitStage returns empty — no suffix
	// heuristic.
	rt := RuntimeTarget{DevHostname: "myapp", Type: "nodejs@22", BootstrapMode: "standard"}
	got := stageHostnameOf(rt)
	if got != "" {
		t.Errorf("StageHostname without ExplicitStage: want empty, got %q", got)
	}
}

func TestStageHostname_ExplicitOverride(t *testing.T) {
	t.Parallel()
	rt := RuntimeTarget{DevHostname: "zmon", Type: "go@1", BootstrapMode: "standard", ExplicitStage: "zmonstage"}
	got := stageHostnameOf(rt)
	if got != "zmonstage" {
		t.Errorf("StageHostname with explicit override: want %q, got %q", "zmonstage", got)
	}
}

func TestStageHostname_ExplicitUsedVerbatim(t *testing.T) {
	t.Parallel()
	// ExplicitStage is used as-is; no suffix heuristic interferes.
	rt := RuntimeTarget{DevHostname: "apidev", Type: "go@1", BootstrapMode: "standard", ExplicitStage: "apipreview"}
	got := stageHostnameOf(rt)
	if got != "apipreview" {
		t.Errorf("ExplicitStage: want %q, got %q", "apipreview", got)
	}
}

func TestStageHostname_ExplicitIgnoredForNonStandard(t *testing.T) {
	t.Parallel()
	rt := RuntimeTarget{DevHostname: "app", Type: "go@1", BootstrapMode: "simple", ExplicitStage: "appstage"}
	got := stageHostnameOf(rt)
	if got != "" {
		t.Errorf("explicit stage should be ignored for simple mode: want empty, got %q", got)
	}
}

func TestRuntimeBase(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		plan *ServicePlan
		want string
	}{
		{"nil_plan", nil, ""},
		{"empty_targets", &ServicePlan{}, ""},
		{"nodejs_version", &ServicePlan{Targets: []BootstrapTarget{
			{Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"}},
		}}, "nodejs"},
		{"bun_no_version", &ServicePlan{Targets: []BootstrapTarget{
			{Runtime: RuntimeTarget{DevHostname: "appdev", Type: "bun"}},
		}}, "bun"},
		{"first_target_wins", &ServicePlan{Targets: []BootstrapTarget{
			{Runtime: RuntimeTarget{DevHostname: "appdev", Type: "go@1"}},
			{Runtime: RuntimeTarget{DevHostname: "apidev", Type: "nodejs@22"}},
		}}, "go"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.plan.RuntimeBase(); got != tt.want {
				t.Errorf("RuntimeBase() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDependencyTypes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		plan *ServicePlan
		want []string
	}{
		{"nil_plan", nil, nil},
		{"no_deps", &ServicePlan{Targets: []BootstrapTarget{
			{Runtime: RuntimeTarget{DevHostname: "appdev", Type: "go@1"}},
		}}, nil},
		{"single_dep", &ServicePlan{Targets: []BootstrapTarget{
			{Runtime: RuntimeTarget{DevHostname: "appdev", Type: "go@1"}, Dependencies: []Dependency{
				{Hostname: "db", Type: "postgresql@16", Resolution: "CREATE"},
			}},
		}}, []string{"postgresql@16"}},
		{"deduplicates", &ServicePlan{Targets: []BootstrapTarget{
			{Runtime: RuntimeTarget{DevHostname: "appdev", Type: "go@1"}, Dependencies: []Dependency{
				{Hostname: "db", Type: "postgresql@16", Resolution: "CREATE"},
			}},
			{Runtime: RuntimeTarget{DevHostname: "apidev", Type: "bun@1.4", BootstrapMode: "standard", ExplicitStage: "apistage"}, Dependencies: []Dependency{
				{Hostname: "db", Type: "postgresql@16", Resolution: "SHARED"},
				{Hostname: "cache", Type: "valkey@7.2", Resolution: "CREATE"},
			}},
		}}, []string{"postgresql@16", "valkey@7.2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := tt.plan.DependencyTypes()
			if len(got) != len(tt.want) {
				t.Fatalf("DependencyTypes() = %v, want %v", got, tt.want)
			}
			for i, v := range got {
				if v != tt.want[i] {
					t.Errorf("DependencyTypes()[%d] = %q, want %q", i, v, tt.want[i])
				}
			}
		})
	}
}

// testSchemas is the schema-derived catalog the bootstrap validator now reads
// (replacing the old []platform.ServiceStackType live-API fixture). The embedded
// schema carries every real Zerops type (incl. the ones the old fixture listed:
// nodejs, bun, postgresql, valkey, shared-storage, object-storage), so type
// acceptance is unchanged; a fake type still rejects.
var testSchemas = schema.Embedded()

func TestValidateBootstrapTargets_SingleTarget_Success(t *testing.T) {
	t.Parallel()
	targets := []BootstrapTarget{
		{
			Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
			Dependencies: []Dependency{
				{Hostname: "db", Type: "postgresql@16", Resolution: "CREATE"},
			},
		},
	}
	defaulted, err := ValidateBootstrapTargets(targets, testSchemas, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// db should be defaulted to NON_HA
	if len(defaulted) != 1 || defaulted[0] != "db" {
		t.Errorf("defaulted: want [db], got %v", defaulted)
	}
}

func TestValidateBootstrapTargets_EmptyTargets_Allowed(t *testing.T) {
	t.Parallel()
	defaulted, err := ValidateBootstrapTargets(nil, testSchemas, nil)
	if err != nil {
		t.Fatalf("empty targets should be allowed (managed-only): %v", err)
	}
	if len(defaulted) != 0 {
		t.Errorf("defaulted should be empty for nil targets, got %v", defaulted)
	}
}

func TestValidateBootstrapTargets_InvalidHostname_Error(t *testing.T) {
	t.Parallel()
	targets := []BootstrapTarget{
		{Runtime: RuntimeTarget{DevHostname: "my-app", Type: "nodejs@22"}},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
	if err == nil {
		t.Fatal("expected error for invalid hostname")
	}
	if !strings.Contains(err.Error(), "invalid hostname") {
		t.Errorf("error %q should contain 'invalid hostname'", err.Error())
	}
}

func TestValidateBootstrapTargets_StageHostnameOverflow_Error(t *testing.T) {
	t.Parallel()
	// Explicit stage hostname of 41 chars exceeds the 40-char platform limit.
	over := strings.Repeat("a", 41)
	targets := []BootstrapTarget{
		{Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: over}},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
	if err == nil {
		t.Fatal("expected error for stage hostname overflow")
	}
	if !strings.Contains(err.Error(), "stageHostname") {
		t.Errorf("error %q should mention stageHostname", err.Error())
	}
}

func TestValidateBootstrapTargets_ExplicitStage_NoDevSuffix(t *testing.T) {
	t.Parallel()
	// Hostname "zmon" doesn't end in "dev" but explicit stageHostname is provided.
	targets := []BootstrapTarget{
		{Runtime: RuntimeTarget{DevHostname: "zmon", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "zmonstage"}},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
	if err != nil {
		t.Fatalf("explicit stageHostname should allow non-dev hostnames: %v", err)
	}
}

func TestValidateBootstrapTargets_ExplicitStage_InvalidHostname(t *testing.T) {
	t.Parallel()
	// Explicit stage with invalid hostname should fail validation.
	targets := []BootstrapTarget{
		{Runtime: RuntimeTarget{DevHostname: "zmon", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "INVALID-STAGE"}},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
	if err == nil {
		t.Fatal("expected error for invalid explicit stage hostname")
	}
}

func TestValidateBootstrapTargets_NoDevSuffix_NoExplicit_Error(t *testing.T) {
	t.Parallel()
	// Standard mode without dev suffix AND without explicit stage should fail.
	targets := []BootstrapTarget{
		{Runtime: RuntimeTarget{DevHostname: "zmon", Type: "nodejs@22", BootstrapMode: "standard"}},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
	if err == nil {
		t.Fatal("expected error: standard mode with no dev suffix and no explicit stage")
	}
	if !strings.Contains(err.Error(), "stageHostname") {
		t.Errorf("error should mention stageHostname field: %v", err)
	}
}

func TestValidateBootstrapTargets_StorageExcluded_FromEnvCheck(t *testing.T) {
	t.Parallel()
	// shared-storage is a managed storage type — should not require env var checks.
	targets := []BootstrapTarget{
		{
			Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
			Dependencies: []Dependency{
				{Hostname: "files", Type: "shared-storage", Resolution: "CREATE"},
			},
		},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateBootstrapTargets_LocalStorageSingle_Accepted(t *testing.T) {
	t.Parallel()
	schemas := &schema.Schemas{ImportYml: &schema.ImportYmlSchema{ServiceTypes: []string{
		"alpine/nodejs@22", "local-storage:single@1",
	}}}
	targets := []BootstrapTarget{{
		Runtime: RuntimeTarget{DevHostname: "app", Type: "alpine/nodejs@22", BootstrapMode: "simple"},
		Dependencies: []Dependency{{
			Hostname: "data", Type: "local-storage:single@1", Resolution: "CREATE",
		}},
	}}
	if _, err := ValidateBootstrapTargets(targets, schemas, nil); err != nil {
		t.Fatalf("exact Local Storage dependency should validate: %v", err)
	}
}

func TestValidateBootstrapTargets_SharedResolution_Success(t *testing.T) {
	t.Parallel()
	// Two targets both reference "db" — the second with SHARED resolution.
	targets := []BootstrapTarget{
		{
			Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
			Dependencies: []Dependency{
				{Hostname: "db", Type: "postgresql@16", Resolution: "CREATE"},
			},
		},
		{
			Runtime: RuntimeTarget{DevHostname: "apidev", Type: "bun@1.4", BootstrapMode: "standard", ExplicitStage: "apistage"},
			Dependencies: []Dependency{
				{Hostname: "db", Type: "postgresql@16", Resolution: "SHARED"},
			},
		},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestValidateBootstrapTargets_SharedResolution_AdoptOnly_Success pins
// A maintainer's Laravel-showcase scenario: 4 adopt targets share live managed
// deps (db / redis / search / storage). Every target is IsExisting=true
// so no CREATE exists to anchor SHARED. Pre-fix the validator rejected
// every workerstage SHARED dep with "SHARED resolution requires another
// target to CREATE it" — 4 false positives that blocked the entire
// adopt flow. Post-fix EXISTS counts as a SHARED anchor (the live
// service IS the source of truth; another target asserting EXISTS
// means it's been verified live), so workerstage's SHARED deps land
// against appdev's EXISTS declarations.
func TestValidateBootstrapTargets_SharedResolution_AdoptOnly_Success(t *testing.T) {
	t.Parallel()
	liveServices := []platform.ServiceStack{
		{Name: "appdev", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		{Name: "appstage", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		{Name: "workerstage", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		{Name: "db", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "postgresql@16"}},
		{Name: "redis", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "valkey@7.2"}},
	}
	targets := []BootstrapTarget{
		{
			// Adopted dev/stage pair anchors EXISTS for db + redis.
			Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage", IsExisting: true},
			Dependencies: []Dependency{
				{Hostname: "db", Type: "postgresql@16", Resolution: "EXISTS"},
				{Hostname: "redis", Type: "valkey@7.2", Resolution: "EXISTS"},
			},
		},
		{
			// Adopted worker SHARES the deps — pre-fix this branch failed
			// because validator demanded CREATE for SHARED anchors.
			Runtime: RuntimeTarget{DevHostname: "workerstage", Type: "nodejs@22", BootstrapMode: "dev", IsExisting: true},
			Dependencies: []Dependency{
				{Hostname: "db", Type: "postgresql@16", Resolution: "SHARED"},
				{Hostname: "redis", Type: "valkey@7.2", Resolution: "SHARED"},
			},
		},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, liveServices)
	if err != nil {
		t.Fatalf("unexpected error for adopt-only plan with SHARED deps: %v", err)
	}
}

func TestValidateBootstrapTargets_SharedResolution_NoCreate_Error(t *testing.T) {
	t.Parallel()
	// SHARED dep references "db" but no target has CREATE for it.
	targets := []BootstrapTarget{
		{
			Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
			Dependencies: []Dependency{
				{Hostname: "db", Type: "postgresql@16", Resolution: "SHARED"},
			},
		},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
	if err == nil {
		t.Fatal("expected error for SHARED without CREATE")
	}
	if !strings.Contains(err.Error(), "SHARED") {
		t.Errorf("error %q should mention SHARED", err.Error())
	}
}

func TestValidateBootstrapTargets_CreateServiceExists_Error(t *testing.T) {
	t.Parallel()
	liveServices := []platform.ServiceStack{
		{Name: "db", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "postgresql@16"}},
	}
	targets := []BootstrapTarget{
		{
			Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
			Dependencies: []Dependency{
				{Hostname: "db", Type: "postgresql@16", Resolution: "CREATE"},
			},
		},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, liveServices)
	if err == nil {
		t.Fatal("expected error for CREATE on existing service")
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Errorf("error %q should mention 'already exists'", err.Error())
	}
}

func TestValidateBootstrapTargets_ExistsServiceMissing_Error(t *testing.T) {
	t.Parallel()
	targets := []BootstrapTarget{
		{
			Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
			Dependencies: []Dependency{
				{Hostname: "db", Type: "postgresql@16", Resolution: "EXISTS"},
			},
		},
	}
	// Empty live services — db doesn't exist.
	_, err := ValidateBootstrapTargets(targets, testSchemas, []platform.ServiceStack{})
	if err == nil {
		t.Fatal("expected error for EXISTS on missing service")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("error %q should mention 'not found'", err.Error())
	}
}

func TestValidateBootstrapTargets_SimpleMode_NoStage(t *testing.T) {
	t.Parallel()
	targets := []BootstrapTarget{
		{
			Runtime: RuntimeTarget{DevHostname: "myapp", Type: "nodejs@22", BootstrapMode: "simple"},
		},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
	if err != nil {
		t.Fatalf("unexpected error for simple mode: %v", err)
	}
}

func TestValidateBootstrapTargets_DevMode_NoStage(t *testing.T) {
	t.Parallel()
	targets := []BootstrapTarget{
		{
			Runtime: RuntimeTarget{DevHostname: "myappdev", Type: "nodejs@22", BootstrapMode: "dev"},
		},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
	if err != nil {
		t.Fatalf("unexpected error for dev mode: %v", err)
	}
}

func TestValidateBootstrapTargets_MixedModes_Valid(t *testing.T) {
	t.Parallel()
	targets := []BootstrapTarget{
		{Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"}}, // standard (default)
		{Runtime: RuntimeTarget{DevHostname: "frontend", Type: "bun@1.4", BootstrapMode: "simple"}},                              // simple
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
	if err != nil {
		t.Fatalf("unexpected error for mixed modes: %v", err)
	}
}

func TestValidateBootstrapTargets_DuplicateHostname_Error(t *testing.T) {
	t.Parallel()
	targets := []BootstrapTarget{
		{
			Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
			Dependencies: []Dependency{
				{Hostname: "db", Type: "postgresql@16", Resolution: "CREATE"},
				{Hostname: "db", Type: "valkey@7.2", Resolution: "CREATE"},
			},
		},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
	if err == nil {
		t.Fatal("expected error for duplicate hostname in dependencies")
	}
	if !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("error %q should mention 'duplicate'", err.Error())
	}
}

func TestValidateBootstrapTargets_UnknownType_Error(t *testing.T) {
	t.Parallel()
	// A genuinely non-existent type — must be absent from the real embedded
	// schema (python@3.12, used pre-migration, IS a real type and only looked
	// "unknown" relative to the old hand-rolled fixture).
	targets := []BootstrapTarget{
		{Runtime: RuntimeTarget{DevHostname: "appdev", Type: "definitelynotreal@9.9", BootstrapMode: "dev"}},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
	if err == nil {
		t.Fatal("expected error for unknown type")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("error %q should mention 'not found'", err.Error())
	}
}

func TestValidateBootstrapTargets_CaseInsensitiveResolution(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		resolution string
		wantUpper  string
	}{
		{"lowercase_create", "create", "CREATE"},
		{"mixed_case_exists", "Exists", "EXISTS"},
		{"lowercase_shared", "shared", "SHARED"},
		{"already_uppercase", "CREATE", "CREATE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// Two targets so SHARED has a CREATE to reference.
			targets := []BootstrapTarget{
				{
					Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
					Dependencies: []Dependency{
						{Hostname: "db", Type: "postgresql@16", Resolution: "CREATE"},
					},
				},
				{
					Runtime: RuntimeTarget{DevHostname: "apidev", Type: "bun@1.4", BootstrapMode: "standard", ExplicitStage: "apistage"},
					Dependencies: []Dependency{
						{Hostname: "db", Type: "postgresql@16", Resolution: tt.resolution},
					},
				},
			}
			_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			got := targets[1].Dependencies[0].Resolution
			if got != tt.wantUpper {
				t.Errorf("resolution: want %q, got %q", tt.wantUpper, got)
			}
		})
	}
}

func TestValidateBootstrapTargets_CaseInsensitiveMode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		mode      string
		wantUpper string
	}{
		{"lowercase_ha", "ha", "HA"},
		{"mixed_case_non_ha", "non_ha", "NON_HA"},
		{"already_uppercase", "HA", "HA"},
		{"single_variant_word", "single", "NON_HA"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			targets := []BootstrapTarget{
				{
					Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
					Dependencies: []Dependency{
						{Hostname: "db", Type: "postgresql@16", Resolution: "CREATE", Mode: tt.mode},
					},
				},
			}
			_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			got := targets[0].Dependencies[0].Mode
			if got != tt.wantUpper {
				t.Errorf("mode: want %q, got %q", tt.wantUpper, got)
			}
		})
	}
}

func TestValidateBootstrapTargets_ManagedModeDefault_NON_HA(t *testing.T) {
	t.Parallel()
	targets := []BootstrapTarget{
		{
			Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
			Dependencies: []Dependency{
				{Hostname: "db", Type: "postgresql@16", Resolution: "CREATE"},
				{Hostname: "cache", Type: "valkey@7.2", Mode: "HA", Resolution: "CREATE"},
				{Hostname: "storage", Type: "object-storage", Resolution: "CREATE"},
			},
		},
	}
	defaulted, err := ValidateBootstrapTargets(targets, testSchemas, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// db should be defaulted, cache should not (already has HA).
	if len(defaulted) != 1 || defaulted[0] != "db" {
		t.Errorf("defaulted: want [db], got %v", defaulted)
	}
	// Verify mode was set.
	if targets[0].Dependencies[0].Mode != "NON_HA" {
		t.Errorf("db mode: want NON_HA, got %q", targets[0].Dependencies[0].Mode)
	}
	// Object storage takes no mode: the import refuses one.
	if got := targets[0].Dependencies[2].Mode; got != "" {
		t.Errorf("storage mode: want none, got %q", got)
	}
}

func TestIsAllExisting(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		plan *ServicePlan
		want bool
	}{
		{"nil_plan", nil, false},
		{"empty_targets", &ServicePlan{}, false},
		{"all_existing_all_exists", &ServicePlan{Targets: []BootstrapTarget{
			{
				Runtime:      RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", IsExisting: true},
				Dependencies: []Dependency{{Hostname: "db", Type: "postgresql@16", Resolution: "EXISTS"}},
			},
		}}, true},
		{"mixed_existing_and_new", &ServicePlan{Targets: []BootstrapTarget{
			{Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", IsExisting: true}},
			{Runtime: RuntimeTarget{DevHostname: "apidev", Type: "go@1", IsExisting: false}},
		}}, false},
		{"existing_runtime_create_dep", &ServicePlan{Targets: []BootstrapTarget{
			{
				Runtime:      RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", IsExisting: true},
				Dependencies: []Dependency{{Hostname: "db", Type: "postgresql@16", Resolution: "CREATE"}},
			},
		}}, false},
		{"existing_runtime_shared_dep", &ServicePlan{Targets: []BootstrapTarget{
			{
				Runtime:      RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", IsExisting: true},
				Dependencies: []Dependency{{Hostname: "db", Type: "postgresql@16", Resolution: "SHARED"}},
			},
		}}, false},
		{"existing_no_deps", &ServicePlan{Targets: []BootstrapTarget{
			{Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", IsExisting: true}},
		}}, true},
		{"multiple_existing_multiple_exists_deps", &ServicePlan{Targets: []BootstrapTarget{
			{
				Runtime:      RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", IsExisting: true},
				Dependencies: []Dependency{{Hostname: "db", Type: "postgresql@16", Resolution: "EXISTS"}},
			},
			{
				Runtime:      RuntimeTarget{DevHostname: "apidev", Type: "go@1", IsExisting: true},
				Dependencies: []Dependency{{Hostname: "db", Type: "postgresql@16", Resolution: "EXISTS"}},
			},
		}}, true},
		{"new_runtime_no_deps", &ServicePlan{Targets: []BootstrapTarget{
			{Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", IsExisting: false}},
		}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := tt.plan.IsAllExisting()
			if got != tt.want {
				t.Errorf("IsAllExisting() = %v, want %v", got, tt.want)
			}
		})
	}
}

// RED phase test: ValidateBootstrapTargets should allow empty targets (managed-only projects)
func TestValidateBootstrapTargets_ManagedOnlyEmptyTargets(t *testing.T) {
	t.Parallel()
	// Managed-only project: zero runtime targets, only managed dependencies
	targets := []BootstrapTarget{}
	defaulted, err := ValidateBootstrapTargets(targets, testSchemas, nil)

	if err != nil {
		t.Fatalf("ValidateBootstrapTargets with empty targets should not error: %v", err)
	}
	if len(defaulted) != 0 {
		t.Errorf("defaulted list should be empty for empty targets, got %d entries", len(defaulted))
	}
}

// P5': classic plan (isExisting=false) naming an already-live runtime
// hostname must fail early at plan-commit with a diagnostic that points
// at the adopt alternative.
func TestValidateBootstrapTargets_ClassicWithLiveRuntime_Rejected(t *testing.T) {
	t.Parallel()
	targets := []BootstrapTarget{
		{
			Runtime: RuntimeTarget{
				DevHostname:   "fizzydev",
				Type:          "nodejs@22",
				BootstrapMode: "standard",
				ExplicitStage: "fizzystage",
			},
		},
	}
	live := []platform.ServiceStack{
		{Name: "fizzydev", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, live)
	if err == nil {
		t.Fatal("expected error when classic plan hostname collides with live service")
	}
	for _, needle := range []string{"fizzydev", "exists", "adopt"} {
		if !strings.Contains(err.Error(), needle) {
			t.Errorf("error missing %q: %v", needle, err)
		}
	}
}

// P5': adopt plan (isExisting=true) referring to a non-existent runtime
// is rejected symmetrically.
func TestValidateBootstrapTargets_AdoptWithMissingRuntime_Rejected(t *testing.T) {
	t.Parallel()
	targets := []BootstrapTarget{
		{
			Runtime: RuntimeTarget{
				DevHostname:   "fizzydev",
				Type:          "nodejs@22",
				BootstrapMode: "standard",
				IsExisting:    true,
				ExplicitStage: "fizzystage",
			},
		},
	}
	// Non-nil live set with a different hostname — triggers the
	// "isExisting but not found" branch. A nil live set would skip the
	// collision check entirely (used by test fixtures that don't care).
	live := []platform.ServiceStack{
		{Name: "other", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, live)
	if err == nil {
		t.Fatal("expected error when adopt plan hostname is not live")
	}
	for _, needle := range []string{"fizzydev", "isExisting", "not found"} {
		if !strings.Contains(err.Error(), needle) {
			t.Errorf("error missing %q: %v", needle, err)
		}
	}
}

// P5': stage hostname collision in a classic standard-mode plan follows
// the same rule as the dev hostname.
func TestValidateBootstrapTargets_ClassicWithLiveStage_Rejected(t *testing.T) {
	t.Parallel()
	targets := []BootstrapTarget{
		{
			Runtime: RuntimeTarget{
				DevHostname:   "appdev",
				Type:          "nodejs@22",
				BootstrapMode: "standard",
				ExplicitStage: "appstage",
			},
		},
	}
	live := []platform.ServiceStack{
		{Name: "appstage", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, live)
	if err == nil {
		t.Fatal("expected error when classic plan stage hostname collides with live service")
	}
	for _, needle := range []string{"appstage", "exists", "adopt"} {
		if !strings.Contains(err.Error(), needle) {
			t.Errorf("error missing %q: %v", needle, err)
		}
	}
}

// P5': happy path — classic plan, hostnames not live, validation passes.
func TestValidateBootstrapTargets_ClassicGreenfield_Success(t *testing.T) {
	t.Parallel()
	targets := []BootstrapTarget{
		{
			Runtime: RuntimeTarget{
				DevHostname:   "appdev",
				Type:          "nodejs@22",
				BootstrapMode: "standard",
				ExplicitStage: "appstage",
			},
		},
	}
	live := []platform.ServiceStack{} // empty — greenfield
	_, err := ValidateBootstrapTargets(targets, testSchemas, live)
	if err != nil {
		t.Fatalf("greenfield classic plan must pass: %v", err)
	}
}

// Phase 1.2 — Custom UnmarshalJSON hard-rejects flattened RuntimeTarget fields.
//
// json.Unmarshal silently drops unknown top-level keys. Without an explicit
// reject, an agent submitting `{"runtime":{...},"bootstrapMode":"dev"}` gets
// the mode silently dropped, the validator then defaults to standard, and
// the agent sees a confusing "standard mode requires explicit stageHostname"
// error. The Unmarshal hook fails fast with an actionable diagnostic.

func TestBootstrapTarget_UnmarshalJSON_RejectsFlattenedBootstrapMode(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"runtime":{"devHostname":"appdev","type":"go@1"},"bootstrapMode":"dev"}`)
	var target BootstrapTarget
	err := target.UnmarshalJSON(raw)
	if err == nil {
		t.Fatal("expected error for flattened bootstrapMode, got nil")
	}
	if !strings.Contains(err.Error(), "bootstrapMode") || !strings.Contains(err.Error(), "runtime") {
		t.Errorf("error must name field + nesting target: %v", err)
	}
}

func TestBootstrapTarget_UnmarshalJSON_RejectsFlattenedStageHostname(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"runtime":{"devHostname":"appdev","type":"go@1","bootstrapMode":"standard"},"stageHostname":"appstage"}`)
	var target BootstrapTarget
	err := target.UnmarshalJSON(raw)
	if err == nil {
		t.Fatal("expected error for flattened stageHostname, got nil")
	}
	if !strings.Contains(err.Error(), "stageHostname") {
		t.Errorf("error must name flattened field: %v", err)
	}
}

func TestBootstrapTarget_UnmarshalJSON_RejectsFlattenedDevHostname(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"devHostname":"appdev","type":"go@1","bootstrapMode":"dev"}`)
	var target BootstrapTarget
	err := target.UnmarshalJSON(raw)
	if err == nil {
		t.Fatal("expected error for flattened devHostname, got nil")
	}
	if !strings.Contains(err.Error(), "devHostname") {
		t.Errorf("error must name flattened field: %v", err)
	}
}

func TestBootstrapTarget_UnmarshalJSON_AcceptsCorrectlyNestedShape(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"runtime":{"devHostname":"appdev","type":"go@1","bootstrapMode":"dev"}}`)
	var target BootstrapTarget
	if err := target.UnmarshalJSON(raw); err != nil {
		t.Fatalf("correctly nested shape must parse cleanly: %v", err)
	}
	if target.Runtime.DevHostname != "appdev" {
		t.Errorf("DevHostname: want appdev, got %q", target.Runtime.DevHostname)
	}
	if target.Runtime.BootstrapMode != "dev" {
		t.Errorf("BootstrapMode: want dev, got %q", target.Runtime.BootstrapMode)
	}
}

func TestBootstrapTarget_UnmarshalJSON_AcceptsStandardWithStage(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"runtime":{"devHostname":"appdev","stageHostname":"appstage","type":"go@1","bootstrapMode":"standard"},"dependencies":[]}`)
	var target BootstrapTarget
	if err := target.UnmarshalJSON(raw); err != nil {
		t.Fatalf("standard+stage shape must parse cleanly: %v", err)
	}
	if target.Runtime.ExplicitStage != "appstage" {
		t.Errorf("ExplicitStage: want appstage, got %q", target.Runtime.ExplicitStage)
	}
}

// Phase 2 — error message returns the complete corrected target so the
// agent can paste-and-resend instead of hand-reconstructing the nested
// shape from a one-field example.
func TestBootstrapTarget_UnmarshalJSON_ErrorReturnsCorrectedNestedJSON(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"devHostname":"appdev","stageHostname":"appstage","type":"go@1","bootstrapMode":"standard","dependencies":[{"hostname":"db","type":"postgresql@18","resolution":"CREATE"}]}`)
	var target BootstrapTarget
	err := target.UnmarshalJSON(raw)
	if err == nil {
		t.Fatal("expected error for fully-flattened target, got nil")
	}
	msg := err.Error()
	// Every leaked field name appears in the diagnostic.
	for _, field := range []string{"devHostname", "stageHostname", "type", "bootstrapMode"} {
		if !strings.Contains(msg, field) {
			t.Errorf("error must name leaked field %q: %v", field, err)
		}
	}
	// The corrected JSON literal is present (pretty-printed) so the agent pastes verbatim.
	for _, want := range []string{`"runtime":`, `"devHostname": "appdev"`, `"bootstrapMode": "standard"`, `"stageHostname": "appstage"`, `"dependencies":`} {
		if !strings.Contains(msg, want) {
			t.Errorf("error must include corrected JSON literal %q:\n%s", want, msg)
		}
	}
}

// When nested runtime already carries a key AND the flat sibling differs,
// the corrected output preserves the nested value (agent's considered intent;
// the flat copy is the bug).
func TestBootstrapTarget_UnmarshalJSON_NestedAndFlat_NestedWins(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"runtime":{"devHostname":"appdev","type":"go@1","bootstrapMode":"dev"},"bootstrapMode":"standard"}`)
	var target BootstrapTarget
	err := target.UnmarshalJSON(raw)
	if err == nil {
		t.Fatal("expected error for flat+nested duplicate, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, `"bootstrapMode": "dev"`) {
		t.Errorf("nested value must win over flat duplicate:\n%s", msg)
	}
	if strings.Contains(msg, `"bootstrapMode": "standard"`) {
		t.Errorf("flat duplicate must NOT appear in corrected JSON:\n%s", msg)
	}
}

// Phase 1.3 — bootstrapMode is required (no empty→standard default).
//
// Codex's structural fix to the default-is-standard trap: empty mode is
// rejected with an enum hint instead of silently resolving to standard
// (which then fails the missing-stage check with a misleading error).

func TestValidateBootstrapTargets_EmptyMode_RejectsWithEnumHint(t *testing.T) {
	t.Parallel()
	targets := []BootstrapTarget{
		{Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22"}},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
	if err == nil {
		t.Fatal("expected error for empty bootstrapMode, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "bootstrapMode") {
		t.Errorf("error must mention bootstrapMode: %v", err)
	}
	if !strings.Contains(msg, "required") {
		t.Errorf("error must say required: %v", err)
	}
	if !strings.Contains(msg, "dev") || !strings.Contains(msg, "simple") || !strings.Contains(msg, "standard") {
		t.Errorf("error must enumerate valid modes (dev, simple, standard): %v", err)
	}
}

func TestValidateBootstrapTargets_StandardWithoutStage_HasActionableSuggestion(t *testing.T) {
	t.Parallel()
	targets := []BootstrapTarget{
		{Runtime: RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard"}},
	}
	_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
	if err == nil {
		t.Fatal("expected error for standard without stageHostname, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "stageHostname") {
		t.Errorf("error must mention stageHostname: %v", err)
	}
	if !strings.Contains(msg, `bootstrapMode="dev"`) && !strings.Contains(msg, "bootstrapMode=dev") {
		t.Errorf("error must hint at dev mode alternative: %v", err)
	}
}

// TestValidatePlan_PublicAccess_Table pins PA-6: the plan's publicAccess
// field accepts "", "auto", "subdomain", "none" — "domain" is DERIVED-only
// (adopt sets it from observed domains; an agent-authored plan can never
// request it), so both "domain" and any other bogus value are rejected with
// the allowed set named in the message.
func TestValidatePlan_PublicAccess_Table(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{"empty_accepted", "", false},
		{"auto_accepted", "auto", false},
		{"subdomain_accepted", "subdomain", false},
		{"none_accepted", "none", false},
		{"domain_rejected_derive_only", "domain", true},
		{"bogus_rejected", "public", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			targets := []BootstrapTarget{
				{Runtime: RuntimeTarget{DevHostname: "myapp", Type: "nodejs@22", BootstrapMode: "dev", PublicAccess: tt.value}},
			}
			_, err := ValidateBootstrapTargets(targets, testSchemas, nil)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("publicAccess %q: expected error, got nil", tt.value)
				}
				msg := err.Error()
				for _, want := range []string{"auto", "subdomain", "none"} {
					if !strings.Contains(msg, want) {
						t.Errorf("publicAccess %q: error must enumerate allowed set (missing %q): %v", tt.value, want, err)
					}
				}
			} else if err != nil {
				t.Fatalf("publicAccess %q: unexpected error: %v", tt.value, err)
			}
		})
	}
}

// Spec: spec-workflows.md §8 PS-5. A pool is infrastructure an app uses, not
// the app; the refusal comes before the catalog check so it holds whether or
// not the live catalog lists the type.
func TestValidateBootstrapTargets_PoolAsRuntime_Refused(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		target  RuntimeTarget
		schemas *schema.Schemas
	}{
		{"swarm dev type", RuntimeTarget{DevHostname: "pool", Type: "swarm@1", BootstrapMode: "simple"}, testSchemas},
		{"swarm-vm dev type", RuntimeTarget{DevHostname: "pool", Type: "swarm-vm@1", BootstrapMode: "simple"}, testSchemas},
		{"swarm with nil catalog", RuntimeTarget{DevHostname: "pool", Type: "swarm@1", BootstrapMode: "simple"}, nil},
		{"swarm as stage type", RuntimeTarget{DevHostname: "app", Type: "nodejs@22", StageType: "swarm@1", BootstrapMode: "standard", ExplicitStage: "appstage"}, testSchemas},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := ValidateBootstrapTargets([]BootstrapTarget{{Runtime: tt.target}}, tt.schemas, nil)
			if err == nil {
				t.Fatal("a Swarm pool as a bootstrap runtime target must be refused")
			}
			for _, want := range []string{"Swarm pool", "not an app runtime", "infrastructure"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q missing guidance %q", err.Error(), want)
				}
			}
		})
	}
}

// Spec: spec-workflows.md §8 PS-5. A Zerops Box hosts sandboxes; like a pool
// it is infrastructure an app uses, never the app's runtime.
func TestValidateBootstrapTargets_SandboxAsRuntime_Refused(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		target  RuntimeTarget
		schemas *schema.Schemas
	}{
		{"zbox dev type", RuntimeTarget{DevHostname: "box", Type: "ubuntu/zbox@1", BootstrapMode: "simple"}, testSchemas},
		{"bare zbox dev type", RuntimeTarget{DevHostname: "box", Type: "zbox@1", BootstrapMode: "simple"}, testSchemas},
		{"zbox with nil catalog", RuntimeTarget{DevHostname: "box", Type: "ubuntu/zbox@1", BootstrapMode: "simple"}, nil},
		{"zbox as stage type", RuntimeTarget{DevHostname: "app", Type: "nodejs@22", StageType: "ubuntu/zbox@1", BootstrapMode: "standard", ExplicitStage: "appstage"}, testSchemas},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := ValidateBootstrapTargets([]BootstrapTarget{{Runtime: tt.target}}, tt.schemas, nil)
			if err == nil {
				t.Fatal("a Zerops Box as a bootstrap runtime target must be refused")
			}
			for _, want := range []string{"Zerops Box", "not an app runtime", "infrastructure"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q missing guidance %q", err.Error(), want)
				}
			}
		})
	}
}

// Spec: spec-workflows.md §8 PS-2. An adopt plan names services that exist,
// and the plan's own type for them proves nothing: a pool or a Box the project
// runs, named as an existing dev half, stage or further dev service of a code
// volume with a runtime type written in the plan, is refused by its LIVE type —
// never recorded as a half of a pair.
func TestValidateBootstrapTargets_ExistingPoolOrBoxByLiveType_Refused(t *testing.T) {
	t.Parallel()
	live := []platform.ServiceStack{
		{Name: "appdev", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		{Name: "appstage", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		{Name: "apppool", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}},
		{Name: "box", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "zbox@1"}},
		{Name: "vol", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "local-storage@1"}},
	}
	tests := []struct {
		name   string
		target RuntimeTarget
		want   []string
	}{
		{"a pool as the existing stage", RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "apppool", IsExisting: true},
			[]string{`"apppool"`, "swarm@1", "Swarm pool"}},
		{"a Box as the existing dev half", RuntimeTarget{DevHostname: "box", Type: "nodejs@22", BootstrapMode: "dev", IsExisting: true},
			[]string{`"box"`, "zbox@1", "Zerops Box"}},
		{"a pool as one of several existing stages", RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", IsExisting: true,
			Stages: []topology.StageRef{{Hostname: "appstage", SetupName: "prod"}, {Hostname: "apppool", SetupName: "pool"}}},
			[]string{`"apppool"`, "Swarm pool"}},
		{"a pool as a code volume's further dev service", RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "dev", IsExisting: true,
			CodeVolume: &topology.CodeVolume{Hostname: "vol", MountPath: "/var/www/ws", DevServices: []topology.DevServiceRef{{Hostname: "apppool", SetupName: "pool"}}}},
			[]string{`"apppool"`, "Swarm pool"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := ValidateBootstrapTargets([]BootstrapTarget{{Runtime: tt.target}}, nil, live)
			if err == nil {
				t.Fatal("an existing pool or Box adopted as a half of a pair must be refused by its live type")
			}
			for _, want := range append(tt.want, "infrastructure") {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q missing %q", err.Error(), want)
				}
			}
		})
	}
	// A pair whose halves are runtimes passes as before.
	ok := RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage", IsExisting: true}
	if _, err := ValidateBootstrapTargets([]BootstrapTarget{{Runtime: ok}}, nil, live); err != nil {
		t.Fatalf("an existing runtime pair: %v", err)
	}
}

// Spec: spec-workflows.md §8 PS-2, PS-5. A Swarm pool is never a dependency
// of a runtime, whatever the route: adopt and a mode-switch re-bootstrap
// (both pass the live listing), or classic (no listing, so the plan's own
// type is all there is). A13 on the eval farm: an agent re-bootstrapping an
// adopted app into simple mode listed the project's pool `sandbox` (swarm@1)
// as an EXISTS dependency, and the plan was taken. The refusal names the
// service and the way forward — leave the pool out of the plan — and holds
// whether or not the catalog lists the type. A pool written down as another
// type is refused by its live type, as PS-2 does for a half of a pair.
func TestValidateBootstrapTargets_PoolAsDependency_Refused(t *testing.T) {
	t.Parallel()
	live := []platform.ServiceStack{
		{Name: "app", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		{Name: "worker", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		{Name: "sandbox", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}},
	}
	existingApp := RuntimeTarget{DevHostname: "app", Type: "nodejs@22", BootstrapMode: "simple", IsExisting: true}
	newApp := RuntimeTarget{DevHostname: "app", Type: "nodejs@22", BootstrapMode: "simple"}
	tests := []struct {
		name    string
		targets []BootstrapTarget
		schemas *schema.Schemas
		live    []platform.ServiceStack
	}{
		{"the project's pool as an EXISTS dependency of a mode switch (A13)",
			[]BootstrapTarget{{Runtime: existingApp, Dependencies: []Dependency{{Hostname: "sandbox", Type: "swarm@1", Resolution: "EXISTS"}}}}, nil, live},
		{"the same plan on the classic route, which reads no live listing",
			[]BootstrapTarget{{Runtime: existingApp, Dependencies: []Dependency{{Hostname: "sandbox", Type: "swarm@1", Resolution: "EXISTS"}}}}, nil, nil},
		{"a pool created beside a new runtime",
			[]BootstrapTarget{{Runtime: newApp, Dependencies: []Dependency{{Hostname: "sandbox", Type: "swarm@1", Resolution: "CREATE"}}}}, testSchemas, nil},
		{"a swarm-vm pool with no catalog",
			[]BootstrapTarget{{Runtime: newApp, Dependencies: []Dependency{{Hostname: "sandbox", Type: "swarm-vm@1", Resolution: "create"}}}}, nil, nil},
		{"the project's pool written down as a managed type",
			[]BootstrapTarget{{Runtime: existingApp, Dependencies: []Dependency{{Hostname: "sandbox", Type: "valkey@7.2", Resolution: "EXISTS"}}}}, nil, live},
		{"the project's pool shared by a second runtime",
			[]BootstrapTarget{
				{Runtime: existingApp, Dependencies: []Dependency{{Hostname: "sandbox", Type: "swarm@1", Resolution: "EXISTS"}}},
				{Runtime: RuntimeTarget{DevHostname: "worker", Type: "nodejs@22", BootstrapMode: "simple", IsExisting: true},
					Dependencies: []Dependency{{Hostname: "sandbox", Type: "swarm@1", Resolution: "SHARED"}}},
			}, nil, live},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := ValidateBootstrapTargets(tt.targets, tt.schemas, tt.live)
			if err == nil {
				t.Fatal("a Swarm pool named as a dependency of a runtime must be refused")
			}
			for _, want := range []string{`dependency "sandbox"`, "Swarm pool", "never a dependency of a runtime", "leave it out of the plan", "stays as it is", "zerops_lease"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q missing %q", err.Error(), want)
				}
			}
			if strings.Contains(err.Error(), "not found in available service types") {
				t.Errorf("the pool refusal must come before the catalog check: %q", err.Error())
			}
		})
	}
}

// Spec: spec-workflows.md §8 PS-2, PS-5, PS-15. What A13's agent should have
// sent — the mode switch of an adopted app with the project's pool left out of
// the plan — is taken on every route, and the pool's presence in the project
// refuses nothing by itself. A Zerops Box stays what PS-15 makes it: a
// dependency of the runtime, created beside it or already running.
func TestValidateBootstrapTargets_PoolLeftOutOrBoxDependency_Accepted(t *testing.T) {
	t.Parallel()
	live := []platform.ServiceStack{
		{Name: "app", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		{Name: "sandbox", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}},
		{Name: "box", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "ubuntu/zbox@1"}},
	}
	existingApp := RuntimeTarget{DevHostname: "app", Type: "nodejs@22", BootstrapMode: "simple", IsExisting: true}
	tests := []struct {
		name    string
		targets []BootstrapTarget
		live    []platform.ServiceStack
	}{
		{"mode switch with the pool left out, live listing", []BootstrapTarget{{Runtime: existingApp}}, live},
		{"mode switch with the pool left out, classic route", []BootstrapTarget{{Runtime: existingApp}}, nil},
		{"a Box created beside a new runtime",
			[]BootstrapTarget{{Runtime: RuntimeTarget{DevHostname: "api", Type: "nodejs@22", BootstrapMode: "simple"},
				Dependencies: []Dependency{{Hostname: "sandbox2", Type: "ubuntu/zbox@1", Resolution: "CREATE"}}}}, live},
		{"the project's Box as an EXISTS dependency",
			[]BootstrapTarget{{Runtime: existingApp, Dependencies: []Dependency{{Hostname: "box", Type: "ubuntu/zbox@1", Resolution: "EXISTS"}}}}, live},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ValidateBootstrapTargets(tt.targets, nil, tt.live); err != nil {
				t.Fatalf("plan must be taken: %v", err)
			}
		})
	}
}

// Spec: spec-workflows.md §8 PS-5. A Zerops Box passes the type check whenever
// the schema lists it ACTIVE — as infrastructure the app uses (a dependency),
// since the runtime-target slot refuses it. The "embedded seed" case runs the
// committed seed through the same ACTIVE overlay the server applies, so it
// fails until the seed knows `ubuntu/zbox@1`.
func TestCatalogTypeErrors_ZboxActive_Accepted(t *testing.T) {
	t.Parallel()
	fixture := &schema.Schemas{ImportYml: &schema.ImportYmlSchema{ServiceTypes: []string{
		"alpine/nodejs@22", "ubuntu/zbox@1",
	}}}
	tests := []struct {
		name     string
		schemas  *schema.Schemas
		wantErr  bool
		wantText string
	}{
		{"fixture lists zbox ACTIVE", schema.FilterToActive(fixture, []string{"alpine/nodejs@22", "ubuntu/zbox@1"}), false, ""},
		{"embedded seed knows zbox ACTIVE", schema.FilterToActive(testSchemas, []string{"alpine/nodejs@22", "ubuntu/zbox@1"}), false, ""},
		{"fixture lists zbox but not ACTIVE", schema.FilterToActive(fixture, []string{"alpine/nodejs@22"}), true, "not found in available service types"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			targets := []BootstrapTarget{{
				Runtime:      RuntimeTarget{DevHostname: "app", Type: "alpine/nodejs@22", BootstrapMode: "simple"},
				Dependencies: []Dependency{{Hostname: "sandbox", Type: "ubuntu/zbox@1", Resolution: "CREATE"}},
			}}
			_, err := ValidateBootstrapTargets(targets, tt.schemas, nil)
			switch {
			case tt.wantErr && err == nil:
				t.Fatal("a Box the schema does not list ACTIVE must fail the type check")
			case tt.wantErr && !strings.Contains(err.Error(), tt.wantText):
				t.Fatalf("error %q missing %q", err.Error(), tt.wantText)
			case !tt.wantErr && err != nil:
				t.Fatalf("a Box the schema lists ACTIVE must pass the type check: %v", err)
			}
		})
	}
}
