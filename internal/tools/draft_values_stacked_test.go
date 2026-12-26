package tools

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
)

// stackOn opens branch above, cut from the checkout as it stands and holding files,
// on the Accepted version of change under. It answers its number.
func (l *hqLab) stackOn(under int, files map[string]string) int {
	l.t.Helper()
	const branch = "above"
	l.pushBranch(branch, files)
	opened, text, isError := l.openChangeFrom(branch, "On top of it")
	if isError {
		l.t.Fatal(text)
	}
	l.accept(under, 1)
	l.hq.mu.Lock()
	defer l.hq.mu.Unlock()
	l.hq.find(l.hq.appID, "appdev", opened.PullRequest, hq.ChangeOpen).Base = &hq.ChangeBase{Number: under, Version: 1}
	return opened.PullRequest
}

// accept keeps the heads of change number as its Accepted version, in each
// repository that has its branch.
func (l *hqLab) accept(number, version int) {
	l.t.Helper()
	branch := strings.TrimPrefix(l.hq.changeIn("appdev", number).Branch, "refs/heads/")
	for _, repo := range []string{"appdev", hq.RecipeRepo} {
		dir := l.hq.repoDir(labApp, repo)
		if head := l.hq.git(l.t.Context(), dir, "for-each-ref", "--format=%(objectname)", "refs/heads/"+branch); head != "" {
			l.hq.git(l.t.Context(), dir, "update-ref", fmt.Sprintf("refs/changes/%d/versions/%d/head", number, version), head)
		}
	}
}

// witness: internal/tools/draft_values.go | return onMain[key][line] || onUnder[key][line] }) → return onMain[key][line] || false && onUnder[key][line] })
// witness: internal/tools/draft_values.go | || bundle.TierHoldsValue(t.under, host, key) → || bundle.TierHoldsValue(t.main, host, key)
// witness: internal/tools/draft_values.go | if err != nil || base != nil && base.State != hq.ChangeOpen { → if err != nil || base == nil || base.State != hq.ChangeOpen {
func TestDraftValues_DVStacked_ADraftOnAnotherBringsItsOwnVariablesAlone(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for _, tt := range []struct {
		name, line string
		others     bool
	}{
		{name: "the other's line alone"},
		{name: "a line of its own naming the other's variable", line: "sign(process.env.API_SHARED_SECRET)\n"},
		{name: "on another Mate's Draft", others: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab, client := draftValuesLab(t)
			main := lab.hq.git(t.Context(), lab.hq.repoDir(labApp, hq.RecipeRepo), "rev-parse", "main")
			lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("API_SHARED_SECRET") + labWorkerSetup})
			under, text, isError := lab.openChangeFrom("words", "Show the words")
			if isError {
				t.Fatal(text)
			}
			lab.handOverWith(client)
			production := hq.RecipeTierPaths[hq.RecipeTierProduction]
			if tt.line == "" {
				lab.editRecipeBranch(production, func(body string) (string, error) {
					return regexp.MustCompile(`(?m)^.*API_SHARED_SECRET.*\n`).ReplaceAllString(body, ""), nil
				})
			}
			number := lab.stackOn(under.PullRequest, map[string]string{"worker.js": tt.line + "fetch(process.env.WORKER_URL)\n"})
			if tt.others {
				lab.hq.mu.Lock()
				lab.hq.find(lab.hq.appID, "appdev", under.PullRequest, hq.ChangeOpen).MateProjectID = "p-other"
				lab.hq.mu.Unlock()
			}

			lab.handOverOn("above", client)

			stage := lab.hq.recipeFiles("above")[hq.RecipeTierPaths[hq.RecipeTierStage]]
			if got := bundle.TierVaultValue(stage, "app", "WORKER_URL"); got != "http://worker:8080" || bundle.TierHoldsValue(stage, "", "API_SHARED_SECRET") {
				t.Errorf("the Draft on top brings WORKER_URL %q, want it, and nothing of the Draft under it:\n%s", got, stage)
			}
			if bundle.TierHoldsValue(lab.hq.recipeFiles("above")[production], "", "API_SHARED_SECRET") {
				t.Error("Production holds the other's variable")
			}
			if got := lab.hq.git(t.Context(), lab.hq.repoDir(labApp, hq.RecipeRepo), "merge-base", "refs/heads/above", "refs/heads/words"); got != main {
				t.Errorf("its recipe branch stands on %s, want main %s", got, main)
			}
			if body := lab.hq.changeIn("appdev", number).Body; !strings.Contains(body, "Brings `WORKER_URL` to the app's environments") {
				t.Errorf("description = %q, want its own variable named alone", body)
			}
		})
	}
}

