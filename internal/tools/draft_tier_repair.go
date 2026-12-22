package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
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
// zcp repairs only an Accepted version whose clash is in the recipe
// repository alone, and only while its side carries the conflict notice HQ
// keeps when it finds the clash and tells this Mate at once, nobody pressing
// anything (zeropsio/mate-hq:spec/changes.md, Change standing); a clash HQ did
// not tell is shown, never repaired.
// Any push ends a hand-over (A push ends a handover), so zcp hands the change
// over again itself with the description HQ holds, read before the push: its
// own mechanical merge changes no work the words describe, and HQ presses the
// kept Accept again in that write (A failed build keeps the Accept), so the
// change builds again. A Draft not yet accepted that clashes, or a clash in a
// code repository as well, is left as it stands.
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
		name := mateChangeName(c)
		recipeHead := c.Heads()[hq.RecipeRepo]
		var words string
		if handBack {
			if words, err = handedOverWords(ctx, hqc, c); err != nil {
				recordTierRepair(stateDir, c.Number, recipeHead, fmt.Sprintf("it could not read the description it would hand over again (%v)", err))
				lines = append(lines, fmt.Sprintf("%s's tier entries on %q of the recipe repository %q conflict with its main, and zcp left the handed-over change as it stands: it could not read the description it would hand over again (%v)",
					name, c.Branch, hq.RecipeRepo, err))
				continue
			}
		}
		merged, gained, err := mergeDraftTiers(ctx, hqc, *app, c.Branch)
		if err == nil && merged == "" {
			// main is in the branch already: another run repaired it and
			// HQ's mergeability has not caught up.
			continue
		}
		if err != nil {
			recordTierRepair(stateDir, c.Number, recipeHead, err.Error())
			if strings.HasPrefix(err.Error(), ownTierEdits) {
				lines = append(lines, fmt.Sprintf("%s on %q conflicts with main of the recipe repository %q, and zcp left it as it stands: %v. %s",
					name, c.Branch, hq.RecipeRepo, err, ownTierEditsStep(c)))
				continue
			}
			lines = append(lines, fmt.Sprintf("%s's tier entries on %q of the recipe repository %q conflict with its main, and zcp could not merge main in (%v): tell the person the Draft merges once a person brings that branch in step with main",
				name, c.Branch, hq.RecipeRepo, err))
			continue
		}
		recordTierRepair(stateDir, c.Number, recipeHead, "")
		line := fmt.Sprintf("%s's tier entries on %q of the recipe repository %q conflicted with its main: zcp merged main in, keeping them (%s); never edit %q for them",
			name, c.Branch, hq.RecipeRepo, shortCommit(merged), hq.RecipeRepo)
		if handBack {
			line += handBackLine(ctx, hqc, c, words, merged)
		}
		if len(gained) > 0 {
			line += fmt.Sprintf(". The tiers main gained since the Draft began (%s) carry none of its new parts, which its plan composed for the tiers it saw: the environments made from them get the parts only by a recipe change of their own once the Draft merges (zerops_workflow action=\"group-recipe\"); tell the person so in plain words",
				strings.Join(gained, ", "))
		}
		lines = append(lines, line)
	}
	return lines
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

// ownTierEdits starts the cause of a merge zcp leaves to the agent: the
// branch holds the agent's own edit of a tier, which it pushed as plain git
// and merges the same way (ownTierEditsStep).
const ownTierEdits = "the branch holds your own edits of the tiers"

