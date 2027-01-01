package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A part a Draft adds rides on that Draft (docs/spec-mate.md §2.8b B-10). On
// a `main` holding code without the plan's parts' setups, zcp writes both
// halves of the parts from its scratch repositories: their setups on the
// Draft's branch in the parts' repository, and their tier entries on the same
// branch name in the recipe repository, which joins the Draft. The Draft is
// the agent's current one, the branch the calling conversation's lease
// holds; a conversation holding no lease gets a Draft of its own, never an
// open one of other work (draftBranch). The parts' pools are born from the branch's head; their
// stages come with the Draft's merge, when HQ's `merged` of the recipe
// repository runs the stand-up. The agent never edits the recipe repository
// for a new part.

// planDraft is the Draft a plan's new parts ride on.
type planDraft struct {
	// repository is the parts' repository, by its name; branch the Draft's
	// branch in it and in the recipe repository; number the change HQ
	// answered on it.
	repository, branch string
	number             int
	// byDefault: the calling conversation holds no lease, and the branch is
	// of a Draft of its own; apart are the Mate's Drafts of other work open
	// in the repository then.
	byDefault bool
	apart     []hq.MateChange
	// given: HQ answered one of apart instead of a Draft of their own.
	given bool
	// setups and tiers say what this plan wrote: the setups' commit on the
	// branch, "" when the branch held them already; the tier edits, one
	// line per tier, none when the recipe repository was left alone.
	setups string
	tiers  []string
	// tiersURL is the recipe repository's clone URL, which reads the tier
	// entries; "" when unknown.
	tiersURL string
	// tierNote says why a tier carries no entry of the parts, "" when every
	// tier main holds gains them.
	tierNote string
}

// draftComposition is the application's recipe composed with a plan's new
// parts beside the Mate's own runtimes: what their tier entries are read
// from.
type draftComposition struct {
	files       []recipe.File
	runtimes    []bundle.GroupRuntime
	retiredDevs map[string]string
	gaps        []recipe.Gap
}

// composeRecipe composes the recipe with the parts in draft: the composer's
// own pass, its refusal as an error.
func (b *pooledBirth) composeRecipe(ctx context.Context, draft []bundle.GroupRuntime) (draftComposition, error) {
	if b.composeDraft != nil {
		return b.composeDraft(ctx, draft)
	}
	d := b.d.batch
	comp, outcome, ok := composeGroupRecipePass(ctx, d.client, d.httpClient, d.rtInfo, d.stateDir, b.schemaCache, false, nil, draft)
	if !ok {
		return draftComposition{}, errors.New(strings.TrimSuffix(cmp.Or(outcome.Line, outcome.Blocked, "the recipe did not compose"), "."))
	}
	defer comp.close()
	return draftComposition{files: comp.files, runtimes: comp.inputs.Runtimes, retiredDevs: comp.retiredDevs, gaps: comp.gaps}, nil
}

// conversationBranch is the branch the calling conversation's lease holds:
// of the leases this zcp session took or reused (lease_sessions.go), the one
// whose acquire answered last; "" when it holds none. A lease of main is no
// Draft's.
func conversationBranch(stateDir string) (string, error) {
	leases, err := ops.LeaseBranches(stateDir)
	if err != nil {
		return "", fmt.Errorf("read the leases: %w", err)
	}
	pid, start := os.Getpid(), workflow.CurrentProcessStartTime()
	var branch, at string
	for _, lease := range leases {
		if lease.Branch == hqBase {
			continue
		}
		for _, s := range readLeaseSessions(stateDir, lease.Alias) {
			if s.PID == pid && s.Start == start && s.AcquiredAt == lease.AcquiredAt && s.At > at {
				branch, at = lease.Branch, s.At
			}
		}
	}
	return branch, nil
}

// bornDrafts is the Draft the plans of this zcp's conversation ride on while
// it holds no lease, by repository: its next part joins it.
type bornDrafts struct {
	mu     sync.Mutex
	branch map[string]string
}

func (b *bornDrafts) of(full string) string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.branch[full]
}

func (b *bornDrafts) keep(full, branch string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.branch == nil {
		b.branch = map[string]string{}
	}
	b.branch[full] = branch
}

