// Tests for: tools/draft_values.go, tools/draft_secret.go: the service a
// Draft's code reads or its values name travels with the Draft, and no secret of Stage or
// Production is asked for before the merge (recipe_parts_SENTENCES.md).
package tools

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/held"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
)

// labCache is a cache the Mate added to its project, in no tier on main.
func labCache() platform.ServiceStack {
	return platform.ServiceStack{ID: "svc-cache", Name: "cache", Status: platform.ReadServiceStatus("ACTIVE"),
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "valkey:single@7", ServiceStackTypeCategoryName: "USER"}}
}

// draftServiceLab is the lab whose tiers are on main and whose open Draft on
// "words" reads a cache main neither lists nor reads.
func draftServiceLab(t *testing.T) (*hqLab, platform.Client, int) {
	t.Helper()
	lab, _ := newPartsLab(t)
	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("cache_hostname")})
	opened, text, isError := lab.openChangeFrom("words", "Keep the words")
	if isError {
		t.Fatal(text)
	}
	return lab, recipeReconcileClient(labCache()), opened.PullRequest
}

// witness: internal/tools/draft_values.go | for _, host := range slices.Concat(t.utilities, t.services) { → for _, host := range t.utilities {
// witness: internal/tools/draft_values.go | || w.leaves(t, branchEntry{host: host}) { → || false {
// witness: internal/tools/draft_values.go | body, err := bundle.RemoveTierService(edited.body, host) → body, err := edited.body, error(nil)
func TestDraftValues_DVService_AManagedServiceTravelsWithTheDraftThatReadsIt(t *testing.T) {
	t.Parallel()
	lab, client, number := draftServiceLab(t)
	main := lab.hq.recipeFiles("main")

	answer := lab.handOverWith(client)

	if got := lab.hq.recipeFiles("main"); !maps.Equal(got, main) {
		t.Error("the hand-over wrote main of the recipe repository")
	}
	for _, path := range hq.RecipeTierPaths {
		if body := lab.hq.recipeFiles("words")[path]; !bundle.TierListsService(body, "cache") || strings.Count(body, "hostname: db\n") != 1 {
			t.Errorf("%s of the Draft, want the cache beside what main lists:\n%s", path, body)
		}
	}
	if got := lab.hq.changeIn("appdev", number).Body; !strings.Contains(got, "Brings the service `cache` to the app's environments when it merges.") {
		t.Errorf("description = %q (said %q), want the cache named", got, answer.Message)
	}
	head := lab.hq.git(t.Context(), lab.hq.repoDir(labApp, hq.RecipeRepo), "rev-parse", "refs/heads/words")
	lab.handOverWith(client)
	if got := lab.hq.git(t.Context(), lab.hq.repoDir(labApp, hq.RecipeRepo), "rev-parse", "refs/heads/words"); got != head {
		t.Error("a hand-over that brings the same wrote the branch again")
	}

	// A person takes it out of Production, which has one elsewhere.
	production := hq.RecipeTierPaths[hq.RecipeTierProduction]
	lab.editRecipeBranch(production, func(body string) (string, error) { return bundle.RemoveTierService(body, "cache") })
	answer = lab.handOverWith(client)
	if files := lab.hq.recipeFiles("words"); bundle.TierListsService(files[production], "cache") || !bundle.TierListsService(files[hq.RecipeTierPaths[hq.RecipeTierStage]], "cache") {
		t.Errorf("the cache came back to Production or left Stage (said %q)", answer.Message)
	}

	// Another Draft brought the same cache first: it is main's, not this one's.
	brought := lab.hq.recipeFiles("words")
	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("OTHER")})
	lab.handOverWith(client)
	if got := lab.hq.recipeFiles("words"); !maps.Equal(got, main) {
		t.Error("the Draft reads the cache no more, and its branch in the recipe repository differs from main")
	}
	if got := lab.hq.changeIn("appdev", number).Body; strings.Contains(got, "Brings ") {
		t.Errorf("description = %q, want no service named", got)
	}
	tiers := map[string]string{}
	for _, path := range hq.RecipeTierPaths {
		tiers[path] = brought[path]
	}
	lab.hq.landOnMain(hq.RecipeRepo, tiers)
	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("cache_port") + "# again\n"})
	lab.handOverWith(client)
	if got := lab.hq.changeIn("appdev", number).Body; strings.Contains(got, "Brings ") {
		t.Errorf("description = %q, want nothing brought: main lists the cache", got)
	}
}

