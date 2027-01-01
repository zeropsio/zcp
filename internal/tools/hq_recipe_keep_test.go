// Tests for: tools/hq_recipe_keep.go — a service the setup files list stays
// there until somebody means to take it out.
package tools

import (
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

var everyTier = []string{recipeAgentTier, recipeStageTier, recipeProdTier}

// landFullerRecipe lands this Mate's own recipe with what its project does
// not run: a storage the app reads, a database, and a second part.
func landFullerRecipe(t *testing.T, lab *hqLab) map[string]string {
	t.Helper()
	runtime := func(dev, stage, setup string) bundle.GroupRuntime {
		repo, err := hq.RepoURLAt(lab.rt.HQ.Origin, labOrg, labApp, dev)
		if err != nil {
			t.Fatal(err)
		}
		return bundle.GroupRuntime{
			DevHostname: dev, ServiceType: "nodejs@22", RepoURL: repo, SetupName: "api",
			Stages: []bundle.GroupStage{{Hostname: stage, SetupName: setup}},
		}
	}
	layout, _, err := bundle.BuildGroupRecipe(bundle.GroupRecipeInputs{
		Name: labApp, Title: labApp, MateProjectName: "acme-mate-1", MateProjectID: labMate,
		Runtimes: []bundle.GroupRuntime{runtime("appdev", "appstage", "prod"), runtime("mailerdev", "mailerstage", "prod")},
		ManagedServices: []bundle.ManagedServiceEntry{
			{Hostname: "db", Type: "postgresql:single@18"},
			{Hostname: "orders", Type: "postgresql:single@18"},
			{Hostname: "files", Type: "object-storage"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	built, err := recipe.Build(layout)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, file := range built {
		files[file.Path] = file.Body
	}
	for _, path := range everyTier {
		for _, host := range []string{"files", "orders", "db"} {
			if !bundle.TierListsService(files[path], host) {
				t.Fatalf("%s carries no %s:\n%s", path, host, files[path])
			}
		}
	}
	lab.hq.landRecipeAsSquash(labMate, hq.RecipeProposalTitle, 1, files)
	return files
}

// KS-STAYS: a service the setup files list and this project does not run
// stays in every tier when something else changes there, a storage, a
// database and a part alike, and what the Mate added comes in.
// Breaks: a Mate whose project was made without the storage takes it out of
// Stage and Production by adding a cache.
//
// witness: internal/tools/hq_recipe_own.go | fates.in(file.Path, hq.FateStays) → fates.in(file.Path, "")
func TestGroupRecipe_KSStays_AServiceThisProjectDoesNotRunStaysInEveryTier(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	landFullerRecipe(t, lab)
	lab.landReading("cache")

	outcome := lab.proposeRecipe(recipeReconcileClient(cacheService))

	if outcome.Change == 0 {
		t.Fatalf("the cache was not proposed: %+v", outcome)
	}
	branch := lab.hq.recipeFiles(recipeBranch(outcome.Change))
	for path, parts := range map[string][]string{
		recipeAgentTier: {"mailerdev", "mailerstage"}, recipeStageTier: {"mailer"}, recipeProdTier: {"mailer"},
	} {
		body := branch[path]
		for _, host := range append([]string{"files", "orders", "db", "cache"}, parts...) {
			if !bundle.TierListsService(body, host) {
				t.Errorf("%s lost %s:\n%s", path, host, body)
			}
		}
		if mate, intact, _ := bundle.TierStamp(body); !intact || mate != labMate {
			t.Errorf("%s is no longer this Mate's own", path)
		}
	}
	if slices.ContainsFunc(outcome.Required, func(step string) bool { return strings.Contains(step, "removes") }) {
		t.Errorf("a step asks to take out what nobody gave up: %v", outcome.Required)
	}
}

// KS-QUIET: a project that only lacks what the setup files list proposes
// nothing and asks for no removal.
// Breaks: a new Mate made from an older setup proposes to drop a database.
//
// witness: internal/tools/hq_recipe_own.go | fates.in(file.Path, hq.FateStays) → fates.in(file.Path, hq.FateGoes)
func TestGroupRecipe_KSQuiet_AProjectThatOnlyLacksAServiceProposesNothing(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	landFullerRecipe(t, lab)

	outcome := lab.proposeRecipe(recipeReconcileClient())

	if outcome.Change != 0 || outcome.Committed || len(outcome.Required) > 0 {
		t.Errorf("a project without the services = %+v, want nothing proposed or asked", outcome)
	}
}

// KS-VALUE: the value a runtime reads a kept service by stays with it, a
// value of the whole project among them.
// Breaks: the storage stays and the app starts without its key.
//
// witness: internal/tools/hq_recipe_keep.go | if len(shared) > 0 { → if len(shared) < 0 {
// witness: internal/tools/hq_recipe_keep.go | len(reads) == 0 → len(reads) >= 0
func TestGroupRecipe_KSValue_AKeptServicesValueStaysWithIt(t *testing.T) {
	t.Parallel()
	main := "project:\n  name: a\n  vault:\n    S3_BUCKET: ${files_bucketName}\n    TEAM: gone\nservices:\n  - hostname: files\n    type: object-storage\n    priority: 10\n  - hostname: app\n    type: nodejs@22\n    buildFromGit: https://hq.example.com/git/o/a/app\n    zeropsSetup: prod\n    vault:\n      S3_KEY: ${files_accessKeyId}\n      S3_URL: http://files:9000\n      OLD: gone\n"
	composed := "project:\n  name: a\nservices:\n  - hostname: app\n    type: nodejs@22\n    buildFromGit: https://hq.example.com/git/o/a/app\n    zeropsSetup: prod\n"

	body, err := keepTierServices(main, composed, []string{"files"})

	if err != nil || !bundle.TierListsService(body, "files") || bundle.TierVaultValue(body, "app", "S3_KEY") != "${files_accessKeyId}" || !bundle.TierHoldsValue(body, "app", "S3_URL") || bundle.TierHoldsValue(body, "app", "OLD") ||
		bundle.TierVaultValue(body, "", "S3_BUCKET") != "${files_bucketName}" || bundle.TierHoldsValue(body, "", "TEAM") {
		t.Errorf("kept = %v\n%s", err, body)
	}
}

// KS-MEANT: a service leaves the setup files only by the call that names it,
// as its own change, which says that it goes: the pass keeps it and asks
// nothing, the call takes out what HQ says goes with it and nothing else, and
// calling again leaves the change as it is.
// Breaks: the app keeps a database everybody gave up, or loses one with no
// word of it.
//
// witness: internal/tools/hq_recipe_keep.go | removeTierServices(body, tier.removed) → removeTierServices(body, nil)
func TestGroupRecipe_KSMeant_AServiceLeavesOnlyByTheCallThatNamesIt(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for _, tc := range []struct{ host, stage string }{{"orders", "orders"}, {"mailerstage", "mailer"}} {
		t.Run(tc.host, func(t *testing.T) {
			t.Parallel()
			lab := newRecipeLab(t)
			main := landFullerRecipe(t, lab)
			lab.hq.setupParts = map[string][]string{"mailerstage": {"mailerdev"}}
			client := recipeReconcileClient()

			outcome := lab.proposeRecipe(client)
			if outcome.Change != 0 || len(outcome.Required) > 0 {
				t.Fatalf("after the delete = %+v, want nothing proposed or asked", outcome)
			}
			answer, text := lab.proposeService(client, tc.host)
			if answer == nil || answer.Change == 0 || !strings.Contains(answer.Message, "out of the app's setup") {
				t.Fatalf("service=%s = %s", tc.host, text)
			}
			if title := lab.hq.changeIn(hq.RecipeRepo, answer.Change).Title; title != "Remove "+tc.host+" from the app's environments" {
				t.Errorf("title = %q", title)
			}
			branch := lab.hq.recipeFiles(recipeBranch(answer.Change))
			for _, path := range everyTier {
				gone := []string{tc.stage}
				if path == recipeAgentTier {
					gone = []string{tc.host}
					if tc.host != tc.stage {
						gone = append(gone, "mailerdev")
					}
				}
				want := slices.DeleteFunc(bundle.TierHostnames(main[path]), func(h string) bool { return slices.Contains(gone, h) })
				if got := bundle.TierHostnames(branch[path]); !slices.Equal(got, want) {
					t.Errorf("%s = %v, want %v", path, got, want)
				}
			}
			again, text := lab.proposeService(client, tc.host)
			if again == nil || again.Change != answer.Change || !equalFiles(lab.hq.recipeFiles(recipeBranch(answer.Change)), branch) {
				t.Errorf("calling again = %s", text)
			}
			lab.hq.mergeChange(hq.RecipeRepo, answer.Change)
			if after := lab.proposeRecipe(client); after.Change != 0 || len(after.Required) > 0 {
				t.Errorf("after it landed = %+v, want nothing", after)
			}
		})
	}
}

// KS-CLOSEDADD: a person who closed the change that added a service can still
// have it taken out once it is there, and a removal they closed is not asked
// for again.
// Breaks: the delete's answer names a call that does nothing, or a person who
// said the service stays is asked at every pass.
//
// witness: internal/tools/delete.go | resp.Setup = steps.Setup → _ = steps.Setup
func TestGroupRecipe_KSClosedAdd_ADeletedServiceStillLeavesByTheCall(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	main := landFullerRecipe(t, lab)
	lab.landReading("cache")
	withCache := recipeReconcileClient(cacheService)
	added := lab.proposeRecipe(withCache)
	if added.Change == 0 {
		t.Fatalf("the cache was not proposed: %+v", added)
	}
	proposed := lab.hq.recipeFiles(recipeBranch(added.Change))
	lab.hq.closeChange(hq.RecipeRepo, added.Change)
	landed := map[string]string{}
	for path := range main {
		landed[path] = proposed[path]
	}
	lab.hq.landRecipeAsSquash("another-mate", "Add cache to the app's environments", 90, landed)
	process := &platform.Process{ID: "p1", Status: "FINISHED", ServiceStacks: []platform.ServiceStackRef{{ID: "svc-cache", Name: "cache"}}}
	client := recipeReconcileClient().WithProcess(process)

	said := getTextContent(t, finishDelete(t.Context(), client, labMate, lab.stateDir,
		deleteSteps{ServiceID: "svc-cache", Hostname: "cache", Process: process, Setup: setupKeepsLine("cache")}, nil, nil))
	if !strings.Contains(strings.ReplaceAll(said, `\"`, `"`), `service="cache"`) {
		t.Errorf("the delete's answer names no call: %s", said)
	}
	lab.landReading()
	if outcome := lab.proposeRecipe(client); outcome.Change != 0 || len(outcome.Required) > 0 {
		t.Errorf("after the delete = %+v, want nothing proposed or asked", outcome)
	}
	answer, text := lab.proposeService(client, "cache")
	if answer == nil || answer.Change == 0 || lab.hq.changeIn(hq.RecipeRepo, answer.Change).Title != "Remove cache from the app's environments" {
		t.Fatalf("service=cache = %s", text)
	}
	lab.hq.closeChange(hq.RecipeRepo, answer.Change)
	if outcome := lab.proposeRecipe(client); outcome.Change != 0 || len(outcome.Required) > 0 {
		t.Errorf("after the person closed the removal = %+v", outcome)
	}
}

// KS-BACK: a removal still open when the project runs a service of that name
// again takes nothing out, and closes by itself, whatever the new one's type.
// Breaks: a person who had the database made again accepts the old change and
// the environments lose it.
//
// witness: internal/tools/hq_recipe_waiting.go | if recipeRemoves(open) { → if recipeRemoves(open) && false {
// witness: internal/tools/hq_recipe.go | line != "" || err != nil { → err != nil {
func TestGroupRecipe_KSBack_ARemovalEndsWhenTheServiceRunsAgain(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for name, kind := range map[string]string{"as it was": "postgresql:single@18", "another type": "postgresql:single@17"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lab := newRecipeLab(t)
			landFullerRecipe(t, lab)
			lab.landReading("orders")
			answer, text := lab.proposeService(recipeReconcileClient(), "orders")
			if answer == nil || answer.Change == 0 {
				t.Fatal(text)
			}
			if outcome := lab.proposeRecipe(recipeReconcileClient()); equalFiles(lab.hq.recipeFiles(recipeBranch(answer.Change)), lab.hq.recipeFiles("main")) {
				t.Fatalf("a removal still meant was withdrawn: %+v", outcome)
			}
			orders := platform.ServiceStack{ID: "svc-orders", Name: "orders", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: kind, ServiceStackTypeCategoryName: "USER"}}

			outcome := lab.proposeRecipe(recipeReconcileClient(orders))

			if !equalFiles(lab.hq.recipeFiles(recipeBranch(answer.Change)), lab.hq.recipeFiles("main")) || !strings.Contains(outcome.Line, "stays in the app's setup") {
				t.Errorf("change #%d still takes orders out: %+v", answer.Change, outcome)
			}
		})
	}
}

// KS-PARTBACK: a removal still open when part of what it takes out stays by
// now is written again without that part, and says what still goes.
// Breaks: a person accepts the old change and the environments lose the service
// or the volume the app needs again.
//
// witness: internal/tools/hq_recipe_waiting.go | fates.takesOut() && len(hosts) > 1 { → fates.takesOut() {
func TestGroupRecipe_KSPartBack_ARemovalKeepsWhatStaysByNow(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	landFullerRecipe(t, lab)
	lab.hq.setupParts = map[string][]string{"mailerstage": {"mailerdev", "files"}}
	answer, text := lab.proposeService(recipeReconcileClient(), "mailerstage")
	if answer == nil || answer.Change == 0 {
		t.Fatal(text)
	}
	lists := func(path string, hosts ...string) []bool {
		body := lab.hq.recipeFiles(recipeBranch(answer.Change))[path]
		said := make([]bool, 0, len(hosts))
		for _, host := range hosts {
			said = append(said, bundle.TierListsService(body, host))
		}
		return said
	}
	if got := lists(recipeAgentTier, "mailerstage", "mailerdev", "files"); !slices.Equal(got, []bool{false, false, false}) {
		t.Fatalf("the removal leaves %v", got)
	}
	lab.hq.setupParts = nil

	outcome := lab.proposeRecipe(recipeReconcileClient())

	if got := lists(recipeAgentTier, "mailerstage", "mailerdev", "files"); !slices.Equal(got, []bool{false, true, true}) {
		t.Errorf("the AI Agent tier lists %v: %+v", got, outcome)
	}
	if got := lists(recipeStageTier, "mailer", "files"); !slices.Equal(got, []bool{false, true}) {
		t.Errorf("Stage lists %v: %+v", got, outcome)
	}
	if !strings.Contains(outcome.Line, "mailerstage") || strings.Contains(outcome.Line, "mailerdev") {
		t.Errorf("the pass says %q", outcome.Line)
	}
	if again := lab.proposeRecipe(recipeReconcileClient()); strings.Contains(again.Line, "written again") {
		t.Errorf("the next pass writes it once more: %+v", again)
	}
}

// KS-ANSWER: a delete in a Mate says that the app's setup keeps the service
// and names the call that takes it out of there; outside a Mate, and while the
// service still stands, nothing.
// Breaks: a person who deleted a database finds it in every new environment,
// and nobody said so.
//
// witness: internal/tools/delete.go | if rtInfo.MateEnabled && production == "" { → if false {
func TestDeleteTool_KSAnswer_SaysTheSetupKeepsTheServiceAndNamesTheCall(t *testing.T) {
	t.Parallel()
	pair := &workflow.ServiceMeta{
		Hostname: "mailerdev", Mode: topology.PlanModeStandard, BootstrapSession: "s1", BootstrappedAt: "2026-10-14T12:00:00Z",
		Stages: []topology.StageRef{{Hostname: "mailerstage", SetupName: "prod"}},
	}
	for _, tc := range []struct {
		name, host, process string
		mate                bool
		want, not           []string
	}{
		{name: "a database", host: "orders", process: "FINISHED", mate: true, want: []string{"orders", "stays there", `service="orders"`}},
		{name: "a pair's only stage", host: "mailerstage", process: "FINISHED", mate: true, want: []string{"stays there", `service="mailerstage"`}},
		{name: "a pair's dev service", host: "mailerdev", process: "FINISHED", mate: true, want: []string{"stays there", `service="mailerdev"`}},
		{name: "outside a Mate", host: "orders", process: "FINISHED", not: []string{"group-recipe"}},
		{name: "a delete that failed", host: "orders", process: "FAILED", mate: true, not: []string{"group-recipe"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			if err := workflow.WriteServiceMeta(stateDir, pair); err != nil {
				t.Fatal(err)
			}
			service := platform.ServiceStack{ID: "svc-1", Name: tc.host}
			mock := platform.NewMock().WithDeleteRemovesService(true).WithServices([]platform.ServiceStack{service}).WithService(&service).
				WithProcess(&platform.Process{ID: "proc-delete-svc-1", ActionName: "delete", Status: tc.process})
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterDelete(srv, mock, "proj-1", stateDir, nil, runtime.Info{MateEnabled: tc.mate}, nil)

			text := strings.ReplaceAll(getTextContent(t, callTool(t, srv, "zerops_delete", map[string]any{"serviceHostname": tc.host, "consent": tc.host})), `\"`, `"`)

			for _, want := range tc.want {
				if !strings.Contains(text, want) {
					t.Errorf("the answer lacks %q: %s", want, text)
				}
			}
			for _, not := range tc.not {
				if strings.Contains(text, not) {
					t.Errorf("the answer says %q: %s", not, text)
				}
			}
		})
	}
}
