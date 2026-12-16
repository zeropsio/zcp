package ops

import (
	"context"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/platform"
)

// tierWithParts is an application's AI Agent tier as a recipe writes it: the
// container's own services, a managed database and two pooled parts, the
// stage built from a repository in HQ.
const tierWithParts = `#zeropsPreprocessor=on
project:
  name: shop
  envVariables:
    APP_KEY: <@generateRandomString(<32>)>
services:
  - hostname: db
    type: postgresql@17
    mode: NON_HA
  - hostname: apipool
    type: swarm@1
    minContainers: 0
    maxContainers: 3
    verticalAutoscaling:
      minRam: 1
  - hostname: apistage
    type: nodejs@22
    buildFromGit: https://hq.example/git/org-1/app-1/api
    zeropsSetup: api
    priority: 5
    envSecrets:
      API_TOKEN: <@generateRandomString(<24>)>
  - hostname: shoppool
    type: swarm@1
`

// witness: internal/ops/import_tier.go | var tierCodeKeys = []string{"buildFromGit", "zeropsSetup", "startWithoutCode"} → var tierCodeKeys = []string{"startWithoutCode"}
func TestTierServicesImport_IMTierPart_TheTiersEntriesWithoutTheirBuild(t *testing.T) {
	t.Parallel()
	content, err := TierServicesImport(tierWithParts, []string{"apipool", "apistage"})
	if err != nil {
		t.Fatal(err)
	}
	if preprocessorHeader(content) == "" {
		t.Errorf("the import lost the tier's preprocessor line:\n%s", content)
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc["project"]; ok {
		t.Errorf("the import carries the tier's project block:\n%s", content)
	}
	services, _ := doc["services"].([]any)
	got := map[string]map[string]any{}
	for _, raw := range services {
		entry, _ := raw.(map[string]any)
		hostname, _ := entry["hostname"].(string)
		got[hostname] = entry
	}
	if len(got) != 2 || got["apipool"] == nil || got["apistage"] == nil {
		t.Fatalf("services = %v, want apipool and apistage alone", services)
	}
	stage := got["apistage"]
	for _, key := range []string{"buildFromGit", "zeropsSetup", "startWithoutCode"} {
		if _, ok := stage[key]; ok {
			t.Errorf("apistage keeps %s: %v", key, stage)
		}
	}
	if stage["type"] != "nodejs@22" || stage["priority"] != 5 || stage["envSecrets"] == nil {
		t.Errorf("apistage = %v, want its type, priority and secrets as the tier writes them", stage)
	}
	if pool := got["apipool"]; pool["type"] != "swarm@1" || pool["maxContainers"] != 3 || pool["verticalAutoscaling"] == nil {
		t.Errorf("apipool = %v, want its type and scale as the tier writes them", pool)
	}
	if _, err := TierServicesImport(tierWithParts, []string{"cartpool"}); err == nil {
		t.Error("a hostname the tier does not name was imported")
	}
}

// tierWithVariables is a tier whose project block carries the project's
// variables: a plain one, a generated secret in the vault's object form and
// one in the deprecated envVariables, and a key the project already holds.
const tierWithVariables = `#zeropsPreprocessor=on
project:
  name: shop
  corePackage: LIGHT
  vault:
    API_URL: http://apistage:8080
    SHOP_SECRET: {value: <@generateRandomString(<24>)>, sensitive: true}
    APP_KEY: <@generateRandomString(<32>)>
  envVariables:
    CART_TTL: "3600"
services:
  - hostname: apipool
    type: swarm@1
`

// witness: internal/ops/import_tier.go | if key == "" || seen[strings.ToUpper(key)] || has(key) { → if key == "" || seen[strings.ToUpper(key)] {
// witness: internal/ops/import_tier.go | held[strings.ToUpper(v.Key)] = true → held[v.Key] = true
func TestTierProjectVariables_IMTierVars_TheProjectGetsOnlyWhatItLacks(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithProjectEnv([]platform.ProjectEnvVar{
		{ID: "env-1", Key: "APP_KEY", Content: "the project's own", Sensitive: true},
		{ID: "env-2", Key: "zeropsSubdomainHost", Content: "abc"},
	})
	keys, err := AddTierProjectVariables(context.Background(), mock, "proj-1", tierWithVariables)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"API_URL", "CART_TTL", "SHOP_SECRET"}; !slices.Equal(keys, want) {
		t.Errorf("added %v, want %v", keys, want)
	}
	if n := mock.CallCount("DeleteProjectEnv"); n != 0 {
		t.Errorf("%d of the project's variables were replaced, want none", n)
	}
	created := map[string]platform.CapturedProjectEnvCreate{}
	for _, c := range mock.CapturedProjectEnvCreations {
		created[c.Key] = c
	}
	if _, ok := created["APP_KEY"]; ok || len(created) != 3 {
		t.Fatalf("created %v, want API_URL, CART_TTL and SHOP_SECRET alone", created)
	}
	if c := created["API_URL"]; c.Content != "http://apistage:8080" {
		t.Errorf("API_URL = %q, want the tier's value", c.Content)
	}
	if c := created["SHOP_SECRET"]; !c.Sensitive || len(c.Content) != 24 || strings.Contains(c.Content, "<@") {
		t.Errorf("SHOP_SECRET = %+v, want a generated 24-character secret, marked sensitive", c)
	}
	none, err := AddTierProjectVariables(context.Background(), platform.NewMock().WithProjectEnv([]platform.ProjectEnvVar{
		{Key: "API_URL"}, {Key: "shop_secret"}, {Key: "App_Key"}, {Key: "CART_TTL"},
	}), "proj-1", tierWithVariables)
	if err != nil || len(none) != 0 {
		t.Errorf("a project holding every variable, some cased its own way, got %v (%v), want nothing added", none, err)
	}
}

// witness: internal/ops/import_tier.go | if item.value == "" && item.sensitive != nil && *item.sensitive { → if false {
func TestTierProjectVariables_IMTierEmpty_AnEmptySecretIsNotAdded(t *testing.T) {
	t.Parallel()
	tier := `project:
  name: shop
  envVariables:
    STRIPE_KEY: {value: "", sensitive: true}
  envSecrets:
    SMTP_PASSWORD: ""
    stripe_key: given
  vault:
    LABEL: ""
    SENDGRID_API_KEY: {value: "", sensitive: true}
    SMTP_PASSWORD: given
services: []
`
	pairs, flags, err := TierProjectVariablesToAdd(tier, func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"LABEL="}; !slices.Equal(pairs, want) || len(flags) != 0 {
		t.Errorf("added %v %v, want %v alone: an empty secret is a person's to set, in the field HQ reads first", pairs, flags, want)
	}
}
