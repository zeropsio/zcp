// Tests for: plans/analysis/ops.md $ helpers
package ops

import (
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

func TestResolveServiceID(t *testing.T) {
	t.Parallel()

	services := []platform.ServiceStack{
		{ID: "svc-1", Name: "api", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "svc-2", Name: "db", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE")},
	}

	tests := []struct {
		name      string
		services  []platform.ServiceStack
		projectID string
		hostname  string
		wantID    string
		wantErr   string
	}{
		{
			name:      "Found",
			services:  services,
			projectID: "proj-1",
			hostname:  "api",
			wantID:    "svc-1",
		},
		{
			name:      "NotFound",
			services:  services,
			projectID: "proj-1",
			hostname:  "missing",
			wantErr:   platform.ErrServiceNotFound,
		},
		{
			name:      "EmptyList",
			services:  []platform.ServiceStack{},
			projectID: "proj-1",
			hostname:  "api",
			wantErr:   platform.ErrServiceNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			svc, err := FindService(tt.services, tt.hostname)

			if tt.wantErr != "" {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				pe, ok := err.(*platform.PlatformError)
				if !ok {
					t.Fatalf("expected *PlatformError, got %T: %v", err, err)
				}
				if pe.Code != tt.wantErr {
					t.Fatalf("expected code %s, got %s", tt.wantErr, pe.Code)
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if svc.ID != tt.wantID {
				t.Fatalf("expected ID %s, got %s", tt.wantID, svc.ID)
			}
		})
	}
}

func TestParseSince(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		input     string
		wantDelta time.Duration // expected offset from now (negative)
		wantExact time.Time     // for ISO8601 case
		wantErr   bool
	}{
		{
			name:      "Seconds",
			input:     "30s",
			wantDelta: -30 * time.Second,
		},
		{
			name:      "Seconds_Ninety",
			input:     "90s",
			wantDelta: -90 * time.Second,
		},
		{
			name:      "Minutes",
			input:     "30m",
			wantDelta: -30 * time.Minute,
		},
		{
			name:      "Hours",
			input:     "1h",
			wantDelta: -1 * time.Hour,
		},
		{
			name:      "Days",
			input:     "7d",
			wantDelta: -7 * 24 * time.Hour,
		},
		{
			name:      "ISO8601",
			input:     "2024-01-01T00:00:00Z",
			wantExact: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			name:      "Empty",
			input:     "",
			wantDelta: -1 * time.Hour,
		},
		{
			name:    "Invalid",
			input:   "abc",
			wantErr: true,
		},
		{
			name:    "OutOfRange_Hours",
			input:   "200h",
			wantErr: true,
		},
		{
			name:    "OutOfRange_Minutes",
			input:   "1500m",
			wantErr: true,
		},
		{
			name:    "OutOfRange_Days",
			input:   "31d",
			wantErr: true,
		},
		{
			name:    "Zero_Minutes",
			input:   "0m",
			wantErr: true,
		},
		{
			name:    "Zero_Seconds",
			input:   "0s",
			wantErr: true,
		},
		{
			name:    "OutOfRange_Seconds",
			input:   "100000s",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				expected := time.Now().Add(tt.wantDelta)
				got, err := parseSince(tt.input)

				if tt.wantErr {
					if err == nil {
						t.Fatal("expected error, got nil")
					}
					return
				}

				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				if !tt.wantExact.IsZero() {
					if !got.Equal(tt.wantExact) {
						t.Fatalf("expected %v, got %v", tt.wantExact, got)
					}
					return
				}

				if !got.Equal(expected) {
					t.Fatalf("result %v, want %v", got, expected)
				}
			})
		})
	}
}

// TestParseEnvPairs_RefusalNamesNoValue: a malformed entry is named by its
// place, never by what it holds — an entry without "=" is often a secret
// pasted alone, and the refusal reaches the agent and the person's screen.
func TestParseEnvPairs_RefusalNamesNoValue(t *testing.T) {
	t.Parallel()
	secret := "s3cr3t-" + "value-9f2c41"
	tests := []struct {
		name      string
		input     []string
		wantEntry string
	}{
		{name: "a secret pasted alone", input: []string{secret}, wantEntry: "entry 1"},
		{name: "after good entries", input: []string{"A=1", "B=2", "TOKEN " + secret}, wantEntry: "entry 3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := parseEnvPairs(tt.input)
			pe, ok := err.(*platform.PlatformError)
			if !ok {
				t.Fatalf("expected *PlatformError, got %T: %v", err, err)
			}
			for _, said := range []string{pe.Error(), pe.Message, pe.Suggestion, pe.Diagnostic} {
				if strings.Contains(said, secret) {
					t.Errorf("the refusal repeats the value: %q", said)
				}
			}
			if !strings.Contains(pe.Message, tt.wantEntry) {
				t.Errorf("message = %q, want it to name %s", pe.Message, tt.wantEntry)
			}
		})
	}
}

