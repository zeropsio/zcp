// Tests for: tools/hq_recipe_parts.go — a Mate's parts reaching the tiers on
// main of its group recipe (recipe_parts_SENTENCES.md), planned from literal
// tier files.
package tools

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/recipe"
	"github.com/zeropsio/zcp/internal/topology"
)

const (
	medusaRepo    = "https://hq.example.com/org-1/medusa.git"
	nextstoreRepo = "https://hq.example.com/org-1/nextstore.git"
	promoRepo     = "https://hq.example.com/org-1/promo.git"
	forumRepo     = "https://hq.example.com/org-1/forum.git"
	shopRepo      = "https://hq.example.com/org-1/shop.git"
)

// tierEntry is a tier's service as the composer writes it.
func tierEntry(host, typ, repo, setup string) string {
	entry := "  - hostname: " + host + "\n    type: " + typ + "\n"
	if repo != "" {
		entry += "    buildFromGit: " + repo + "\n    zeropsSetup: " + setup + "\n"
	}
	return entry + "    priority: 0\n"
}

// poolEntry is a part's dev pool as the AI Agent tier writes it.
func poolEntry(host string) string {
	return "  # A dev pool: one container leased per branch of the repository its stage builds from.\n" +
		"  - hostname: " + host + "\n    type: swarm@1\n    priority: 0\n    minContainers: 0\n    maxContainers: 3\n"
}

var (
	dbEntry      = "  - hostname: db\n    type: postgresql@16\n    mode: NON_HA\n    priority: 10\n"
	storageEntry = "  - hostname: storage\n    type: object-storage\n    objectStorageSize: 2\n    priority: 10\n"
)

// tierBody is a tier file of project name carrying entries, a blank line
// between each.
func tierBody(name string, entries ...string) string {
	return "project:\n  name: " + name + "\nservices:\n" + strings.Join(entries, "\n")
}

// newPartsTiers is a shop application's tiers: main carrying two classic
// pairs (medusa, nextstore) beside a utility and managed services — Stage
// and Small Production with the storage written after the runtimes by hand
// — and the Mate's composition adding a part on the new repository promo,
// keyed by its dev pool, with forum, a classic pair on a new repository,
// when forum is set.
func newPartsTiers(forum bool) recipeTiers {
	medusa := []string{tierEntry("medusadev", "nodejs@22", medusaRepo, "dev"), tierEntry("medusastage", "nodejs@22", medusaRepo, "prod")}
	nextstore := []string{tierEntry("nextstoredev", "nodejs@22", nextstoreRepo, "dev"), tierEntry("nextstorestage", "nodejs@22", nextstoreRepo, "prod")}
	mailpit := tierEntry("mailpit", "go@1", "", "")
	agent := append(append([]string{dbEntry, storageEntry, mailpit}, medusa...), nextstore...)
	group := func(name string) string {
		return tierBody(name, dbEntry, tierEntry("medusa", "nodejs@22", medusaRepo, "prod"), tierEntry("nextstore", "nodejs@22", nextstoreRepo, "prod"), storageEntry)
	}
	runtimes := []bundle.GroupRuntime{
		{DevHostname: "promopool", DevPool: true, RepoURL: promoRepo, SetupName: "promopool", Stages: []bundle.GroupStage{{Hostname: "promostage", SetupName: "prod"}}},
		{DevHostname: "medusadev", RepoURL: medusaRepo, SetupName: "dev", Stages: []bundle.GroupStage{{Hostname: "medusastage", SetupName: "prod"}}},
		{DevHostname: "nextstoredev", RepoURL: nextstoreRepo, SetupName: "dev", Stages: []bundle.GroupStage{{Hostname: "nextstorestage", SetupName: "prod"}}},
	}
	newAgent := []string{poolEntry("promopool"), tierEntry("promostage", "nodejs@22", promoRepo, "prod")}
	newGroup := []string{tierEntry("promo", "nodejs@22", promoRepo, "prod")}
	if forum {
		runtimes = append(runtimes, bundle.GroupRuntime{DevHostname: "forumdev", RepoURL: forumRepo, SetupName: "dev", Stages: []bundle.GroupStage{{Hostname: "forumstage", SetupName: "prod"}}})
		newAgent = append([]string{tierEntry("forumdev", "nodejs@22", forumRepo, "dev"), tierEntry("forumstage", "nodejs@22", forumRepo, "prod")}, newAgent...)
		newGroup = append([]string{tierEntry("forum", "nodejs@22", forumRepo, "prod")}, newGroup...)
	}
	composedGroup := func(name string) string {
		return tierBody(name, append(append([]string{dbEntry, storageEntry}, newGroup...),
			tierEntry("medusa", "nodejs@22", medusaRepo, "prod"), tierEntry("nextstore", "nodejs@22", nextstoreRepo, "prod"))...)
	}
	paths := hq.RecipeTierPaths
	return recipeTiers{
		place: topology.CanonicalRepoURL,
		composed: []recipe.File{
			{Path: paths[hq.RecipeTierMate], Body: tierBody("acme-mate", append(append([]string{dbEntry, storageEntry, mailpit}, newAgent...), append(medusa, nextstore...)...)...)},
			{Path: paths[hq.RecipeTierStage], Body: composedGroup("acme-shop-stage")},
			{Path: paths[hq.RecipeTierProduction], Body: composedGroup("acme-shop-production")},
		},
		main: map[string]string{
			paths[hq.RecipeTierMate]:       tierBody("acme-mate", agent...),
			paths[hq.RecipeTierStage]:      group("acme-shop-stage"),
			paths[hq.RecipeTierProduction]: group("acme-shop-production"),
		},
		runtimes: runtimes,
	}
}

