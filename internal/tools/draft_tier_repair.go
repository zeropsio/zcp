package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// draftTierRepairTurn is a Mate pass's turn for its open changes the recipe
// repository joined to carry their new parts' tier entries
// (docs/spec-mate.md §2.8b B-10), where HQ reads the branch there in
// conflict with main: the agent never edits the recipe repository for them,
// so the repair is zcp's own. It merges main into the branch — main's tiers
// with the entries the change added — and pushes it; one line per change
// repaired or left, none for one in step with main. A tier main gained
// after the Draft began reaches the branch without the Draft's parts, which
// the plan composed for the tiers it saw and the repair cannot compose: the
// line names it, as the plan's answer names a tier it could not edit.
//
// zcp repairs only a handed-over Draft or an Accepted version whose clash is
// in the recipe repository alone, and only while its side carries the conflict notice HQ
// keeps when it finds the clash and tells this Mate at once, nobody pressing
// anything (zeropsio/mate-hq:spec/changes.md, Change standing); a clash HQ did
// not tell is shown, never repaired.
// Any push ends a hand-over (A push ends a handover), so zcp hands the change
// over again itself with the description HQ holds, read before the push: its
// own mechanical merge changes no work the words describe, and HQ presses the
// kept Accept again in that write (A failed build keeps the Accept), so the
// change builds again; a Draft waits for its Accept again. A clash in a code
// repository as well is left as it stands.
func draftTierRepairTurn(ctx context.Context, hqc hq.Client, state hq.MateState, stateDir string) []string {
	app, err := state.App()
	if err != nil || app == nil {
		return nil
	}
	changes, err := state.Changes(hq.RecipeRepo)
	if err != nil {
		return nil
	}
	var lines []string
	for _, c := range changes {
		repair, handBack := tierRepairOf(c)
		if !repair {
			continue
		}
		if line, _ := repairDraftTiers(ctx, hqc, *app, c, handBack, stateDir, nil); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// repairDraftTiers merges main into c's branch in app's recipe repository,
// handing c over again after with handBack, and answers its line; "" where
// the branch holds main already. keep is what the person chose of the entries
// main and the branch each have their own way (group-recipe keep=), nil in a
// pass. A merge that stopped is kept for the where of later turns
// (recordTierRepair) and is the error.
func repairDraftTiers(ctx context.Context, hqc hq.Client, app string, c hq.MateChange, handBack bool, stateDir string, keep map[string]string) (string, error) {
	name := mateChangeName(c)
	recipeHead := c.Heads()[hq.RecipeRepo]
	var words string
	record := func(cause string) {
		// A choice that was not carried out leaves the pass's own cause
		// standing: its call is still the one that settles it.
		if len(keep) == 0 || cause == "" {
			recordTierRepair(stateDir, c.Number, recipeHead, cause)
		}
	}
	if handBack {
		var err error
		if words, err = handedOverWords(ctx, hqc, c); err != nil {
			record(fmt.Sprintf("it could not read the description it would hand over again (%v)", err))
			return fmt.Sprintf("%s's tier entries on %q of the recipe repository %q conflict with its main, and zcp left the handed-over change as it stands: it could not read the description it would hand over again (%v)",
				name, c.Branch, hq.RecipeRepo, err), err
		}
	}
	merge, err := mergeDraftTiers(ctx, hqc, app, c, keep)
	if err == nil && merge.commit == "" {
		// main is in the branch already: another run repaired it and
		// HQ's mergeability has not caught up.
		return "", nil
	}
	if err != nil {
		record(err.Error())
		next := ". " + afterPushStop(err.Error(), "Tell the person why, in plain words; zcp tries again at the next turn")
		if errors.As(err, new(tierUnsettledError)) {
			next = ""
		} else if len(keep) > 0 {
			next = ". Nothing changed. " + afterPushStop(err.Error(), "Send the same call again")
		}
		return fmt.Sprintf("%s's tier entries on %q of the recipe repository %q conflict with its main, and zcp did not merge main in: %v%s",
			name, c.Branch, hq.RecipeRepo, err, next), err
	}
	record("")
	merged := merge.commit
	line := fmt.Sprintf("%s's tier entries on %q of the recipe repository %q conflicted with its main: zcp merged main in, keeping them (%s); never edit %q for them",
		name, c.Branch, hq.RecipeRepo, shortCommit(merged), hq.RecipeRepo)
	if len(keep) > 0 {
		line = fmt.Sprintf("zcp merged main into %q of the recipe repository %q (%s) with what the person chose: %s",
			c.Branch, hq.RecipeRepo, shortCommit(merged), tierChoiceWords(merge.disputes, keep))
	}
	if handBack {
		line += handBackLine(ctx, hqc, c, words, merged)
	}
	if len(merge.gained) > 0 {
		line += fmt.Sprintf(". The tiers main gained since the Draft began (%s) carry none of its new parts, which its plan composed for the tiers it saw: the environments made from them get the parts only by a recipe change of their own once the Draft merges (zerops_workflow action=\"group-recipe\"); tell the person so in plain words",
			strings.Join(merge.gained, ", "))
	}
	return line, nil
}

// tierRepairLock names the lock one repair of the recipe repository's
// branches holds (workflow.LockPair), so the pass of a develop start and the
// one a turn's where starts (RunTierRepair) never merge and hand over the
// same change twice.
const tierRepairLock = "group-tier-repair"

// lockedTierRepairTurn is draftTierRepairTurn under tierRepairLock, waiting
// up to wait for another holder; a repair another process runs is left to
// it.
func lockedTierRepairTurn(ctx context.Context, hqc hq.Client, stateDir string, wait time.Duration, state func() (hq.MateState, error)) []string {
	release, err := workflow.LockPair(ctx, stateDir, tierRepairLock, wait)
	if err != nil {
		return nil
	}
	defer release()
	read, err := state()
	if err != nil {
		return nil
	}
	return draftTierRepairTurn(ctx, hqc, read, stateDir)
}

// tierRepairFailedFile, beside zcp's state, holds per change the cause the
// last repair of its recipe branch failed on and the head it failed
// at, so the where of a later turn tells the agent, who tells the person:
// no HQ write carries a repair's failure to the change.
const tierRepairFailedFile = "tier-repair-failed.json"

type tierRepairFailure struct {
	Head  string    `json:"head"`
	Cause string    `json:"cause"`
	At    time.Time `json:"at"`
}

// recordTierRepair keeps cause for change number at the recipe head, or
// forgets number's failure when cause is "". Callers hold tierRepairLock;
// a stateDir of "" keeps nothing. A write that fails leaves the agent
// untold, as before the record existed.
func recordTierRepair(stateDir string, number int, head, cause string) {
	if stateDir == "" {
		return
	}
	failures := readTierRepairFailures(stateDir)
	key := strconv.Itoa(number)
	if cause == "" {
		if _, ok := failures[key]; !ok {
			return
		}
		delete(failures, key)
	} else {
		failures[key] = tierRepairFailure{Head: head, Cause: cause, At: time.Now().UTC()}
	}
	body, err := json.Marshal(failures)
	if err != nil {
		return
	}
	path := filepath.Join(stateDir, tierRepairFailedFile)
	tmp := path + ".tmp"
	if os.WriteFile(tmp, body, 0o600) == nil {
		_ = os.Rename(tmp, path)
	}
}

func readTierRepairFailures(stateDir string) map[string]tierRepairFailure {
	failures := map[string]tierRepairFailure{}
	body, err := os.ReadFile(filepath.Join(stateDir, tierRepairFailedFile))
	if err != nil {
		return failures
	}
	_ = json.Unmarshal(body, &failures)
	return failures
}

// tierRepairFailed is the cause the last repair of change number's
// recipe branch failed on while that branch still stands at head, "" when
// none did: a failure at another head is of a branch since moved.
func tierRepairFailed(stateDir string, number int, head string) string {
	if stateDir == "" || head == "" {
		return ""
	}
	failure, ok := readTierRepairFailures(stateDir)[strconv.Itoa(number)]
	if !ok || failure.Head != head {
		return ""
	}
	return failure.Cause
}

// tierRepairFailures is one line for the agent per change of state the pass
// repairs (tierRepairOf) whose last repair failed at the recipe head
// its branch still stands at: read from the same HQ state that makes the
// change due, never from a checkout, so it reaches the turn whether or not a
// copy holds the branch. The person learns it from the agent, as no HQ write
// carries a repair's failure to the change.
func tierRepairFailures(state *hq.MateState, stateDir string) []string {
	if state == nil || stateDir == "" {
		return nil
	}
	changes, err := state.Changes(hq.RecipeRepo)
	if err != nil {
		return nil
	}
	var lines []string
	for _, c := range changes {
		if repair, _ := tierRepairOf(c); !repair {
			continue
		}
		cause := tierRepairFailed(stateDir, c.Number, c.Heads()[hq.RecipeRepo])
		if cause == "" {
			continue
		}
		if tierChoiceAsked(cause) {
			lines = append(lines, fmt.Sprintf("%s: HQ told this Mate to bring main in, and zcp's merge of main into %q of the recipe repository %q stopped: %s",
				mateChangeName(c), c.Branch, hq.RecipeRepo, cause))
			continue
		}
		lines = append(lines, fmt.Sprintf("%s: HQ told this Mate to bring main in, and zcp's last merge of main into %q of the recipe repository %q failed: %s. %s. Nothing in it is yours to change; never edit %q",
			mateChangeName(c), c.Branch, hq.RecipeRepo, cause,
			afterPushStop(cause, "Tell the person now, in plain words, that the change does not hold main's latest yet and why; zcp tries again at this turn and the next"), hq.RecipeRepo))
	}
	return lines
}

// tierRepairDue is whether state holds a change the pass repairs
// (tierRepairOf): a handed-over Draft or an Accepted version clashing in the
// recipe repository alone whose side carries HQ's conflict notice.
func tierRepairDue(state hq.MateState) bool {
	changes, err := state.Changes(hq.RecipeRepo)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(changes, func(c hq.MateChange) bool {
		repair, _ := tierRepairOf(c)
		return repair
	})
}

// RunTierRepair is the repair of the recipe repository's branches HQ told
// this Mate of, outside any agent's call: the where a turn reads starts it
// when it sees the notice (WhereAnswerRepairDue), since HQ's conflict notice
// is the event and the notice turn's agent only ends its turn. It reads the Mate's
// state afresh under tierRepairLock, so a repair already done or under way
// is not done again, and returns the pass's lines.
func RunTierRepair(ctx context.Context, httpClient ops.HTTPDoer, rt runtime.Info, stateDir string, lookup func(string) string) []string {
	if !rt.InContainer || !rt.MateEnabled {
		return nil
	}
	// The recipe repository's address starts with the organisation, which
	// the environment does not carry (runtime.Info.OrgID).
	key := lookup(hq.EnvKey)
	if key == "" {
		return []string{fmt.Sprintf("the recipe repair did not run: %s is not in zcp's environment", hq.EnvKey)}
	}
	client, err := platform.NewProjectClient(ctx, key, mate.ResolveAPIHost(lookup("ZCP_API_HOST")), rt.ProjectID)
	if err == nil {
		rt.OrgID, err = client.OrgID(ctx)
	}
	if err != nil {
		return []string{fmt.Sprintf("the recipe repair did not run: the platform client: %v", err)}
	}
	hqc, linked := openHQ(httpClient, rt)
	if !linked {
		return nil
	}
	return lockedTierRepairTurn(ctx, hqc, stateDir, time.Minute, func() (hq.MateState, error) {
		return hqIdentity(rt).ReadMate(hq.MatePartChanges, hq.MatePartRepos).State()
	})
}

// tierRepairOf is whether the pass repairs c's branch in the recipe
// repository, which HQ reads in conflict with main, and whether it hands c
// over again after. A clash in the recipe repository alone is repaired while
// it is told (ClashTold) and HQ waits for nothing a push would undo
// (HoldsBranch). It is handed over again after, unless a newer working Draft is
// on the branch, which its Mate hands over itself.
func tierRepairOf(c hq.MateChange) (repair, handBack bool) {
	if c.Recipe() || c.State != hq.ChangeOpen || c.Branch == "" || !recipeClashOnly(c) || c.Next.HoldsBranch() {
		return false, false
	}
	draft, change := c.Standing.Draft, c.Standing.Change
	switch {
	case !change.ClashTold() && !draft.ClashTold():
		return false, false
	case draft == nil, draft.ClashTold():
		return true, true
	case draft.Kind == hq.DraftWorking:
		return true, false
	}
	return false, false
}

// recipeClashOnly is whether c's branch clashes with main in the recipe
// repository and in no code repository: the clash the agent cannot repair,
// having no write path to the recipe's entries.
func recipeClashOnly(c hq.MateChange) bool { return recipeReposClashOnly(c.Repos) }

// recipeReposClashOnly is whether, of repos, the recipe repository alone
// clashes with main.
func recipeReposClashOnly(repos []hq.ChangeRepo) bool {
	return slices.ContainsFunc(repos, func(r hq.ChangeRepo) bool { return r.Repo == hq.RecipeRepo && r.Mergeability == hq.MergeConflict }) &&
		!slices.ContainsFunc(repos, func(r hq.ChangeRepo) bool { return r.Repo != hq.RecipeRepo && r.Mergeability == hq.MergeConflict })
}

// handedOverWords is the description HQ holds for c, which zcp hands c over
// again with after its repair, read before the repair's push.
func handedOverWords(ctx context.Context, hqc hq.Client, c hq.MateChange) (string, error) {
	read, err := hqc.Bounded(hqConnectBound, hqCallTimeout).OpenChangeOnBranch(ctx, hq.RecipeRepo, c.Branch)
	switch {
	case err != nil:
		return "", err
	case read == nil || read.Number != c.Number:
		return "", fmt.Errorf("HQ answers no open change #%d on %q", c.Number, c.Branch)
	case strings.TrimSpace(read.Body) == "":
		return "", fmt.Errorf("HQ holds no description of #%d", c.Number)
	}
	return read.Body, nil
}

// handBackLine hands c over again at its heads with merged as its head in
// the recipe repository, with words, and is what the pass's line adds. Of an
// Accepted version it is a repair: the person's kept Accept stands and builds
// it again; a Draft has none to keep. The parts it states are none, which HQ reads as every part of each repository
// the change touches: the statement the agent made is not HQ's to answer.
// Where HQ refuses it, the agent hands the change over again. An answer that
// never came may be of a handover HQ took, so the agent reads standing first.
func handBackLine(ctx context.Context, hqc hq.Client, c hq.MateChange, words, merged string) string {
	heads := c.Heads()
	heads[hq.RecipeRepo] = merged
	scope, again := hq.ScopeRepair, " handoverScope=\"repair\""
	if c.Standing.Draft != nil {
		scope, again = "", ""
	}
	_, lost, err := editAtHQ(ctx, hqc, changeRef{Repo: hq.RecipeRepo, Number: c.Number}, c.Branch, hq.ChangeEdit{Body: &words, ExpectedHeads: heads, Handover: true, Scope: scope})
	if err != nil && lost {
		return fmt.Sprintf(". The push ended %s's hand-over, and whether HQ took it again is not known (%v): read zerops_workflow action=\"status\" first, and only if it does not stand handed over, hand it over now with action=%q handover=true%s and its words unchanged", mateChangeName(c), err, actionDescribeChange, again)
	}
	if err != nil {
		return fmt.Sprintf(". The push ended %s's hand-over, and zcp could not hand it over again (%v): hand it over again now with zerops_workflow action=%q handover=true%s and its words unchanged", mateChangeName(c), err, actionDescribeChange, again)
	}
	return fmt.Sprintf(", and handed %s over again with its description as it stood: nothing is yours to do", mateChangeName(c))
}

// draftTierMerge is one merge of main into a branch of the recipe repository:
// the files it writes over main's tree and the paths it takes out of it, its
// commit ("" where the branch held main already), the titles of the tiers main
// gained since the two parted, which gain nothing, and the entries both sides
// hold their own way.
type draftTierMerge struct {
	files    map[string]string
	gone     []string
	commit   string
	gained   []string
	disputes []tierDispute
}

// draftDrops are the setups change's code drops, by repository address, read
// once and only when a tier entry the branch removed is asked about.
type draftDrops struct {
	hqc    hq.Client
	app    string
	change hq.MateChange
	setups map[string][]string
}

// setup is the setup host is built with in body, main's tier, that the
// change's code drops; "" for none.
func (d *draftDrops) setup(ctx context.Context, body, host string) (string, error) {
	if d.setups == nil {
		setups := map[string][]string{}
		for repo, head := range d.change.Heads() {
			if repo == hq.RecipeRepo {
				continue
			}
			url, err := d.hqc.RepoURL(d.app, repo)
			if err != nil {
				return "", err
			}
			var under hq.ChangeBase
			if d.change.Base != nil {
				under = *d.change.Base
			}
			code, err := readDraftSetups(ctx, d.hqc, d.app, repo, d.change.Branch, head, under)
			if err != nil {
				return "", fmt.Errorf("which setups the change drops in %s: %w", repo, err)
			}
			setups[url] = code.dropped
		}
		d.setups = setups
	}
	for _, r := range bundle.HeldRuntimes(body, func(u string) string { return d.hqc.TierRepoURL(d.app, u) }) {
		for url, setups := range d.setups {
			if r.Hostname == host && topology.SameRepoURL(r.RepoURL, url) && slices.Contains(setups, r.SetupName) {
				return r.SetupName, nil
			}
		}
	}
	return "", nil
}

// mergeDraftTiers merges main of app's recipe repository into branch and
// pushes the merge: main's files with every edit the branch holds of them —
// the services its plan added or took out, the agent's edits (group-recipe
// branch=), the values zcp gave a part's callers — a tier entry by entry
// (bundle.KeepTierEdits), any other file whole. What both sides hold their own
// way, a file one removed and the other changed among it, is settled by keep
// or stops the merge with nothing pushed (tierChoiceError), so neither side's
// work is dropped in silence. A branch that holds main already is left as it
// is, with no commit, so a run over a stale read of HQ's mergeability merges
// and hands over nothing twice.
func mergeDraftTiers(ctx context.Context, hqc hq.Client, app string, c hq.MateChange, keep map[string]string) (draftTierMerge, error) {
	branch := c.Branch
	scratch, err := hqc.OpenScratch(ctx, app, hq.RecipeRepo)
	if err != nil {
		return draftTierMerge{}, err
	}
	defer scratch.Close()
	head, found, err := scratch.Fetch(ctx, branch)
	if err != nil || !found {
		return draftTierMerge{}, cmp.Or(err, fmt.Errorf("HQ holds no branch %q", branch))
	}
	main, found, err := scratch.Fetch(ctx, hqBase)
	if err != nil || !found {
		return draftTierMerge{}, cmp.Or(err, fmt.Errorf("HQ holds no %s", hqBase))
	}
	merge, err := mergedTiers(ctx, scratch, head, main, keep, false, &draftDrops{hqc: hqc, app: app, change: c})
	if err != nil || merge.files == nil {
		return draftTierMerge{}, err
	}
	if err := tierChoiceError(branch, merge.disputes, keep); err != nil {
		return draftTierMerge{}, err
	}
	if merge.commit, err = merge.commitOn(ctx, scratch, head, main, fmt.Sprintf("Merge %s into %s, keeping the Draft's tier edits", hqBase, branch)); err != nil {
		return draftTierMerge{}, err
	}
	if err := scratch.Push(ctx, merge.commit, branch); err != nil {
		return draftTierMerge{}, err
	}
	return merge, nil
}

// commitOn writes the merge's commit of main into head, titled title, into
// scratch and answers it.
func (m draftTierMerge) commitOn(ctx context.Context, scratch *hq.Scratch, head, main, title string) (string, error) {
	tree, err := scratch.TreeWith(ctx, main, m.files, m.gone...)
	if err != nil {
		return "", err
	}
	return scratch.Commit(ctx, hq.CommitSpec{Tree: tree, Parents: []string{head, main},
		Message: zcpTierMessage(title),
		Name:    ops.DeployGitIdentity.Name, Email: ops.DeployGitIdentity.Email})
}

// mergedTiers is main merged into head, two commits of the recipe
// repository scratch holds with their histories: main's files with every edit
// head holds of them, entry by entry (mergeDraftTiers). main is the recipe's
// main or the head of a change this one includes. keep settles what both hold
// their own way; with own, head's stays, and what no edit writes alone stays
// main's, unsettled. No files at all where head holds main already.
func mergedTiers(ctx context.Context, scratch *hq.Scratch, head, main string, keep map[string]string, own bool, drops *draftDrops) (draftTierMerge, error) {
	base, err := scratch.MergeBase(ctx, head, main)
	if err != nil || base == main {
		return draftTierMerge{}, err
	}
	was, err := scratch.Blobs(ctx, base)
	if err != nil {
		return draftTierMerge{}, err
	}
	onMain, err := scratch.Blobs(ctx, main)
	if err != nil {
		return draftTierMerge{}, err
	}
	drafted, err := scratch.Blobs(ctx, head)
	if err != nil {
		return draftTierMerge{}, err
	}
	tiers := recipeTierPathList()
	var gone, gained []string
	for _, path := range tiers {
		if onMain[path].ID != "" && was[path].ID == "" && drafted[path].ID == "" {
			gained = append(gained, tierTitle(path))
		}
	}
	slices.Sort(gained)
	paths := maps.Clone(was)
	maps.Copy(paths, drafted)
	files := map[string]string{}
	var disputes []tierDispute
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		before, held, ours := was[path].ID, onMain[path].ID, drafted[path].ID
		if ours == before || ours == held {
			continue
		}
		body, _, err := scratch.File(ctx, head, path)
		if err != nil {
			return draftTierMerge{}, fmt.Errorf("%s: %w", path, err)
		}
		take := func() {
			if ours == "" {
				gone = append(gone, path)
			} else {
				files[path] = body
			}
		}
		if held == before {
			take()
			continue
		}
		title := path
		if slices.Contains(tiers, path) {
			title = tierTitle(path)
		}
		stamp := tierStamp(held, ours)
		chosen := tierChoices(title, stamp, keep)
		if own {
			chosen[bundle.TierWhole] = bundle.KeepBranch
		}
		if title == path || held == "" || ours == "" {
			whole := tierDispute{title: title, stamp: stamp, TierDispute: bundle.TierDispute{Part: bundle.TierWhole, Main: fileWords(before, held), Branch: fileWords(before, ours)}}
			switch chosen[whole.Part] {
			case bundle.KeepMain:
				whole.Settled = true
			case bundle.KeepBranch:
				take()
				whole.Settled = true
			}
			disputes = append(disputes, whole)
			continue
		}
		mainBody, _, err := scratch.File(ctx, main, path)
		if err != nil {
			return draftTierMerge{}, fmt.Errorf("%s: %w", path, err)
		}
		baseBody, _, err := scratch.File(ctx, base, path)
		if err != nil {
			return draftTierMerge{}, fmt.Errorf("%s: %w", path, err)
		}
		if own {
			chosen = branchKept(mainBody, baseBody, body)
		}
		edited, open := bundle.KeepTierEdits(mainBody, baseBody, body, chosen)
		for _, d := range open {
			if drops != nil && bundle.TierListsService(mainBody, d.Part) && !bundle.TierListsService(body, d.Part) {
				setup, err := drops.setup(ctx, mainBody, d.Part)
				if err != nil {
					return draftTierMerge{}, err
				}
				if setup != "" {
					d.Branch += fmt.Sprintf(", as this change's code drops the setup %q it builds: with main's, every release is refused until the code declares that setup again", setup)
				}
			}
			disputes = append(disputes, tierDispute{title: title, stamp: stamp, TierDispute: d})
		}
		if edited != mainBody {
			files[path] = bundle.KeepStamp(edited, mainBody, body)
		}
	}
	return draftTierMerge{files: files, gone: gone, gained: gained, disputes: disputes}, nil
}

// branchKept is the choice of the branch's side for each entry the tier's two
// sides dispute.
func branchKept(mainBody, before, drafted string) map[string]string {
	_, open := bundle.KeepTierEdits(mainBody, before, drafted, nil)
	kept := map[string]string{}
	for _, d := range open {
		kept[d.Part] = bundle.KeepBranch
	}
	return kept
}