// witness: internal/tools/draft_values.go | lackedServices(comp, main, file.Body), func(host string) bool { return bundle.TierListsService(tier.under, host) }) → lackedServices(comp, main, file.Body), func(host string) bool { return bundle.TierListsService(main, host) })
func TestDraftValues_DVStackedService_AServiceTheOtherBringsIsNotBroughtTwice(t *testing.T) {
	t.Parallel()
	lab, _ := draftValuesLab(t)
	client := recipeReconcileClient(workerStage, platform.ServiceStack{ID: "svc-cache", Name: "cache", Status: platform.ReadServiceStatus("ACTIVE"),
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "valkey:single@7.2", ServiceStackTypeCategoryName: "USER"}})
	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("cache_hostname") + labWorkerSetup})
	under, text, isError := lab.openChangeFrom("words", "Show the words")
	if isError {
		t.Fatal(text)
	}
	lab.handOverWith(client)
	if !bundle.TierListsService(lab.hq.recipeFiles("words")[hq.RecipeTierPaths[hq.RecipeTierStage]], "cache") {
		t.Fatal("the Draft under it brings no cache")
	}
	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("OTHER") + labWorkerSetup})
	number := lab.stackOn(under.PullRequest, map[string]string{"zerops.yaml": labZeropsYAMLReading("cache_hostname") + labWorkerSetup})

	lab.handOverOn("above", client)

	if change := lab.hq.changeIn("appdev", number); strings.Contains(change.Body, "Brings") || len(change.Joined) != 0 {
		t.Errorf("the Draft on top joined %v and says %q, want the service left to the one under it", change.Joined, change.Body)
	}
}

// witness: internal/tools/draft_values.go | + d.waiting(names, tiers) + → +
// witness: internal/tools/draft_values.go | if !gained { → if gained || !gained {
func TestDraftValues_DVStackedPart_AVariableOfAPartTheOtherAddsIsSaidToWait(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	lab.hq.seed(hq.RecipeRepo)
	if outcome := lab.proposeRecipe(recipeReconcileClient()); outcome.Change != 1 {
		t.Fatalf("the first recipe was not proposed: %+v", outcome)
	}
	lab.hq.mergeChange(hq.RecipeRepo, 1)
	addWorker(t, lab)
	client := recipeReconcileClient(workerStage).
		WithProjectEnv([]platform.ProjectEnvVar{{Key: "API_SHARED_SECRET", Content: draftValueOwn, Type: platform.ProjectEnvUser, Sensitive: true}}).
		WithServiceEnv(workerStage.ID, []platform.ServiceEnvVar{{Key: "QUEUE_NAME", Content: "words", Type: platform.ServiceEnvUser}})
	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("API_SHARED_SECRET") + labWorkerSetup})
	under, text, isError := lab.openChangeFrom("words", "Add a worker")
	if isError {
		t.Fatal(text)
	}
	lab.handOverWith(client)
	stage := hq.RecipeTierPaths[hq.RecipeTierStage]
	composed := lab.composedTier(recipeReconcileClient(workerStage), stage)
	lab.editRecipeBranch(stage, func(string) (string, error) { return composed, nil })
	client.WithProjectEnv([]platform.ProjectEnvVar{{Key: "API_SHARED_SECRET", Content: draftValueOwn, Type: platform.ProjectEnvUser, Sensitive: true},
		{Key: "WORDS_LIMIT", Content: "12", Type: platform.ProjectEnvUser}})
	number := lab.stackOn(under.PullRequest, map[string]string{"worker.js": "take(process.env.QUEUE_NAME, process.env.WORDS_LIMIT)\n"})

	answer := lab.handOverOn("above", client).Message

	if want := "this one starts on: `QUEUE_NAME` of worker. Hand this Draft over again once"; !strings.Contains(answer, want) {
		t.Errorf("answer = %q, want %q in it", answer, want)
	}
	if !bundle.TierHoldsValue(lab.hq.recipeFiles("above")[stage], "", "WORDS_LIMIT") {
		t.Fatal("the Draft on top has no recipe branch of its own yet")
	}

	lab.hq.landOnMain(hq.RecipeRepo, map[string]string{stage: lab.hq.recipeFiles("words")[stage]})
	lab.hq.mu.Lock()
	lab.hq.find(lab.hq.appID, "appdev", number, hq.ChangeOpen).Base = nil
	lab.hq.mu.Unlock()
	answer = lab.handOverOn("above", client).Message

	body := lab.hq.recipeFiles("above")[stage]
	if got := bundle.TierVaultValue(body, "worker", "QUEUE_NAME"); got != "words" || !bundle.TierHoldsValue(body, "", "WORDS_LIMIT") || strings.Contains(answer, "Not written yet") {
		t.Errorf("once the other merged worker holds QUEUE_NAME %q, want its value beside what the Draft brought (said %q):\n%s", got, answer, body)
	}
}

