package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A Mate's pairs keep their code in HQ (SPEC §3.2a): each dev/stage pair has
// a repository in the application HQ holds the Mate in, named after its dev
// hostname, and the pair's checkout descends from the repository's `main`.
// The agent works there with git through `zcp git <host>` — a branch of its
// own, pushed, landed on `main` by a person's merge. HQ makes the repository on the Mate's asking
// (ensure repo), and every Mate of the application reaches all of its
// repositories over git at `/git/<orgId>/<appId>/<repo>.git`.

// hqStateDir holds one small record per pair: what the last pass did and
// when. It exists for ONE reason — the backoff. Every other fact the pass
// needs (the repository, the branch, the change, whether git-push is
// configured) lives on the ServiceMeta, where the rest of ZCP can see it.
const hqStateDir = "hq"

// hqPairWorkingDir is where the pair's git repository is: the directory its
// dev half deploys from (ServiceMeta.WorkingDirFor) — the code volume's mount
// for a variant-B pair — else where a Zerops runtime's code lives.
func hqPairWorkingDir(m *workflow.ServiceMeta) string {
	if dir := m.WorkingDirFor(m.Hostname); dir != "" {
		return dir
	}
	return topology.CodeMountRoot
}

// hqWaitBackoff is how long a pass waits after an unproductive attempt before
// trying again, doubling to hqWaitBackoffMax. The passes that drive this step
// are agent tool calls, which can arrive in bursts, and a burst must not turn
// into a burst of HQ calls.
const (
	hqWaitBackoff    = 30 * time.Second
	hqWaitBackoffMax = 10 * time.Minute
)

// hqPairState is the per-pair record under hqStateDir.
type hqPairState struct {
	Attempts      int    `json:"attempts"`
	LastAttemptAt string `json:"lastAttemptAt"`
	LastOutcome   string `json:"lastOutcome,omitempty"`
	ProjectInput  string `json:"projectInput,omitempty"`
	BranchRefusal string `json:"branchRefusal,omitempty"`
	CheckoutState string `json:"checkoutState,omitempty"`
}

// hqCallTimeout bounds each call zcp makes to HQ's API; a 503's wait comes on
// top (hq.Client).
const hqCallTimeout = 30 * time.Second

// liveHQIdentity is this container's identity toward HQ — its origin,
// project and key — as the live env store holds it now, so a regenerated key
// is the one presented. It names no organisation.
func liveHQIdentity() hq.Identity {
	return mate.HQIdentity(mate.LiveLookup(mate.LiveEnvStorePath))
}

// hqIdentity is the identity the container rt describes presents to HQ: the
// live one (liveHQIdentity), or the one a test's container is linked to
// (runtime.Info.HQ), naming rt's organisation (runtime.Info.OrgID) for the
// clients that build repository addresses.
func hqIdentity(rt runtime.Info) hq.Identity {
	id := liveHQIdentity()
	if rt.HQ != nil {
		path := hq.MateStatePath()
		if rt.HQ.StatePath != "" {
			path = rt.HQ.StatePath
		}
		id = hq.Identity{Origin: rt.HQ.Origin, Key: rt.HQ.Key, ProjectID: rt.HQ.ProjectID,
			State: hq.NewFileMateStateSource(path, rt.HQ.ProjectID)}
	}
	id.OrgID = rt.OrgID
	return id
}

// openHQ is a client of this Mate's HQ under its project key, over
// httpClient, as the container rt presents itself (hqIdentity); its
// repository addresses name rt's organisation, and with none they report
// hq.ErrNoOrganisation. False when the container has no key, project or HQ
// origin to present.
func openHQ(httpClient ops.HTTPDoer, rt runtime.Info) (hq.Client, bool) {
	if httpClient == nil {
		return hq.Client{}, false
	}
	client, err := hq.Open(httpClient, hqIdentity(rt))
	return client, err == nil
}

// hqAddress is the address of the HQ the container rt names, "" when it
// names none: what makes a remote recognisable as this Mate's HQ
// (ops.IsHQRemote).
func hqAddress(rt runtime.Info) string {
	return hqIdentity(rt).Origin
}

// hqRepositoryActions are the public zerops_workflow actions that choose a
// pair's repository, its credential or what builds from it.
var hqRepositoryActions = map[string]bool{"git-push-setup": true, "build-integration": true}

// hqRepositoryActionsRefused says whether this runtime refuses
// hqRepositoryActions: a Mate does, wherever it runs. The refusal and
// zerops_workflow's description both read it, so the description offers
// those actions exactly where they run.
func hqRepositoryActionsRefused(rt runtime.Info) bool {
	return rt.MateEnabled
}

// hqRepositoryActionRefusal is a Mate's answer to hqRepositoryActions: in a
// Mate all three are HQ's. zcp
// wires each pair to its repository in HQ itself (wireHQPair), git reaches it
// with this Mate's own HQ credential, and Core deploys the application's environments from the repository's commits
// — so a remote, a token or a CI chosen here would only diverge from HQ's
// record. A remote of the user's own a pair already pushes to is left alone
// (hqPairNeedsRepository); this action does not move it either.
func hqRepositoryActionRefusal(action string) *mcp.CallToolResult {
	return convertError(platform.NewPlatformError(
		platform.ErrInvalidUsage,
		fmt.Sprintf("%s does not run in a Mate: each pair's repository in HQ, the credential it pushes with and what builds from it are HQ's, and nothing here chooses them.", action),
		"ZCP wires a bootstrapped pair to its repository in HQ on the next bootstrap or adopt pass; work reaches it by git from the pair's checkout through `zcp git <dev hostname>` — a branch of your own, pushed, never `main` and never forced; no token is to be asked for or made up: zcp answers HQ with this Mate's project key. A pair already pushing to a remote of the user's own keeps it; moving it is the person's call, not this action's.",
	), WithRecoveryStatus())
}

// mateRepositoryReport is what a repository pass has to say: its report
// lines, and the steps the Mate's setup is not done without (its group
// recipe that cannot be proposed, recipeOutcome.Required).
type mateRepositoryReport struct {
	lines    []string
	required []string
}

