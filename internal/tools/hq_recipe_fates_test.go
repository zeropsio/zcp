// Tests for: tools/hq_recipe_fates.go — what HQ says becomes of the setup's
// services is what this Mate writes, and without its word nothing is written.
package tools

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/workflow"
)

func isSetupAsk(r *http.Request) bool { return r.URL.Path == "/api/mate/recipe/services" }

// KS-SILENT: while HQ does not say what becomes of the setup's services, this
// Mate writes no change of its setup, neither by a pass nor by the call, and
// says why.
// Breaks: an HQ that is away or older lets a Mate guess, and its change takes
// a database out of every new environment.
//
// witness: internal/tools/hq_recipe_own.go | if fates, err = askRecipeFates(ctx, comp, t, ""); err != nil { → if fates, err = askRecipeFates(ctx, comp, t, ""); false {
// witness: internal/tools/hq_recipe_fates.go | case err == nil && answer.Stop != nil: → case false:
func TestGroupRecipe_KSSilent_WithoutHQsWordNothingIsWritten(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	stop := func(why string) func(*hqLab) {
		return func(lab *hqLab) {
			lab.hq.setupAnswer = func(ask hq.SetupAsk) *hq.SetupFates {
				return &hq.SetupFates{Recipe: ask.Recipe, Stop: &hq.SetupStop{Tier: hq.RecipeTierStage, Why: why}}
			}
		}
	}
	for _, tc := range []struct {
		name, says string
		silence    func(*hqLab)
	}{
		{"HQ is away", "HQ does not say what stays", func(lab *hqLab) { lab.hq.answerWith(http.StatusServiceUnavailable, "unavailable", 100, isSetupAsk) }},
		{"HQ is older", "HQ needs its update", func(lab *hqLab) { lab.hq.answerWith(http.StatusNotFound, "not_found", 100, isSetupAsk) }},
		{"main keeps moving", "moved meanwhile", func(lab *hqLab) { lab.hq.refuseWith(http.StatusConflict, "conflict", "recipe_moved", 100, isSetupAsk) }},
		{"a tier HQ cannot read", "HQ cannot read 3 — Stage", stop("unreadable")},
		{"a tier HQ has not read yet", "HQ has not read 3 — Stage", stop("unread")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lab := newRecipeLab(t)
			landFullerRecipe(t, lab)
			lab.landReading("cache")
			tc.silence(lab)
			client := recipeReconcileClient(cacheService)

			outcome := lab.proposeRecipe(client)
			answer, text := lab.proposeService(client, "orders")

			if outcome.Change != 0 || outcome.Committed || !strings.Contains(outcome.Line, tc.says) {
				t.Errorf("the pass = %+v, want nothing written and %q said", outcome, tc.says)
			}
			if answer != nil || !strings.Contains(text, tc.says) {
				t.Errorf("the call = %s, want it refused with %q", text, tc.says)
			}
			if open := lab.hq.openCount(hq.RecipeRepo); open != 0 {
				t.Errorf("%d changes of the setup are open", open)
			}
		})
	}
}

// KS-MOVED: a main that moved while the call was composed is read again and
// the call goes on.
// Breaks: a person asks for a service to go and is refused because a
// colleague's change landed in the same second.
//
// witness: internal/tools/hq_recipe_parts.go | if errors.Is(err, errRecipeMoved) { → if false {
func TestGroupRecipeService_KSMoved_AMovedMainIsReadAgain(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	landFullerRecipe(t, lab)
	lab.hq.refuseWith(http.StatusConflict, "conflict", "recipe_moved", 1, isSetupAsk)

	if answer, text := lab.proposeService(recipeReconcileClient(), "orders"); answer == nil || answer.Change == 0 {
		t.Errorf("service=orders = %s", text)
	}
}

