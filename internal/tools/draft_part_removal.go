package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A part a Draft takes out rides on that Draft as a part it adds does
// (docs/spec-mate.md §2.8b B-10). A release refuses a tier naming a setup
// the code it releases no longer declares (release_setup_missing,
// zeropsio/mate-hq:spec/delivery.md), so a tier entry's removal that lands
// after the code dropping its setup blocks every release in between: a Mate
// that took a part out merged the code first and proposed the tiers' change
// only once it deleted its own services. So on the Draft's hand-over zcp
// compares each code repository's zerops file on the Draft's branch with
// main's, and every service a tier on the recipe's main builds with a setup
// main declares and the branch drops is removed — on the AI Agent tier with
// the dev pool beside a removed stage — on the Draft's branch in the recipe
// repository, which joins the Draft. One Merge then lands both.

// draftRemoval is what a hand-over wrote for the parts its Draft takes out:
// the commit on the Draft's branch in the recipe repository ("" when
// nothing was written) and the line the hand-over's answer adds ("" when
// there is nothing to say).
type draftRemoval struct {
	head, line string
}

// carryDroppedParts writes, on branch of the recipe repository, the removal
// of every tier service the Draft's code drops the setup of (above): the
// Draft is change number, titled title, at heads in each repository it
// touches. A tier already without them is written nothing; a read or a
// write HQ did not answer leaves the hand-over to go on, its line asking for
// it again; a join HQ refuses (the Draft closed meanwhile, a Mate below changes
// protocol 4) refuses the hand-over.
func carryDroppedParts(ctx context.Context, hqc hq.Client, stateDir, appID string, number int, title, branch string, heads map[string]string) (draftRemoval, error) {
	dropped := map[string][]string{}
	var named []string
	for _, repo := range slices.Sorted(maps.Keys(heads)) {
		if repo == hq.RecipeRepo {
			continue
		}
		setups, err := droppedSetups(ctx, hqc, appID, repo, branch, heads[repo])
		if err != nil {
			return removalUnread(fmt.Sprintf("which setups the Draft drops in %s", repo), err), nil
		}
		if len(setups) == 0 {
			continue
		}
		url, err := hqc.RepoURL(appID, repo)
		if err != nil {
			return removalUnread("the address of "+repo, err), nil
		}
		dropped[url] = setups
		named = append(named, fmt.Sprintf("%s of %s", strings.Join(setups, ", "), repo))
	}
	if len(dropped) == 0 {
		return draftRemoval{}, nil
	}
	gs, err := hqc.OpenScratch(ctx, appID, hq.RecipeRepo)
	if err != nil {
		return removalUnread("the recipe repository", err), nil
	}
	defer gs.Close()
	main, found, err := gs.FetchTip(ctx, hqBase)
	if err != nil {
		return removalUnread("the recipe repository's "+hqBase, err), nil
	}
	if !found {
		return draftRemoval{}, nil
	}
	base := main
	head, onBranch, err := gs.FetchTip(ctx, branch)
	if err != nil {
		return removalUnread("the branch "+branch+" of the recipe repository", err), nil
	}
	if onBranch {
		base = head
	}
	files, edits, refused, err := droppedTierEdits(ctx, gs, base, dropped, pairedPools(stateDir), func(u string) string { return hqc.TierRepoURL(appID, u) })
	if err != nil {
		return removalUnread("the recipe repository's tiers", err), nil
	}
	var line string
	if len(refused) > 0 {
		line = fmt.Sprintf(" A tier zcp could not edit still builds what the Draft drops (%s): tell the person, in plain words, that a person removes it there before the Draft merges, or the next release is refused.", strings.Join(refused, "; "))
	}
	if len(files) == 0 {
		return draftRemoval{line: strings.TrimSpace(line)}, nil
	}
	if err := joinRecipeToDraft(ctx, hqc, number, cmp.Or(title, "Take parts out"), branch); err != nil {
		var said *platform.PlatformError
		if errors.As(err, &said) {
			return draftRemoval{}, err
		}
		return removalUnread("the recipe repository's join", err), nil
	}
	commit, err := pushDraftCommit(ctx, gs, base, branch, files,
		fmt.Sprintf("Remove what the Draft takes out from the app's environments\n\nThe Draft drops the setups %s, which these services build.\n", strings.Join(named, "; ")))
	if err != nil {
		return removalUnread("the push of the tiers' edit to "+branch+" of the recipe repository", err), nil
	}
	return draftRemoval{head: commit, line: fmt.Sprintf("The Draft drops the setups %s, which the tiers on %q of the recipe repository %q build: zcp removed those services on %q there (%s), and the recipe repository joined the change, so one Merge lands both and no release in between is refused; never edit %q for them. Tell the person, in plain words, that merging takes those parts out of Stage at once and out of production with the next release.%s",
		strings.Join(named, "; "), hqBase, hq.RecipeRepo, branch, strings.Join(edits, "; "), hq.RecipeRepo, line)}, nil
}

