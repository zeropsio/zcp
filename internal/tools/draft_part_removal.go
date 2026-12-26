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
// What an earlier hand-over removed comes back with its setup (restoredTier).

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
// touches, and starts on under (openBase). A tier already without them is written nothing; a read or a
// write HQ did not answer leaves the hand-over to go on, its line asking for
// it again; a join HQ refuses (the Draft closed meanwhile) refuses the
// hand-over.
func carryDroppedParts(ctx context.Context, hqc hq.Client, stateDir, appID string, number int, title, branch string, under hq.ChangeBase, heads map[string]string) (draftRemoval, error) {
	code := map[string]draftSetups{}
	var named []string
	for _, repo := range slices.Sorted(maps.Keys(heads)) {
		if repo == hq.RecipeRepo {
			continue
		}
		setups, err := readDraftSetups(ctx, hqc, appID, repo, branch, heads[repo], under)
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
	main, found, err := gs.Fetch(ctx, hqBase)
	if err != nil {
		return removalUnread("the recipe repository's "+hqBase, err), nil
	}
	if !found {
		return draftRemoval{}, nil
	}
	base := main
	head, onBranch, err := gs.Fetch(ctx, branch)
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
	var why string
	switch {
	case len(edits.mains)+len(edits.drafts) == 0:
		why = "Give back the parts the Draft's code declares again"
	case len(named) > 0:
		why = takeOutTitle + fmt.Sprintf("\n\nThe Draft drops the setups %s, which these services build.", strings.Join(named, "; "))
	default:
		why = takeOutTitle + "\n\nThe Draft's code does not declare the setups these services build."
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
	if len(edits.restored) > 0 {
		said = append(said, fmt.Sprintf("The Draft's code declares again the setups of services zcp had removed on %q of the recipe repository %q: zcp gave them back there (%s).", branch, hq.RecipeRepo, strings.Join(edits.restored, "; ")))
	}
	return draftRemoval{head: commit, line: strings.Join(said, " ") + line}, nil
}

// takeOutTitle titles each commit that removes what a Draft's code takes out,
// by which a later hand-over tells such a removal from a person's or the
// agent's (restoredTier).
const takeOutTitle = "Remove what the Draft takes out from the app's environments"

// draftSetups is what a Draft's code in one repository makes of its setups.
type draftSetups struct {
	// dropped are the setups main declares and declared where the Draft left
	// it, the version it starts on declares too, and the Draft does not.
	dropped []string
	// declares is the Draft's zerops file, empty for none and nil for one that
	// does not read.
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

// declared reports whether the Draft's code declares the setup of r.
func (d draftSetups) declared(r bundle.HeldRuntime) bool {
	return d.declares != nil && d.declares.FindEntry(r.SetupName) != nil
}

// readDraftSetups reads repo's setups at head, on branch, beside main's. A
// branch with no zerops file declares none; a main with no zerops file that
// reads, or a branch whose file does not read, drops nothing: the Accept build
// refuses that file. A setup main gained since the branch left it is another
// Draft's work, no drop of this one's, and so is one that under, the version
// the Draft starts on, lacks.
func readDraftSetups(ctx context.Context, hqc hq.Client, appID, repo, branch, head string, under hq.ChangeBase) (draftSetups, error) {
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
	var onMain, kept *ops.ZeropsYmlDoc
	if found {
		if onMain, err = setupsAt(ctx, scratch, main); err != nil {
			return draftSetups{}, err
		}
	}
	if kept, err = setupsAt(ctx, scratch, head); err != nil || kept == nil {
		return draftSetups{}, err
	}
	dropped := slices.DeleteFunc(onMain.SetupNames(), func(setup string) bool { return kept.FindEntry(setup) != nil })
	if len(dropped) > 0 {
		base, err := forkPoint(ctx, scratch, branch)
		if err != nil {
			return draftSetups{}, err
		}
		left, err := setupsAt(ctx, scratch, base)
		if err != nil {
			return draftSetups{}, err
		}
		dropped = slices.DeleteFunc(dropped, func(setup string) bool { return left != nil && left.FindEntry(setup) == nil })
	}
	if len(dropped) > 0 && under.Number != 0 {
		tip, found, err := scratch.FetchVersion(ctx, under)
		if err != nil {
			return draftSetups{}, err
		}
		if found {
			below, err := setupsAt(ctx, scratch, tip)
			if err != nil {
				return draftSetups{}, err
			}
			dropped = slices.DeleteFunc(dropped, func(setup string) bool { return below != nil && below.FindEntry(setup) == nil })
		}
	}
	return draftSetups{dropped: dropped, declares: kept}, nil
}

// setupsAt is the zerops file rev holds: empty for none, nil for one that does
// not read.
func setupsAt(ctx context.Context, scratch *hq.Scratch, rev string) (*ops.ZeropsYmlDoc, error) {
	held, err := readSetupFiles(ctx, scratch, rev)
	if err != nil {
		return nil, err
	}
	doc, err := ops.ParseZeropsYmlContent([]byte(held.zeropsYaml), "")
	if err != nil {
		return nil, nil //nolint:nilerr,nilnil // a file that does not read is an answer, not a failed read
	}
	return doc, nil
}

// tierRemovals are the tier files with a Draft's parts taken out, by path;
// the removals by tier of what main's tiers hold (mains) and of what only the
// Draft's branch holds (drafts); what an earlier removal took out and the
// Draft's code declares again (restored); and the tiers whose entries the edit
// cannot read, which are left as they are.
type tierRemovals struct {
	files                            map[string]string
	mains, drafts, restored, refused []string
}

// droppedTierEdits takes out of the tiers at base each service the Draft's
// code (by its repository's address) takes out (draftSetups.takesOut), main
// being the recipe's main, and on the AI Agent tier the dev pool pools pairs
// with a removed stage; and gives back what restoredTier does.
func droppedTierEdits(ctx context.Context, gs *hq.Scratch, main, base string, code map[string]draftSetups, pools devPools, place func(string) string) (tierRemovals, error) {
	out := tierRemovals{files: map[string]string{}}
	var commits []hq.BranchCommit
	if base != main {
		var err error
		if commits, err = gs.CommitsSince(ctx, main, base); err != nil {
			return tierRemovals{}, err
		}
	}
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
					if pool := pools.of(body, stage); pool != "" && !slices.Contains(hosts, pool) {
						hosts = append(hosts, pool)
					}
				}
				return hosts
			}
			mains, drafts = withPools(mains), withPools(drafts)
		}
		edited, restored, err := restoredTier(ctx, gs, commits, path, body, code, pools, place)
		if err != nil {
			return tierRemovals{}, err
		}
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
		if len(restored) > 0 {
			out.restored = append(out.restored, fmt.Sprintf("%s: gives back %s", tierTitle(path), strings.Join(restored, ", ")))
		}
	}
	return out, nil
}

