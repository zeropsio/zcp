// Tests for: tools/draft_values.go, tools/hq_recipe_managed.go: a Draft takes a
// service's own proposal out of the tiers it carries the service in, and out of
// no other (recipe_parts_SENTENCES.md).
package tools

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
)

// proposedCacheLab is a lab whose Mate has its cache proposed by itself to
// every tier, on the branch it names.
func proposedCacheLab(t *testing.T, client platform.Client) (*hqLab, string) {
	t.Helper()
	lab, _ := newPartsLab(t)
	proposed, text := lab.proposeService(client, "cache")
	if proposed == nil {
		t.Fatal(text)
	}
	return lab, strings.TrimPrefix(proposed.Branch, "refs/heads/")
}

// draftOnBranch is an open Draft of files on branch.
func (l *hqLab) draftOnBranch(branch string, files map[string]string) int {
	l.t.Helper()
	l.pushBranch(branch, files)
	opened, text, isError := l.openChangeFrom(branch, "Work on "+branch)
	if isError {
		l.t.Fatal(text)
	}
	return opened.PullRequest
}

// cacheByHand is a person's commit per step on branch of the recipe repository,
// cut from main: each step the tiers that list the cache after it.
func (l *hqLab) cacheByHand(branch string, steps ...[]string) {
	l.t.Helper()
	ctx, clone := l.t.Context(), filepath.Join(l.t.TempDir(), "group")
	l.hq.git(ctx, "", "clone", "-q", "-b", "main", l.hq.repoDir(labApp, hq.RecipeRepo), clone)
	l.hq.git(ctx, clone, "checkout", "-q", "-b", branch)
	main, wrote := l.hq.recipeFiles("main"), map[string]string{}
	for _, tiers := range steps {
		for tier, path := range hq.RecipeTierPaths {
			body := main[path]
			if slices.Contains(tiers, tier) {
				body = strings.Replace(body, "\nservices:\n", "\nservices:\n  - hostname: cache\n    type: valkey@7.2\n    mode: NON_HA\n    priority: 10\n", 1)
			}
			file := filepath.Join(clone, path)
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				l.t.Fatal(err)
			}
			// A rewrite of the same bytes is one the lab's listing sees only
			// when the clock ticked since, so its key would differ by run. It
			// asks what an earlier step wrote, never the disk: a replay's clone
			// has no files.
			if wrote[file] == body {
				continue
			}
			wrote[file] = body
			if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
				l.t.Fatal(err)
			}
		}
		l.hq.git(ctx, clone, "-c", "user.name=Person", "-c", "user.email=person@example.invalid", "commit", "-qam", "The cache by hand")
	}
	l.hq.git(ctx, clone, "push", "-q", "origin", branch)
}

// joinRecipe has the recipe repository join the open Draft on branch, as an
// edit of the recipe on it does.
func (l *hqLab) joinRecipe(branch string) {
	l.t.Helper()
	hqc, ok := openHQ(l.hq.client(), l.rt)
	if !ok {
		l.t.Fatal("no HQ")
	}
	if _, err := hqc.OpenChange(l.t.Context(), hq.RecipeRepo, "Work on "+branch, branch); err != nil {
		l.t.Fatal(err)
	}
}

// cacheAdded is the tiers branch of the recipe repository adds the cache to.
func (l *hqLab) cacheAdded(branch string) string {
	l.t.Helper()
	var added []string
	on, main := l.hq.recipeFiles(branch), l.hq.recipeFiles("main")
	for _, path := range slices.Sorted(maps.Values(hq.RecipeTierPaths)) {
		if bundle.TierListsService(on[path], "cache") && !bundle.TierListsService(main[path], "cache") {
			added = append(added, tierTitle(path))
		}
	}
	return strings.Join(added, ", ")
}

const agentTier, stageTier, productionTier = hq.RecipeTierMate, hq.RecipeTierStage, hq.RecipeTierProduction

func tierNames(tiers ...string) string {
	names := make([]string, 0, len(tiers))
	for _, tier := range tiers {
		names = append(names, tierTitle(hq.RecipeTierPaths[tier]))
	}
	return strings.Join(names, ", ")
}