// checkOnlyAdded fails unless each planned tier lists want, in its order,
// and taking the added services out gives main's body back.
func checkOnlyAdded(t *testing.T, tiers recipeTiers, planned []recipeServiceTier, want map[string][]string) {
	t.Helper()
	for _, tier := range planned {
		if got := bundle.TierHostnames(tier.body); !slices.Equal(got, want[tier.path]) {
			t.Errorf("%s lists %q, want %q", tier.path, got, want[tier.path])
		}
		back := tier.body
		for _, host := range tier.added {
			var err error
			if back, err = bundle.RemoveTierService(back, host); err != nil {
				t.Fatalf("%s: %v", tier.path, err)
			}
		}
		if back != tiers.main[tier.path] {
			t.Errorf("%s: the proposal changes more than the services it adds:\n%s", tier.path, tier.body)
		}
	}
}

// witness: internal/tools/hq_recipe_parts.go | if !t.carries(part.repo) { → if !t.carries(part.repo) && part.setup == "" {
func TestPlanRecipeService_NPEveryTier_ANewPartGoesIntoEveryTier(t *testing.T) {
	t.Parallel()
	tiers := newPartsTiers(false)
	parts := tiers.newParts()
	if len(parts) != 1 || parts[0].host != "promostage" {
		t.Fatalf("new parts = %+v, want promo's, named by promostage", parts)
	}
	planned := tiers.plan([]recipePart{parts[0].part})
	want := []string{"0 — AI Agent: adds promopool, promostage", "3 — Stage: adds promo", "4 — Small Production: adds promo"}
	if got := serviceTierEdits(planned); !slices.Equal(got, want) {
		t.Errorf("edits = %q, want %q", got, want)
	}
	paths := hq.RecipeTierPaths
	group := []string{"db", "medusa", "nextstore", "promo", "storage"}
	checkOnlyAdded(t, tiers, planned, map[string][]string{
		paths[hq.RecipeTierMate]:       {"db", "storage", "mailpit", "medusadev", "medusastage", "nextstoredev", "nextstorestage", "promopool", "promostage"},
		paths[hq.RecipeTierStage]:      group,
		paths[hq.RecipeTierProduction]: group,
	})
}

