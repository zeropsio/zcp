// Tests for: ops/deploy_validate.go — zerops.yaml pre-deploy validation.
package ops

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/topology"
)

// TestValidateZeropsYmlContent_SameFindingsAsPathBased proves the
// content-taking core (docs/spec-workflows.md §4.9 — used to validate a
// deploy-from-commit's zerops.yaml read via `git show <sha>:zerops.yaml`,
// never the working tree) produces the SAME findings as the path-based
// ValidateZeropsYml for identical content, and that the path-based
// function's behavior is byte-identical to before (it now delegates).
func TestValidateZeropsYmlContent_SameFindingsAsPathBased(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	content := []byte("zerops:\n  - setup: app\n")
	if err := os.WriteFile(filepath.Join(dir, "zerops.yaml"), content, 0o644); err != nil {
		t.Fatalf("write zerops.yaml: %v", err)
	}

	pathWarnings, pathErr := ValidateZeropsYml(dir, "app", "", DeployClassCross)
	contentWarnings, contentErr := ValidateZeropsYmlContent(content, "zerops.yaml", "app", "", DeployClassCross)

	if pathErr != nil || contentErr != nil {
		t.Fatalf("unexpected errors: path=%v content=%v", pathErr, contentErr)
	}
	if strings.Join(pathWarnings, "|") != strings.Join(contentWarnings, "|") {
		t.Errorf("path-based warnings = %v, content-based = %v, want identical", pathWarnings, contentWarnings)
	}
}

// A setup that starts its processes with run.startCommands starts the app
// after deploy, so it gets no "run.start is empty" warning.
func TestValidateZeropsYmlContent_ASetupWithStartCommandsIsNotWarnedThatRunStartIsEmpty(t *testing.T) {
	t.Parallel()

	content := []byte(`zerops:
  - setup: api
    build:
      deployFiles: ./
    run:
      base: python@3.12
      ports:
        - port: 5001
      startCommands:
        - command: uv run python -m app
          name: api
        - command: uv run celery worker
          name: worker
`)
	warnings, err := ValidateZeropsYmlContent(content, "zerops.yaml", "api", "python@3.12", DeployClassCross)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	for _, w := range warnings {
		if strings.Contains(w, "run.start is empty") {
			t.Errorf("warnings = %q, want no run.start warning for a startCommands setup", warnings)
		}
	}
}

// TestValidateZeropsYmlContent_DM2SelfDeployViolation_ReturnsError proves
// the content-based core still enforces DM-2 (self-deploy deployFiles
// contract) — the hard-error channel is not a path-based-only behavior.
func TestValidateZeropsYmlContent_DM2SelfDeployViolation_ReturnsError(t *testing.T) {
	t.Parallel()

	content := []byte("zerops:\n  - setup: app\n    build:\n      deployFiles: dist\n")
	_, err := ValidateZeropsYmlContent(content, "zerops.yaml", "app", "", DeployClassSelf)
	if err == nil {
		t.Fatal("expected a DM-2 error for self-deploy with narrower-than-[.] deployFiles")
	}
}

func TestValidateZeropsYml_Parsing(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		hostname     string
		yml          string // empty = no file created
		wantWarnings int
		wantContains string // first warning must contain this
		noWarnings   bool   // expect zero warnings
	}{
		{
			name:         "missing file",
			hostname:     "appdev",
			yml:          "",
			wantWarnings: 1,
			wantContains: "not found",
		},
		{
			name:         "invalid YAML",
			hostname:     "appdev",
			yml:          "{{invalid yaml",
			wantWarnings: 1,
			wantContains: "invalid YAML",
		},
		{
			name:         "no zerops key",
			hostname:     "appdev",
			yml:          "something: else\n",
			wantWarnings: 1,
			wantContains: "no setup entries",
		},
		{
			name:     "no matching setup entry",
			hostname: "appdev",
			yml: `zerops:
  - setup: other
    build:
      deployFiles: [.]
    run:
      start: node index.js
      ports:
        - port: 8080
`,
			wantWarnings: 1,
			wantContains: "no setup entry for hostname",
		},
		{
			name:     "missing run.start",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      deployFiles: [.]
    run:
      ports:
        - port: 8080
`,
			wantWarnings: 1,
			wantContains: "run.start is empty",
		},
		{
			name:     "missing run.ports",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      deployFiles: [.]
    run:
      start: node index.js
`,
			wantWarnings: 1,
			wantContains: "run.ports is empty",
		},
		{
			name:     "multiple issues",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    run: {}
`,
			wantWarnings: 3, // missing start, ports, and deployFiles
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runValidateTest(t, tt.hostname, tt.yml, tt.wantWarnings, tt.wantContains, tt.noWarnings)
		})
	}
}

func TestValidateZeropsYml_DeployFiles(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		hostname     string
		yml          string
		wantWarnings int
		wantContains string
		noWarnings   bool
		createDirs   []string
	}{
		{
			name:     "missing deployFiles",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    run:
      start: node index.js
      ports:
        - port: 8080
`,
			wantWarnings: 1,
			wantContains: "deployFiles is empty",
		},
		{
			name:     "stage without dot deployFiles is fine",
			hostname: "appstage",
			yml: `zerops:
  - setup: appstage
    build:
      deployFiles: [dist]
    run:
      start: node dist/index.js
      ports:
        - port: 8080
`,
			noWarnings: true,
			createDirs: []string{"dist"},
		},
		{
			name:     "valid dev config",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      deployFiles: [.]
    run:
      start: bun run index.ts
      ports:
        - port: 8080
`,
			noWarnings: true,
		},
		{
			name:     "dev with dot-slash deployFiles is valid",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      deployFiles: [./]
    run:
      start: bun run index.ts
      ports:
        - port: 8080
`,
			noWarnings: true,
		},
		{
			name:     "scalar deployFiles string is valid",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      deployFiles: ./
    run:
      start: bun run index.ts
      ports:
        - port: 8080
`,
			noWarnings: true,
		},
		{
			name:     "deployFiles under run instead of build",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    run:
      start: node index.js
      ports:
        - port: 8080
      deployFiles:
        - .
`,
			wantWarnings: 2, // "build.deployFiles empty" + "belongs under build:"
			wantContains: "deployFiles is empty",
		},
		{
			name:     "valid prod config with build output",
			hostname: "appstage",
			yml: `zerops:
  - setup: appstage
    build:
      buildCommands:
        - bun build src/index.ts --outdir dist
      deployFiles: [dist]
    run:
      start: bun dist/index.js
      ports:
        - port: 8080
`,
			noWarnings: true,
			createDirs: []string{"dist"},
		},
		// NOTE: no more "cherry-picked deployFiles with missing paths" case —
		// DM-3/DM-4 (docs/spec-workflows.md §8) move post-build filesystem
		// existence to the Zerops builder's authority. Cross-deploy's
		// deployFiles is defined over the build container's post-buildCommands
		// tree, which ZCP cannot observe pre-push. TestValidateZeropsYml_DM3
		// below pins this directly.
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runValidateTest(t, tt.hostname, tt.yml, tt.wantWarnings, tt.wantContains, tt.noWarnings, tt.createDirs...)
		})
	}
}