// mailClient is a Mate whose mail catcher, in no tier but the AI Agent one,
// reads its cache by a variable of its own.
func mailClient() platform.Client {
	return recipeReconcileClient(labCache(),
		publicBuildRuntime("svc-mailpit", "mailpit", "alpine@3.21", "https://github.com/zerops-recipe-apps/mailpit-app"),
	).WithProjectEnv([]platform.ProjectEnvVar{{Key: "SMTP_HOST", Content: "mailpit", Type: platform.ProjectEnvUser}}).
		WithServiceEnv("svc-mailpit", []platform.ServiceEnvVar{{Key: "MAIL_INDEX", Content: "redis://cache:6379", Type: platform.ServiceEnvUser}})
}

// cacheFlowProduction is a Production tier on one line, which zcp's edit
// cannot write a service into.
const cacheFlowProduction = "project:\n  name: acme\nservices: [{hostname: db, type: postgresql@18, priority: 10}, {hostname: app, type: nodejs@22, priority: 1}]\n"

var labMailCode = map[string]string{"mail.js": "send(process.env.SMTP_HOST)\n"}

// witness: internal/tools/draft_values.go | if !slices.ContainsFunc(adds, func(host string) bool { return !slices.Contains(onDraft[path], host) }) { → if true {
// witness: internal/tools/draft_values.go | return bundle.TierListsService(forked, host) || bundle.TierListsService(main, host) → return bundle.TierListsService(main, host)
// witness: internal/tools/draft_values.go | body = wrote → _ = wrote
// witness: internal/tools/draft_values.go | if !joined { → if err != nil && change != nil {
func TestDraftValues_DVProposalTier_ADraftTakesTheProposalOutOfItsOwnTiersAlone(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)

	t.Run("one tier, handed over again, then closed", func(t *testing.T) {
		t.Parallel()
		client := mailClient()
		lab, proposal := proposedCacheLab(t, client)
		production := hq.RecipeTierPaths[productionTier]
		lab.hq.landOnMain(hq.RecipeRepo, map[string]string{production: "# reviewed by the group\n" + lab.hq.recipeFiles("main")[production]})
		lab.draftOnBranch("words", labMailCode)

		answer := lab.handOverWith(client).Message

		if got, want := lab.cacheAdded(proposal), tierNames(stageTier, productionTier); got != want {
			t.Fatalf("the proposal adds the cache to %q, want %q (said %q)", got, want, answer)
		}
		if body := lab.hq.recipeFiles(proposal)[production]; !strings.Contains(body, "# reviewed by the group\n") {
			t.Errorf("the proposal takes out what main gained:\n%s", body)
		}
		if want := "no longer adds it to " + tierNames(agentTier) + ", where the Draft brings it, and still adds it to " + tierNames(stageTier, productionTier); !strings.Contains(answer, want) {
			t.Errorf("answer = %q, want %q", answer, want)
		}
		at := lab.hq.git(t.Context(), lab.hq.repoDir(labApp, hq.RecipeRepo), "rev-parse", "refs/heads/"+proposal)
		if again := lab.handOverWith(client).Message; strings.Contains(again, "by itself") || lab.hq.git(t.Context(), lab.hq.repoDir(labApp, hq.RecipeRepo), "rev-parse", "refs/heads/"+proposal) != at {
			t.Errorf("a hand-over that brings the same wrote the proposal again or said so: %q", again)
		}
		if asked, text := lab.proposeService(client, "cache"); asked == nil || lab.cacheAdded(proposal) != tierNames(stageTier, productionTier) || !strings.Contains(text, "brings it there") {
			t.Errorf("service=cache beside the Draft = %s, want the Draft's tier left to it", text)
		}
		if _, text, isError := lab.closeChange("appdev", "words"); isError {
			t.Fatal(text)
		}
		if _, text := lab.proposeService(client, "cache"); lab.cacheAdded(proposal) != tierNames(agentTier, stageTier, productionTier) {
			t.Errorf("service=cache once the Draft closed = %s, want every tier proposed again", text)
		}
	})

	t.Run("a Draft that reads it no more leaves the rest proposed", func(t *testing.T) {
		t.Parallel()
		client := mailClient()
		lab, proposal := proposedCacheLab(t, client)
		lab.draftOnBranch("words", labMailCode)
		lab.handOverWith(client)
		lab.pushBranch("words", map[string]string{"mail.js": "log('no mail')\n"})
		lab.handOverWith(client)
		if got, want := lab.cacheAdded(proposal), tierNames(stageTier, productionTier); got != want {
			t.Errorf("the proposal adds the cache to %q, want %q", got, want)
		}
		if _, text := lab.proposeService(client, "cache"); lab.cacheAdded(proposal) != tierNames(agentTier, stageTier, productionTier) {
			t.Errorf("service=cache = %s, want every tier proposed again", text)
		}
	})

	t.Run("taken over with no record", func(t *testing.T) {
		t.Parallel()
		client := mailClient()
		lab := newRecipeLab(t)
		lab.hq.seed(hq.RecipeRepo)
		lab.mustPropose(lab.mock)
		lab.hq.mergeChange(hq.RecipeRepo, 1)
		proposed, text := lab.proposeService(client, "cache")
		if proposed == nil {
			t.Fatal(text)
		}
		proposal := strings.TrimPrefix(proposed.Branch, "refs/heads/")
		lab.inheritRecipeChanges()
		lab.draftOnBranch("words", labMailCode)
		answer := lab.handOverWith(client).Message
		if got, want := lab.cacheAdded(proposal), tierNames(stageTier, productionTier); got != want {
			t.Errorf("the proposal adds the cache to %q, want %q (said %q)", got, want, answer)
		}
	})

	t.Run("a person took it out of the Draft's Production", func(t *testing.T) {
		t.Parallel()
		client := recipeReconcileClient(labCache())
		lab, proposal := proposedCacheLab(t, client)
		lab.cacheByHand("words", []string{agentTier, stageTier, productionTier}, []string{agentTier, stageTier})
		lab.draftOnBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("cache_hostname")})
		lab.joinRecipe("words")
		answer := lab.handOverWith(client).Message
		if got, want := lab.cacheAdded("words")+" / "+lab.cacheAdded(proposal), tierNames(agentTier, stageTier)+" / "+tierNames(productionTier); got != want {
			t.Errorf("Draft / proposal add the cache to %q, want %q (said %q)", got, want, answer)
		}
	})

	for _, merged := range []bool{false, true} {
		name := "a second Draft with another tier"
		if merged {
			name = "a second Draft with another tier, the first merged"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := recipeReconcileClient(labCache())
			lab, proposal := proposedCacheLab(t, client)
			lab.cacheByHand("words", []string{stageTier})
			lab.cacheByHand("letters", []string{productionTier})
			first := lab.draftOnBranch("words", map[string]string{"words.js": "one\n"})
			lab.joinRecipe("words")
			answer := lab.handOverWith(client).Message
			if got, want := lab.cacheAdded(proposal), tierNames(agentTier, productionTier); got != want {
				t.Fatalf("after the first Draft the proposal adds the cache to %q, want %q (said %q)", got, want, answer)
			}
			if merged {
				stage := hq.RecipeTierPaths[stageTier]
				lab.hq.mergeChange("appdev", first)
				lab.hq.landOnMain(hq.RecipeRepo, map[string]string{stage: lab.hq.recipeFiles("words")[stage]})
			}
			lab.draftOnBranch("letters", map[string]string{"letters.js": "two\n"})
			lab.joinRecipe("letters")
			answer = lab.handOverOn("letters", client).Message
			if got, want := lab.cacheAdded(proposal), tierNames(agentTier); got != want {
				t.Errorf("after the second Draft the proposal adds the cache to %q, want %q (said %q)", got, want, answer)
			}
		})
	}

	t.Run("a closed Draft's branch under a new one's name", func(t *testing.T) {
		t.Parallel()
		client := recipeReconcileClient(labCache())
		lab, proposal := proposedCacheLab(t, client)
		lab.cacheByHand("words", []string{stageTier})
		lab.draftOnBranch("words", map[string]string{"words.js": "one\n"})
		answer := lab.handOverWith(client).Message
		if got, want := lab.cacheAdded(proposal), tierNames(agentTier, stageTier, productionTier); got != want {
			t.Errorf("the proposal adds the cache to %q, want %q (said %q)", got, want, answer)
		}
		if _, text := lab.proposeService(client, "cache"); lab.cacheAdded(proposal) != tierNames(agentTier, stageTier, productionTier) {
			t.Errorf("service=cache = %s, want every tier proposed", text)
		}
	})

	t.Run("main took it out of Stage since", func(t *testing.T) {
		t.Parallel()
		client := mailClient()
		lab, _ := newPartsLab(t)
		stage := hq.RecipeTierPaths[stageTier]
		without := lab.hq.recipeFiles("main")
		lab.cacheByHand("seed", []string{stageTier})
		lab.hq.landOnMain(hq.RecipeRepo, map[string]string{stage: lab.hq.recipeFiles("seed")[stage]})
		// The first Draft leaves main while Stage runs the cache; so does the proposal.
		lab.draftOnBranch("letters", map[string]string{"letters.js": "two\n"})
		lab.joinRecipe("letters")
		lab.cacheByHand("letters")
		proposed, text := lab.proposeService(client, "cache")
		if proposed == nil {
			t.Fatal(text)
		}
		proposal := strings.TrimPrefix(proposed.Branch, "refs/heads/")
		lab.hq.landOnMain(hq.RecipeRepo, map[string]string{stage: without[stage]})
		lab.draftOnBranch("words", labMailCode)
		answer := lab.handOverWith(client).Message
		if got, want := lab.cacheAdded(proposal), tierNames(productionTier); got != want {
			t.Errorf("the proposal adds the cache to %q, want %q (said %q)", got, want, answer)
		}
		if _, text := lab.proposeService(client, "cache"); lab.cacheAdded(proposal) != tierNames(stageTier, productionTier) {
			t.Errorf("service=cache = %s, want Stage proposed, since no Draft adds it there", text)
		}
	})

	t.Run("a person wrote in the proposal", func(t *testing.T) {
		t.Parallel()
		client := mailClient()
		lab, proposal := proposedCacheLab(t, client)
		lab.commitAs([2]string{"Person", "person@example.invalid"}, proposal, map[string]string{"NOTES.md": "Ask before a merge.\n"})
		before := lab.hq.recipeFiles(proposal)
		lab.draftOnBranch("words", labMailCode)
		if answer := lab.handOverWith(client).Message; !maps.Equal(lab.hq.recipeFiles(proposal), before) || !strings.Contains(answer, "zcp leaves it") {
			t.Errorf("answer = %q, want the proposal left and said", answer)
		}
	})
}

