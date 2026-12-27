package bundle

import (
	"maps"
	"slices"
	"testing"
)

func TestBuildGroupRecipe_GroupEnvironmentsNameTheirOwnRuntimes(t *testing.T) {
	t.Parallel()
	in := groupInputsFixture()
	in.ProjectEnvs = []ProjectEnvVar{
		{Key: "API_INTERNAL_URL", Value: "http://apistage:3000"},
		{Key: "API_PUBLIC_KEY", Value: "${apistage_PUBLIC_KEY}"},
		{Key: "DB_HOST", Value: "${db_hostname}"},
	}
	in.Runtimes[0].Stages[0].ServiceEnvs = []ProjectEnvVar{{Key: "SELF_URL", Value: "https://apistage-${zeropsSubdomainHost}-3000.prg1.zerops.app"}}
	layout, _, err := BuildGroupRecipe(in)
	if err != nil {
		t.Fatalf("BuildGroupRecipe: %v", err)
	}
	asWritten := map[string]string{"API_INTERNAL_URL": "http://apistage:3000", "API_PUBLIC_KEY": "${apistage_PUBLIC_KEY}", "DB_HOST": "${db_hostname}"}
	promoted := map[string]string{"API_INTERNAL_URL": "http://api:3000", "API_PUBLIC_KEY": "${api_PUBLIC_KEY}", "DB_HOST": "${db_hostname}"}
	tests := []struct {
		tier, host, selfURL string
		project             map[string]string
	}{
		{"AI Agent", "apistage", "https://apistage-${zeropsSubdomainHost}-3000.prg1.zerops.app", asWritten},
		{"Stage", "api", "https://api-${zeropsSubdomainHost}-3000.prg1.zerops.app", promoted},
		{"Small Production", "api", "https://api-${zeropsSubdomainHost}-3000.prg1.zerops.app", promoted},
	}
	for _, tt := range tests {
		t.Run(tt.tier, func(t *testing.T) {
			t.Parallel()
			body := tierBody(t, layout.Tiers, tt.tier)
			project := mappingValue(tierMapping(t, body), "project")
			if got := scalarMap(mappingValue(project, "vault")); !maps.Equal(got, tt.project) {
				t.Errorf("vault = %v, want %v", got, tt.project)
			}
			secrets := scalarMap(mappingValue(serviceNode(t, body, tt.host), "vault"))
			if got := secrets["SELF_URL"]; got != tt.selfURL {
				t.Errorf("%s SELF_URL = %q, want %q", tt.host, got, tt.selfURL)
			}
		})
	}
}

// witness: internal/ops/wiring/wiring.go | case kindBare, kindHostPort, kindURLHost: → case kindHostPort, kindURLHost:
func TestBuildGroupRecipe_WRTier_ABareHostnameValueNamesTheTiersPart(t *testing.T) {
	t.Parallel()
	in := groupInputsFixture()
	in.ProjectEnvs = []ProjectEnvVar{{Key: "API_HOST", Value: "apistage"}, {Key: "API_ADDR", Value: "apistage:3000"}}
	layout, _, err := BuildGroupRecipe(in)
	if err != nil {
		t.Fatalf("BuildGroupRecipe: %v", err)
	}
	for tier, want := range map[string]map[string]string{
		"Stage":    {"API_HOST": "api", "API_ADDR": "api:3000"},
		"AI Agent": {"API_HOST": "apistage", "API_ADDR": "apistage:3000"},
	} {
		project := mappingValue(tierMapping(t, tierBody(t, layout.Tiers, tier)), "project")
		if got := scalarMap(mappingValue(project, "vault")); !maps.Equal(got, want) {
			t.Errorf("%s vault = %v, want %v", tier, got, want)
		}
	}
}

// GS-DRAFTPART — A part a Draft adds is in no tier, and a project variable
// naming it is written in Stage and Small Production under the name the part
// gets there once its Draft merges; a name another service of theirs has is
// not given, and the AI Agent tier keeps the value as the Mate runs it.
// witness: internal/ops/bundle/group.go | slices.Concat(inputs.DraftParts, inputs.promotedElsewhere(otherMates)) → slices.Concat(inputs.promotedElsewhere(otherMates))
// witness: internal/ops/bundle/group_rename.go | if taken[name] || platform → if platform
// witness: internal/ops/bundle/group_rename.go | half != name && (half == stage || i == 0) { → half != name && (half == stage || i >= 0) {
// witness: internal/ops/bundle/group_rename.go | !runs && half → (runs || !runs) && half
func TestBuildGroupRecipe_GSDraftPart_AValueNamingAPartOfAnotherDraftReadsRightInEveryTier(t *testing.T) {
	t.Parallel()
	in := groupInputsFixture()
	in.DraftParts = []DraftPart{{DevHostname: "sitepool", Stages: []string{"sitestage", "sitejobsstage"}}, {DevHostname: "clashpool", Stages: []string{"apistage"}}, {DevHostname: "dbpool", Stages: []string{"dbstage", "dbjobsstage"}},
		// A new stage of the pair the recipe carries: its dev half keeps the
		// name the carried stage gives it.
		{DevHostname: "apidev", Stages: []string{"apijobsstage"}}}
	written := map[string]string{
		"SITE_URL":  "https://sitestage-${zeropsSubdomainHost}-3000.prg1.zerops.app",
		"SITE_HOST": "sitepool",
		"JOBS_URL":  "http://sitejobsstage:8080",
		"DB_PAGE":   "http://dbstage:8080",
		"DB_HOST":   "dbpool",
		"API_HOST":  "apidev",
		"API_JOBS":  "http://apijobsstage:8080",
	}
	for key, value := range written {
		in.ProjectEnvs = append(in.ProjectEnvs, ProjectEnvVar{Key: key, Value: value})
	}
	layout, _, err := BuildGroupRecipe(in)
	if err != nil {
		t.Fatalf("BuildGroupRecipe: %v", err)
	}
	merged := map[string]string{
		"SITE_URL":  "https://site-${zeropsSubdomainHost}-3000.prg1.zerops.app",
		"SITE_HOST": "site",
		"JOBS_URL":  "http://sitejobs:8080",
		"DB_PAGE":   "http://dbstage:8080",
		"DB_HOST":   "dbpool",
		"API_HOST":  "api",
		"API_JOBS":  "http://apijobs:8080",
	}
	for tier, want := range map[string]map[string]string{"AI Agent": written, "Stage": merged, "Small Production": merged} {
		body := tierBody(t, layout.Tiers, tier)
		vault := scalarMap(mappingValue(mappingValue(tierMapping(t, body), "project"), "vault"))
		for key, value := range want {
			if vault[key] != value {
				t.Errorf("%s %s = %q, want %q", tier, key, vault[key], value)
			}
		}
		for _, host := range []string{"site", "sitestage", "sitepool"} {
			if slices.Contains(TierHostnames(body), host) {
				t.Errorf("%s carries %s, a part main does not know yet", tier, host)
			}
		}
	}
}
