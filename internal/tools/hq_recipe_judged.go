package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
)

// Core lands the Mate's import-files change in the recipe repository by
// itself, judging it once, on its push (reconcileGroupRecipe). What it judged
// is in the Mate's state: how the change merges with main, and Core's refusal
// to land it (hq.MateChange.Verdict). A Mate's HQ pass answers it, so the
// change never waits for a person on something zcp can do itself:
//
//   - in conflict with main — a sibling's tier landed first — or refused
//     recipe_tier_changed_on_main — main changed a tier it changes too — the
//     recipe reconcile runs again: the branch takes main in (a commit with
//     main as a second parent, only what main lacks added), and Core lands
//     it, or closes it as empty once main carries every tier;
//   - refused head_moved — a push arrived while Core judged — the change is
//     pushed once more, its tree unchanged, to be judged again; once per
//     change, so a refusal that persists never loops;
//   - refused recipe_setup_not_on_main — a tier builds a setup its
//     repository's main does not declare yet — Core lands it by itself once
//     main does, so zcp pushes nothing and says what it waits for, each
//     service, repository and setup as HQ names them (hq.MateChange.Unbuilt),
//     and that it waits for ever if that setup never reaches main;
//   - refused for anything else — recipe_changes_environments,
//     files_past_bound, a git failure — it is a person's to land or close:
//     zcp never pushes it again for it, and the pass names it.

// recipeJudgedDir keeps, per change, that zcp pushed it again for a
// head_moved refusal: <stateDir>/hq-recipe-repushed/<appID>-<number>.
const recipeJudgedDir = "hq-recipe-repushed"

// recipeVerdictHeadMoved is Core's refusal of a recipe change whose head a
// push moved while it judged: judged again on the next push.
const recipeVerdictHeadMoved = "head_moved"

// recipeVerdictChangesEnvironments is Core's refusal of a recipe change whose
// merge would change an environment made from a tier: it waits for a person
// with production rights (recipeHeldForPerson).
const recipeVerdictChangesEnvironments = "recipe_changes_environments"

// recipeVerdictTierChangedOnMain is Core's refusal of a recipe change that
// merges a tier main changed too since: its Mate takes main in, as on a
// conflict.
const recipeVerdictTierChangedOnMain = "recipe_tier_changed_on_main"

// recipeVerdictSetupNotOnMain is Core's refusal of a recipe change whose tier
// builds a setup main of its repository does not declare yet: Core judges it
// again when that main moves, and lands it once main declares the setup.
const recipeVerdictSetupNotOnMain = "recipe_setup_not_on_main"

// recipeChangeTurn is a Mate pass's turn for its own open setup change
// (hq.RecipeProposalTitle in hq.RecipeRepo; for zcp's other proposals only
// Core's setup wait) as state names it; one line for
// what it did or what waits for a person, none for a change in step with
// main that Core refused nothing of. recipeFollows: the recipe reconcile runs
// right after this pass (bootstrap and adopt), so a conflict is left to it.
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
	app := *read.app
	where := hqc.ChangeURL(app, open.Number)
	if *open.Title != hq.RecipeProposalTitle {
		// A part's, a managed service's or a scale's proposal is composed by
		// its own call and never again here, but Core holds any of zcp's back
		// for a setup main lacks — a Draft's new part first of all — and the
		// agent hears it the same way. A change of the agent's own is its own.
		if open.Verdict == recipeVerdictSetupNotOnMain && recipeOwnTitle.MatchString(*open.Title) {
			return []string{recipeSetupWaitLine(open, where)}
		}
		return nil
	}
	recipe, _ := open.In(hq.RecipeRepo)
	switch {
	case recipe.Mergeability == hq.MergeConflict || open.Verdict == recipeVerdictTierChangedOnMain:
		if recipeFollows {
			return nil
		}
		why := "is in conflict with main — a tier landed there first"
		if recipe.Mergeability != hq.MergeConflict {
			why = "changes a tier main changed too since"
		}
		line := reconcileGroupRecipe(ctx, client, httpClient, rt, stateDir, schemas)
		if line == "" {
			line = "it already holds main"
		}
		return []string{fmt.Sprintf("the setup change #%d (%s) %s, so zcp composed it again from main: %s", open.Number, where, why, line)}
	case open.Verdict == "":
		return nil
	case open.Verdict == recipeVerdictSetupNotOnMain:
		return []string{recipeSetupWaitLine(open, where)}
	case open.Verdict == recipeVerdictChangesEnvironments:
		return []string{fmt.Sprintf("Core did not land the setup change #%d (%s): %s — %s; zcp pushes nothing more for it", open.Number, where, open.Verdict, recipeHeldForPerson)}
	case open.Verdict != recipeVerdictHeadMoved:
		return []string{fmt.Sprintf("Core did not land the setup change #%d (%s): %s — it waits for a person, who lands or closes it in HQ; zcp pushes nothing more for it", open.Number, where, open.Verdict)}
	case recipeRepushed(stateDir, app, open.Number):
		return []string{fmt.Sprintf("Core still did not land the setup change #%d (%s): %s, after zcp pushed it again — it waits for a person, who lands or closes it in HQ", open.Number, where, open.Verdict)}
	}
	if err := repushRecipeChange(ctx, hqc, app, open); err != nil {
		return []string{fmt.Sprintf("Core did not land the setup change #%d (%s): %s, and pushing it again to be judged again failed (%v) — retrying on the next pass", open.Number, where, open.Verdict, err)}
	}
	markRecipeRepushed(stateDir, app, open.Number)
	return []string{fmt.Sprintf("Core did not land the setup change #%d (%s): %s — a push arrived while it judged — so zcp pushed it once more, unchanged, to be judged again", open.Number, where, open.Verdict)}
}

