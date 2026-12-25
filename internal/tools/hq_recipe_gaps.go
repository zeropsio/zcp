package tools

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
)

// What the app's code reads and an environment does not run (recipe.Gap) is
// named where it bites and blocks no work beside it: in a plan's answer, at a
// Draft's hand-over, and where production is asked for. The recipe's own pass
// still refuses it, so no environment is proposed that starts such an app
// (docs/spec-workflows.md §8 PS-3a).

// recipeGapWords says gaps, less those whose service the environment's tier
// carries as it stands (standing, by the tier's file): a person may have put
// it there. "" for none.
func recipeGapWords(gaps []recipe.Gap, standing map[string]string) string {
	var reads []string
	renamed, mail := false, false
	for _, gap := range gaps {
		if bundle.TierListsService(standing[gap.Path], gap.Service) {
			continue
		}
		reads = append(reads, fmt.Sprintf("in %s, %s", gap.Title, gap.Read))
		renamed, mail = renamed || gap.Renamed, mail || gap.TestMail
	}
	if len(reads) == 0 {
		return ""
	}
	return "The app's code reads a service some of its environments do not run, which blocks nothing here and has to be settled before that code goes live there: " + strings.Join(reads, "; ") + ". " + bundle.GapWay(renamed, mail) + ". Tell the person so in a plain sentence."
}

// openGaps are gaps less the reads of a part that comes in by itself once its
// setup is on main (recipeWaitingLine): such a read is right as it is.
func openGaps(gaps []recipe.Gap, waiting []recipeWaitingPart) []recipe.Gap {
	return slices.DeleteFunc(gaps, func(gap recipe.Gap) bool {
		return slices.ContainsFunc(waiting, func(p recipeWaitingPart) bool {
			return p.Host == gap.Service || bundle.GroupPromotedHostname(p.Host) == gap.Service
		})
	})
}

// lacks says which service of a part's added hosts the tier at path does not
// run as body holds it, "" for none: such a part stays out of that tier.
func (t recipeTiers) lacks(path, body string, added []string) string {
	for _, gap := range t.gaps {
		if gap.Path == path && slices.Contains(added, gap.Runtime) && !bundle.TierListsService(body, gap.Service) {
			return fmt.Sprintf("%s reads %q, which it does not run", gap.Runtime, gap.Service)
		}
	}
	return ""
}

// zeropsFiles is read, the Draft's zerops.yaml by repository, or what its
// branch holds where nothing asked for them: only a project running a tool of
// its own, or code with a gap already, can have one.
func (d *draftValues) zeropsFiles(ctx context.Context, comp groupRecipeComposition, read map[string]string) map[string]string {
	if len(read) > 0 || len(comp.gaps)+len(comp.inputs.Utilities) == 0 {
		return read
	}
	files, setups := map[string]string{}, d.setups(comp.hqc, comp.appID)
	for repo := range d.heads {
		if repo == hq.RecipeRepo {
			continue
		}
		// One that does not read leaves main's, which every pass judges.
		if setup, err := setups(ctx, repo); err == nil {
			files[repo] = setup.ZeropsYAML
		}
	}
	return files
}

// gapsOf are c's gaps with files, the Draft's zerops.yaml by repository, in
// place of main's: a read the Draft adds is named at its own hand-over, one it
// takes out no more.
func (c groupRecipeComposition) gapsOf(files map[string]string) []recipe.Gap {
	inputs := c.inputs
	inputs.Runtimes = slices.Clone(inputs.Runtimes)
	for i, r := range inputs.Runtimes {
		if _, repo, ok := hq.RepoOf(r.RepoURL, c.hqc.Address(), c.appID); ok {
			inputs.Runtimes[i].ZeropsYAMLBody = cmp.Or(files[repo], r.ZeropsYAMLBody)
		}
	}
	layout, _, err := bundle.BuildGroupRecipe(inputs)
	if err != nil {
		return c.gaps
	}
	return openGaps(layout.Gaps, c.waiting)
}

// recipeGapSteps are those of the last recipe pass's required steps that name
// such a read (recipeClosureStep, recipeHeldBackSteps).
func recipeGapSteps(stateDir string) []string {
	return slices.DeleteFunc(readRecipeRecord(stateDir).Required, func(step string) bool {
		return !strings.HasPrefix(step, recipeHeldBackStep) && !strings.Contains(step, bundle.ClosureRefusal)
	})
}

// withRecipeGaps is what a release's ask answers with those reads said: in
// note, and in the refusal err of an application with no production yet, where
// putting it live is what comes next.
func withRecipeGaps(stateDir string, noProduction bool, err error) (note string, _ error) {
	steps := recipeGapSteps(stateDir)
	if len(steps) == 0 {
		return "", err
	}
	note = " Before it goes live, tell the person what would not work in Production, and settle it first: " + strings.Join(steps, " ")
	if said, ok := err.(*platform.PlatformError); ok && noProduction { //nolint:errorlint // the refusal itself, never one it wraps
		kept := *said
		kept.Suggestion += note
		return "", &kept
	}
	return note, err
}
