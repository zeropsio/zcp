package ops

import (
	"testing"

	"gopkg.in/yaml.v3"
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