// recipeSetupWaitLine is what the pass says of the Mate's recipe change
// (open, at where) Core holds back recipe_setup_not_on_main: each service
// its tiers build with a setup main of its repository lacks, as HQ names
// them, the open change whose landing lets it land when HQ names one, and
// its only ways out — the setup reaching that main, or a person closing it.
// Taking the service out of the tier is none: the next pass proposes the
// part again, and the Mate's other recipe proposals wait behind this one.
func recipeSetupWaitLine(open *hq.MateChange, where string) string {
	waits := "a service its tiers build uses a setup main of its repository does not declare yet"
	if len(open.Unbuilt) > 0 {
		builds := make([]string, 0, len(open.Unbuilt))
		for _, b := range open.Unbuilt {
			builds = append(builds, fmt.Sprintf("%q builds setup %q, which main of %q does not declare yet", b.Host, b.Setup, b.Repo))
		}
		waits = strings.Join(builds, "; ")
	}
	carrier := ""
	if side := open.Standing.Change; side != nil && side.Kind == hq.StandingMergeWaits && side.Reason == "setup" && side.With != nil {
		carrier = fmt.Sprintf(": change #%d carries it, and this one lands once #%d is merged", *side.With, *side.With)
	}
	return fmt.Sprintf("Core has not landed the setup change #%d (%s): %s. Core lands it by itself once that setup is on main%s; zcp pushes nothing more for it, and the Mate's other setup proposals wait behind it. It leaves the wait only when the setup reaches main — the code change carrying it merged, or the setup committed to that repository's main — or when a person closes this change in HQ",
		open.Number, where, waits, carrier)
}

// repushRecipeChange pushes change, unchanged, once more onto its branch: a
// commit of its head's tree on its head, which Core judges as a push of its
// own.
func repushRecipeChange(ctx context.Context, hqc hq.Client, appID string, change *hq.MateChange) error {
	scratch, err := hqc.OpenScratch(ctx, appID, hq.RecipeRepo)
	if err != nil {
		return fmt.Errorf("prepare the recipe's scratch repository: %w", err)
	}
	defer scratch.Close()
	branch := change.Branch
	head, found, err := scratch.Fetch(ctx, branch)
	switch {
	case err != nil:
		return fmt.Errorf("read the change's branch: %w", err)
	case !found:
		return fmt.Errorf("the change's branch %q holds nothing", branch)
	}
	tree, err := scratch.Tree(ctx, head)
	if err != nil {
		return fmt.Errorf("read the change's tree: %w", err)
	}
	commit, err := scratch.Commit(ctx, hq.CommitSpec{Tree: tree, Parents: []string{head},
		Message: "recipe: judge the proposal again", Name: ops.DeployGitIdentity.Name, Email: ops.DeployGitIdentity.Email})
	if err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	if err := scratch.Push(ctx, commit, branch); err != nil {
		return fmt.Errorf("push: %w", err)
	}
	return nil
}

// recipeRepushedPath is where zcp keeps that it pushed change number of
// appID's recipe repository again.
func recipeRepushedPath(stateDir, appID string, number int) string {
	return filepath.Join(stateDir, recipeJudgedDir, appID+"-"+strconv.Itoa(number))
}

// recipeRepushed reports whether zcp already pushed change number again.
func recipeRepushed(stateDir, appID string, number int) bool {
	_, err := os.Stat(recipeRepushedPath(stateDir, appID, number))
	return err == nil || !errors.Is(err, fs.ErrNotExist)
}

// markRecipeRepushed keeps, best-effort, that zcp pushed change number again.
func markRecipeRepushed(stateDir, appID string, number int) {
	path := recipeRepushedPath(stateDir, appID, number)
	if os.MkdirAll(filepath.Dir(path), 0o700) == nil {
		_ = os.WriteFile(path, nil, 0o600)
	}
}