func TestValidateZeropsYml_HealthChecks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		hostname     string
		yml          string
		wantWarnings int
		wantContains string
		noWarnings   bool
	}{
		{
			name:     "dev with healthCheck warns",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      deployFiles: [.]
    run:
      start: bun run index.ts
      ports:
        - port: 8080
      healthCheck:
        httpGet:
          port: 8080
          path: /
`,
			wantWarnings: 1,
			wantContains: "dev service has run.healthCheck",
		},
		{
			name:     "dev with readinessCheck warns",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      deployFiles: [.]
    deploy:
      readinessCheck:
        httpGet:
          port: 8080
          path: /
    run:
      start: bun run index.ts
      ports:
        - port: 8080
`,
			wantWarnings: 1,
			wantContains: "dev service has deploy.readinessCheck",
		},
		{
			name:     "stage with healthCheck is fine",
			hostname: "appstage",
			yml: `zerops:
  - setup: appstage
    build:
      deployFiles: [.]
    run:
      start: node dist/index.js
      ports:
        - port: 8080
      healthCheck:
        httpGet:
          port: 8080
          path: /
`,
			noWarnings: true,
		},
		{
			name:     "stage with readinessCheck is fine",
			hostname: "appstage",
			yml: `zerops:
  - setup: appstage
    build:
      deployFiles: [.]
    deploy:
      readinessCheck:
        httpGet:
          port: 8080
          path: /
    run:
      start: node dist/index.js
      ports:
        - port: 8080
`,
			noWarnings: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runValidateTest(t, tt.hostname, tt.yml, tt.wantWarnings, tt.wantContains, tt.noWarnings)
		})
	}
}

func TestValidateZeropsYml_ImplicitWebServer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		hostname     string
		yml          string
		wantWarnings int
		wantContains string
		noWarnings   bool
	}{
		{
			name:     "php-nginx no start/ports is fine",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      deployFiles: [.]
    run:
      base: php-nginx@8.4
`,
			noWarnings: true,
		},
		{
			name:     "php-apache no start/ports is fine",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      deployFiles: [.]
    run:
      base: php-apache@8.3
`,
			noWarnings: true,
		},
		{
			name:     "nginx no start/ports is fine",
			hostname: "appstage",
			yml: `zerops:
  - setup: appstage
    build:
      deployFiles: [.]
    run:
      base: nginx@1.22
`,
			noWarnings: true,
		},
		{
			name:     "static no start/ports is fine",
			hostname: "appstage",
			yml: `zerops:
  - setup: appstage
    build:
      deployFiles: [.]
    run:
      base: static
`,
			noWarnings: true,
		},
		{
			name:     "php-nginx build.base fallback no start/ports is fine",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      base: php-nginx@8.4
      deployFiles: [.]
    run: {}
`,
			noWarnings: true,
		},
		{
			name:     "nodejs without start still warns",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      deployFiles: [.]
    run:
      base: nodejs@22
      ports:
        - port: 3000
`,
			wantWarnings: 1,
			wantContains: "run.start is empty",
		},
		{
			name:     "nodejs without ports still warns",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      deployFiles: [.]
    run:
      base: nodejs@22
      start: node index.js
`,
			wantWarnings: 1,
			wantContains: "run.ports is empty",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runValidateTest(t, tt.hostname, tt.yml, tt.wantWarnings, tt.wantContains, tt.noWarnings)
		})
	}
}

func TestValidateZeropsYml_MultiBaseType(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		hostname     string
		yml          string
		wantWarnings int
		wantContains string
		noWarnings   bool
	}{
		{
			name:     "array base in build is valid",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      base: [php-nginx@8.4, nodejs@22]
      deployFiles: [.]
    run:
      base: php-nginx@8.4
`,
			noWarnings: true,
		},
		{
			name:     "string base in build is valid",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      base: nodejs@22
      deployFiles: [.]
    run:
      start: node index.js
      ports:
        - port: 3000
`,
			noWarnings: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runValidateTest(t, tt.hostname, tt.yml, tt.wantWarnings, tt.wantContains, tt.noWarnings)
		})
	}
}

func TestValidateZeropsYml_StageZscNoop_Warning(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		hostname     string
		yml          string
		wantWarnings int
		wantContains string
		noWarnings   bool
	}{
		{
			name:     "stage with zsc noop warns",
			hostname: "appstage",
			yml: `zerops:
  - setup: appstage
    build:
      base: nodejs@22
      buildCommands:
        - zsc noop
      deployFiles: [.]
    run:
      start: node index.js
      ports:
        - port: 3000
`,
			wantWarnings: 1,
			wantContains: "zsc noop",
		},
		{
			name:     "dev with zsc noop is fine",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      base: nodejs@22
      buildCommands:
        - zsc noop
      deployFiles: [.]
    run:
      start: node index.js
      ports:
        - port: 3000
`,
			noWarnings: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runValidateTest(t, tt.hostname, tt.yml, tt.wantWarnings, tt.wantContains, tt.noWarnings)
		})
	}
}

