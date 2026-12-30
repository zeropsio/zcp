package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/held"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// recipePairMountRoot is where the Mate mounts each pair's working directory,
// one per hostname (ops.MountService). It is how the recipe reads a pair's
// files without an SSH round trip.
const recipePairMountRoot = "/var/www"

// recipeLanding is what the answer of a call that made a Mate's change in
// the recipe repository says of its landing. Core judges the change only
// after the push (mate-hq spec/structure.md, Core landing): it lands it by
// itself unless its merge would change an environment made from a tier, or
// take a service out of any tier, which waits for a person
// (recipe_changes_environments), or a tier builds a setup main does not
// declare yet (recipe_setup_not_on_main). So the answer
// names no outcome: status names the one Core gave (recipeJudgedSteps), and
// the agent tells the person only that one. Where the person accepts a
// change is Mate's own surface — the project's page, whose card lists it as
// a change row — so no words name another place: an agent that invented
// "Mate → Review … press Merge" sent a person to a place that does not exist
// (live, 2026-10-30).
const recipeLanding = "HQ judges the change once it is pushed, and zerops_workflow action=\"status\" names within seconds whether it landed on main or who it waits for: until status names it, tell the person nothing of who accepts it or when. Never point a tier at a setup only an open change holds. Once status names it, tell the person in one line, and what the change creates or changes, by service and setting: a Stage environment made from a tier, where the project has one, creates the services it lacks; a Production HQ deploys to a project gets it with its next release, billed for what it creates, and a project with none yet starts Production with it once a person puts it live; a Production published to a Git branch or run outside Mate gets nothing from it, so say nothing of Production there; a running service's single-node or highly available variant and its version no release changes, so say that instead"

// recipeHeldForPerson is where a change that changes an environment, or takes
// a service out of a tier, waits:
// the words status and a held change's pass give the person.
const recipeHeldForPerson = "it changes how Stage or Production is built, or takes a service out of the app's setup — waits for a person with production rights to accept it on the project's page, whose card lists it as a change row under its title; never name another place to accept it, nor a button to press"

// recipeOutcome is what one pass did. The reconcile reads Line (empty when
// there is nothing worth saying on a bootstrap response); the agent-facing
// action reads the rest, because a person who ASKED for the recipe wants the
// change's address even on the pass that changed nothing.
type recipeOutcome struct {
	// Line is the reconcile's report, "" when the pass was a no-op.
	Line string
	// Branch is the branch of the change that carries the proposal, "" when
	// nothing is proposed.
	Branch string
	// Proposed names what the proposal writes to main: tier directories, a
	// top-level file main has none of, and a tier zcp proposes anew.
	Proposed []string
	// Replaced names the tier directories among Proposed that main carries
	// and zcp proposes anew: its own, from this Mate, whose shape changed
	// (recipeReplacements).
	Replaced []string
	// Change is the number of the Mate's change in the recipe repository, 0
	// when none is open; ChangeURL its address at HQ.
	Change    int
	ChangeURL string
	// Committed is whether this pass pushed anything; Created whether it
	// opened the change.
	Committed bool
	Created   bool
	// OnMain is true when the recipe repository's main already carries every
	// tier this Mate would propose, and none of zcp's own there needs
	// proposing anew, so nothing is.
	OnMain bool
	// Warnings are the reader's and the composer's — a runtime left out, a
	// storage policy unread, an unverified setup, an unreadable scaling shape.
	Warnings []string
	// Unread says which environment's values nobody is asked for, since its
	// vault could not be read (recipeToSetSteps).
	Unread []string
	// Blocked names why nothing happened, for the action to report. Empty on
	// a pass that reached HQ.
	Blocked string
	// Required is the step the Mate's setup is not done without: a tier main
	// lacks that the recipe cannot propose, what is missing and the call that
	// fixes it (recipeRequiredStep), and a recipe the composer refuses because
	// a tier reads a service it does not carry (recipeClosureStep). Empty when
	// nothing is.
	Required []string
	// unfinished is a pass that composed and whose proposal failed.
	unfinished bool
	// decided is a pass whose verdict Required is, and recorded: one that
	// composed against main — whether or not the recipe composed — or found
	// no pair left to compose from, which requires nothing.
	decided bool
	appID   string
	// newParts is what the pass left of this Mate's new parts, recorded
	// beside Required for status (recipeNewPartsSteps); nil when none.
	newParts *recipeNewParts
	// waiting are the parts the pass left out until their setup is on main
	// (leaveOutWaiting), recorded beside Required for status.
	waiting []recipeWaitingPart
	// declined is an unasked pass that found a person closed the proposal
	// unmerged (recipeDeclinedAtStart): nothing is proposed, and no wake
	// asks again until a code repository's main moves.
	declined bool
}

// reconcileGroupRecipe proposes to the application's recipe repository the
// tiers its main does not carry yet, composed from this Mate's project, as
// the Mate's own change there (SPEC §3.2c).
//
// Additive, a tier at a time (recipe.Missing). A tier on main is the
// group's — hand-written, or merged from an earlier proposal — and zcp never
// proposes over it: every Mate composes the whole app from its OWN project,
// and on 2026-09-26 a second Mate's proposal replaced the medusa group's
// hand-written tiers (project env, secrets, the production setups), was
// merged, and the next release built production with the dev setup. So a
// group's first recipe lands whole, a tier main lacks is proposed on any
// later pass, and a group whose main has every tier gets nothing.
//
// The proposal is the Mate's change in the recipe repository — its one
// change there opened naming no branch — titled hq.RecipeProposalTitle, with no
// description, composed on a scratch repository of zcp's own rather than a
// pair's checkout. What the change's branch holds is composed,
// never merged: main's tree with the files main lacks written over it
// (Scratch.TreeWith), so its diff against main only ever adds — the kind
// Core lands by itself — and no conflict can arise. The branch only moves
// forward: a commit on its head, with main as a second parent once main has
// moved, so a changed composition or a moved main updates the same change.
// A group whose main has come to carry every tier while the change is still
// open gets the change brought to main's tree: it adds nothing any more,
// and Core closes an empty change.
//
// It runs on the SAME passes as the repository reconcile and right after it,
// because it needs what that produces: a pair only belongs in the recipe once
// its repository exists, since the recipe's whole job is to record which
// repository builds which runtime. Before any pair has one there is nothing
// to export and this returns silently; while a pair the project runs still
// lacks one, nothing composes and the warnings name it (groupRecipeWaits) —
// a tier proposed without that runtime would stay without it.
//
// Like the repository reconcile it is a reconcile, not a step, and nothing
// it can meet is fatal: an HQ that does not answer, another pass still
// running when this one's call ends, a push that moved the branch past this
// one's, leaves a working project and a line saying so, and the next pass
// tries again. A Mate that never gets its proposal through loses nothing but
// the proposal. zcp's start in a Mate is one more pass (GroupRecipeAtStart),
// and so is a tool call that changes what the recipe reads (RecipeFollower).
//
// Idempotent on CONTENT: the recipe is composed from live state on every
// pass, and a branch that already holds the tree it would push is left as
// it is. Nothing about the proposal is stored: each pass composes it anew
// and finds the change in the Mate's state. That read is good only until
// another pass writes, so passes run one at a time on the Mate, across every
// zcp it runs (holdRecipePass): the second waits for the first and then
// reads the Mate's state from HQ, or, beside a develop start, bootstrap or
// adopt, takes the first's result (recipePassWaitedFor).
func reconcileGroupRecipe(
	ctx context.Context,
	client platform.Client,
	httpClient ops.HTTPDoer,
	rt runtime.Info,
	stateDir string,
	schemas *schema.Cache,
) string {
	return groupRecipeOutcome(ctx, client, httpClient, rt, stateDir, schemas).Line
}

// GroupRecipeAtStart is the recipe pass zcp's start in a Mate runs
// (server.New), off the startup path: a recipe no earlier pass got through
// goes out without waiting for the next bootstrap or adopt. A start comes
// with every agent session and nobody asked for it (groupRecipeUnasked).
func GroupRecipeAtStart(ctx context.Context, client platform.Client, httpClient ops.HTTPDoer, rt runtime.Info, stateDir string, schemas *schema.Cache) string {
	return groupRecipeUnasked(ctx, client, httpClient, rt, stateDir, schemas)
}

