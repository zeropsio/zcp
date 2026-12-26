// Tests for: tools/hq_recipe_links.go — a link between the app's parts, set
// as a stage's own variable after the tiers landed, reaching every tier on
// main wired for it (recipe_parts_SENTENCES.md).
package tools

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
	"github.com/zeropsio/zcp/internal/topology"
)

// The app's link to the api, set on its stage after the tiers landed,
// reaches each tier as that tier names the api: apistage on the AI Agent
// tier, api on Stage and Small Production. A value main's entry has stays
// (Stage's address a person wrote), one main's code does not need is left out,
// and neither a value naming the runtime itself, a managed service nor a dev
// pool's own variable is a link.
// witness: internal/tools/hq_recipe_links.go | values := bundle.TierLinkValues(body, file.Body) → values := bundle.TierCallerValues(body, file.Body, nil)
// witness: internal/ops/bundle/group_parts.go | return slices.DeleteFunc(slices.Clone(parts), func(part string) bool { return part == caller }) → return parts
func TestRecipeTiersLinks_NPLinks_AStagesLinkReachesEveryTierWiredForIt(t *testing.T) {
	t.Parallel()
	paths := hq.RecipeTierPaths
	app := func(host, api string) string {
		return callerApp(host, "      API_URL: http://"+api+":8080\n      UNNEEDED_URL: http://"+api+":8080\n      DB_HOST: db\n      GREETING: hello\n      SELF_URL: http://"+host+":3000\n")
	}
	pool := poolEntry("apppool") + "    vault:\n      API_URL: http://apistage:8080\n"
	tiers := recipeTiers{
		place: topology.CanonicalRepoURL,
		composed: []recipe.File{
			{Path: paths[hq.RecipeTierMate], Body: tierBody("shop-mate", dbEntry, pool, app("appstage", "apistage"), poolEntry("apipool"), tierEntry("apistage", "nodejs@22", shopRepo, "api"))},
			{Path: paths[hq.RecipeTierStage], Body: tierBody("shop-stage", dbEntry, app("app", "api"), tierEntry("api", "nodejs@22", shopRepo, "api"))},
			{Path: paths[hq.RecipeTierProduction], Body: tierBody("shop-production", dbEntry, app("app", "api"), tierEntry("api", "nodejs@22", shopRepo, "api"))},
		},
		main: map[string]string{
			paths[hq.RecipeTierMate]:       tierBody("shop-mate", dbEntry, poolEntry("apppool"), callerApp("appstage", "      GREETING: hello\n"), poolEntry("apipool"), tierEntry("apistage", "nodejs@22", shopRepo, "api")),
			paths[hq.RecipeTierStage]:      tierBody("shop-stage", dbEntry, callerApp("app", "      API_URL: https://api.example.org\n"), tierEntry("api", "nodejs@22", shopRepo, "api")),
			paths[hq.RecipeTierProduction]: tierBody("shop-production", dbEntry, callerApp("app", ""), tierEntry("api", "nodejs@22", shopRepo, "api")),
		},
	}
	planned, _ := tiers.links(func(_, _, key string) bool { return key != "UNNEEDED_URL" }, func(string) bool { return false })
	want := []string{"0 — AI Agent: gives appstage API_URL", "4 — Small Production: gives app API_URL"}
	if got := serviceTierEdits(planned); !slices.Equal(got, want) {
		t.Errorf("edits = %q, want %q", got, want)
	}
	wantVault := map[string]map[string]string{
		paths[hq.RecipeTierMate]:       {"API_URL": "http://apistage:8080", "GREETING": "hello"},
		paths[hq.RecipeTierStage]:      {"API_URL": "https://api.example.org"},
		paths[hq.RecipeTierProduction]: {"API_URL": "http://api:8080"},
	}
	for _, tier := range planned {
		host := "app"
		if tier.path == paths[hq.RecipeTierMate] {
			host = "appstage"
			if vault := tierVaultsOf(t, tier.body)["apppool"]; len(vault) != 0 {
				t.Errorf("the app's dev pool gained %v:\n%s", vault, tier.body)
			}
		}
		if got := tierVaultsOf(t, tier.body)[host]; !maps.Equal(got, wantVault[tier.path]) {
			t.Errorf("%s: %s's vault = %v, want %v\n%s", tier.path, host, got, wantVault[tier.path], tier.body)
		}
	}
}

