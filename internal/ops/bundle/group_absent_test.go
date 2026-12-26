package bundle

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// TestBuildGroupRecipe_GSAbsent_AValueNamingAServiceTheTierLeavesOut (GS-ABSENT):
// a variable naming a service of the Mate's project against where that service
// runs — on development alone, on every tier, or on Stage with something else
// in its place on Production. A tier that runs it carries the value; one that
// does not leaves it for a person to set and says what it names; a link to a
// page of the Mate's own is written empty and no secret, so HQ asks nobody.
//
// witness: internal/ops/bundle/group_env.go | fields = append(fields, yamlField{key: env.Key, value: vaultValue{}}) →
// witness: internal/ops/bundle/group_absent.go | 	if len(t.absent) == 0 { → 	if len(t.absent) >= 0 {
// witness: internal/ops/bundle/group_absent.go | if found == nil || connection && found[1] == "" { → if found == nil {
// witness: internal/ops/bundle/group_absent.go | (?:([A-Za-z][A-Za-z0-9+.-]*)://)? → (?:(https?)://)?
// witness: internal/ops/bundle/group_service_in.go | 				part = parts[0] → 				_ = parts[0]
// witness: internal/ops/bundle/group_service_in.go | if part, found := plan.partOf(host); found { → if part, found := plan.partOf(host); found && part.mateWired {
// witness: internal/ops/bundle/group_service_in.go | || !said && devOnlyName(host) { → || said && devOnlyName(host) {
// witness: internal/ops/bundle/group_absent.go | 	value = strings.ReplaceAll(value, subdomainHostReference, label) → 	_ = subdomainHostReference
func TestBuildGroupRecipe_GSAbsent_AValueNamingAServiceTheTierLeavesOut(t *testing.T) {
	t.Parallel()
	mailpit := GroupUtility{Hostname: "mailpit", ServiceType: "alpine@3.21", BuildFromGit: "https://github.com/zerops-recipe-apps/mailpit-app"}
	search := GroupUtility{Hostname: "search", ServiceType: "ubuntu@24.04", BuildFromGit: "https://github.com/acme/search"}
	const carried, asked, leftOut, inHeader = "carried", "asked", "empty", "said in the header alone"
	tests := []struct {
		name, value, names string
		stage, production  string
		stageValue         string
		choices            map[string]bool
		released           []string
		unbuilt            bool
		pair               string
	}{
		{name: "development only, by hostname", value: "mailpit", names: "mailpit", stage: asked, production: asked},
		{name: "development only, by address", value: "smtp://mailpit:1025", names: "mailpit", stage: asked, production: asked},
		{name: "development only, by reference", value: "${mailpit_hostname}", names: "mailpit", stage: asked, production: asked},
		{name: "development only, by its public address", value: "https://mailpit-a012-8025.prg1.zerops.app", names: "mailpit", stage: leftOut, production: leftOut},
		{name: "development only, one of a list", value: "https://shop.example,https://mailpit-a012-8025.prg1.zerops.app", stage: carried, production: carried, stageValue: "https://shop.example"},
		{name: "development only, in a connection string", value: "smtp://mailpit:1025,db:5432/app", names: "mailpit", stage: asked, production: asked},
		{name: "development only, its page", value: "https://mailpit-a012-8025.prg1.zerops.app/inbox", names: "mailpit", stage: leftOut, production: leftOut},
		{name: "development only, among others by spaces", value: "https://shop.example https://mailpit-a012-8025.prg1.zerops.app", names: "mailpit", stage: asked, production: asked},
		{name: "replaced on production, by its public address", value: "https://search-a012-7700.prg1.zerops.app", names: "search", stage: carried, production: asked},
		{name: "development only, by the public address any project reads", value: "https://mailpit-${zeropsSubdomainHost}-8025.prg1.zerops.app", names: "mailpit", stage: leftOut, production: leftOut},
		{name: "a mail catcher from no public repository", value: "smtp://mailpit:1025", names: "mailpit", stage: asked, production: asked, unbuilt: true},
		{name: "a runtime from no public repository a person keeps here", value: "http://search:7700", names: "search", stage: asked, production: asked, unbuilt: true, choices: map[string]bool{"search": true}},
		{name: "a runtime from no public repository nobody spoke of", value: "http://search:7700", stage: carried, production: carried, unbuilt: true},
		{name: "a part of this Mate alone, by its dev half", value: "http://toolsdev:3000", names: "toolsdev", stage: asked, production: asked, choices: map[string]bool{"toolsstage": true}},
		{name: "a part of every tier, by its dev half", value: "http://toolsdev:3000", stage: carried, production: carried, stageValue: "http://tools:3000"},
		{name: "a part of every tier whose dev half is named as a mail catcher", value: "http://maildev:3000", stage: carried, production: carried, stageValue: "http://mail:3000", pair: "mail"},
		{name: "development only, first of a list with an app's origin", value: "https://mailpit-${zeropsSubdomainHost}-8025.prg1.zerops.app,https://shop.example,capacitor://localhost", stage: carried, production: carried, stageValue: "https://shop.example,capacitor://localhost"},
		{name: "development only, last of a list with an app's origin", value: "capacitor://localhost,https://*.shop.example,https://mailpit-a012-8025.prg1.zerops.app", stage: carried, production: carried, stageValue: "capacitor://localhost,https://*.shop.example"},
		{name: "a word that only looks like it", value: "mailpit-like", stage: carried, production: carried},
		{name: "replaced on production", value: "http://search:7700", names: "search", stage: carried, production: asked},
		{name: "on every tier", value: "http://search:7700", stage: carried, production: carried, released: []string{"search"}},
		{name: "the person carries it, a release cannot", value: "mailpit", names: "mailpit", stage: carried, production: asked, choices: map[string]bool{"mailpit": false}},
	}
	for _, tt := range tests {
		for _, owner := range []string{"kiosk", ""} {
			t.Run(tt.name+"/"+owner, func(t *testing.T) {
				t.Parallel()
				in := kioskAsItRuns()
				if !tt.unbuilt {
					in.Utilities = []GroupUtility{mailpit, search}
				}
				tools := in.Runtimes[0]
				pair := cmp.Or(tt.pair, "tools")
				tools.DevHostname, tools.RepoURL = pair+"dev", "https://hq.example/git/org/kiosk/toolsdev.git"
				tools.Stages = []GroupStage{{Hostname: pair + "stage", SetupName: "prod", ServiceType: "nodejs@22"}}
				in.Runtimes = append(in.Runtimes, tools)
				in.ProjectHostnames = append(in.ProjectHostnames, "mailpit", "search", pair+"dev", pair+"stage")
				in.MateOnly, in.ReleasedHosts = tt.choices, tt.released
				vars := []ProjectEnvVar{{Key: "SMTP_ADDRESS", Value: tt.value}, {Key: "SMTP_PORT", Value: "1025"}}
				if owner == "" {
					in.ProjectEnvs = append(in.ProjectEnvs, vars...)
				} else {
					in.Runtimes[0].Stages[0].ServiceEnvs = append(in.Runtimes[0].Stages[0].ServiceEnvs, vars...)
				}
				layout, warnings, err := BuildGroupRecipe(in)
				if err != nil {
					t.Fatalf("BuildGroupRecipe: %v", err)
				}
				for _, tier := range layout.Tiers {
					want, host := tt.stage, owner
					switch tier.Title {
					case "Small Production":
						want = tt.production
					case "AI Agent":
						if want = carried; tt.unbuilt && tt.names != "" {
							want = inHeader
						}
						if owner != "" {
							host = "kioskstage"
						}
					}
					value := tt.value
					if tier.Title != "AI Agent" && tt.stageValue != "" {
						value = tt.stageValue
					}
					got, written := tierVaultValue(t, tier.ImportYAML, host, "SMTP_ADDRESS")
					step := UnsetStep(tier, "kiosk - Pip", nil)
					asks := strings.Contains(step, "SMTP_ADDRESS")
					switch want {
					case carried:
						if got != value || asks {
							t.Errorf("tier %q: %q (written %v), asked %v; want %q carried", tier.Title, got, written, asks, value)
						}
					case asked:
						if got != "" || written != (owner == "") {
							t.Errorf("tier %q carries %q (written %v), an address of %s, which it does not run", tier.Title, got, written, tt.names)
						}
						for _, says := range []string{tt.names, "a real mail service", "SMTP_PORT"} {
							if !strings.Contains(step, says) {
								t.Errorf("tier %q's step does not say %q: %s", tier.Title, says, step)
							}
						}
					case inHeader:
						header := strings.Join(strings.Fields(strings.ReplaceAll(tier.ImportYAML, "#", "")), " ")
						if got != "" || written != (owner == "") || asks || !strings.Contains(header, fmt.Sprintf("it names %q, a service this environment does not run", tt.names)) {
							t.Errorf("tier %q: %q (written %v), asked %v; want no value and the header naming %s", tier.Title, got, written, asks, tt.names)
						}
					case leftOut:
						if got != "" || !written || asks || !strings.Contains(tier.ImportYAML, "SMTP_ADDRESS: \"\"\n") {
							t.Errorf("tier %q: %q (written %v), asked %v; want it empty and no secret, nobody asked", tier.Title, got, written, asks)
						}
						if !slices.ContainsFunc(warnings, func(w string) bool {
							return strings.HasPrefix(w, tier.Title+" leaves SMTP_ADDRESS empty in") && strings.Contains(w, tt.names)
						}) {
							t.Errorf("no warning says that %s leaves it out: %v", tier.Title, warnings)
						}
					}
				}
			})
		}
	}
}
