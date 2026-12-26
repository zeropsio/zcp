package bundle

import (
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
// witness: internal/ops/bundle/group_absent.go | len(kept) == len(items) || other { → len(kept) == len(items) || other && false {
func TestBuildGroupRecipe_GSAbsent_AValueNamingAServiceTheTierLeavesOut(t *testing.T) {
	t.Parallel()
	mailpit := GroupUtility{Hostname: "mailpit", ServiceType: "alpine@3.21", BuildFromGit: "https://github.com/zerops-recipe-apps/mailpit-app"}
	search := GroupUtility{Hostname: "search", ServiceType: "ubuntu@24.04", BuildFromGit: "https://github.com/acme/search"}
	const carried, asked, leftOut = "carried", "asked", "empty"
	tests := []struct {
		name, value, names string
		stage, production  string
		stageValue         string
		choices            map[string]bool
		released           []string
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
				in.Utilities = []GroupUtility{mailpit, search}
				in.ProjectHostnames = append(in.ProjectHostnames, "mailpit", "search")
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
						if want = carried; owner != "" {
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