func TestParseEnvPairs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    []string
		wantKeys []string
		wantVals []string
		wantErr  string
	}{
		{
			name:     "Valid",
			input:    []string{"KEY=value", "K2=v=2"},
			wantKeys: []string{"KEY", "K2"},
			wantVals: []string{"value", "v=2"},
		},
		{
			name:     "EmptyValue",
			input:    []string{"KEY="},
			wantKeys: []string{"KEY"},
			wantVals: []string{""},
		},
		{
			name:    "NoEquals",
			input:   []string{"NOVALUE"},
			wantErr: platform.ErrInvalidEnvFormat,
		},
		{
			name:    "EmptyKey",
			input:   []string{"=value"},
			wantErr: platform.ErrInvalidEnvFormat,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			pairs, err := parseEnvPairs(tt.input)

			if tt.wantErr != "" {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				pe, ok := err.(*platform.PlatformError)
				if !ok {
					t.Fatalf("expected *PlatformError, got %T: %v", err, err)
				}
				if pe.Code != tt.wantErr {
					t.Fatalf("expected code %s, got %s", tt.wantErr, pe.Code)
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(pairs) != len(tt.wantKeys) {
				t.Fatalf("expected %d pairs, got %d", len(tt.wantKeys), len(pairs))
			}

			for i, p := range pairs {
				if p.Key != tt.wantKeys[i] {
					t.Errorf("pair[%d].Key = %q, want %q", i, p.Key, tt.wantKeys[i])
				}
				if p.Value != tt.wantVals[i] {
					t.Errorf("pair[%d].Value = %q, want %q", i, p.Value, tt.wantVals[i])
				}
			}
		})
	}
}

func TestFindServiceByHostname(t *testing.T) {
	t.Parallel()

	services := []platform.ServiceStack{
		{ID: "svc-1", Name: "api"},
		{ID: "svc-2", Name: "db"},
	}

	tests := []struct {
		name     string
		hostname string
		wantID   string
		wantNil  bool
	}{
		{name: "Found", hostname: "api", wantID: "svc-1"},
		{name: "NotFound", hostname: "missing", wantNil: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			svc := findServiceByHostname(services, tt.hostname)

			if tt.wantNil {
				if svc != nil {
					t.Fatalf("expected nil, got %+v", svc)
				}
				return
			}

			if svc == nil {
				t.Fatal("expected non-nil service")
			}
			if svc.ID != tt.wantID {
				t.Fatalf("expected ID %s, got %s", tt.wantID, svc.ID)
			}
		})
	}
}

func TestListHostnames(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		services []platform.ServiceStack
		want     string
	}{
		{
			name:     "Multiple",
			services: []platform.ServiceStack{{Name: "api"}, {Name: "db"}},
			want:     "api, db",
		},
		{
			name:     "Single",
			services: []platform.ServiceStack{{Name: "api"}},
			want:     "api",
		},
		{
			name:     "Empty",
			services: []platform.ServiceStack{},
			want:     "(none)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := ListHostnames(tt.services)
			if got != tt.want {
				t.Fatalf("expected %q, got %q", tt.want, got)
			}
		})
	}
}