// draftBranch is the branch the parts of a conversation holding no lease go
// on: the open Draft this conversation's earlier plan opened, or the one an
// earlier send of this plan did, by its title or, once it is retitled, by a
// part's setups on a branch zcp named; with neither, a Draft of their own —
// the Mate's default change ("") while no Draft is open in the repository,
// else a new branch named after the first part and this Mate's project that
// nothing stands on yet. A branch names one open change in the whole
// application, so a change of any repository holds its name, and so does one HQ said is another Mate's
// (taken). drafted are the parts main lacks, whose setups on a branch tell
// the plan's own Draft. apart are the open Drafts it does not join.
func (b *pooledBirth) draftBranch(ctx context.Context, repos partRepositories, scratch *hq.Scratch, full, repository, title string, named, drafted []pooledPlanPart, taken map[string]bool) (branch string, apart []hq.MateChange, err error) {
	state, err := repos.ReadMate(hq.MatePartChanges).State()
	if err != nil {
		return "", nil, pooledHQError("Could not read this Mate's changes in "+full, err)
	}
	everywhere, _ := state.ChangesRead()
	changes, err := state.Changes(repository)
	if err != nil {
		return "", nil, pooledHQError("Could not read this Mate's changes in "+full, err)
	}
	var open []hq.MateChange
	for _, c := range changes {
		if hq.ChangeIsOpen(c.State) && c.Branch != "" && !c.Recipe() && (c.Title != ops.SeedTitle || b.worked[c.Number]) {
			open = append(open, c)
		}
	}
	if len(open) == 0 {
		return "", nil, nil
	}
	born := b.d.born.of(full)
	for _, c := range open {
		if c.Branch == born {
			return c.Branch, nil, nil
		}
	}
	base := "add-" + named[0].part // all of the name an earlier zcp gave
	for _, c := range open {
		if b.worked[c.Number] {
			continue // somebody's own work, on main's history too once they took main in
		}
		carries := c.Title == title
		if !carries {
			if !strings.HasPrefix(c.Branch, "mate/") && !strings.HasPrefix(c.Branch, base) {
				continue
			}
			if carries, err = branchCarries(ctx, scratch, full, c.Branch, drafted); err != nil {
				return "", nil, err
			}
		}
		if carries {
			if carries, err = b.landsOnMain(ctx, scratch, full, c.Branch); err != nil {
				return "", nil, err
			}
		}
		if carries {
			return c.Branch, nil, nil
		}
	}
	own := base + "-" + shortProject(b.d.batch.projectID)
	for n := 1; ; n++ {
		branch = own
		if n > 1 {
			branch = fmt.Sprintf("%s-%d", own, n)
		}
		if taken[branch] || slices.ContainsFunc(everywhere, func(c hq.MateChange) bool { return hq.ChangeIsOpen(c.State) && c.Branch == branch }) {
			continue
		}
		_, left, err := scratch.RemoteHead(ctx, branch)
		if err != nil {
			return "", nil, pooledHQError(fmt.Sprintf("Could not read the branch %s of %s", branch, full), err)
		}
		if !left {
			return branch, open, nil
		}
	}
}

// shortProject is the end of projectID in letters and digits: a branch named
// with it is this Mate's alone, on a person's GitHub too, where a branch of
// theirs under the same name would keep the accepted Draft from arriving.
func shortProject(projectID string) string {
	id := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, projectID)
	return id[max(0, len(id)-6):]
}

// branchCarries is whether branch holds a pool setup of one of the parts,
// which main lacks.
func branchCarries(ctx context.Context, scratch *hq.Scratch, full, branch string, parts []pooledPlanPart) (bool, error) {
	head, found, err := scratch.FetchTip(ctx, branch)
	if err != nil {
		return false, pooledHQError(fmt.Sprintf("Could not read the branch %s of %s", branch, full), err)
	}
	if !found {
		return false, nil
	}
	held, err := readSetupFiles(ctx, scratch, head)
	if err != nil {
		return false, pooledHQError(fmt.Sprintf("Could not read %s at %s", full, shortCommit(head)), err)
	}
	doc, err := ops.ParseZeropsYmlContent([]byte(held.zeropsYaml), "")
	if err != nil || doc == nil {
		// A file that does not parse names no setup: nothing says it is theirs.
		return false, nil //nolint:nilerr // ridingElsewhere reads it the same way
	}
	return slices.ContainsFunc(parts, func(p pooledPlanPart) bool { return doc.FindEntry(p.pool) != nil }), nil
}

// landsOnMain is whether HQ merges branch into main: it shares a commit with
// main, or main holds no code yet and only HQ keeps it, where the first
// history brought in becomes main's. A seed main took no part of does neither,
// whatever its change is called now. A branch or a main HQ does not hold
// shares nothing to tell them apart by, and passes.
func (b *pooledBirth) landsOnMain(ctx context.Context, scratch *hq.Scratch, full, branch string) (bool, error) {
	if b.main.empty && b.main.github == nil {
		return true, nil
	}
	main, found, err := scratch.Fetch(ctx, hqBase)
	if err != nil {
		return false, pooledHQError("Could not read "+full+"'s "+hqBase, err)
	}
	head, there, err := scratch.Fetch(ctx, branch)
	if err != nil {
		return false, pooledHQError(fmt.Sprintf("Could not read the branch %s of %s", branch, full), err)
	}
	if !found || !there {
		return true, nil
	}
	base, err := scratch.MergeBase(ctx, main, head)
	return base != "", err
}

// draftNumbers names Drafts by their numbers.
func draftNumbers(drafts []hq.MateChange) string {
	said := make([]string, 0, len(drafts))
	for _, c := range drafts {
		said = append(said, fmt.Sprintf("#%d", c.Number))
	}
	return strings.Join(said, ", ")
}

// draftTitle is the title zcp opens a Draft for the parts with, when no
// change is open on its branch yet: the agent's description retitles it.
func draftTitle(parts []pooledPlanPart) string {
	names := make([]string, 0, len(parts))
	for _, p := range parts {
		names = append(names, p.part)
	}
	return "Add " + strings.Join(names, ", ")
}