// Every other Mate gets a mail catcher and its address, with the cache the catcher
// itself reads, or none of them.
//
// witness: internal/tools/draft_values.go | w.mates = edited.added → _ = edited.added
// witness: internal/tools/draft_values.go | 		body = withoutTierService(body, host) → 		_ = withoutTierService(body, host)
// witness: internal/tools/draft_values.go | lacks = append(lacks, u.Hostname) → _ = u
// witness: internal/tools/draft_values.go | bundle.TierGainsAddress(baseline, body, host) → bundle.TierGainsAddress(baseline, t.composed, host)
func TestDraftValues_DVUtility_AMailCatcherTravelsWithItsAddressToANewMate(t *testing.T) {
	t.Parallel()
	lab, _ := newPartsLab(t)
	client := recipeReconcileClient(
		labCache(),
		publicBuildRuntime("svc-mailpit", "mailpit", "alpine@3.21", "https://github.com/zerops-recipe-apps/mailpit-app"),
		publicBuildRuntime("svc-search", "search", "alpine@3.21", "https://github.com/zerops-recipe-apps/search-app"),
	).WithProjectEnv([]platform.ProjectEnvVar{
		{Key: "SMTP_HOST", Content: "mailpit", Type: platform.ProjectEnvUser},
		{Key: "SEARCH_HOST", Content: "search", Type: platform.ProjectEnvUser},
	}).WithServiceEnv("svc-mailpit", []platform.ServiceEnvVar{{Key: "MAIL_INDEX", Content: "redis://cache:6379", Type: platform.ServiceEnvUser}})
	lab.pushBranch("words", map[string]string{"mail.js": "send(process.env.SMTP_HOST)\n"})
	opened, text, isError := lab.openChangeFrom("words", "Mail the words")
	if isError {
		t.Fatal(text)
	}
	const described = "Gives every other Mate of the app `cache` and `mailpit` to run when it merges; Stage and Production do not get it."

	// The second hand-over finds what the first one wrote.
	for range 2 {
		answer := lab.handOverWith(client)
		for tier, path := range hq.RecipeTierPaths {
			body, inMate := lab.hq.recipeFiles("words")[path], tier == hq.RecipeTierMate
			if address := strings.Contains(body, "SMTP_HOST: mailpit\n"); address != inMate || bundle.TierListsService(body, "mailpit") != inMate || bundle.TierListsService(body, "cache") != inMate {
				t.Errorf("%s: the mail catcher and its address, want both in a new Mate and neither elsewhere (said %q):\n%s", path, answer.Message, body)
			}
			if inMate && !strings.Contains(body, "buildFromGit: https://github.com/zerops-recipe-apps/mailpit-app") {
				t.Errorf("%s does not say what builds the mail catcher:\n%s", path, body)
			}
			if bundle.TierListsService(body, "search") {
				t.Errorf("%s gained a service no value of the Draft names:\n%s", path, body)
			}
		}
		if got := lab.hq.changeIn("appdev", opened.PullRequest).Body; strings.Count(got, described) != 1 {
			t.Errorf("description = %q, want once %q", got, described)
		}
	}

	lab.pushBranch("words", map[string]string{"mail.js": "log('no mail')\n"})
	lab.handOverWith(client)
	if body := lab.hq.recipeFiles("words")[hq.RecipeTierPaths[hq.RecipeTierMate]]; bundle.TierListsService(body, "mailpit") || bundle.TierListsService(body, "cache") || strings.Contains(body, "SMTP_HOST") {
		t.Errorf("the Draft names SMTP_HOST no more, and its AI Agent tier keeps the mail catcher, its cache or its address:\n%s", body)
	}
	if got := lab.hq.changeIn("appdev", opened.PullRequest).Body; strings.Contains(got, "Gives every other Mate") {
		t.Errorf("description = %q, want no service named", got)
	}
}

// witness: internal/tools/draft_values.go | baseline = "" → baseline = t.main
func TestDraftValues_DVUtilityMain_AnInheritedAddressBringsItsMissingUtility(t *testing.T) {
	t.Parallel()
	const main = "project:\n  vault:\n    IMAGES_URL: http://proxy:8080\nservices: []\n"
	const composed = "services:\n  - hostname: proxy\n    type: alpine@3.21\n"
	for _, tt := range []struct {
		tier string
		body string
		want bool
	}{
		{hq.RecipeTierMate, main, true},
		{hq.RecipeTierMate, "services: []\n", false},
		{hq.RecipeTierStage, main, false},
	} {
		tier := valueTier{path: hq.RecipeTierPaths[tt.tier], main: main, held: tt.body, composed: composed, utilities: []string{"proxy"}}
		edited := recipeServiceTier{path: tier.path, body: tt.body}
		write := draftWrite{brought: map[branchEntry]bool{}}
		if err := write.managed(tier, &edited, draftNames{}); err != nil {
			t.Fatal(err)
		}
		if got := bundle.TierListsService(edited.body, "proxy"); got != tt.want {
			t.Errorf("%s lists proxy = %t, want %t for %q", tt.tier, got, tt.want, tt.body)
		}
	}
}