// reconcileMateRepositories runs both repository reconciles in the one order
// that works: a pair gets its repository in HQ, and only then can the group
// recipe name what builds it. Every bootstrap, adopt and develop start calls
// this — the recipe tried again on each until it composes; both halves are
// silent when there is nothing to do. Pairs an older zcp left without stages
// get them back first, so the recipe names every stage. pace is the
// repository pass's (a develop start runs it now). Inside a Mate the pass
// releases terminal changes' copies (DP-34) over projectID's lease operations
// and leaves the Mate's own
// import-files change in conflict to the recipe reconcile that follows it
// (recipeChangeTurn).
func reconcileMateRepositories(
	ctx context.Context,
	client platform.Client,
	httpClient ops.HTTPDoer,
	sshDeployer ops.SSHDeployer,
	mounter ops.Mounter,
	rt runtime.Info,
	projectID string,
	stateDir string,
	pace hqPassPace,
	schemas *schema.Cache,
) mateRepositoryReport {
	if !rt.MateEnabled {
		return mateRepositoryReport{lines: reconcileHQRepositories(ctx, client, httpClient, sshDeployer, rt, stateDir, pace)}
	}
	rebuildMateStages(ctx, httpClient, rt, stateDir, recipePairMountRoot)
	report := mateRepositoryReport{lines: reconcileHQRepositories(ctx, client, httpClient, sshDeployer, rt, stateDir, pace,
		withLeaseCompletion(leaseBranchReleaseFor(client, projectID, stateDir, mounter, sshDeployer, rt)),
		withRecipeFollowing(), withRecipeSchemas(schemas))}
	recipe := groupRecipeOutcome(ctx, client, httpClient, rt, stateDir, schemas)
	if recipe.Line != "" {
		report.lines = append(report.lines, "the group's recipe: "+recipe.Line)
	}
	report.required = recipe.Required
	return report
}

// reconcileHQRepositories gives every bootstrapped pair on this Mate its
// repository in HQ with a checkout on its `main`, and keeps every wired pair
// current: the change on record is asked what became of it, and a pair whose Mate HQ now holds in
// another application is wired there. It pushes nothing: what goes to HQ is
// the agent's git. It is a RECONCILE, not a one-shot step: it runs on every
// bootstrap, adopt and develop start, does nothing for a pair with nothing
// to do, and backs off per pair (pace).
//
// It NEVER blocks bootstrap. Every failure it can meet — a Mate not linked
// yet, HQ refusing or not answering, an SSH hiccup — leaves the pair exactly
// as it was and returns a line saying so. The next pass tries again.
//
// Returns one report line per pair that has something to say, by hostname so
// the message is stable.
func reconcileHQRepositories(
	ctx context.Context,
	client platform.Client,
	httpClient ops.HTTPDoer,
	sshDeployer ops.SSHDeployer,
	rt runtime.Info,
	stateDir string,
	pace hqPassPace,
	opts ...hqPassOption,
) []string {
	// Local mode holds no Mate and no container to push from.
	if !rt.InContainer || sshDeployer == nil {
		return nil
	}
	if !rt.MateEnabled {
		return reconcileProjectRepositories(ctx, httpClient, sshDeployer, rt, stateDir, pace)
	}
	hqc, linked := openHQ(httpClient, rt)
	if !linked {
		return nil
	}
	return reconcileHQPairs(ctx, client, httpClient, sshDeployer, rt, stateDir, hqc, pace, hqPassConfigOf(opts))
}

// leasePlacementAtStartWait bounds PlaceOlderLeasesAtStart: it waits for a
// branch only while another zcp holds that branch's leases, and a start never
// waits longer than this on it.
const leasePlacementAtStartWait = 2 * time.Second

// PlaceOlderLeasesAtStart records the HQ repository of each lease an older
// zcp recorded with its Git address alone (ops.BackfillLeaseRepositories),
// so a zcp updated mid-work describes and builds those leases' changes from
// its first tool call rather than from the next wiring pass. zcp's start runs
// it before it serves (server.New); a lease it cannot place in time stays as
// it was for the next start or wiring pass.
func PlaceOlderLeasesAtStart(ctx context.Context, rt runtime.Info, stateDir string) error {
	if !rt.InContainer || !rt.MateEnabled {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, leasePlacementAtStartWait)
	defer cancel()
	if err := ops.BackfillLeaseRepositories(ctx, stateDir, hqAddress(rt)); err != nil {
		return fmt.Errorf("HQ repositories of older leases: %w", err)
	}
	return nil
}