// carryOnDraft writes the parts, whose setups main at mainHead (holding
// held) lacks, onto the agent's current Draft: it opens the Draft in the
// parts' repository (the branch of the conversation's lease, else a Draft of
// its own, draftBranch), composes both halves, has the recipe repository join the
// Draft where its tiers gain the parts, and only then pushes the setups on
// the branch and the tier entries on the same branch in the recipe
// repository. Setups a person wrote that a pool cannot run, in a
// repository whose state reads, leave the Draft open for the agent's fix on
// its branch wherever the code is kept (repairOnDraft); a state that does
// not read refuses before anything is opened.
func (b *pooledBirth) carryOnDraft(ctx context.Context, repos partRepositories, scratch *hq.Scratch, appID, repository, mainHead string, held setupFiles, parts []pooledPlanPart, schemas *schema.Schemas) error {
	full := appID + "/" + repository
	// Setups a person wrote that a pool cannot run refuse the plan before
	// anything is opened only where the repository's state does not read:
	// otherwise the fix goes on the Draft opened next, whose branch
	// draftSetups reads.
	if _, _, err := b.setupFilesOver(full, mainHead, held, parts, schemas); err != nil {
		if fixed, _ := fixedOnDraft(repos, repository, err); !fixed {
			return err
		}
	}
	// A plan names every part of its repository; a part whose pool setup main
	// holds already stands, and its tier entries are main's: only the parts
	// main lacks ride on the Draft (draftParts), which is named by them —
	// by the plan's parts where it adds none, main lacking a declaration.
	drafted := draftParts(held, parts)
	named := drafted
	if len(named) == 0 {
		named = parts
	}
	leased, err := conversationBranch(b.d.batch.stateDir)
	if err != nil {
		return platform.NewPlatformError(platform.ErrAPIError,
			fmt.Sprintf("Which Draft carries the plan's parts is unknown: this conversation's leases did not read (%v).", err),
			"Nothing was opened, written or imported. Send the same plan again.")
	}
	title := draftTitle(named)
	branch := leased
	var apart []hq.MateChange
	var opened hq.OpenedChange
	b.progress.say("opening the Draft that carries the parts in " + full)
	for taken := map[string]bool{}; ; taken[branch] = true {
		if leased == "" {
			if branch, apart, err = b.draftBranch(ctx, repos, scratch, full, repository, title, named, drafted, taken); err != nil {
				return err
			}
		}
		err = b.d.askHQ(ctx, b.progress, "the Draft", func(ctx context.Context) (err error) {
			opened, err = repos.Once().OpenChange(ctx, repository, title, branch)
			return err
		})
		// Another Mate's open change holds the name zcp chose: the next one is free to try.
		var refused *hq.RefusedError
		if leased != "" || branch == "" || taken[branch] || !errors.As(err, &refused) || refused.Reason != reasonBranchTaken {
			break
		}
	}
	if err != nil {
		var refused *hq.RefusedError
		if errors.As(err, &refused) && refused.Reason == reasonBranchInOtherRepo {
			return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
				fmt.Sprintf("The branch %q of this conversation's lease holds this Mate's change of the recipe repository %q, which takes no code repository, so the plan's parts cannot ride on it (refused).", leased, hq.RecipeRepo),
				"Nothing was written or imported. Acquire a lease of the work the parts belong to, on a branch of its own, then send the same plan again.")
		}
		if errors.As(err, &refused) && refused.Reason == reasonTooManyOpen {
			const way = "Nothing was written or imported. Ask the person whether the part belongs with one of the open Drafts or waits until one of them is merged or closed. Acquire a lease on that Draft's branch, or let it end, then send the same plan again."
			state, err := repos.ReadMate(hq.MatePartChanges).State()
			if err != nil {
				return pooledHQError("Could not read which Drafts this Mate has open, as many as HQ allows", err)
			}
			full := tooManyOpen(changeTarget{AppID: appID, Repo: repository}, cmp.Or(branch, title), state, time.Now())
			full.Suggestion = way
			return full
		}
		return pooledHQError("HQ did not open the Draft that carries the parts in "+full, err)
	}
	// HQ refuses to open a change main shares nothing with, yet answers one
	// open already as it stands: this branch's, or its task's whatever branch
	// a Mate on a task asks. Such a one takes no part, as none draftBranch sees.
	lands := opened.Created
	if !lands {
		if lands, err = b.landsOnMain(ctx, scratch, full, opened.Change.Branch); err != nil {
			return err
		}
	}
	if !lands {
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("HQ keeps this Mate's work in %s on change #%d, whose branch %q has no commit in common with main, so HQ could never merge the plan's parts from there (refused).", full, opened.Change.Number, opened.Change.Branch),
			fmt.Sprintf("Nothing was written or imported. Ask the person what becomes of change #%d: once it is closed, with its task where it belongs to one, send the same plan again.", opened.Change.Number))
	}
	draft := &planDraft{repository: repository, branch: opened.Change.Branch, number: opened.Change.Number, byDefault: leased == "", apart: apart}
	draft.given = slices.ContainsFunc(apart, func(c hq.MateChange) bool { return c.Number == draft.number })
	if draft.byDefault {
		b.d.born.keep(full, draft.branch)
	}

	// Both halves are composed before anything is written: a part another
	// open Draft carries, what a person wrote that a pool cannot run and a
	// recipe that does not compose refuse the plan with nothing on either
	// branch, and the change this call opened for them closed again. Each step reads what
	// the branches hold, so the same plan sent again after a half write
	// writes the other half.
	if err := b.ridingElsewhere(ctx, repos, scratch, full, held, draft, parts); err != nil {
		return b.undoOpen(ctx, repos, scratch, mainHead, opened, err)
	}
	files, zeropsYAML, base, err := b.draftSetups(ctx, scratch, full, mainHead, draft.branch, parts, schemas)
	if err != nil {
		if fixed, github := fixedOnDraft(repos, repository, err); fixed {
			stopped := gitHubStopped(func(app string) ([]hq.AppRepo, error) { return repos.AppRepos(ctx, app) }, appID, repository, github)
			return repairOnDraft(err, repository, b.repositoryURL(appID, repository), opened, github != nil, stopped)
		}
		return b.undoOpen(ctx, repos, scratch, mainHead, opened, err)
	}
	group, err := b.draftTierEdits(ctx, repos, appID, repository, draft.branch, drafted, zeropsYAML)
	if err != nil {
		return b.undoOpen(ctx, repos, scratch, mainHead, opened, err)
	}
	draft.tierNote = group.note
	tiered := group.scratch != nil
	if tiered {
		defer group.scratch.Close()
		if err := b.joinRecipeRepository(ctx, repos, draft, title); err != nil {
			return b.undoOpen(ctx, repos, scratch, mainHead, opened, err)
		}
	}

	if len(files) > 0 {
		b.progress.say(fmt.Sprintf("writing the parts' setups on the Draft's branch %s of %s", draft.branch, full))
		commit, err := pushDraftCommit(ctx, scratch, base, draft.branch, files, draftSetupsMessage(named, files))
		if err != nil {
			return pooledHQError(fmt.Sprintf("Could not write the parts' setups on the branch %s of %s", draft.branch, full), err)
		}
		draft.setups = commit
	}
	if tiered {
		b.progress.say(fmt.Sprintf("writing the parts' tier entries on the Draft's branch %s of %s/%s", draft.branch, appID, hq.RecipeRepo))
		if _, err := pushDraftCommit(ctx, group.scratch, group.base, draft.branch, recipeTierFileBodies(group.tiers),
			zcpTierMessage(recipeServiceTitle(group.tiers, group.hosts...))); err != nil {
			return pooledHQError(fmt.Sprintf("Could not write the parts' tier entries on the branch %s of %s/%s", draft.branch, appID, hq.RecipeRepo), err)
		}
		draft.tiers = serviceTierEdits(group.tiers)
		id := b.d.identity()
		draft.tiersURL, _ = hq.RepoURLAt(id.Origin, id.OrgID, appID, hq.RecipeRepo)
	}
	b.draft = draft
	return nil
}