// groupRecipeUnasked is a recipe pass nobody asked for — zcp's start in a
// Mate, a tool call that changed what the recipe reads (RecipeFollower) — so
// a proposal a person closed unmerged is not opened again here; bootstrap,
// adopt and the agent's ask still propose it. It tells that from the pass's
// one read of the Mate's state (composeGroupRecipePass): a pass with no pair
// to compose from asks HQ nothing.
func groupRecipeUnasked(ctx context.Context, client platform.Client, httpClient ops.HTTPDoer, rt runtime.Info, stateDir string, schemas *schema.Cache) string {
	return groupRecipePass(ctx, client, httpClient, rt, stateDir, schemas, recipePassUnasked).Line
}

// groupRecipeUnaskedOutcome is groupRecipeUnasked's whole outcome, for a
// caller that tells a decline from a pass to try again.
func groupRecipeUnaskedOutcome(ctx context.Context, client platform.Client, httpClient ops.HTTPDoer, rt runtime.Info, stateDir string, schemas *schema.Cache) recipeOutcome {
	return groupRecipePass(ctx, client, httpClient, rt, stateDir, schemas, recipePassUnasked)
}

// recipeDeclinedAtStart is recipeDeclined before the start's pass composes
// anything: main of the recipe repository is fetched only for a closed
// proposal a merge came before, the one case git has to tell. A main that
// cannot be read leaves the close a decline.
func recipeDeclinedAtStart(ctx context.Context, state recipeState, open func(appID string) recipeMain) bool {
	closed := recipeClosedProposal(state, recipeTitled(hq.RecipeProposalTitle))
	switch {
	case closed == nil:
		return false
	case state.app == nil || len(recipeEarlierMerges(state, *closed)) == 0:
		return true
	}
	main := open(*state.app)
	if main.err != nil {
		return true
	}
	return recipeDeclined(ctx, main.scratch, main.head, state, recipeTitled(hq.RecipeProposalTitle))
}

// groupRecipeOutcome is the reconcile itself. Split from the reporter so the
// agent-facing action can read what happened rather than parse a sentence.
func groupRecipeOutcome(
	ctx context.Context,
	client platform.Client,
	httpClient ops.HTTPDoer,
	rt runtime.Info,
	stateDir string,
	schemas *schema.Cache,
) recipeOutcome {
	return groupRecipePass(ctx, client, httpClient, rt, stateDir, schemas, recipePassAsked)
}

// recipePassAsk is who asked for a recipe pass.
type recipePassAsk int

const (
	// recipePassAsked is the agent's own ask: always a pass of its own.
	recipePassAsked recipePassAsk = iota
	// recipePassUnasked is one nobody asked for (groupRecipeUnasked): it
	// ends with nothing to say where a person declined the proposal.
	recipePassUnasked
	// recipePassBeside is a bootstrap's, adopt's or develop start's, run
	// beside its real work: when it waited for another pass, that pass's
	// result is its own (recipePassWaitedFor).
	recipePassBeside
)

func (outcome recipeOutcome) recordRefusal(stateDir string) {
	if outcome.decided {
		writeRecipeRecord(stateDir, recipeRequiredRecord{AppID: outcome.appID, Required: outcome.Required, Waiting: outcome.waiting})
	}
}

// groupRecipePass is the pass itself, for whoever asked.
func groupRecipePass(
	ctx context.Context,
	client platform.Client,
	httpClient ops.HTTPDoer,
	rt runtime.Info,
	stateDir string,
	schemas *schema.Cache,
	ask recipePassAsk,
) recipeOutcome {
	// A pass that stops before asking HQ anything takes no turn and writes
	// nothing — every zcp start in a Mate is one — but one with no pair left
	// to compose from records that nothing is required: no pass can check a
	// step an earlier one recorded again.
	if _, _, blocked, ready := recipePassReady(client, httpClient, rt, stateDir); !ready {
		if blocked.decided {
			writeRecipeRecord(stateDir, recipeRequiredRecord{})
		}
		return blocked
	}
	asked := time.Now()
	release, err := holdRecipePass(ctx, stateDir)
	if err != nil {
		return recipeOutcome{Line: recipePassHeldLine(err)}
	}
	defer release()
	pairs, accessOwed := recipePairRecords(stateDir), recipeAccessOwedIn(stateDir)
	if ask == recipePassBeside {
		if outcome, ok := recipePassWaitedFor(stateDir, asked, pairs); ok {
			return outcome
		}
	}
	comp, early, ok := composeGroupRecipePass(ctx, client, httpClient, rt, stateDir, schemas, ask == recipePassUnasked, nil, nil)
	if !ok {
		early.recordRefusal(stateDir)
		return early
	}
	defer comp.close()
	comp.accessOwed = accessOwed
	outcome := groupRecipeProposals(ctx, comp, recipeOutcome{Warnings: comp.warnings, Unread: early.Unread, Required: early.Required})
	writeRecipeRecord(stateDir, recipeRequiredRecord{AppID: comp.appID, Required: outcome.Required, NewParts: outcome.newParts, Waiting: early.waiting})
	if !outcome.unfinished {
		writeRecipePassDone(stateDir, recipePassDone{Ended: time.Now(), Pairs: pairs, Line: outcome.Line, Unread: outcome.Unread, Required: outcome.Required})
	}
	return outcome
}