func TestEnvVarsToMaps_PlatformInjected(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                string
		envs                []platform.ServiceEnvVar
		wantKeys            []string
		wantPlatformKeys    []string // keys that should have isPlatformInjected: true
		wantNonPlatformKeys []string // keys that should NOT have isPlatformInjected
	}{
		{
			name: "zeropsSubdomain annotated as platform-injected",
			envs: []platform.ServiceEnvVar{
				{ID: "e1", Key: "PORT", Content: "3000"},
				{ID: "e2", Key: "zeropsSubdomain", Content: "https://app-a001-3000.prg1.zerops.app", Type: platform.ServiceEnvSystem},
				{ID: "e3", Key: "HOST", Content: "0.0.0.0"},
			},
			wantKeys:            []string{"PORT", "zeropsSubdomain", "HOST"},
			wantPlatformKeys:    []string{"zeropsSubdomain"},
			wantNonPlatformKeys: []string{"PORT", "HOST"},
		},
		{
			name: "no platform-injected keys present",
			envs: []platform.ServiceEnvVar{
				{ID: "e1", Key: "PORT", Content: "3000"},
				{ID: "e2", Key: "HOST", Content: "0.0.0.0"},
			},
			wantKeys:            []string{"PORT", "HOST"},
			wantNonPlatformKeys: []string{"PORT", "HOST"},
		},
		{
			name:     "empty envs",
			envs:     []platform.ServiceEnvVar{},
			wantKeys: []string{},
		},
		{
			name: "only zeropsSubdomain",
			envs: []platform.ServiceEnvVar{
				{ID: "e1", Key: "zeropsSubdomain", Content: "https://app-a001.prg1.zerops.app", Type: platform.ServiceEnvSystem},
			},
			wantKeys:         []string{"zeropsSubdomain"},
			wantPlatformKeys: []string{"zeropsSubdomain"},
		},
		{
			name: "platform-injected with isReference interaction",
			envs: []platform.ServiceEnvVar{
				{ID: "e1", Key: "DB_URL", Content: "${db_connectionString}"},
				{ID: "e2", Key: "zeropsSubdomain", Content: "https://app-a001.prg1.zerops.app", Type: platform.ServiceEnvSystem},
			},
			wantKeys:            []string{"DB_URL", "zeropsSubdomain"},
			wantPlatformKeys:    []string{"zeropsSubdomain"},
			wantNonPlatformKeys: []string{"DB_URL"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := envVarsToMaps(tt.envs, true, "")
			if len(result) != len(tt.wantKeys) {
				t.Fatalf("expected %d envs, got %d", len(tt.wantKeys), len(result))
			}
			for i, wantKey := range tt.wantKeys {
				if result[i]["key"] != wantKey {
					t.Errorf("env[%d] key = %v, want %s", i, result[i]["key"], wantKey)
				}
			}

			// Build lookup by key for annotation checks
			byKey := make(map[string]map[string]any, len(result))
			for _, m := range result {
				byKey[m["key"].(string)] = m
			}

			for _, key := range tt.wantPlatformKeys {
				m, ok := byKey[key]
				if !ok {
					t.Errorf("expected key %q in result", key)
					continue
				}
				if m["isPlatformInjected"] != true {
					t.Errorf("key %q: expected isPlatformInjected=true, got %v", key, m["isPlatformInjected"])
				}
			}

			for _, key := range tt.wantNonPlatformKeys {
				m, ok := byKey[key]
				if !ok {
					t.Errorf("expected key %q in result", key)
					continue
				}
				if _, has := m["isPlatformInjected"]; has {
					t.Errorf("key %q: should NOT have isPlatformInjected, but it does", key)
				}
			}
		})
	}
}

func TestEnvVarsToMaps_KeysOnly(t *testing.T) {
	t.Parallel()

	envs := []platform.ServiceEnvVar{
		{ID: "e1", Key: "PORT", Content: "3000"},
		{ID: "e2", Key: "DB_URL", Content: "${db_connectionString}"},
		{ID: "e3", Key: "zeropsSubdomain", Content: "https://app-a001-3000.prg1.zerops.app", Type: platform.ServiceEnvSystem},
	}

	result := envVarsToMaps(envs, false, "")
	if len(result) != 3 {
		t.Fatalf("expected 3 envs, got %d", len(result))
	}

	for _, m := range result {
		if _, hasValue := m["value"]; hasValue {
			t.Errorf("key %q: should NOT have value when includeValues=false", m["key"])
		}
		if m["key"] == nil {
			t.Error("key should always be present")
		}
	}

	// Annotations still present without values.
	byKey := make(map[string]map[string]any, len(result))
	for _, m := range result {
		byKey[m["key"].(string)] = m
	}

	if byKey["DB_URL"]["isReference"] != true {
		t.Error("DB_URL should have isReference=true even without values")
	}
	if byKey["zeropsSubdomain"]["isPlatformInjected"] != true {
		t.Error("zeropsSubdomain should have isPlatformInjected=true even without values")
	}
	if _, has := byKey["PORT"]["isReference"]; has {
		t.Error("PORT should not have isReference")
	}
}