// draftParts are the parts a Draft adds: each whose pool setup main (held)
// lacks — none where main lacks only a declaration, every part where main's
// zerops file does not read.
func draftParts(held setupFiles, parts []pooledPlanPart) []pooledPlanPart {
	onMain, err := ops.ParseZeropsYmlContent([]byte(held.zeropsYaml), "")
	if err != nil || onMain == nil {
		return parts
	}
	var lacking []pooledPlanPart
	for _, p := range parts {
		if onMain.FindEntry(p.pool) == nil {
			lacking = append(lacking, p)
		}
	}
	return lacking
}

// ridingElsewhere refuses a part that rides on another open change of the
// Mate in the repository already: its pool setup, which main (held) lacks,
// is on that change's branch. Its setups and tier entries are that Draft's,
// and a second Draft adding it would merge it twice.
func (b *pooledBirth) ridingElsewhere(ctx context.Context, repos partRepositories, scratch *hq.Scratch, full string, held setupFiles, draft *planDraft, parts []pooledPlanPart) error {
	changes, err := repos.ReadMate(hq.MatePartChanges).Changes(draft.repository)
	if err != nil {
		return pooledHQError("Could not read this Mate's changes in "+full, err)
	}
	onMain, _ := ops.ParseZeropsYmlContent([]byte(held.zeropsYaml), "")
	for _, c := range changes {
		// A seed change is no Draft: by now main holds it, this plan closed
		// it after the state read here was written, or it holds work and
		// stays open (closeSeedsLeftOpen).
		if c.State != hq.ChangeOpen || c.Number == draft.number || c.Branch == "" || c.Title == ops.SeedTitle {
			continue
		}
		head, found, err := scratch.FetchTip(ctx, c.Branch)
		if err != nil {
			return pooledHQError(fmt.Sprintf("Could not read the branch %s of %s", c.Branch, full), err)
		}
		if !found {
			continue
		}
		there, err := readSetupFiles(ctx, scratch, head)
		if err != nil {
			return pooledHQError(fmt.Sprintf("Could not read %s at %s", full, shortCommit(head)), err)
		}
		doc, err := ops.ParseZeropsYmlContent([]byte(there.zeropsYaml), "")
		if err != nil {
			continue
		}
		for _, p := range parts {
			if doc.FindEntry(p.pool) != nil && (onMain == nil || onMain.FindEntry(p.pool) == nil) {
				lands, err := b.landsOnMain(ctx, scratch, full, c.Branch)
				if err != nil {
					return err
				}
				if !lands {
					break // a seed under another name: HQ merges none of it
				}
				return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
					fmt.Sprintf("The part %s rides on this Mate's change #%d (branch %q) already, which carries its setups (refused): a second Draft adding it would add it twice.", p.part, c.Number, c.Branch),
					fmt.Sprintf("Nothing was written or imported. Work on %s in the conversation of change #%d — acquire a lease of %s on %q — or leave it out of this plan.", p.part, c.Number, p.pool, c.Branch))
			}
		}
	}
	return nil
}

