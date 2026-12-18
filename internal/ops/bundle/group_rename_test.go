package bundle

import (
	"maps"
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

// witness: internal/ops/wiring/wiring.go | case kindBare: → case -2:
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