// groupRecipeProposals is what a pass that composed proposes from comp, over
// outcome: nothing while it withdraws an open proposal with nothing left to do
// (recipeMootTurn), else the tiers main lacks or zcp's own anew, else the Mate's new parts
// (recipeNewPartsTurn), else the links main's tiers lack (recipeLinksTurn),
// and the steers to what only a call proposes.
func groupRecipeProposals(ctx context.Context, comp groupRecipeComposition, outcome recipeOutcome) recipeOutcome {
	if line, hosts, err := recipeMootTurn(ctx, comp); line != "" || err != nil {
		outcome.Line = line
		if err != nil {
			outcome.Line, outcome.unfinished = fmt.Sprintf("this Mate's open proposal is left as it is (%v) — retrying on the next pass", err), true
		}
		if len(hosts) > 0 {
			outcome.newParts = &recipeNewParts{Hosts: hosts}
		}
		return outcome
	}
	open := openRecipeChange(comp.state)
	if open != nil {
		outcome.Change = open.Number
		outcome.ChangeURL = comp.hqc.ChangeURL(comp.appID, open.Number)
	}
	var missing, replaced []recipe.File
	written, err := writeRecipeChange(ctx, comp, open, hq.RecipeProposalTitle,
		"recipe: the tiers "+hq.RecipeRepo+" lacks, or zcp wrote from this Mate before its project changed shape, from "+comp.inputs.MateProjectName,
		func(ctx context.Context, _ *hq.Scratch, _ string, paths []string) (map[string]string, error) {
			var err error
			if missing, err = withoutDraftServices(ctx, comp, recipe.Missing(comp.files, paths)); err != nil {
				return nil, err
			}
			// What main lacks goes first and alone: a tier HQ sees for the
			// first time imports nothing, so a change that only adds tiers
			// changes no environment and Core lands it by itself, never held
			// back beside a tier proposed anew whose merge would. A tier of
			// zcp's own to propose anew follows once main has every tier —
			// unless a person closed such a proposal unmerged and no recipe
			// change of this Mate's merged since.
			if len(missing) == 0 && !recipeDeclined(ctx, comp.scratch, comp.main, comp.state, recipeTitled(hq.RecipeProposalTitle)) {
				if replaced, err = recipeReplacements(ctx, comp); err != nil {
					return nil, err
				}
				// One the change already proposes in that shape is pushed
				// again only for a new one.
				if replaced, err = recipeHeldReplacements(ctx, comp, open, replaced); err != nil {
					return nil, err
				}
			}
			written := make(map[string]string, len(missing)+len(replaced))
			for _, file := range append(append([]recipe.File(nil), missing...), replaced...) {
				written[file.Path] = file.Body
			}
			return written, nil
		})
	if err != nil {
		outcome.Line, outcome.unfinished = err.Error()+" — retrying on the next pass.", true
		return outcome
	}
	if written.edited {
		// The change is the Mate's agent's or a person's now: zcp proposes
		// nothing on it, and says so on every pass while it stays open.
		outcome.Change, outcome.Branch = written.number, written.branch
		outcome.ChangeURL = comp.hqc.ChangeURL(comp.appID, written.number)
		outcome.Line = recipeEditedLine(outcome.Change, outcome.ChangeURL)
		return outcome
	}
	outcome.Proposed = recipeEntries(append(append([]recipe.File(nil), missing...), replaced...))
	outcome.Replaced = recipeEntries(replaced)
	outcome.OnMain = len(missing) == 0 && len(replaced) == 0
	if written.other != nil {
		// The Mate's open change there is another proposal of its own, and
		// this Mate keeps one recipe proposal open at a time: it is left as
		// it is — moved forward when it is the new parts' own.
		outcome.Change, outcome.ChangeURL = 0, ""
		if !outcome.OnMain {
			outcome.Line = fmt.Sprintf("what main of the recipe repository %q lacks (%s) waits for this Mate's change #%d there (%q) to be merged or closed: this Mate keeps one recipe proposal open at a time",
				hq.RecipeRepo, strings.Join(outcome.Proposed, ", "), written.other.number, written.other.title)
			return outcome
		}
		return recipeWithLinks(ctx, comp, recipeWithNewParts(ctx, comp, outcome))
	}
	outcome.Committed = written.pushed
	if written.number != 0 {
		outcome.Change, outcome.Created = written.number, written.created
		outcome.ChangeURL = comp.hqc.ChangeURL(comp.appID, written.number)
		outcome.Branch = written.branch
	}
	switch {
	case outcome.Created && len(replaced) > 0:
		outcome.Line = fmt.Sprintf("the tiers zcp wrote from this Mate on main of the recipe repository %q (%s) no longer describe its project — the services they create changed — so change #%d (%s) proposes them anew, and a tier a person or another Mate wrote or changed is left as it is. %s",
			hq.RecipeRepo, strings.Join(outcome.Replaced, ", "), outcome.Change, outcome.ChangeURL, recipeLanding)
	case outcome.Created:
		outcome.Line = fmt.Sprintf("what main of the recipe repository %q lacks (%s) is proposed as change #%d (%s); it only adds files, so a tier the group already has is never touched",
			hq.RecipeRepo, strings.Join(outcome.Proposed, ", "), outcome.Change, outcome.ChangeURL)
	case outcome.OnMain && outcome.Committed:
		outcome.Line = fmt.Sprintf("main of the recipe repository %q already carries every tier of the recipe, so this Mate's proposal, change #%d (%s), now adds nothing",
			hq.RecipeRepo, outcome.Change, outcome.ChangeURL)
	case outcome.Committed:
		outcome.Line = fmt.Sprintf("the group recipe changed; change #%d (%s) carries the update", outcome.Change, outcome.ChangeURL)
	}
	// A part the tiers on main lack or still carry, and a managed service
	// they lack, is the targeted proposal's, never this one's
	// (hq_recipe_parts.go, hq_recipe_managed.go): said, with its call — but
	// not beside tiers this change proposes anew, which carry them already,
	// and never while another proposal of the Mate is open (written.other,
	// above), so no steer names the call of an open proposal.
	if len(replaced) > 0 {
		return outcome
	}
	outcome = recipeWithLinks(ctx, comp, recipeWithNewParts(ctx, comp, outcome))
	// A part the environments' tiers lack or still carry leaves an
	// environment made from them without it, or with one the Mate dropped:
	// required, until a proposal brings the tiers in line.
	steer, err := recipePartSteer(ctx, comp)
	switch {
	case err != nil:
		outcome.Warnings = append(outcome.Warnings, err.Error())
	case steer != "":
		outcome.Required = append(outcome.Required, steer)
	}
	steer, err = recipeManagedSteer(ctx, comp)
	switch {
	case err != nil:
		outcome.Warnings = append(outcome.Warnings, err.Error())
	case steer != "" && outcome.Line != "":
		outcome.Line += "; " + steer
	case steer != "":
		outcome.Line = steer
	}
	steer, err = recipeFrontDoorSteer(ctx, comp)
	switch {
	case err != nil:
		outcome.Warnings = append(outcome.Warnings, err.Error())
	case steer != "" && outcome.Line != "":
		outcome.Line += "; " + steer
	case steer != "":
		outcome.Line = steer
	}
	return outcome
}

// recipeWithNewParts is outcome with the pass's turn for the Mate's new
// parts (recipeNewPartsTurn): its line said, what it left recorded.
func recipeWithNewParts(ctx context.Context, comp groupRecipeComposition, outcome recipeOutcome) recipeOutcome {
	line, parts, err := recipeNewPartsTurn(ctx, comp)
	outcome.newParts = parts
	if err != nil {
		line, outcome.unfinished = fmt.Sprintf("this Mate's new parts are not proposed yet (%v) — retrying on the next pass", err), true
	}
	switch {
	case line != "" && outcome.Line != "":
		outcome.Line += "; " + line
	case line != "":
		outcome.Line = line
	}
	return outcome
}

// groupRecipeComposition is what the additive reconcile and a targeted
// proposal both know before they write to the recipe repository: HQ, the
// application, the Mate's state there, main of the recipe repository as a
// scratch fetched it, and the recipe composed from this Mate's project with
// the hostnames main's tiers hold. close releases the scratch.
type groupRecipeComposition struct {
	hqc     hq.Client
	appID   string
	state   recipeState
	scratch *hq.Scratch
	main    string
	paths   []string
	// mateID is this Mate's project, which zcp's mark on a tier names;
	// owned the tier files on main zcp wrote from it and nobody changed
	// since (recipeOwnedTiers).
	mateID string
	owned  map[string]bool
	// onto is the head the open change's new tree was made from, "" for one made
	// from main alone: a write refuses a branch that holds another by then.
	onto string
	// stateDir is zcp's state directory, where it keeps what it last pushed
	// on each recipe change (recipePushedDir).
	stateDir string
	// retiredDevs are the dev services a pool took over, with the pool (a
	// pool-keyed pair's migratedFrom): a tier the group keeps may still name one as its
	// dev half, which no targeted proposal removes.
	retiredDevs map[string]string
	// accessOwed is what the Mate's records owed the tiers of who can open its
	// parts before anything was composed (recipeAccessTurn).
	accessOwed []recipeAccessOwed
	// waiting are the parts left out until their setup is on main.
	waiting []recipeWaitingPart
	inputs  bundle.GroupRecipeInputs
	files   []recipe.File
	// tierHosts is, by tier import file, the composer's hostname for each
	// service of the Mate's project that tier renames (recipe.Tier.Hostnames).
	tierHosts map[string]map[string]string
	// tierToSet is, by tier import file, what it leaves for a person to set
	// (recipe.Tier.ToSet).
	tierToSet    map[string][]recipe.Unset
	refreshUnset map[string]func(string) string
	// tierLinks is, by tier import file, the links to a page of the Mate's own
	// it leaves empty (recipe.Tier.Links).
	tierLinks map[string][]recipe.Unset
	// tierWithout is, by tier import file, what the tier leaves of a value
	// main already holds (recipe.Tier.Without).
	tierWithout map[string]func(value string, runs []string) (rest, names string, public bool)
	// devOnly are the values a stage lacks of its dev half's, which name what
	// only this Mate runs (recipe.Layout.DevOnly).
	devOnly []recipe.DevValue
	// unplaced are the variables left out of every tier until the service whose
	// address they hold runs here (bundle.UnplacedAddress).
	unplaced []bundle.UnplacedAddress
	// gaps are what a tier's runtimes read and the tier lacks, of a plan's or
	// a hand-over's composition (recipe.Layout.Gaps).
	gaps []recipe.Gap
	// environments are the app's Stages and Production (recipeEnvironments),
	// and app the reader that answers on their values.
	environments []appEnvironment
	app          observedApp
	warnings     []string
	validator    *schema.ImportValidator
}

func (c groupRecipeComposition) close() { c.scratch.Close() }

// recipeImportServiceTypes are the service types the import schema lists, by
// which a stage that does not run yet is typed as an import creates it
// (bundle.GroupRecipeInputs.ImportServiceTypes); none without a schema.
func recipeImportServiceTypes(ctx context.Context, schemas *schema.Cache) []string {
	if schemas == nil {
		return nil
	}
	if got := schemas.Get(ctx); got != nil && got.ImportYml != nil {
		return got.ImportYml.ServiceTypes
	}
	return nil
}

