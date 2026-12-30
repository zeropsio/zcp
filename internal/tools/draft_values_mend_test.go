// Tests for: tools/draft_values.go: what a hand-over corrects in main's tiers
// (recipe_parts_SENTENCES.md).
package tools

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/tools/draft_values.go | body := w.mend(t, edited.body) → body := edited.body
// witness: internal/tools/draft_values.go | case t.theirs[entry] || stands != onMain: → case false && (t.theirs[entry] || stands != onMain):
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
	// The Draft's branch in the recipe repository begins with a person's commit.
	persons := strings.Replace(wrong[mate], "1025", "2525", 1)
	lab.hq.git(t.Context(), lab.hq.repoDir(labApp, hq.RecipeRepo), "branch", "words", "main")
	lab.editRecipeBranch(mate, func(body string) (string, error) { return strings.Replace(body, "1025", "2525", 1), nil })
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
	for path, want := range map[string]string{stage: corrected(stage), production: corrected(production), mate: persons} {
		got := files[path]
		if path == mate && bundle.TierListsService(got, "mailpit") {
			got, _, _ = strings.Cut(got, "\n  - hostname: mailpit\n")
		}
		if got != want {
			t.Errorf("the Draft holds %s as\n%s\nwant\n%s", path, files[path], want)
		}
		if got := lab.hq.recipeFiles("main")[path]; got != wrong[path] {
			t.Errorf("main's %s changed before the merge:\n%s", path, got)
		}
	}
	for _, want := range []string{
		"In 3 — Stage and 4 — Small Production main gives `SMTP_HOST` the address of a service that does not run there, mailpit: this Draft takes it out",
		"`SMTP_HOST`: Stage and Production have none and it is not copied, so Mate itself asks for it after the merge",
	} {
		if !strings.Contains(answer.Message, want) {
			t.Errorf("answer = %q, want %q in it", answer.Message, want)
		}
	}
	const described = "Corrects `MAIL_URL` and `SMTP_HOST` in the app's environments, where it names a service they do not run."
	if body := lab.hq.changeIn("appdev", opened.PullRequest).Body; strings.Count(body, described) != 1 {
		t.Errorf("the description says %q, want %q once", body, described)
	}

	// A value a person gives back there, main still wrong, is theirs.
	give := func(from, to string) {
		t.Helper()
		lab.editRecipeBranch(stage, func(body string) (string, error) { return strings.Replace(body, from, to, 1), nil })
	}
	const left, given = "SMTP_HOST: {value: \"\", sensitive: true}", "SMTP_HOST: mailpit"
	give(left, given)
	lab.handOverWith(client)
	files = lab.hq.recipeFiles("words")
	if got := bundle.TierVaultValue(files[stage], "", "SMTP_HOST"); got != "mailpit" {
		t.Errorf("the next hand-over wrote %q over the value a person gave Stage", got)
	}
	if files[production] != corrected(production) {
		t.Errorf("the next hand-over left production as\n%s", files[production])
	}
	give(given, left)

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
}

// witness: internal/tools/draft_values.go | told.unset, told.names = true, m.Names → told.nothing = true
func TestDraftValues_DVMendKept_TheRunningEnvironmentsOwnValueIsSaid(t *testing.T) {
	t.Parallel()
	const main = "project:\n  vault:\n    SMTP_HOST: mailpit\nservices: []\n"
	mends, err := bundle.TierMends(main, func(string, []string) (string, string, bool) { return "", "mailpit", false })
	if err != nil {
		t.Fatal(err)
	}
	write := draftWrite{}
	write.mend(valueTier{path: hq.RecipeTierPaths[hq.RecipeTierStage], main: main, held: main, mends: mends}, main)
	said := groupRecipeComposition{environments: toldEnvironments(map[string]map[string]string{"A": {"SMTP_HOST": hqHeld}})}.valueWords(write.told)
	const want = "`SMTP_HOST`: Stage \"A\" keeps the value it has, to check there in Zerops; Stage \"B\" has none and it is not copied, so Mate itself asks for it after the merge, on Stage \"B\"."
	if !strings.Contains(said, want) {
		t.Errorf("the answer says %q, want %q in it", said, want)
	}
}

// witness: internal/tools/draft_values.go | stands, _, placed := entry.in(body) → stands, _, placed := entry.in(body); placed = true
// witness: internal/tools/draft_values.go | (m.written || !written) { → (m.written || !written || true) {
// witness: internal/tools/draft_values.go | return without(value, runs) → return without(value, bundle.TierHostnames(main))
func TestDraftValues_DVMendBranch_WhatTheBranchListsDecides(t *testing.T) {
	t.Parallel()
	const worker = "  - hostname: worker\n    type: nodejs@22\n"
	const main = "services:\n" + worker + "    vault:\n      MAIL_URL: mailpit\n  - hostname: api\n    type: nodejs@22\n"
	without := func(value string, runs []string) (rest, names string, public bool) {
		if slices.Contains(runs, "mailpit") {
			return value, "", false
		}
		return "", "mailpit", false
	}
	for name, tt := range map[string]struct {
		held string
		want []string
	}{
		"as main lists them":         {held: main, want: []string{"MAIL_URL"}},
		"the Draft takes worker out": {held: "services:\n  - hostname: api\n    type: nodejs@22\n"},
		"the Draft adds the service": {held: main + "  - hostname: mailpit\n    type: alpine@3.21\n"},
	} {
		mends, _, err := tierMends(main, tt.held, main, main, without)
		if err != nil {
			t.Fatal(err)
		}
		write := draftWrite{}
		body := write.mend(valueTier{main: main, held: tt.held, mends: mends}, tt.held)
		if got := write.mendedKeys(false); !slices.Equal(got, tt.want) || (body == tt.held) != (len(tt.want) == 0) {
			t.Errorf("%s: corrects %q in\n%s\nwant %q", name, got, body, tt.want)
		}
		again := draftWrite{}
		again.mend(valueTier{main: main, held: body, mends: mends}, body)
		if corrects, wrote := again.mendedKeys(false), again.mendedKeys(true); !slices.Equal(corrects, tt.want) || len(wrote) > 0 {
			t.Errorf("%s: the next hand-over corrects %q and writes %q, want %q and nothing", name, corrects, wrote, tt.want)
		}
	}
}