// droppedSetups are the setups main of repo declares and the zerops file at
// head, on branch, does not — every one where the branch has none. A main
// with no zerops file that reads, or a branch whose file does not read,
// drops nothing: the Accept build refuses that file.
func droppedSetups(ctx context.Context, hqc hq.Client, appID, repo, branch, head string) ([]string, error) {
	scratch, err := hqc.OpenScratch(ctx, appID, repo)
	if err != nil {
		return nil, err
	}
	defer scratch.Close()
	main, found, err := scratch.FetchTip(ctx, hqBase)
	if err != nil || !found {
		return nil, err
	}
	if _, _, err := scratch.FetchTip(ctx, branch); err != nil {
		return nil, err
	}
	onMain, err := readSetupFiles(ctx, scratch, main)
	if err != nil {
		return nil, err
	}
	declared, err := ops.ParseZeropsYmlContent([]byte(onMain.zeropsYaml), "")
	if onMain.zeropsYaml == "" || err != nil {
		return nil, nil
	}
	held, err := readSetupFiles(ctx, scratch, head)
	if err != nil {
		return nil, err
	}
	kept := &ops.ZeropsYmlDoc{}
	if held.zeropsYaml != "" {
		if kept, err = ops.ParseZeropsYmlContent([]byte(held.zeropsYaml), ""); err != nil {
			return nil, nil
		}
	}
	return slices.DeleteFunc(declared.SetupNames(), func(setup string) bool { return kept.FindEntry(setup) != nil }), nil
}

// droppedTierEdits are the tier files at base with each service built from
// a repository of dropped (by its address) with one of its setups dropped
// removed, and on the AI Agent tier the dev pool pools pairs with a removed
// stage: each edited file by its path, the edits by tier, and the tiers
// whose entries the edit cannot read, which are left as they are.
func droppedTierEdits(ctx context.Context, gs *hq.Scratch, base string, dropped map[string][]string, pools map[string]string, place func(string) string) (files map[string]string, edits, refused []string, err error) {
	files = map[string]string{}
	for _, path := range slices.Sorted(slices.Values(recipeTierPathList())) {
		body, held, err := gs.File(ctx, base, path)
		if err != nil {
			return nil, nil, nil, err
		}
		if !held {
			continue
		}
		var hosts []string
		for _, r := range bundle.HeldRuntimes(body, place) {
			for url, setups := range dropped {
				if topology.SameRepoURL(r.RepoURL, url) && slices.Contains(setups, r.SetupName) {
					hosts = append(hosts, r.Hostname)
				}
			}
		}
		if path == hq.RecipeTierPaths[hq.RecipeTierMate] {
			for _, stage := range slices.Clone(hosts) {
				if pool := pools[stage]; pool != "" && bundle.TierListsService(body, pool) && !slices.Contains(hosts, pool) {
					hosts = append(hosts, pool)
				}
			}
		}
		edited := body
		for _, host := range hosts {
			if edited, err = bundle.RemoveTierService(edited, host); err != nil {
				refused = append(refused, fmt.Sprintf("%s: %v", tierTitle(path), err))
				break
			}
		}
		if err != nil || edited == body {
			continue
		}
		files[path] = edited
		edits = append(edits, fmt.Sprintf("%s: removes %s", tierTitle(path), strings.Join(hosts, ", ")))
	}
	return files, edits, refused, nil
}

// pairedPools is, by stage hostname, the dev pool each pool-keyed pair this
// Mate records develops that stage in.
func pairedPools(stateDir string) map[string]string {
	pools := map[string]string{}
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		return pools
	}
	for _, m := range metas {
		if m == nil || !m.DevIsPool() {
			continue
		}
		for _, s := range m.Stages {
			pools[s.Hostname] = m.Hostname
		}
	}
	return pools
}

// joinRecipeToDraft has the recipe repository join change number on branch,
// as a plan's new parts do (pooledBirth.joinRecipeRepository): HQ lets it
// only for a Mate at changes protocol 4.
func joinRecipeToDraft(ctx context.Context, hqc hq.Client, number int, title, branch string) error {
	joined, err := hqc.OpenChange(ctx, hq.RecipeRepo, title, branch)
	var refused *hq.RefusedError
	switch {
	case err == nil && joined.Change.Number != number:
		said := fmt.Sprintf("Nothing was handed over: HQ answered the recipe repository %q's join of change #%d on %q with change #%d of its own, so the Draft is no longer open there.", hq.RecipeRepo, number, branch, joined.Change.Number)
		if joined.Created {
			if _, err := hqc.CloseChange(ctx, joined.Change.Number); ops.SeedCloseDone(err) {
				said += fmt.Sprintf(" zcp closed change #%d again, empty.", joined.Change.Number)
			}
		}
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing, said, "Read status for the change that is open now.")
	case errors.As(err, &refused) && (refused.Reason == reasonBranchInOtherRepo || refused.Reason == reasonMateNeedsUpdate):
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("Nothing was handed over: the Draft drops setups the recipe's tiers build, and HQ does not let the recipe repository %q join change #%d on %q to remove them with it (refused, %s): this Mate's server has not said it carries a change's parts.", hq.RecipeRepo, number, branch, refused.Reason),
			"Tell the person the Mate needs an update: a restart of its container installs the current Mate and zcp. Hand over again after it.")
	case err != nil:
		return fmt.Errorf("the recipe repository's join of change #%d: %w", number, err)
	}
	return nil
}

// removalUnread is a hand-over whose part removal HQ did not answer: the
// hand-over goes on, and its line says what a Draft that takes a part out
// needs before it merges.
func removalUnread(what string, err error) draftRemoval {
	return draftRemoval{line: fmt.Sprintf("zcp could not read %s (%v), so whether the Draft takes out a part the recipe's tiers build is unknown: if it does, hand it over again before it merges, or the next release is refused for the setup it drops.", what, err)}
}
