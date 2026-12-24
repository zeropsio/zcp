// Tests for: tools/draft_values.go: what a hand-over corrects in main's tiers
// (recipe_parts_SENTENCES.md).
package tools

import (
	"maps"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/tools/draft_values.go | body := w.mend(t, edited.body, comp.environmentKeys[t.path]) → body := edited.body
// witness: internal/tools/draft_values.go | 		case t.theirs[entry] || stands != onMain: → 		case false:
// witness: internal/tools/draft_values.go | parents = append(parents, onMain) → parents = append(parents, nil)
func TestDraftValues_DVMend_AWrongAddressOnMainIsCorrectedByTheNextDraft(t *testing.T) {
	t.Parallel()
	lab, _ := draftValuesLab(t)
	client := recipeReconcileClient(workerStage, publicBuildRuntime("svc-mailpit", "mailpit", "alpine@3.21", "https://github.com/zerops-recipe-apps/mailpit-app")).
		WithProjectEnv([]platform.ProjectEnvVar{{Key: "SMTP_HOST", Content: "mailpit", Type: platform.ProjectEnvUser}})
	stage, production, mate := hq.RecipeTierPaths[hq.RecipeTierStage], hq.RecipeTierPaths[hq.RecipeTierProduction], hq.RecipeTierPaths[hq.RecipeTierMate]
	wrong := maps.Clone(lab.hq.recipeFiles("main"))
	for _, path := range []string{stage, production, mate} {
		for host, vault := range map[string]string{"": "project:\n  vault:\n    SMTP_HOST: mailpit\n    SMTP_PORT: \"1025\"\n", "worker": "services:\n  - hostname: worker\n    vault:\n      MAIL_URL: smtp://mailpit:1025\n"} {
			keys := []string{"SMTP_HOST", "SMTP_PORT"}
			if host != "" {
				keys = []string{"MAIL_URL"}
				if path == mate {
					continue
				}
			}
			body, err := bundle.AddTierServiceVault(wrong[path], vault, host, keys)
			if err != nil {
				t.Fatal(err)
			}
			wrong[path] = body
		}
	}
	lab.hq.landOnMain(hq.RecipeRepo, map[string]string{stage: wrong[stage], production: wrong[production], mate: wrong[mate]})
	lab.pushBranch("words", map[string]string{"worker.js": "\n"})
	opened, text, isError := lab.openChangeFrom("words", "Show the words")
	if isError {
		t.Fatal(text)
	}

	answer := lab.handOverWith(client)

	corrected := func(path string) string {
		t.Helper()
		body, err := bundle.RemoveTierVaultValues(strings.Replace(wrong[path], "SMTP_HOST: mailpit", "SMTP_HOST: {value: \"\", sensitive: true}", 1), "worker", []string{"MAIL_URL"})
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	files := lab.hq.recipeFiles("words")
	for path, want := range map[string]string{stage: corrected(stage), production: corrected(production), mate: wrong[mate]} {
		if files[path] != want {
			t.Errorf("the Draft holds %s as\n%s\nwant\n%s", path, files[path], want)
		}
		if got := lab.hq.recipeFiles("main")[path]; got != wrong[path] {
			t.Errorf("main's %s changed before the merge:\n%s", path, got)
		}
	}
	for _, want := range []string{
		"In 3 — Stage main gives `SMTP_HOST` the address of a service that environment does not run, mailpit: this Draft leaves it for the person",
		"In 4 — Small Production main gives `MAIL_URL` on worker the address of a service that environment does not run, mailpit: this Draft takes it out",
	} {
		if !strings.Contains(answer.Message, want) {
			t.Errorf("answer = %q, want %q in it", answer.Message, want)
		}
	}
	const described = "Corrects `MAIL_URL` and `SMTP_HOST` in the app's environments, where it names a service they do not run."
	if body := lab.hq.changeIn("appdev", opened.PullRequest).Body; strings.Count(body, described) != 1 {
		t.Errorf("the description says %q, want %q once", body, described)
	}

	// Another Draft with the same correction merges, with a value of its own.
	sibling, err := bundle.AddTierServiceVault(strings.Replace(corrected(stage), "\n", "\n# another pass\n", 1), "project:\n  vault:\n    SIBLING: \"1\"\n", "", []string{"SIBLING"})
	if err != nil {
		t.Fatal(err)
	}
	lab.hq.landOnMain(hq.RecipeRepo, map[string]string{stage: sibling, production: corrected(production)})
	hqc, linked := openHQ(lab.hq.client(), lab.rt)
	if !linked {
		t.Fatal("the lab's Mate reaches no HQ")
	}
	app := labApp
	draftTierRepairTurn(t.Context(), hqc, hq.NewMateState(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{{
		Number: opened.PullRequest, State: hq.ChangeOpen, Branch: "words", Standing: toldWhileWorking(),
		Repos: []hq.ChangeRepo{{Repo: "appdev"}, {Repo: hq.RecipeRepo, Mergeability: hq.MergeConflict}},
	}}}), "")
	if got := lab.hq.recipeFiles("words")[stage]; got != sibling {
		t.Errorf("beside another Draft's same correction Stage reads\n%s\nwant\n%s", got, sibling)
	}

	lab.editRecipeBranch(stage, func(body string) (string, error) {
		return strings.Replace(body, "SMTP_HOST: {value: \"\", sensitive: true}", "SMTP_HOST: mailpit", 1), nil
	})
	lab.handOverWith(client)
	files = lab.hq.recipeFiles("words")
	if got := bundle.TierVaultValue(files[stage], "", "SMTP_HOST"); got != "mailpit" {
		t.Errorf("the next hand-over wrote %q over the value a person gave Stage", got)
	}
	if files[production] != corrected(production) {
		t.Errorf("the next hand-over left production as\n%s", files[production])
	}
}

// witness: internal/tools/draft_values.go | mend.kept, _ = bundle.EnvironmentHolds(environment, m.Host, m.Key) → _ = environment
func TestDraftValues_DVMendKept_TheRunningEnvironmentsOwnValueIsSaid(t *testing.T) {
	t.Parallel()
	const main = "project:\n  vault:\n    SMTP_HOST: mailpit\nservices: []\n"
	mends, err := bundle.TierMends(main, func(string, []string) (string, string, bool) { return "", "mailpit", false })
	if err != nil {
		t.Fatal(err)
	}
	for _, held := range []bool{true, false} {
		environment := map[string][]string{}
		if held {
			environment[""] = []string{"smtp_host"}
		}
		write := draftWrite{}
		write.mend(valueTier{path: hq.RecipeTierPaths[hq.RecipeTierStage], main: main, held: main, mends: mends}, main, environment)
		if said := write.mendWords(); strings.Contains(said, "already has its own value of it, which stays") != held {
			t.Errorf("with the key held %t the answer says %q", held, said)
		}
	}
}
