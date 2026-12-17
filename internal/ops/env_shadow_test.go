package ops

import (
	"os"
	"strings"
	"testing"
)

// TestDetectSelfShadows — v8.85. A self-shadow is any run.envVariables entry
// where the key on the left exactly matches the `${...}` template on the
// right. The platform interpolator sees the service-level var first, cannot
// recurse back to the auto-injected source, and the OS env var resolves to
// the literal string `${varname}`.
//
// Session-log 16 shipped workerdev/zerops.yaml with 8 self-shadows across
// db_* and queue_* vars. The worker then tried to connect to
// "${db_hostname}:5432" and crashed. This detector is the structural check
// that catches the pattern at generate-step completion.
func TestDetectSelfShadows(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		env    map[string]string
		expect []string // offending KEYS; order-independent
	}{
		{
			name:   "nil map is empty",
			env:    nil,
			expect: nil,
		},
		{
			name:   "empty map is empty",
			env:    map[string]string{},
			expect: nil,
		},
		{
			name: "cross-service self-shadow — the session-log-16 pattern",
			env: map[string]string{
				"db_hostname":    "${db_hostname}",
				"db_password":    "${db_password}",
				"queue_user":     "${queue_user}",
				"storage_apiUrl": "${storage_apiUrl}",
			},
			expect: []string{"db_hostname", "db_password", "queue_user", "storage_apiUrl"},
		},
		{
			name: "project-level self-shadow",
			env: map[string]string{
				"API_URL":    "${API_URL}",
				"APP_SECRET": "${APP_SECRET}",
			},
			expect: []string{"API_URL", "APP_SECRET"},
		},
		{
			name: "a default or a modifier changes nothing",
			env: map[string]string{
				"LOG_LEVEL": "${LOG_LEVEL:-info}",
				"REGION":    "${REGION|upper}",
				"STAGE":     "${APP_STAGE:-dev|upper}",
			},
			expect: []string{"LOG_LEVEL", "REGION"},
		},
		{
			name: "framework-convention rename — safe (keys differ)",
			env: map[string]string{
				"DB_HOST":           "${db_hostname}",
				"DATABASE_URL":      "${db_connectionString}",
				"VITE_FRONTEND_URL": "${FRONTEND_URL}",
			},
			expect: nil,
		},
		{
			name: "mode flags — safe (no template)",
			env: map[string]string{
				"NODE_ENV":  "production",
				"APP_ENV":   "local",
				"LOG_LEVEL": "debug",
			},
			expect: nil,
		},
		{
			name: "mixed safe + unsafe",
			env: map[string]string{
				"NODE_ENV":          "production",      // mode flag
				"DB_HOST":           "${db_hostname}",  // rename
				"db_password":       "${db_password}",  // SELF-SHADOW
				"VITE_FRONTEND_URL": "${FRONTEND_URL}", // rename
				"API_URL":           "${API_URL}",      // SELF-SHADOW
			},
			expect: []string{"db_password", "API_URL"},
		},
		{
			name: "whitespace in template does not bypass",
			env: map[string]string{
				"db_hostname": "${ db_hostname }",
			},
			expect: []string{"db_hostname"},
		},
		{
			name: "interpolation inside larger value — not a self-shadow",
			env: map[string]string{
				// The value contains the key name inside a larger string.
				// This is not the pattern we flag — the value is not a
				// pure `${KEY}` template, just a concatenation.
				"DATABASE_URL": "postgres://${db_hostname}:5432/app",
			},
			expect: nil,
		},
		{
			name: "empty value — not a self-shadow",
			env: map[string]string{
				"db_hostname": "",
			},
			expect: nil,
		},
		{
			name: "non-template value — not a self-shadow",
			env: map[string]string{
				"db_hostname": "localhost",
			},
			expect: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := DetectSelfShadows(tc.env)
			if !sameSet(got, tc.expect) {
				t.Errorf("DetectSelfShadows(%v) = %v; want set %v", tc.env, got, tc.expect)
			}
		})
	}
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	m := make(map[string]int, len(a))
	for _, s := range a {
		m[s]++
	}
	for _, s := range b {
		if m[s] == 0 {
			return false
		}
		m[s]--
	}
	return true
}

