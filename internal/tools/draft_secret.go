package tools

import (
	"context"
	"fmt"
	"slices"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
)

// ofDraft refuses a proposal to set key, of service host or the project's for
// "", in Stage or Production while an open Draft of this Mate brings its reading:
// nothing of a Draft reaches either before it merges (docs/spec-mate.md §2.8b,
// B-11), and a person asked now would give a secret for code that may never
// come. The code asked is that of the repository the tiers build host from.
// nil once that Draft merged or main's Stage or Production tier holds the key,
// and where HQ or the code did not answer: the person still decides on the card.
func (a observedApp) ofDraft(ctx context.Context, host, key string) error {
	hqc, ok := openHQ(a.doer, a.rt)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, draftValuesBound)
	defer cancel()
	state, err := (changeTarget{Repo: hq.RecipeRepo}).readRecipeState(hqc.ReadMate(hq.MatePartApp, hq.MatePartRepos, hq.MatePartChanges))
	if err != nil || state.app == nil {
		return nil
	}
	changes, err := state.Changes("")
	if err != nil || !slices.ContainsFunc(changes, func(c hq.MateChange) bool {
		return c.State == hq.ChangeOpen && slices.ContainsFunc(c.Repos, func(r hq.ChangeRepo) bool { return r.Repo != hq.RecipeRepo })
	}) {
		return nil
	}
	names, err := namesInCode(ctx, groupRecipeComposition{hqc: hqc, appID: *state.app, state: state}, []string{key})
	if err != nil {
		return nil
	}
	at, place := names, func(repoURL string) string { return hqc.TierRepoURL(*state.app, repoURL) }
	for _, tier := range []string{hq.RecipeTierStage, hq.RecipeTierProduction} {
		read, err := hqc.RecipeTier(ctx, tier)
		if err != nil || bundle.TierHoldsValue(read.ImportYAML, host, key) {
			return nil
		}
		for _, held := range bundle.HeldRuntimes(read.ImportYAML, place) {
			if _, repo, ok := hq.RepoOf(held.RepoURL, hqc.Address(), *state.app); ok && held.Hostname == host {
				at = names.byRepo[repo].movedOut(held.SetupName)
			}
		}
	}
	if !at.brings(key) {
		return nil
	}
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("Nothing was proposed: %s brings the code that reads %s, and nothing of a Draft reaches Stage or Production before it merges (refused).", state.draftOn(at.on[key]), key),
		"Hand that Draft over as it is: its description names the variable it brings. Once it is merged, make this same call.")
}