// recipeMain is main of the recipe repository in a scratch: its head and the
// paths it holds, or why it could not be read, which reads as a line's cause.
type recipeMain struct {
	appID   string
	scratch *hq.Scratch
	head    string
	paths   []string
	err     error
}

// openRecipeMain fetches main of the recipe repository into a scratch. A
// recipe repository HQ made with an application has no main until its first
// recipe lands: its head is then "" and it holds nothing, so the first recipe
// is proposed whole on a root commit.
func openRecipeMain(ctx context.Context, hqc hq.Client, appID string) recipeMain {
	scratch, err := hqc.OpenScratch(ctx, appID, hq.RecipeRepo)
	if err != nil {
		return recipeMain{appID: appID, err: fmt.Errorf("could not prepare the recipe's scratch repository (%w)", err)}
	}
	main := recipeMain{appID: appID, scratch: scratch}
	main.head, _, err = scratch.Fetch(ctx, hqBase)
	if err == nil {
		main.paths, err = scratch.Paths(ctx, main.head)
	}
	if err != nil {
		main.err = fmt.Errorf("could not read %q of the recipe repository %q (%w)", hqBase, hq.RecipeRepo, err)
	}
	return main
}

// recipeHeld is what the group tiers on main hold of the app's parts: the
// hostname each gave a part when it entered it (spec-mate §2.8a.5), which the
// composer reads back rather than derives again. A tier zcp owns there
// (owned) holds nothing: it is zcp's own composition, named by the rule it
// still follows, and holding its names would keep a name an older rule gave
// (a part named after its repository) in the tier proposed in its place.
func recipeHeld(ctx context.Context, scratch *hq.Scratch, main string, owned map[string]bool, place func(string) string) ([]bundle.HeldRuntime, error) {
	var held []bundle.HeldRuntime
	for _, tier := range []string{hq.RecipeTierStage, hq.RecipeTierProduction} {
		if owned[hq.RecipeTierPaths[tier]] {
			continue
		}
		body, found, err := scratch.File(ctx, main, hq.RecipeTierPaths[tier])
		if err != nil {
			return nil, fmt.Errorf("could not read %q of the recipe repository %q (%w)", hq.RecipeTierPaths[tier], hq.RecipeRepo, err)
		}
		if found {
			held = append(held, bundle.HeldRuntimes(body, place)...)
		}
	}
	return held, nil
}

// tierRepo is the address HQ serves a repository a tier names at now
// (hq.Client.TierRepoURL): what the recipe's readers compare its parts by.
func (c groupRecipeComposition) tierRepo(repoURL string) string {
	return c.hqc.TierRepoURL(c.appID, repoURL)
}

// recipeComposable is whether the recipe composes from pair m: one set up
// whole and wired to HQ. The pass's readiness and the stand-up's way on with
// no recipe read the same.
func recipeComposable(m *workflow.ServiceMeta) bool {
	return m != nil && m.IsComplete() && hqPairWired(m)
}

// recipePassReady is what a recipe pass knows before it asks HQ anything:
// whether this is a Mate linked to its HQ with a pair whose repository is
// there — with none, there is nothing to compose — and, when it is, its HQ
// client and the service records. blocked says why not.
func recipePassReady(client platform.Client, httpClient ops.HTTPDoer, rt runtime.Info, stateDir string) (hqc hq.Client, metas []*workflow.ServiceMeta, blocked recipeOutcome, ready bool) {
	if !rt.InContainer || !rt.MateEnabled || client == nil || httpClient == nil {
		return hq.Client{}, nil, recipeOutcome{Blocked: "the group recipe is a Mate's act — there is no Mate environment here"}, false
	}
	hqc, linked := openHQ(httpClient, rt)
	if !linked {
		return hq.Client{}, nil, recipeOutcome{Blocked: "this Mate is not linked to its HQ yet, so there is no recipe repository to propose to"}, false
	}
	// No pair to compose from — none bootstrapped, or none wired — decides
	// that nothing is required; records that cannot be read decide nothing.
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil || len(metas) == 0 {
		return hq.Client{}, nil, recipeOutcome{Blocked: "no service has been bootstrapped yet, so there is nothing to export", decided: err == nil}, false
	}
	if !slices.ContainsFunc(metas, recipeComposable) {
		return hq.Client{}, nil, recipeOutcome{Blocked: "no pair has its repository in HQ yet — the recipe names what builds each runtime, so it waits for them", decided: true}, false
	}
	return hqc, metas, recipeOutcome{}, true
}

// recipeRepository is the application's recipe repository: the one HQ's
// state answer lists, and only when it lists none is HQ asked to make it.
func recipeRepository(ctx context.Context, hqc hq.Client, read hq.MateRead) (hq.Repo, error) {
	// An unread state asks HQ, the repository's owner, rather than taking
	// the repository as missing.
	app, appErr := read.App()
	listed, reposErr := read.Repo(hq.RecipeRepo)
	if appErr == nil && reposErr == nil && app != nil && listed != nil {
		return hq.Repo{AppID: *app, Name: listed.Name}, nil
	}
	repo, err := hqc.EnsureRepo(ctx, hq.RecipeRepo)
	if err != nil {
		return hq.Repo{}, fmt.Errorf("ensure the recipe repository: %w", err)
	}
	return repo, nil
}

// composeGroupRecipe composes the application's recipe from this Mate's live
// project. ok is false when something stops it, with the outcome saying
// what (Blocked, or a Line for the reconcile).
func composeGroupRecipe(
	ctx context.Context,
	client platform.Client,
	httpClient ops.HTTPDoer,
	rt runtime.Info,
	stateDir string,
	schemas *schema.Cache,
) (groupRecipeComposition, recipeOutcome, bool) {
	return composeGroupRecipePass(ctx, client, httpClient, rt, stateDir, schemas, false, nil, nil)
}

// recipeWiredPairs are the pairs with a repository in the recipe's application,
// by hostname: a runtime with none has no buildFromGit to name.
func recipeWiredPairs(metas []*workflow.ServiceMeta, appID string) []*workflow.ServiceMeta {
	var wired []*workflow.ServiceMeta
	for _, m := range metas {
		if m.IsComplete() && hqPairWired(m) && m.HQ.AppID == appID {
			wired = append(wired, m)
		}
	}
	sort.Slice(wired, func(i, j int) bool { return wired[i].Hostname < wired[j].Hostname })
	return wired
}