// reconcileHQPairs is the pairs' half of the repository pass
// (reconcileHQRepositories), with the HQ client it opened.
func reconcileHQPairs(
	ctx context.Context,
	client platform.Client,
	httpClient ops.HTTPDoer,
	sshDeployer ops.SSHDeployer,
	rt runtime.Info,
	stateDir string,
	hqc hq.Client,
	pace hqPassPace,
	cfg hqPassConfig,
) []string {
	// A meta list that cannot be read takes no pair's turn; the changes are
	// the ledger's and the leases', and still take theirs.
	metas, _ := workflow.ListServiceMetas(stateDir)
	address := hqc.Address()
	pending := make([]*workflow.ServiceMeta, 0, len(metas))
	for _, m := range metas {
		if hqPairWired(m) || hqPairGetsRepository(m, address, rt) {
			pending = append(pending, m)
		}
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].Hostname < pending[j].Hostname })

	now := time.Now().UTC()
	self, selfRead := trackedSelf(hqc)
	var report []string
	if err := ops.BackfillLeaseRepositories(ctx, stateDir, address); err != nil {
		report = append(report, "HQ repositories of older leases: "+err.Error())
	}
	for _, m := range pending {
		state := readHQPairState(stateDir, m.Hostname)
		if pace == hqPassBackedOff && !hqAttemptDue(state, now) {
			continue
		}
		// A pair another process runs git on is left to it, and no attempt
		// is recorded: it stays due for the next pass.
		release, err := workflow.LockPair(ctx, stateDir, m.Hostname, 0)
		if err != nil {
			continue
		}
		outcome, wired := passHQPair(ctx, httpClient, sshDeployer, rt, stateDir, hqc, self, address, m.Hostname)
		release()
		// The attempt is recorded even when it had nothing to say: a wired
		// pair with nothing open is the ORDINARY state, and without the
		// backoff every agent tool call would ask HQ about it.
		recordHQAttempt(stateDir, m.Hostname, state, now, outcome, wired)
		if outcome != "" {
			report = append(report, m.Hostname+": "+outcome)
		}
	}
	// The changes are the repositories', not a pair's: their turn comes once
	// a pair's turn read the Mate's state, at develop's start, or — with no
	// pair to take a turn (work only in leases) — at every pass, while a
	// wired pair, the ledger or an HQ lease names a repository. Develop's
	// start also reads with no
	// repositories, so app findings do not depend on an open change.
	changesDue := selfRead() || ((pace == hqPassNow || len(pending) == 0) && hqChangesHaveRepo(stateDir, pending))
	if changesDue || pace == hqPassNow {
		frame := self()
		if standing := frame.Standing(); standing != "" && !slices.Contains(report, standing) {
			report = append(report, standing)
		}
		if problems := workflow.RenderHQProblems(hqStateProblems(frame)); problems != "" {
			report = append(report, problems)
		}
		if problem := frame.ChangeReadError(""); frame.Kind == hq.MateHeard && problem != nil {
			report = append(report, problem.Error())
		}
		if !changesDue || !frame.Current() {
			return report
		}
		_, known := frame.App()
		if !known {
			return append(report, frame.FactError("appId").Error())
		}
		state, _ := frame.Heard()
		settled, _ := releaseSettledLeases(ctx, stateDir, frame, hqc.ReadMate, cfg.release, workflow.ProcessAlive)
		report = append(report, settled...)
		read := classicCopyRead(ctx, ops.LeaseDeps{SSH: sshDeployer, StateDir: stateDir}, rt)
		report = append(report, hqChangesPass(ctx, stateDir, state, pace == hqPassNow, read)...)
		if _, known := frame.Repos(); known {
			report = append(report, hqMirrorPass(ctx, stateDir, hqc, state, read)...)
		}
		if _, complete := frame.Changes(hq.RecipeRepo); complete {
			report = append(report, recipeChangeTurn(ctx, client, httpClient, rt, stateDir, hqc, state, cfg.recipeFollows, cfg.schemas)...)
		}
	}
	return report
}

// hqChangesHaveRepo reports whether the pass has a repository to check for
// changes. A wired pair among pending, a ledger entry or a lease with a
// recorded HQ repository supplies one.
func hqChangesHaveRepo(stateDir string, pending []*workflow.ServiceMeta) bool {
	return slices.ContainsFunc(pending, hqPairWired) || len(hqChanges(stateDir)) > 0 || len(hqLeaseBranches(stateDir)) > 0
}

// hqPassOption configures a repository pass (reconcileHQRepositories).
type hqPassOption func(*hqPassConfig)

// hqPassConfig is what a pass's options set.
type hqPassConfig struct {
	schemas *schema.Cache
	// release releases merged or dropped changes' copies once no live session
	// uses them (DP-34); nil releases none.
	release leaseBranchRelease
	// recipeFollows: the recipe reconcile runs right after the pass
	// (reconcileMateRepositories), so the pass leaves a conflicting
	// import-files change to it (recipeChangeTurn).
	recipeFollows bool
}

// withLeaseCompletion lets the Mate's repository pass release copies of
// terminal changes through the lease owner's guarded operation.
func withLeaseCompletion(release leaseBranchRelease) hqPassOption {
	return func(c *hqPassConfig) { c.release = release }
}

// withRecipeFollowing says the recipe reconcile runs right after the pass.
func withRecipeFollowing() hqPassOption {
	return func(c *hqPassConfig) { c.recipeFollows = true }
}

// hqPassConfigOf is the config opts set.
func hqPassConfigOf(opts []hqPassOption) hqPassConfig {
	var cfg hqPassConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	return cfg
}

// withRecipeSchemas shares the server schema cache with recipe conflict passes.
func withRecipeSchemas(schemas *schema.Cache) hqPassOption {
	return func(c *hqPassConfig) { c.schemas = schemas }
}

// hqPassPace is whether a pass keeps each pair's backoff.
type hqPassPace int

const (
	// hqPassBackedOff: a pair is taken only once its backoff is over — the
	// pace of passes that agent tool calls drive in bursts.
	hqPassBackedOff hqPassPace = iota
	// hqPassNow: every pair is taken — develop's start, after which the agent
	// works on the checkout.
	hqPassNow
)

// passHQPair is one pair's turn of a pass, on its record as it is once the
// pass holds its checkout: wired, or kept current.
func passHQPair(
	ctx context.Context,
	httpClient ops.HTTPDoer,
	sshDeployer ops.SSHDeployer,
	rt runtime.Info,
	stateDir string,
	hqc hq.Client,
	self func() hq.MateRead,
	address string,
	hostname string,
) (string, bool) {
	m, _ := workflow.FindServiceMeta(stateDir, hostname)
	switch {
	case hqPairGetsRepository(m, address, rt):
		// A monorepo is one repository: a dev checkout holding a wired
		// pair's repository asks HQ for no second one (hq_one_repository.go).
		if line := hqOneRepositoryRefusal(ctx, sshDeployer, rt, stateDir, m); line != "" {
			return line, false
		}
		attempt := wireHQPair(ctx, httpClient, sshDeployer, rt, stateDir, hqc, self, m, hqRepoNameOf(m))
		return attempt.line, attempt.wired
	case hqPairWired(m):
		return keepHQPairCurrent(ctx, httpClient, sshDeployer, rt, stateDir, hqc, self, m)
	}
	return "", false
}

// lazySelf reads the Mate's last-heard state at most once, when first asked:
// one read serves every pair of a pass.
func lazySelf(hqc hq.Client) func() hq.MateRead {
	var state hq.MateRead
	var read bool
	return func() hq.MateRead {
		if !read {
			state = hqc.ReadMate()
			read = true
		}
		return state
	}
}