// TestEnvVarsToMaps_RedactsCredentialValues pins B10d: a ZCP-owned credential
// (GIT_TOKEN, ZCP_API_KEY, ZCP_LAUNCH_TOKEN, GITEA_TOKEN) must have its VALUE
// masked when includeValues=true, regardless of the owning service type ("" here).
// The platform doesn't mask project-level GIT_TOKEN (its sensitive flag does not
// persist), so a value dump would otherwise leak the PAT verbatim.
func TestEnvVarsToMaps_RedactsCredentialValues(t *testing.T) {
	t.Parallel()

	envs := []platform.ServiceEnvVar{
		{ID: "e1", Key: "PORT", Content: "3000"},
		{ID: "e2", Key: GitTokenEnvKey, Content: "ghp_SECRET_TOKEN_VALUE"},
		{ID: "e3", Key: "ZCP_API_KEY", Content: "zcp_SECRET_KEY_VALUE"},
		{ID: "e4", Key: LaunchTokenEnvKey, Content: "launch_SECRET_TOKEN_VALUE"},
		{ID: "e5", Key: GiteaTokenEnvKey, Content: "gitea_SECRET_BOT_TOKEN"},
		{ID: "e6", Key: LaunchTokenKey("3f2a9c1e"), Content: "launch_SECRET_OWN_VALUE"},
	}

	result := envVarsToMaps(envs, true, "")
	byKey := make(map[string]map[string]any, len(result))
	for _, m := range result {
		byKey[m["key"].(string)] = m
	}

	// Non-credential value passes through.
	if byKey["PORT"]["value"] != "3000" {
		t.Errorf("PORT value should pass through, got %v", byKey["PORT"]["value"])
	}
	// Credentials are masked, never echoed.
	for _, key := range []string{GitTokenEnvKey, "ZCP_API_KEY", LaunchTokenEnvKey, LaunchTokenKey("3f2a9c1e"), GiteaTokenEnvKey} {
		v, _ := byKey[key]["value"].(string)
		if strings.Contains(v, "SECRET") {
			t.Errorf("%s value leaked: %q", key, v)
		}
		if byKey[key]["isCredentialRedacted"] != true {
			t.Errorf("%s should be flagged isCredentialRedacted", key)
		}
	}
}

// TestEnvVarsToMaps_MasksManagedCredentialFields pins the managed-service
// credential masking: a managed service's generated secret fields
// (connectionString, password, …) are masked when includeValues=true, while
// identity fields (hostname, port) pass through. The managed-type gate is
// load-bearing — a USER runtime var that happens to be named `password` is
// NOT masked, because the agent set it and may need to verify what landed.
func TestEnvVarsToMaps_MasksManagedCredentialFields(t *testing.T) {
	t.Parallel()

	envs := []platform.ServiceEnvVar{
		{ID: "e1", Key: "hostname", Content: "db"},
		{ID: "e2", Key: "port", Content: "5432"},
		{ID: "e3", Key: "connectionString", Content: "postgresql://zps:SECRETPW@db:5432"},
		{ID: "e4", Key: "password", Content: "SECRETPW"},
		{ID: "e5", Key: "superUserPassword", Content: "SUPERSECRET"},
	}
	asMap := func(ms []map[string]any) map[string]map[string]any {
		byKey := make(map[string]map[string]any, len(ms))
		for _, m := range ms {
			byKey[m["key"].(string)] = m
		}
		return byKey
	}

	// Managed owner → credential fields masked, identity fields pass through.
	managed := asMap(envVarsToMaps(envs, true, "postgresql@18"))
	for _, key := range []string{"connectionString", "password", "superUserPassword"} {
		v, _ := managed[key]["value"].(string)
		if strings.Contains(v, "SECRET") {
			t.Errorf("managed %s value leaked: %q", key, v)
		}
		if managed[key]["isCredentialRedacted"] != true {
			t.Errorf("managed %s should be flagged isCredentialRedacted", key)
		}
	}
	if managed["hostname"]["value"] != "db" {
		t.Errorf("managed hostname should pass through, got %v", managed["hostname"]["value"])
	}
	if _, has := managed["hostname"]["isCredentialRedacted"]; has {
		t.Error("hostname must not be flagged credential-redacted")
	}
	// F17/B3: a managed service's IDENTITY fields (hostname, port — not
	// secrets, so never isCredentialRedacted) still carry NO platform-vs-user
	// signal in the value-masking pass above. They must be tagged
	// isPlatformInjected: true — the agent needs to know `hostname` on a
	// managed dep came from the platform, not from something it set, and this
	// is the ONLY annotation that fires in the default keys-only discover
	// mode (includeValues=false), where isCredentialRedacted never appears at
	// all since it's computed inside the includeValues branch.
	for _, key := range []string{"hostname", "port"} {
		if managed[key]["isPlatformInjected"] != true {
			t.Errorf("managed %s should be flagged isPlatformInjected, got %v", key, managed[key]["isPlatformInjected"])
		}
	}
	// Credential fields are ALSO platform-injected (both true simultaneously —
	// isCredentialRedacted governs VALUE masking, isPlatformInjected governs
	// KEY provenance; orthogonal axes).
	for _, key := range []string{"connectionString", "password", "superUserPassword"} {
		if managed[key]["isPlatformInjected"] != true {
			t.Errorf("managed %s should ALSO be flagged isPlatformInjected, got %v", key, managed[key]["isPlatformInjected"])
		}
	}

	// Runtime owner (not managed) → the same field NAMES pass through: the
	// agent owns these vars, so masking them would hide what it just set.
	runtimeEnvs := asMap(envVarsToMaps(envs, true, "nodejs@22"))
	for _, key := range []string{"connectionString", "password", "superUserPassword"} {
		if _, redacted := runtimeEnvs[key]["isCredentialRedacted"]; redacted {
			t.Errorf("runtime %s must NOT be masked (managed-type gate failed)", key)
		}
	}
	for _, key := range []string{"hostname", "port", "connectionString", "password"} {
		if _, tagged := runtimeEnvs[key]["isPlatformInjected"]; tagged {
			t.Errorf("runtime %s must NOT be flagged isPlatformInjected (managed-type gate failed)", key)
		}
	}
}