// Stage runs an image proxy as a database, and Small Production creates none
// from another application's code: it holds neither the service nor its address.
//
// witness: internal/tools/draft_values.go | lackedUtilities(comp, main, file.Body), func(host string) bool { return → lackedUtilities(comp, main, file.Body), func(host string) bool { return file.Path != hq.RecipeTierPaths[hq.RecipeTierMate] ||
func TestDraftValues_DVUtilityStage_AnImageProxyTravelsWithItsAddressAsADatabase(t *testing.T) {
	t.Parallel()
	lab, _ := newPartsLab(t)
	client := recipeReconcileClient(publicBuildRuntime("svc-imgproxy", "imgproxy", "alpine@3.21", "https://github.com/zerops-recipe-apps/imgproxy-app")).
		WithProjectEnv([]platform.ProjectEnvVar{{Key: "IMAGES_URL", Content: "http://imgproxy:8080", Type: platform.ProjectEnvUser}})
	lab.pushBranch("words", map[string]string{"images.js": "resize(process.env.IMAGES_URL)\n"})
	opened, text, isError := lab.openChangeFrom("words", "Resize the pictures")
	if isError {
		t.Fatal(text)
	}

	answer := lab.handOverWith(client)

	for tier, path := range hq.RecipeTierPaths {
		body, runs := lab.hq.recipeFiles("words")[path], tier != hq.RecipeTierProduction
		if address := strings.Contains(body, "imgproxy:8080"); address != runs || bundle.TierListsService(body, "imgproxy") != runs {
			t.Errorf("%s: the image proxy and its address, want both %v (said %q):\n%s", path, runs, answer.Message, body)
		}
		if runs && !strings.Contains(body, "buildFromGit: https://github.com/zerops-recipe-apps/imgproxy-app") {
			t.Errorf("%s does not say what builds the image proxy:\n%s", path, body)
		}
	}
	const described = "Brings the service `imgproxy`, with `IMAGES_URL`, to the app's environments when it merges."
	if got := lab.hq.changeIn("appdev", opened.PullRequest).Body; !strings.Contains(got, described) || strings.Contains(got, "Gives every") {
		t.Errorf("description = %q, want %q alone", got, described)
	}

	lab.pushBranch("words", map[string]string{"images.js": "show()\n"})
	lab.handOverWith(client)
	for _, path := range hq.RecipeTierPaths {
		if body := lab.hq.recipeFiles("words")[path]; bundle.TierListsService(body, "imgproxy") || strings.Contains(body, "IMAGES_URL") {
			t.Errorf("%s keeps the image proxy or its address, which the Draft names no more:\n%s", path, body)
		}
	}
}

// The platform builds a service whose entry names no setup from the one named
// like its hostname, which a repository of ours that declares `prod` and
// `dev` does not have.
//
// witness: internal/tools/hq_recipe_inputs.go | SetupName:        setup.Name, → SetupName:        "",
func TestDraftValues_DVUtilitySetup_AnImageProxyTravelsWithTheSetupThatBuiltIt(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	const repo = "https://github.com/zerops-recipe-apps/static-hello-world-app"
	for _, tt := range []struct{ name, serviceType, setup string }{
		{"the setup of its type", "alpine/static@1.0", "prod"},
		{"the other setup of its type", "ubuntu/nodejs@24", "dev"},
		{"no setup of its type", "go@1", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab, _ := newPartsLab(t)
			client := recipeReconcileClient(publicBuildRuntime("svc-imgproxy", "imgproxy", tt.serviceType, repo)).
				WithProjectEnv([]platform.ProjectEnvVar{{Key: "IMAGES_URL", Content: "http://imgproxy:8080", Type: platform.ProjectEnvUser}})
			lab.pushBranch("words", map[string]string{"images.js": "resize(process.env.IMAGES_URL)\n"})
			if _, text, isError := lab.openChangeFrom("words", "Resize the pictures"); isError {
				t.Fatal(text)
			}

			answer := lab.handOverWith(client)

			for _, tier := range []string{hq.RecipeTierMate, hq.RecipeTierStage} {
				body := lab.hq.recipeFiles("words")[hq.RecipeTierPaths[tier]]
				_, entry, _ := strings.Cut(body, "- hostname: imgproxy\n")
				entry, _, _ = strings.Cut(entry, "\n\n")
				_, setup, _ := strings.Cut(entry, "zeropsSetup: ")
				setup, _, _ = strings.Cut(setup, "\n")
				if !strings.Contains(entry, "buildFromGit: "+repo) || setup != tt.setup || !strings.Contains(body, "imgproxy:8080") {
					t.Errorf("%s: want the image proxy built with %q beside its address (said %q):\n%s", tier, tt.setup, answer.Message, body)
				}
			}
		})
	}
}

// The trailer names a service without its tier, so one somebody added to Stage
// is told from the one zcp added to the AI Agent tier.
//
// witness: internal/tools/draft_values.go | return tier.theirs[branchEntry{host: host}] → return false
func TestDraftValues_DVUtilityTheirs_AMailCatcherAddedToStageByHandStays(t *testing.T) {
	t.Parallel()
	lab, _ := newPartsLab(t)
	client := recipeReconcileClient(publicBuildRuntime("svc-mailpit", "mailpit", "alpine@3.21", "https://github.com/zerops-recipe-apps/mailpit-app")).
		WithProjectEnv([]platform.ProjectEnvVar{{Key: "SMTP_HOST", Content: "mailpit", Type: platform.ProjectEnvUser}})
	lab.pushBranch("words", map[string]string{"mail.js": "send(process.env.SMTP_HOST)\n"})
	if _, text, isError := lab.openChangeFrom("words", "Mail the words"); isError {
		t.Fatal(text)
	}
	lab.handOverWith(client)
	stage, mate := hq.RecipeTierPaths[hq.RecipeTierStage], lab.hq.recipeFiles("words")[hq.RecipeTierPaths[hq.RecipeTierMate]]
	lab.editRecipeBranch(stage, func(body string) (string, error) { return bundle.AddTierServiceInRank(body, mate, "mailpit") })

	answer := lab.handOverWith(client)

	for _, path := range []string{stage, hq.RecipeTierPaths[hq.RecipeTierMate]} {
		if body := lab.hq.recipeFiles("words")[path]; !bundle.TierListsService(body, "mailpit") {
			t.Errorf("%s lost the mail catcher (said %q):\n%s", path, answer.Message, body)
		}
	}
}