// witness: internal/tools/draft_values.go | if joined { → if !joined {
func TestDraftValues_DVUnread_AHandOverSaysWhereItLookedAndWhatItsBranchAdds(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	brings := " adds `cache` to " + tierNames(stageTier)
	for _, row := range []struct {
		name         string
		hand, joined bool
	}{
		{name: "nothing adds it"},
		{name: "a person's commit adds it to Stage", hand: true, joined: true},
		{name: "a closed Draft's branch adds it", hand: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			client := recipeReconcileClient(labCache()).
				WithProjectEnv([]platform.ProjectEnvVar{{Key: "LOOSE_KEY", Content: "one", Type: platform.ProjectEnvUser}})
			lab, _ := newPartsLab(t)
			if row.hand {
				lab.cacheByHand("words", []string{stageTier})
			}
			lab.draftOnBranch("words", map[string]string{"words.js": "one\n"})
			if row.joined {
				lab.joinRecipe("words")
			}
			answer := lab.handOverWith(client).Message
			for _, want := range []string{
				"Runs here and is read by no zerops.yaml, this Draft's or main's, in the repositories this Draft touches: `cache`.",
				"in the repositories this Draft touches: `LOOSE_KEY`.",
			} {
				if !strings.Contains(answer, want) {
					t.Errorf("answer = %q, want %q", answer, want)
				}
			}
			if strings.Contains(answer, "stays in this Mate") {
				t.Errorf("answer = %q says what it did not read", answer)
			}
			if got := strings.Contains(answer, brings); got != row.joined {
				t.Errorf("answer says the branch adds the cache to Stage: %v, want %v (%q)", got, row.joined, answer)
			}
		})
	}
}