// TestEnvVarsToMaps_PlatformInjected_ManagedServiceIdentityFields pins F17/B3:
// isPlatformInjected fires for a managed service's identity/credential keys
// in the DEFAULT keys-only discover mode (includeValues=false) — the gap the
// fix closes. Before this fix only the single hardcoded zeropsSubdomain key
// carried the signal; a managed dep's hostname/port/user/dbName passed
// through with no way for the agent to mechanically tell platform-injected
// from user-set. Covers one representative key per managed-type family from
// the live-verified truth table (plans/multi-runtime-audit-followup.md §3.6).
func TestEnvVarsToMaps_PlatformInjected_ManagedServiceIdentityFields(t *testing.T) {
	t.Parallel()

	cases := []struct {
		serviceType, key string
	}{
		{"postgresql@17", "hostname"},
		{"postgresql:single@18", "dbName"}, // mode-suffixed type still resolves
		{"mariadb@10", "connectionString"},
		{"valkey@7", "port"},
		{"keydb@6", "hostname"},
		{"nats@2", "portManagement"},
		{"kafka@3", "user"},
		{"clickhouse@23", "clusterName"},
		{"elasticsearch@8", "password"},
		{"meilisearch@1", "masterKey"},
		{"typesense@0", "apiKey"},
		{"qdrant@1", "grpcPort"},
		{"object-storage", "bucketName"},
		{"shared-storage", "hostname"},
	}

	for _, c := range cases {
		t.Run(c.serviceType+"/"+c.key, func(t *testing.T) {
			t.Parallel()
			envs := []platform.ServiceEnvVar{{ID: "e1", Key: c.key, Content: "v"}}
			// Keys-only mode: this is the gap — the tool-recommended default
			// (internal/tools/discover.go includeEnvValues=false).
			got := envVarsToMaps(envs, false, c.serviceType)
			if got[0]["isPlatformInjected"] != true {
				t.Errorf("%s/%s: expected isPlatformInjected=true in keys-only mode, got %v", c.serviceType, c.key, got[0]["isPlatformInjected"])
			}
			if _, hasValue := got[0]["value"]; hasValue {
				t.Errorf("%s/%s: keys-only mode must not include value", c.serviceType, c.key)
			}
		})
	}
}

// TestEnvVarsToMaps_PlatformInjected_UserSetStaysUntagged pins the negative
// space: a user-set var on a runtime service, and a custom var on a managed
// service whose name doesn't appear in the managed-type's key table, must
// stay untagged — the managed-type gate is precision, not a blanket stamp.
func TestEnvVarsToMaps_PlatformInjected_UserSetStaysUntagged(t *testing.T) {
	t.Parallel()

	envs := []platform.ServiceEnvVar{
		{ID: "e1", Key: "MY_CUSTOM_KEY", Content: "v"},
	}

	runtimeGot := envVarsToMaps(envs, false, "nodejs@22")
	if _, tagged := runtimeGot[0]["isPlatformInjected"]; tagged {
		t.Errorf("user-set runtime var must not be flagged isPlatformInjected, got %v", runtimeGot[0]["isPlatformInjected"])
	}

	managedGot := envVarsToMaps(envs, false, "postgresql@17")
	if _, tagged := managedGot[0]["isPlatformInjected"]; tagged {
		t.Errorf("custom key on a managed service outside its key table must not be flagged isPlatformInjected, got %v", managedGot[0]["isPlatformInjected"])
	}
}