// shopTiers is a shop whose one repository runs an api and a worker, each a
// pool-keyed part: main's tiers carry the api alone, and this Mate's
// composition adds the worker, a part the repository gained after them.
func shopTiers() recipeTiers {
	group := func(name string, worker bool) string {
		entries := []string{dbEntry, tierEntry("api", "nodejs@22", shopRepo, "api")}
		if worker {
			entries = append(entries, tierEntry("worker", "nodejs@22", shopRepo, "worker"))
		}
		return tierBody(name, entries...)
	}
	paths := hq.RecipeTierPaths
	return recipeTiers{
		place: topology.CanonicalRepoURL,
		composed: []recipe.File{
			{Path: paths[hq.RecipeTierMate], Body: tierBody("shop-mate", dbEntry, poolEntry("apipool"), tierEntry("apistage", "nodejs@22", shopRepo, "api"),
				poolEntry("workerpool"), tierEntry("workerstage", "nodejs@22", shopRepo, "worker"))},
			{Path: paths[hq.RecipeTierStage], Body: group("shop-stage", true)},
			{Path: paths[hq.RecipeTierProduction], Body: group("shop-production", true)},
		},
		main: map[string]string{
			paths[hq.RecipeTierMate]:       tierBody("shop-mate", dbEntry, poolEntry("apipool"), tierEntry("apistage", "nodejs@22", shopRepo, "api")),
			paths[hq.RecipeTierStage]:      group("shop-stage", false),
			paths[hq.RecipeTierProduction]: group("shop-production", false),
		},
		runtimes: []bundle.GroupRuntime{
			{DevHostname: "apipool", DevPool: true, RepoURL: shopRepo, SetupName: "apipool", Stages: []bundle.GroupStage{{Hostname: "apistage", SetupName: "api"}}},
			{DevHostname: "workerpool", DevPool: true, RepoURL: shopRepo, SetupName: "workerpool", Stages: []bundle.GroupStage{{Hostname: "workerstage", SetupName: "worker"}}},
		},
	}
}

// witness: internal/tools/hq_recipe_parts.go | if (r.DevPool || devs) && → if devs &&
func TestPlanRecipeService_NPPool_APoolKeyedPartBringsItsPool(t *testing.T) {
	t.Parallel()
	paths := hq.RecipeTierPaths
	tiers := shopTiers()
	part, found := tiers.partOf("workerstage")
	if !found {
		t.Fatal("workerstage names no part")
	}
	planned := tiers.plan([]recipePart{part})
	want := []string{"0 — AI Agent: adds workerpool, workerstage", "3 — Stage: adds worker", "4 — Small Production: adds worker"}
	if got := serviceTierEdits(planned); !slices.Equal(got, want) {
		t.Errorf("edits = %q, want %q", got, want)
	}
	checkOnlyAdded(t, tiers, planned, map[string][]string{
		paths[hq.RecipeTierMate]:       {"db", "apipool", "apistage", "workerpool", "workerstage"},
		paths[hq.RecipeTierStage]:      {"db", "api", "worker"},
		paths[hq.RecipeTierProduction]: {"db", "api", "worker"},
	})
}

// A part the repository gained after the tiers landed — no tier on main holds
// it, though they carry its repository — is the pass's own new part, named by
// its stage, and goes into every tier after the repository's last service.
// witness: internal/tools/hq_recipe_parts.go | 			if seen[part] || paired || t.holds(part) { → 			if seen[part] || paired || t.carries(part.repo) {
func TestRecipeNewParts_NPCarried_APartTheRepositoryGainedIsNew(t *testing.T) {
	t.Parallel()
	tiers := shopTiers()
	parts := tiers.newParts()
	if len(parts) != 1 || parts[0].host != "workerstage" {
		t.Fatalf("new parts = %+v, want the worker's, named by workerstage", parts)
	}
	want := []string{"0 — AI Agent: adds workerpool, workerstage", "3 — Stage: adds worker", "4 — Small Production: adds worker"}
	if got := serviceTierEdits(tiers.plan([]recipePart{parts[0].part})); !slices.Equal(got, want) {
		t.Errorf("edits = %q, want %q", got, want)
	}
}

