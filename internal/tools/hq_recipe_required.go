package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/recipe"
)

// A Mate's group recipe is what a second Mate (Add Mate), the group's stage
// and its production are built from: a project with no recipe on its
// recipe repository's main breaks every one of them (a Mate,
// 2026-10-27, whose group repository stayed empty). So a pass that cannot
// propose a tier main lacks — a part whose stage setup nothing records and
// no zerops.yaml tells — makes it a required step: on the bootstrap
// response, beside a develop start's result, and at the head of status
// (StateEnvelope.Required), each naming what is missing and the call that
// fixes it. Every recipe pass — a zcp start, a bootstrap close, an adopt, a
// develop start, the agent's group-recipe — tries again, and the step is
// gone on the pass that proposes the tiers or finds main carrying them.
//
// So is a recipe the composer refuses because a tier reads a service it does
// not carry (bundle.TierClosureError, spec-workflows.md §8 PS-3a): nothing is
// proposed then, not even a tier main lacks, so the group's recipe goes stale
// while the refusal stands. Its step is the refusal in the composer's words
// (recipeClosureStep), recorded with the rest, and gone on the next pass that
// composes or that the composer refuses for anything else. Each step is the
// verdict of the last pass that decided one, never a mark of its own: a pass
// that finds no pair left to compose from decides that nothing is required,
// so a step no pass can check again never stays.

// recipeRequiredFile records the steps the last recipe pass found required,
// beside the per-pair records under the HQ state directory: a name with a
// dash, which no hostname has. Status reads it — it calls HQ for nothing.
const recipeRequiredFile = "group-recipe.json"

// recipeRequiredRecord is what recipeRequiredFile holds: the required steps
// and what the pass left of the Mate's new parts.
type recipeRequiredRecord struct {
	Required []string        `json:"required,omitempty"`
	NewParts *recipeNewParts `json:"newParts,omitempty"`
}

// recipeRequiredStep is the required step for the tiers main lacks (tiers,
// by directory) that blockers withhold: what is missing per part, and the
// way out — the stage's setup named by set-default-setup (chosen from the
// setups its zerops.yaml declares when it declares several), or, with no
// zerops.yaml read, the code with its zerops.yaml where zcp reads it (the
// dev checkout, or main of its repository in HQ for a part whose dev half
// is a pool, which holds no checkout) or a deploy of the stage, which
// records its setup. pooled names the dev halves that are pools.
func recipeRequiredStep(blockers []bundle.GroupRecipeBlocker, pooled map[string]bool, tiers []string) string {
	ways := make([]string, 0, len(blockers))
	for _, b := range blockers {
		target := firstNonEmptySetup(b.Stage, b.Runtime)
		choice := "<the setup " + target + " builds>"
		if len(b.Declared) > 0 {
			choice = "<one of " + strings.Join(b.Declared, ", ") + ">"
		}
		name := fmt.Sprintf(`zerops_workflow action="set-default-setup" targetService=%q setup=%q stageSetup=%q`, target, b.DevSetup, choice)
		way := fmt.Sprintf("part %q of %q: %s — name the setup its stage builds: %s", target, b.Runtime, b.Why, name)
		if len(b.Declared) == 0 {
			where := "in the dev checkout"
			if pooled[b.Runtime] {
				where = "on main of its repository in HQ"
			}
			way += fmt.Sprintf(", or put the code with its zerops.yaml %s (zcp reads it there) or deploy the stage once (zerops_deploy targetService=%q records its setup)", where, target)
		}
		ways = append(ways, way)
	}
	return fmt.Sprintf("the group recipe — the tiers a second Mate and the group's stage and production are built from — cannot be proposed: main of the recipe repository lacks %s, and %s. %s",
		strings.Join(tiers, ", "), strings.Join(ways, "; "), recipeRequiredAgain)
}

// recipeClosureStep is the required step for a recipe the composer refused
// because a tier reads a service it does not carry: the refusal as the
// composer words it — per tier the runtime, the setup, the variable and the
// service, and the way out, carrying the service in that tier or the setup
// reading it no more — and the call that tries again.
func recipeClosureStep(refusal *bundle.TierClosureError) string {
	return refusal.Error() + ". " + recipeRequiredAgain
}