func TestFindEnvIDByKey(t *testing.T) {
	t.Parallel()

	envs := []platform.ServiceEnvVar{
		{ID: "env-1", Key: "DB_HOST", Content: "localhost"},
		{ID: "env-2", Key: "DB_PORT", Content: "5432"},
	}

	tests := []struct {
		name   string
		key    string
		wantID string
	}{
		{name: "Found", key: "DB_HOST", wantID: "env-1"},
		{name: "NotFound", key: "MISSING", wantID: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := findEnvIDByKey(envs, tt.key)
			if got != tt.wantID {
				t.Fatalf("expected %q, got %q", tt.wantID, got)
			}
		})
	}
}

// TestAnnotateConnectionStringShape pins the discover-output annotation
// for Postgres + MariaDB connectionString (key omits /${dbName}).
// Empirical basis: plans/audit-env-vars-20260515/VERIFY-reserved-names.md §D
// — postgresql@18 in eval-zcp returns
// "postgresql://${user}:${password}@${hostname}:${port}" verbatim.
func TestAnnotateConnectionStringShape(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		serviceType      string
		hostname         string
		envs             []map[string]any
		wantAnnotated    bool
		wantWarnContains string
	}{
		{
			name:        "postgresql_db_hostname_canonical_prefix",
			serviceType: "postgresql@18",
			hostname:    "db",
			envs: []map[string]any{
				{"key": "hostname"},
				{"key": "connectionString", "isReference": true},
				{"key": "dbName"},
			},
			wantAnnotated:    true,
			wantWarnContains: "${db_user}",
		},
		{
			name:        "postgresql_descriptive_hostname_uses_actual_name",
			serviceType: "postgresql@18",
			hostname:    "appdb",
			envs: []map[string]any{
				{"key": "connectionString", "isReference": true},
			},
			wantAnnotated:    true,
			wantWarnContains: "${appdb_user}",
		},
		{
			name:        "mariadb_multi_db_hostname_uses_actual_name",
			serviceType: "mariadb@10.6",
			hostname:    "customers_pg",
			envs: []map[string]any{
				{"key": "connectionString", "isReference": true},
			},
			wantAnnotated:    true,
			wantWarnContains: "${customers_pg_hostname}",
		},
		{
			name:        "valkey_no_annotation",
			serviceType: "valkey@7.2",
			hostname:    "cache",
			envs: []map[string]any{
				{"key": "connectionString", "isReference": true},
			},
			wantAnnotated: false,
		},
		{
			name:        "clickhouse_no_annotation",
			serviceType: "clickhouse@25.3",
			hostname:    "analytics",
			envs: []map[string]any{
				{"key": "connectionString", "isReference": true},
			},
			wantAnnotated: false,
		},
		{
			name:        "postgresql_no_connectionString_no_annotation",
			serviceType: "postgresql@18",
			hostname:    "db",
			envs: []map[string]any{
				{"key": "hostname"},
				{"key": "port"},
			},
			wantAnnotated: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			annotateConnectionStringShape(tt.envs, tt.serviceType, tt.hostname)
			var annotated map[string]any
			for _, m := range tt.envs {
				if m["key"] == "connectionString" {
					annotated = m
					break
				}
			}
			if !tt.wantAnnotated {
				if annotated != nil {
					if _, hasWarn := annotated["warning"]; hasWarn {
						t.Errorf("unexpected warning on serviceType=%q connectionString: %v", tt.serviceType, annotated["warning"])
					}
					if _, hasFlags := annotated["completenessFlags"]; hasFlags {
						t.Errorf("unexpected completenessFlags on serviceType=%q connectionString: %v", tt.serviceType, annotated["completenessFlags"])
					}
				}
				return
			}
			if annotated == nil {
				t.Fatal("expected connectionString entry, got none")
			}
			flags, ok := annotated["completenessFlags"].(map[string]any)
			if !ok {
				t.Fatalf("expected completenessFlags map, got %T", annotated["completenessFlags"])
			}
			if flags["includesDbName"] != false {
				t.Errorf("completenessFlags.includesDbName = %v, want false", flags["includesDbName"])
			}
			warn, ok := annotated["warning"].(string)
			if !ok {
				t.Fatalf("expected warning string, got %T", annotated["warning"])
			}
			if !strings.Contains(warn, tt.wantWarnContains) {
				t.Errorf("warning missing %q\n\tgot: %s", tt.wantWarnContains, warn)
			}
		})
	}
}

