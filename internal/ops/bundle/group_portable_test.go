package bundle

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/recipe"
)

// witness: internal/ops/bundle/group_portable.go | 		case tier.Hostnames[host] != "": → 		case false:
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
        STORE_URL: http://appstage.zerops:3000
        SITE: https://appstage-a012-3000.prg1.zerops.app
        OTHER: https://appstage-b999-3000.prg1.zerops.app
        CONTACT: help@appstage
        LIVE_URL: wss://apistage-${zeropsSubdomainHost}-9000.${zeropsLocation}.zerops.app
        COOKIE_DOMAIN: apistage-${zeropsSubdomainHost}.prg1.zerops.app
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
	// The composer's names: Stage and Small Production run the stages as api
	// and app, and Small Production holds the storefront back as a person
	// named it; the AI Agent tier runs everything under the Mate's names.
	tier := func(index int, title string, hosts map[string]string) recipe.Tier {
		return recipe.Tier{Index: index, Title: title, Hostnames: hosts, ImportYAML: "services:\n  - hostname: db\n"}
	}
	layout := recipe.Layout{Tiers: []recipe.Tier{
		tier(0, "AI Agent", nil),
		tier(3, "Stage", map[string]string{"apistage": "api", "appstage": "app"}),
		tier(4, "Small Production", map[string]string{"apistage": "api", "appstage": "shop"}),
	}}
	in := GroupRecipeInputs{Runtimes: runtimes, MateSubdomainHost: "a012.prg1.zerops.app"}
	got := in.MateHostsInSetups(layout)
	for _, want := range []string{
		`setup "api" of apipool's zerops.yaml names "apistage" in run.envVariables.PUBLIC_URL: Stage and Small Production call it "api"`,
		`setup "api" of apipool's zerops.yaml names "appstage" in run.envVariables.STORE_URL: Stage calls it "app", Small Production calls it "shop"`,
		`setup "api" of apipool's zerops.yaml names "appstage" in run.envVariables.SITE: Stage calls it "app", Small Production calls it "shop"`,
		`setup "api" of apipool's zerops.yaml names "apistage" in run.envVariables.LIVE_URL: Stage and Small Production call it "api"`,
		`setup "api" of apipool's zerops.yaml names "apistage" in run.envVariables.COOKIE_DOMAIN: Stage and Small Production call it "api"`,
		`setup "app" of apppool's zerops.yaml names "apistage" in build.envVariables.API_URL: Stage and Small Production call it "api"`,
	} {
		if !strings.Contains(strings.Join(got, "\n"), want) {
			t.Errorf("lines do not say %q:\n%s", want, strings.Join(got, "\n"))
		}
	}
	if len(got) != 6 {
		t.Errorf("lines = %d, want 6 — a pool setup, managed references, own variables and the subdomain label name nothing:\n%s", len(got), strings.Join(got, "\n"))
	}
	in.Runtimes = []GroupRuntime{{DevHostname: "apipool", ZeropsYAMLBody: "zerops:\n  - setup: api\n    run:\n      envVariables:\n        DB: ${db_hostname}\n", Stages: []GroupStage{{Hostname: "apistage", SetupName: "api"}}}}
	if lines := in.MateHostsInSetups(layout); len(lines) != 0 {
		t.Errorf("a portable setup is named: %v", lines)
	}
}