func TestHasImplicitWebServer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		runBase    string
		buildBases []string
		want       bool
	}{
		{"php-nginx run.base", "php-nginx@8.4", []string{"php@8.4"}, true},
		{"php-apache run.base", "php-apache@8.3", nil, true},
		{"nginx run.base", "nginx@1.22", nil, true},
		{"static run.base with different build", "static", []string{"nodejs@22"}, true},
		{"php-nginx build.base fallback", "", []string{"php-nginx@8.4"}, true},
		{"nginx build.base fallback", "", []string{"nginx@1.22"}, true},
		{"php cli is not implicit", "php@8.4", nil, false},
		{"nodejs is not implicit", "nodejs@22", nil, false},
		{"both empty", "", nil, false},
		{"multi build bases with implicit", "", []string{"php-nginx@8.4", "nodejs@22"}, true},
		{"multi build bases without implicit", "", []string{"nodejs@22", "bun@1.3"}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := hasImplicitWebServer(tt.runBase, tt.buildBases)
			if got != tt.want {
				t.Errorf("hasImplicitWebServer(%q, %v) = %v, want %v", tt.runBase, tt.buildBases, got, tt.want)
			}
		})
	}
}

// --- ValidateEnvReferences ---

func TestValidateEnvReferences_ValidRef_NoError(t *testing.T) {
	t.Parallel()

	envVars := map[string]string{
		"DATABASE_URL": "${db_connectionString}",
		"DB_HOST":      "${db_host|upper}",
		"DB_SCHEMA":    "${db_schema:-main}",
	}
	discovered := map[string][]string{
		"db": {"connectionString", "host", "port"},
	}
	hostnames := []string{"db", "app"}

	errs := ValidateEnvReferences(envVars, discovered, hostnames)
	if len(errs) != 0 {
		t.Errorf("expected no errors, got %v", errs)
	}
}

// TestValidateEnvReferences_LoneRefIgnored — refs whose body matches no
// live hostname are project-level vars or runtime placeholders (e.g.
// ${SOME_PROJECT_VAR}, ${zeropsSubdomainHost}) that the platform resolves
// at deploy time. The validator skips them; the older split-on-first-
// underscore code mistook them for cross-service refs and surfaced
// "unknown hostname" errors.
func TestValidateEnvReferences_LoneRefIgnored(t *testing.T) {
	t.Parallel()

	envVars := map[string]string{
		"DATABASE_URL": "${nonexistent_connectionString}",
	}
	discovered := map[string][]string{
		"db": {"connectionString"},
	}
	hostnames := []string{"db", "app"}

	errs := ValidateEnvReferences(envVars, discovered, hostnames)
	if len(errs) != 0 {
		t.Errorf("expected no errors for lone ref against unknown prefix, got %v", errs)
	}
}

// TestValidateEnvReferences_DashHostnameLongestMatch — Zerops accepts
// hyphens in service names but env-var refs canonicalize the dash to an
// underscore (`my-db` → `${my_db_*}`). Splitting on first underscore would
// parse the ref as host="my", var="db_port" and fail. The classifier
// matches the longest live-hostname prefix instead.
func TestValidateEnvReferences_DashHostnameLongestMatch(t *testing.T) {
	t.Parallel()

	envVars := map[string]string{
		"DB_PORT": "${my_db_port}",
	}
	discovered := map[string][]string{
		"my-db": {"port", "hostname"},
	}
	hostnames := []string{"my-db", "app"}

	errs := ValidateEnvReferences(envVars, discovered, hostnames)
	if len(errs) != 0 {
		t.Errorf("expected no errors when ref body matches dash-hostname canonical form, got %v", errs)
	}
}

func TestValidateEnvReferences_InvalidVarName_Error(t *testing.T) {
	t.Parallel()

	envVars := map[string]string{
		"DATABASE_URL": "${db_totallyFakeVar}",
	}
	discovered := map[string][]string{
		"db": {"connectionString", "host", "port"},
	}
	hostnames := []string{"db"}

	errs := ValidateEnvReferences(envVars, discovered, hostnames)
	if len(errs) != 1 {
		t.Fatalf("expected 1 error, got %d: %v", len(errs), errs)
	}
	if !strings.Contains(errs[0].Reason, "unknown variable") {
		t.Errorf("Reason = %q, want to contain 'unknown variable'", errs[0].Reason)
	}
}

func TestValidateEnvReferences_CaseSensitive_Error(t *testing.T) {
	t.Parallel()

	envVars := map[string]string{
		"DATABASE_URL": "${db_ConnectionString}", // wrong case
	}
	discovered := map[string][]string{
		"db": {"connectionString"},
	}
	hostnames := []string{"db"}

	errs := ValidateEnvReferences(envVars, discovered, hostnames)
	if len(errs) != 1 {
		t.Fatalf("expected 1 error, got %d: %v", len(errs), errs)
	}
	if !strings.Contains(errs[0].Reason, "unknown variable") {
		t.Errorf("Reason = %q, want to contain 'unknown variable'", errs[0].Reason)
	}
}

func TestValidateEnvReferences_MultipleRefs_AllChecked(t *testing.T) {
	t.Parallel()

	envVars := map[string]string{
		"COMBINED": "${db_host}:${db_port}/${cache_fakeVar}",
	}
	discovered := map[string][]string{
		"db":    {"host", "port"},
		"cache": {"connectionString"},
	}
	hostnames := []string{"db", "cache"}

	errs := ValidateEnvReferences(envVars, discovered, hostnames)
	if len(errs) != 1 {
		t.Fatalf("expected 1 error (cache_fakeVar), got %d: %v", len(errs), errs)
	}
	if errs[0].Reference != "${cache_fakeVar}" {
		t.Errorf("Reference = %q, want ${cache_fakeVar}", errs[0].Reference)
	}
}