// witness: internal/ops/bundle/group_reads.go | add(sr.ServiceReads(node.Value)) → add(sr.ReferencedParts(node.Value))
func TestDraftValues_DVServiceAddress_AServiceReadByItsAddressTravelsAlike(t *testing.T) {
	t.Parallel()
	lab, _ := newPartsLab(t)
	// A package and an image of the service's name are no address of it.
	named := strings.ReplaceAll(labZeropsYAMLReading("X"), "    run:\n", "    build:\n      buildCommands:\n        - npm install @cache/client\n        - docker pull cache:7\n    run:\n")
	lab.pushBranch("words", map[string]string{"zerops.yaml": named})
	opened, text, isError := lab.openChangeFrom("words", "Keep the words")
	if isError {
		t.Fatal(text)
	}
	lab.handOverWith(recipeReconcileClient(labCache()))
	if got := lab.hq.changeIn("appdev", opened.PullRequest).Body; strings.Contains(got, "Brings ") {
		t.Errorf("description = %q, want no service named for a package and an image", got)
	}
	lab.pushBranch("words", map[string]string{"zerops.yaml": strings.ReplaceAll(named, "SECRET: ${X}", "CACHE_ENDPOINT: cache:6379")})

	answer := lab.handOverWith(recipeReconcileClient(labCache()))

	if got := lab.hq.changeIn("appdev", opened.PullRequest).Body; !strings.Contains(got, "Brings the service `cache` to the app's environments when it merges.") {
		t.Fatalf("description = %q (said %q), want the cache named", got, answer.Message)
	}
	for _, path := range hq.RecipeTierPaths {
		if body := lab.hq.recipeFiles("words")[path]; !bundle.TierListsService(body, "cache") {
			t.Errorf("%s of the Draft lacks the cache its code calls at cache:6379:\n%s", path, body)
		}
	}
}

// witness: internal/tools/draft_values.go | words = append(words, key, bundle.RuntimeLiftPrefix+key) → words = append(words, key)
// witness: internal/tools/draft_values.go | if line.File != file || !lifts[key] { → if line.File != file && !lifts[key] {
func TestDraftValues_DVLifted_AVariableOnlyTheBuildReadsTravelsWithTheDraft(t *testing.T) {
	t.Parallel()
	lab, client := draftValuesLab(t)
	built := strings.ReplaceAll(labZeropsYAMLReading("X"), "    run:\n      base: nodejs@22\n      envVariables:\n        SECRET: ${X}\n",
		"    build:\n      base: nodejs@22\n      envVariables:\n        VITE_API_URL: ${RUNTIME_WORKER_URL}\n    run:\n      base: nodejs@22\n")
	// Outside a build the lifted name is a variable of its own.
	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("RUNTIME_WORKER_URL") + labWorkerSetup, "call.js": "fetch(process.env.RUNTIME_WORKER_URL)\n"})
	opened, text, isError := lab.openChangeFrom("words", "Call the worker")
	if isError {
		t.Fatal(text)
	}
	lab.handOverWith(client)
	if got := lab.hq.changeIn("appdev", opened.PullRequest).Body; strings.Contains(got, "WORKER_URL") {
		t.Errorf("description = %q, want WORKER_URL left: no build reads it", got)
	}
	lab.pushBranch("words", map[string]string{"zerops.yaml": built + labWorkerSetup})

	answer := lab.handOverWith(client)

	if got := lab.hq.changeIn("appdev", opened.PullRequest).Body; !strings.Contains(got, "`WORKER_URL`") {
		t.Fatalf("description = %q (said %q), want WORKER_URL named", got, answer.Message)
	}
	for _, path := range hq.RecipeTierPaths {
		if body := lab.hq.recipeFiles("words")[path]; !strings.Contains(body, "WORKER_URL:") {
			t.Errorf("%s of the Draft lacks WORKER_URL, which its build reads:\n%s", path, body)
		}
	}
}

// witness: internal/tools/hq_recipe.go | withAsked(stateDir, own) → own
// witness: internal/tools/hq_recipe_inputs.go | return append(kept, asked...) → _ = kept; return append(held, asked...)
func TestDraftValues_DVAsked_AValueAPersonHasNotSavedYetTravelsUnset(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("runs real git against a fake HQ")
	}
	for _, tc := range []struct {
		name  string
		saved []platform.ProjectEnvVar
	}{
		{name: "nothing saved"},
		{name: "saved with nothing in it", saved: []platform.ProjectEnvVar{{Key: "MAIL_API_KEY", Type: platform.ProjectEnvUser}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lab, _ := draftValuesLab(t)
			client := recipeReconcileClient(workerStage).WithProjectEnv(append([]platform.ProjectEnvVar{
				{Key: "API_SHARED_SECRET", Content: draftValueOwn, Type: platform.ProjectEnvUser, Sensitive: true},
			}, tc.saved...))
			lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("MAIL_API_KEY")})
			opened, text, isError := lab.openChangeFrom("words", "Mail the words")
			if isError {
				t.Fatal(text)
			}
			for _, req := range []*ops.EnvRequestResult{
				{Key: "MAIL_API_KEY", Scope: ops.EnvRequestScopeShared},
				{Key: "API_SHARED_SECRET", Scope: ops.EnvRequestScopeShared},
				{Key: "WORKER_KEY", Scope: ops.EnvRequestScopeService, ServiceHostname: "appstage"},
			} {
				if _, _, err := ops.ClaimVaultAsk(lab.stateDir, req, ops.NewVaultAsk(req, time.Now())); err != nil {
					t.Fatal(err)
				}
			}

			answer := lab.handOverWith(client)

			for _, path := range hq.RecipeTierPaths {
				body := lab.hq.recipeFiles("words")[path]
				if !strings.Contains(body, "MAIL_API_KEY: {value: \"\", sensitive: true}") || strings.Count(body, "MAIL_API_KEY:") != 1 {
					t.Errorf("%s of the Draft, want MAIL_API_KEY held empty for a person, once:\n%s", path, body)
				}
			}
			if got := lab.hq.changeIn("appdev", opened.PullRequest).Body; !strings.Contains(got, "Brings `MAIL_API_KEY` to") {
				t.Errorf("description = %q (said %q), want the key named", got, answer.Message)
			}
			if !strings.Contains(answer.Message, "`MAIL_API_KEY`: Stage and Production have none") || strings.Contains(answer.Message, "WORKER_KEY") {
				t.Errorf("answer = %q, want the person's own value named and no other ask", answer.Message)
			}
		})
	}
}

