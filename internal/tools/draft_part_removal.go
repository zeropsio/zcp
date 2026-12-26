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
// repository, which joins the Draft. One Merge then lands both. An entry only
// that branch holds goes too once the Draft's code does not declare its setup:
// the Draft, or one it includes, added the part and it was taken out again.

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
// it again; a join HQ refuses (the Draft closed meanwhile) refuses the
// hand-over.
func carryDroppedParts(ctx context.Context, hqc hq.Client, stateDir, appID string, number int, title, branch string, heads map[string]string) (draftRemoval, error) {
	code := map[string]draftSetups{}
	var named []string
	for _, repo := range slices.Sorted(maps.Keys(heads)) {
		if repo == hq.RecipeRepo {
			continue
		}
		setups, err := readDraftSetups(ctx, hqc, appID, repo, branch, heads[repo])
		if err != nil {
			return removalUnread(fmt.Sprintf("which setups the Draft drops in %s", repo), err), nil
		}
		url, err := hqc.RepoURL(appID, repo)
		if err != nil {
			return removalUnread("the address of "+repo, err), nil
		}
		code[url] = setups
		if len(setups.dropped) > 0 {
			named = append(named, fmt.Sprintf("%s of %s", strings.Join(setups.dropped, ", "), repo))
		}
	}
	if _, entries := heads[hq.RecipeRepo]; len(named) == 0 && !entries {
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
	edits, err := droppedTierEdits(ctx, gs, main, base, code, pairedPools(stateDir), func(u string) string { return hqc.TierRepoURL(appID, u) })
	if err != nil {
		return removalUnread("the recipe repository's tiers", err), nil
	}
	var line string
	if len(edits.refused) > 0 {
		line = fmt.Sprintf(" A tier zcp could not edit still builds what the Draft drops (%s): tell the person, in plain words, that a person removes it there before the Draft merges, or the next release is refused.", strings.Join(edits.refused, "; "))
	}
	if len(edits.files) == 0 {
		return draftRemoval{line: strings.TrimSpace(line)}, nil
	}
	if err := joinRecipeToDraft(ctx, hqc, number, cmp.Or(title, "Take parts out"), branch); err != nil {
		var said *platform.PlatformError
		if errors.As(err, &said) {
			return draftRemoval{}, err
		}
		return removalUnread("the recipe repository's join", err), nil
	}
	why := "Remove what the Draft takes out from the app's environments\n\n"
	if len(named) > 0 {
		why += fmt.Sprintf("The Draft drops the setups %s, which these services build.", strings.Join(named, "; "))
	} else {
		why += "The Draft's code does not declare the setups these services build."
	}
	commit, err := pushDraftCommit(ctx, gs, base, branch, edits.files, zcpTierMessage(why))
	if err != nil {
		return removalUnread("the push of the tiers' edit to "+branch+" of the recipe repository", err), nil
	}
	var said []string
	if len(edits.mains) > 0 {
		said = append(said, fmt.Sprintf("The Draft drops the setups %s, which the tiers on %q of the recipe repository %q build: zcp removed those services on %q there (%s), and the recipe repository joined the change, so one Merge lands both and no release in between is refused; never edit %q for them. Tell the person, in plain words, that merging takes those parts out of Stage at once and out of production with the next release.",
			strings.Join(named, "; "), hqBase, hq.RecipeRepo, branch, strings.Join(edits.mains, "; "), hq.RecipeRepo))
	}
	if len(edits.drafts) > 0 {
		said = append(said, fmt.Sprintf("The Draft's code no longer declares the setups of services only %q of the recipe repository %q named: zcp removed them there (%s). No environment had them.", branch, hq.RecipeRepo, strings.Join(edits.drafts, "; ")))
	}
	return draftRemoval{head: commit, line: strings.Join(said, " ") + line}, nil
}

// draftSetups is what a Draft's code in one repository makes of its setups.
type draftSetups struct {
	// dropped are the setups main declares and the Draft does not.
	dropped []string
	// declares is the Draft's zerops file, nil for none.
	declares *ops.ZeropsYmlDoc
}

// takesOut reports whether the Draft's code lacks the setup of r, an entry of
// a tier on its branch, and it is the Draft's to remove: a setup main declares,
// or an entry main's tier (onMain) does not hold.
func (d draftSetups) takesOut(r bundle.HeldRuntime, onMain []bundle.HeldRuntime) (takes, mains bool) {
	held := slices.ContainsFunc(onMain, func(m bundle.HeldRuntime) bool {
		return m.SetupName == r.SetupName && topology.SameRepoURL(m.RepoURL, r.RepoURL)
	})
	if slices.Contains(d.dropped, r.SetupName) {
		return true, held
	}
	return !held && d.declares != nil && d.declares.FindEntry(r.SetupName) == nil, false
}

// readDraftSetups reads repo's setups at head, on branch, beside main's. Every
// one main declares is dropped where the branch has no zerops file. A main
// with no zerops file that reads, or a branch whose file does not read, drops
// nothing: the Accept build refuses that file.
func readDraftSetups(ctx context.Context, hqc hq.Client, appID, repo, branch, head string) (draftSetups, error) {
	scratch, err := hqc.OpenScratch(ctx, appID, repo)
	if err != nil {
		return draftSetups{}, err
	}
	defer scratch.Close()
	main, found, err := scratch.FetchTip(ctx, hqBase)
	if err != nil {
		return draftSetups{}, err
	}
	if _, _, err := scratch.FetchTip(ctx, branch); err != nil {
		return draftSetups{}, err
	}
	declared := &ops.ZeropsYmlDoc{}
	if found {
		onMain, err := readSetupFiles(ctx, scratch, main)
		if err != nil {
			return draftSetups{}, err
		}
		if doc, err := ops.ParseZeropsYmlContent([]byte(onMain.zeropsYaml), ""); onMain.zeropsYaml != "" && err == nil {
			declared = doc
		}
	}
	held, err := readSetupFiles(ctx, scratch, head)
	if err != nil {
		return draftSetups{}, err
	}
	if held.zeropsYaml == "" {
		return draftSetups{dropped: declared.SetupNames()}, nil
	}
	kept, err := ops.ParseZeropsYmlContent([]byte(held.zeropsYaml), "")
	if err != nil {
		return draftSetups{}, nil
	}
	return draftSetups{
		dropped:  slices.DeleteFunc(declared.SetupNames(), func(setup string) bool { return kept.FindEntry(setup) != nil }),
		declares: kept,
	}, nil
}

// tierRemovals are the tier files with a Draft's parts taken out, by path;
// the removals by tier of what main's tiers hold (mains) and of what only the
// Draft's branch holds (drafts); and the tiers whose entries the edit cannot
// read, which are left as they are.
type tierRemovals struct {
	files                  map[string]string
	mains, drafts, refused []string
}

// droppedTierEdits takes out of the tiers at base each service the Draft's
// code (by its repository's address) takes out (draftSetups.takesOut), main
// being the recipe's main, and on the AI Agent tier the dev pool pools pairs
// with a removed stage.
func droppedTierEdits(ctx context.Context, gs *hq.Scratch, main, base string, code map[string]draftSetups, pools map[string]string, place func(string) string) (tierRemovals, error) {
	out := tierRemovals{files: map[string]string{}}
	for _, path := range slices.Sorted(slices.Values(recipeTierPathList())) {
		body, held, err := gs.File(ctx, base, path)
		if err != nil {
			return tierRemovals{}, err
		}
		if !held {
			continue
		}
		mainBody := body
		if base != main {
			if mainBody, _, err = gs.File(ctx, main, path); err != nil {
				return tierRemovals{}, err
			}
		}
		onMain := bundle.HeldRuntimes(mainBody, place)
		var mains, drafts []string
		for _, r := range bundle.HeldRuntimes(body, place) {
			for url, setups := range code {
				if !topology.SameRepoURL(r.RepoURL, url) {
					continue
				}
				if takes, held := setups.takesOut(r, onMain); held {
					mains = append(mains, r.Hostname)
				} else if takes {
					drafts = append(drafts, r.Hostname)
				}
			}
		}
		if path == hq.RecipeTierPaths[hq.RecipeTierMate] {
			withPools := func(hosts []string) []string {
				for _, stage := range slices.Clone(hosts) {
					if pool := pools[stage]; pool != "" && bundle.TierListsService(body, pool) && !slices.Contains(hosts, pool) {
						hosts = append(hosts, pool)
					}
				}
				return hosts
			}
			mains, drafts = withPools(mains), withPools(drafts)
		}
		edited := body
		for _, host := range slices.Concat(mains, drafts) {
			if edited, err = bundle.RemoveTierService(edited, host); err != nil {
				out.refused = append(out.refused, fmt.Sprintf("%s: %v", tierTitle(path), err))
				break
			}
		}
		if err != nil || edited == body {
			continue
		}
		out.files[path] = bundle.KeepStamp(edited, body)
		removes := func(hosts []string) string {
			return fmt.Sprintf("%s: removes %s", tierTitle(path), strings.Join(hosts, ", "))
		}
		if len(mains) > 0 {
			out.mains = append(out.mains, removes(mains))
		}
		if len(drafts) > 0 {
			out.drafts = append(out.drafts, removes(drafts))
		}
	}
	return out, nil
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
// as a plan's new parts do (pooledBirth.joinRecipeRepository).
func joinRecipeToDraft(ctx context.Context, hqc hq.Client, number int, title, branch string) error {
	joined, err := hqc.OpenChange(ctx, hq.RecipeRepo, title, branch)
	switch {
	case err == nil && joined.Change.Number != number:
		said := fmt.Sprintf("Nothing was handed over: HQ answered the recipe repository %q's join of change #%d on %q with change #%d of its own, so the Draft is no longer open there.", hq.RecipeRepo, number, branch, joined.Change.Number)
		if joined.Created {
			if _, err := hqc.CloseChange(ctx, joined.Change.Number); ops.SeedCloseDone(err) {
				said += fmt.Sprintf(" zcp closed change #%d again, empty.", joined.Change.Number)
			}
		}
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing, said, "Read status for the change that is open now.")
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