// A Draft that added a part and landed leaves it on the AI Agent tier alone:
// the environments' tiers still lack it, so it is a new part all the same,
// proposed into Stage and Small Production, and the AI Agent tier, which holds
// it, is left as it is.
// witness: internal/tools/hq_recipe_parts.go | 	for _, tier := range []string{hq.RecipeTierStage, hq.RecipeTierProduction} { → 	for _, tier := range []string{hq.RecipeTierMate, hq.RecipeTierStage, hq.RecipeTierProduction} {
func TestRecipeNewParts_NPAgentTier_APartOnlyTheAIAgentTierHoldsIsNew(t *testing.T) {
	t.Parallel()
	tiers := shopTiers()
	mate := hq.RecipeTierPaths[hq.RecipeTierMate]
	tiers.main[mate] = tiers.composed[0].Body
	parts := tiers.newParts()
	if len(parts) != 1 || parts[0].host != "workerstage" {
		t.Fatalf("new parts = %+v, want the worker's, named by workerstage", parts)
	}
	want := []string{"3 — Stage: adds worker", "4 — Small Production: adds worker"}
	if got := serviceTierEdits(tiers.plan([]recipePart{parts[0].part})); !slices.Equal(got, want) {
		t.Errorf("edits = %q, want %q", got, want)
	}
}

// A Draft alone brings a utility into the tiers.
//
// witness: internal/ops/bundle/group_parts.go | if private || topology.IsPublicGitHost(repo) { → if private {
func TestRecipeNewParts_NPUtility_AUtilityWithASetupIsNoPart(t *testing.T) {
	t.Parallel()
	tiers := newPartsTiers(false)
	want := tiers.newParts()
	for i := range tiers.composed {
		tiers.composed[i].Body += "\n" + tierEntry("imgproxy", "alpine@3.21", "https://github.com/zerops-recipe-apps/static-hello-world-app", "prod")
	}

	if got := tiers.newParts(); len(want) == 0 || !slices.Equal(got, want) {
		t.Errorf("new parts = %+v beside an image proxy, want %+v", got, want)
	}
}

// witness: internal/tools/hq_recipe_parts.go | case !carried: → case !carried && part.setup == "":
func TestPlanRecipeService_NPHandWritten_ATierPeopleWroteStaysAsWritten(t *testing.T) {
	t.Parallel()
	tiers := newPartsTiers(false)
	production := hq.RecipeTierPaths[hq.RecipeTierProduction]
	tiers.main[production] = tierBody("acme-shop-production", dbEntry, tierEntry("medusa", "nodejs@22", medusaRepo, "prod"), storageEntry)
	part, found := tiers.partOf("nextstorestage")
	if !found {
		t.Fatal("nextstorestage names no part")
	}
	planned := tiers.plan([]recipePart{part})
	if edits := serviceTierEdits(planned); len(edits) != 0 {
		t.Errorf("edits = %q, want none: Small Production was written without nextstore, which the other tiers carry", edits)
	}
	for _, tier := range planned {
		if tier.body != tiers.main[tier.path] {
			t.Errorf("%s changed:\n%s", tier.path, tier.body)
		}
	}
	if parts := tiers.newParts(); len(parts) != 1 || parts[0].host != "promostage" {
		t.Errorf("new parts = %+v, want promo's alone", parts)
	}
}

// witness: internal/tools/hq_recipe_parts.go | if r.DevPool && r.DevHostname == host && len(r.Stages) > 0 { → if r.DevPool && r.DevHostname == host && len(r.Stages) > 1 {
func TestPlanRecipeService_NPService_APoolNamesItsStagesPart(t *testing.T) {
	t.Parallel()
	tiers := newPartsTiers(false)
	stage, found := tiers.partOf("promostage")
	if !found {
		t.Fatal("promostage names no part")
	}
	for _, host := range []string{"promostage", "promopool"} {
		part, found := tiers.partOf(host)
		if !found || part != stage {
			t.Errorf("service=%s names %+v (%v), want promostage's part %+v", host, part, found, stage)
			continue
		}
		if edits := serviceTierEdits(tiers.plan([]recipePart{part})); len(edits) != 3 {
			t.Errorf("service=%s proposes %q, want promo's part in every tier", host, edits)
		}
	}
}