// recipeLeftOutSteps are the required steps for this Mate's services the
// tiers leave out by zcp's own rule (recipe.Tier.LeftOut) — a part, or a
// utility whose setup main does not declare yet — one per service in
// hostname order: the tiers that leave it out and why, in the composer's
// words. An environment made from those tiers would come up without it, so
// it is never only a warning the agent may not read. None when every tier
// carries every service, the person said one serves only this Mate, or the
// service stays out for good (a helper built from another repository, which
// the pass says once as a warning: no step of the Mate's brings it back).
func recipeLeftOutSteps(layout recipe.Layout) []string {
	tiers, why := map[string][]string{}, map[string]string{}
	for _, tier := range layout.Tiers {
		for host, reason := range tier.LeftOut {
			tiers[host] = append(tiers[host], tier.Title)
			why[host] = reason
		}
	}
	steps := make([]string, 0, len(tiers))
	for _, host := range slices.Sorted(maps.Keys(tiers)) {
		steps = append(steps, fmt.Sprintf("the group recipe leaves this Mate's %q out of %s, so an environment made from them comes up without it: %s. %s",
			host, strings.Join(tiers[host], " and "), why[host], recipeRequiredAgain))
	}
	return steps
}

// recipeToSetSteps are the required steps for the values each tier leaves
// for a person to set (recipe.Tier.ToSet, bundle.UnsetStep): an environment
// made from it cannot work until they are. A value its environment already
// holds is no step — the person set it (held: a tier's environment's keys by
// hostname, nil where nothing was read, which keeps every value).
func recipeToSetSteps(layout recipe.Layout, mate string, held func(recipe.Tier) map[string][]string) []string {
	var steps []string
	for _, tier := range layout.Tiers {
		if step := bundle.UnsetStep(tier, mate, held(tier)); step != "" {
			steps = append(steps, step)
		}
	}
	return steps
}

// recipeToSetOnMain is layout with the values its tiers leave for a person to
// set, less those that are not main's yet: a Draft's reach Stage and
// Production with its merge, and are asked for then (docs/spec-mate.md §2.8b,
// B-11). Main's tier writes a project's empty; a service's own it never
// lists, so it is the open Draft's that brings a line naming it. A tier
// main lacks keeps all of its own: it comes with them.
func recipeToSetOnMain(ctx context.Context, comp groupRecipeComposition, layout recipe.Layout) (recipe.Layout, error) {
	mains := map[string]string{}
	var own []string
	for _, tier := range layout.Tiers {
		if len(tier.ToSet) == 0 || !slices.Contains(comp.paths, tier.ImportPath()) {
			continue
		}
		body, found, err := comp.scratch.File(ctx, comp.main, tier.ImportPath())
		if err != nil {
			return layout, err
		}
		if !found {
			continue
		}
		mains[tier.ImportPath()] = body
		for _, u := range tier.ToSet {
			if u.Host != "" && !slices.Contains(own, u.Key) {
				own = append(own, u.Key)
			}
		}
	}
	names, err := namesInCode(ctx, comp, own)
	if err != nil {
		return layout, err
	}
	layout.Tiers = slices.Clone(layout.Tiers)
	for i, tier := range layout.Tiers {
		body, onMain := mains[tier.ImportPath()]
		if !onMain {
			continue
		}
		layout.Tiers[i].ToSet = slices.DeleteFunc(slices.Clone(tier.ToSet), func(u recipe.Unset) bool {
			if u.Host == "" {
				return !bundle.TierHoldsValue(body, "", u.Key)
			}
			return !bundle.TierListsService(body, u.Host) || names.brings(u.Key)
		})
	}
	return layout, nil
}

// recipeEnvironmentKeys reads the variable keys each environment made from a
// tier holds — Stage's stages, Small Production's production, side by side —
// through HQ's observation; nil for a tier that made no environment and for a
// read that fails, so no value a person may still have to set goes unasked.
func recipeEnvironmentKeys(ctx context.Context, app observedApp) func(recipe.Tier) map[string][]string {
	envs, err := app.Environments(ctx)
	if err != nil || envs.Truncated {
		return func(recipe.Tier) map[string][]string { return nil }
	}
	keysOf := func(kind string) map[string][]string {
		var made []string
		for _, env := range envs.List {
			if env.Kind == kind {
				made = append(made, env.ProjectID)
			}
		}
		var every map[string][]string
		for i, projectID := range made {
			keys, err := app.KeysByName(ctx, projectID)
			if err != nil {
				return nil
			}
			if i == 0 {
				every = keys
			}
			every = heldByBoth(every, keys)
		}
		return every
	}
	var stage, production map[string][]string
	var reads sync.WaitGroup
	reads.Go(func() { stage = keysOf(ops.AppEnvironmentStage) })
	reads.Go(func() { production = keysOf(ops.AppEnvironmentProduction) })
	reads.Wait()
	return func(tier recipe.Tier) map[string][]string {
		switch tier.ImportPath() {
		case hq.RecipeTierPaths[hq.RecipeTierStage]:
			return stage
		case hq.RecipeTierPaths[hq.RecipeTierProduction]:
			return production
		}
		return nil
	}
}