// undoOpen is refusal, a plan's refusal before anything was written, after
// it closed the change this call opened for the parts when that change holds
// nothing: HQ answers an open on a lease's branch holding pushed work as
// created too, so the branch in the parts' repository (scratch) is read, and
// only one HQ lacks, or one at main's head (mainHead), is empty. A refusal
// of the plan's own closes it; a read or an answer that failed (HQ's or a
// transient one) leaves it open for the same plan sent again. Its words say
// what became of the change. A change that was open before keeps all it
// holds.
func (b *pooledBirth) undoOpen(ctx context.Context, repos partRepositories, scratch *hq.Scratch, mainHead string, opened hq.OpenedChange, refusal error) error {
	var said *platform.PlatformError
	if !opened.Created || !errors.As(refusal, &said) || (said.Code != platform.ErrPrerequisiteMissing && said.Code != platform.ErrInvalidParameter) {
		return refusal
	}
	n, branch := opened.Change.Number, opened.Change.Branch
	head, found, err := scratch.RemoteHead(ctx, branch)
	switch {
	case err != nil:
		said.Message += fmt.Sprintf(" zcp had opened change #%d for the parts; whether its branch %q holds work did not read (%v), so it stays open.", n, branch, err)
		return said
	case found && head != mainHead:
		said.Message += fmt.Sprintf(" Change #%d, which zcp opened for the parts, stays open: its branch %q holds work of its own.", n, branch)
		return said
	}
	if _, err := repos.CloseChange(ctx, n); err != nil && !ops.SeedCloseDone(err) {
		said.Message += fmt.Sprintf(" zcp had opened change #%d for the parts, which holds nothing; its close failed (%v), so a person closes it.", n, err)
		return said
	}
	said.Message += fmt.Sprintf(" zcp had opened change #%d for the parts, and closed it again empty.", n)
	return said
}

// draftSetups is what the Draft's branch is written for the parts' setups,
// composed over the branch's head where the repository has the branch, else
// over main's head (base answers which): each changed file by its path, none
// when that head holds them already, and the zerops file it then holds.
func (b *pooledBirth) draftSetups(ctx context.Context, scratch *hq.Scratch, full, mainHead, branch string, parts []pooledPlanPart, schemas *schema.Schemas) (files map[string]string, zeropsYAML, base string, err error) {
	base = mainHead
	head, drafted, err := scratch.FetchTip(ctx, branch)
	if err != nil {
		return nil, "", "", pooledHQError(fmt.Sprintf("Could not read the branch %s of %s", branch, full), err)
	}
	if drafted {
		base = head
	}
	held, err := readSetupFiles(ctx, scratch, base)
	if err != nil {
		return nil, "", "", pooledHQError(fmt.Sprintf("Could not read %s at %s", full, shortCommit(base)), err)
	}
	files, zeropsYAML, err = b.setupFilesOver(full, base, held, parts, schemas)
	return files, zeropsYAML, base, err
}

// setupFilesOver is what the parts' setups write over held, the setup files
// at commit at: each changed file by its path, none when held carries them,
// and the zerops file it then holds. Setups a person wrote that a pool
// cannot run, and a base Zerops does not list, are refused.
func (b *pooledBirth) setupFilesOver(full, at string, held setupFiles, parts []pooledPlanPart, schemas *schema.Schemas) (map[string]string, string, error) {
	if len(ops.CheckPoolSetups(held.zeropsYaml, held.declaration, poolPartsOf(parts)).All()) == 0 {
		return nil, held.zeropsYaml, nil
	}
	if schemas == nil || schemas.ZeropsYml == nil || len(schemas.ZeropsYml.BuildBases) == 0 || len(schemas.ZeropsYml.RunBases) == 0 {
		schemas = schema.Embedded()
	}
	files, err := ops.SetupFiles(poolPartsOf(parts), schemas, held.name, held.zeropsYaml, held.declaration)
	var refused *ops.SetupRefusedError
	var baseErr *ops.SeedBaseError
	switch {
	case errors.As(err, &refused):
		refusal := platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("%s at %s holds setups a dev pool cannot run, and zcp never rewrites what a person wrote (refused): %s", full, shortCommit(at), refused.Error()),
			"Nothing was written or imported. Tell the person what this names; once a change of theirs fixes it, send the same plan again.")
		refusal.Cause = refused
		return nil, "", refusal
	case errors.As(err, &baseErr):
		return nil, "", platform.NewPlatformError(platform.ErrInvalidParameter, baseErr.Error(),
			"Nothing was written or imported. Choose a type whose bases Zerops lists, then send the plan again.")
	case err != nil:
		return nil, "", platform.NewPlatformError(platform.ErrAPIError, fmt.Sprintf("Could not compose the parts' setups for %s: %v.", full, err), "Nothing was written or imported.")
	}
	zeropsYAML := held.zeropsYaml
	for path, body := range files {
		if path != devsup.DeclarationPath {
			zeropsYAML = body
		}
	}
	return files, zeropsYAML, nil
}

// Only a setup refusal with readable repository state belongs on the parts' Draft.
func fixedOnDraft(repos partRepositories, repository string, err error) (bool, *hq.RepoOrigin) {
	var refused *ops.SetupRefusedError
	if !errors.As(err, &refused) {
		return false, nil
	}
	repo, readErr := repos.ReadMate(hq.MatePartRepos).Repo(repository)
	return readErr == nil, githubOrigin(repo)
}