// witness: internal/tools/draft_values.go | return names.mainReadsService(host, mains...) }) → return false && names.mainReadsService(host, mains...) })
func TestDraftValues_DVProposalMain_AServiceMainReadsStaysProposedInEveryTier(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for _, repo := range []string{"appdev", "webdev"} {
		t.Run("main of "+repo+" reads it", func(t *testing.T) {
			t.Parallel()
			client := recipeReconcileClient(labCache())
			lab, proposal := proposedCacheLab(t, client)
			lab.hq.landOnMain(repo, map[string]string{"zerops.yaml": labZeropsYAMLReading("cache_hostname")})
			lab.cacheByHand("words", []string{stageTier})
			lab.draftOnBranch("words", map[string]string{"words.js": "one\n"})
			lab.joinRecipe("words")
			before := lab.hq.recipeFiles(proposal)
			answer := lab.handOverWith(client).Message
			if lab.cacheAdded("words") != tierNames(stageTier) || !maps.Equal(lab.hq.recipeFiles(proposal), before) || strings.Contains(answer, "by itself") {
				t.Errorf("the proposal adds the cache to %q, want it left whole (said %q)", lab.cacheAdded(proposal), answer)
			}
		})
	}
}

// witness: internal/tools/draft_values.go | return split, refused → return split, nil
func TestDraftValues_DVProposalKept_ATierZcpCannotWriteAgainKeepsTheProposalWhole(t *testing.T) {
	t.Parallel()
	client := mailClient()
	lab, proposal := proposedCacheLab(t, client)
	before := lab.hq.recipeFiles(proposal)
	lab.hq.landOnMain(hq.RecipeRepo, map[string]string{hq.RecipeTierPaths[productionTier]: cacheFlowProduction})
	lab.draftOnBranch("words", labMailCode)

	answer := lab.handOverWith(client).Message

	if !maps.Equal(lab.hq.recipeFiles(proposal), before) || !strings.Contains(answer, tierNames(productionTier)+" keeps it and zcp cannot write it there") {
		t.Errorf("answer = %q, want the proposal left whole and why", answer)
	}
}