// The Mate's app stage gains a link to the worker, which main's code names,
// after the tiers landed: the
// pass a variable set asks for proposes it to every tier, wired for each, as
// the Mate's one change titled for it, every other line as main has it; once
// it merged, the next pass proposes nothing.
// witness: internal/tools/hq_recipe.go | 	outcome = recipeWithLinks(ctx, comp, recipeWithNewParts(ctx, comp, outcome)) → 	outcome = recipeWithNewParts(ctx, comp, outcome)
func TestGroupRecipeFollow_NPLinksFollow_ALinkSetAfterTheTiersLandedIsProposed(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	lab.hq.seed(hq.RecipeRepo)
	client := addWorker(t, lab)
	if outcome := lab.proposeRecipe(client); outcome.Change != 1 {
		t.Fatalf("the first recipe was not proposed: %+v", outcome)
	}
	lab.hq.mergeChange(hq.RecipeRepo, 1)
	main := lab.hq.recipeFiles("main")

	linked := recipeReconcileClient(workerStage).WithServiceEnv("svc-appstage", []platform.ServiceEnvVar{
		{Key: "WORKER_URL", Content: "http://workerstage:8080", Type: platform.ServiceEnvUser},
	})
	lab.hq.landOnMain("appdev", map[string]string{"app.js": "fetch(process.env.WORKER_URL)\n"})
	said := lab.followRecipe(linked, "zerops_env", json.RawMessage(`{"action":"set"}`))

	change := lab.hq.changeIn(hq.RecipeRepo, 2)
	if change == nil || change.Title != recipeLinksTitle {
		t.Fatalf("change #2 = %+v, want the links proposed as %q (said %q)", change, recipeLinksTitle, said)
	}
	proposed := lab.hq.recipeFiles(recipeBranch(2))
	wantLink := map[string][2]string{
		hq.RecipeTierPaths[hq.RecipeTierMate]:       {"appstage", "http://workerstage:8080"},
		hq.RecipeTierPaths[hq.RecipeTierStage]:      {"app", "http://worker:8080"},
		hq.RecipeTierPaths[hq.RecipeTierProduction]: {"app", "http://worker:8080"},
	}
	for path, body := range proposed {
		link, tier := wantLink[path]
		if !tier {
			if body != main[path] {
				t.Errorf("%s changed, which carries no link", path)
			}
			continue
		}
		if got := tierVaultsOf(t, body)[link[0]]["WORKER_URL"]; got != link[1] {
			t.Errorf("%s: %s's WORKER_URL = %q, want %q\n%s", path, link[0], got, link[1], body)
		}
		if back := strings.Replace(body, "    vault:\n      WORKER_URL: "+link[1]+"\n", "", 1); !sameTierBesideStamp(back, main[path]) {
			t.Errorf("%s: the proposal changes more than %s's link:\n%s", path, link[0], body)
		}
	}

	lab.hq.mergeChange(hq.RecipeRepo, 2)
	if said := lab.followRecipe(linked, "zerops_env", json.RawMessage(`{"action":"set"}`)); lab.hq.changeIn(hq.RecipeRepo, 3) != nil {
		t.Errorf("a pass over a main carrying the link opened change #3 (said %q)", said)
	}
}