// composeGroupRecipePass is composeGroupRecipe; for an unasked pass the same
// read of the Mate's state first says whether a person declined the proposal
// (recipeDeclinedAtStart), and then nothing composes and the outcome is empty.
// handOver is the Draft a hand-over composes for, nil for a pass: the new parts
// it adds are composed, the Shared variables a person was asked for and has not
// saved beside those the project holds (askedValues), and the values set on a
// dev half alone (bundle.GroupRecipeInputs.DevValues); a pass by itself
// proposes none, since a new part rides on its Draft, the person may have
// declined the value, and one on the dev half may be the dev loop's.
// draft are a plan's new parts the Mate's project does not run yet, composed
// beside its own runtimes for their tier entries on the Draft that adds them
// (pooled_draft.go); none for a pass.
func composeGroupRecipePass(
	ctx context.Context,
	client platform.Client,
	httpClient ops.HTTPDoer,
	rt runtime.Info,
	stateDir string,
	schemas *schema.Cache,
	unasked bool,
	handOver *draftValues,
	draft []bundle.GroupRuntime,
) (composed groupRecipeComposition, result recipeOutcome, ok bool) {
	hqc, metas, blocked, ready := recipePassReady(client, httpClient, rt, stateDir)
	if !ready {
		return groupRecipeComposition{}, blocked, false
	}

	// Main of the recipe repository and the list of the app's environments wait
	// for nothing the project's reads answer, so they are read beside them.
	// Only a composition keeps main.
	var mainRead, listRead sync.WaitGroup
	var main recipeMain
	defer func() {
		mainRead.Wait()
		listRead.Wait()
		if !ok && main.scratch != nil {
			main.scratch.Close()
		}
	}()
	open := func(appID string) recipeMain {
		if main.appID != appID {
			main = openRecipeMain(ctx, hqc, appID)
		}
		return main
	}

	read := hqc.ReadMate(hq.MatePartApp, hq.MatePartRepos, hq.MatePartChanges)
	if unasked {
		if state, err := (changeTarget{Repo: hq.RecipeRepo}).readRecipeState(read); err == nil && recipeDeclinedAtStart(ctx, state, open) {
			return groupRecipeComposition{}, recipeOutcome{declined: true}, false
		}
	}
	repo, err := recipeRepository(ctx, hqc, read)
	if err != nil {
		return groupRecipeComposition{}, recipeOutcome{Line: fmt.Sprintf("the group recipe is not proposed yet (could not reach the recipe repository %q in HQ: %v) — retrying on the next pass.", hq.RecipeRepo, err)}, false
	}
	wired := recipeWiredPairs(metas, repo.AppID)

	// The Mate's state names the application, and its own change in the
	// recipe repository when one is open: what a proposal moves forward
	// rather than opens again.
	state, err := (changeTarget{AppID: repo.AppID, Repo: hq.RecipeRepo}).readRecipeState(read)
	if err != nil {
		return groupRecipeComposition{}, recipeOutcome{Line: fmt.Sprintf("could not read this Mate's changes in HQ to propose the recipe (%v) — retrying on the next pass.", err)}, false
	}
	// An unread name would name the recipe by its application's id.
	appName, err := state.AppName()
	if err != nil {
		return groupRecipeComposition{}, recipeOutcome{Line: fmt.Sprintf("the group recipe is not proposed yet (%v) — retrying on the next pass.", err)}, false
	}
	outcome := recipeOutcome{appID: repo.AppID}
	app := observedApp{doer: httpClient, projectID: rt.ProjectID, rt: rt, stateDir: stateDir}
	var environments []appEnvironment
	mainRead.Go(func() { open(repo.AppID) })
	listRead.Go(func() { environments = recipeEnvironments(ctx, app) })
	setups := recipeMainsOfPass{read: recipeMainSetupReader(hqc, repo.AppID, stateDir), setups: map[string]recipeMainRead{}}.of
	inputs, readWarnings, err := composeGroupRecipeInputs(ctx, client, rt.ProjectID, recipeName(appName, repo.AppID),
		recipePairMountRoot, hqc.Address(), hqc.OrgID(), repo.AppID, rt.ServiceName, stateDir, metas, wired, setups, handOver.setups(hqc, repo.AppID), app)
	outcome.Warnings = append(outcome.Warnings, readWarnings...)
	if err != nil {
		outcome.Line = fmt.Sprintf("the group recipe is not proposed yet (%v) — retrying on the next pass.", err)
		return groupRecipeComposition{}, outcome, false
	}
	inputs.Runtimes = withPlannedParts(inputs.Runtimes, draft)
	// What serves only this Mate is the person's choice, kept beside the other
	// recipe records: every pass composes with it.
	if inputs.MateOnly, err = readRecipeChoices(stateDir); err != nil {
		outcome.Line = fmt.Sprintf("the group recipe is not proposed yet (%v) — retrying on the next pass.", err)
		return groupRecipeComposition{}, outcome, false
	}
	mainRead.Wait()
	if main.err != nil {
		outcome.Line = main.err.Error() + " — retrying on the next pass."
		return groupRecipeComposition{}, outcome, false
	}
	comp := groupRecipeComposition{hqc: hqc, appID: repo.AppID, state: state, scratch: main.scratch, main: main.head, paths: main.paths, mateID: rt.ProjectID, stateDir: stateDir, retiredDevs: map[string]string{}}
	comp.retireMigrated(wired)
	if err := main.tellWhatItHolds(ctx, &comp, &inputs); err != nil {
		outcome.Line = err.Error() + " — retrying on the next pass."
		return groupRecipeComposition{}, outcome, false
	}
	// A hand-over's and a plan's parts bring their setup with their Draft.
	if handOver == nil && draft == nil &&
		!main.composeWithoutWaiting(ctx, &comp, &inputs, &outcome, recipeRepoNames(wired, hqc.Address(), hqc.OrgID(), repo.AppID), setups) {
		return groupRecipeComposition{}, outcome, false
	}
	repos, err := read.Repos()
	if err == nil {
		inputs.Utilities, err = recipeUtilityAppBuilds(ctx, inputs.Utilities, repos, hqc.Address(), hqc.OrgID(), repo.AppID, setups)
	}
	if err != nil {
		outcome.Line = fmt.Sprintf("the group recipe is not proposed yet (%v) — retrying on the next pass.", err)
		return groupRecipeComposition{}, outcome, false
	}
	// This composes unattended, with nobody to classify a variable the way the
	// export and launch flows ask the agent to, so the composer decides each
	// one itself: config as written, a secret as a generator — never its value.
	inputs.ImportServiceTypes = recipeImportServiceTypes(ctx, schemas)
	own := inputs.ProjectEnvs
	if handOver != nil {
		inputs.ProjectEnvs = withAsked(stateDir, own)
		inputs.DevValues = true
	}
	if err := main.leaveForeignAddresses(ctx, &comp, &inputs, &outcome); err != nil {
		outcome.Line = err.Error() + " — retrying on the next pass."
		return groupRecipeComposition{}, outcome, false
	}
	inputs.NameGaps = handOver != nil || draft != nil
	layout, warnings, err := bundle.BuildGroupRecipe(inputs)
	// A tier main lacks that the recipe cannot propose is a step the
	// Mate's setup is not done without: required, until a pass proposes it.
	outcome.decided = true
	outcome.Required = recipeRequired(inputs, layout, main.paths)
	if err != nil {
		// A tier that reads a service it does not carry refuses the whole
		// recipe, so nothing is proposed while it stands: required too, in
		// the composer's words, until a pass composes.
		var unclosed *bundle.TierClosureError
		if errors.As(err, &unclosed) {
			outcome.Required = append(outcome.Required, recipeClosureStep(unclosed, comp.waiting))
		}
		outcome.Line = fmt.Sprintf("the group recipe does not compose yet (%v).", err)
		return groupRecipeComposition{}, outcome, false
	}
	outcome.Warnings = append(outcome.Warnings, warnings...)
	outcome.Required = append(outcome.Required, recipeLeftOutSteps(layout)...)
	outcome.Required = append(outcome.Required, recipeHeldBackSteps(layout)...)
	comp.inputs = inputs
	comp.keepTiers(layout)
	listRead.Wait()
	asked, err := recipeToSetOnMain(ctx, comp, layout)
	if err != nil {
		outcome.Line = fmt.Sprintf("could not read which values main's code needs (%v) — retrying on the next pass.", err)
		return groupRecipeComposition{}, outcome, false
	}
	// A hand-over tells of its own values (draftValues.carry), not of the steps.
	if handOver == nil {
		steps, unread := recipeToSetSteps(asked, cmp.Or(inputs.MateProjectName, inputs.Name),
			app.answered(ctx, environments, func(env appEnvironment) []held.Name { return toSetNames(asked, env) }))
		outcome.Required = append(outcome.Required, steps...)
		outcome.Unread = unread
	}
	unset, err := recipeUnsetHere(ctx, main, own, declinedValues(stateDir, own))
	if err != nil {
		outcome.Line = err.Error() + " — retrying on the next pass."
		return groupRecipeComposition{}, outcome, false
	}
	if unset != "" {
		outcome.Required = append(outcome.Required, unset)
	}
	for _, line := range inputs.MateHostsInSetups(layout) {
		outcome.Required = append(outcome.Required, line+". "+recipeRequiredAgain)
	}
	if err := comp.buildFiles(ctx, schemas, layout); err != nil {
		outcome.Line = err.Error() + "."
		return groupRecipeComposition{}, outcome, false
	}
	comp.warnings, comp.devOnly = outcome.Warnings, layout.DevOnly
	comp.environments, comp.app, comp.gaps = environments, app, layout.Gaps
	return comp, outcome, true
}

// withPlannedParts are the project's runtimes and a plan's new ones. A part
// the project runs already is composed from its live services: a plan's part
// of the same pool is the same part, never a second one.
func withPlannedParts(own, planned []bundle.GroupRuntime) []bundle.GroupRuntime {
	for _, r := range planned {
		if !slices.ContainsFunc(own, func(o bundle.GroupRuntime) bool { return o.DevHostname == r.DevHostname }) {
			own = append(own, r)
		}
	}
	return own
}