func repairOnDraft(err error, repository, repoURL string, opened hq.OpenedChange, onGitHub, stopped bool) error {
	var said *platform.PlatformError
	if !errors.As(err, &said) {
		return err
	}
	branch := opened.Change.Branch
	clone := fmt.Sprintf("clone %s from HQ and check out %q (cut from origin/main where HQ has no such branch yet)", repository, branch)
	if repoURL != "" {
		clone = "`" + hq.RepoClone(repoURL, repository) + " && cd " + repository + " && (git checkout " + branch + " || git checkout -b " + branch + " origin/main)`"
	}
	kept := *said
	if opened.Created {
		kept.Message += fmt.Sprintf(" zcp opened change #%d on the branch %q for the parts and wrote nothing on it: it stays open for the fix.", opened.Change.Number, branch)
	} else {
		kept.Message += fmt.Sprintf(" The parts ride on change #%d, on the branch %q, which zcp wrote nothing on.", opened.Change.Number, branch)
	}
	where := "The code of %s is kept in Mate, so the fix is yours, on change #%d, which the person accepts"
	tell := "Tell the person in one sentence what the change fixes and that it waits for them to accept it."
	switch {
	case stopped:
		where = "Fix %s on change #%d"
		tell = "Tell the person what the Draft fixes. " + workflow.GitHubStoppedWords
	case onGitHub:
		where = "The code of %s is kept on GitHub, and the fix is still yours, on change #%d, which the person accepts and which reaches GitHub as its pull request once accepted"
	}
	kept.Suggestion = fmt.Sprintf("Nothing was written or imported. "+where+" — never ask them to fix it on GitHub by hand or to push it anywhere: "+
		"in your own shell, where git asks `zcp hq git-credential`, %s, fix exactly what this names and nothing else (a port the pool lacks goes under that setup's run.ports as `- port: <n>` with `httpSupport: true`), commit, and `git push origin %s` (never main, never force). "+
		"Then send the same plan again: zcp adds the parts on the same change. "+tell,
		repository, opened.Change.Number, clone, branch)
	return &kept
}

// repositoryURL is the address of repository of appID in this Mate's HQ;
// "" where its identity names no organisation.
func (b *pooledBirth) repositoryURL(appID, repository string) string {
	if b.d.identity == nil {
		return ""
	}
	id := b.d.identity()
	url, err := hq.RepoURLAt(id.Origin, id.OrgID, appID, repository)
	if err != nil {
		return ""
	}
	return url
}

// draftTiers is what the parts' tier entries write in the recipe
// repository: each tier file its main holds with the parts' entries added,
// over the head of the Draft's branch there where it has one (base), in a
// scratch of the recipe repository (nil when nothing is written); hosts
// names the parts by their stages; note says why a tier gains none of them.
type draftTiers struct {
	scratch *hq.Scratch
	base    string
	tiers   []recipeServiceTier
	hosts   []string
	note    string
}

// recipeStands reports whether main of the application's recipe repository
// holds a tier.
func recipeStands(ctx context.Context, repos partRepositories, appID string) (bool, error) {
	full := appID + "/" + hq.RecipeRepo
	gs, err := repos.OpenScratch(ctx, appID, hq.RecipeRepo)
	if err != nil {
		return false, pooledHQError("Could not open "+full+" in HQ", err)
	}
	defer gs.Close()
	main, found, err := gs.FetchTip(ctx, hqBase)
	if err != nil || !found {
		if err != nil {
			err = pooledHQError("Could not read "+full+"'s "+hqBase, err)
		}
		return false, err
	}
	paths, err := gs.Paths(ctx, main)
	if err != nil {
		return false, pooledHQError("Could not read "+full+"'s "+hqBase, err)
	}
	return slices.ContainsFunc(paths, func(path string) bool { return slices.Contains(recipeTierPathList(), path) }), nil
}