// witness: internal/tools/env_request.go | if wasAsked && !isHeld { → if false && wasAsked && !isHeld {
func TestDraftValues_DVDeclined_AValueAPersonDeclinedLeavesTheDraftOnceDeleted(t *testing.T) {
	t.Parallel()
	lab, client := draftValuesLab(t)
	main := lab.hq.recipeFiles("main")
	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("MAIL_API_KEY") + labWorkerSetup})
	opened, text, isError := lab.openChangeFrom("words", "Mail the words")
	if isError {
		t.Fatal(text)
	}
	req := &ops.EnvRequestResult{Key: "MAIL_API_KEY", Scope: ops.EnvRequestScopeShared}
	if _, _, err := ops.ClaimVaultAsk(lab.stateDir, req, ops.NewVaultAsk(req, time.Now())); err != nil {
		t.Fatal(err)
	}
	if answer := lab.handOverWith(client); strings.Contains(answer.Message, "delete") {
		t.Errorf("answer = %q, want no delete ordered: the Mate's server tells zcp of a decline", answer.Message)
	}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterEnv(srv, client, "proj-1", "", WithVaultAsks(lab.stateDir))
	deleted := callTool(t, srv, "zerops_env", map[string]any{"action": "delete", "project": true, "variables": []string{"MAIL_API_KEY"}})

	if got := resultText(t, deleted); deleted.IsError || !strings.Contains(got, "`MAIL_API_KEY` was asked for and never saved") {
		t.Fatalf("delete = %s, want the request forgotten", got)
	}
	lab.handOverWith(client)
	if got := lab.hq.recipeFiles("words"); !maps.Equal(got, main) {
		t.Error("the Draft still brings a value the person declined")
	}
	if got := lab.hq.changeIn("appdev", opened.PullRequest).Body; strings.Contains(got, "Brings ") {
		t.Errorf("description = %q, want nothing brought", got)
	}
}

// witness: internal/tools/hq_recipe_managed.go | if names.mainReadsService(host, mains...) { → if true || names.mainReadsService(host, mains...) {
// witness: internal/tools/hq_recipe_managed.go | if !names.mainReadsService(m.Hostname, mains...) { → if false && !names.mainReadsService(m.Hostname, mains...) {
func TestGroupRecipeService_DVOneWay_AServiceADraftReadsIsNoChangeOfItsOwn(t *testing.T) {
	t.Parallel()
	lab, client, _ := draftServiceLab(t)

	if outcome := lab.proposeRecipe(client); outcome.Change != 0 || strings.Contains(outcome.Line, "cache") {
		t.Errorf("a pass speaks of a service that travels with a Draft: %+v", outcome)
	}
	if answer, text := lab.proposeService(client, "cache"); answer != nil || !strings.Contains(text, "this Mate's Draft #") || !strings.Contains(text, "travels with it") {
		t.Errorf("service=cache = %+v %s, want it refused naming the Draft", answer, text)
	}
}

// witness: internal/tools/hq_recipe_managed.go | unread = append(unread, m.Hostname) → _ = unread
func TestGroupRecipeService_DVAlone_AServiceNoCodeReadsIsProposedOnlyWhenAsked(t *testing.T) {
	t.Parallel()
	lab, _ := newPartsLab(t)
	client := recipeReconcileClient(labCache())

	if outcome := lab.proposeRecipe(client); outcome.Change != 0 || !strings.Contains(outcome.Line, "no code reads cache yet") {
		t.Errorf("outcome = %+v, want the line that says when it travels", outcome)
	}
	if answer, text := lab.proposeService(client, "cache"); answer == nil || answer.Change == 0 {
		t.Errorf("a service asked for by itself was not proposed: %s", text)
	}
}