// restoredTier is body, the tier at path on a Draft's branch, with each service
// a commit of zcp's own removal took out of it (takeOutTitle) that the Draft's
// code declares the setup of again, as it stood before, a stage with its dev
// pool; and those services by hostname. commits are the branch's, newest first:
// whoever took a service out last decides, so one a person or the agent took
// out stays out.
func restoredTier(ctx context.Context, gs *hq.Scratch, commits []hq.BranchCommit, path, body string, code map[string]draftSetups, pools devPools, place func(string) string) (edited string, restored []string, err error) {
	edited = body
	settled := map[string]bool{}
	for _, commit := range commits {
		if len(commit.Parents) == 0 {
			continue
		}
		was, _, err := gs.File(ctx, commit.Parents[0], path)
		if err != nil {
			return "", nil, err
		}
		now, _, err := gs.File(ctx, commit.SHA, path)
		if err != nil {
			return "", nil, err
		}
		if was == now {
			continue
		}
		out := slices.DeleteFunc(bundle.TierHostnames(was), func(host string) bool { return bundle.TierListsService(now, host) })
		back := map[string]bool{}
		for _, r := range bundle.HeldRuntimes(was, place) {
			if !strings.HasPrefix(commit.Message, takeOutTitle) || !slices.Contains(out, r.Hostname) || settled[r.Hostname] || bundle.TierListsService(body, r.Hostname) {
				continue
			}
			for url, setups := range code {
				if topology.SameRepoURL(r.RepoURL, url) && setups.declared(r) {
					back[r.Hostname] = true
					back[pools.of(was, r.Hostname)] = true
				}
			}
		}
		before := was
		for _, host := range out {
			if back[host] && !settled[host] && !bundle.TierListsService(body, host) {
				restored = append(restored, host)
			} else if before, err = bundle.RemoveTierService(before, host); err != nil {
				return "", nil, fmt.Errorf("%s: %w", tierTitle(path), err)
			}
			settled[host] = true
		}
		if len(back) > 0 {
			var open []bundle.TierDispute
			if edited, open = bundle.KeepTierEdits(edited, now, before, nil); len(open) > 0 {
				return "", nil, fmt.Errorf("%s: %s could not be given back", tierTitle(path), open[0].Part)
			}
		}
	}
	return edited, restored, nil
}

// devPools is, by stage hostname, the dev pool each pool-keyed pair this Mate
// records develops that stage in.
type devPools map[string]string

// of is the dev pool body lists beside stage, "" for none: the recorded pair's,
// or by the tier's own naming (workflow.PoolOfStage) where this Mate holds no
// record of the pair, as once the agent deleted the pool.
func (p devPools) of(body, stage string) string {
	if pool := p[stage]; pool != "" && bundle.TierListsService(body, pool) {
		return pool
	}
	if pool, _, ok := workflow.PoolOfStage(stage); ok && bundle.TierListsPool(body, pool) {
		return pool
	}
	return ""
}

// pairedPools reads this Mate's devPools.
func pairedPools(stateDir string) devPools {
	pools := devPools{}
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