// retireMigrated keeps the dev services wired's pools took the place of.
func (c *groupRecipeComposition) retireMigrated(wired []*workflow.ServiceMeta) {
	for _, m := range wired {
		if m.DevIsPool() && m.DevPool.MigratedFrom != nil {
			c.retiredDevs[m.DevPool.MigratedFrom.Hostname] = m.Hostname
		}
	}
}

// keepTiers keeps what layout composed each tier with, by the tier's import
// file.
func (c *groupRecipeComposition) keepTiers(layout recipe.Layout) {
	c.tierHosts = make(map[string]map[string]string, len(layout.Tiers))
	c.refreshUnset = make(map[string]func(string) string, len(layout.Tiers))
	c.tierToSet = make(map[string][]recipe.Unset, len(layout.Tiers))
	c.tierLinks = make(map[string][]recipe.Unset, len(layout.Tiers))
	c.tierWithout = make(map[string]func(string, []string) (string, string, bool), len(layout.Tiers))
	for _, tier := range layout.Tiers {
		c.tierHosts[tier.ImportPath()] = tier.Hostnames
		c.tierToSet[tier.ImportPath()] = tier.ToSet
		c.refreshUnset[tier.ImportPath()] = tier.EditUnset
		c.tierLinks[tier.ImportPath()] = tier.Links
		c.tierWithout[tier.ImportPath()] = tier.Without
	}
}

// lacking are those of unplaced no tier on main names: a value main holds
// stays as main has it, whatever this Mate still runs.
func (m recipeMain) lacking(ctx context.Context, unplaced []bundle.UnplacedAddress) ([]bundle.UnplacedAddress, error) {
	if len(unplaced) == 0 {
		return nil, nil
	}
	for _, path := range m.paths {
		if !strings.HasSuffix(path, "/import.yaml") {
			continue
		}
		body, _, err := m.scratch.File(ctx, m.head, path)
		if err != nil {
			return nil, fmt.Errorf("could not read %q of the recipe repository %q (%w)", path, hq.RecipeRepo, err)
		}
		hosts := append(bundle.TierHostnames(body), "")
		unplaced = slices.DeleteFunc(unplaced, func(address bundle.UnplacedAddress) bool {
			return slices.ContainsFunc(hosts, func(host string) bool { return bundle.TierHoldsValue(body, host, address.Key) })
		})
	}
	return unplaced, nil
}

// leaveForeignAddresses takes the addresses of services the project does not run out of
// inputs, or names them there where main shows another Mate runs the service.
func (m recipeMain) leaveForeignAddresses(ctx context.Context, comp *groupRecipeComposition, inputs *bundle.GroupRecipeInputs, outcome *recipeOutcome) (err error) {
	if comp.unplaced, err = m.lacking(ctx, inputs.UnplacedAddresses()); err != nil {
		return err
	}
	for _, address := range comp.unplaced {
		outcome.Warnings = append(outcome.Warnings, unplacedWords(address)+" Once it runs, the Draft whose code names the variable brings it.")
	}
	*inputs = inputs.Without(comp.unplaced)
	return m.readOtherMates(ctx, *comp, inputs)
}

// readOtherMates gives inputs what main tells of the application's other Mates:
// the services of its AI Agent tier, those a value main holds addresses, and what
// each tier lists.
func (m recipeMain) readOtherMates(ctx context.Context, comp groupRecipeComposition, inputs *bundle.GroupRecipeInputs) error {
	inputs.MainTiers = map[string][]string{}
	for _, tier := range []string{hq.RecipeTierMate, hq.RecipeTierStage, hq.RecipeTierProduction} {
		path := hq.RecipeTierPaths[tier]
		if !slices.Contains(m.paths, path) {
			continue
		}
		body, _, err := m.scratch.File(ctx, m.head, path)
		if err != nil {
			return fmt.Errorf("could not read %q of the recipe repository %q (%w)", path, hq.RecipeRepo, err)
		}
		listed := bundle.TierHostnames(body)
		if tier == hq.RecipeTierMate {
			inputs.OtherMates = slices.Clone(listed)
			// A tier this Mate wrote is composed anew, so what it lists of this project proves nothing.
			if comp.owned[path] {
				listed = slices.DeleteFunc(listed, func(host string) bool { return slices.Contains(inputs.ProjectHostnames, host) })
			}
		}
		inputs.MainTiers[path] = listed
	}
	for _, address := range inputs.UnplacedAddresses() {
		inputs.OtherMates = append(inputs.OtherMates, address.Service)
	}
	return nil
}

// unplacedWords says why no environment gets the variable yet.
func unplacedWords(address bundle.UnplacedAddress) string {
	return fmt.Sprintf("%s holds the address of %s, which this project does not run, so no environment gets it.", namedKeys([]string{address.Key}), address.Service)
}

// tellWhatItHolds gives comp the tiers of main this Mate wrote, and inputs
// what main holds of the others and what a release has created. Small
// Production writes what a release can create: a utility built from one of the
// application's repositories as HQ serves it, and what production carries
// already as written.
func (m recipeMain) tellWhatItHolds(ctx context.Context, comp *groupRecipeComposition, inputs *bundle.GroupRecipeInputs) (err error) {
	if comp.owned, err = recipeOwnedTiers(ctx, m.scratch, m.head, comp.mateID); err != nil {
		return err
	}
	if inputs.Held, err = recipeHeld(ctx, m.scratch, m.head, comp.owned, comp.tierRepo); err != nil {
		return err
	}
	inputs.ReleasedHosts, err = recipeReleasedHosts(ctx, m.scratch, m.head)
	return err
}

// buildFiles writes layout into comp's files, each import checked against the
// platform's schema.
func (c *groupRecipeComposition) buildFiles(ctx context.Context, schemas *schema.Cache, layout recipe.Layout) error {
	files, err := recipe.Build(layout)
	if err != nil {
		return fmt.Errorf("the group recipe does not compose yet (%w)", err)
	}
	validator, err := schemas.ImportValidator(ctx)
	if err != nil {
		return fmt.Errorf("the group recipe is not proposed yet (%w)", err)
	}
	for _, file := range files {
		if strings.HasSuffix(file.Path, "/import.yaml") {
			if err := bundle.ValidateGroupTier(validator, file.Path, file.Body); err != nil {
				return fmt.Errorf("the group recipe is not proposed yet (%w)", err)
			}
		}
	}
	c.validator, c.files = validator, files
	return nil
}

// recipeRequired is the required step for the tiers main (holding paths)
// lacks and layout does not compose — withheld by a part whose stage setup
// nothing tells (bundle.GroupRecipeBlockers) — none when main has them, the
// recipe composes them, or nothing names why.
func recipeRequired(inputs bundle.GroupRecipeInputs, layout recipe.Layout, paths []string) []string {
	composed := map[string]bool{}
	for _, tier := range layout.Tiers {
		composed[fmt.Sprintf("%d — %s", tier.Index, tier.Title)] = true
	}
	var withheld []string
	for _, dir := range recipeTiersLacking(paths) {
		if !composed[dir] {
			withheld = append(withheld, dir)
		}
	}
	blockers := bundle.GroupRecipeBlockers(inputs)
	if len(withheld) == 0 || len(blockers) == 0 {
		return nil
	}
	pooled := map[string]bool{}
	for _, r := range inputs.Runtimes {
		pooled[r.DevHostname] = r.DevPool
	}
	return []string{recipeRequiredStep(blockers, pooled, withheld)}
}

// openRecipeChange is the Mate's open change in the recipe repository, nil
// when none is open.
func openRecipeChange(state recipeState) *hq.MateChange {
	for i := range state.changes {
		if c := &state.changes[i]; c.State == hq.ChangeOpen {
			return c
		}
	}
	return nil
}

// A recipe pass must not open or choose a proposal using state older than
// this Mate's own write to the recipe repository.
func (t changeTarget) readRecipeState(read hq.MateRead) (recipeState, error) {
	state, err := read.State()
	if err != nil {
		return recipeState{}, err
	}
	recipe, err := recipeStateOf(state)
	if err != nil {
		return recipeState{}, err
	}
	if recipe.app != nil && t.AppID != "" && *recipe.app != t.AppID {
		return recipeState{}, fmt.Errorf("HQ holds the Mate in a different application")
	}
	return recipe, nil
}