// KS-UNREAD: an open removal stays while HQ does not say whether anything of
// it still goes, and the pass says so.
// Breaks: an HQ that is away for a minute withdraws the change a person was
// asked about.
//
// witness: internal/tools/hq_recipe_waiting.go | err != nil || fates.takesOut() && len(hosts) > 1 { → err == nil && fates.takesOut() && len(hosts) > 1 {
func TestRecipeMoot_KSUnread_ARemovalWaitsForHQsWord(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	landFullerRecipe(t, lab)
	answer, text := lab.proposeService(recipeReconcileClient(), "orders")
	if answer == nil || answer.Change == 0 {
		t.Fatal(text)
	}
	before := lab.hq.recipeFiles(recipeBranch(answer.Change))
	lab.hq.answerWith(http.StatusServiceUnavailable, "unavailable", 100, isSetupAsk)

	outcome := lab.proposeRecipe(recipeReconcileClient())

	if !equalFiles(lab.hq.recipeFiles(recipeBranch(answer.Change)), before) || !strings.Contains(outcome.Line, "left as it is") {
		t.Errorf("the removal without HQ's word = %+v", outcome)
	}
}

// KS-TOLD: HQ is told what this Mate's project runs, under which name Stage
// and Production run it and what serves only this Mate, the dev service a pool
// took over, and the preview it builds with the setup Stage and Production
// build for it, in the words HQ reads.
// Breaks: HQ takes a service of another name, or another part of the same
// repository, for one nobody runs, and the change takes it out.
//
// witness: internal/tools/hq_recipe_fates.go | Named: recipeGroupName(comp, t, host) → Named: ""
// witness: internal/tools/hq_recipe_fates.go | slices.ContainsFunc(hosts, func(h string) bool { return comp.inputs.MateOnly[h] }) → false
// witness: internal/tools/hq_recipe_fates.go | hq.SetupRun{Hostname: dev, ReplacedBy: pool} → hq.SetupRun{Hostname: pool, ReplacedBy: dev}
// witness: internal/tools/hq_recipe_fates.go | if ok && variant.Setup != variant.Builds → if !ok && variant.Setup != variant.Builds
func TestRecipeSetupAsk_KSTold_HQHearsWhatTheProjectRuns(t *testing.T) {
	t.Parallel()
	lab, _ := newPartsLab(t)
	lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": recipePreviewYAML})
	if err := workflow.UpdateServiceMeta(lab.stateDir, "appdev", func(m *workflow.ServiceMeta) error {
		m.SetStageSetup("appstage", "preview")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	comp := composeLabWithYAML(t, lab, lab.mock, recipePreviewYAML)
	comp.inputs.ProjectHostnames = []string{"db", "appdev", "appstage", "lonestage"}
	comp.inputs.MateOnly = map[string]bool{"appstage": true}
	comp.retiredDevs = map[string]string{"olddev": "apppool"}
	tiers, err := readRecipeTiers(t.Context(), comp)
	if err != nil {
		t.Fatal(err)
	}

	ask := recipeSetupAsk(comp, tiers, "orders")

	if ask.Recipe != comp.main || len(ask.Tiers) != 3 || !bundle.TierListsService(ask.Tiers[hq.RecipeTierStage], "shop") {
		t.Errorf("recipe %q, tiers %v", ask.Recipe, ask.Tiers)
	}
	ask.Recipe, ask.Tiers = "sha", map[string]string{"stage": "services: []"}
	got, err := json.Marshal(ask)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"recipe":"sha","tiers":{"stage":"services: []"},"runs":[{"hostname":"db"},{"hostname":"appdev","mateOnly":true},{"hostname":"appstage","named":"shop","mateOnly":true},{"hostname":"lonestage","named":"lone"},{"hostname":"olddev","replacedBy":"apppool"}],"variants":[{"repo":"appdev","setup":"preview","builds":"prod"}],"asked":"orders"}`
	if string(got) != want {
		t.Errorf("the ask = %s\nwant %s", got, want)
	}
}

// KS-SAYS: the change a removal opens, and the call's answer, name every
// service and tier that goes and every one that stays with its why, in a
// person's words; a call that takes nothing out says what to delete first.
// Breaks: a person accepts a removal and cannot tell what it leaves, or is
// refused with no word of what to do.
//
// witness: internal/tools/hq_recipe_parts.go | commit += "\n\nWhat stays, and why:\n" + strings.Join(stays, "\n") → _ = stays
// witness: internal/tools/hq_recipe_fates.go | why = "written from " + fate.From + ", which this Mate's project runs" → _ = fate.From
// witness: internal/tools/hq_recipe_parts.go | if stands := fates.stands(host); !found && stands != "" { → if stands := fates.stands(host); false {
func TestGroupRecipeService_KSSays_WhatGoesAndWhatStaysWithItsWhy(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	landFullerRecipe(t, lab)
	from := func(asked string) func(hq.SetupAsk) *hq.SetupFates {
		return func(ask hq.SetupAsk) *hq.SetupFates {
			lab.hq.setupAnswer = nil
			answer, _ := lab.hq.setupFates(t.Context(), ask)
			for i, fate := range answer.Services {
				if fate.Hostname == asked {
					answer.Services[i] = hq.ServiceFate{Tier: fate.Tier, Hostname: asked, Verdict: hq.FateStays, Why: hq.WhyWrittenFrom, From: "mailerdev"}
				}
			}
			return answer
		}
	}

	lab.hq.setupAnswer = from("mailer")
	answer, text := lab.proposeService(recipeReconcileClient(), "orders")
	if answer == nil || answer.Change == 0 {
		t.Fatal(text)
	}
	message := lab.hq.git(t.Context(), lab.hq.repoDir(labApp, hq.RecipeRepo), "log", "-1", "--format=%B", recipeBranch(answer.Change))
	for where, said := range map[string]string{"the change": message, "the answer": answer.Message} {
		for _, want := range []string{
			"orders", "AI Agent keeps ", "Stage keeps ", "Small Production keeps ", "(this Mate's project has it)",
			"mailer (written from mailerdev, which this Mate's project runs)", "files (nobody asked for it to go)",
		} {
			if !strings.Contains(said, want) {
				t.Errorf("%s does not say %q: %s", where, want, said)
			}
		}
	}

	lab.hq.closeChange(hq.RecipeRepo, answer.Change)
	lab.hq.setupAnswer = from("files")
	if answer, text := lab.proposeService(recipeReconcileClient(), "files"); answer != nil || !strings.Contains(text, "delete mailerdev too first") {
		t.Errorf("service=files = %s", text)
	}
}

// KS-WHOLE: what HQ says goes leaves every tier, one this Mate does not
// compose too, or no tier at all, and then the call names the tier that kept
// it.
// Breaks: a service leaves Stage and stays in Production, and the change says
// it is gone.
//
// witness: internal/tools/hq_recipe_keep.go | body, _, err = comp.scratch.File(ctx, comp.main, tier.path); err != nil → err != nil
func TestRecipeRemoval_KSWhole_EveryTierOrNone(t *testing.T) {
	t.Parallel()
	fates := recipeFates{}
	for _, tier := range recipeTierNames {
		fates = append(fates, hq.ServiceFate{Tier: tier, Hostname: "orders", Verdict: hq.FateGoes})
	}
	lab := newRecipeLab(t)
	main := landFullerRecipe(t, lab)
	comp, outcome, ok := composeGroupRecipe(t.Context(), recipeReconcileClient(), lab.hq.client(), lab.rt, lab.stateDir, lab.schemas)
	if !ok {
		t.Fatalf("compose: %+v", outcome)
	}
	t.Cleanup(comp.close)
	tiers, err := readRecipeTiers(t.Context(), comp)
	if err != nil {
		t.Fatal(err)
	}
	delete(tiers.main, recipeProdTier)

	removal, err := recipeRemoval(t.Context(), comp, tiers, fates)

	if err != nil || len(removal) != 3 {
		t.Fatalf("removal = %+v, %v", removal, err)
	}
	for _, tier := range removal {
		want := slices.DeleteFunc(bundle.TierHostnames(main[tier.path]), func(h string) bool { return h == "orders" })
		if got := bundle.TierHostnames(tier.body); !slices.Equal(got, want) {
			t.Errorf("%s = %v, want %v", tier.path, got, want)
		}
	}
	tiers.main[recipeStageTier] = "services:\n  - {hostname: orders, type: postgresql@18}\n"
	if removal, err := recipeRemoval(t.Context(), comp, tiers, fates); err == nil || len(removal) != 0 || !strings.Contains(err.Error(), "Stage of the app's setup") {
		t.Errorf("a tier no edit can take it out of = %+v, %v", removal, err)
	}
}
