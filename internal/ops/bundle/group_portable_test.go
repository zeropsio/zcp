package bundle

import (
	"strings"
	"testing"
)

// witness: internal/ops/bundle/group_portable.go | 			if stem, ok := strings.CutSuffix(st.Hostname, "stage"); ok && stem != "" { → 			if stem, ok := strings.CutSuffix(st.Hostname, "stage"); ok && stem == "" {
func TestGroupSetup_GSPortable_AMateHostnameInAStageSetupIsNamed(t *testing.T) {
	t.Parallel()
	const shop = `zerops:
  - setup: apipool
    run:
      envVariables:
        STORE_URL: http://apistage:9000
  - setup: api
    run:
      envVariables:
        DATABASE_URL: ${db_connectionString}
        OWN_URL: ${zeropsSubdomain}
        PUBLIC_URL: https://apistage-${zeropsSubdomainHost}-9000.prg1.zerops.app
        STORE_URL: http://appstage:3000
  - setup: app
    build:
      envVariables:
        API_URL: ${apistage_zeropsSubdomain}
    run:
      envVariables:
        LOG_LEVEL: info
`
	runtimes := []GroupRuntime{
		{DevHostname: "apipool", ZeropsYAMLBody: shop, Stages: []GroupStage{{Hostname: "apistage", SetupName: "api"}}},
		{DevHostname: "apppool", ZeropsYAMLBody: shop, Stages: []GroupStage{{Hostname: "appstage", SetupName: "app"}}},
	}
	got := MateHostsInSetups(runtimes)
	for _, want := range []string{
		`setup "api" of apipool's zerops.yaml names "apistage" in run.envVariables.PUBLIC_URL: Stage and production call it "api"`,
		`setup "api" of apipool's zerops.yaml names "appstage" in run.envVariables.STORE_URL: Stage and production call it "app"`,
		`setup "app" of apppool's zerops.yaml names "apistage" in build.envVariables.API_URL: Stage and production call it "api"`,
	} {
		if !strings.Contains(strings.Join(got, "\n"), want) {
			t.Errorf("lines do not say %q:\n%s", want, strings.Join(got, "\n"))
		}
	}
	if len(got) != 3 {
		t.Errorf("lines = %d, want 3 — a pool setup, managed references, own variables and the subdomain label name nothing:\n%s", len(got), strings.Join(got, "\n"))
	}
	if lines := MateHostsInSetups([]GroupRuntime{{DevHostname: "apipool", ZeropsYAMLBody: "zerops:\n  - setup: api\n    run:\n      envVariables:\n        DB: ${db_hostname}\n", Stages: []GroupStage{{Hostname: "apistage", SetupName: "api"}}}}); len(lines) != 0 {
		t.Errorf("a portable setup is named: %v", lines)
	}
}