// recipeState is the Mate's state as a recipe pass acts on it: its
// application (app, nil for none) and its recipe changes (changes), each
// read: a code Draft the recipe repository joined is none of them.
type recipeState struct {
	hq.MateState
	app     *string
	changes []hq.MateChange
}

// recipeStateOf is state as a recipe pass acts on it, or why a fact it acts
// on was not read.
func recipeStateOf(state hq.MateState) (recipeState, error) {
	app, err := state.App()
	if err != nil {
		return recipeState{}, err
	}
	touching, err := state.Changes(hq.RecipeRepo)
	if err != nil {
		return recipeState{}, fmt.Errorf("read the Mate's recipe changes: %w", err)
	}
	changes := slices.DeleteFunc(slices.Clone(touching), func(c hq.MateChange) bool { return !c.Recipe() })
	return recipeState{MateState: state, app: app, changes: changes}, nil
}

// recipeWrite is what a write to the Mate's change in the recipe repository
// did: the change that carries it (0 when none is) and the branch HQ binds it
// to, whether this call opened it, whether anything was pushed, and — when the Mate's open change there is
// another of its proposals, under another title — that change, left as it
// is: this Mate keeps one recipe proposal open at a time, its one change
// opened naming no branch — proposals touch the same tier files, so two at
// once would only conflict.
type recipeWrite struct {
	number  int
	branch  string
	created bool
	pushed  bool
	other   *otherRecipeChange
	// edited is a change whose branch holds a commit zcp did not write — the
	// Mate's agent's or a person's — and nothing was pushed onto it.
	edited bool
}

// otherRecipeChange is the Mate's open change in the recipe repository that
// a write is not for: its number and its title.
type otherRecipeChange struct {
	number int
	title  string
}

// recipeFiles answers what a proposal writes over main's tree, path to body,
// from main as the scratch fetched it (its head, and the paths it holds).
type recipeFiles func(ctx context.Context, scratch *hq.Scratch, main string, paths []string) (map[string]string, error)

// writeRecipeChange brings the Mate's change titled title in the recipe
// repository to main's tree with what files writes over it, opening the
// change when that differs from main and none is open, and pushing its
// branch forward when that differs from what zcp last pushed there. The
// branch only moves forward: a commit on its head, with main as a second
// parent once main has moved; written as main has it, the change adds
// nothing. If recipeChangeIsZcps finds someone else's edit, zcp leaves
// the branch alone (recipeWrite.edited). It also leaves an open change
// under another title alone (recipeWrite.other).
// An error reads as the line's cause.
func writeRecipeChange(ctx context.Context, comp groupRecipeComposition, open *hq.MateChange, title, message string, files recipeFiles) (recipeWrite, error) {
	hqc, scratch, main := comp.hqc, comp.scratch, comp.main
	written, err := files(ctx, scratch, main, comp.paths)
	if err != nil {
		return recipeWrite{}, err
	}
	// Validate the exact proposed bytes, including targeted splices over main,
	// before opening a change or moving its branch.
	for _, path := range slices.Sorted(maps.Keys(written)) {
		if strings.HasSuffix(path, "/import.yaml") {
			if err := bundle.ValidateGroupTier(comp.validator, path, written[path]); err != nil {
				return recipeWrite{}, fmt.Errorf("group recipe: %w", err)
			}
		}
	}
	// A tier zcp owns stays its own through zcp's own edits of it — a
	// part's, a managed service's, a scale's: its mark follows the edit.
	for path, body := range written {
		if comp.owned[path] {
			written[path] = bundle.StampTier(body, comp.mateID)
		}
	}
	tree, err := scratch.TreeWith(ctx, main, written)
	if err != nil {
		return recipeWrite{}, fmt.Errorf("could not compose the recipe's tree (%w)", err)
	}
	mainTree, err := scratch.Tree(ctx, main)
	if err != nil {
		return recipeWrite{}, fmt.Errorf("could not read %q of the recipe repository %q (%w)", hqBase, hq.RecipeRepo, err)
	}
	if open == nil && tree == mainTree {
		return recipeWrite{}, nil
	}

	write, err := ownRecipeChange(ctx, hqc, comp.stateDir, comp.appID, open, title)
	if err != nil || write.other != nil {
		return write, err
	}
	head := ""
	if !write.created {
		if head, _, err = scratch.Fetch(ctx, write.branch); err != nil {
			return recipeWrite{}, fmt.Errorf("could not read change #%d of the recipe repository %q (%w)", write.number, hq.RecipeRepo, err)
		}
	}
	if comp.onto != "" && head != comp.onto {
		return recipeWrite{}, fmt.Errorf("change #%d moved meanwhile; hand the Draft over again", write.number)
	}
	if head != "" {
		own, err := recipeChangeIsZcps(ctx, comp, write.number, head, tree, written)
		if err != nil {
			return recipeWrite{}, fmt.Errorf("could not read change #%d of the recipe repository %q (%w)", write.number, hq.RecipeRepo, err)
		}
		if !own {
			write.edited = true
			return write, nil
		}
	}
	parents, push, err := recipeParents(ctx, scratch, head, main, tree)
	if err != nil {
		return recipeWrite{}, fmt.Errorf("could not read change #%d of the recipe repository %q (%w)", write.number, hq.RecipeRepo, err)
	}
	if !push {
		// Status tracks the landing of a recovered push only if zcp already had a record.
		if pushed, ok := readRecipePushed(comp.stateDir, comp.appID, write.number); !ok || pushed != tree {
			writeRecipePushed(comp.stateDir, comp.appID, write.number, tree, ok)
		}
		return write, nil
	}
	commit, err := scratch.Commit(ctx, hq.CommitSpec{Tree: tree, Parents: parents, Message: message,
		Name: ops.DeployGitIdentity.Name, Email: ops.DeployGitIdentity.Email})
	if err != nil {
		return recipeWrite{}, fmt.Errorf("could not commit the recipe (%w)", err)
	}
	if err := scratch.Push(ctx, commit, write.branch); err != nil {
		if stop, ok := topology.HQPushStopped(err.Error()); ok {
			message := fmt.Sprintf("Could not push the recipe to change #%d of the recipe repository %q. %s. %s", write.number, hq.RecipeRepo, stop.Why, stop.Way)
			return recipeWrite{}, causedError(err, platform.ErrAPIError, message, "")
		}
		return recipeWrite{}, fmt.Errorf("could not push the recipe to change #%d of the recipe repository %q (%w)", write.number, hq.RecipeRepo, err)
	}
	writeRecipePushed(comp.stateDir, comp.appID, write.number, tree, true)
	write.pushed = true
	return write, nil
}

// ownRecipeChange is the Mate's change titled title in the recipe repository
// a write goes on: open, the Mate's open change there, when its title is
// title; opened when none is open; and the open one as the other change when
// its title is another. A write goes on the branch HQ binds the change to — a
// change handed to the Mate stays on its gone Mate's.
func ownRecipeChange(ctx context.Context, hqc hq.Client, stateDir, appID string, open *hq.MateChange, title string) (recipeWrite, error) {
	if open != nil {
		if open.Title != title {
			return recipeWrite{other: &otherRecipeChange{number: open.Number, title: open.Title}}, nil
		}
		return recipeWrite{number: open.Number, branch: open.Branch}, nil
	}
	// HQ answers an opener naming no branch with the Mate's one change opened
	// so — its default change — rather than opening a second one, so one opened
	// since the state was read is answered here, whatever its title.
	opened, err := hqc.OpenChange(ctx, hq.RecipeRepo, title, "")
	if err != nil {
		return recipeWrite{}, fmt.Errorf("could not open the Mate's change in the recipe repository %q (%w)", hq.RecipeRepo, err)
	}
	if err := recordHQChange(stateDir, appID, []string{hq.RecipeRepo}, opened.Change.Number, opened.Change.Branch, opened.Change.Title, workflow.HQChangeFromOpen); err != nil {
		return recipeWrite{}, fmt.Errorf("HQ answered recipe change #%d open, but zcp could not record it: %w", opened.Change.Number, err)
	}
	if !opened.Created && opened.Change.Title != title {
		return recipeWrite{other: &otherRecipeChange{number: opened.Change.Number, title: opened.Change.Title}}, nil
	}
	return recipeWrite{number: opened.Change.Number, branch: opened.Change.Branch, created: opened.Created}, nil
}