// heldByBoth is the keys two environments hold in the same place, matched case
// aside as the platform compares keys.
func heldByBoth(a, b map[string][]string) map[string][]string {
	both := make(map[string][]string, len(a))
	for place, keys := range a {
		both[place] = slices.DeleteFunc(slices.Clone(keys), func(key string) bool {
			return !slices.ContainsFunc(b[place], func(other string) bool { return strings.EqualFold(key, other) })
		})
	}
	return both
}

// recipeHeldBackSteps are the required steps for the tiers the composer
// does not propose (recipe.Layout.HeldBack), one per tier: main keeps its
// own of it, so the environments made from it miss what this Mate's project
// gained, and the composer's words say which read holds it and the way out.
func recipeHeldBackSteps(layout recipe.Layout) []string {
	steps := make([]string, 0, len(layout.HeldBack))
	for _, held := range layout.HeldBack {
		steps = append(steps, fmt.Sprintf("the group recipe does not propose %s: %s. %s", held.Title, held.Why, recipeRequiredAgain))
	}
	return steps
}

// recipeRequiredAgain ends each required step of the group recipe: the call
// that tries again once the step is done.
const recipeRequiredAgain = `Then call zerops_workflow action="group-recipe", or let the next develop start try again.`

// readRecipeRecord is what the last recipe pass recorded; empty when it
// recorded nothing or the record cannot be read.
func readRecipeRecord(stateDir string) recipeRequiredRecord {
	data, err := os.ReadFile(filepath.Join(stateDir, hqStateDir, recipeRequiredFile))
	if err != nil {
		return recipeRequiredRecord{}
	}
	var record recipeRequiredRecord
	if json.Unmarshal(data, &record) != nil {
		return recipeRequiredRecord{}
	}
	return record
}

// recipeStatusSteps are the steps status shows of the last recipe pass's
// record: the required ones, then the new parts' (recipeNewPartsSteps), then
// where the Mate's recipe changes stand (recipeJudgedSteps), state the Mate's
// state as status heard it, nil when it was not.
func recipeStatusSteps(stateDir string, state *hq.MateState) []string {
	record := readRecipeRecord(stateDir)
	return slices.Concat(record.Required, recipeNewPartsSteps(record.NewParts, state), recipeJudgedSteps(stateDir, state))
}

// writeRecipeRecord records the pass's verdict, and removes the record when
// it holds nothing. Best-effort: a record that cannot be written costs
// status the step until the next pass, never the pass.
func writeRecipeRecord(stateDir string, record recipeRequiredRecord) {
	path := filepath.Join(stateDir, hqStateDir, recipeRequiredFile)
	if len(record.Required) == 0 && record.NewParts == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "zcp: group recipe record: %v\n", err)
		}
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: group recipe record: %v\n", err)
		return
	}
	data, err := json.Marshal(record)
	if err != nil {
		return
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: group recipe record: %v\n", err)
	}
}

// recipeTiersLacking are the tier directories main (holding paths) lacks, of
// those the recipe composes, in tier order.
func recipeTiersLacking(paths []string) []string {
	var lacking []string
	for _, tier := range recipeTierDirs() {
		carried := false
		for _, path := range paths {
			if strings.HasPrefix(path, tier+"/") {
				carried = true
				break
			}
		}
		if !carried {
			lacking = append(lacking, tier)
		}
	}
	return lacking
}

// recipeTierDirs are the recipe's tier directories in tier order, as HQ
// names their files (hq.RecipeTierPaths).
func recipeTierDirs() []string {
	dirs := make([]string, 0, len(hq.RecipeTierPaths))
	for _, tier := range []string{hq.RecipeTierMate, hq.RecipeTierStage, hq.RecipeTierProduction} {
		dir, _, _ := strings.Cut(hq.RecipeTierPaths[tier], "/")
		dirs = append(dirs, dir)
	}
	return dirs
}