// keepHQPairCurrent is one wired pair's turn of a pass: moved off an HQ the
// Mate no longer links to (moveFromRetiredHQ), wired again in the
// application HQ holds the Mate in now, if that moved, how its code is kept
// (recordHQOrigin), its checkout's origin on its repository in HQ
// (hqPairOrigin), and its `main` against HQ's (hqPairMain). Its repository's changes are the
// pass's turn after the pairs' (hqChangesPass). wired is whether the pass
// wired it again.
func keepHQPairCurrent(
	ctx context.Context,
	httpClient ops.HTTPDoer,
	sshDeployer ops.SSHDeployer,
	rt runtime.Info,
	stateDir string,
	hqc hq.Client,
	self func() hq.MateRead,
	m *workflow.ServiceMeta,
) (string, bool) {
	moved, _ := moveFromRetiredHQ(ctx, sshDeployer, stateDir, hqc, m)
	read := self()
	if !read.Current() {
		return joinNext(moved, read.Standing()), false
	}
	app, known := read.App()
	if !known {
		return joinNext(moved, read.FactError("appId").Error()), false
	}
	if app == nil {
		return "HQ holds this Mate in no application now, so its repository takes nothing from it — it will once the Mate is in one; nothing else is blocked.", false
	}
	if *app != m.HQ.AppID {
		attempt := wireHQPair(ctx, httpClient, sshDeployer, rt, stateDir, hqc, self, m, m.HQ.Repo)
		return attempt.line, attempt.wired
	}
	state, _ := read.Heard()
	if _, known := read.Repo(m.HQ.Repo); !known {
		return joinNext(moved, read.FactError("repos").Error()), false
	}
	recordHQOrigin(stateDir, m, state)
	lines := []string{}
	for _, line := range []string{moved, hqPairOrigin(ctx, sshDeployer, stateDir, hqc, m), hqPairMain(ctx, sshDeployer, httpClient, rt, hqc, m)} {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "; "), false
}

// hqPairMain checks a wired pair's local `main` against HQ's
// (ops.BuildMainSyncCommand): a `main` that is only zcp's empty seed is put on
// HQ's; a history of its own on HQ's unwritten root is left, with the way it
// goes in as it is; one with commits HQ's lacks is left, with the step that
// keeps them.
// "" when there is nothing to say — a check that could not run among it: the
// next pass runs it again. A container with no organisation cannot build
// HQ's address, and says so.
//
// A pair keyed by its dev pool has no checkout of its own — the pool's
// hostname answers from a random container, possibly someone's lease — so
// there is no `main` to check: each lease checks its branch out from the
// repository afresh.
func hqPairMain(ctx context.Context, sshDeployer ops.SSHDeployer, httpClient ops.HTTPDoer, rt runtime.Info, hqc hq.Client, m *workflow.ServiceMeta) string {
	if m.DevIsPool() {
		return ""
	}
	dir := hqPairWorkingDir(m)
	remote, err := hqc.RepoURL(m.HQ.AppID, m.HQ.Repo)
	if err != nil {
		return fmt.Sprintf("its %q could not be checked against HQ's: %v", hqBase, err)
	}
	relayed, err := hqRelayed(sshDeployer, httpClient, rt)
	if err != nil {
		return fmt.Sprintf("its %q could not be checked against HQ's: %v", hqBase, err)
	}
	out, err := relayed.ExecSSH(ctx, m.Hostname, ops.BuildMainSyncCommand(dir, remote))
	if err != nil {
		return ""
	}
	state, detail := ops.MainSync(string(out))
	// Its git runs in its dev service, through zcp git (docs/spec-mate.md
	// §6.8): the pair is a plain one, never a pool's.
	route := repoRoute{host: m.Hostname}
	switch state {
	case ops.MainFromSeed:
		return fmt.Sprintf("its %q held only zcp's empty seed and nothing of yours, so it is HQ's %q now (%.12s) and takes HQ's work by fast-forward", hqBase, hqBase, detail)
	case ops.MainSeedInTheWay:
		return fmt.Sprintf("its %q holds only zcp's empty seed, and files the working copy holds uncommitted stand where HQ's %q puts its own: %s, commit them on a branch of your own (%s); the next develop start then puts %q on HQ's",
			hqBase, hqBase, route.where(), route.git("checkout -b <branch>", "add -A", "commit -m '<what>'"), hqBase)
	case ops.MainFirstHistory:
		return fmt.Sprintf("its %q is this repository's first history and HQ's %q holds only its initial commit: %s, push it as it is on a branch of your own (%s) and open a draft with `zerops_workflow action=\"open-change\" branch=\"<branch>\" title=\"<what it brings in>\"`. HQ makes it %q on merge. Never merge or rebase it onto that initial commit",
			hqBase, hqBase, route.where(), route.git("checkout -b <branch> "+hqBase, "push origin <branch>"), hqBase)
	case ops.MainOwnCommits:
		return fmt.Sprintf("its %q holds %s commit(s) HQ's %q does not, and %q moves only by a merge: %s, keep them on a branch (%s), put %q on HQ's (%s), and carry what they need onto a branch cut from it with %s",
			hqBase, detail, hqBase, hqBase, route.where(), route.git("branch <name> "+hqBase), hqBase,
			route.git("checkout "+hqBase, "fetch origin", "reset --keep origin/"+hqBase), route.git("cherry-pick <commit>"))
	}
	return ""
}

// rewireHQPair runs the wiring for one pair now, outside the backoff, and
// records the attempt the way a pass does: a stand-up adopting a pair from
// the group recipe wires it at once.
func rewireHQPair(
	ctx context.Context,
	httpClient ops.HTTPDoer,
	sshDeployer ops.SSHDeployer,
	rt runtime.Info,
	stateDir string,
	hqc hq.Client,
	m *workflow.ServiceMeta,
	repoName string,
) hqWiringOutcome {
	attempt := wireHQPair(ctx, httpClient, sshDeployer, rt, stateDir, hqc, lazySelf(hqc), m, repoName)
	recordHQAttempt(stateDir, m.Hostname, readHQPairState(stateDir, m.Hostname), time.Now().UTC(), attempt.line, attempt.wired)
	return attempt
}

