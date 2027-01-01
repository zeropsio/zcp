package tools

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// releaseTagRe matches the semver release tags the production pipeline's
// default tag regex (`^v\d+\.\d+\.\d+$`) consumes.
var releaseTagRe = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)$`)

// releaseTagTrigger is releaseTagRe in GitHub's filter syntax, where + repeats
// and a dot is a dot: a release candidate (v1.2.3-rc.1) starts no build.
const releaseTagTrigger = "v[0-9]+.[0-9]+.[0-9]+"

// releaseFirstVersion seeds the suggestion on a tag-less repo.
const releaseFirstVersion = "v1.0.0"

// handleRelease hands a release to the person in a Mate — and for a pair
// whose HQ repository is on record — before any source preflight. Otherwise
// it is the source-side release act (spec-git-delivery-target
// §7, a maintainer's "ten člověk řekne, že chce release"): verify the working
// tree is clean and HEAD is on the remote (the P-LP-11 read, reused),
// derive the next semver from the remote's existing v* tags, and — once
// the user confirmed a version and commit — tag that commit and
// push it. The tag fires whichever production pipeline exists (the
// launch-emitted Actions tag workflow or the dashboard TAG integration).
//
// This is a SOURCE-repo act: same trust surface as every other push —
// ZCP's zero-standing-prod-access model is untouched (no prod credential
// is involved; the platform/CI consumes the tag).
//
// Two-call narrowing: without releaseVersion the handler returns
// status="release-prompt" carrying the freshness evidence + suggested
// next version. Confirmation requires releaseVersion and releaseCommit.
//
// A pair keyed by its dev pool has no checkout: its release tags the
// origin's tracked tip itself (releasePoolPart, docs/spec-workflows.md
// §10 P-LP-21), through client and projectID for the pool's GIT_TOKEN.
//
//nolint:maintidx // one release from its questions to its tag, each refusal in the order a person meets it.
func handleRelease(
	ctx context.Context,
	client platform.Client,
	projectID string,
	sshDeployer ops.SSHDeployer,
	input WorkflowInput,
	stateDir string,
	rt runtime.Info,
) (*mcp.CallToolResult, any, error) {
	if rt.MateEnabled {
		return hqReleaseHandoff(rt, stateDir), nil, nil
	}
	if input.Service == "" {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"service is required for action=release",
			"Pass service=<push-source hostname> (the pair whose repo feeds production)."), WithRecoveryStatus()), nil, nil
	}
	meta, err := workflow.FindServiceMeta(stateDir, input.Service)
	// A recorded HQ repository stays HQ's outside a Mate too.
	if hqPairWired(meta) {
		return hqReleaseHandoff(rt, stateDir), nil, nil
	}
	//nolint:nilerr // meta read failures surface as the structured adopt-required tool result, not a Go error (MCP contract)
	if err != nil || meta == nil || !meta.IsComplete() {
		return convertError(platform.NewPlatformError(
			platform.ErrAdoptRequired,
			fmt.Sprintf("Service %q is not bootstrapped", input.Service),
			"Run bootstrap first: zerops_workflow action=\"start\" workflow=\"bootstrap\" route=\"adopt\""), WithRecoveryStatus()), nil, nil
	}
	// A pair keyed by its dev pool has no checkout to read the pushed HEAD
	// from or tag (docs/spec-workflows.md §13 PM-10): its release tags the
	// origin's tracked tip, never the pool (§10 P-LP-21).
	if meta.DevIsPool() {
		return releasePoolPart(ctx, poolPartOriginDeps{client: client, rt: rt, projectID: projectID}, meta, input), nil, nil
	}
	if meta.GitPushState != topology.GitPushConfigured {
		return convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			fmt.Sprintf("release needs the repo as source of truth — git-push is not configured for %q", input.Service),
			fmt.Sprintf("Run zerops_workflow action=\"git-push-setup\" service=%q first; a release tags the PUSHED state.", meta.Hostname),
		), WithRecoveryStatus()), nil, nil
	}

	// Freshness evidence — the P-LP-11 read, reused verbatim: the tag must
	// name exactly the pushed state the production pipeline will build.
	proof, proofErr := launchPushProofReader(ctx, sshDeployer, rt, meta.Hostname, meta.RemoteURL, launchPushProofRef(meta))
	if proofErr != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrSSHDeployFailed,
			fmt.Sprintf("release: could not VERIFY source freshness on %q (read failed: %v) — this is a transport problem, not a state problem", meta.Hostname, proofErr),
			"Retry once SSH/exec is healthy; do not tag unverified state.",
		), WithRecoveryStatus()), nil, nil
	}
	switch {
	case proof.DirtyTree:
		return convertError(platform.NewPlatformError(
			platform.ErrPreflightFailed,
			fmt.Sprintf("release refused: %q has uncommitted changes — a release tags the pushed HEAD, and the tree differs from it", meta.Hostname),
			fmt.Sprintf("Commit, then deliver via push first: zerops_deploy targetService=%q strategy=\"git-push\". Re-call action=\"release\" once green.", meta.Hostname),
		), WithRecoveryStatus()), nil, nil
	case proof.LocalHead == "" || proof.RemoteHead == "" || proof.LocalHead != proof.RemoteHead:
		return convertError(platform.NewPlatformError(
			platform.ErrPreflightFailed,
			fmt.Sprintf("release refused: HEAD on %q is not the remote HEAD (local=%s remote=%s) — production would build different code than you release", meta.Hostname, shortSHA(proof.LocalHead), shortSHA(proof.RemoteHead)),
			fmt.Sprintf("Push first: zerops_deploy targetService=%q strategy=\"git-push\", then re-call action=\"release\".", meta.Hostname),
		), WithRecoveryStatus()), nil, nil
	}

	// The tags are read where the tag goes: an address the checkout's own
	// credential does not reach would list none.
	remote := meta.RemoteURL
	if rt.InContainer && sshDeployer != nil {
		named := checkoutRemoteFor(ctx, sshDeployer, meta.Hostname, "/var/www", meta.RemoteURL)
		remote = checkoutPushRemoteFor(ctx, sshDeployer, meta.Hostname, "/var/www", named, meta.RemoteURL)
	}
	remoteTags, existing, suggestion := releaseTagSuggestion(ctx, sshDeployer, rt, meta.Hostname, remote)

	if input.ReleaseVersion == "" {
		return jsonResult(map[string]any{
			"status":           "release-prompt",
			"service":          meta.Hostname,
			"head":             proof.LocalHead,
			"existingTags":     existing,
			"suggestedVersion": suggestion,
			"pipeline":         releasePipelineNote(meta),
			"nextStep":         fmt.Sprintf("Confirm the version and commit with the user, then call zerops_workflow action=\"release\" service=%q releaseVersion=%q releaseCommit=%q. Pushing the tag starts the production pipeline.", meta.Hostname, suggestion, proof.LocalHead),
		}), nil, nil
	}

	version := strings.TrimSpace(input.ReleaseVersion)
	if !releaseTagRe.MatchString(version) {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("releaseVersion %q does not match the production pipeline's tag shape (vMAJOR.MINOR.PATCH)", version),
			fmt.Sprintf("Pass e.g. releaseVersion=%q — the default pipeline tag regex is ^v\\d+\\.\\d+\\.\\d+$.", suggestion),
		), WithRecoveryStatus()), nil, nil
	}
	tagExists := func(next string) *mcp.CallToolResult {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("release tag %q already exists on the remote", version),
			fmt.Sprintf("Pick the next free version (suggested %q).", next),
		), WithRecoveryStatus())
	}
	if slices.Contains(remoteTags, version) {
		return tagExists(suggestion), nil, nil
	}
	commit := strings.TrimSpace(input.ReleaseCommit)
	if commit == "" {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"releaseCommit is required with releaseVersion",
			"Request a release prompt without a version. Confirm the version and full commit with the user, then send both.",
		), WithRecoveryStatus()), nil, nil
	}
	if commit != proof.LocalHead {
		return convertError(platform.NewPlatformError(
			platform.ErrPreflightFailed,
			fmt.Sprintf("release refused: HEAD on %q is %s, not releaseCommit %s", meta.Hostname, proof.LocalHead, commit),
			fmt.Sprintf("Nothing was tagged. Call zerops_workflow action=\"release\" service=%q without a version, then confirm the new commit and its version with the user.", meta.Hostname),
		), WithRecoveryStatus()), nil, nil
	}

	if !rt.InContainer {
		ref := "refs/tags/" + version
		// origin can push elsewhere than it fetches from (remote.origin.pushurl).
		to := configuredRemote
		if !originPushesOnlyTo(localGitRunner(ctx, ""), meta.RemoteURL) {
			to = ops.ShellQuote(meta.RemoteURL)
		}
		push := "git push --no-follow-tags " + to + " " + ops.ShellQuote(ref+":"+ref)
		if slices.Contains(existing, version) {
			held, err := runGit(ctx, "", "rev-parse", "--verify", ref+"^{commit}")
			fix := fmt.Sprintf("Could not confirm that the local tag points to %s. Choose another version such as %s.", commit, suggestion)
			if err == nil && strings.TrimSpace(held) == commit {
				fix = "The tag points to the confirmed commit. To publish it, run " + push
			}
			return convertError(platform.NewPlatformError(
				platform.ErrInvalidParameter,
				fmt.Sprintf("release tag %q already exists locally", version), fix,
			), WithRecoveryStatus()), nil, nil
		}
		return convertError(platform.NewPlatformError(
			platform.ErrNotImplemented,
			"action=release runs the tag push on the container push source; in local mode tag from your own shell",
			"Run locally: git tag -a "+ops.ShellQuote(version)+" -m "+ops.ShellQuote("release "+version)+" "+ops.ShellQuote(proof.LocalHead)+" && "+push,
		), WithRecoveryStatus()), nil, nil
	}
	tagCmd := ops.BuildGitTagPushCommand("/var/www", remote, version, proof.LocalHead)
	pushed, tagErr := sshDeployer.ExecSSH(ctx, meta.Hostname, tagCmd)
	if tagErr != nil {
		if ops.GitTagPushRefused(string(pushed), version) {
			return convertError(platform.NewPlatformError(
				platform.ErrSSHDeployFailed,
				withSSHStderr(fmt.Sprintf("release: tag push %s from %q failed", version, meta.Hostname), tagErr),
				"Nothing fired — the tag did not reach the remote. Fix the named cause and re-call.",
			), WithRecoveryStatus()), nil, nil
		}
		listed, readErr := sshDeployer.ExecSSH(ctx, meta.Hostname, ops.BuildGitTagReadCommand("/var/www", remote, version))
		held := ops.GitTagCommit(string(listed), version)
		switch {
		case readErr == nil && held == proof.LocalHead:
			// The remote took the tag and only its answer was lost.
		case readErr == nil && held != "":
			_, next := releaseNextVersion(append(existing, version))
			return tagExists(next), nil, nil
		default:
			return convertError(platform.NewPlatformError(
				platform.ErrSSHDeployFailed,
				withSSHStderr(fmt.Sprintf("release: zcp does not know whether tag %s from %q reached the remote", version, meta.Hostname), tagErr),
				releaseUnknownFix(version, proof.LocalHead),
			), WithRecoveryStatus()), nil, nil
		}
	}

	// The tags could not be listed, and the remote held this one already:
	// nothing moved there, so no pipeline fired.
	if ops.GitTagPushUnchanged(string(pushed), version) {
		_, next := releaseNextVersion([]string{version})
		return tagExists(next), nil, nil
	}

	return jsonResult(map[string]any{
		"status":   "released",
		"service":  meta.Hostname,
		"version":  version,
		"head":     shortSHA(proof.LocalHead),
		"pipeline": releasePipelineNote(meta),
		"nextStep": "The tag is on the remote and the production pipeline owns the rest. ZCP holds no production access — confirm the deploy in the production dashboard (or the repo's Actions runs for the tag workflow), then smoke-test.",
	}), nil, nil
}

// releaseUnknownFix is what the agent does about a tag push whose answer was
// lost. A second push of the same version on the same commit releases nothing
// twice; another version would.
func releaseUnknownFix(version, commit string) string {
	return fmt.Sprintf("The tag may be on the remote or still arrive there, and then the production pipeline runs. Call again with releaseVersion=%q releaseCommit=%q and take no other version yet. If the answer is that the tag already exists, read its commit with git ls-remote --tags: on %s this release went out, on another commit it did not.", version, commit, shortSHA(commit))
}

// releasePoolPart is the release of a pair keyed by its dev pool
// (docs/spec-workflows.md §10 P-LP-21), from either hostname: the pair has no
// checkout, so the release tags the origin's tracked tip itself — the commit
// launch reads (P-LP-20), pushed by definition, so the clean-tree and
// pushed-head proof a checkout needs has nothing to prove. The same two
// calls as every release: release-prompt names the tip — its full commit —
// the origin's release tags and the next version; the re-call carries that
// commit back (releaseCommit) with releaseVersion, and the tag is made on it
// only while it is still the tip: a lease may push in between, and a moved
// tip is refused naming both, nothing tagged. Everything runs in a scratch
// repository of zcp's own with the pool's GIT_TOKEN in git's environment
// alone; nothing reaches the pool, a lease or the stage.
func releasePoolPart(ctx context.Context, deps poolPartOriginDeps, meta *workflow.ServiceMeta, input WorkflowInput) *mcp.CallToolResult {
	ref := launchPushProofRef(meta)
	remote := strings.TrimSpace(meta.RemoteURL)
	refuse := func(said, fix string) *mcp.CallToolResult {
		e := &poolPartOriginError{pool: meta.Hostname, origin: remote, ref: ref, said: said, fix: fix}
		return convertError(platform.NewPlatformError(platform.ErrPreflightFailed, "release did not run: "+e.Error(), ""), WithRecoveryStatus())
	}
	if remote == "" || meta.GitPushState != topology.GitPushConfigured {
		return refuse(fmt.Sprintf("the pair records no configured origin (git-push %q)", meta.GitPushState),
			"A pool-keyed pair keeps the origin its dev service pushed to, and git-push-setup refuses the pair: there is no origin to tag until one is recorded.")
	}
	readFix := fmt.Sprintf("Make the origin readable from this container: reachable, and readable with the person's GIT_TOKEN on the pool %q — a credential the person gives, never one zcp writes or asks for in the conversation. Then call again.", meta.Hostname)
	token, how := poolGitTokenFor(ctx, deps, meta)
	names, err := ops.ReadOriginTags(ctx, remote, "v*", token)
	if err != nil {
		return refuse(fmt.Sprintf("%v (%s)", err, how), readFix)
	}
	existing, suggestion := releaseNextVersion(names)
	pipeline := releasePipelineNote(meta)

	if input.ReleaseVersion == "" {
		tip, err := readPoolPartOrigin(ctx, deps, meta)
		if err != nil {
			return convertError(platform.NewPlatformError(platform.ErrPreflightFailed, "release did not run: "+err.Error(), ""), WithRecoveryStatus())
		}
		return jsonResult(map[string]any{
			"status":           "release-prompt",
			"service":          input.Service,
			"devPool":          meta.Hostname,
			"origin":           remote,
			"ref":              tip.Ref,
			"head":             shortSHA(tip.CommitSHA),
			"commit":           tip.CommitSHA,
			"existingTags":     existing,
			"suggestedVersion": suggestion,
			"pipeline":         pipeline,
			"nextStep":         fmt.Sprintf("Confirm the version with the user (suggested %q), then re-call: zerops_workflow action=\"release\" service=%q releaseVersion=%q releaseCommit=%q. The tag is created on that commit of the origin's %s — the part's dev half is the dev pool %q, which holds no checkout — only while it is still the tip, and fires the production pipeline.", suggestion, input.Service, suggestion, tip.CommitSHA, tip.Ref, meta.Hostname),
		})
	}
	commit := strings.TrimSpace(input.ReleaseCommit)
	if commit == "" {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"releaseCommit is required to release a pair keyed by its dev pool: the tag is made on the commit the release-prompt showed, never on whatever the origin's tip is by then",
			fmt.Sprintf("Call zerops_workflow action=\"release\" service=%q first, confirm its version and commit with the user, then re-call with releaseVersion and releaseCommit set to its commit.", input.Service),
		), WithRecoveryStatus())
	}

	version := strings.TrimSpace(input.ReleaseVersion)
	if !releaseTagRe.MatchString(version) {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("releaseVersion %q does not match the production pipeline's tag shape (vMAJOR.MINOR.PATCH)", version),
			fmt.Sprintf("Pass e.g. releaseVersion=%q — the default pipeline tag regex is ^v\\d+\\.\\d+\\.\\d+$.", suggestion),
		), WithRecoveryStatus())
	}
	if slices.Contains(existing, version) {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("release tag %q already exists on the origin", version),
			fmt.Sprintf("Pick the next free version (suggested %q).", suggestion),
		), WithRecoveryStatus())
	}
	tip, err := ops.TagOriginTip(ctx, remote, ref, commit, version, "release "+version, token)
	switch {
	case errors.Is(err, ops.ErrOriginTipMoved):
		return refuse(fmt.Sprintf("%v (%s)", err, how),
			fmt.Sprintf("Nothing was tagged. Something was pushed to %s since the prompt; call zerops_workflow action=\"release\" service=%q again, confirm the new tip with the user, then release it.", ref, input.Service))
	case errors.Is(err, ops.ErrOriginTagExists):
		_, next := releaseNextVersion(append(existing, version))
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("release tag %q already exists on the origin", version),
			fmt.Sprintf("Pick the next free version (suggested %q).", next),
		), WithRecoveryStatus())
	case errors.Is(err, ops.ErrOriginTagUnknown):
		return convertError(platform.NewPlatformError(
			platform.ErrPreflightFailed,
			fmt.Sprintf("release: zcp does not know whether tag %s reached the origin: %v (%s)", version, err, how),
			releaseUnknownFix(version, commit),
		), WithRecoveryStatus())
	case errors.Is(err, ops.ErrOriginRefMissing):
		return refuse(fmt.Sprintf("%v (%s)", err, how),
			fmt.Sprintf("Push %s to the origin from a lease of the pool (zerops_lease action=\"acquire\" pool=%q branch=\"<your branch>\"), then call again.", poolPartRefWords(ref), meta.Hostname))
	case err != nil:
		return refuse(fmt.Sprintf("%v (%s)", err, how),
			fmt.Sprintf("Nothing fired — the tag did not reach the origin. The person's GIT_TOKEN on the pool %q must be able to push tags to it; fix the named cause and re-call.", meta.Hostname))
	}
	return jsonResult(map[string]any{
		"status":   "released",
		"service":  input.Service,
		"devPool":  meta.Hostname,
		"version":  version,
		"ref":      tip.Ref,
		"head":     shortSHA(tip.CommitSHA),
		"pipeline": pipeline,
		"nextStep": "The tag is on the origin and the production pipeline owns the rest. ZCP holds no production access — confirm the deploy in the production dashboard (or the repo's Actions runs for the tag workflow), then smoke-test.",
	})
}

// hqReleaseHandoff ends the agent's release request visibly. A Mate cannot
// push release tags; Core makes the application's release for the person.
// A Mate asks for it with zerops_propose_release and reads how it ended with
// zerops_observe, which only a Mate has. A release takes main only, so the
// handoff names the open changes the ledger keeps as not in it
// (releaseOpenChangesWords). In an application that limits who merges, the
// same people release: the handoff names who releases as that, never as the
// person, and adds the rule (mergeLimitedRule). Where production runs outside
// Mate no release can be made there, and the handoff says that alone.
func hqReleaseHandoff(rt runtime.Info, stateDir string) *mcp.CallToolResult {
	pipeline := "HQ Core delivers each approved release to the application's production. Production setup and release readiness are read in Mate."
	nextStep := "Tell the person: they release in Mate, from this conversation."
	releases := "they release"
	if rt.InContainer && rt.MateEnabled {
		read := hqIdentity(rt).ReadMate(hq.MatePartApp)
		if state, err := read.State(); err == nil && runsOutside(state) {
			return jsonResult(map[string]string{
				"status":   "release-person-required",
				"message":  sentenceOf(productionRunsOutside),
				"nextStep": "Propose no release: Mate releases nothing there, and nothing has been released by this tool. " + ops.OutsideRelease,
			})
		}
		guide := mergeGuidanceOf(read)
		pipeline = "HQ Core delivers each approved release to production. It first creates missing services that production's setup lists. " +
			"Once " + guide.who() + " releases, " + ops.ReleaseOutcomeNote
		nextStep = "Propose it: zerops_propose_release reason=\"<why now, in one line>\" puts a card in this conversation where " + guide.who() + " reviews what goes out and releases with their own access; it says so when nothing waits."
		if guide.limited || !guide.known {
			nextStep += guide.note()
			releases = guide.who() + " releases"
		} else {
			nextStep += " They can also release in Mate themselves." + guide.note()
		}
	}
	answer := map[string]string{
		"status":   "release-person-required",
		"message":  "A release is a person's action in Mate. HQ Core creates the application's release; this tool cannot push release tags to HQ.",
		"pipeline": pipeline,
		"nextStep": nextStep + " While the application has no production, " + ops.FirstRelease + ". With a production, Mate shows what goes out and the version before " + releases + " it. If something blocks it, Mate names what needs doing first. Nothing has been released by this tool. Once it is live, Mate tells you production's address: from then on that is the app, and yours is only their preview.",
	}
	if open := releaseOpenChangesWords(rt, stateDir); open != "" {
		answer["openChanges"] = open
	}
	return jsonResult(answer)
}

// Only the remote list proves publication. The version suggestion also
// accounts for names that the local checkout already holds.
func releaseTagSuggestion(ctx context.Context, sshDeployer ops.SSHDeployer, rt runtime.Info, hostname, remote string) ([]string, []string, string) {
	if !rt.InContainer {
		return localReleaseTagSuggestion(ctx, remote)
	}
	if sshDeployer == nil {
		return nil, nil, releaseFirstVersion
	}
	out, err := sshDeployer.ExecSSH(ctx, hostname, "cd /var/www && "+ops.BuildGitTagListCommand(remote))
	if err != nil {
		return nil, nil, releaseFirstVersion
	}
	tags, next := releaseNextVersion(listedTagNames(string(out)))
	return tags, tags, next
}

// localReleaseTagSuggestion is releaseTagSuggestion for the checkout zcp runs
// in. It takes the checkout's own tags too, because the person's git tag
// refuses a name already there; what it cannot read lists none.
func localReleaseTagSuggestion(ctx context.Context, remote string) ([]string, []string, string) {
	origin, _ := readLocalGitRemote(ctx, "")
	noPrompt := []string{"GIT_TERMINAL_PROMPT=0", "GIT_SSH_COMMAND=ssh -o BatchMode=yes"}
	listed, err := runGitWithEnv(ctx, "", noPrompt, "ls-remote", "--tags", gitRemoteFor(origin, remote), "v*")
	var remoteTags []string
	if err == nil {
		remoteTags = listedTagNames(listed)
	}
	names := slices.Clone(remoteTags)
	if own, err := runGit(ctx, "", "tag", "--list", "v*"); err == nil {
		names = append(names, strings.Fields(own)...)
	}
	existing, next := releaseNextVersion(names)
	return remoteTags, existing, next
}

// listedTagNames are the tags of a git ls-remote --tags output, an annotated
// one named twice.
func listedTagNames(out string) []string {
	var names []string
	for line := range strings.SplitSeq(out, "\n") {
		if _, name, ok := strings.Cut(line, "refs/tags/"); ok {
			names = append(names, strings.TrimSuffix(strings.TrimSpace(name), "^{}"))
		}
	}
	return names
}

// releaseNextVersion keeps the release tags among names — the shape the
// production pipeline's tag regex takes — sorted and each once, and suggests
// the next patch bump of the highest, releaseFirstVersion with none.
func releaseNextVersion(names []string) ([]string, string) {
	var tags []string
	best := [3]int{}
	found := false
	for _, tag := range names {
		m := releaseTagRe.FindStringSubmatch(tag)
		if m == nil {
			continue
		}
		tags = append(tags, tag)
		maj, _ := strconv.Atoi(m[1])
		minor, _ := strconv.Atoi(m[2])
		patch, _ := strconv.Atoi(m[3])
		cur := [3]int{maj, minor, patch}
		if !found || semverGreater(cur, best) {
			best = cur
			found = true
		}
	}
	sort.Strings(tags)
	tags = dedupSortedStrings(tags)
	if !found {
		return tags, releaseFirstVersion
	}
	return tags, fmt.Sprintf("v%d.%d.%d", best[0], best[1], best[2]+1)
}

func semverGreater(a, b [3]int) bool {
	if a[0] != b[0] {
		return a[0] > b[0]
	}
	if a[1] != b[1] {
		return a[1] > b[1]
	}
	return a[2] > b[2]
}

func dedupSortedStrings(in []string) []string {
	out := in[:0]
	var prev string
	for i, s := range in {
		if i == 0 || s != prev {
			out = append(out, s)
		}
		prev = s
	}
	return out
}

// releasePipelineNote names what the tag will fire, derived from the
// recorded state — never a guess presented as fact.
func releasePipelineNote(meta *workflow.ServiceMeta) string {
	if len(meta.ProdLaunches) == 0 {
		return "No production launch is recorded for this pair — the tag lands on the remote, but a production pipeline only exists after zerops_workflow workflow=\"launch-production\" (or your own CI consumes tags)."
	}
	return "Production pipeline fires on the tag: the dashboard TAG integration and/or the launch-emitted Actions tag workflow rebuild the production runtime from this exact HEAD."
}

// shortSHA renders the first 10 chars of a SHA for display.
func shortSHA(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	if sha == "" {
		return "<none>"
	}
	return sha
}