// recipeParents are the parents of the commit that brings the change's
// branch, at head ("" when it has none yet), to tree: main alone for a
// branch not pushed yet, none while main has no commit ("") either; head,
// and main too once main is no ancestor of it. push is false when head
// already holds tree on top of main — nothing to push.
func recipeParents(ctx context.Context, scratch *hq.Scratch, head, main, tree string) (parents []string, push bool, err error) {
	switch {
	case head == "" && main == "":
		return nil, true, nil
	case head == "":
		return []string{main}, true, nil
	}
	onMain := main == ""
	if !onMain {
		if onMain, err = scratch.IsAncestor(ctx, main, head); err != nil {
			return nil, false, err
		}
	}
	held, err := scratch.Tree(ctx, head)
	if err != nil {
		return nil, false, err
	}
	switch {
	case onMain && held == tree:
		return nil, false, nil
	case onMain:
		return []string{head}, true, nil
	}
	return []string{head, main}, true, nil
}

// recipeName names the recipe, and the stage and production projects its
// tiers create: the slug of the application's name, or its id while HQ
// names it nothing.
func recipeName(appName *string, appID string) string {
	if appName == nil || strings.TrimSpace(*appName) == "" {
		return appID
	}
	return recipeSlug(*appName)
}

// recipeSlug is main's group-slug rule (client-runtime groupRegistry.ts
// groupSlugBase): the name in lowercase ASCII letters and digits, accents
// dropped, every other run a dash; prefixed "group-" when it does not start
// with a letter, cut to 30 never ending on a dash, and "group" when under 2.
func recipeSlug(name string) string {
	const fallback, maxLen, minLen = "group", 30, 2
	var b strings.Builder
	dash := false
	for _, r := range norm.NFKD.String(name) {
		switch {
		case unicode.Is(unicode.Mn, r):
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case r >= 'A' && r <= 'Z':
			b.WriteRune(unicode.ToLower(r))
			dash = false
		case !dash:
			b.WriteByte('-')
			dash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" || slug[0] < 'a' || slug[0] > 'z' {
		slug = fallback + "-" + slug
	}
	slug = strings.TrimRight(slug[:min(len(slug), maxLen)], "-")
	if len(slug) < minLen {
		return fallback
	}
	return slug
}

// recipeEntries names what a set of recipe files adds, the way a person reads
// the recipe repository: each tier directory once, and a top-level file by
// its name.
func recipeEntries(files []recipe.File) []string {
	var entries []string
	for _, file := range files {
		entry, _, _ := strings.Cut(file.Path, "/")
		if !slices.Contains(entries, entry) {
			entries = append(entries, entry)
		}
	}
	sort.Strings(entries)
	return entries
}

// handleGroupRecipeAction routes the agent's `zerops_workflow
// action="group-recipe"` by what it names.
func handleGroupRecipeAction(
	ctx context.Context,
	client platform.Client,
	httpClient ops.HTTPDoer,
	rt runtime.Info,
	stateDir string,
	input WorkflowInput,
	schemas *schema.Cache,
) (*mcp.CallToolResult, any, error) {
	switch {
	case len(input.Keep) > 0:
		// The person's choice of the entries main and a change's branch each
		// have their own way (draft_tier_choice.go).
		return handleGroupRecipeKeep(ctx, httpClient, rt, stateDir, input.Branch, input.Keep)
	case input.Branch != "":
		// The agent's own edit of a tier main carries, on its branch
		// (hq_recipe_edit.go).
		return handleGroupRecipeEdit(ctx, httpClient, rt, stateDir, input.Branch, input.Title)
	case len(input.MateOnly) > 0:
		// The person's choice of what serves only this Mate, recorded, then
		// the recipe pass (hq_recipe_mate_only.go).
		return handleGroupRecipeMateOnly(ctx, client, httpClient, rt, stateDir, input.MateOnly, schemas)
	case input.FrontDoor != "":
		// The part people open, named in the recipe (hq_recipe_front_door.go).
		return handleGroupRecipeFrontDoor(ctx, client, httpClient, rt, stateDir, input.FrontDoor, schemas)
	case input.Scaling != "":
		// That host's scale into the tiers on main (hq_recipe_scaling.go).
		return handleGroupRecipeScaling(ctx, client, httpClient, rt, stateDir, input.Scaling, schemas)
	case input.Service != "":
		// That host's part added to or removed from the tiers on main
		// (hq_recipe_parts.go).
		return handleGroupRecipeService(ctx, client, httpClient, rt, stateDir, input.Service, schemas)
	default:
		// A2: the group's recipe outright — the same reconcile every
		// bootstrap and adopt pass runs, reported to whoever asked.
		return handleGroupRecipe(ctx, client, httpClient, rt, stateDir, schemas)
	}
}

// handleGroupRecipe is the agent's way to ask for the recipe outright
// (`zerops_workflow action="group-recipe"`). The reconcile already runs on
// every bootstrap and adopt pass and after every service change, so this
// exists for the other direction: a person says "propose the recipe now", or
// wants the change's address, without waiting for the next pass.
//
// Same code path as the reconcile — there is no second composer and no second
// idempotence rule. What differs is the reporting: a pass that changed nothing
// is silent on a bootstrap response and ANSWERS here, with the change it
// found or the fact that main already has every tier, because being asked is
// itself a reason to say where the recipe is.
func handleGroupRecipe(
	ctx context.Context,
	client platform.Client,
	httpClient ops.HTTPDoer,
	rt runtime.Info,
	stateDir string,
	schemas *schema.Cache,
) (*mcp.CallToolResult, any, error) {
	outcome := groupRecipeOutcome(ctx, client, httpClient, rt, stateDir, schemas)
	if outcome.Blocked != "" {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"The group recipe was not proposed: "+outcome.Blocked,
			"The recipe is proposed automatically once a dev pair has its repository in HQ; nothing else is blocked meanwhile.",
		), WithRecoveryStatus()), nil, nil
	}
	return jsonResult(groupRecipeAnswer(outcome)), nil, nil
}

// groupRecipeAnswer is what the agent's group-recipe answers of a pass that
// ran (outcome.Blocked empty): the change, what main carries, the warnings
// and required steps, and one message saying where the recipe is.
func groupRecipeAnswer(outcome recipeOutcome) map[string]any {
	result := map[string]any{
		"groupRepo": hq.RecipeRepo,
		"committed": outcome.Committed,
	}
	if outcome.OnMain {
		result["onMain"] = true
	}
	if outcome.Branch != "" {
		result["branch"] = outcome.Branch
	}
	if len(outcome.Proposed) > 0 {
		result["proposed"] = outcome.Proposed
	}
	if outcome.Change != 0 {
		result["change"] = outcome.Change
		result["changeUrl"] = outcome.ChangeURL
	}
	if warnings := slices.Concat(outcome.Warnings, outcome.Unread); len(warnings) > 0 {
		result["warnings"] = warnings
	}
	if len(outcome.Required) > 0 {
		result["required"] = outcome.Required
	}
	switch {
	case outcome.Line != "":
		result["message"] = strings.ToUpper(outcome.Line[:1]) + outcome.Line[1:] + "."
	case outcome.OnMain:
		result["message"] = fmt.Sprintf(
			"Main of the recipe repository %q already carries every tier of the recipe, so no tier is proposed: zcp adds only the tiers main lacks. To carry a service's scale into the tiers on main, call zerops_workflow action=\"group-recipe\" with scaling set to the service's hostname: it proposes only that service's verticalAutoscaling, floors applied, as the Mate's recipe change. To carry a managed service this project gained (a database, a cache, a storage), or a part of the app added, call it with service set to the hostname: it proposes only that service added to each tier on main, as the Mate's recipe change. A service the tiers list and this project does not run stays in them; when the person asks for it to go, the same call takes it out."+recipeEditSteer,
			hq.RecipeRepo)
	default:
		result["message"] = fmt.Sprintf(
			"What main lacks of the group recipe (%s) is already proposed; change #%d (%s) carries it.",
			strings.Join(outcome.Proposed, ", "), outcome.Change, outcome.ChangeURL)
	}
	return result
}