// recordHQAttempt writes one attempt onto the pair's backoff record. A pass
// that wired the pair starts the backoff afresh: the failures that grew it
// are over.
func recordHQAttempt(stateDir, hostname string, prior hqPairState, at time.Time, outcome string, wired bool) {
	writeHQPairState(stateDir, hostname, nextHQAttempt(prior, at, outcome, wired))
}

// nextHQAttempt is the shared pacing record for both repository modes.
func nextHQAttempt(prior hqPairState, at time.Time, outcome string, wired bool) hqPairState {
	attempts := prior.Attempts + 1
	if wired {
		attempts = 1
	}
	return hqPairState{
		Attempts:      attempts,
		LastAttemptAt: at.Format(time.RFC3339),
		LastOutcome:   outcome,
	}
}

// hqRepoNameOf is the repository a pair is wired to: the one its record
// names — a stand-up's comes from the group recipe — else its dev hostname.
func hqRepoNameOf(m *workflow.ServiceMeta) string {
	if hqPairWired(m) {
		return m.HQ.Repo
	}
	return m.Hostname
}

// hqPairWired reports whether a pair keeps its code in HQ: it has its
// repository there.
func hqPairWired(m *workflow.ServiceMeta) bool {
	return m != nil && m.HQ != nil && m.HQ.Repo != ""
}

// hqPairGetsRepository is hqPairNeedsRepository for this container: being a
// Mate (runtime.Info.MateEnabled), not holding a key or an HQ origin, is what
// makes HQ the authority (docs/spec-mate.md, "A Mate is HQ's by what it is"),
// so a pair with no HQ record is given a repository only inside a Mate. A
// container that is not a Mate takes the plain-project door
// (reconcileProjectRepositories) and never reaches this pass.
func hqPairGetsRepository(m *workflow.ServiceMeta, address string, rt runtime.Info) bool {
	return hqPairNeedsRepository(m, address) && (rt.MateEnabled || (m != nil && m.HQ != nil))
}

// hqPairNeedsRepository reports whether a pair still needs wiring. One
// repository per pair is enforced HERE, by state rather than by memory: a
// pair is wired exactly when it carries an HQ record (written last, after the
// remote and the branch) and a configured git-push, and no number of passes
// asks HQ for a second one.
//
// A remote with no HQ record may be a wiring that stopped half-way —
// git-push-setup stamps the remote before the branch step runs — and is
// retried when it is this pair's repository on this Mate's HQ (address); any
// other remote is the user's own. Deciding that before HQ is asked matters: HQ
// makes the repository it is asked for.
//
// A pool-keyed pair gets its first repository from its plan or stand-up, or
// inherits one on migration. A wired pool pair follows an application move
// through keepHQPairCurrent.
func hqPairNeedsRepository(m *workflow.ServiceMeta, address string) bool {
	if m == nil || !m.IsComplete() || m.DevIsPool() {
		return false
	}
	if hqPairWired(m) && m.GitPushState == topology.GitPushConfigured {
		return false
	}
	// A pair the user already pointed at a remote of their own is theirs.
	// ZCP does not move a working repository to HQ behind their back.
	return m.RemoteURL == "" || m.HQ != nil || hqRemoteIsThePairs(m.RemoteURL, address, m.Hostname)
}

// hqRemoteIsThePairs reports whether remote can be the repository HQ hands
// this pair: on this Mate's HQ, and named after the pair's hostname. A remote
// that fails either is one the user chose.
func hqRemoteIsThePairs(remote, address, hostname string) bool {
	if !ops.IsHQRemote(remote, address) {
		return false
	}
	u, err := url.Parse(remote)
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSuffix(path.Base(u.Path), ".git"), hostname)
}

// hqWiringOutcome is what one wiring attempt for a pair ended in.
type hqWiringOutcome struct {
	// line is the report line, "" when there is nothing worth saying.
	line string
	// wired: the pair's meta.HQ is recorded.
	wired bool
	// remedy is the one thing to do before another attempt can wire the pair
	// — a refusal of the branch step no retry changes; "" when a retry is
	// enough.
	remedy string
	// usersOwn: the pair's remote is another repository than the one HQ
	// answers with — the user's own, not a wiring to complete.
	usersOwn bool
}

// wireHQPair gives one pair its repository in HQ: the repository repoName in
// the application HQ holds the Mate in (made if new), git-push to it, the
// checkout on a `main` descending from the repository's, the HQ record, and
// the checkout's origin left on it alone (hqPairOrigin) —
// nothing builds from the repository on the Mate's side: Core deploys the
// application's environments from its commits. repoName is the pair's dev
// hostname for a pair zcp
// bootstrapped, and the repository the group's recipe names for a pair a
// stand-up adopted from it (standup.go). A pair whose Mate HQ now holds in another application
// is wired again there: the repository of the same name in the new
// application, its change in the old one left where it is. For a pool this
// only records the repository: checkouts belong to its leases.
func wireHQPair(
	ctx context.Context,
	httpClient ops.HTTPDoer,
	sshDeployer ops.SSHDeployer,
	rt runtime.Info,
	stateDir string,
	hqc hq.Client,
	self func() hq.MateRead,
	m *workflow.ServiceMeta,
	repoName string,
) hqWiringOutcome {
	if line, remedy := reservedRepository(m.Hostname, repoName); line != "" {
		return hqWiringOutcome{line: line, remedy: remedy}
	}
	callCtx, cancel := context.WithTimeout(ctx, hqCallTimeout)
	repo, err := hqc.EnsureRepo(callCtx, repoName)
	cancel()
	var refused *hq.RefusedError
	switch {
	case errors.As(err, &refused) && refused.Status == 403:
		return hqWiringOutcome{line: fmt.Sprintf("HQ refuses this Mate a repository (%s) — it gives one only to a Mate it holds in an application; nothing else is blocked.", hqRefusalWords(refused))}
	case errors.As(err, &refused):
		return hqWiringOutcome{line: fmt.Sprintf("HQ refused a repository named %q (%s) — retrying on the next pass.", repoName, hqRefusalWords(refused))}
	case err != nil:
		return hqWiringOutcome{line: fmt.Sprintf("could not reach HQ for a repository (%v) — retrying on the next pass.", err)}
	}
	remote, err := hqc.RepoURL(repo.AppID, repo.Name)
	if err != nil {
		return hqWiringOutcome{line: fmt.Sprintf("repository %q is ready in HQ but git cannot be pointed at it: %v — retrying on the next pass.", repo.Name, err)}
	}
	if !m.DevIsPool() {
		if attempt := wireHQCheckout(ctx, httpClient, sshDeployer, rt, stateDir, hqc, m, repo.Name, remote); attempt.line != "" {
			return attempt
		}
	}
	left, err := recordHQWiring(stateDir, m, repo, remote)
	if err != nil {
		return hqWiringOutcome{line: fmt.Sprintf("repository %q is wired but recording it failed (%v) — the next pass re-reads it.", repo.Name, err)}
	}
	// Wiring can keep the origin it replaced as a remote of its own. Read
	// how the code is kept so hqPairOrigin can drop a remote HQ now mirrors.
	read := self()
	if err := mateRepositoryReadError(read); err == nil && read.Current() {
		state, _ := read.Heard()
		recordHQOrigin(stateDir, m, state)
	}

	line := fmt.Sprintf("repository %q wired in HQ; work goes on branches cut from %q and lands on it by a person's merge, never by pushing %q", repo.Name, hqBase, hqBase)
	if left != 0 {
		line += fmt.Sprintf(". This Mate moved to another application, and #%d stays in the one it was opened in", left)
	}
	if kept := hqPairOrigin(ctx, sshDeployer, stateDir, hqc, m); kept != "" {
		line += "; " + kept
	}
	return hqWiringOutcome{line: line, wired: true}
}