// TestConnectionStringAnnotation_AtomConsistency pins the discover-output
// warning text + atom worked example to use the SAME ${var} placeholders.
// If either drifts (warning mentions ${db_dbName}, atom uses ${db_name}),
// the agent gets contradictory templates.
//
// Empirical basis: VERIFY-reserved-names.md §D — postgresql@18 connectionString
// shape verified live.
func TestConnectionStringAnnotation_AtomConsistency(t *testing.T) {
	t.Parallel()

	// Synthesize what the warning looks like for postgresql with the
	// canonical "db" hostname — the convention the env-var-model atom
	// documents. Custom hostnames propagate to the placeholders (e.g.
	// ${appdb_user} for a service hostnamed `appdb`); this regression
	// case pins the canonical shape against the atom.
	envs := []map[string]any{{"key": "connectionString"}}
	annotateConnectionStringShape(envs, "postgresql@18", "db")
	warn, _ := envs[0]["warning"].(string)

	atomPath := "../content/atoms/develop-env-var-model.md"
	body, err := os.ReadFile(atomPath)
	if err != nil {
		t.Fatalf("read env-var-model atom: %v", err)
	}
	atomText := string(body)

	// Every ${...} placeholder in the warning must also appear in the
	// atom — verifies the worked example and the runtime annotation
	// teach the same composition shape.
	placeholders := []string{
		"${db_user}",
		"${db_password}",
		"${db_hostname}",
		"${db_port}",
		"${db_dbName}",
	}
	for _, p := range placeholders {
		if !strings.Contains(warn, p) {
			t.Errorf("connectionString warning missing placeholder %s\n\twarning: %s", p, warn)
		}
		if !strings.Contains(atomText, p) {
			t.Errorf("develop-env-var-model.md missing placeholder %s — atom and runtime warning must use the same composition shape", p)
		}
	}
}

// sysStack builds a system-category ServiceStack for the B6 tests.
func sysStack(name, category string) platform.ServiceStack {
	s := platform.ServiceStack{Name: name}
	s.ServiceStackTypeInfo.ServiceStackTypeCategoryName = category
	return s
}

// TestFindUserVisibleService_RefusesSystem pins B6: mutating callers must not
// resolve a system-category service (core, build*, L7) — FindUserVisibleService
// returns not-found for it, while FindService still resolves it (read paths).
func TestFindUserVisibleService_RefusesSystem(t *testing.T) {
	t.Parallel()
	services := []platform.ServiceStack{
		{Name: "app"},
		sysStack("core", "CORE"),
		sysStack("buildappdev", "BUILD"),
	}
	// User service resolves through both.
	if _, err := FindUserVisibleService(services, "app"); err != nil {
		t.Errorf("user service should resolve: %v", err)
	}
	// System service: FindService resolves (read path), FindUserVisibleService refuses.
	if _, err := FindService(services, "core"); err != nil {
		t.Errorf("FindService should still resolve system service for read paths: %v", err)
	}
	if _, err := FindUserVisibleService(services, "core"); err == nil {
		t.Error("FindUserVisibleService must refuse a system service (core)")
	}
}

// TestFindService_SuggestionHidesSystemHostnames pins B6: the not-found
// suggestion must not leak system hostnames (the live-confirmed leak).
func TestFindService_SuggestionHidesSystemHostnames(t *testing.T) {
	t.Parallel()
	services := []platform.ServiceStack{
		{Name: "app"},
		sysStack("core", "CORE"),
		sysStack("buildappdev", "BUILD"),
	}
	_, err := FindService(services, "nope")
	if err == nil {
		t.Fatal("expected not-found error")
	}
	msg := err.Error() + " " + suggestionOf(err)
	if strings.Contains(msg, "core") || strings.Contains(msg, "buildappdev") {
		t.Errorf("suggestion leaked a system hostname: %q", msg)
	}
	if !strings.Contains(msg, "app") {
		t.Errorf("suggestion should list user service 'app': %q", msg)
	}
}

func suggestionOf(err error) string {
	if pe, ok := err.(*platform.PlatformError); ok {
		return pe.Suggestion
	}
	return ""
}