// witness: internal/tools/hq_recipe_parts.go | if !declined(p.host) { → if declined(p.host) {
func TestRecipeNewPartsProposal_NPPass_EveryNewPartInOneProposal(t *testing.T) {
	t.Parallel()
	tiers := newPartsTiers(true)
	hosts, parts := recipeNewPartsProposal(tiers, func(string) bool { return false })
	if !slices.Equal(hosts, []string{"forumstage", "promostage"}) {
		t.Fatalf("proposed %q, want forumstage and promostage, by their stages", hosts)
	}
	want := []string{"0 — AI Agent: adds forumdev, forumstage, promopool, promostage", "3 — Stage: adds forum, promo", "4 — Small Production: adds forum, promo"}
	if got := serviceTierEdits(tiers.plan(parts)); !slices.Equal(got, want) {
		t.Errorf("edits = %q, want %q", got, want)
	}
	if hosts, _ := recipeNewPartsProposal(tiers, func(host string) bool { return host == "promostage" }); !slices.Equal(hosts, []string{"forumstage"}) {
		t.Errorf("with promostage declined, proposed %q, want forumstage alone", hosts)
	}
}

// witness: internal/tools/hq_recipe_parts.go | if parts.Change == 0 { → if parts.Change != 0 {
func TestRecipeNewPartsSteps_NPStatus_CallThenChangeThenNothing(t *testing.T) {
	t.Parallel()
	const url = "https://hq.example.com/changes/app-1/7"
	open := hq.NewMateState(hq.MateFacts{Changes: []hq.MateChange{{Number: 7, State: hq.ChangeOpen, Repos: []hq.ChangeRepo{{Repo: hq.RecipeRepo}}}}})
	merged := hq.NewMateState(hq.MateFacts{Changes: []hq.MateChange{{Number: 7, State: hq.ChangeMerged, Repos: []hq.ChangeRepo{{Repo: hq.RecipeRepo}}}}})
	unproposed := &recipeNewParts{Hosts: []string{"forumstage", "promostage"}}
	proposed := &recipeNewParts{Hosts: []string{"forumstage", "promostage"}, Change: 7, ChangeURL: url}
	tests := []struct {
		name  string
		parts *recipeNewParts
		state *hq.MateState
		want  []string
	}{
		{"no change proposes them", unproposed, &open, []string{`zerops_workflow action="group-recipe"`, "forumstage, promostage"}},
		{"their change is open", proposed, &open, []string{"#7", url, "forumstage, promostage"}},
		{"their change is open, state unheard", proposed, nil, []string{"#7", url}},
		{"their change merged", proposed, &merged, nil},
		{"no new parts", nil, &open, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			steps := recipeNewPartsSteps(tt.parts, tt.state)
			if tt.want == nil {
				if len(steps) != 0 {
					t.Errorf("steps = %q, want none", steps)
				}
				return
			}
			if len(steps) != 1 {
				t.Fatalf("steps = %q, want one", steps)
			}
			for _, part := range tt.want {
				if !strings.Contains(steps[0], part) {
					t.Errorf("step %q does not name %q", steps[0], part)
				}
			}
			if tt.parts.Change != 0 && strings.Contains(steps[0], `action="group-recipe"`) {
				t.Errorf("step %q asks for the call while change #7 proposes the parts", steps[0])
			}
		})
	}
}