// ownTierEditsStep is what the agent does about c's clash ownTierEdits
// causes.
func ownTierEditsStep(c hq.MateChange) string {
	return fmt.Sprintf("This merge is yours: in your clone of the recipe repository %q, check out %q, merge origin/main into it keeping both main's changes and yours, push it without forcing, and hand the change over again with zerops_workflow action=%q handover=true handoverScope=\"repair\" and its words unchanged. Where both changed the same setting, ask the person which one holds",
		hq.RecipeRepo, c.Branch, actionDescribeChange)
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
		if strings.HasPrefix(cause, ownTierEdits) {
			lines = append(lines, fmt.Sprintf("%s: HQ told this Mate to bring main in, and zcp left %q of the recipe repository %q as it stands: %s. %s",
				mateChangeName(c), c.Branch, hq.RecipeRepo, cause, ownTierEditsStep(c)))
			continue
		}
		lines = append(lines, fmt.Sprintf("%s: HQ told this Mate to bring main in, and zcp's last merge of main into %q of the recipe repository %q failed: %s. Tell the person now, in plain words, that the change does not hold main's latest yet and why; zcp tries again at this turn and the next. Nothing in it is yours to change; never edit %q",
			mateChangeName(c), c.Branch, hq.RecipeRepo, cause, hq.RecipeRepo))
	}
	return lines
}

// tierRepairDue is whether state holds a change the pass repairs
// (tierRepairOf): an Accepted version clashing in the recipe repository
// alone whose side carries HQ's conflict notice.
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
// over again after. Only an Accepted version in conflict (or whose Merge
// stopped on it), with the recipe repository its only clash, is repaired, and
// only while its side carries the conflict notice HQ keeps when it finds the
// clash: a clash HQ did not tell is shown, never repaired. It
// is handed over again after, unless a newer working Draft is on the branch,
// which its Mate hands over itself.
func tierRepairOf(c hq.MateChange) (repair, handBack bool) {
	if c.Recipe() || c.State != hq.ChangeOpen || c.Branch == "" || !recipeClashOnly(c) {
		return false, false
	}
	draft, change := c.Standing.Draft, c.Standing.Change
	if !change.ClashTold() {
		return false, false
	}
	switch {
	case draft == nil:
		return true, true
	case draft.Kind == hq.DraftWorking:
		return true, false
	}
	return false, false
}

// recipeClash is what zcp does with an Accepted version's clash in the
// recipe repository alone, which the agent's words say: clashNotRecipe where the
// clash is not the recipe repository's alone, recipeClashRepaired where the pass
// repairs it (tierRepairOf), recipeClashHeld where HQ told it but a newer
// handed-over Draft keeps it from the repair.
type recipeClash int

const (
	clashNotRecipe recipeClash = iota
	recipeClashRepaired
	recipeClashHeld
)