func TestValidateEnvReferences_NoRefs_NoError(t *testing.T) {
	t.Parallel()

	envVars := map[string]string{
		"PORT":       "3000",
		"NODE_ENV":   "production",
		"PLAIN_TEXT": "hello world",
	}
	discovered := map[string][]string{
		"db": {"connectionString"},
	}
	hostnames := []string{"db"}

	errs := ValidateEnvReferences(envVars, discovered, hostnames)
	if len(errs) != 0 {
		t.Errorf("expected no errors, got %v", errs)
	}
}

func TestValidateEnvReferences_LiteralDollar_Ignored(t *testing.T) {
	t.Parallel()

	envVars := map[string]string{
		"ESCAPED": "$$dollar",
		"PARTIAL": "$notaref",
		"CURLY":   "${incomplete",
	}
	discovered := map[string][]string{}
	hostnames := []string{"db"}

	errs := ValidateEnvReferences(envVars, discovered, hostnames)
	if len(errs) != 0 {
		t.Errorf("expected no errors for non-ref dollar signs, got %v", errs)
	}
}

func TestParseZeropsYml_ExtensionFallback(t *testing.T) {
	t.Parallel()

	validYAML := `zerops:
  - setup: appdev
    build:
      base: bun@1.3
      buildCommands: ["bun install"]
      deployFiles: [.]
    run:
      start: bun run src/index.ts
`

	tests := []struct {
		name         string
		files        map[string]string // filename → content
		wantSetup    string            // expected first entry setup name
		wantErr      bool
		wantContains string // error message must contain
	}{
		{
			name:      "yaml extension found",
			files:     map[string]string{"zerops.yaml": validYAML},
			wantSetup: "appdev",
		},
		{
			name:      "yml fallback",
			files:     map[string]string{"zerops.yml": validYAML},
			wantSetup: "appdev",
		},
		{
			name:      "yaml takes priority over yml",
			files:     map[string]string{"zerops.yaml": validYAML, "zerops.yml": "zerops:\n  - setup: other\n"},
			wantSetup: "appdev",
		},
		{
			name:         "neither extension found",
			files:        map[string]string{},
			wantErr:      true,
			wantContains: "zerops.yaml",
		},
		{
			name:         "neither extension — error mentions yml fallback",
			files:        map[string]string{},
			wantErr:      true,
			wantContains: "zerops.yml",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for name, content := range tt.files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
					t.Fatal(err)
				}
			}

			doc, err := ParseZeropsYml(dir)

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tt.wantContains != "" && !strings.Contains(err.Error(), tt.wantContains) {
					t.Errorf("error %q should contain %q", err.Error(), tt.wantContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(doc.Zerops) == 0 {
				t.Fatal("expected at least one entry")
			}
			if doc.Zerops[0].Setup != tt.wantSetup {
				t.Errorf("got setup %q, want %q", doc.Zerops[0].Setup, tt.wantSetup)
			}
		})
	}
}

// validateTestOpts extends runValidateTest with optional serviceType,
// DeployClass override, and DM-2 error expectation.
type validateTestOpts struct {
	serviceType string
	// class defaults to DeployClassCross when empty — cross-deploy is the
	// permissive path (no DM-2 enforcement) so pre-existing test cases
	// that don't care about the class keep working.
	class DeployClass
	// wantErrContains asserts that ValidateZeropsYml returned a non-nil
	// error containing this substring. Empty = expect nil error.
	wantErrContains string
}

func runValidateTest(t *testing.T, hostname, yml string, wantWarnings int, wantContains string, noWarnings bool, createDirs ...string) {
	t.Helper()
	runValidateTestWithOpts(t, hostname, yml, wantWarnings, wantContains, noWarnings, validateTestOpts{}, createDirs...)
}