// callersTiers is a shop whose one repository runs an app and, new to the
// tiers on main, an api the app calls through its vault value API_HOST:
// Stage on main has the app reach an api address a person wrote, and Small
// Production's app is production, its entry as main writes it.
func callersTiers(production string) recipeTiers {
	const greeting = "      GREETING: hello\n"
	reach := func(api string) string { return "      API_HOST: http://" + api + ":8080\n" }
	paths := hq.RecipeTierPaths
	return recipeTiers{
		place: topology.CanonicalRepoURL,
		composed: []recipe.File{
			{Path: paths[hq.RecipeTierMate], Body: tierBody("shop-mate", dbEntry, poolEntry("apppool"), callerApp("appstage", reach("apistage")+greeting),
				poolEntry("apipool"), tierEntry("apistage", "nodejs@22", shopRepo, "api"))},
			{Path: paths[hq.RecipeTierStage], Body: tierBody("shop-stage", dbEntry, callerApp("app", reach("api")+greeting), tierEntry("api", "nodejs@22", shopRepo, "api"))},
			{Path: paths[hq.RecipeTierProduction], Body: tierBody("shop-production", dbEntry, callerApp("app", reach("api")), tierEntry("api", "nodejs@22", shopRepo, "api"))},
		},
		main: map[string]string{
			paths[hq.RecipeTierMate]:       tierBody("shop-mate", dbEntry, poolEntry("apppool"), callerApp("appstage", greeting)),
			paths[hq.RecipeTierStage]:      tierBody("shop-stage", dbEntry, callerApp("app", greeting+"      API_HOST: https://api.example.org\n")),
			paths[hq.RecipeTierProduction]: tierBody("shop-production", dbEntry, production),
		},
		runtimes: []bundle.GroupRuntime{
			{DevHostname: "apppool", DevPool: true, RepoURL: shopRepo, SetupName: "apppool", Stages: []bundle.GroupStage{{Hostname: "appstage", SetupName: "app"}}},
			{DevHostname: "apipool", DevPool: true, RepoURL: shopRepo, SetupName: "apipool", Stages: []bundle.GroupStage{{Hostname: "apistage", SetupName: "api"}}},
		},
	}
}

// callerApp is the app's entry as the composer writes it, with vault lines.
func callerApp(host, vault string) string {
	entry := tierEntry(host, "nodejs@22", shopRepo, "app")
	if vault != "" {
		entry += "    vault:\n" + vault
	}
	return entry
}