// A Shared variable the app reads and a tier's project lacks reaches that
// tier as the composer writes it: a generated secret as its generator, under
// the preprocessor line without which it would be stored as text. One main
// has in another case, or nothing reads, stays out.
// witness: internal/ops/bundle/group_parts.go | if !held[strings.ToUpper(key)] && reads(key) { → if !held[strings.ToUpper(key)] {
// witness: internal/ops/bundle/group_parts.go | held[strings.ToUpper(key)] = true → held[key] = true
// witness: internal/ops/bundle/group_parts.go | out = append(out, strings.TrimSuffix(preprocessorHeader, "\n")) → _ = preprocessorHeader
func TestRecipeTiersLinks_NPShared_AReadSharedVariableReachesTheTiersProject(t *testing.T) {
	t.Parallel()
	path := hq.RecipeTierPaths[hq.RecipeTierMate]
	services := "services:\n" + dbEntry + "\n" + callerApp("appstage", "")
	generator := "<@generateRandomString(<32>)>"
	tiers := recipeTiers{
		place: topology.CanonicalRepoURL,
		composed: []recipe.File{{Path: path, Body: "#zeropsPreprocessor=on\nproject:\n  name: shop\n  vault:\n" +
			"    API_SECRET:\n      value: " + generator + "\n      sensitive: true\n    REGION: eu\n    SCRATCH: x\n" + services}},
	}
	reads := func(key string) bool { return key != "SCRATCH" }
	tests := []struct {
		name, main, want string
		carried          []string
	}{
		{"no vault yet", "project:\n  name: shop\n\n# The services.\n" + services,
			"#zeropsPreprocessor=on\nproject:\n  name: shop\n  vault:\n    API_SECRET:\n      value: " + generator + "\n      sensitive: true\n    REGION: eu\n\n# The services.\n" + services, []string{"API_SECRET", "REGION"}},
		{"a vault with one of them in another case", "project:\n  name: shop\n  vault:\n    region: us\n" + services,
			"#zeropsPreprocessor=on\nproject:\n  name: shop\n  vault:\n    region: us\n    API_SECRET:\n      value: " + generator + "\n      sensitive: true\n" + services, []string{"API_SECRET"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			own := tiers
			own.main = map[string]string{path: tt.main}
			planned, carried := own.links(func(string, string, string) bool { return true }, reads)
			if !slices.Equal(carried, tt.carried) || len(planned) != 1 || planned[0].body != tt.want {
				t.Errorf("carried = %v, tiers = %+v, want\n%s", carried, planned, tt.want)
			}
		})
	}
}

// A Shared secret set after the tiers landed is no reason to propose until a
// zerops.yaml on main reads it: the next pass then proposes it to every tier,
// never with the Mate's own value. A person who closes the proposal is not
// asked again.
// witness: internal/tools/hq_recipe_links.go | if t.lacksShared() && !declined(recipeSharedTitled) { → if t.lacksShared() {
// witness: internal/tools/hq_recipe_links.go | if title != under && written.other == nil && !written.edited { → if false {
func TestGroupRecipeFollow_NPSharedFollow_ASharedVariableMainReadsIsProposed(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	lab.hq.seed(hq.RecipeRepo)
	if outcome := lab.proposeRecipe(recipeReconcileClient()); outcome.Change != 1 {
		t.Fatalf("the first recipe was not proposed: %+v", outcome)
	}
	lab.hq.mergeChange(hq.RecipeRepo, 1)
	const own = "Zk3vQ9xLr7TbN2mWc8JdHs5YgPfA1uEo"
	client := recipeReconcileClient().WithProjectEnv([]platform.ProjectEnvVar{
		{Key: "API_SHARED_SECRET", Content: own, Type: platform.ProjectEnvUser, Sensitive: true},
	})
	if said := lab.followRecipe(client, "zerops_env", json.RawMessage(`{"action":"set"}`)); lab.hq.changeIn(hq.RecipeRepo, 2) != nil {
		t.Fatalf("a variable nothing reads opened change #2 (said %q)", said)
	}

	lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": labZeropsYAMLReading("API_SHARED_SECRET")})
	said := lab.followRecipe(client, "zerops_env", json.RawMessage(`{"action":"set"}`))

	change := lab.hq.changeIn(hq.RecipeRepo, 2)
	if want := "Add API_SHARED_SECRET to the app's environments"; change == nil || change.Title != want {
		t.Fatalf("change #2 = %+v, want the variable proposed as %q (said %q)", change, want, said)
	}
	for _, tier := range hq.RecipeTierPaths {
		body := lab.hq.recipeFiles(recipeBranch(2))[tier]
		if got := bundle.TierVaultValue(body, "", "API_SHARED_SECRET"); !strings.Contains(got, "<@generateRandomString(<32>)>") {
			t.Errorf("%s gives the project %q, want a generated secret", tier, got)
		}
		if strings.Contains(body, own) {
			t.Errorf("%s carries the Mate's own value", tier)
		}
	}

	lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": labZeropsYAMLReading("API_SHARED_SECRET} ${DIGEST_TOKEN")})
	client = client.WithProjectEnv([]platform.ProjectEnvVar{
		{Key: "API_SHARED_SECRET", Content: own, Type: platform.ProjectEnvUser, Sensitive: true},
		{Key: "DIGEST_TOKEN", Content: own, Type: platform.ProjectEnvUser, Sensitive: true},
	})
	said = lab.followRecipe(client, "zerops_env", json.RawMessage(`{"action":"set"}`))
	if change, want := lab.hq.changeIn(hq.RecipeRepo, 2), "Add API_SHARED_SECRET and DIGEST_TOKEN to the app's environments"; change.Title != want {
		t.Errorf("change #2 with a second variable is titled %q, want %q (said %q)", change.Title, want, said)
	}

	lab.hq.closeChange(hq.RecipeRepo, 2)
	if said := lab.followRecipe(client, "zerops_env", json.RawMessage(`{"action":"set"}`)); lab.hq.changeIn(hq.RecipeRepo, 3) != nil {
		t.Errorf("a proposal a person closed was made again (said %q)", said)
	}
}