// witness: internal/tools/draft_values.go | && !bundle.TierHoldsValue(t.under, e.host, e.key) → && (true || t.under == "")
func TestDraftValues_DVStackedKept_AValueAPersonCorrectedStaysOnceTheOtherHoldsItsKey(t *testing.T) {
	t.Parallel()
	lab, client := draftValuesLab(t)
	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("API_SHARED_SECRET") + labWorkerSetup})
	under, text, isError := lab.openChangeFrom("words", "Show the words")
	if isError {
		t.Fatal(text)
	}
	lab.handOverWith(client)
	number := lab.stackOn(under.PullRequest, map[string]string{"worker.js": "fetch(process.env.WORKER_URL)\n"})
	lab.handOverOn("above", client)
	stage := hq.RecipeTierPaths[hq.RecipeTierStage]
	brought := lab.hq.recipeFiles("above")[stage]
	lab.editRecipeOn("above", stage, func(body string) (string, error) {
		return strings.Replace(body, "http://worker:8080", "http://worker:9090", 1), nil
	})
	lab.editRecipeBranch(stage, func(string) (string, error) { return brought, nil })
	lab.accept(under.PullRequest, 2)
	lab.hq.mu.Lock()
	lab.hq.find(lab.hq.appID, "appdev", number, hq.ChangeOpen).Base.Version = 2
	lab.hq.mu.Unlock()

	lab.handOverOn("above", client)

	if got := bundle.TierVaultValue(lab.hq.recipeFiles("above")[stage], "app", "WORKER_URL"); got != "http://worker:9090" {
		t.Errorf("Stage's WORKER_URL = %q, want the person's", got)
	}
}

// Main's zerops.yaml gives RETURN_DAYS, and one of the two Drafts takes it out.
//
// witness: internal/tools/draft_values.go | stands = tip → _ = tip
func TestDraftValues_DVStackedMoved_AVariableTravelsWithTheDraftThatTookItOut(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for name, underTakes := range map[string]bool{"the Draft under it takes it out": true, "it takes it out itself": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lab, client := draftValuesLab(t)
			taken := labZeropsYAMLReading("OTHER") + labWorkerSetup
			given := strings.ReplaceAll(taken, "envVariables:\n", "envVariables:\n        RETURN_DAYS: 14\n")
			lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": given, "returns.js": "days(process.env.RETURN_DAYS)\n"})
			if out, err := lab.devGit().ExecSSH(t.Context(), "appdev", "cd /var/www && git fetch -q origin main && git reset -q --hard FETCH_HEAD"); err != nil {
				t.Fatalf("starting from main: %v\n%s", err, out)
			}
			first, second := given+"# words\n", taken
			if underTakes {
				first = taken
			}
			lab.pushBranch("words", map[string]string{"zerops.yaml": first})
			under, text, isError := lab.openChangeFrom("words", "Show the words")
			if isError {
				t.Fatal(text)
			}
			lab.handOverWith(client)
			client.(*platform.Mock).WithServiceEnv("svc-appstage", []platform.ServiceEnvVar{{Key: "RETURN_DAYS", Content: "30", Type: platform.ServiceEnvUser}})
			lab.stackOn(under.PullRequest, map[string]string{"zerops.yaml": second, "ui.css": "a{}\n"})

			answer := lab.handOverOn("above", client).Message

			if brings := strings.Contains(answer, "The Draft brings `RETURN_DAYS`"); brings == underTakes {
				t.Errorf("the Draft on top brings RETURN_DAYS: %v, want %v (said %q)", brings, !underTakes, answer)
			}
		})
	}
}