// tierVaultsOf is each app runtime's vault in a tier file, by hostname.
func tierVaultsOf(t *testing.T, body string) map[string]map[string]string {
	t.Helper()
	var doc struct {
		Services []struct {
			Hostname string            `yaml:"hostname"`
			Vault    map[string]string `yaml:"vault"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("%v\n%s", err, body)
	}
	out := map[string]map[string]string{}
	for _, svc := range doc.Services {
		out[svc.Hostname] = svc.Vault
	}
	return out
}

// A new part's callers reach it in every tier it goes into: the app, which a
// tier already holds, gains the vault value its composed entry reaches the
// new api by, wired for that tier, and keeps every value main gave it — on
// Stage the api address a person wrote there. An app entry the edit cannot
// splice into never keeps the api out: the tier gains the api, and the answer
// names the value a person adds by hand.
// witness: internal/tools/hq_recipe_parts.go | tier.wire(file.Body, bundle.TierCallerValues(tier.body, file.Body, tier.added)) → tier.wire(file.Body, map[string][]string{})
// witness: internal/ops/bundle/group_parts.go | 			if _, kept := mainVaults[host][key]; kept { → 			if _, kept := mainVaults[host][key]; kept && key == "" {
// witness: internal/tools/hq_recipe_parts.go | tier.unwired = append(tier.unwired, fmt.Sprintf("%s's vault needs %s: %s", cmp.Or(host, "the project"), key, bundle.TierVaultValue(composedBody, host, key))) → _ = key
// witness: internal/tools/hq_recipe_parts.go | 		message += "\n\n" + unwired → 		_ = unwired
func TestPlanRecipeService_NPCallers_ANewPartsCallersGainTheValuesThatReachIt(t *testing.T) {
	t.Parallel()
	const unwired = "in 4 — Small Production, app's vault needs API_HOST: http://api:8080"
	entry := strings.TrimPrefix(tierEntry("app", "nodejs@22", shopRepo, "app"), "  - hostname: app\n")
	for _, tc := range []struct {
		name, production string
		wantProduction   map[string]string
		wantEdit         string
		wantUnwired      bool
	}{
		{name: "an entry as the composer writes it", production: callerApp("app", ""),
			wantProduction: map[string]string{"API_HOST": "http://api:8080"}, wantEdit: "4 — Small Production: adds api, gives app API_HOST"},
		{name: "a comment after its hostname", production: "  - hostname: app # the landing page\n" + entry,
			wantProduction: map[string]string{"API_HOST": "http://api:8080"}, wantEdit: "4 — Small Production: adds api, gives app API_HOST"},
		{name: "a comment after its vault", production: tierEntry("app", "nodejs@22", shopRepo, "app") + "    vault: # its own\n      GREETING: hello\n",
			wantProduction: map[string]string{"GREETING": "hello", "API_HOST": "http://api:8080"}, wantEdit: "4 — Small Production: adds api, gives app API_HOST"},
		{name: "its type before its hostname", production: "  - type: nodejs@22\n    hostname: app\n    buildFromGit: " + shopRepo + "\n    zeropsSetup: app\n    priority: 0\n",
			wantProduction: map[string]string{"API_HOST": "http://api:8080"}, wantEdit: "4 — Small Production: adds api, gives app API_HOST"},
		{name: "an inline vault", production: tierEntry("app", "nodejs@22", shopRepo, "app") + "    vault: {GREETING: hello}\n",
			wantProduction: map[string]string{"GREETING": "hello"}, wantEdit: "4 — Small Production: adds api", wantUnwired: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tiers := callersTiers(tc.production)
			parts := tiers.newParts()
			if len(parts) != 1 || parts[0].host != "apistage" {
				t.Fatalf("new parts = %+v, want the api's, named by apistage", parts)
			}
			planned := tiers.plan([]recipePart{parts[0].part})
			want := []string{"0 — AI Agent: adds apipool, apistage, gives appstage API_HOST", "3 — Stage: adds api", tc.wantEdit}
			if got := serviceTierEdits(planned); !slices.Equal(got, want) {
				t.Errorf("edits = %q, want %q", got, want)
			}
			if refused := refusedServiceTiers(planned); refused != "" {
				t.Errorf("refused:%s", refused)
			}
			if got := unwiredCallerValues(planned); strings.Contains(got, unwired) != tc.wantUnwired || strings.Contains(got, "3 — Stage") {
				t.Errorf("unwired = %q, want it naming %q: %v", got, unwired, tc.wantUnwired)
			}
			// The person who merges the proposal reads its message.
			if got := recipeProposalMessage(planned, "shop", "apistage"); strings.Contains(got, unwired) != tc.wantUnwired {
				t.Errorf("proposal message = %q, want it naming %q: %v", got, unwired, tc.wantUnwired)
			}
			paths := hq.RecipeTierPaths
			wantVault := map[string]map[string]string{
				paths[hq.RecipeTierMate]:       {"API_HOST": "http://apistage:8080", "GREETING": "hello"},
				paths[hq.RecipeTierStage]:      {"API_HOST": "https://api.example.org", "GREETING": "hello"},
				paths[hq.RecipeTierProduction]: tc.wantProduction,
			}
			for _, tier := range planned {
				vaults := tierVaultsOf(t, tier.body)
				app := "app"
				if tier.path == paths[hq.RecipeTierMate] {
					app = "appstage"
				}
				if !maps.Equal(vaults[app], wantVault[tier.path]) {
					t.Errorf("%s: %s's vault = %v, want %v\n%s", tier.path, app, vaults[app], wantVault[tier.path], tier.body)
				}
				if api := strings.Replace(app, "app", "api", 1); !slices.Contains(bundle.TierHostnames(tier.body), api) {
					t.Errorf("%s lacks %s:\n%s", tier.path, api, tier.body)
				}
			}
		})
	}
}

// A value main's project vault sets reaches every service of the tier: the
// app's entry gains no value of the same name, which would override it.
// witness: internal/ops/bundle/group_parts.go | 			if _, shared := project[key]; shared { → 			if _, shared := project[key]; shared && key == "" {
func TestPlanRecipeService_NPCallersProject_AValueTheProjectVaultSetsStays(t *testing.T) {
	t.Parallel()
	tiers := callersTiers(callerApp("app", ""))
	production := hq.RecipeTierPaths[hq.RecipeTierProduction]
	tiers.main[production] = strings.Replace(tiers.main[production], "  name: shop-production\n",
		"  name: shop-production\n  vault:\n    API_HOST: http://api:8080\n", 1)
	parts := tiers.newParts()
	if len(parts) != 1 {
		t.Fatalf("new parts = %+v, want the api's", parts)
	}
	for _, tier := range tiers.plan([]recipePart{parts[0].part}) {
		if tier.path != production {
			continue
		}
		if edits := serviceTierEdits([]recipeServiceTier{tier}); !slices.Equal(edits, []string{"4 — Small Production: adds api"}) {
			t.Errorf("edits = %q, want the api added and no value given", edits)
		}
		if vault := tierVaultsOf(t, tier.body)["app"]; len(vault) != 0 {
			t.Errorf("app's vault = %v, want none beside the project's API_HOST\n%s", vault, tier.body)
		}
	}
}

// Only a value that reaches the new part as a host makes its runtime a
// caller: a path segment or a longer hostname that spells its name does not.
// witness: internal/ops/bundle/group_parts.go | 		left := i == 0 || strings.HasSuffix(value[:i], "://") || value[i-1] == '@' || wordSeparator(value[i-1]) → 		left := true
func TestPlanRecipeService_NPCallersHost_OnlyAValueNamingTheHostReachesIt(t *testing.T) {
	t.Parallel()
	tiers := callersTiers(callerApp("app", ""))
	production := hq.RecipeTierPaths[hq.RecipeTierProduction]
	tiers.composed[2].Body = strings.Replace(tiers.composed[2].Body, "      API_HOST: http://api:8080\n",
		"      API_HOST: http://api:8080\n      BASE_PATH: /api\n      DOCS: https://example.org/api/docs\n      MIRROR: https://myapi.example.org\n      QUEUE: postgres://user@api:5432,db:5432\n", 1)
	parts := tiers.newParts()
	if len(parts) != 1 {
		t.Fatalf("new parts = %+v, want the api's", parts)
	}
	for _, tier := range tiers.plan([]recipePart{parts[0].part}) {
		if tier.path != production {
			continue
		}
		if edits := serviceTierEdits([]recipeServiceTier{tier}); !slices.Equal(edits, []string{"4 — Small Production: adds api, gives app API_HOST, QUEUE"}) {
			t.Errorf("edits = %q, want API_HOST and QUEUE given, none of the paths or longer hostnames", edits)
		}
	}
}

// A value the composer writes as a `{value: …}` entry is named whole for
// the person to add: its other fields too.
// witness: internal/ops/bundle/group_parts.go | 	if !isMap { → 	if !isMap || true {
func TestPlanRecipeService_NPCallersWhole_AHandAddedValueIsNamedWhole(t *testing.T) {
	t.Parallel()
	tiers := callersTiers(tierEntry("app", "nodejs@22", shopRepo, "app") + "    vault: {GREETING: hello}\n")
	production := hq.RecipeTierPaths[hq.RecipeTierProduction]
	for i, file := range tiers.composed {
		if file.Path == production {
			tiers.composed[i].Body = strings.Replace(file.Body, "API_HOST: http://api:8080", "API_HOST: {value: http://api:8080, sensitive: true}", 1)
		}
	}
	planned := tiers.plan([]recipePart{tiers.newParts()[0].part})
	const want = "app's vault needs API_HOST: {value: http://api:8080, sensitive: true}"
	if got := unwiredCallerValues(planned); !strings.Contains(got, want) {
		t.Errorf("unwired = %q, want it naming %q", got, want)
	}
}