// witness: internal/tools/draft_secret.go | if !at.brings(key) { → if true {
// witness: internal/tools/draft_values.go | n.constant[key] && !n.readOnMain[key] → n.constant[key] && false
func TestAppPropose_DVSecret_ADraftsSecretIsAskedForAfterTheMerge(t *testing.T) {
	t.Parallel()
	lab, _ := draftValuesLab(t)
	lab.hq.landOnMain("appdev", map[string]string{"names.js": "const STRIPE_KEY = \"stripe\"\nsign(process.env.SIGNING_KEY)\n"})
	lab.pushBranch("words", map[string]string{"index.js": "send(process.env.SMTP_PASSWORD, process.env.STRIPE_KEY, process.env.SIGNING_KEY)\n"})
	opened, text, isError := lab.openChangeFrom("words", "Send the words")
	if isError {
		t.Fatal(text)
	}
	app := observedApp{doer: lab.hq.client(), rt: lab.rt}
	lab.snapshotMate(t.Context())

	err := app.ofDraft(t.Context(), "app", "SMTP_PASSWORD")

	if err == nil || !strings.Contains(err.Error(), "this Mate's Draft #") {
		t.Errorf("a secret only a Draft names = %v, want it refused naming the Draft", err)
	}
	if err := app.ofDraft(t.Context(), "app", "STRIPE_KEY"); err == nil {
		t.Error("a key main calls a constant by and a Draft reads goes to the person, want it asked for after the merge")
	}
	if err := app.ofDraft(t.Context(), "app", "SIGNING_KEY"); err != nil {
		t.Errorf("a key main reads and a Draft reads too = %v, want the card", err)
	}
	if err := app.ofDraft(t.Context(), "app", "NOBODY_READS"); err != nil {
		t.Errorf("a key no code names = %v, want the card", err)
	}
	lab.hq.mergeChange("appdev", opened.PullRequest)
	lab.snapshotMate(t.Context())
	if err := app.ofDraft(t.Context(), "app", "SMTP_PASSWORD"); err != nil {
		t.Errorf("once merged = %v, want the card", err)
	}
}

// Main of one part reads a key that a Draft of the other part alone brings to
// its own.
//
// witness: internal/tools/draft_secret.go | at = names.byRepo[repo].movedOut(held.SetupName) → _ = repo
// witness: internal/tools/draft_values.go | 	one = one.movedOut("") → 	one = one.movedOut("none")
// witness: internal/ops/bundle/group_reads.go | if !gives[key] { → if len(gives) >= 0 {
func TestAppPropose_DVSecretRepo_AServicesSecretFollowsTheCodeOfItsOwnRepository(t *testing.T) {
	t.Parallel()
	lab, _ := twoRepositoriesLab(t, "webdev", "webstage")
	lab.hq.landOnMain("webdev", map[string]string{"mail.js": "send(process.env.SMTP_PASSWORD, process.env.HOOK_KEY)\n"})
	kept := strings.ReplaceAll(setupsYAML("api", "prod"), "      start:", "      envVariables:\n        KEPT_KEY: x\n      start:")
	given := strings.ReplaceAll(kept, "KEPT_KEY: x\n", "KEPT_KEY: x\n        HOOK_KEY: x\n        PAGE_KEY: x\n")
	lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": given, "hook.js": "hook(process.env.HOOK_KEY, process.env.PAGE_KEY, process.env.KEPT_KEY)\n"})
	if out, err := lab.devGit().ExecSSH(t.Context(), "appdev", "cd /var/www && git fetch -q origin main && git reset -q --hard FETCH_HEAD"); err != nil {
		t.Fatalf("starting from main: %v\n%s", err, out)
	}
	lab.pushBranch("words", map[string]string{"zerops.yaml": kept, "index.js": "send(process.env.SMTP_PASSWORD, process.env.STRIPE_KEY)\n"})
	if _, text, isError := lab.openChangeFrom("words", "Send the words"); isError {
		t.Fatal(text)
	}
	app := observedApp{doer: lab.hq.client(), rt: lab.rt}
	lab.snapshotMate(t.Context())

	if err := app.ofDraft(t.Context(), "app", "SMTP_PASSWORD"); err == nil || !strings.Contains(err.Error(), "this Mate's Draft #") {
		t.Errorf("a secret of app only a Draft names = %v, want it refused naming the Draft", err)
	}
	if err := app.ofDraft(t.Context(), "web", "SMTP_PASSWORD"); err != nil {
		t.Errorf("a secret web's main reads = %v, want the card", err)
	}
	if err := app.ofDraft(t.Context(), "web", "STRIPE_KEY"); err != nil {
		t.Errorf("a key no code of web names = %v, want the card", err)
	}
	if err := app.ofDraft(t.Context(), "", "STRIPE_KEY"); err == nil {
		t.Error("a key of the project only a Draft names goes to the person, want it asked for after the merge")
	}
	for _, of := range []struct{ host, key string }{{"app", "HOOK_KEY"}, {"", "PAGE_KEY"}} {
		if err := app.ofDraft(t.Context(), of.host, of.key); err == nil {
			t.Errorf("%s of %q, which main's zerops.yaml gives till the Draft merges, goes to the person", of.key, of.host)
		}
	}
	if err := app.ofDraft(t.Context(), "", "KEPT_KEY"); err != nil {
		t.Errorf("a key the Draft's zerops.yaml gives as main's does = %v, want the card", err)
	}
	if err := app.ofDraft(t.Context(), "", "HOOK_KEY"); err != nil {
		t.Errorf("a Shared key web's main reads, which a Draft takes out of app's zerops.yaml = %v, want the card", err)
	}
}