func runValidateTestWithOpts(t *testing.T, hostname, yml string, wantWarnings int, wantContains string, noWarnings bool, opts validateTestOpts, createDirs ...string) {
	t.Helper()

	dir := t.TempDir()
	if yml != "" {
		if err := os.WriteFile(filepath.Join(dir, "zerops.yaml"), []byte(yml), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range createDirs {
		if err := os.MkdirAll(filepath.Join(dir, d), 0755); err != nil {
			t.Fatal(err)
		}
	}

	// ValidateZeropsYml takes the role explicitly (production callers
	// read it from ServiceMeta — see deploy_preflight.go). The test
	// fixtures name hostnames with dev/stage suffixes for readability,
	// so this helper derives the role from the suffix before passing
	// it in.
	//
	// DeployClass default: tests that don't set opts.class exercise the
	// cross-deploy path (no DM-2 enforcement). Cases that need self-deploy
	// behavior set opts.class = DeployClassSelf explicitly and expect an
	// error via opts.wantErrContains.
	var role topology.DeployRole
	switch {
	case strings.HasSuffix(hostname, "dev"):
		role = topology.DeployRoleDev
	case strings.HasSuffix(hostname, "stage"):
		role = topology.DeployRoleStage
	}
	class := opts.class
	if class == "" {
		class = DeployClassCross
	}
	warnings, vErr := ValidateZeropsYml(dir, hostname, opts.serviceType, class, role)
	if opts.wantErrContains != "" {
		if vErr == nil {
			t.Errorf("expected error containing %q, got nil", opts.wantErrContains)
			return
		}
		if !strings.Contains(vErr.Error(), opts.wantErrContains) {
			t.Errorf("error = %q, want containing %q", vErr.Error(), opts.wantErrContains)
		}
		return
	}
	if vErr != nil {
		t.Errorf("unexpected error: %v", vErr)
		return
	}

	if noWarnings {
		if len(warnings) != 0 {
			t.Errorf("expected no warnings, got %d: %v", len(warnings), warnings)
		}
		return
	}

	if wantWarnings > 0 && len(warnings) < wantWarnings {
		t.Errorf("want >= %d warnings, got %d: %v", wantWarnings, len(warnings), warnings)
	}

	if wantContains != "" {
		found := false
		for _, w := range warnings {
			if strings.Contains(w, wantContains) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("no warning contains %q, got: %v", wantContains, warnings)
		}
	}
}

func TestValidateZeropsYml_ServiceTypeImplicitWebServer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		hostname    string
		serviceType string
		yml         string
		noWarnings  bool
	}{
		{
			name:        "php-nginx service type suppresses start/ports warnings even with php build base",
			hostname:    "kanboard",
			serviceType: "php-nginx@8.4",
			yml: `zerops:
  - setup: kanboard
    build:
      base: php@8.4
      deployFiles: [.]
`,
			noWarnings: true,
		},
		{
			name:        "php-apache service type suppresses warnings",
			hostname:    "app",
			serviceType: "php-apache@8.3",
			yml: `zerops:
  - setup: app
    build:
      base: php@8.3
      deployFiles: [.]
`,
			noWarnings: true,
		},
		{
			name:        "nginx service type suppresses warnings",
			hostname:    "web",
			serviceType: "nginx@1.26",
			yml: `zerops:
  - setup: web
    build:
      deployFiles: [.]
`,
			noWarnings: true,
		},
		{
			name:        "static service type suppresses warnings",
			hostname:    "web",
			serviceType: "static",
			yml: `zerops:
  - setup: web
    build:
      deployFiles: [.]
`,
			noWarnings: true,
		},
		{
			name:        "nodejs service type does not suppress warnings",
			hostname:    "appdev",
			serviceType: "nodejs@22",
			yml: `zerops:
  - setup: appdev
    build:
      deployFiles: [.]
`,
			noWarnings: false,
		},
		{
			name:        "empty service type falls back to yaml bases only",
			hostname:    "appdev",
			serviceType: "",
			yml: `zerops:
  - setup: appdev
    build:
      base: php@8.4
      deployFiles: [.]
`,
			noWarnings: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			wantWarnings := 0
			if !tt.noWarnings {
				wantWarnings = 1
			}
			runValidateTestWithOpts(t, tt.hostname, tt.yml, wantWarnings, "", tt.noWarnings, validateTestOpts{serviceType: tt.serviceType})
		})
	}
}

func TestValidateZeropsYml_PrepareCommandsSudo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		hostname     string
		yml          string
		wantContains string
		noWarnings   bool
	}{
		{
			name:     "run.prepareCommands with sudo is fine",
			hostname: "app",
			yml: `zerops:
  - setup: app
    build:
      deployFiles: [.]
    run:
      base: php-nginx@8.4
      prepareCommands:
        - sudo apk add --no-cache php84-ctype
`,
			noWarnings: true,
		},
		{
			name:     "run.prepareCommands without sudo warns",
			hostname: "app",
			yml: `zerops:
  - setup: app
    build:
      deployFiles: [.]
    run:
      base: php-nginx@8.4
      prepareCommands:
        - apk add --no-cache php84-ctype
`,
			wantContains: "sudo",
		},
		{
			name:     "run.prepareCommands apt-get without sudo warns",
			hostname: "app",
			yml: `zerops:
  - setup: app
    build:
      deployFiles: [.]
    run:
      base: php-nginx@8.4
      prepareCommands:
        - apt-get install -y libcurl4
`,
			wantContains: "sudo",
		},
		{
			name:     "build.prepareCommands without sudo warns",
			hostname: "app",
			yml: `zerops:
  - setup: app
    build:
      base: nodejs@22
      prepareCommands:
        - apk add --no-cache python3
      buildCommands:
        - npm install
      deployFiles: [.]
    run:
      start: node index.js
      ports:
        - port: 3000
`,
			wantContains: "sudo",
		},
		{
			name:     "build.prepareCommands with sudo is fine",
			hostname: "app",
			yml: `zerops:
  - setup: app
    build:
      base: nodejs@22
      prepareCommands:
        - sudo apk add --no-cache python3
      buildCommands:
        - npm install
      deployFiles: [.]
    run:
      start: node index.js
      ports:
        - port: 3000
`,
			noWarnings: true,
		},
		{
			name:     "non-package commands dont need sudo",
			hostname: "app",
			yml: `zerops:
  - setup: app
    build:
      deployFiles: [.]
    run:
      base: php-nginx@8.4
      prepareCommands:
        - echo "hello"
`,
			noWarnings: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			wantWarnings := 0
			if !tt.noWarnings {
				wantWarnings = 1
			}
			runValidateTestWithOpts(t, tt.hostname, tt.yml, wantWarnings, tt.wantContains, tt.noWarnings, validateTestOpts{})
		})
	}
}

// TestValidateZeropsYml_DM2_SelfDeployRequiresDotSlash pins DM-2 from
// docs/spec-workflows.md §8 Deploy Modes: self-deploy with narrower-than-[.]
// deployFiles is rejected as a hard error — the source container is the
// target, so a cherry-pick artifact overwrites its own working tree.
func TestValidateZeropsYml_DM2_SelfDeployRequiresDotSlash(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		hostname        string
		yml             string
		wantErrContains string
		noError         bool
	}{
		{
			name:     "self-deploy with [.] passes",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      deployFiles: [.]
    run:
      start: bun run index.ts
      ports:
        - port: 8080
`,
			noError: true,
		},
		{
			name:     "self-deploy with [./] passes",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      deployFiles: [./]
    run:
      start: bun run index.ts
      ports:
        - port: 8080
`,
			noError: true,
		},
		{
			name:     "self-deploy with scalar ./ passes",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      deployFiles: ./
    run:
      start: bun run index.ts
      ports:
        - port: 8080
`,
			noError: true,
		},
		{
			name:     "self-deploy dev with [./out] errors",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      buildCommands:
        - dotnet publish App.csproj -c Release -o out
      deployFiles: [./out]
    run:
      start: dotnet App.dll
      ports:
        - port: 8080
`,
			wantErrContains: "DM-2",
		},
		{
			name:     "self-deploy stage with [./dist] errors (role doesn't matter for DM-2)",
			hostname: "appstage",
			yml: `zerops:
  - setup: appstage
    build:
      buildCommands:
        - bun build src/index.ts --outdir dist
      deployFiles: [dist]
    run:
      start: bun dist/index.js
      ports:
        - port: 8080
`,
			wantErrContains: "deployFiles must be [.]",
		},
		{
			name:     "self-deploy with [./out/~] errors (tilde still not [.]/[./])",
			hostname: "appdev",
			yml: `zerops:
  - setup: appdev
    build:
      deployFiles: [./out/~]
    run:
      start: node server.js
      ports:
        - port: 8080
`,
			wantErrContains: "DM-2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			opts := validateTestOpts{class: DeployClassSelf}
			if tt.wantErrContains != "" {
				opts.wantErrContains = tt.wantErrContains
			}
			runValidateTestWithOpts(t, tt.hostname, tt.yml, 0, "", tt.noError, opts)
		})
	}
}

