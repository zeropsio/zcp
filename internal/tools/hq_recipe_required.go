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
	"time"

	"github.com/zeropsio/zcp/internal/held"
	"github.com/zeropsio/zcp/internal/hq"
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
	AppID    string          `json:"appId"`
	Required []string        `json:"required,omitempty"`
	NewParts *recipeNewParts `json:"newParts,omitempty"`
	// Waiting are the parts left out until their setup is on main.
	Waiting []recipeWaitingPart `json:"waiting,omitempty"`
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
// A read of a part left out until its setup is on main waits with it
// (recipeWaitingReads).
func recipeClosureStep(refusal *bundle.TierClosureError, waiting []recipeWaitingPart) string {
	said := *refusal
	said.Renamed = said.Renamed || readsStageNames(refusal, waiting)
	return said.Error() + "." + recipeWaitingReads(refusal, waiting) + " " + recipeRequiredAgain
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
// made from it cannot work until they are. Whether one still waits on a person
// there is HQ's answer (environments, answered on toSetNames); unread names
// those where it is not known, which nobody is asked for.
func recipeToSetSteps(layout recipe.Layout, mate string, environments []appEnvironment) (steps, unread []string) {
	for _, tier := range layout.Tiers {
		var made []held.Answers
		for _, env := range environments {
			if env.tier != tier.ImportPath() || !env.made() {
				continue
			}
			made = append(made, env.answers)
			var keys []string
			for _, u := range tier.ToSet {
				if !u.Given && !env.answers[held.Name{Service: u.Host, Key: u.Key}].Known() && !slices.Contains(keys, u.Key) {
					keys = append(keys, u.Key)
				}
			}
			if len(keys) > 0 {
				unread = append(unread, fmt.Sprintf("%s, so nobody is asked for %s there: whether it holds a value is not known.", held.Unread(env.name), namedKeys(keys)))
			}
		}
		if step := bundle.UnsetStep(tier, mate, made); step != "" {
			steps = append(steps, step)
		}
	}
	return steps, unread
}

// toSetNames are the names recipeToSetSteps needs answered in env.
func toSetNames(layout recipe.Layout, env appEnvironment) []held.Name {
	var names []held.Name
	for _, tier := range layout.Tiers {
		if tier.ImportPath() != env.tier {
			continue
		}
		for _, u := range tier.ToSet {
			names = append(names, held.Name{Service: u.Host, Key: u.Key})
		}
	}
	return names
}

// recipeToSetOnMain is layout with the values its tiers leave for a person to
// set, those main's tier gives marked (recipe.Unset.Given), less those that
// are not main's yet: a Draft's reach Stage and Production with its merge, and
// are asked for then (docs/spec-mate.md §2.8b, B-11). Main's tier writes a
// project's empty; a service's own it never lists, so it is the open Draft's
// that brings a line naming it. A tier main lacks keeps all of its own: it
// comes with them.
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
		set := slices.Clone(tier.ToSet)
		for j, u := range set {
			// An address of a service the tier leaves out (Names) stays the person's.
			set[j].Given = u.Names == "" && bundle.TierGivesValue(body, u.Host, u.Key)
		}
		layout.Tiers[i].ToSet = slices.DeleteFunc(set, func(u recipe.Unset) bool {
			if u.Given {
				return false
			}
			if u.Host == "" {
				return !bundle.TierHoldsValue(body, "", u.Key)
			}
			return !bundle.TierListsService(body, u.Host) || names.at(tier.ImportPath(), u.Host).brings(u.Key)
		})
	}
	return layout, nil
}

// recipeEnvironments are the app's Stages and Production as HQ lists them. A
// list nobody could read whole says of none that it is still to be made.
func recipeEnvironments(ctx context.Context, app observedApp) []appEnvironment {
	envs, err := app.Environments(ctx)
	if err != nil || envs.Truncated {
		environments := namedEnvironments(nil)
		for i := range environments {
			environments[i].unlisted = true
		}
		return environments
	}
	return namedEnvironments(envs.List)
}

// answered are environments with HQ's answer on each of names in each, one
// read per environment, side by side. One that could not be read has none.
func (a observedApp) answered(ctx context.Context, environments []appEnvironment, names func(appEnvironment) []held.Name) []appEnvironment {
	environments = slices.Clone(environments)
	var reads sync.WaitGroup
	for i, env := range environments {
		asked := names(env)
		if env.projectID == "" || len(asked) == 0 {
			continue
		}
		reads.Go(func() {
			environments[i].readAt = time.Now()
			// An error answers nothing, which is not known.
			environments[i].answers, _ = a.ValuesHeld(ctx, env.projectID, asked)
		})
	}
	reads.Wait()
	return environments
}

// recipeHeldBackSteps are the required steps for the tiers the composer
// does not propose (recipe.Layout.HeldBack), one per tier: main keeps its
// own of it, so the environments made from it miss what this Mate's project
// gained, and the composer's words say which read holds it and the way out.
func recipeHeldBackSteps(layout recipe.Layout) []string {
	steps := make([]string, 0, len(layout.HeldBack))
	for _, held := range layout.HeldBack {
		steps = append(steps, fmt.Sprintf(recipeHeldBackStep+"%s: %s. %s", held.Title, held.Why, recipeRequiredAgain))
	}
	return steps
}

// recipeHeldBackStep begins each of them.
const recipeHeldBackStep = "the group recipe does not propose "

// recipeRequiredAgain ends each required step of the group recipe: the call
// that tries again once the step is done.
const recipeRequiredAgain = `Then call zerops_workflow action="group-recipe", or let the next develop start try again.`

// readRecipeRecord is what the last recipe pass recorded; empty when it
// recorded nothing or the record cannot be read.
func readRecipeRecord(stateDir string) recipeRequiredRecord {
	record := storedRecipeRecord(stateDir)
	if record.AppID == "" {
		return recipeRequiredRecord{}
	}
	return record
}

// storedRecipeRecord is the record as it lies in the file, also one an older
// zcp wrote, which names no application: whose verdict it holds is unknown.
func storedRecipeRecord(stateDir string) recipeRequiredRecord {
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

func (record recipeRequiredRecord) forApp(app *string) recipeRequiredRecord {
	if app == nil || record.AppID != *app {
		return recipeRequiredRecord{}
	}
	return record
}

// recipeStatusSteps are the steps status shows of the last recipe pass's
// record: the required ones, then the new parts' (recipeNewPartsSteps), the
// parts left out until their setup is on main (recipeWaitingSteps), then where
// the Mate's recipe changes stand (recipeJudgedSteps), state the Mate's state
// as status heard it, nil when it was not.
func recipeStatusSteps(stateDir string, state *hq.MateState) []string {
	record := readRecipeRecord(stateDir)
	if state != nil {
		if app, err := state.App(); err == nil {
			record = record.forApp(app)
		}
	}
	return slices.Concat(record.Required, recipeNewPartsSteps(record.NewParts, state), recipeWaitingSteps(record.Waiting), recipeJudgedSteps(stateDir, state))
}

// writeRecipeRecord records the pass's verdict, and removes the record when
// it holds nothing. Best-effort: a record that cannot be written costs
// status the step until the next pass, never the pass.
func writeRecipeRecord(stateDir string, record recipeRequiredRecord) {
	path := filepath.Join(stateDir, hqStateDir, recipeRequiredFile)
	if len(record.Required) == 0 && record.NewParts == nil && len(record.Waiting) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "zcp: group recipe record: %v\n", err)
		}
		return
	}
	if record.AppID == "" {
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