// witness: internal/tools/hq_recipe_required.go | return !bundle.TierListsService(body, u.Host) || → return false && !bundle.TierListsService(body, u.Host) || false &&
// witness: internal/tools/hq_recipe_required.go | return !bundle.TierHoldsValue(body, "", u.Key) → return false
// witness: internal/tools/hq_recipe_required.go | u.Names == "" && bundle.TierGivesValue(body → u.Names == "none" && bundle.TierGivesValue(body
// witness: internal/tools/hq_recipe_required.go | u.Names == "" && bundle → bundle
// witness: internal/ops/bundle/group_env.go | if len(made) == 0 && !u.Given || slices → if len(made) == 0 || slices
func TestGroupRecipe_DVToSet_APersonIsAskedForMainsValuesAlone(t *testing.T) {
	t.Parallel()
	lab, client := draftValuesLab(t)
	stage := recipe.Tier{Index: 3, Title: "Stage", ToSet: []recipe.Unset{
		{Key: "MAINS"}, {Key: "DRAFTS"}, {Host: "app", Key: "SMTP_PASSWORD"}, {Host: "app", Key: "STRIPE_KEY"}, {Host: "app", Key: "MAIL_TOKEN"}, {Host: "app", Key: "SIGNING_KEY"}, {Host: "cache", Key: "CACHE_TOKEN"},
		{Key: "DRAWN"}, {Host: "app", Key: "OWN_DRAWN"}, {Key: "MAIL_HOST", Names: "mailpit"},
	}}
	body := lab.hq.recipeFiles("main")[stage.ImportPath()]
	lab.hq.landOnMain(hq.RecipeRepo, map[string]string{stage.ImportPath(): strings.NewReplacer(
		"services:\n", "  vault:\n    MAINS: \"\"\n    DRAWN: {value: <@generateRandomString(<24>)>, sensitive: true}\n    MAIL_HOST: mailpit\nservices:\n",
		"hostname: app\n", "hostname: app\n    vault:\n      OWN_DRAWN: <@generateRandomString(<24>)>\n").Replace(body)})
	lab.hq.landOnMain("appdev", map[string]string{"names.js": "const MAIL_TOKEN = \"mail\"\nsign(process.env.SIGNING_KEY)\n"})
	lab.pushBranch("words", map[string]string{"index.js": "send(process.env.SMTP_PASSWORD, process.env.DRAFTS, process.env.MAIL_TOKEN, process.env.SIGNING_KEY)\n"})
	if _, text, isError := lab.openChangeFrom("words", "Send the words"); isError {
		t.Fatal(text)
	}
	lab.snapshotMate(t.Context())
	comp, outcome, ok := composeGroupRecipe(t.Context(), client, lab.hq.client(), lab.rt, lab.stateDir, lab.schemas)
	if !ok {
		t.Fatalf("the recipe does not compose: %+v", outcome)
	}
	defer comp.close()

	got, err := recipeToSetOnMain(t.Context(), comp, recipe.Layout{Tiers: []recipe.Tier{stage}})

	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(stage.ToSet))
	for _, u := range got.Tiers[0].ToSet {
		if !u.Given {
			keys = append(keys, u.Key)
		}
	}
	if want := []string{"MAINS", "STRIPE_KEY", "SIGNING_KEY", "MAIL_HOST"}; !slices.Equal(keys, want) {
		t.Errorf("asked for %q, want %q: a Draft's come with its merge, and Zerops draws what main's tier generates", keys, want)
	}
	// A key an environment lacks HQ writes with the tier's value; one it holds empty stays empty.
	const drawn = "DRAWN in the project"
	for name, at := range map[string]struct {
		environments []appEnvironment
		asked        bool
	}{
		"no Stage yet":           {nil, false},
		"a Stage without it":     {[]appEnvironment{{tier: stage.ImportPath(), projectID: "P_STAGE", answers: held.Answers{{Key: "DRAWN"}: hqAnswer(hqBrings)}}}, false},
		"a Stage that holds it":  {[]appEnvironment{{tier: stage.ImportPath(), projectID: "P_STAGE", answers: held.Answers{{Key: "DRAWN"}: hqAnswer(hqHeld)}}}, false},
		"a Stage holds it empty": {[]appEnvironment{{tier: stage.ImportPath(), projectID: "P_STAGE", answers: held.Answers{{Key: "DRAWN"}: hqAnswer(hqEmpty)}}}, true},
	} {
		got.Tiers[0].ToSet = slices.DeleteFunc(slices.Clone(got.Tiers[0].ToSet), func(u recipe.Unset) bool { return !u.Given })
		asks, _ := recipeToSetSteps(got, "shop - Ana", at.environments)
		steps := strings.Join(asks, "\n")
		if strings.Contains(steps, drawn) != at.asked || strings.Contains(steps, "OWN_DRAWN") {
			t.Errorf("%s: steps = %q, want DRAWN asked %t", name, steps, at.asked)
		}
	}
}