// wireHQCheckout points a classic pair's checkout at the repository and
// puts it on a main that descends from HQ's main.
func wireHQCheckout(ctx context.Context, httpClient ops.HTTPDoer, sshDeployer ops.SSHDeployer, rt runtime.Info, stateDir string, hqc hq.Client, m *workflow.ServiceMeta, repoName, remote string) hqWiringOutcome {
	relayed, err := hqRelayed(sshDeployer, httpClient, rt)
	if err != nil {
		return hqWiringOutcome{line: fmt.Sprintf("repository %q is ready in HQ but git cannot reach it: %v — retrying on the next pass.", repoName, err)}
	}
	// A wired pair's remote on an HQ the Mate no longer links to is zcp's
	// own wiring: it moves to the current HQ first.
	if hqPairWired(m) {
		if line, moved := moveFromRetiredHQ(ctx, sshDeployer, stateDir, hqc, m); !moved {
			return hqWiringOutcome{line: line}
		}
	}
	// A remote on this Mate's HQ is ours to point again — a wiring that
	// stopped half-way, or the application the Mate left; any other one the
	// user chose, and git-push-setup would rewrite it.
	if m.RemoteURL != "" && !sameGitRepository(m.RemoteURL, remote) && !ops.IsHQRemote(m.RemoteURL, hqc.Address()) {
		return hqWiringOutcome{
			line: fmt.Sprintf("%s already pushes to %s, not to its repository %q in HQ — that remote is left as the user's own.",
				m.Hostname, topology.RedactRepoURLCredentials(m.RemoteURL), repoName),
			usersOwn: true,
		}
	}

	if line := wireHQOrigin(ctx, sshDeployer, stateDir, hqc.Address(), m, remote); line != "" {
		return hqWiringOutcome{line: fmt.Sprintf("repository %q is ready in HQ but %s — retrying on the next pass.", repoName, line)}
	}
	if line, remedy := completeShallowCheckout(ctx, sshDeployer, m); line != "" {
		return hqWiringOutcome{line: fmt.Sprintf("repository %q is ready in HQ but %s", repoName, line), remedy: remedy}
	}

	// The push source's checkout has to DESCEND from the repository's `main`:
	// the pair was git-initialised with a history of its own, and a branch
	// unrelated to `main` cannot land on it. Best-effort: a container that
	// refuses still has its repository, and the next pass tries again.
	if out, branchErr := relayed.ExecSSH(ctx, m.Hostname,
		ops.BuildBaseBranchCommand(hqPairWorkingDir(m))); branchErr != nil {
		prefix := fmt.Sprintf("repository %q is ready in HQ, but %s could not be put on %q", repoName, m.Hostname, hqBase)
		output := string(out)
		refusal := ops.BaseBranchRefusal(output)
		// The remedy's git runs in the dev service through zcp git, which
		// runs it in the checkout the record names.
		if remedy := ops.BaseBranchRefusalRemedy(refusal, ops.RemedyRunner{DevHost: m.Hostname}); remedy != "" {
			return hqWiringOutcome{
				line:   fmt.Sprintf("%s (%s): in %s's dev service, %s", prefix, refusal, m.Hostname, remedy),
				remedy: fmt.Sprintf("In %s's dev service, %s", m.Hostname, remedy),
			}
		}
		status := branchErr.Error()
		if refusal == "" {
			if detail := hqBranchDiagnostic(output, relayed.Relay.Identity.Key); detail != "" {
				status += ": " + detail
			}
		}
		return hqWiringOutcome{line: fmt.Sprintf("%s (%s) — a branch cut from it could not land on %q; retrying on the next pass.", prefix, status, hqBase)}
	}
	return hqWiringOutcome{}
}

// recordHQWiring records an available repository. A pool's delivery fields
// follow in the same write because it has no checkout to point at origin.
func recordHQWiring(stateDir string, m *workflow.ServiceMeta, repo hq.Repo, remote string) (int, error) {
	var (
		left     int
		recorded *workflow.ServiceMeta
	)
	if err := workflow.UpdateServiceMeta(stateDir, m.Hostname, func(meta *workflow.ServiceMeta) error {
		meta.HQ, left = wiredHQRecord(meta.HQ, repo)
		if meta.DevIsPool() {
			meta.GitPushState, meta.RemoteURL, meta.TrackedRef = topology.GitPushConfigured, remote, hqBase
		}
		recorded = meta
		return nil
	}); err != nil {
		return 0, fmt.Errorf("record HQ wiring: %w", err)
	}
	*m = *recorded
	return left, nil
}