// TestSelfShadowSymptom_MechanismDocPinned pins the env-var audit's
// symptom invariant on the mechanism doc: env_shadow.go must describe
// the self-shadow symptom as the literal `${...}` string the container
// actually receives. The doc previously said "empty string at runtime"
// (factually wrong) — plans/audit-env-vars-20260515/AUDIT.md §A2 +
// VERIFY-reserved-names.md. (The v2 example-bank gotcha file that used
// to be the drift-pair partner was deleted with the v2 recipe corpus;
// the agent-facing copy now lives in checkEnvSelfShadow's Detail string
// and the develop-env-var-model atom.)
func TestSelfShadowSymptom_MechanismDocPinned(t *testing.T) {
	t.Parallel()

	mechanismBody, err := os.ReadFile("env_shadow.go")
	if err != nil {
		t.Fatalf("read env_shadow.go: %v", err)
	}
	mechText := string(mechanismBody)

	if !strings.Contains(mechText, "literal") {
		t.Error("env_shadow.go missing 'literal' keyword - env-shadow symptom must describe the literal-string mechanism")
	}
	if !strings.Contains(mechText, "${") {
		t.Error("env_shadow.go missing dollar-brace token - symptom example must show the form the container actually receives")
	}
	if strings.Contains(strings.ToLower(mechText), "empty string at runtime") {
		t.Error("env_shadow.go contains banned phrase (empty string at runtime) - symptom is the literal placeholder string, not empty (verified 2026-05-16, eval-zcp probe P2)")
	}
}

// TestDetectLayeredShadows — cross-layer shadow: a key set at a LOWER layer
// (project) that a HIGHER layer (service userData or yaml-baked
// run.envVariables) overrides with a DIFFERENT value for a given service.
// The lower value is stored but the container reads the higher one
// (spec-zerops-env-lifecycle.md §2 precedence: yaml-baked > service > project).
// Distinct from DetectSelfShadows (a single map's `key: ${key}` template).
func TestDetectLayeredShadows(t *testing.T) {
	t.Parallel()
	proj := func(k, v string) EffectiveEnvVar { return EffectiveEnvVar{Key: k, Value: v, Layer: EnvLayerProject} }
	svc := func(k, v string) EffectiveEnvVar { return EffectiveEnvVar{Key: k, Value: v, Layer: EnvLayerService} }
	yaml := func(k, v string) EffectiveEnvVar { return EffectiveEnvVar{Key: k, Value: v, Layer: EnvLayerYamlBaked} }

	cases := []struct {
		name                      string
		lower, service, yamlBaked []EffectiveEnvVar
		want                      []LayeredShadow
	}{
		{
			name:      "yaml-baked shadows project with different value",
			lower:     []EffectiveEnvVar{proj("LOG_LEVEL", "debug")},
			yamlBaked: []EffectiveEnvVar{yaml("LOG_LEVEL", "info")},
			want: []LayeredShadow{{
				Key: "LOG_LEVEL", Hostname: "api",
				ShadowedValue: "debug", ShadowedLayer: EnvLayerProject,
				WinningValue: "info", WinningLayer: EnvLayerYamlBaked,
			}},
		},
		{
			name:      "yaml-baked same value is not a shadow",
			lower:     []EffectiveEnvVar{proj("K", "a")},
			yamlBaked: []EffectiveEnvVar{yaml("K", "a")},
			want:      nil,
		},
		{
			name:    "service userData shadows project",
			lower:   []EffectiveEnvVar{proj("K", "a")},
			service: []EffectiveEnvVar{svc("K", "b")},
			want: []LayeredShadow{{
				Key: "K", Hostname: "api",
				ShadowedValue: "a", ShadowedLayer: EnvLayerProject,
				WinningValue: "b", WinningLayer: EnvLayerService,
			}},
		},
		{
			name:      "yaml-baked wins over service when both shadow",
			lower:     []EffectiveEnvVar{proj("K", "a")},
			service:   []EffectiveEnvVar{svc("K", "b")},
			yamlBaked: []EffectiveEnvVar{yaml("K", "c")},
			want: []LayeredShadow{{
				Key: "K", Hostname: "api",
				ShadowedValue: "a", ShadowedLayer: EnvLayerProject,
				WinningValue: "c", WinningLayer: EnvLayerYamlBaked,
			}},
		},
		{
			name:  "key only in project is not shadowed",
			lower: []EffectiveEnvVar{proj("K", "a")},
			want:  nil,
		},
		{
			name:      "no project vars yields nil",
			lower:     nil,
			yamlBaked: []EffectiveEnvVar{yaml("K", "a")},
			want:      nil,
		},
		{
			name:      "template yaml value differing from literal is a shadow",
			lower:     []EffectiveEnvVar{proj("DB_HOST", "localhost")},
			yamlBaked: []EffectiveEnvVar{yaml("DB_HOST", "${db_hostname}")},
			want: []LayeredShadow{{
				Key: "DB_HOST", Hostname: "api",
				ShadowedValue: "localhost", ShadowedLayer: EnvLayerProject,
				WinningValue: "${db_hostname}", WinningLayer: EnvLayerYamlBaked,
			}},
		},
		{
			name:      "mixed — only differing higher-layer keys reported",
			lower:     []EffectiveEnvVar{proj("A", "1"), proj("B", "2"), proj("C", "3")},
			service:   []EffectiveEnvVar{svc("B", "2")}, // same value → not a shadow
			yamlBaked: []EffectiveEnvVar{yaml("A", "9")},
			want: []LayeredShadow{{
				Key: "A", Hostname: "api",
				ShadowedValue: "1", ShadowedLayer: EnvLayerProject,
				WinningValue: "9", WinningLayer: EnvLayerYamlBaked,
			}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := DetectLayeredShadows("api", tc.lower, tc.service, tc.yamlBaked)
			assertShadows(t, got, tc.want)
		})
	}
}