// A dev service's pair composes from its checkout, where the Draft's lines are.
// witness: internal/tools/hq_recipe_links.go | topology.FindEnvRefs(setup.ZeropsYAML) → topology.FindEnvRefs(setup.ZeropsYAML + comp.inputs.Runtimes[0].ZeropsYAMLBody)
func TestRecipeLinksTurn_NPSharedMain_AVariableOnlyTheCheckoutReadsWaits(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	lab.hq.seed(hq.RecipeRepo)
	if outcome := lab.proposeRecipe(recipeReconcileClient()); outcome.Change != 1 {
		t.Fatalf("the first recipe was not proposed: %+v", outcome)
	}
	lab.hq.mergeChange(hq.RecipeRepo, 1)
	lab.snapshotMate(t.Context())
	client := recipeReconcileClient().WithProjectEnv([]platform.ProjectEnvVar{
		{Key: "API_SHARED_SECRET", Content: "Zk3vQ9xLr7TbN2mWc8JdHs5YgPfA1uEo", Type: platform.ProjectEnvUser, Sensitive: true},
	})
	turn := func() string {
		comp, outcome, ok := composeGroupRecipe(t.Context(), client, lab.hq.client(), lab.rt, lab.stateDir, lab.schemas)
		if !ok {
			t.Fatalf("the recipe did not compose: %+v", outcome)
		}
		defer comp.close()
		comp.inputs.Runtimes[0].ZeropsYAMLBody = labZeropsYAMLReading("API_SHARED_SECRET")
		line, err := recipeLinksTurn(t.Context(), comp)
		if err != nil {
			t.Fatal(err)
		}
		return line
	}
	if said := turn(); lab.hq.changeIn(hq.RecipeRepo, 2) != nil {
		t.Fatalf("a variable main does not read opened change #2 (said %q)", said)
	}
	lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": labZeropsYAMLReading("API_SHARED_SECRET")})
	if said := turn(); lab.hq.changeIn(hq.RecipeRepo, 2) == nil {
		t.Fatalf("a variable main reads was not proposed (said %q)", said)
	}
}

// witness: internal/tools/env.go | if options.stateDir != "" { → if false {
// witness: internal/ops/bundle/group_env.go | return true, !env.Generated && !recipeAppSecret(env.Key, value) → return true, !recipeAppSecret(env.Key, value)
func TestGroupRecipeFollow_NPDrawnAnew_ASecretZcpDrewIsDrawnAnewEverywhere(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	lab.hq.seed(hq.RecipeRepo)
	lab.proposeRecipe(recipeReconcileClient())
	lab.hq.mergeChange(hq.RecipeRepo, 1)
	client := recipeReconcileClient().WithProjectEnv([]platform.ProjectEnvVar{
		{ID: "row-1", Key: "GREETER_TOKEN", Content: "Zk3vQ9xLr7TbN2mWc8JdHs5YgPfA1uEo", Type: platform.ProjectEnvUser, Sensitive: true},
		{ID: "row-2", Key: "PARTNER_TOKEN", Content: "Hq7sD2kWm9ZxC4vBn6TrLp1YgJf8AeUo", Type: platform.ProjectEnvUser, Sensitive: true},
	})
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterEnv(srv, client, "p1", "zcp", WithVaultAsks(lab.stateDir))
	for _, variable := range []string{"GREETER_TOKEN=<@generateRandomString(<48>)>", "PARTNER_TOKEN=given-by-a-partner"} {
		if result := callTool(t, srv, "zerops_env", map[string]any{"action": "set", "project": true, "sensitive": true, "variables": []string{variable}}); result.IsError {
			t.Fatal(getTextContent(t, result))
		}
	}
	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("GREETER_TOKEN} ${PARTNER_TOKEN")})
	if _, text, isError := lab.openChangeFrom("words", "Show the words"); isError {
		t.Fatal(text)
	}

	answer := lab.handOverWith(client)

	if !strings.Contains(answer.Message, "drawn anew in each") || !strings.Contains(answer.Message, "`PARTNER_TOKEN`: Stage and Production have none") {
		t.Errorf("answer = %q, want each secret's way said", answer.Message)
	}
	for _, tier := range hq.RecipeTierPaths {
		body := lab.hq.recipeFiles("words")[tier]
		if got := bundle.TierVaultValue(body, "", "GREETER_TOKEN"); !strings.Contains(got, "<@generateRandomString(") {
			t.Errorf("%s gives the project GREETER_TOKEN %q, want it generated: zcp drew it", tier, got)
		}
		if got := bundle.TierVaultValue(body, "", "PARTNER_TOKEN"); strings.Contains(got, "<@") {
			t.Errorf("%s gives the project PARTNER_TOKEN %q, want it left for a person", tier, got)
		}
	}
}