var hqBranchURLAuthority = regexp.MustCompile(`(?i)https?://[^\s\p{Z}/?#<>"]*@[^\s\p{Z}/?#<>"]*`)

// hqBranchDiagnostic keeps the last non-empty line. Redaction precedes the
// cap so a cut through a URL cannot leave part of its userinfo in the report.
func hqBranchDiagnostic(output, projectKey string) string {
	output = strings.TrimSpace(output)
	start := strings.LastIndexAny(output, "\r\n\v\f\u0085\u2028\u2029") + 1
	line := strings.TrimSpace(output[start:])
	line = hqBranchURLAuthority.ReplaceAllStringFunc(line, redactHQBranchURLAuthority)
	if projectKey != "" {
		line = strings.ReplaceAll(line, projectKey, "[redacted]")
	}
	const limit = 200
	if runes := []rune(line); len(runes) > limit {
		return string(runes[:limit-1]) + "…"
	}
	return line
}

func redactHQBranchURLAuthority(authority string) string {
	scheme, rest, _ := strings.Cut(authority, "://")
	at := strings.LastIndexByte(rest, '@')
	// A malformed remote can have unescaped @ in its credential. Escape the
	// whole userinfo for the repository URL redactor, leaving only its mask.
	normalized := strings.ToLower(scheme) + "://" + url.User(rest[:at]).String() + rest[at:]
	if redacted := topology.RedactRepoURLCredentials(normalized); redacted != normalized {
		return scheme + redacted[len(scheme):]
	}
	return scheme + "://***"
}

// reservedRepository is why the pair hostname gets no repository repoName in
// HQ, with the one thing to do about it; "" when it may have one. HQ answers
// a repository named hq.RecipeRepo with the application's recipe repository,
// whoever asks, so that name is reserved here: a pair wired to it would push
// its code into the recipe.
func reservedRepository(hostname, repoName string) (line, remedy string) {
	switch {
	case strings.EqualFold(hostname, hq.RecipeRepo):
		remedy = fmt.Sprintf("Rename the service %q: %q is the application's recipe repository, so no service may be named after it.", hostname, hq.RecipeRepo)
	case strings.EqualFold(repoName, hq.RecipeRepo):
		remedy = fmt.Sprintf("Fix the recipe: its buildFromGit for %s names %q, the application's recipe repository, which builds no service.", hostname, hq.RecipeRepo)
	default:
		return "", ""
	}
	return fmt.Sprintf("%s gets no repository in HQ: %q is the application's recipe repository. %s", hostname, hq.RecipeRepo, remedy), remedy
}

// wiredHQRecord is the pair's HQ record once it is wired to repo. Wired
// again to the same repository it keeps everything else; wired to another —
// the Mate moved to another application — its change stays with the old
// application (left is the change left there, 0 for none).
func wiredHQRecord(prior *workflow.HQRepoRef, repo hq.Repo) (record *workflow.HQRepoRef, left int) {
	wiredAt := time.Now().UTC().Format(time.RFC3339)
	if prior != nil && prior.AppID == repo.AppID && prior.Repo == repo.Name {
		kept := *prior
		kept.WiredAt = wiredAt
		return &kept, 0
	}
	record = &workflow.HQRepoRef{AppID: repo.AppID, Repo: repo.Name, WiredAt: wiredAt}
	if prior != nil {
		left = prior.Change
	}
	return record, left
}

// hqRelayed runs zcp's own git against HQ in a pair's dev service as relayed
// sessions (ops.RelayedSSH): git there is answered HQ's origin with the
// Mate's project key over the session, and no credential is ever stored in
// the dev service (docs/spec-mate.md §6.8). An SSH deployer that runs no
// session with its own stdio cannot relay, and says so.
func hqRelayed(sshDeployer ops.SSHDeployer, httpClient ops.HTTPDoer, rt runtime.Info) (ops.RelayedSSH, error) {
	stdio, ok := sshDeployer.(ops.SSHStdioRunner)
	if !ok {
		return ops.RelayedSSH{}, errors.New("this zcp's ssh runs no relayed session")
	}
	return ops.RelayedSSH{SSH: stdio, Relay: ops.BrokeredGitRelay{Identity: hqIdentity(rt), HTTPClient: httpClient}}, nil
}

// wireHQOrigin points the pair's checkout's origin at its repository in HQ
// (ops.BuildGitOriginSyncCommand: the origin it replaces kept as a remote of
// its own, the persisted helper HQ's scope gets) and records the pair as
// pushing there — no token asked for, written or probed: its git reaches HQ
// through the relay alone. "" once done, else what failed.
func wireHQOrigin(ctx context.Context, sshDeployer ops.SSHDeployer, stateDir, hqURL string, m *workflow.ServiceMeta, remote string) string {
	if _, err := sshDeployer.ExecSSH(ctx, m.Hostname, ops.BuildGitOriginSyncCommand(hqPairWorkingDir(m), remote, hqURL)); err != nil {
		return withSSHStderr(fmt.Sprintf("%s's origin could not be pointed at it", m.Hostname), err)
	}
	if err := workflow.UpdateServiceMeta(stateDir, m.Hostname, func(meta *workflow.ServiceMeta) error {
		meta.GitPushState, meta.RemoteURL, meta.TrackedRef = topology.GitPushConfigured, remote, hqBase
		return nil
	}); err != nil {
		return fmt.Sprintf("recording %s as pushing to it failed (%v)", m.Hostname, err)
	}
	m.GitPushState, m.RemoteURL, m.TrackedRef = topology.GitPushConfigured, remote, hqBase
	return ""
}