// draftTierEdits composes the parts' tier entries: the recipe composed with
// the parts beside the Mate's own runtimes, the parts' entries added to each
// tier file as a part's proposal adds them (recipeTiers.plan). The Draft
// carries the setups alone, and the note says so, where the recipe
// repository has no tier on main — its first proposal composes the parts
// from main once the Draft merges — or its tiers carry them already; a tier
// the plan refuses to edit is left as main has it and named. A recipe that
// does not compose refuses the plan before anything is written.
func (b *pooledBirth) draftTierEdits(ctx context.Context, repos partRepositories, appID, repository, branch string, parts []pooledPlanPart, zeropsYAML string) (draftTiers, error) {
	full := appID + "/" + hq.RecipeRepo
	gs, err := repos.OpenScratch(ctx, appID, hq.RecipeRepo)
	if err != nil {
		return draftTiers{}, pooledHQError("Could not open "+full+" in HQ", err)
	}
	main, found, err := gs.FetchTip(ctx, hqBase)
	if err != nil {
		gs.Close()
		return draftTiers{}, pooledHQError("Could not read "+full+"'s "+hqBase, err)
	}
	paths := []string{}
	if found {
		if paths, err = gs.Paths(ctx, main); err != nil {
			gs.Close()
			return draftTiers{}, pooledHQError("Could not read "+full+"'s "+hqBase, err)
		}
	}
	if !slices.ContainsFunc(paths, func(path string) bool { return slices.Contains(recipeTierPathList(), path) }) {
		gs.Close()
		return draftTiers{note: fmt.Sprintf("The recipe repository %q has no tier yet, so the Draft carries the parts' setups alone: once it merges, the recipe's first proposal composes the parts from main.", hq.RecipeRepo)}, nil
	}
	id := b.d.identity()
	repoURL, err := hq.RepoURLAt(id.Origin, id.OrgID, appID, repository)
	if err != nil {
		gs.Close()
		return draftTiers{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing, fmt.Sprintf("Could not name %s/%s in HQ: %v.", appID, repository, err), "Nothing was written or imported.")
	}
	runtimes := make([]bundle.GroupRuntime, 0, len(parts))
	for _, p := range parts {
		runtimes = append(runtimes, p.draftRuntime(topology.CanonicalRepoURL(repoURL), zeropsYAML, b.d.batch.rtInfo.ServiceName))
	}
	composed, err := b.composeRecipe(ctx, runtimes)
	if err != nil {
		gs.Close()
		return draftTiers{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("The parts' tier entries for the recipe repository %q do not compose (refused): %v.", hq.RecipeRepo, err),
			"Nothing was written or imported. Fix what this names, then send the same plan again.")
	}
	base := main
	head, onBranch, err := gs.FetchTip(ctx, branch)
	if err != nil {
		gs.Close()
		return draftTiers{}, pooledHQError(fmt.Sprintf("Could not read the branch %s of %s", branch, full), err)
	}
	if onBranch {
		base = head
	}
	t := recipeTiers{composed: recipeTierFiles(composed.files), main: map[string]string{}, runtimes: composed.runtimes, retiredDevs: composed.retiredDevs, gaps: composed.gaps,
		place: func(u string) string { return hq.TierRepoURLAt(id.Origin, id.OrgID, appID, u) }}
	for _, file := range t.composed {
		body, held, err := gs.File(ctx, base, file.Path)
		if err != nil {
			gs.Close()
			return draftTiers{}, pooledHQError(fmt.Sprintf("Could not read %q of %s", file.Path, full), err)
		}
		if held {
			t.main[file.Path] = body
		}
	}
	var hosts []string
	var named []recipePart
	for _, p := range parts {
		part, ok := t.partOf(p.stage)
		if !ok {
			gs.Close()
			return draftTiers{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
				fmt.Sprintf("The recipe composes no tier entry for %s (refused), so the Draft would carry its setups without it.", p.stage),
				"Nothing was written or imported. Send the same plan again; if it stays, tell the person the recipe leaves "+p.part+" out.")
		}
		hosts, named = append(hosts, p.stage), append(named, part)
	}
	tiers := t.plan(named)
	// The AI Agent tier is what every Mate of the application imports a
	// merged part's stage from (B-2): left as main has it, the part would
	// never get a stage, and each later Draft of the repository would fail
	// its preview for want of it.
	if i := slices.IndexFunc(tiers, func(tier recipeServiceTier) bool {
		return tier.path == hq.RecipeTierPaths[hq.RecipeTierMate] && tier.refused != ""
	}); i >= 0 {
		gs.Close()
		return draftTiers{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("The recipe repository %q's %s tier, which every Mate imports a merged part's stage from, takes none of the parts' entries (refused: %s), so the parts would never get a stage.",
				hq.RecipeRepo, tierTitle(tiers[i].path), tiers[i].refused),
			fmt.Sprintf("Nothing was written or imported. Tell the person, in plain words, that the recipe's %s tier needs %s added as the reason says; once main's tier carries them, send the same plan again.",
				tierTitle(tiers[i].path), strings.Join(hosts, ", ")))
	}
	group := draftTiers{base: base, tiers: tiers, hosts: hosts}
	if refused := refusedServiceTiers(tiers); refused != "" {
		group.note = fmt.Sprintf("A tier zcp could not edit for the parts gains none of them, and the environments made from it get them only by a recipe change of their own once the Draft merges (zerops_workflow action=\"group-recipe\").%s", refused)
	}
	if unwired := unwiredCallerValues(tiers); unwired != "" {
		group.note = strings.TrimSpace(group.note + unwired)
	}
	edited := len(serviceTierEdits(tiers)) > 0
	if !edited && group.note == "" {
		group.note = fmt.Sprintf("The recipe repository %q's tiers carry the parts already.", hq.RecipeRepo)
	}
	group.note = strings.TrimSpace(group.note + " " + recipeGapWords(t.gaps, t.main))
	if !edited {
		gs.Close()
		return group, nil
	}
	group.scratch = gs
	return group, nil
}

// recipeTierPathList is the recipe repository's tier files.
func recipeTierPathList() []string {
	paths := make([]string, 0, len(hq.RecipeTierPaths))
	for _, path := range hq.RecipeTierPaths {
		paths = append(paths, path)
	}
	return paths
}

// recipeTierFileBodies is each planned tier's body, by its path.
func recipeTierFileBodies(tiers []recipeServiceTier) map[string]string {
	files := make(map[string]string, len(tiers))
	for _, tier := range tiers {
		files[tier.path] = tier.body
	}
	return files
}

// draftRuntime is the part as the recipe's composer reads a part it carries,
// before the project runs it: its dev pool beside its stage, built from
// repoURL with the setups zeropsYAML holds, the stage typed and opened as the
// plan records it — no live stage gives its own, and a pool's access never
// stands in for a part's — the pool admitting zcpHostname over SSH.
func (p pooledPlanPart) draftRuntime(repoURL, zeropsYAML, zcpHostname string) bundle.GroupRuntime {
	public := p.publicAccess != string(topology.PublicAccessNone)
	takesAddress, declared := ops.SetupTakesAddress(zeropsYAML, p.part, p.stageType)
	closed := !public && (takesAddress || !declared)
	return bundle.GroupRuntime{
		DevHostname: p.pool, DevPool: true,
		Stages:      []bundle.GroupStage{{Hostname: p.stage, SetupName: p.part, ServiceType: p.stageType, SubdomainEnabled: public, SubdomainClosed: closed}},
		ServiceType: bundle.PoolType, RepoURL: repoURL, SetupName: p.pool,
		ZeropsYAMLBody:   zeropsYAML,
		SubdomainEnabled: public,
		SubdomainClosed:  !public,
		ServiceEnvs:      []bundle.ProjectEnvVar{{Key: bundle.PoolSSHIsolationKey, Value: bundle.PoolSSHIsolation(zcpHostname)}},
	}
}

