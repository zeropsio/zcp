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
  - hostname: mailpit
    type: alpine@3.21
    buildFromGit: https://github.com/example/mailpit-app
    zeropsSetup: mailpit
`

// witness: internal/ops/import_tier.go | var tierCodeKeys = []string{"buildFromGit", "zeropsSetup", "startWithoutCode"} → var tierCodeKeys = []string{"startWithoutCode"}
// witness: internal/ops/import_tier.go | header == "" && strings.Contains(string(content), "<@") → false
// witness: internal/ops/import_tier.go | !topology.IsPublicGitHost(build) { → !topology.IsPublicGitHost(build) || true {
func TestTierServicesImport_IMTierPart_TheTiersEntriesWithoutTheirBuild(t *testing.T) {
	t.Parallel()
	public, err := TierServicesImport(tierWithParts, []string{"mailpit"})
	if err != nil || !strings.Contains(public, "buildFromGit: https://github.com/example/mailpit-app") || !strings.Contains(public, "zeropsSetup: mailpit") {
		t.Errorf("a service built from a public repository lost its build (%v):\n%s", err, public)
	}
	content, err := TierServicesImport(tierWithParts, []string{"apipool", "apistage"})
	if err != nil {
		t.Fatal(err)
	}
	if preprocessorHeader(content) == "" {
		t.Errorf("the import lost the tier's preprocessor line:\n%s", content)
	}
	_, headless, _ := strings.Cut(tierWithParts, "\n")
	if bare, err := TierServicesImport(headless, []string{"apistage"}); err != nil || preprocessorHeader(bare) == "" {
		t.Errorf("a generated secret of a tier without the preprocessor line would be stored as written (%v):\n%s", err, bare)
	}
	if bare, err := TierServicesImport(headless, []string{"apipool"}); err != nil || preprocessorHeader(bare) != "" {
		t.Errorf("an import with nothing to generate got a preprocessor line (%v):\n%s", err, bare)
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
// witness: internal/ops/import_tier.go | set, err := envAddEach( → set, err := EnvSetEach(
func TestTierProjectVariables_IMTierVars_TheProjectGetsOnlyWhatItLacks(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithProjectEnv([]platform.ProjectEnvVar{
		{ID: "env-1", Key: "APP_KEY", Content: "the project's own", Sensitive: true},
		{ID: "env-2", Key: "zeropsSubdomainHost", Content: "abc"},
	}).WithProcess(&platform.Process{ID: "proc-projenvset", Status: platform.ProcessStatusFinished})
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
	saving := &savingClient{Mock: platform.NewMock().WithProcess(&platform.Process{ID: "proc-projenvset", Status: platform.ProcessStatusFinished}), key: "API_URL"}
	if keys, err := AddTierProjectVariables(t.Context(), saving, "proj-1", tierWithVariables); err != nil || !slices.Equal(keys, []string{"APP_KEY", "CART_TTL", "SHOP_SECRET"}) {
		t.Errorf("a person saves API_URL after the read: added %v (%v), want the other three", keys, err)
	}
	if n := saving.CallCount("DeleteProjectEnv"); n != 0 {
		t.Errorf("a person's API_URL was deleted %d times, want it kept", n)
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

// witness: internal/ops/import_tier.go | if !doc.Project.declares(key) { → if doc.Project.declares(key) {
// witness: internal/ops/import_tier.go | if ProcessOutcomeOf(stored.Status) != ProcessFinished { → if ProcessOutcomeOf(stored.Status) == ProcessFinished {
// witness: internal/ops/env.go | if addOnly && hasAPICode(setErr, apiCodeUserDataDuplicateKey) { → if false {
func TestTierServiceVariables_IMTierSvc_AServiceGetsOnlyWhatItLacks(t *testing.T) {
	t.Parallel()
	tier := `#zeropsPreprocessor=on
project:
  name: shop
  vault:
    LOG_LEVEL: info
services:
  - hostname: webstage
    type: nodejs@22
    vault:
      API_URL: http://apistage:8080
      LOG_LEVEL: debug
      MOVED: by the tier
      OWN: by the tier
      SESSION_KEY: {value: <@generateRandomString(<24>)>, sensitive: true}
    envSecrets:
      STRIPE_KEY: ""
