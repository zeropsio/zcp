package tools

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/workflow"
)

// Core lands the Mate's setup change in the recipe repository by itself,
// judging each push to it (reconcileGroupRecipe). What it judged is in the
// Mate's state: Core's refusal to land it (hq.MateChange.Verdict) and HQ's
// next move on it (hq.MateChange.Next), the one answer to who acts. A Mate's
// HQ pass answers it, so the change never waits for a person on something
// zcp can do itself. This is zcp's own composition, which the Mate's recipe
// flow runs by itself; a clash of a person's change in the recipe
// repository waits for their ask instead (draftTierRepairTurn):
//
//   - in conflict with main — a sibling's tier landed first — or refused
//     because main changed a tier it changes too (next: the Mate's
//     merge-main) — the recipe reconcile runs again: the branch takes main in
//     (a commit with main as a second parent, only what main lacks added),
//     and Core lands it, or closes it as empty once main carries every tier;
//   - a refusal HQ names its Mate's to repair (next: the Mate's describe) —
//     the pass names it for the agent, who repairs it on the branch;
//   - held for a setup its repository's main does not declare yet (next:
//     wait-setup) — Core lands it by itself once main does, so zcp pushes
//     nothing and says what it waits for, each service, repository and setup
//     as HQ names them (hq.MateChange.Unbuilt), and that it waits for ever if
//     that setup never reaches main;
//   - one Core still judges (next: wait-core) is worth no words;
//   - a refusal with no next move waits for HQ, which could not read or
//     validate its head: zcp pushes nothing for it, and the pass says so;
//   - any other refusal is a person's to land or close: zcp pushes nothing
//     for it, and the pass names it.

// recipeVerdictChangesEnvironments is Core's refusal of a recipe change whose
// merge would change an environment made from a tier: it waits for a person
// with production rights (recipeHeldForPerson).
const recipeVerdictChangesEnvironments = "recipe_changes_environments"

// recipeVerdictValidationUnavailable is Core's refusal of a recipe change
// whose head's published-schema verdict HQ could not read; Core reads it
// again before it judges (HQ's next move wait-core).
const recipeVerdictValidationUnavailable = "recipe_validation_unavailable"

// recipeVerdictTierChangedOnMain is Core's refusal of a recipe change that
// merges a tier main changed too since; HQ names it the Mate's merge-main,
// and the pass says so in its own words.
const recipeVerdictTierChangedOnMain = "recipe_tier_changed_on_main"

// recipeChangeTurn is a Mate pass's turn for its own open setup change
// (hq.RecipeProposalTitle in hq.RecipeRepo; for zcp's other proposals only
// Core's setup wait) as state names it; one line for what it did or what
// waits for the agent or a person, none for a change in step with main that
// Core refused nothing of. recipeFollows: the recipe reconcile runs right
// after this pass (bootstrap and adopt), so a conflict is left to it.
func recipeChangeTurn(ctx context.Context, client platform.Client, httpClient ops.HTTPDoer, rt runtime.Info, stateDir string, hqc hq.Client, state hq.MateState, recipeFollows bool, schemas *schema.Cache) []string {
	// Unread, the pass names what was not read, and the next one reads again.
	read, err := recipeStateOf(state)
	if err != nil {
		return nil
	}
	open := openRecipeChange(read)
	if !rt.MateEnabled || read.app == nil || open == nil || open.Title == nil {
		return nil
	}
	where := hqc.ChangeURL(*read.app, open.Number)
	if *open.Title != hq.RecipeProposalTitle {
		// A part's, a managed service's or a scale's proposal is composed by
		// its own call and never again here, but Core holds any of zcp's back
		// for a setup main lacks — a Draft's new part first of all — and the
		// agent hears it the same way. A change of the agent's own is its own.
		if open.Next.Waits(hq.NextWaitSetup) && recipeOwnTitle.MatchString(*open.Title) {
			return []string{recipeSetupWaitLine(open, where)}
		}
		return nil
	}
	recipe, _ := open.In(hq.RecipeRepo)
	switch {
	case recipe.Mergeability == hq.MergeConflict || open.Next.Mates(hq.NextMergeMain):
		if recipeFollows {
			return nil
		}
		why := "is in conflict with main — a tier landed there first"
		if recipe.Mergeability != hq.MergeConflict && open.Verdict == recipeVerdictTierChangedOnMain {
			why = "changes a tier main changed too since"
		}
		line := reconcileGroupRecipe(ctx, client, httpClient, rt, stateDir, schemas)
		if line == "" {
			line = "it already holds main"
		}
		return []string{fmt.Sprintf("the setup change #%d (%s) %s, so zcp composed it again from main: %s", open.Number, where, why, line)}
	case open.Next.Mates(hq.NextDescribe):
		return []string{fmt.Sprintf("Core did not land the setup change #%d (%s): %s — HQ asks this Mate to repair it on its branch %q (zerops_workflow action=status names HQ's findings) and push the repair there: HQ judges it on that push and takes no hand-over", open.Number, where, cmp.Or(open.Verdict, "HQ holds no pushed head of it"), open.Branch)}
	case open.Next.Waits(hq.NextWaitSetup):
		return []string{recipeSetupWaitLine(open, where)}
	case open.Verdict == recipeVerdictValidationUnavailable && open.Next.Waits(hq.NextWaitCore):
		// Core reads the head's published-schema verdict again before it judges the change.
		return []string{fmt.Sprintf("HQ has not judged the setup change #%d (%s): %s — it waits for HQ, which names who acts once it reads the change; zcp pushes nothing more for it", open.Number, where, open.Verdict)}
	case open.Verdict == "" || open.Next.Waits(hq.NextWaitCore):
		return nil
	case open.Next == nil:
		// HQ names no move: nobody may merge the change.
		return []string{fmt.Sprintf("Core did not land the setup change #%d (%s): %s — HQ names nobody who may merge it; zcp pushes nothing more for it", open.Number, where, open.Verdict)}
	case open.Verdict == recipeVerdictChangesEnvironments:
		return []string{fmt.Sprintf("Core did not land the setup change #%d (%s): %s — %s; zcp pushes nothing more for it", open.Number, where, open.Verdict, recipeHeldForPerson)}
	}
	return []string{fmt.Sprintf("Core did not land the setup change #%d (%s): %s — it waits for a person, who lands or closes it in HQ; zcp pushes nothing more for it", open.Number, where, open.Verdict)}
}