// Two hand-overs read the proposal at once; the second to write holds what the
// first took out.
//
// witness: internal/tools/hq_recipe.go | if comp.onto != "" && head != comp.onto { → if false {
func TestDraftValues_DVProposalMoved_AWriteFromAnOlderHeadIsRefused(t *testing.T) {
	t.Parallel()
	client := mailClient()
	lab, proposal := proposedCacheLab(t, client)
	comp, _, ok := composeGroupRecipe(t.Context(), client, lab.hq.client(), lab.rt, lab.stateDir, lab.schemas)
	if !ok {
		t.Fatal("nothing composed")
	}
	defer comp.close()
	stale, err := splitProposal(t.Context(), comp, proposal, []string{"cache"}, map[string][]string{hq.RecipeTierPaths[stageTier]: {"cache"}})
	if err != nil {
		t.Fatal(err)
	}
	lab.draftOnBranch("words", labMailCode)
	lab.handOverWith(client)
	comp.onto = stale.head

	_, err = writeRecipeWithdrawal(t.Context(), comp, openRecipeChange(comp.state), stale.kept, "cache", "a Draft brings it")

	if got, want := lab.cacheAdded(proposal), tierNames(stageTier, productionTier); err == nil || got != want {
		t.Errorf("the proposal adds the cache to %q (%v), want %q and the write refused", got, err, want)
	}
}

// witness: internal/tools/hq_recipe_managed.go | if c.State != hq.ChangeOpen || c.Recipe() { → if true || c.Recipe() {
func TestGroupRecipeService_DVProposalAsked_ATierADraftCarriesIsNotProposedBesideIt(t *testing.T) {
	t.Parallel()
	client := mailClient()
	lab, _ := newPartsLab(t)
	lab.draftOnBranch("words", labMailCode)
	lab.handOverWith(client)

	asked, text := lab.proposeService(client, "cache")

	if asked == nil {
		t.Fatal(text)
	}
	if got, want := lab.cacheAdded(strings.TrimPrefix(asked.Branch, "refs/heads/")), tierNames(stageTier, productionTier); got != want {
		t.Errorf("service=cache adds it to %q, want %q: %s", got, want, text)
	}
}

// witness: internal/tools/hq_recipe_managed.go | carriedBy, host, refusedServiceTiers(planned)), → carriedBy, host, ""),
func TestGroupRecipeService_DVProposalAllCarried_TheRefusalNamesTheTierLeftToAPerson(t *testing.T) {
	t.Parallel()
	client := recipeReconcileClient(labCache())
	lab, _ := newPartsLab(t)
	lab.hq.landOnMain(hq.RecipeRepo, map[string]string{hq.RecipeTierPaths[productionTier]: cacheFlowProduction})
	lab.cacheByHand("words", []string{agentTier, stageTier})
	lab.draftOnBranch("words", map[string]string{"words.js": "one\n"})
	lab.joinRecipe("words")

	asked, text := lab.proposeService(client, "cache")

	if asked != nil || !strings.Contains(text, "travels with that Draft") || !strings.Contains(text, tierNames(productionTier)+" (") {
		t.Errorf("service=cache = %s, want it refused and Production named", text)
	}
}