// witness: internal/tools/hq_recipe.go | if unset != "" { → if false {
// witness: internal/tools/hq_recipe_unset.go | holdsValue(own, key) → false
// witness: internal/tools/hq_recipe_inputs.go | && (env.Sensitive || env.Value != "") → && (true || env.Value != "")
func TestGroupRecipeFollow_NPUnsetHere_AMateLackingAHandSetSecretAsksForIt(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	lab.hq.seed(hq.RecipeRepo)
	holding := recipeReconcileClient().WithProjectEnv([]platform.ProjectEnvVar{
		{ID: "row-1", Key: "PARTNER_TOKEN", Content: "Hq7sD2kWm9ZxC4vBn6TrLp1YgJf8AeUo", Type: platform.ProjectEnvUser, Sensitive: true},
	})
	lab.proposeRecipe(holding)
	lab.hq.mergeChange(hq.RecipeRepo, 1)
	asked := func(client platform.Client) bool {
		lab.followRecipe(client, "zerops_env", json.RawMessage(`{"action":"set"}`))
		return slices.ContainsFunc(readRecipeRecord(lab.stateDir).Required, func(step string) bool {
			return strings.Contains(step, "this project lacks: PARTNER_TOKEN.") && strings.Contains(step, `action="request" project=true`)
		})
	}
	if !asked(recipeReconcileClient()) {
		t.Errorf("required = %q, want PARTNER_TOKEN asked of the person", readRecipeRecord(lab.stateDir).Required)
	}
	if !asked(recipeReconcileClient().WithProjectEnv([]platform.ProjectEnvVar{{ID: "row-1", Key: "PARTNER_TOKEN", Type: platform.ProjectEnvUser}})) {
		t.Errorf("required = %q, want PARTNER_TOKEN asked of a Mate that holds it with no value", readRecipeRecord(lab.stateDir).Required)
	}
	if asked(holding) {
		t.Errorf("a Mate holding PARTNER_TOKEN asks for it: %q", readRecipeRecord(lab.stateDir).Required)
	}
}

// labZeropsYAMLReading is the lab's zerops.yaml with its setups reading the
// Shared variable key.
func labZeropsYAMLReading(key string) string {
	return "zerops:\n  - setup: api\n    run:\n      base: nodejs@22\n      envVariables:\n        SECRET: ${" + key + "}\n      start: node index.js\n" +
		"  - setup: prod\n    run:\n      base: nodejs@22\n      envVariables:\n        SECRET: ${" + key + "}\n      start: node index.js\n"
}

// sameTierBesideStamp reports whether two tier files read the same once
// zcp's mark, which follows each of its edits, is left out.
func sameTierBesideStamp(a, b string) bool {
	unmarked := func(body string) string {
		var kept []string
		for line := range strings.SplitSeq(body, "\n") {
			if !strings.HasPrefix(line, "# zcp-recipe: ") {
				kept = append(kept, line)
			}
		}
		return strings.Join(kept, "\n")
	}
	return unmarked(a) == unmarked(b)
}