// TestEnvVarsToMaps_SensitiveRowsNeverEcho pins the vault rule: a row the
// platform holds with sensitive:true — a person's own project or service
// value — never has its value echoed at a presentation surface, whatever the
// token can read. The key stays, annotated isSensitive (also in keys-only
// mode); isReference / isPlatformInjected stay; a plain row echoes in clear;
// the ZCP-owned and managed-credential masks keep their own text.
func TestEnvVarsToMaps_SensitiveRowsNeverEcho(t *testing.T) {
	t.Parallel()

	project := func(e platform.ProjectEnvVar, includeValues bool) map[string]any {
		return envVarsToMaps([]platform.ProjectEnvVar{e}, includeValues, "")[0]
	}
	service := func(serviceType string, e platform.ServiceEnvVar, includeValues bool) map[string]any {
		return envVarsToMaps([]platform.ServiceEnvVar{e}, includeValues, serviceType)[0]
	}

	tests := []struct {
		name          string
		render        func(includeValues bool) map[string]any
		includeValues bool
		wantValue     any // nil = no value key
		wantSensitive bool
		wantRedacted  bool
		wantReference bool
	}{
		{
			name: "sensitive project var masked",
			render: func(iv bool) map[string]any {
				return project(platform.ProjectEnvVar{Key: "STRIPE_KEY", Content: "sk_live_" + "PERSON", Sensitive: true}, iv)
			},
			includeValues: true, wantValue: "<redacted: sensitive>", wantSensitive: true, wantRedacted: true,
		},
		{
			name: "sensitive service var masked",
			render: func(iv bool) map[string]any {
				return service("nodejs@22", platform.ServiceEnvVar{Key: "MAIL_PASSWORD", Content: "hunter" + "2", Sensitive: true}, iv)
			},
			includeValues: true, wantValue: "<redacted: sensitive>", wantSensitive: true, wantRedacted: true,
		},
		{
			name: "sensitive reference keeps isReference",
			render: func(iv bool) map[string]any {
				return service("nodejs@22", platform.ServiceEnvVar{Key: "DB_URL", Content: "${db_connectionString}", Sensitive: true}, iv)
			},
			includeValues: true, wantValue: "<redacted: sensitive>", wantSensitive: true, wantRedacted: true, wantReference: true,
		},
		{
			name: "sensitive key annotated in keys-only mode",
			render: func(iv bool) map[string]any {
				return project(platform.ProjectEnvVar{Key: "STRIPE_KEY", Content: "sk_live_" + "PERSON", Sensitive: true}, iv)
			},
			includeValues: false, wantValue: nil, wantSensitive: true,
		},
		{
			name: "plain project var in clear",
			render: func(iv bool) map[string]any {
				return project(platform.ProjectEnvVar{Key: "APP_NAME", Content: "shop"}, iv)
			},
			includeValues: true, wantValue: "shop",
		},
		{
			name: "plain service var in clear",
			render: func(iv bool) map[string]any {
				return service("nodejs@22", platform.ServiceEnvVar{Key: "PORT", Content: "3000"}, iv)
			},
			includeValues: true, wantValue: "3000",
		},
		{
			name: "ZCP-owned credential keeps its mask",
			render: func(iv bool) map[string]any {
				return project(platform.ProjectEnvVar{Key: GitTokenEnvKey, Content: "ghp_" + "TOKEN"}, iv)
			},
			includeValues: true, wantValue: "<redacted: ZCP-managed credential>", wantRedacted: true,
		},
		{
			name: "sensitive ZCP-owned credential keeps its mask and is annotated",
			render: func(iv bool) map[string]any {
				return service("nodejs@22", platform.ServiceEnvVar{Key: GitTokenEnvKey, Content: "ghp_" + "TOKEN", Sensitive: true}, iv)
			},
			includeValues: true, wantValue: "<redacted: ZCP-managed credential>", wantSensitive: true, wantRedacted: true,
		},
		{
			name: "managed credential keeps its mask",
			render: func(iv bool) map[string]any {
				return service("postgresql@18", platform.ServiceEnvVar{Key: "password", Content: "pg" + "SECRET"}, iv)
			},
			includeValues: true, wantValue: "<redacted: managed-service credential>", wantRedacted: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := tt.render(tt.includeValues)
			if got, has := m["value"]; tt.wantValue == nil {
				if has {
					t.Errorf("value = %v, want no value key", got)
				}
			} else if got != tt.wantValue {
				t.Errorf("value = %v, want %v", got, tt.wantValue)
			}
			if got := m["isSensitive"] == true; got != tt.wantSensitive {
				t.Errorf("isSensitive = %v, want %v", got, tt.wantSensitive)
			}
			if got := m["isCredentialRedacted"] == true; got != tt.wantRedacted {
				t.Errorf("isCredentialRedacted = %v, want %v", got, tt.wantRedacted)
			}
			if got := m["isReference"] == true; got != tt.wantReference {
				t.Errorf("isReference = %v, want %v", got, tt.wantReference)
			}
		})
	}
}