// recipeClashOf is c's recipeClash.
func recipeClashOf(c hq.MateChange) recipeClash {
	if !recipeClashOnly(c) {
		return clashNotRecipe
	}
	if repair, _ := tierRepairOf(c); !repair && c.Standing.Change.ClashTold() && c.Standing.Draft != nil {
		return recipeClashHeld
	}
	return recipeClashRepaired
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
// the recipe repository, with words, and is what the pass's line adds. It is
// a repair: the person's kept Accept stands and builds it again. The
// parts it states are none, which HQ reads as every part of each repository
// the change touches: the statement the agent made is not HQ's to answer.
// Where HQ refuses it, the agent hands the change over again.
func handBackLine(ctx context.Context, hqc hq.Client, c hq.MateChange, words, merged string) string {
	heads := c.Heads()
	heads[hq.RecipeRepo] = merged
	_, err := hqc.Once().Bounded(hqConnectBound, hqCallTimeout).EditChange(ctx, c.Number, hq.ChangeEdit{Body: &words, ExpectedHeads: heads, Handover: true, Scope: hq.ScopeRepair})
	if err != nil {
		return fmt.Sprintf(". The push ended %s's hand-over, and zcp could not hand it over again (%v): hand it over again now with zerops_workflow action=%q handover=true handoverScope=\"repair\" and its words unchanged", mateChangeName(c), err, actionDescribeChange)
	}
	return fmt.Sprintf(", and handed %s over again with its description as it stood: nothing is yours to do", mateChangeName(c))
}

// mergeDraftTiers merges main of app's recipe repository into branch and
// pushes the merge: each tier main holds, with every service the branch's
// tier added since the two parted added to it as the branch writes it, and
// every one it removed since removed. A person's edits on main stay as they
// are; a service main lists already keeps main's entry. A branch that holds
// main already is left as it is, with no commit, so a run over a stale read
// of HQ's mergeability merges and hands over nothing twice. It answers the merge's commit and the titles of the
// tiers main holds and the branch does not, which gain nothing. A tier the
// agent edited itself on the branch (group-recipe branch=) in anything but
// the services it lists fails the merge (ownTierEdits), since main's body
// would drop that edit from the change a person accepted.
func mergeDraftTiers(ctx context.Context, hqc hq.Client, app, branch string) (commit string, gained []string, err error) {
	scratch, err := hqc.OpenScratch(ctx, app, hq.RecipeRepo)
	if err != nil {
		return "", nil, err
	}
	defer scratch.Close()
	head, found, err := scratch.Fetch(ctx, branch)
	if err != nil || !found {
		return "", nil, cmp.Or(err, fmt.Errorf("HQ holds no branch %q", branch))
	}
	main, found, err := scratch.Fetch(ctx, hqBase)
	if err != nil || !found {
		return "", nil, cmp.Or(err, fmt.Errorf("HQ holds no %s", hqBase))
	}
	base, err := scratch.MergeBase(ctx, head, main)
	if err != nil {
		return "", nil, err
	}
	if base == main {
		return "", nil, nil
	}
	files := map[string]string{}
	var own []string
	for _, path := range recipeTierPathList() {
		body, onMain, err := scratch.File(ctx, main, path)
		if err != nil {
			return "", nil, err
		}
		drafted, onBranch, err := scratch.File(ctx, head, path)
		if err != nil {
			return "", nil, err
		}
		if !onMain {
			continue
		}
		if !onBranch {
			gained = append(gained, tierTitle(path))
			continue
		}
		before := ""
		if base != "" {
			if before, _, err = scratch.File(ctx, base, path); err != nil {
				return "", nil, err
			}
		}
		edited := body
		for _, host := range bundle.TierHostnames(drafted) {
			if slices.Contains(bundle.TierHostnames(before), host) || bundle.TierListsService(edited, host) {
				continue
			}
			if edited, err = bundle.AddTierServiceInRank(edited, drafted, host); err != nil {
				return "", nil, fmt.Errorf("%s: %w", tierTitle(path), err)
			}
		}
		// A service the Draft removed, a part it takes out, stays removed.
		for _, host := range bundle.TierHostnames(before) {
			if slices.Contains(bundle.TierHostnames(drafted), host) || !bundle.TierListsService(edited, host) {
				continue
			}
			if edited, err = bundle.RemoveTierService(edited, host); err != nil {
				return "", nil, fmt.Errorf("%s: %w", tierTitle(path), err)
			}
		}
		if edited != body {
			files[path] = edited
		}
		if lost := bundle.TierEditsLost(before, drafted, edited); before != "" && len(lost) > 0 {
			own = append(own, fmt.Sprintf("%s: %s", tierTitle(path), strings.Join(lost, ", ")))
		}
	}
	if len(own) > 0 {
		return "", nil, fmt.Errorf("%s (%s), which main's version would drop", ownTierEdits, strings.Join(own, "; "))
	}
	tree, err := scratch.TreeWith(ctx, main, files)
	if err != nil {
		return "", nil, err
	}
	commit, err = scratch.Commit(ctx, hq.CommitSpec{Tree: tree, Parents: []string{head, main},
		Message: fmt.Sprintf("Merge %s into %s, keeping the Draft's tier edits\n", hqBase, branch),
		Name:    ops.DeployGitIdentity.Name, Email: ops.DeployGitIdentity.Email})
	if err != nil {
		return "", nil, err
	}
	if err := scratch.Push(ctx, commit, branch); err != nil {
		return "", nil, err
	}
	slices.Sort(gained)
	return commit, gained, nil
}