// TestValidateZeropsYml_DM3_CrossDeployNoSourceExistenceCheck pins DM-3
// from docs/spec-workflows.md §8: cross-deploy's deployFiles is defined
// over the build container's post-buildCommands filesystem, not the
// source tree. ZCP MUST NOT stat-check source-tree existence for
// cross-deploy paths. A source tree that lacks ./out / ./dist / ./build
// is normal, not a warning.
func TestValidateZeropsYml_DM3_CrossDeployNoSourceExistenceCheck(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		yml  string
	}{
		{
			name: "cross-deploy dotnet [./out] without source out",
			yml: `zerops:
  - setup: appstage
    build:
      base: dotnet@9
      buildCommands:
        - dotnet publish App.csproj -c Release -o out
      deployFiles: [./out]
    run:
      start: dotnet App.dll
      ports:
        - port: 8080
`,
		},
		{
			name: "cross-deploy vite [./dist] without source dist",
			yml: `zerops:
  - setup: appstage
    build:
      buildCommands:
        - bun run build
      deployFiles: [./dist]
    run:
      start: bun preview
      ports:
        - port: 8080
`,
		},
		{
			name: "cross-deploy multi-path cherry-pick without any of them in source",
			yml: `zerops:
  - setup: appstage
    build:
      deployFiles:
        - app
        - vendor
        - public
        - nonexistent
    run:
      start: php artisan serve
      ports:
        - port: 8080
`,
		},
		{
			name: "cross-deploy nextjs static [out/~] without source out",
			yml: `zerops:
  - setup: appstage
    build:
      buildCommands:
        - bun run build
      deployFiles:
        - out/~
    run:
      base: static
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// hostname with "stage" suffix so test helper picks role=stage,
			// but the important invariant is class=DeployClassCross.
			runValidateTestWithOpts(t, "appstage", tt.yml, 0, "", true,
				validateTestOpts{class: DeployClassCross})
		})
	}
}

// TestValidateZeropsYml_DM4_YamlShapeOnly is a regression gate for DM-4:
// ZCP client-side pre-flight validates only source-tree-knowable facts.
// This test enumerates what pre-flight DOES check (yaml shape, schema
// coherence, role advisories) and what it does NOT check (post-build
// filesystem). If anyone reintroduces a filesystem-existence check on
// deployFiles paths, cases below that write yaml pointing to
// non-existent paths with a matching buildCommand should still pass
// without warnings — this test is the regression signal.
func TestValidateZeropsYml_DM4_YamlShapeOnly(t *testing.T) {
	t.Parallel()

	// Cross-deploy with deployFiles that would have triggered the old
	// existence check in every hello-world recipe's stage block. No
	// warning must fire — that's the whole point of DM-4.
	ymlWithBuildOutputs := `zerops:
  - setup: appstage
    build:
      base: dotnet@9
      buildCommands:
        - dotnet publish App.csproj -c Release -o out
      deployFiles:
        - ./out
        - ./appsettings.Production.json
    run:
      start: dotnet App.dll
      ports:
        - port: 8080
`

	runValidateTestWithOpts(t, "appstage", ymlWithBuildOutputs, 0, "", true,
		validateTestOpts{class: DeployClassCross})
}

// TestHasPkgInstallWithoutSudo pins the predicate that flags
// `apk add` / `apt-get install` invocations missing the leading `sudo`.
// Runtime user is `zerops`, not root; package installs without sudo fail.
// Pre-fix the test lived in tools/workflow_checks_generate_test.go alongside
// the now-deleted bootstrap `checkGenerate` checker that consumed it; it
// belongs in the same package as the predicate it pins.
func TestHasPkgInstallWithoutSudo(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		commands any
		want     bool
	}{
		{"nil_commands", nil, false},
		{"empty_string", "", false},
		{"sudo_apk_add", "sudo apk add --no-cache php84-ctype", false},
		{"apk_add_no_sudo", "apk add --no-cache php84-ctype", true},
		{"sudo_apt_get", "sudo apt-get install -y php8.4-ctype", false},
		{"apt_get_no_sudo", "apt-get install -y php8.4-ctype", true},
		{"list_with_sudo", []any{"sudo apk add --no-cache php84-ctype"}, false},
		{"list_without_sudo", []any{"apk add --no-cache php84-ctype"}, true},
		{"mixed_list_one_bad", []any{"sudo apk add --no-cache php84-gd", "apk add php84-ctype"}, true},
		{"unrelated_command", []any{"echo hello"}, false},
		{"chained_with_sudo", "sudo apt-get update && sudo apt-get install -y imagemagick", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := HasPkgInstallWithoutSudo(tt.commands)
			if got != tt.want {
				t.Errorf("HasPkgInstallWithoutSudo(%v) = %v, want %v", tt.commands, got, tt.want)
			}
		})
	}
}

// TestCheckReservedEnvNames pins the reserved-env-name preflight against
// the empirically-verified denylist (plans/audit-env-vars-20260515/
// VERIFY-reserved-names.md). Two regimes:
//   - hardReservedEnvKeys reject in either build or run envVariables
//     (case-sensitive — the Zerops API's userDataUseOfSystemKey response)
//   - runScopeReservedEnvKeys pass API validation but crash runtime-init
//     when set in run.envVariables (build.envVariables is OK)
func TestCheckReservedEnvNames(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		runEnv    map[string]string
		buildEnv  map[string]string
		wantErr   bool
		wantInMsg []string
	}{
		// PASS cases — nothing reserved
		{
			name:    "no_env_vars",
			wantErr: false,
		},
		{
			name:    "allowed_run_keys",
			runEnv:  map[string]string{"DATABASE_URL": "postgresql://x", "NODE_ENV": "production", "USER": "foo"},
			wantErr: false,
		},
		{
			name:     "allowed_build_keys",
			buildEnv: map[string]string{"VITE_API_URL": "http://api:3001"},
			wantErr:  false,
		},
		{
			name:     "HOSTNAME_in_build_only_is_ok",
			buildEnv: map[string]string{"HOSTNAME": "0.0.0.0"},
			wantErr:  false,
		},
		// FAIL cases — hard-reserved in run
		{
			name:      "hostname_lowercase_in_run",
			runEnv:    map[string]string{"hostname": "x"},
			wantErr:   true,
			wantInMsg: []string{"run.envVariables.hostname"},
		},
		{
			name:      "PATH_in_run",
			runEnv:    map[string]string{"PATH": "/custom"},
			wantErr:   true,
			wantInMsg: []string{"run.envVariables.PATH"},
		},
		{
			name:      "serviceId_in_run",
			runEnv:    map[string]string{"serviceId": "x"},
			wantErr:   true,
			wantInMsg: []string{"run.envVariables.serviceId"},
		},
		{
			name:      "projectId_in_run",
			runEnv:    map[string]string{"projectId": "x"},
			wantErr:   true,
			wantInMsg: []string{"run.envVariables.projectId"},
		},
		{
			name:      "appVersionId_in_run",
			runEnv:    map[string]string{"appVersionId": "x"},
			wantErr:   true,
			wantInMsg: []string{"run.envVariables.appVersionId"},
		},
		{
			name:      "appVersionName_in_run",
			runEnv:    map[string]string{"appVersionName": "x"},
			wantErr:   true,
			wantInMsg: []string{"run.envVariables.appVersionName"},
		},
		{
			name:      "zeropsSubdomain_in_run",
			runEnv:    map[string]string{"zeropsSubdomain": "x"},
			wantErr:   true,
			wantInMsg: []string{"run.envVariables.zeropsSubdomain"},
		},
		// FAIL cases — hard-reserved in build
		{
			name:      "hostname_lowercase_in_build",
			buildEnv:  map[string]string{"hostname": "x"},
			wantErr:   true,
			wantInMsg: []string{"build.envVariables.hostname"},
		},
		{
			name:      "PATH_in_build",
			buildEnv:  map[string]string{"PATH": "/custom"},
			wantErr:   true,
			wantInMsg: []string{"build.envVariables.PATH"},
		},
		// FAIL cases — run-scope-only reserved
		{
			name:      "HOSTNAME_in_run",
			runEnv:    map[string]string{"HOSTNAME": "0.0.0.0"},
			wantErr:   true,
			wantInMsg: []string{"run.envVariables.HOSTNAME"},
		},
		{
			name:      "Path_capitalized_in_run",
			runEnv:    map[string]string{"Path": "/custom"},
			wantErr:   true,
			wantInMsg: []string{"run.envVariables.Path"},
		},
		{
			name:      "path_lowercase_in_run",
			runEnv:    map[string]string{"path": "/custom"},
			wantErr:   true,
			wantInMsg: []string{"run.envVariables.path"},
		},
		// Combinations
		{
			name:      "mixed_legit_and_reserved",
			runEnv:    map[string]string{"DATABASE_URL": "postgresql://x", "HOSTNAME": "0.0.0.0"},
			wantErr:   true,
			wantInMsg: []string{"run.envVariables.HOSTNAME"},
		},
		{
			name:      "two_reserved_in_run",
			runEnv:    map[string]string{"hostname": "x", "HOSTNAME": "0.0.0.0"},
			wantErr:   true,
			wantInMsg: []string{"run.envVariables.HOSTNAME", "run.envVariables.hostname"},
		},
		{
			name:      "reserved_in_both_scopes",
			buildEnv:  map[string]string{"hostname": "x"},
			runEnv:    map[string]string{"PATH": "/custom"},
			wantErr:   true,
			wantInMsg: []string{"build.envVariables.hostname", "run.envVariables.PATH"},
		},
		// Negative case — keys that LOOK like reserved but aren't
		{
			name:    "case_insensitive_hostname_is_allowed",
			runEnv:  map[string]string{"HOST": "example", "MY_HOSTNAME": "foo"},
			wantErr: false,
		},
		{
			name:    "zeropsSubdomainHost_not_reserved",
			runEnv:  map[string]string{"zeropsSubdomainHost": "custom"},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			entry := &ZeropsYmlEntry{
				Setup: "appdev",
				Build: zeropsYmlBuild{EnvVariables: tt.buildEnv},
				Run:   zeropsYmlRun{EnvVariables: tt.runEnv},
			}
			err := CheckReservedEnvNames(entry)
			if tt.wantErr && err == nil {
				t.Fatal("expected error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if err != nil {
				msg := err.Error()
				for _, want := range tt.wantInMsg {
					if !strings.Contains(msg, want) {
						t.Errorf("error message missing %q\n\tgot: %s", want, msg)
					}
				}
			}
		})
	}
}

// TestReservedEnvNames_AtomCoverage is a drift detector for the
// reserved-key set: every key in hardReservedEnvKeys + runScopeReservedEnvKeys
// must appear in develop-reserved-env-names.md so the atom and the
// preflight stay in sync. If code adds a key but the atom doesn't list
// it, agents reading the atom will be surprised when the preflight
// rejects. If the atom lists a key the code doesn't enforce, agents
// avoid a key the platform actually accepts.
//
// Pinned by VERIFY-reserved-names.md §E1+E3 — the empirical set from
// 26 probes against eval-zcp on 2026-05-16.
func TestReservedEnvNames_AtomCoverage(t *testing.T) {
	t.Parallel()

	atomPath := "../content/atoms/develop-reserved-env-names.md"
	body, err := os.ReadFile(atomPath)
	if err != nil {
		t.Fatalf("read reserved-env atom: %v", err)
	}
	atomText := string(body)

	for key := range hardReservedEnvKeys {
		// Backtick-wrapped key is the atom's citation convention.
		if !strings.Contains(atomText, "`"+key+"`") {
			t.Errorf("hardReservedEnvKeys has %q but develop-reserved-env-names.md doesn't cite it (expected `%s` in backticks)", key, key)
		}
	}
	for key := range runScopeReservedEnvKeys {
		if !strings.Contains(atomText, "`"+key+"`") {
			t.Errorf("runScopeReservedEnvKeys has %q but develop-reserved-env-names.md doesn't cite it (expected `%s` in backticks)", key, key)
		}
	}
}

// TestValidateZeropsYmlContent_ZeropsYmlRepo_NamesZeropsYml proves a repo that
// keeps zerops.yml sees that name in the content-path findings, never zerops.yaml.
func TestValidateZeropsYmlContent_ZeropsYmlRepo_NamesZeropsYml(t *testing.T) {
	t.Parallel()
	empty, _ := ValidateZeropsYmlContent([]byte("zerops: []\n"), "zerops.yml", "app", "", DeployClassCross)
	missing, _ := ValidateZeropsYmlContent([]byte("zerops:\n  - setup: other\n"), "zerops.yml", "app", "", DeployClassCross)
	bad, _ := ValidateZeropsYmlContent([]byte("zerops: [\n"), "zerops.yml", "app", "", DeployClassCross)
	for _, w := range [][]string{empty, missing, bad} {
		if len(w) != 1 || !strings.Contains(w[0], "zerops.yml") || strings.Contains(w[0], "zerops.yaml") {
			t.Errorf("warnings = %q, want one naming zerops.yml only", w)
		}
	}
}

// A deploy of setups written as `extends: base` warned "build.deployFiles is
// empty" though base held them: the platform resolves extends before it
// builds, so the warnings read the setup as the platform resolves it —
// recursive key by key, lists replaced whole, a null key removed, chains and
// lists of parents in order.
func TestValidateZeropsYml_ASetupThatExtendsABaseIsCheckedAsThePlatformResolvesIt(t *testing.T) {
	t.Parallel()
	const yml = `zerops:
  - setup: base
    build:
      base: python@3.12
      buildCommands: [uv sync]
      deployFiles: ./
    run:
      base: python@3.12
      start: uv run app
      ports:
        - port: 8000
      envVariables:
        LOG_LEVEL: info
  - setup: logging
    run:
      envVariables:
        LOG_STYLE: json
  - setup: apidev
    extends: base
    run:
      start: zcp-devsup run
  - setup: apistage
    extends: [base, logging]
    build:
      deployFiles: [dist]
  - setup: workerstage
    extends: apistage
    run:
      ports: null
`
	tests := []struct {
		setup string
		class DeployClass
		want  []string
	}{
		{setup: "apidev", class: DeployClassSelf, want: nil},
		{setup: "apistage", class: DeployClassCross, want: nil},
		{setup: "workerstage", class: DeployClassCross, want: []string{"run.ports is empty — the service runs as a worker: no port is exposed and verify runs no HTTP check; declare run.ports if it serves HTTP"}},
	}
	for _, tt := range tests {
		t.Run(tt.setup, func(t *testing.T) {
			t.Parallel()
			warnings, err := ValidateZeropsYmlContent([]byte(yml), "zerops.yaml", tt.setup, "python@3.12", tt.class)
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if !slices.Equal(warnings, tt.want) {
				t.Fatalf("warnings = %q, want %q", warnings, tt.want)
			}
		})
	}

	doc, err := ParseZeropsYmlContent([]byte(yml), "zerops.yaml")
	if err != nil {
		t.Fatal(err)
	}
	stage := doc.FindEntry("apistage")
	if got := stage.DeployFilesList(); !slices.Equal(got, []string{"dist"}) {
		t.Errorf("apistage deployFiles = %q, want its own list replacing base's", got)
	}
	if stage.Run.Start != "uv run app" || stage.Run.EnvVariables["LOG_LEVEL"] != "info" || stage.Run.EnvVariables["LOG_STYLE"] != "json" {
		t.Errorf("apistage run = %+v, want base's start and both parents' env merged", stage.Run)
	}
	if dev := doc.FindEntry("apidev"); dev.Run.Start != "zcp-devsup run" || len(dev.Run.Ports) != 1 {
		t.Errorf("apidev run = %+v, want its own start over base's ports", dev.Run)
	}
}

// extends that loops back on itself still parses, as far as it resolves: the
// platform's own validation names the cycle.
func TestParseZeropsYml_AnExtendsCycleResolvesWhatItCanAndEnds(t *testing.T) {
	t.Parallel()
	const yml = `zerops:
  - setup: a
    extends: [b, a]
    run: {start: a}
  - setup: b
    extends: a
    build: {deployFiles: ./}
`
	doc, err := ParseZeropsYmlContent([]byte(yml), "zerops.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if a := doc.FindEntry("a"); a.Run.Start != "a" || !slices.Equal(a.DeployFilesList(), []string{"./"}) {
		t.Errorf("a = %+v, want its own start and b's deployFiles", *a)
	}
}