// witness: internal/ops/bundle/group_mend.go | return len(taken) > 0 && !slices.ContainsFunc(taken, → return len(taken) > 0 || !slices.ContainsFunc(taken,
// witness: internal/tools/draft_values.go | if back, err := m.Undone(body, t.main); err == nil { → if back, err := m.Undone(body, t.main); err == nil && false {
// witness: internal/tools/draft_values.go | if t.theirs[branchEntry{m.Host, m.Key}] || !placed → if !placed
// witness: internal/tools/draft_values.go | !stands && as(fork, main, m) && !as( → !stands && !as(
// witness: internal/tools/draft_values.go | return !as(fork, main, m) || → return !as(main, main, m) ||
// witness: internal/tools/draft_values.go | || !as(under, main, m) }) → || !as(main, main, m) })
func TestDraftValues_DVMendUndone_AValueRightAgainIsMainsAgain(t *testing.T) {
	t.Parallel()
	const api = "services:\n  - hostname: api\n    type: nodejs@22\n"
	const mailpit = "  - hostname: mailpit\n    type: alpine@3.21\n"
	const main = "project:\n  vault:\n    SMTP_HOST: mailpit\n" + api
	const mended = "project:\n  vault:\n    SMTP_HOST: {value: \"\", sensitive: true}\n" + api
	const without = "project:\n  vault:\n    OTHER: \"1\"\n" + api
	const list = "project:\n  vault:\n    HOSTS: mailpit:1025,api:80\n" + api + mailpit
	const cut = "project:\n  vault:\n    HOSTS: api:80\n" + api
	leavesOut := func(value string, runs []string) (rest, names string, public bool) {
		if value != "mailpit" || slices.Contains(runs, "mailpit") {
			return value, "", false
		}
		return "", "mailpit", false
	}
	runsIt := func(value string, _ []string) (rest, names string, public bool) { return value, "", false }
	for name, tt := range map[string]struct {
		main, held, fork string
		under            string
		without          func(string, []string) (string, string, bool)
		theirs, corrects bool
		want             string
	}{
		"still wrong":                        {main: main, held: mended, fork: main, without: leavesOut, corrects: true, want: mended},
		"the Draft adds the service":         {main: main, held: mended + mailpit, fork: main, without: leavesOut, want: main + mailpit},
		"main has the service":               {main: main + mailpit, held: mended, fork: main, without: leavesOut, want: main},
		"a person emptied it":                {main: main + mailpit, held: mended, fork: main, without: leavesOut, theirs: true, want: mended},
		"a list that lost an address":        {main: list, held: cut, fork: list, without: runsIt, want: strings.TrimSuffix(list, mailpit)},
		"this Mate dropped a list's service": {main: strings.TrimSuffix(list, mailpit), held: cut, fork: strings.TrimSuffix(list, mailpit), without: runsIt, want: cut},
		"the branch holds another value":     {main: list, held: strings.Replace(cut, "api:80", "api:81", 1), fork: list, without: runsIt, want: strings.Replace(cut, "api:80", "api:81", 1)},
		"this Mate dropped the service":      {main: main, held: mended, fork: main, without: runsIt, want: mended},
		"main holds a right one since":       {main: main + mailpit, held: without, fork: without, without: leavesOut, want: without},
		"the Draft under it corrects it":     {main: main, held: main, fork: main, under: mended, without: leavesOut, want: main},
		"main holds a wrong one since":       {main: api + "    vault:\n      SMTP_HOST: mailpit\n", held: api, fork: api, without: leavesOut, want: api},
	} {
		mends, undone, err := tierMends(tt.main, tt.held, tt.fork, cmp.Or(tt.under, tt.main), tt.without)
		if err != nil {
			t.Fatal(err)
		}
		write := draftWrite{}
		tier := valueTier{main: tt.main, held: tt.held, mends: mends, undone: undone, theirs: map[branchEntry]bool{{key: "SMTP_HOST"}: tt.theirs}}
		if body := write.mend(tier, tt.held); body != tt.want || (len(write.returned) > 0) != (tt.want != tt.held) {
			t.Errorf("%s: the tier reads\n%s\nand %q is said returned, want\n%s", name, body, write.returned, tt.want)
		}
		if corrects := write.mendedKeys(false); (len(corrects) > 0) != tt.corrects {
			t.Errorf("%s: the Draft says it corrects %q", name, corrects)
		}
	}
}