// witness: internal/tools/hq_recipe_respect.go | _, kept := now[path]; !kept { → _, kept := now[path]; !kept && false {
// witness: internal/tools/hq_recipe_respect.go | return !kept → return !kept && false
// witness: internal/tools/hq_recipe_respect.go | recipe.File{Path: path, Body: body}), nil → recipe.File{Path: path, Body: body}) || true, nil
func TestDraftValues_DVInherited_AProposalAPersonWroteInIsLeftAsItIs(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	stage := hq.RecipeTierPaths[hq.RecipeTierStage]
	for _, tc := range []struct {
		name string
		edit map[string]string // on the open proposal, "" for a deleted file
		left bool
	}{
		{"untouched", nil, false},
		{"a README beside the tier", map[string]string{"3 — Stage/README.md": "What Stage is for.\n"}, true},
		{"notes of their own", map[string]string{"NOTES.md": "Ask before a merge.\n"}, true},
		{"a tier taken out", map[string]string{stage: ""}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lab := newRecipeLab(t)
			lab.hq.seed(hq.RecipeRepo)
			lab.mustPropose(lab.mock)
			lab.hq.mergeChange(hq.RecipeRepo, 1)
			client := recipeReconcileClient(labCache())
			proposed, text := lab.proposeService(client, "cache")
			if proposed == nil {
				t.Fatal(text)
			}
			branch := strings.TrimPrefix(proposed.Branch, "refs/heads/")
			lab.commitAs([2]string{"Person", "person@example.invalid"}, branch, tc.edit)
			lab.inheritRecipeChanges()
			before := lab.hq.recipeFiles(branch)
			lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("cache_hostname")})
			if _, text, isError := lab.openChangeFrom("words", "Keep the words"); isError {
				t.Fatal(text)
			}

			answer := lab.handOverWith(client).Message

			if got := maps.Equal(lab.hq.recipeFiles(branch), before); got != tc.left {
				t.Errorf("the proposal left as it was = %v, want %v (said %q)", got, tc.left, answer)
			}
			if !tc.left && !maps.Equal(lab.hq.recipeFiles(branch), lab.hq.recipeFiles("main")) {
				t.Errorf("the withdrawn proposal differs from main: %v", diffPaths(lab.hq.recipeFiles("main"), lab.hq.recipeFiles(branch)))
			}
			if want := "zcp leaves it"; strings.Contains(answer, want) != tc.left {
				t.Errorf("the hand-over says %q, want %q there: %v", answer, want, tc.left)
			}
		})
	}

	t.Run("a tier the proposal adds, taken out", func(t *testing.T) {
		t.Parallel()
		lab := newRecipeLab(t)
		branch := recipeBranch(lab.mustPropose(lab.mock))
		lab.commitAs([2]string{"Person", "person@example.invalid"}, branch, map[string]string{stage: ""})
		lab.inheritRecipeChanges()

		outcome := lab.proposeRecipe(recipeReconcileClient(labCache()))

		if _, back := lab.hq.recipeFiles(branch)[stage]; back {
			t.Errorf("zcp puts the tier a person took out back (said %q)", outcome.Line)
		}
	})

	// The Mate's agent commits with zcp's own identity.
	for who, as := range map[string][2]string{
		"a person":         {"Person", "person@example.invalid"},
		"the Mate's agent": {ops.DeployGitIdentity.Name, ops.DeployGitIdentity.Email},
	} {
		t.Run("the setup's README, reworded by "+who, func(t *testing.T) {
			t.Parallel()
			lab := newRecipeLab(t)
			branch := recipeBranch(lab.mustPropose(lab.mock))
			lab.commitAs(as, branch, map[string]string{"3 — Stage/README.md": "What Stage is for.\n"})
			lab.inheritRecipeChanges()

			outcome := lab.proposeRecipe(recipeReconcileClient(labCache()))

			if got := lab.hq.recipeFiles(branch)["3 — Stage/README.md"]; got != "What Stage is for.\n" {
				t.Errorf("the README reads %q (said %q)", got, outcome.Line)
			}
		})
	}
}

// commitAs is a commit on branch of the recipe repository by who, a name and
// an email, each file as files gives it, one given "" taken out; none for no
// files.
func (l *hqLab) commitAs(who [2]string, branch string, files map[string]string) {
	l.t.Helper()
	if len(files) == 0 {
		return
	}
	ctx, clone := l.t.Context(), filepath.Join(l.t.TempDir(), "group")
	l.hq.git(ctx, "", "clone", "-q", "-b", branch, l.hq.repoDir(labApp, hq.RecipeRepo), clone)
	for path, body := range files {
		if body == "" {
			l.hq.git(ctx, clone, "rm", "-q", path)
			continue
		}
		// The clone is not on disk while the lab replays its recording.
		file := filepath.Join(clone, path)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			l.t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			l.t.Fatal(err)
		}
	}
	l.hq.git(ctx, clone, "add", "-A")
	l.hq.git(ctx, clone, "-c", "user.name="+who[0], "-c", "user.email="+who[1], "commit", "-qm", "An edit")
	if out, err := l.hq.lab.combined(ctx, "", append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "FAKE_HQ_AS_HQ=1"), "git", "-C", clone, "push", "-q", "origin", branch); err != nil {
		l.t.Fatalf("the person's push: %v\n%s", err, out)
	}
}

// inheritRecipeChanges leaves this Mate without a record of what zcp pushed,
// as one that took the changes over from a Mate that is gone.
func (l *hqLab) inheritRecipeChanges() {
	l.t.Helper()
	if err := os.RemoveAll(filepath.Join(l.stateDir, recipePushedDir)); err != nil {
		l.t.Fatal(err)
	}
}
