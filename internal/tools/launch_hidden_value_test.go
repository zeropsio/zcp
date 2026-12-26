package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/tools/launch_existing.go | if warning, held := bundle.HeldBack("env", env, bucket); held { → if warning, held := bundle.HeldBack("env", env, bucket); held && false {
// witness: internal/tools/launch_bundle_compose.go | Sensitive: e.Sensitive, Masked: e.Masked → Sensitive: false, Masked: e.Masked
// witness: internal/tools/launch_bundle_compose.go | Sensitive: e.Sensitive, Masked: e.Masked → Sensitive: e.Sensitive, Masked: false
func TestLaunchHiddenValue_LTHIDDEN_AGivenProjectGetsThePlaceholderAndTheExportToo(t *testing.T) {
	t.Parallel()
	const hidden = "blue" + "-and-" + "hidden"
	plain := map[string]topology.SecretClassification{"COLOR": topology.SecretClassPlainConfig}
	for _, content := range []string{hidden, platform.MaskedEnvValue} {
		t.Run("given project/"+content, func(t *testing.T) {
			t.Parallel()
			envs := bundleProjectEnvsFromSource([]platform.ProjectEnvVar{{Key: "COLOR", Content: content, Sensitive: true}})
			out, warnings, err := applyClassificationToProjectEnvs(envs, plain)
			if err != nil || len(out) != 1 {
				t.Fatalf("emissions = %+v, %v", out, err)
			}
			if out[0].Value != bundle.ExternalSecretPlaceholder || !out[0].Sensitive {
				t.Errorf("COLOR = %+v, want the placeholder, sensitive", out[0])
			}
			if said := strings.Join(warnings, " "); !strings.Contains(said, "COLOR") || strings.Contains(said, hidden) {
				t.Errorf("warnings = %q, want COLOR named and its value not", said)
			}
		})
		t.Run("a service's/"+content, func(t *testing.T) {
			t.Parallel()
			client := platform.NewMock().WithServiceEnv("svc", []platform.ServiceEnvVar{{ID: "1", Key: "COLOR", Content: content, Sensitive: content == hidden}})
			rows, err := ops.FetchServiceEnv(t.Context(), client, "svc")
			if err != nil {
				t.Fatal(err)
			}
			built, err := bundle.BuildExport(bundle.BundleInputs{
				ProjectName: "demo", TargetHostname: "app", ServiceType: "nodejs@22", SetupName: "app",
				RepoURL:        "https://github.com/example/app.git",
				ZeropsYAMLBody: "zerops:\n  - setup: app\n    run:\n      base: nodejs@22\n      start: node server.js\n",
				ServiceEnvs:    serviceUserEnvsToBundleSecrets(rows),
			}, plain)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(built.ImportYAML, hidden) || !strings.Contains(built.ImportYAML, bundle.ExternalSecretPlaceholder) {
				t.Errorf("want the placeholder and never the value:\n%s", built.ImportYAML)
			}
			if said := strings.Join(built.Warnings, " "); !strings.Contains(said, "hidden in the source project") {
				t.Errorf("warnings = %q, want why COLOR was left out", said)
			}
		})
	}
}