// completeShallowCheckout completes a shallow checkout before its history goes
// to HQ, whose receive-pack refuses a shallow push, so every repository in HQ
// stays complete. A dev service that deploys `./` from a recipe holds the
// Zerops build's depth-1 clone; the history it lacks is only where it was
// cloned from, the origin wireHQOrigin kept as ops.KeptOriginRemote — HQ, its
// origin now, has none of it. "" once the checkout is complete; else what
// failed, and the remedy when no retry changes it.
func completeShallowCheckout(ctx context.Context, sshDeployer ops.SSHDeployer, m *workflow.ServiceMeta) (line, remedy string) {
	out, err := sshDeployer.ExecSSHStdin(ctx, m.Hostname,
		ops.BuildGitShallowFixCommand(hqPairWorkingDir(m), ops.KeptOriginRemote), ops.GitTokenInput(""))
	if err != nil {
		return withSSHStderr(fmt.Sprintf("whether %s's checkout is a complete clone could not be read", m.Hostname), err) + " — retrying on the next pass.", ""
	}
	rest, failed := strings.CutPrefix(strings.TrimSpace(string(out)), "ZCP_UNSHALLOW_FAIL")
	if !failed {
		return "", ""
	}
	source := topology.RedactRepoURLCredentials(strings.TrimSpace(rest))
	var step string
	if source == "" {
		step = fmt.Sprintf("name the repository it was cloned from: `zcp git %s remote add %s <its URL>`, and the next pass completes the clone from it", m.Hostname, ops.KeptOriginRemote)
	} else {
		step = fmt.Sprintf("complete the clone from where it came: `zcp git %s fetch --unshallow %s` (%s)", m.Hostname, ops.KeptOriginRemote, source)
	}
	return fmt.Sprintf("%s's checkout is a shallow clone whose history could not be completed from %s, and HQ refuses a shallow push: in %s's dev service, %s",
			m.Hostname, ops.KeptOriginRemote, m.Hostname, step),
		fmt.Sprintf("In %s's dev service, %s.", m.Hostname, step)
}

// hqRefusalWords is HQ's refusal as a line names it: its reason, or its code.
func hqRefusalWords(refused *hq.RefusedError) string {
	if refused.Reason != "" {
		return refused.Reason
	}
	if refused.Code != "" {
		return refused.Code
	}
	return fmt.Sprintf("status %d", refused.Status)
}

// hqAttemptDue applies the backoff: the first pass always runs, and each
// unproductive one pushes the next further out, capped.
func hqAttemptDue(state hqPairState, now time.Time) bool {
	if state.Attempts == 0 || state.LastAttemptAt == "" {
		return true
	}
	last, err := time.Parse(time.RFC3339, state.LastAttemptAt)
	if err != nil {
		return true
	}
	wait := hqWaitBackoff << min(state.Attempts-1, 16)
	if wait > hqWaitBackoffMax || wait <= 0 {
		wait = hqWaitBackoffMax
	}
	return !now.Before(last.Add(wait))
}

func hqPairStatePath(stateDir, hostname string) string {
	return filepath.Join(stateDir, hqStateDir, hostname+".json")
}

// readHQPairState returns the zero state for anything unreadable — a missing
// or corrupt record must make the step RUN, never skip.
func readHQPairState(stateDir, hostname string) hqPairState {
	data, err := os.ReadFile(hqPairStatePath(stateDir, hostname))
	if err != nil {
		return hqPairState{}
	}
	var state hqPairState
	if json.Unmarshal(data, &state) != nil {
		return hqPairState{}
	}
	return state
}

// writeHQPairState records the attempt. Best-effort: a failure to write the
// backoff record costs one extra pass, never a failed bootstrap, so it goes
// to stderr and nowhere else.
func writeHQPairState(stateDir, hostname string, state hqPairState) {
	dir := filepath.Join(stateDir, hqStateDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: hq state dir: %v\n", err)
		return
	}
	data, err := json.Marshal(state)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zcp: hq state encode: %v\n", err)
		return
	}
	if err := os.WriteFile(hqPairStatePath(stateDir, hostname), data, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: hq state write: %v\n", err)
	}
}

// forgetHQPairState removes hostname's record: a deleted service's backoff
// must not outlive it.
func forgetHQPairState(stateDir, hostname string) error {
	if err := os.Remove(hqPairStatePath(stateDir, hostname)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove hq state %s: %w", hostname, err)
	}
	return nil
}

// appendRepositoryReport folds the reconcile's report into a bootstrap
// response: its lines into the message, and each required step into
// Required and the message's own sentence — a stand-up is not done while
// one stands. Separate from the reconcile so the reconcile stays a pure
// "what happened" reporter with no opinion about where it is rendered.
func appendRepositoryReport(resp *workflow.BootstrapResponse, report mateRepositoryReport) {
	if resp == nil {
		return
	}
	if len(report.lines) > 0 {
		resp.Message += " HQ — " + strings.Join(report.lines, "; ") + "."
	}
	if len(report.required) > 0 {
		resp.Required = append(resp.Required, report.required...)
		resp.Message += " " + requiredSentence(report.required)
	}
}

// withRepositoryReport adds the reconcile's report to a tool result: its
// lines as one more text block, each required step as one of its own; a
// result with nothing to add is returned as it is.
func withRepositoryReport(result *mcp.CallToolResult, report mateRepositoryReport) *mcp.CallToolResult {
	if result == nil {
		return result
	}
	if len(report.lines) > 0 {
		result.Content = append(result.Content, &mcp.TextContent{Text: "HQ — " + strings.Join(report.lines, "; ") + "."})
	}
	if len(report.required) > 0 {
		result.Content = append(result.Content, &mcp.TextContent{Text: requiredSentence(report.required)})
	}
	return result
}

// requiredSentence says the steps the Mate's setup is not done without.
func requiredSentence(required []string) string {
	return "REQUIRED before this Mate's setup is done — " + strings.Join(required, " — ")
}

// sameGitRepository reports whether two remote URLs name one repository:
// credentials, a trailing slash or ".git" and the host's case aside.
func sameGitRepository(a, b string) bool {
	return canonicalGitRepository(a) == canonicalGitRepository(b)
}

func canonicalGitRepository(remote string) string {
	remote = topology.CanonicalRepoURL(remote)
	if u, err := url.Parse(remote); err == nil && u.Host != "" {
		u.User = nil
		u.Host = strings.ToLower(u.Host)
		return u.String()
	}
	return remote
}