`
	svc := platform.ServiceStack{ID: "svc-web", Name: "webstage"}
	mockOf := func(status string, own ...platform.ServiceEnvVar) *platform.Mock {
		return platform.NewMock().WithServices([]platform.ServiceStack{svc}).
			WithServiceEnv("svc-web", own).
			WithProjectEnv([]platform.ProjectEnvVar{{Key: "LOG_LEVEL", Content: "info"}, {Key: "moved", Content: "by the Mate"}}).
			WithProcess(&platform.Process{ID: "proc-envset-svc-web", Status: status})
	}
	add := func(mock platform.Client) ([]string, error) {
		done, err := AddTierServiceVariables(t.Context(), mock, "proj-1", tier, svc, nil, false)
		return done.Added, err
	}
	own := platform.ServiceEnvVar{Key: "own", Content: "the service's own"}
	want := []string{"API_URL", "LOG_LEVEL", "SESSION_KEY"}
	if keys, err := add(mockOf(platform.ProcessStatusFinished, own)); err != nil || !slices.Equal(keys, want) {
		t.Errorf("added %v (%v), want %v", keys, err, want)
	}
	if keys, err := add(mockOf(platform.ProcessStatusFailed, own)); err == nil || !slices.Equal(keys, want) {
		t.Errorf("a write Zerops did not finish answers %v (%v), want its keys and the failure", keys, err)
	}
	saving := &savingClient{Mock: mockOf(platform.ProcessStatusFinished, own), key: "API_URL"}
	if keys, err := add(saving); err != nil || !slices.Equal(keys, []string{"LOG_LEVEL", "SESSION_KEY"}) {
		t.Errorf("a person saves API_URL after the read: added %v (%v), want the other two", keys, err)
	}
	if n := saving.CallCount("DeleteUserData"); n != 0 {
		t.Errorf("a person's API_URL was deleted %d times, want it kept", n)
	}
	held := mockOf(platform.ProcessStatusFinished, own, platform.ServiceEnvVar{Key: "API_URL"}, platform.ServiceEnvVar{Key: "LOG_LEVEL"}, platform.ServiceEnvVar{Key: "SESSION_KEY"})
	if keys, err := add(held); err != nil || len(keys) != 0 {
		t.Errorf("a service holding every variable got %v (%v), want nothing added", keys, err)
	}
}

// savingClient has a person save key right after the first read of the
// variables, and refuses a second row of it as Zerops does.
type savingClient struct {
	*platform.Mock
	key                        string
	serviceReads, projectReads int
}

func (c *savingClient) GetServiceEnv(ctx context.Context, serviceID string) ([]platform.ServiceEnvVar, error) {
	held, err := c.Mock.GetServiceEnv(ctx, serviceID)
	if c.serviceReads++; c.serviceReads > 1 {
		held = append(slices.Clone(held), platform.ServiceEnvVar{ID: "saved", Key: c.key, Content: "a person's", Type: platform.ServiceEnvUser})
	}
	return held, err
}

func (c *savingClient) GetProjectEnv(ctx context.Context, projectID string) ([]platform.ProjectEnvVar, error) {
	held, err := c.Mock.GetProjectEnv(ctx, projectID)
	if c.projectReads++; c.projectReads > 1 {
		held = append(slices.Clone(held), platform.ProjectEnvVar{ID: "saved", Key: c.key, Content: "a person's"})
	}
	return held, err
}

func (c *savingClient) CreateServiceEnvVar(ctx context.Context, serviceID, key, content string, sensitive bool) (*platform.Process, error) {
	if key == c.key {
		return nil, &platform.PlatformError{Code: platform.ErrAPIError, APICode: "userDataDuplicateKey", Message: "not unique"}
	}
	return c.Mock.CreateServiceEnvVar(ctx, serviceID, key, content, sensitive)
}

func (c *savingClient) CreateProjectEnv(ctx context.Context, projectID, key, content string, sensitive bool) (*platform.Process, error) {
	if key == c.key {
		return nil, &platform.PlatformError{Code: platform.ErrAPIError, APICode: "projectEnvDuplicateKey", Message: "not unique"}
	}
	return c.Mock.CreateProjectEnv(ctx, projectID, key, content, sensitive)
}