// TestEffectiveEnv_LayeredShadows_Delegates confirms the convenience method
// on *EffectiveEnv routes its three layers through DetectLayeredShadows.
func TestEffectiveEnv_LayeredShadows_Delegates(t *testing.T) {
	t.Parallel()
	eff := &EffectiveEnv{
		Hostname:  "api",
		Project:   []EffectiveEnvVar{{Key: "LOG_LEVEL", Value: "debug", Layer: EnvLayerProject}},
		YamlBaked: []EffectiveEnvVar{{Key: "LOG_LEVEL", Value: "info", Layer: EnvLayerYamlBaked}},
	}
	got := eff.LayeredShadows()
	if len(got) != 1 || got[0].Key != "LOG_LEVEL" || got[0].WinningLayer != EnvLayerYamlBaked || got[0].Hostname != "api" {
		t.Fatalf("LayeredShadows() = %+v; want one yaml-baked shadow of LOG_LEVEL on api", got)
	}
}

// assertShadows compares two []LayeredShadow as a set keyed by Key (keys are
// unique per service in these cases). LayeredShadow is a comparable struct.
func assertShadows(t *testing.T, got, want []LayeredShadow) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d shadows %+v; want %d %+v", len(got), got, len(want), want)
	}
	idx := make(map[string]LayeredShadow, len(got))
	for _, s := range got {
		idx[s.Key] = s
	}
	for _, w := range want {
		g, ok := idx[w.Key]
		if !ok {
			t.Errorf("missing shadow for key %q", w.Key)
			continue
		}
		if g != w {
			t.Errorf("shadow %q = %+v; want %+v", w.Key, g, w)
		}
	}
}

func TestDetectLayeredShadows_MaskedWinningValue_IsNotACompare(t *testing.T) {
	t.Parallel()
	lower := []EffectiveEnvVar{{Key: "TOKEN", Value: "abc", Layer: EnvLayerProject}}
	service := []EffectiveEnvVar{{Key: "TOKEN", Masked: true, Layer: EnvLayerService}}
	if got := DetectLayeredShadows("api", lower, service, nil); len(got) != 0 {
		t.Fatalf("a value the platform withheld cannot be compared, got shadows %+v", got)
	}
	maskedLower := []EffectiveEnvVar{{Key: "TOKEN", Masked: true, Layer: EnvLayerProject}}
	plain := []EffectiveEnvVar{{Key: "TOKEN", Value: "abc", Layer: EnvLayerService}}
	if got := DetectLayeredShadows("api", maskedLower, plain, nil); len(got) != 0 {
		t.Fatalf("a withheld lower value cannot be compared, got shadows %+v", got)
	}
}