// recipeSetupWaitLine is what the pass says of the Mate's recipe change
// (open, at where) Core holds back recipe_setup_not_on_main: each service
// its tiers build with a setup main of its repository lacks, as HQ names
// them, the open change whose landing lets it land when HQ names one, and
// its only ways out — the setup reaching that main, or a person closing it.
// Taking the service out of the tier is none: the next pass proposes the
// part again, and the Mate's other recipe proposals wait behind this one.
func recipeSetupWaitLine(open *hq.MateChange, where string) string {
	return fmt.Sprintf("Core has not landed the setup change #%d (%s): %s; zcp pushes nothing more for it, and the Mate's other setup proposals wait behind it. It leaves the wait only when the setup reaches main — the code change carrying it merged, or the setup committed to that repository's main — or when a person closes this change in HQ",
		open.Number, where, workflow.RecipeSetupWait(open.Unbuilt, open.Standing.SetupCarrier()))
}

// Core judges a recipe change only after its push (zeropsio/mate-hq:
// spec/structure.md, Core landing), so the answer of the call that proposed
// it names no outcome (recipeLanding): status does, from the Mate's state.

// recipeJudgedSteps are what status says of the Mate's recipe changes, state
// as status heard it (nil when it did not): its open change in the one
// outcome Core's judgement gives — still judged, waiting for a person,
// waiting for a setup — and, once, each change whose push by zcp Core then
// landed by itself, read off the record of that push (recipePushedRecord),
// which forgets a change once said, waiting for a person, closed or gone.
func recipeJudgedSteps(stateDir string, state *hq.MateState) []string {
	if state == nil {
		return nil
	}
	read, err := recipeStateOf(*state)
	if err != nil || read.app == nil {
		return nil
	}
	var steps []string
	if open := openRecipeChange(read); open != nil {
		if words, ok := recipeJudgedWords(*open); ok {
			steps = append(steps, fmt.Sprintf("this Mate's recipe change #%d%s: %s", open.Number, recipeChangeTitled(*open), words))
		}
	}
	for _, number := range recipeLandingsUnsaid(stateDir, *read.app) {
		i := slices.IndexFunc(read.changes, func(c hq.MateChange) bool { return c.Number == number })
		switch {
		case i >= 0 && read.changes[i].State == hq.ChangeMerged:
			steps = append(steps, fmt.Sprintf("this Mate's recipe change #%d%s landed on main by itself: tell the person so in one line, with what it changes", number, recipeChangeTitled(read.changes[i])))
		case i >= 0 && read.changes[i].State == hq.ChangeOpen && !recipeWaitsForPerson(read.changes[i]):
			continue
		}
		forgetRecipeLanding(stateDir, *read.app, number)
	}
	return steps
}

// recipeJudgedWords is who acts on the Mate's open recipe change c as Core
// last judged it, in one outcome; ok is false where the move is the Mate's
// own or HQ names none, which the Mate's pass words (recipeChangeTurn).
func recipeJudgedWords(c hq.MateChange) (words string, ok bool) {
	switch {
	case c.Next.Waits(hq.NextWaitCore):
		return "HQ is still judging it — tell the person nothing yet of who accepts it or when, and read status again in a few seconds", true
	case c.Next.Waits(hq.NextWaitSetup):
		return "it waits for a setup — " + workflow.RecipeSetupWait(c.Unbuilt, c.Standing.SetupCarrier()) + "; tell the person so", true
	case recipeWaitsForPerson(c) && c.Verdict == recipeVerdictChangesEnvironments:
		return recipeHeldForPerson, true
	case recipeWaitsForPerson(c):
		return fmt.Sprintf("Core did not land it (%s) — it waits for a person, who lands or closes it on the project's page", c.Verdict), true
	}
	return "", false
}

// recipeWaitsForPerson reports whether Core refused to land c by itself
// and HQ names a person, or a group of them, to act on it.
func recipeWaitsForPerson(c hq.MateChange) bool {
	return c.Verdict != "" && c.Next != nil && !c.Next.Who.Mate && (c.Next.Who.Group != "" || len(c.Next.Who.People) > 0)
}

// recipeChangeTitled is c's title as a step names it, "" without one.
func recipeChangeTitled(c hq.MateChange) string {
	if c.Title == nil || *c.Title == "" {
		return ""
	}
	return fmt.Sprintf(" (%q)", *c.Title)
}