// joinRecipeRepository has the recipe repository join the Draft, its branch
// there the same name, before anything is written on either.
func (b *pooledBirth) joinRecipeRepository(ctx context.Context, repos partRepositories, draft *planDraft, title string) error {
	var joined hq.OpenedChange
	err := b.d.askHQ(ctx, b.progress, "the recipe repository's join", func(ctx context.Context) (err error) {
		joined, err = repos.Once().OpenChange(ctx, hq.RecipeRepo, title, draft.branch)
		return err
	})
	if err == nil && joined.Change.Number != draft.number {
		// The Draft is no longer open on its branch (a person closed it
		// meanwhile): HQ opened the recipe repository a change of its own,
		// which would carry the tier entries apart from their code.
		said := fmt.Sprintf("HQ answered the recipe repository %q's join of change #%d on %q with change #%d of its own: the Draft is no longer open there (refused).", hq.RecipeRepo, draft.number, draft.branch, joined.Change.Number)
		if joined.Created {
			if _, err := repos.CloseChange(ctx, joined.Change.Number); ops.SeedCloseDone(err) {
				said += fmt.Sprintf(" zcp closed change #%d again, empty.", joined.Change.Number)
			}
		}
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing, said, "Nothing was written or imported. Send the same plan again: it opens the parts' Draft anew.")
	}
	if err == nil {
		return nil
	}
	return pooledHQError(fmt.Sprintf("HQ did not let the recipe repository %q join change #%d on %q", hq.RecipeRepo, draft.number, draft.branch), err)
}

// pushDraftCommit writes files over base in one commit on branch, which it
// only moves forward: base is the branch's head, or main's head where the
// repository has no such branch yet.
func pushDraftCommit(ctx context.Context, scratch *hq.Scratch, base, branch string, files map[string]string, message string) (string, error) {
	tree, err := scratch.TreeWith(ctx, base, files)
	if err != nil {
		return "", err
	}
	commit, err := scratch.Commit(ctx, hq.CommitSpec{Tree: tree, Parents: []string{base}, Message: message,
		Name: ops.DeployGitIdentity.Name, Email: ops.DeployGitIdentity.Email})
	if err != nil {
		return "", err
	}
	if err := scratch.Push(ctx, commit, branch); err != nil {
		return "", err
	}
	return commit, nil
}

// draftSetupsMessage is the setups commit's message: what each file gains,
// for the person who reviews the Draft in Mate or on GitHub.
func draftSetupsMessage(parts []pooledPlanPart, files map[string]string) string {
	names := make([]string, 0, len(parts))
	for _, p := range parts {
		names = append(names, p.part)
	}
	lines := []string{"Add the dev pool setups of " + strings.Join(names, ", "), ""}
	for _, path := range slices.Sorted(maps.Keys(files)) {
		if path == devsup.DeclarationPath {
			lines = append(lines, "- "+path+": the dev pool's preview ports (previewPortBase) and its dev servers.")
		} else {
			lines = append(lines, "- "+path+": each new part's dev pool setup, which each branch's container runs, beside its stage's.")
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

// draftPersonWords is where the agent's words about a Draft's new parts come
// from: zcp wrote them, so the person applies nothing.
const draftPersonWords = " What to tell the person comes with the Draft's handover; never hand them a file in this container or a command to run."

// words is what the plan's answer says of the Draft its parts ride on:
// where zcp wrote them, and what the parts have while it is a Draft.
func (d *planDraft) words() string {
	var said strings.Builder
	switch {
	case d.given:
		fmt.Fprintf(&said, "This conversation holds no lease, and HQ put the parts on this Mate's change #%d in %s, branch %q, beside the work it carries already.", d.number, d.repository, d.branch)
	case d.byDefault:
		fmt.Fprintf(&said, "This conversation holds no lease, so the parts ride on a Draft of their own, change #%d in %s, branch %q", d.number, d.repository, d.branch)
		if len(d.apart) > 0 {
			fmt.Fprintf(&said, ", apart from %s. If they belong with one of those, acquire a lease on its branch, close #%d and send the plan again before you build on it", draftNumbers(d.apart), d.number)
		}
		said.WriteString(".")
	default:
		fmt.Fprintf(&said, "The parts ride on this conversation's Draft, change #%d on branch %q.", d.number, d.branch)
	}
	if d.setups != "" {
		fmt.Fprintf(&said, " zcp wrote their setups on %q in %s at %s: bring that commit into a checkout of the branch before your next push there.", d.branch, d.repository, shortCommit(d.setups))
	}
	if len(d.tiers) > 0 {
		fmt.Fprintf(&said, " Their tier entries are on %q in the recipe repository %q, which joined the change (%s); never edit %q for them. zcp keeps them, and describe-change hands them over with the parts as HQ holds them, so the recipe repository needs no copy or lease; to read them: %s.",
			d.branch, hq.RecipeRepo, strings.Join(d.tiers, "; "), hq.RecipeRepo, hq.RecipeBranchRead(d.tiersURL, d.branch))
	}
	if d.tierNote != "" {
		said.WriteString(" " + d.tierNote)
	}
	said.WriteString(" Each new part has its pool alone while the change is a Draft: its stage comes when the change merges, and the change's previews build it from its stage setup.")
	said.WriteString(draftPersonWords)
	return said.String()
}
