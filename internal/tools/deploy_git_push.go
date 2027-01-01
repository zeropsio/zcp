package tools

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/deployend"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/git"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// gitPushErrorDetail extracts the most actionable text from a failed git
// push. The real reason (non-fast-forward, auth rejected, repo missing)
// lives in the command's combined output — which the SSH deployer captures
// in SSHExecError.Output — NOT in err.Error() ("ssh <host>: exit status 1").
// Reads the wrapped SSHExecError.Output first (authoritative), falls back to
// the returned output bytes, then to the raw error.
func gitPushErrorDetail(err error, output []byte) string {
	var sshErr *platform.SSHExecError
	if errors.As(err, &sshErr) {
		if d := truncateStderr(sshErr.Output); d != "" {
			return d
		}
	}
	if d := truncateStderr(string(output)); d != "" {
		return d
	}
	return err.Error()
}

// sshGitRunner adapts an ops.SSHDeployer into an ops.GitRunner: each call
// runs one `git <args...>` step over SSH at workingDir, authenticating the
// `fetch` step via the session-env credential helper (ops.
// BuildGitDivergenceStepCommand decides which). Used to probe remote
// divergence (ops.ProbeGitDivergence) after a GIT_PUSH_NON_FAST_FORWARD
// rejection — never to push or mutate anything.
func sshGitRunner(ctx context.Context, sshDeployer ops.SSHDeployer, hostname, workingDir string) ops.GitRunner {
	return func(args ...string) (string, error) {
		cmd := ops.BuildGitDivergenceStepCommand(workingDir, args)
		out, err := sshDeployer.ExecSSH(ctx, hostname, cmd)
		if err != nil {
			return string(out), fmt.Errorf("%s", gitPushErrorDetail(err, out))
		}
		return string(out), nil
	}
}

// gitPushCheckFailure is a git-push pre-flight check (what) that failed on
// hostname: ssh's or the command's own words verbatim (gitPushErrorDetail),
// the class when platform.ClassOf gives one, and a next step from that class.
func gitPushCheckFailure(err error, out []byte, hostname, what string) *platform.PlatformError {
	class := platform.ClassOf(err)
	head := fmt.Sprintf("%s on %s failed", what, hostname) + class.Note()
	next := "Read the output above: the check ran in the container and failed there."
	switch {
	case class.WaitedOn():
		next = fmt.Sprintf("%s did not answer ssh, which may change by waiting: check its status (zerops_discover) and retry once it runs.", hostname)
	case class == platform.ClassRefused:
		next = fmt.Sprintf("ssh did not get into %s, and waiting alone will not change that: the output above names the cause.", hostname)
	}
	pe := platform.NewPlatformError(platform.ErrSSHDeployFailed, head+": "+gitPushErrorDetail(err, out), next)
	var sshErr *platform.SSHExecError
	if errors.As(err, &sshErr) {
		pe.Diagnostic = sshErr.Output
	}
	pe.Cause = err
	return pe
}

// gitPushValidationNotRun is the warning of a git-push whose zerops.yaml was
// not validated before the push: err's own words verbatim, with its class
// when platform.ClassOf gives one.
func gitPushValidationNotRun(err error) string {
	head := "zerops.yaml was not validated before the push" + platform.ClassOf(err).Note()
	return head + ": " + err.Error()
}

// gitPushPrerequisites is a structured response when GIT_TOKEN is missing.
// Guides the agent through the decision question and setup steps.
type gitPushPrerequisites struct {
	Status       string `json:"status"`
	Message      string `json:"message"`
	Instructions string `json:"instructions"`
}

// gitPushMetaPreflight runs the source-of-push + GitPushState validation
// shared by handleGitPush (container) and handleLocalGitPush (local).
// Returns a CallToolResult ready to return verbatim from the caller, or
// nil when checks pass / no meta exists (legacy services without metas
// pass through). refused records the refusal and is invoked exactly once on
// the failure branch.
//
// FindServiceMeta honors the pair-keyed invariant: a stage-hostname
// targetService resolves to the dev-keyed meta — and PushSourceCheckFor
// classifies why a target may be invalid (stage half / mode unsupported /
// unknown host) so the rejection message is reason-specific rather than
// the generic "build target half" wording that misled users on standalone
// ModeDev services where target == meta.Hostname.
//
// Introduced by deploy-decomp P4 (handler validation phase).
func gitPushMetaPreflight(
	stateDir, targetService string,
	refused func(string, topology.FailureClass) deployend.End,
	mate bool,
) *mcp.CallToolResult {
	meta, _ := workflow.FindServiceMeta(stateDir, targetService)
	if meta == nil {
		return nil
	}
	// Either hostname of a pair keyed by its dev pool: the push source would
	// be the pool's hostname, a random one of its containers, and a lease
	// pushes its own branch itself (docs/spec-workflows.md §13 PM-10, §8 DP-6).
	// PushSourceCheckFor reads the pair's mode and would pass the pool.
	if meta.DevIsPool() {
		next := fmt.Sprintf(
			"A lease pushes its own branch itself: %s checks the branch out, then commit and `git push -u origin <branch>` over ssh to the lease's alias yourself. The stage deploys from the lease: zerops_deploy sourceService=\"<alias>\" targetService=%q.",
			poolPairLeaseAcquire(meta, "<branch>"), meta.FirstStage().Hostname)
		if mate {
			next = fmt.Sprintf("A lease pushes its own branch: %s checks the branch out, then commit and push it with `zcp git <alias> push -u origin <branch>`. %s",
				poolPairLeaseAcquire(meta, "<branch>"), mateStageRule)
		}
		refusal := poolPairRefusal("git-push from "+targetService, targetService, meta, next)
		end := refused(refusal.Message, topology.FailureClassConfig)
		return convertError(refusal, WithRecoveryStatus(), WithEnd(end))
	}
	switch meta.PushSourceCheckFor(targetService) {
	case topology.PushSourceOK:
		// proceed to GitPushState check below
	case topology.PushSourceIsStageHalf:
		end := refused("targetService is the stage half of a pair", topology.FailureClassConfig)
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("git-push target %q is the stage half of a pair (build target, never push source); push from the dev half %q instead", targetService, meta.Hostname),
			fmt.Sprintf("Retry with: zerops_deploy targetService=%q strategy=\"git-push\"", meta.Hostname),
		), WithRecoveryStatus(), WithEnd(end))
	case topology.PushSourceModeUnsupported:
		end := refused(fmt.Sprintf("targetService mode %q does not support push-git", meta.Mode), topology.FailureClassConfig)
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("git-push target %q is in mode %q which does not support push-git (only Standard/Simple/LocalStage/LocalOnly do)", targetService, meta.Mode),
			modeExpansionAdvice,
		), WithRecoveryStatus(), WithEnd(end))
	case topology.PushSourceUnknownHost:
		end := refused("targetService not part of meta scope", topology.FailureClassConfig)
		return convertError(platform.NewPlatformError(
			platform.ErrServiceNotFound,
			fmt.Sprintf("git-push target %q is not part of meta scope keyed at %q", targetService, meta.Hostname),
			"The meta lookup matched a different service. Verify the hostname or re-run bootstrap on the right pair.",
		), WithRecoveryStatus(), WithEnd(end))
	default:
		// Defensive: future PushSourceResult variants must be classified
		// explicitly. Falling through silently as if OK would let a new
		// rejection case slip past validation.
		end := refused("internal classifier returned an unexpected PushSourceResult", topology.FailureClassConfig)
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("internal classifier returned an unexpected PushSourceResult for target %q — please file a bug", targetService),
			"Run zerops_workflow action=\"status\" to recover and report the issue.",
		), WithRecoveryStatus(), WithEnd(end))
	}
	if meta.GitPushState != topology.GitPushConfigured {
		end := refused(fmt.Sprintf("git-push not configured (state=%s)", meta.GitPushState), topology.FailureClassConfig)
		return convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			fmt.Sprintf("git-push not configured for service %q (current state: %s)", targetService, meta.GitPushState),
			fmt.Sprintf("Run zerops_workflow action=\"git-push-setup\" service=%q first to set up the GIT_TOKEN service secret, credential helper, and remote URL.", targetService),
		), WithRecoveryStatus(), WithEnd(end))
	}
	return nil
}

const gitTokenCheckCmd = `test -n "$GIT_TOKEN" && echo 1 || echo 0`

// defaultTrackedRef is the GF-7 "main" fallback (docs/spec-workflows.md
// §12.6) — the single literal every reader / writer of ServiceMeta.
// TrackedRef falls back to when nothing else resolves one. One constant so
// the fallback stays byte-identical everywhere it's used.
const defaultTrackedRef = "main"

// statusNothingToPush is the GitPushResult.Status when `git push` finds the
// remote already at HEAD ("Everything up-to-date"). Single owner so the
// container + local git-push paths and the build-watch skip agree.
const statusNothingToPush = "NOTHING_TO_PUSH"

// degradeGitPushStateToBroken flips meta.GitPushState from configured to
// broken in response to a credential failure observed during git push.
// Best-effort: meta read/write errors are silently ignored — the deploy
// has already failed and we're augmenting the recovery story, not
// gating on disk I/O. Only flips state if currently `configured` (does
// not touch unconfigured / unknown / broken states).
//
// refusedBy is the repository that refused the credential. Both conditions
// are read under the lock, because a git-push-setup may record another
// repository while the push runs.
func degradeGitPushStateToBroken(stateDir, targetService, refusedBy string) {
	_ = workflow.UpdateServiceMeta(stateDir, targetService, func(m *workflow.ServiceMeta) error {
		if m.GitPushState != topology.GitPushConfigured || pushesElsewhere(m.RemoteURL, refusedBy) {
			return workflow.ErrSkipWrite
		}
		m.GitPushState = topology.GitPushBroken
		return nil
	})
}

// resolveEffectiveRemote picks the URL the deploy handler should push to:
// the explicit input arg wins (lets the agent override on a one-off push),
// falling back to the remote stamped in meta during
// action="git-push-setup" so atoms can honestly say "remoteUrl is optional
// after setup". Without this fallback, BuildGitPushCommand would receive
// an empty remote and the push would either default to working-tree
// origin (wrong) or fail.
//
// Shared by handleGitPush (container) and handleLocalGitPush (local) so
// both halves of the deploy stack honor the same atom claim. The address is
// credential-free (topology.RepoURLWithoutCredential) — the input's as the
// record's: it becomes origin and rides the result and its message, and the
// push authenticates through the credential helper, never the address.
func resolveEffectiveRemote(stateDir, targetService, inputRemote string) string {
	if inputRemote != "" {
		return topology.RepoURLWithoutCredential(inputRemote)
	}
	meta, _ := workflow.FindServiceMeta(stateDir, targetService)
	if meta == nil {
		return ""
	}
	return meta.RemoteURL
}

// pushesElsewhere reports whether remote is a repository other than the
// recorded one. A push there is a one-off: it changes nothing about the pair.
// A pair that records none has no other repository.
func pushesElsewhere(recorded, remote string) bool {
	return recorded != "" && !topology.SameRepoURL(recorded, remote)
}

// gitRemoteFor is what git is pointed at for remote's repository from a
// checkout whose live origin, read without its credential, is origin:
// "origin" when origin names that repository, else remote's address. Through
// "origin" git uses the address as the checkout keeps it — a credential the
// person put there included, which may be the only working one — and zcp
// leaves it as it is: zcp never emits a credential (docs/spec-mate.md §1.0),
// it does not rewrite a working git setup. Only another repository is named
// by its address, credential-free, for the credential helper to authenticate.
func gitRemoteFor(origin, remote string) string {
	if origin != "" && topology.SameRepoURL(origin, remote) {
		return configuredRemote
	}
	return remote
}

// checkoutRemoteFor is gitRemoteFor over the live origin of the checkout at
// dir on host; an origin it cannot read, or one that needs a key the container
// does not have (needsKey), leaves remote's address.
func checkoutRemoteFor(ctx context.Context, ssh ops.SSHDeployer, host, dir, remote string) string {
	origin, err := readGitRemoteURLIn(ctx, ssh, host, dir)
	if err != nil || needsKey(origin, remote) {
		return remote
	}
	return gitRemoteFor(origin, remote)
}

// needsKey is whether address names over ssh what remote names over HTTPS: a
// container signs in to HTTPS by its credential helper and holds no ssh key.
func needsKey(address, remote string) bool {
	return topology.IsSSHRepoURL(address) && !topology.IsSSHRepoURL(remote)
}

// checkoutPushRemoteFor is what a push to remote's repository names, at being
// what a read of it does (checkoutRemoteFor): "origin" only when git pushes
// origin there too, which an address set for pushes alone
// (remote.origin.pushurl) can change.
func checkoutPushRemoteFor(ctx context.Context, ssh ops.SSHDeployer, host, dir, at, remote string) string {
	if at != configuredRemote {
		return at
	}
	addresses, err := readGitPushURLsIn(ctx, ssh, host, dir)
	if err != nil || slices.ContainsFunc(addresses, func(address string) bool {
		return !topology.SameRepoURL(address, remote) || needsKey(address, remote)
	}) {
		return remote
	}
	return at
}

// pushBuilds is what a CI integration builds from one push, by service: each
// stage of a pair is judged by its own trigger.
type pushBuilds struct {
	on       []string // the services it builds
	beside   []besideTarget
	warnings []string
}

type besideTarget struct {
	host, trigger string
	tags          bool
}

// pushBuildsOf says what a push of branch from target builds: nothing without
// a recorded CI integration. What is not known, an older record or a branch
// without a name, is taken as built.
func pushBuildsOf(ctx context.Context, client platform.Client, projectID, stateDir, target, branch string) pushBuilds {
	var builds pushBuilds
	meta, _ := workflow.FindServiceMeta(stateDir, target)
	if meta == nil || meta.BuildIntegration == "" || meta.BuildIntegration == topology.BuildIntegrationNone {
		return builds
	}
	destination := pushDestination(branch)
	to := strings.TrimPrefix(destination, "refs/heads/")
	for _, host := range deployBuildHosts(target, anticipatedBuilds(meta)) {
		trigger := meta.TrackedRef
		if meta.BuildIntegration == topology.BuildIntegrationWebhook {
			status := webhookTrigger(ctx, client, projectID, host)
			if status.EventType == platform.IntegrationEventTag {
				name, isTag := strings.CutPrefix(destination, "refs/tags/")
				names := []string{name}
				if short, cut := strings.CutPrefix(name, "tags/"); cut && !isTag {
					// git reads tags/<name> as refs/tags/<name> too, where
					// it holds such a tag.
					names = append(names, short)
				}
				at := slices.IndexFunc(names, func(name string) bool { return tagMatches(status.TagRegex, name) })
				// A short name says not whether git takes it for a tag.
				maybeTag := status.TagRegex != "" && !strings.HasPrefix(destination, "refs/") && destination != "" && destination != meta.TrackedRef
				if (isTag || maybeTag) && at >= 0 {
					builds.on = append(builds.on, host)
					if maybeTag {
						builds.warnings = append(builds.warnings, fmt.Sprintf("%s builds only tags matching %s. This push is tracked as a possible deploy, since %s may be a branch. Check whether a build started there.", host, status.TagRegex, names[at]))
					}
					continue
				}
				builds.beside = append(builds.beside, besideTarget{host: host, trigger: status.TagRegex, tags: true})
				continue
			}
			trigger = status.BranchName
			if trigger == "" {
				builds.warnings = append(builds.warnings, fmt.Sprintf("Could not read the webhook trigger for %s. This push is tracked as a possible deploy. Check whether a build started there.", host))
			}
		}
		if to == "" || to == symbolicHeadRef || trigger == "" || trigger == to {
			builds.on = append(builds.on, host)
			continue
		}
		builds.beside = append(builds.beside, besideTarget{host: host, trigger: trigger})
	}
	return builds
}

// tagMatches reports whether a webhook of pattern builds tag; a pattern not
// known, or one Go does not read, is taken as matching.
func tagMatches(pattern, tag string) bool {
	matched, err := regexp.MatchString(pattern, tag)
	return err != nil || matched
}

func webhookTrigger(ctx context.Context, client platform.Client, projectID, host string) platform.IntegrationStatus {
	if client == nil || projectID == "" {
		return platform.IntegrationStatus{}
	}
	service, err := ops.LookupService(ctx, client, projectID, host)
	if err != nil {
		return platform.IntegrationStatus{}
	}
	status, err := client.GetServiceStackIntegrationStatus(ctx, service.ID)
	if err != nil {
		return platform.IntegrationStatus{}
	}
	return status
}

// pushSource and pushDestination are the two sides of the refspec branch.
func pushSource(branch string) string {
	from, _, _ := strings.Cut(strings.TrimPrefix(branch, "+"), ":")
	return from
}

func pushDestination(branch string) string {
	from, to, named := strings.Cut(strings.TrimPrefix(branch, "+"), ":")
	if !named {
		to = from
	}
	return to
}

// pushedRefLine is a ref as git says it was pushed: " * [new tag]  v1 -> v1".
var pushedRefLine = regexp.MustCompile(`(?m)^ [ +*=-] (\[new tag\]|\[new branch\])?.*?(\S+) -> (\S+)(?: \(.*\))?$`)

// pushLanded is branch as git's output says it was pushed: a refspec without a
// destination of its own can be renamed by remote.origin.push.
func pushLanded(branch, output string) string {
	source := pushSource(branch)
	if strings.Contains(branch, ":") || source == symbolicHeadRef {
		return branch
	}
	lines := pushedRefLine.FindAllStringSubmatch(output, -1)
	if len(lines) != 1 {
		return branch
	}
	kind, name := "", source
	for _, prefix := range []string{"refs/heads/", "refs/tags/"} {
		if short, cut := strings.CutPrefix(source, prefix); cut {
			kind, name = prefix, short
		}
	}
	to := kind
	switch made := lines[0][1]; {
	case made == "[new tag]":
		to = "refs/tags/"
	case made == "[new branch]" && kind == "refs/tags/":
		to = "refs/heads/"
	}
	if lines[0][2] != name || lines[0][3] == name && to == kind {
		return branch
	}
	return source + ":" + to + strings.TrimPrefix(lines[0][3], to)
}

// pushedCommitArgs asks git for the commit a push of branch sends; nil when
// the push deletes a branch.
func pushedCommitArgs(branch string) []string {
	from := pushSource(branch)
	if from == "" {
		return nil
	}
	return []string{"rev-parse", "--verify", "--quiet", from + "^{commit}"}
}

// wholeCommit is the commit id git printed, "" for anything else.
func wholeCommit(printed string) string {
	if commit := strings.TrimSpace(printed); topology.IsCommitID(commit) {
		return commit
	}
	return ""
}

// gitPushDestinationTrackable mirrors the SUCCESS-path GF-13 gate (the
// `trackable` local further down handleGitPush, minus its NothingToPush
// leg — not yet knowable before a push has even run) for the FAILURE side
// (judge review, item 5): a destination is worth recording a DeployAttempt
// for, success or failure, only when something could later resolve it — a
// wired BuildIntegration's build watch, or its manual record-deploy
// fallback. Nothing ever builds from a wired pair's change in HQ (SPEC
// §3.2a), so that destination is never trackable regardless of
// BuildIntegration. No integration of the pair builds from another
// repository than the one it records, nor from another branch than its own
// (builds, from pushBuildsOf).
func gitPushDestinationTrackable(stateDir, targetService, inputRemote string, builds bool, rt runtime.Info) bool {
	effectiveRemote := resolveEffectiveRemote(stateDir, targetService, inputRemote)
	recorded := resolveEffectiveRemote(stateDir, targetService, "")
	return !hqRemoteOfThisMate(effectiveRemote, rt) && !pushesElsewhere(recorded, effectiveRemote) && builds
}

// trackedRefOrDefault is the single owner of the GF-7 "main" fallback
// (docs/spec-workflows.md §12.6): every reader of ServiceMeta.TrackedRef
// — the git-push default branch, the GitHub Actions template, the launch
// gate's remote-HEAD compare — falls back to "main" identically when meta
// carries none (pre-existing metas written before GF-7, or a recall that
// never ran detection). Never re-detects; git-push-setup is the sole
// writer of TrackedRef.
func trackedRefOrDefault(meta *workflow.ServiceMeta) string {
	if meta != nil && meta.TrackedRef != "" {
		return meta.TrackedRef
	}
	return defaultTrackedRef
}

// resolveTrackedBranch resolves the branch a container-mode git-push
// transmits to: an explicit inputBranch always wins (back-compat with the
// pre-GF-7 `branch` input), else the target's recorded tracked ref (GF-7),
// else "main". A push to this Mate's HQ never runs here (hqGitPushRefusal).
func resolveTrackedBranch(stateDir, targetService, inputBranch string) string {
	if inputBranch != "" {
		return inputBranch
	}
	meta, _ := workflow.FindServiceMeta(stateDir, targetService)
	return trackedRefOrDefault(meta)
}

// hqGitPushRefusal refuses a git-push from a pair wired to this Mate's HQ, or
// to HQ: a Mate's code reaches HQ by plain git in the dev service, through
// `zcp git <host>`, on a branch of the agent's own, and HQ's `main` moves only
// when a person merges — a deploy strategy that pushes the tracked branch
// would push `main`, and to another remote it would hand over the HQ
// credential the dev service holds. A project without a Mate (mate false)
// pushes from its checkout as it did before `zcp git` (plainGit).
func hqGitPushRefusal(hostname string, mate bool) *platform.PlatformError {
	push := fmt.Sprintf("In %s's checkout, commit on a branch of your own and run %s", hostname, plainGit("push origin <branch>"))
	deploy := `Deploy the pair directly (strategy "ssh") to run the code.`
	if mate {
		push = fmt.Sprintf("In %s's dev service, commit on a branch of your own and push it with `zcp git %s push origin <branch>`", hostname, hostname)
		deploy = mateStageRule
	}
	return platform.NewPlatformError(
		platform.ErrInvalidUsage,
		fmt.Sprintf("git-push from %s did not run: its code goes to this Mate's HQ by plain git, not by a deploy.", hostname),
		fmt.Sprintf("%s — never push %q and never force-push: %q moves only when a person merges. %s", push, hqBase, hqBase, deploy),
	)
}

// leaseGitPushRefusal refuses a git-push from a lease: the lease pushes its own
// branch itself (DP-6), its branch is tried on the lease's preview URL and
// checked on a stage by a deploy from the lease, which the stage keeps (DP-8). For a lease of a repository on this Mate's
// HQ the push it names keeps HQ's rule — a branch of the agent's own, never
// `main`, never forced (DP-12).
func leaseGitPushRefusal(lease ops.LeaseTargetInfo, rt runtime.Info) *platform.PlatformError {
	alias := lease.Alias
	push := fmt.Sprintf("Commit and `git push -u origin <branch>` over ssh to %s yourself", alias)
	if rt.MateEnabled {
		push = fmt.Sprintf("Commit and push the branch with `zcp git %s push -u origin <branch>`", alias)
	}
	if hqRemoteOfThisMate(lease.Repo, rt) {
		push = fmt.Sprintf("Commit on a branch of your own and push it with `zcp git %s push -u origin <branch>` — never push %q and never force-push: HQ refuses both, and a branch another Mate's open change holds; %q moves only when a person merges", alias, hqBase, hqBase)
	}
	next := fmt.Sprintf("%s, and try the branch on the lease's preview URL (zerops_dev_server action=status hostname=%q names it as previewUrl). For the branch's stage check, deploy it with zerops_deploy sourceService=%q targetService=<stage> and verify it with zerops_verify serviceHostname=<stage>", push, alias, alias)
	if rt.MateEnabled {
		next = fmt.Sprintf("%s, and try the branch at its Draft address (zerops_dev_server action=status hostname=%q names it as draftUrl). %s", push, alias, mateStageRule)
	}
	return platform.NewPlatformError(platform.ErrInvalidUsage,
		fmt.Sprintf("git-push from the lease %s did not run: a lease pushes its own branch, and this strategy pushes the target's tracked branch", alias),
		next)
}

// gitPushEnvRefPreflight validates the run.envVariables refs of the named
// setup block in yamlContent against live platform state. Returns a
// blocking error response + the failure detail when a ${peer_var} ref is
// invalid, else (nil, ""). Shared by the container (handleGitPush) and
// local (handleLocalGitPush) git-push paths — DEPLOY-3: the container path
// ran this check but the local path did not, so a bad peer-var ref got
// actionable feedback over SSH but a delayed, opaque remote build failure
// locally. Parse failures fall through (the yaml schema is validated
// separately; a parse miss here is not a deploy-blocker).
func gitPushEnvRefPreflight(ctx context.Context, client platform.Client, projectID, hostname, setupName, yamlContent string) (*mcp.CallToolResult, string) {
	doc, parseErr := ops.ParseZeropsYmlContent([]byte(yamlContent), "zerops.yaml")
	if parseErr != nil {
		return nil, ""
	}
	entry := doc.FindEntry(setupName)
	if entry == nil || len(entry.Run.EnvVariables) == 0 {
		return nil, ""
	}
	for _, c := range preflightEnvRefs(ctx, client, projectID, hostname, entry) {
		if c.Status == statusFail {
			return convertError(platform.NewPlatformError(
				platform.ErrPreflightFailed,
				"env-var references invalid: "+c.Detail,
				"Fix env-var references in zerops.yaml run.envVariables; ${peer_var} refs must name an existing peer service + env var.",
			), WithRecoveryStatus()), c.Detail
		}
	}
	return nil, ""
}

// committedCodeCheckCmd returns "1" when workingDir contains a git repo
// with at least one commit reachable from HEAD, "0" otherwise. This is the
// real precondition for git-push: the push has to transmit a commit, not a
// platform-level "service deployed" timestamp. Test stub dispatchers
// discriminate this command by its `rev-parse HEAD` shape (and the token
// preflight by `test -n "$GIT_TOKEN"`) — keep those shapes distinct from
// the push command, which carries neither.
func committedCodeCheckCmd(workingDir string) string {
	qwd := ops.ShellQuote(workingDir)
	return fmt.Sprintf(
		`test -d %s/.git && git -C %s rev-parse HEAD >/dev/null 2>&1 && echo 1 || echo 0`,
		qwd, qwd,
	)
}

// gitStatusPorcelainCmd lists uncommitted/untracked changes in workingDir
// (capped so the warning stays readable). committedCodeCheckCmd proves a
// commit EXISTS; this proves whether the tree is CLEAN. git-push transmits
// the committed HEAD only, so any dirty change is silently left behind unless
// surfaced — this feeds dirtyTreeWarning. Optional locks off: a plain status
// refreshes and rewrites the checkout's index (DM-7).
func gitStatusPorcelainCmd(workingDir string) string {
	return git.UncommittedCommand(ops.ShellQuote(workingDir)) + " 2>/dev/null | head -20"
}

// pushedCommit is the commit a push of branch from hostname's checkout sends,
// "" when git does not say it.
func pushedCommit(ctx context.Context, ssh ops.SSHDeployer, hostname, workingDir, branch string) string {
	args := pushedCommitArgs(branch)
	if args == nil {
		return ""
	}
	out, err := sshGitRunner(ctx, ssh, hostname, workingDir)(args...)
	if err != nil {
		return ""
	}
	return wholeCommit(out)
}

// dirtyTreeWarning builds the "uncommitted changes were NOT pushed" warning
// from `git status --porcelain` output. Single owner for both the container
// (handleGitPush) and local (handleLocalGitPush) git-push paths so the
// contract — git-push transmits the committed HEAD only; it never stages or
// commits for you — is stated once and cannot drift. Returns "" for a clean
// tree. commitHint is the path-specific way to commit (SSH vs local).
func dirtyTreeWarning(porcelain, commitHint string) string {
	porcelain = strings.TrimSpace(porcelain)
	if porcelain == "" {
		return ""
	}
	return fmt.Sprintf(
		"Uncommitted or untracked changes were NOT pushed — git-push transmits the committed HEAD only; it does not stage or commit for you. Changes:\n%s\nCommit them first (%s), then re-push.",
		porcelain, commitHint,
	)
}

// gitPushSetupPointerInstructions redirects to the probe-first
// git-push-setup verifier. The full setup flow is synthesized there
// from the atom corpus. After git-push-setup completes, the agent can
// independently wire a build integration via action=build-integration
// (orthogonal dimension).
const gitPushSetupPointerInstructions = `Configure git-push capability via the deploy-config actions:

  zerops_workflow action="git-push-setup" service="%s" remoteUrl="<url>" gitToken="<PAT>"
  # then optionally:
  zerops_workflow action="build-integration" service="%s" integration="webhook|actions"

git-push-setup probes the (remoteUrl, gitToken) pair against the remote
BEFORE writing project state — failed probe leaves state untouched, agent
re-calls with corrected inputs. Local mode (no container) skips gitToken
and uses local git credentials. build-integration wires the ZCP-managed
CI integration shape (workflow YAML / dashboard URL); external CI/CD you
already own continues unchanged. After setup completes, retry the push.`

// handleGitPush executes the git-push strategy: push committed code to an
// external git remote. No Zerops build is triggered directly from our side,
// but the remote's receipt of the push triggers one — so zerops.yaml still
// needs to be valid. Pre-push validation fetches the file from the container
// via SSH cat and calls the Zerops validator; any failure aborts the push.
//
//nolint:maintidx // long but linear: pre-flight chain (meta gate → committed-code → token diagnose → yaml validate → env-ref preflight → push → token-rotation degradation). Extracting any single branch would split the single-place state-mutation policy.
func handleGitPush(
	ctx context.Context,
	client platform.Client,
	projectID string,
	sshDeployer ops.SSHDeployer,
	logFetcher platform.LogFetcher,
	onProgress ops.ProgressCallback,
	input DeploySSHInput,
	stateDir string,
	rt runtime.Info,
) *mcp.CallToolResult {
	branch := resolveTrackedBranch(stateDir, input.TargetService, input.Branch)
	builds := pushBuildsOf(ctx, client, projectID, stateDir, input.TargetService, branch)
	// A push no build can ever follow records no failure either: nothing would
	// record a later success over it (GF-13).
	refused := func(said string, class topology.FailureClass) deployend.End {
		return refusedGitPush(stateDir, input.TargetService, builds.on, input.Setup, said, class, gitPushDestinationTrackable(stateDir, input.TargetService, input.RemoteURL, len(builds.on) > 0, rt))
	}

	if sshDeployer == nil {
		end := refused("SSH deployer not configured", topology.FailureClassConfig)
		return convertError(platform.NewPlatformError(
			platform.ErrNotImplemented,
			"SSH deployer not configured",
			"git-push requires a running Zerops container with SSH access",
		), WithEnd(end))
	}
	if input.TargetService == "" {
		end := refused("targetService missing", topology.FailureClassConfig)
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"targetService is required for git-push",
			"Provide the hostname of the service to push from",
		), WithEnd(end))
	}

	// Meta-based source-of-push + setup-state pre-flight (deploy-decomp P4).
	if blocked := gitPushMetaPreflight(stateDir, input.TargetService, refused, rt.MateEnabled); blocked != nil {
		return blocked
	}

	hostname := input.TargetService
	workingDir := input.WorkingDir
	if workingDir == "" {
		workingDir = "/var/www"
	}
	effectiveRemote := resolveEffectiveRemote(stateDir, input.TargetService, input.RemoteURL)

	// A pair wired to HQ holds no credential: its git reaches HQ through the
	// relay alone (`zcp git <host>`), so no push of this strategy runs,
	// whatever the remote.
	if meta, _ := workflow.FindServiceMeta(stateDir, hostname); hqPairWired(meta) || hqRemoteOfThisMate(effectiveRemote, rt) {
		refusal := hqGitPushRefusal(hostname, rt.MateEnabled)
		end := refused(refusal.Message, topology.FailureClassConfig)
		return convertError(refusal, WithRecoveryStatus(), WithEnd(end))
	}

	// Pre-flight: the container must have a git repo with at least one
	// commit at workingDir. A git push with nothing to transmit is either
	// a user bug or a silent fallback we refuse to ship (an earlier
	// design auto-committed everything when no commits existed; that
	// masked "agent forgot to commit" failures). See plan phase A.2 —
	// this replaces the old meta.IsDeployed() gate which false-positived
	// on adopted services the platform had deployed before ZCP ever
	// touched the meta.
	committedOut, err := sshDeployer.ExecSSH(ctx, hostname, committedCodeCheckCmd(workingDir))
	if err != nil {
		pe := gitPushCheckFailure(err, committedOut, hostname, "the committed-code check")
		end := refused(pe.Message, topology.FailureClassNetwork)
		return convertError(pe, WithEnd(end))
	}
	if strings.TrimSpace(string(committedOut)) != "1" {
		end := refused("no committed code at workingDir", topology.FailureClassConfig)
		return convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			"git-push requires committed code at "+workingDir+" on "+hostname,
			"Commit your changes on the container first: ssh "+hostname+` "cd `+workingDir+` && git add -A && git commit -m 'your message'". Then retry.`,
		), WithEnd(end))
	}

	// Dirty-tree probe (F1a): committedCodeCheckCmd proved a commit EXISTS, not
	// that the tree is clean. git-push transmits the committed HEAD only, so an
	// uncommitted/untracked change (e.g. a freshly written .github/workflows/
	// file) is silently left behind under a calm "Everything up-to-date".
	// Probe once, upfront; the warning is carried on EVERY outcome (PUSHED and
	// NOTHING_TO_PUSH) so the agent is told before the terminal message, not
	// after. Best-effort: a probe transport error is non-blocking. Parity with
	// the local path via the shared dirtyTreeWarning owner.
	// A probe that did not run says so in warnings, with its cause.
	var dirtyWarn, dirtyNotRun string
	porcelainOut, statusErr := sshDeployer.ExecSSH(ctx, hostname, gitStatusPorcelainCmd(workingDir))
	if statusErr == nil {
		dirtyWarn = dirtyTreeWarning(
			string(porcelainOut),
			fmt.Sprintf(`ssh %s "cd %s && git add -A && git commit -m '<msg>'"`, hostname, workingDir),
		)
	} else {
		dirtyNotRun = "Uncommitted changes were not checked, so this result cannot say whether any were left behind: " +
			gitPushCheckFailure(statusErr, porcelainOut, hostname, "the uncommitted-changes check").Message
	}

	// Pre-flight: check GIT_TOKEN exists on the container.
	tokenOut, err := sshDeployer.ExecSSH(ctx, hostname, gitTokenCheckCmd)
	if err != nil {
		pe := gitPushCheckFailure(err, tokenOut, hostname, "the GIT_TOKEN check")
		end := refused(pe.Message, topology.FailureClassNetwork)
		return convertError(pe, WithEnd(end))
	}
	if strings.TrimSpace(string(tokenOut)) == "0" {
		refused("GIT_TOKEN missing in container session", topology.FailureClassCredential)
		// Lean diagnose: fresh SSH sessions read the LIVE platform env
		// (no restart coupling — spec-git-delivery-target §4), so a
		// missing $GIT_TOKEN in this session means the service env
		// genuinely lacks the secret (deleted / never written for this
		// service), NOT propagation lag. Either way the canonical fix is
		// the same single owner: re-run git-push-setup with the token —
		// it probes first, re-writes the service secret, and re-verifies
		// a fresh session end-to-end.
		meta, _ := workflow.FindServiceMeta(stateDir, hostname)
		if meta != nil && meta.GitPushState == topology.GitPushConfigured {
			return jsonResult(&gitPushPrerequisites{
				Status:       platform.ErrGitTokenMissing,
				Message:      fmt.Sprintf("meta records git-push as configured for %s, but the service env carries no GIT_TOKEN secret (fresh sessions read the live env — this is a missing secret, not propagation lag).", hostname),
				Instructions: fmt.Sprintf("Re-run zerops_workflow action=\"git-push-setup\" service=%q remoteUrl=<recorded remote> gitToken=<PAT> — it probe-verifies the token, re-writes the service-scope secret, and re-checks a fresh session before re-stamping.", hostname),
			})
		}
		// Route through convertError so appendCredentialContract (the single
		// owner for credential-class errors) fires — the agent must surface
		// the missing token to the user and NEVER fabricate a PAT (B11).
		return convertError(platform.NewPlatformError(
			platform.ErrGitTokenMissing,
			"GIT_TOKEN is not set. The project env var is required for pushing to a git remote.",
			fmt.Sprintf(gitPushSetupPointerInstructions, hostname, hostname),
		), WithRecoveryStatus())
	}

	// Pre-push zerops.yaml validation: the remote's receipt of this push
	// triggers a Zerops build pipeline — we validate the YAML the pipeline
	// is about to consume by running the same platform validator now. YAML
	// lives in the container at workingDir; fetch via SSH cat and pass to
	// the content-based entry point. Any failure aborts the push.
	// configFile names the file in the failure classification.
	// A validation that could not run says so in warnings, with its cause:
	// the push goes on, and the build reports what the platform finds.
	var validationNotRun string
	configFile, yamlContent, yamlErr := ops.ReadRepoConfigFile(ctx, sshDeployer, hostname, workingDir)
	if yamlErr != nil {
		validationNotRun = gitPushValidationNotRun(yamlErr)
	}
	if yamlErr == nil && yamlContent != "" {
		setupName := input.Setup
		if resolvedSetup, recordErr := recordDeploySetupMetaFromContent(stateDir, hostname, input.Setup, yamlContent); recordErr != nil {
			end := refused(fmt.Sprintf("deployed setup metadata record failed: %v", recordErr), topology.FailureClassConfig)
			return convertError(platform.NewPlatformError(
				platform.ErrPreflightFailed,
				fmt.Sprintf("failed to record deployed setup metadata for %s: %v", hostname, recordErr),
				"Retry after the local .zcp/state directory is writable; verify needs this metadata to distinguish HTTP services from workers.",
			), WithRecoveryStatus(), WithEnd(end))
		} else if resolvedSetup != "" {
			setupName = resolvedSetup
		}
		if setupName == "" {
			setupName = hostname
		}
		var target *platform.ServiceStack
		if client != nil && projectID != "" {
			var lookupErr error
			if target, lookupErr = ops.LookupService(ctx, client, projectID, hostname); lookupErr != nil {
				validationNotRun = gitPushValidationNotRun(lookupErr)
			}
		}
		if target != nil {
			if vErr := ops.ValidatePreDeployContent(ctx, client, target, setupName, yamlContent); vErr != nil {
				end := refused(fmt.Sprintf("zerops.yaml validation failed: %v", vErr), topology.FailureClassConfig)
				return convertError(vErr, WithEnd(end))
			}
			// Env-var pre-flight (deploy-decomp P4 R5 / DEPLOY-3): the build
			// pipeline that runs on the remote's receipt of this push consumes
			// run.envVariables refs at build time; missing peer-service refs
			// cause silent build failures. Shared with the local git-push path
			// (handleLocalGitPush) so both surface the same actionable feedback.
			if resp, detail := gitPushEnvRefPreflight(ctx, client, projectID, hostname, setupName, yamlContent); resp != nil {
				refused(fmt.Sprintf("env-var pre-flight failed: %s", detail), topology.FailureClassConfig)
				return resp
			}
		}
	}

	// The build of this push is the one named after its commit; when git does
	// not say it, the first build created from here on.
	commit := ""
	if len(builds.on)+len(builds.beside) > 0 {
		commit = pushedCommit(ctx, sshDeployer, hostname, workingDir, branch)
	}
	pushedAt := time.Now().UTC()

	// Origin is set when it is not the pair's repository or cannot be read
	// (gitRemoteFor). A push elsewhere leaves it as it is.
	recordedRemote := resolveEffectiveRemote(stateDir, input.TargetService, "")
	elsewhere := pushesElsewhere(recordedRemote, effectiveRemote)
	named := checkoutRemoteFor(ctx, sshDeployer, hostname, workingDir, effectiveRemote)
	remote, setOrigin := checkoutPushRemoteFor(ctx, sshDeployer, hostname, workingDir, named, effectiveRemote), ""
	if named != configuredRemote && !elsewhere {
		remote, setOrigin = configuredRemote, effectiveRemote
	}
	cmd := ops.BuildGitPushCommand(workingDir, setOrigin, branch)
	if elsewhere || remote != configuredRemote {
		cmd = ops.BuildGitPushAsideCommand(workingDir, remote, branch)
	}

	output, err := sshDeployer.ExecSSH(ctx, hostname, cmd)
	if err != nil {
		// Run the classifier so credential-class git failures land as
		// FailureClassCredential instead of generic Network — the recovery
		// (rotate GIT_TOKEN vs check connectivity) differs (E2).
		classification := classifyTransportError(err, "git-push", configFile)
		category := topology.FailureClassNetwork
		if classification != nil {
			category = classification.Category
		}
		// Token-rotation degradation: when a previously probe-verified
		// configured state hits a credential failure during push, the
		// most likely cause is upstream PAT rotation/revocation. Degrade
		// meta.GitPushState to broken so the next launch source-control
		// gate refuses cleanly + chains the agent into git-push-setup
		// for a fresh probe — instead of letting the stale "configured"
		// flag surface a launch as ready when its push wouldn't work.
		// A rejection by another repository (remoteUrl) says nothing of it.
		if category == topology.FailureClassCredential {
			degradeGitPushStateToBroken(stateDir, input.TargetService, effectiveRemote)
		}
		// Surface the real git stderr — "ssh <host>: exit status 1" alone
		// hides the actionable reason (non-fast-forward, auth rejected, repo
		// missing), which sits in the command output. Parity with the local
		// git-push path (handleLocalGitPush, which already truncates stderr).
		detail := gitPushErrorDetail(err, output)

		// GF-11: a non-fast-forward rejection is a structured, non-
		// destructive decision (rebase / merge / replace-remote) that
		// belongs to the user — never the generic SSH_DEPLOY_FAILED, and
		// zcp never force-pushes or merges on its own to resolve it.
		if ops.IsNonFastForwardRejection(detail) {
			if setOrigin != "" {
				// The push named the address; origin may still push elsewhere.
				remote = checkoutPushRemoteFor(ctx, sshDeployer, hostname, workingDir, configuredRemote, effectiveRemote)
			}
			rejection := classifyGitPushNonFastForward(sshGitRunner(ctx, sshDeployer, hostname, workingDir), checkoutGitCall(stateDir, hostname, workingDir), remote, effectiveRemote, branch)
			end := refused(fmt.Sprintf("git-push rejected non-fast-forward: %s", detail), topology.FailureClassConfig)
			return convertError(
				newGitPushNonFastForwardError(hostname, detail),
				WithFailureClassification(classification),
				WithGitPushRejection(rejection),
				WithRecoveryStatus(),
				WithEnd(end),
			)
		}

		end := refused(fmt.Sprintf("git-push failed: %s", detail), category)
		failed := "git-push from " + hostname + " failed" + platform.ClassOf(err).Note()
		pushErr := platform.NewPlatformError(
			platform.ErrSSHDeployFailed,
			failed+": "+detail,
			"See the git error above and `failureClassification` for the specific fix. Common cases: non-fast-forward pushes are classified as GIT_PUSH_NON_FAST_FORWARD, not this generic error; protected branch (the ref was refused by a pre-receive hook, NOT a credential fault) → push a topic branch and open a pull request, and do not rotate the token; auth rejected → re-run zerops_workflow action=\"git-push-setup\" with a fresh PAT; GIT_TOKEN missing → restart the runtime via zerops_manage action=\"restart\" then retry.",
		)
		pushErr.Cause = err
		return convertError(pushErr, WithFailureClassification(classification), WithEnd(end))
	}

	landed := pushLanded(branch, string(output))
	if landed != branch {
		builds = pushBuildsOf(ctx, client, projectID, stateDir, input.TargetService, landed)
	}
	result := &ops.GitPushResult{
		Status:    "PUSHED",
		RemoteURL: effectiveRemote,
		Branch:    landed,
		Message:   fmt.Sprintf("Code pushed from %s to %s (branch: %s)", hostname, effectiveRemote, landed),
	}

	// Check for "Everything up-to-date" in output.
	if strings.Contains(string(output), "Everything up-to-date") {
		result.Status = statusNothingToPush
		result.Message = fmt.Sprintf("Nothing to push from %s — remote is up to date", hostname)
	}

	// The push is recorded as a deploy only when a build can follow it (GF-13,
	// docs/spec-workflows.md §12.6): something was sent, and an integration
	// builds from it.
	trackable := result.Status != statusNothingToPush && !elsewhere && len(builds.on) > 0
	if trackable {
		_ = recordGitPush(stateDir, builds.on, input.Setup, commit, pushedAt)
	}

	// The dirty-tree warning (F1a) leads: it names work that did NOT ship.
	input.RemoteURL = "" // it may carry a token, and nothing after the push needs it
	steps := gitPushSteps{Result: result, Input: input, ConfigFile: configFile, PushedAt: pushedAt, Commit: commit}
	for _, warn := range []string{dirtyWarn, dirtyNotRun, validationNotRun} {
		if warn != "" {
			steps.Warnings = append(steps.Warnings, warn)
		}
	}
	var kept *keptCall
	if trackable {
		steps.Targets = builds.on
		steps.Warnings = append(steps.Warnings, builds.warnings...)
		if len(builds.beside) > 0 {
			steps.Warnings = append(steps.Warnings, pushedBesideTrigger(hostname, landed, landed != branch, builds.beside))
		}
		// A build follows the push: another zcp goes on with it when this one ends.
		ctx = deployFollowUpContext(ctx)
		kept = keepCall(ctx, keptGitPush, steps)
		defer kept.done()
	}
	if result.Status == statusNothingToPush {
		// Nothing was transmitted, so no integration build will fire — skip the
		// build watch (it would emit a false "Push landed…" nextActions). A
		// dirty tree is the usual cause: the dirtyWarn below already names the
		// uncommitted changes and the commit contract.
		switch {
		case dirtyWarn != "":
			result.NextActions = `Commit the changes listed in warnings (git-push pushes the committed HEAD only), then re-run zerops_deploy strategy="git-push".`
		case dirtyNotRun != "":
			result.NextActions = "The remote already has this HEAD. Whether uncommitted changes were left behind is unknown: the check did not run (warnings say why)."
		default:
			result.NextActions = "Working tree is clean and the remote already has this HEAD — nothing to deploy."
		}
	}
	if elsewhere {
		if result.Status != statusNothingToPush {
			result.NextActions = pushedElsewhere(hostname, recordedRemote)
		}
		return answerGitPush(ctx, stateDir, client, projectID, rt, result, steps.Warnings)
	}
	if len(builds.on) == 0 && len(builds.beside) > 0 && result.Status != statusNothingToPush {
		result.NextActions = pushedBesideTrigger(hostname, landed, landed != branch, builds.beside)
		return answerGitPush(ctx, stateDir, client, projectID, rt, result, steps.Warnings)
	}
	return finishGitPush(ctx, KeptCallDeps{Client: client, LogFetcher: logFetcher, ProjectID: projectID, StateDir: stateDir, RtInfo: rt}, steps, false, kept, onProgress)
}

// keptGitPush is the tool of a kept git-push deploy's record.
const keptGitPush = "zerops_deploy_git_push"

// gitPushSteps is a push that ran: what following the builds an integration
// makes of it and answering the call need.
type gitPushSteps struct {
	Result     *ops.GitPushResult `json:"result"`
	Input      DeploySSHInput     `json:"input"`
	ConfigFile string             `json:"configFile,omitempty"`
	PushedAt   time.Time          `json:"pushedAt"`
	// Commit is what the push sent, "" when git did not say it.
	Commit   string   `json:"commit,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	// Targets are the services the push builds; a record an older zcp kept names
	// none.
	Targets []string `json:"targets,omitempty"`
	// Builds are the push's builds seen so far, by the service they build.
	Builds map[string]string `json:"builds,omitempty"`
}

// finishGitPush follows what an integration builds from the push to its end,
// records it and answers the call; takenUp is a push another zcp made, and
// kept (nil: none) the record that learns of each build.
func finishGitPush(ctx context.Context, d KeptCallDeps, steps gitPushSteps, takenUp bool, kept *keptCall, onProgress ops.ProgressCallback) *mcp.CallToolResult {
	if steps.Result.Status != statusNothingToPush {
		// L1 build watch (spec-git-delivery-target §6.1): the push IS the
		// deploy, so follow the integration-triggered build to terminal the
		// way ZCP's own deploys are followed — discovery (new appVersion on
		// the build target at-or-after the push) → poll to terminal → build
		// logs + classification on FAILED → auto-record on ACTIVE. The manual
		// zerops_events + record-deploy bridge survives as the RECOVERY path
		// (watch timeout, compaction), never the happy path.
		finishGitPushWithBuildWatch(ctx, d, &steps, takenUp, kept, onProgress)
	}

	// Container-side trackTriggerMissingWarning parity (deploy-decomp P4
	// R6). Surfaces the soft warning when the push succeeded but no
	// ZCP-managed BuildIntegration is configured — same shape as the
	// local-git path at deploy_local_git.go:212. UTILITY framing: the
	// user may still have independent CI/CD that ZCP doesn't track.
	warnings := steps.Warnings
	if warn := trackTriggerMissingWarning(d.StateDir, steps.Input.TargetService); warn != "" {
		warnings = append(warnings, warn)
	}

	return answerGitPush(ctx, d.StateDir, d.Client, d.ProjectID, d.RtInfo, steps.Result, warnings)
}

func answerGitPush(ctx context.Context, stateDir string, client platform.Client, projectID string, rt runtime.Info, result *ops.GitPushResult, warnings []string) *mcp.CallToolResult {
	return jsonResult(deployGitPushResponse{
		GitPushResult:    result,
		Warnings:         warnings,
		WorkSessionState: sessionAnnotationsForRuntime(stateDir, rt),
		Envelope:         freshEnvelope(ctx, stateDir, client, projectID, rt),
	})
}

// pushedElsewhere says what a push to another repository than the recorded
// one leaves to do.
func pushedElsewhere(hostname, recorded string) string {
	return fmt.Sprintf("This was a one-off: %s keeps its repository %s, and nothing here builds from this push. Deliver the work with zerops_deploy targetService=%q strategy=\"git-push\" without remoteUrl.", hostname, recorded, hostname)
}

// pushedBesideTrigger says which services a push that landed as branch does not
// build. Where remote.origin.push renamed it, the push it offers names its
// destination, which git renames no more.
func pushedBesideTrigger(source, branch string, renamed bool, beside []besideTarget) string {
	said := make([]string, 0, len(beside))
	for _, one := range beside {
		if one.tags {
			tags := "tags"
			if one.trigger != "" {
				tags += " matching " + one.trigger
			}
			said = append(said, fmt.Sprintf("The webhook for %s builds only %s. This push of %q starts no build there and is not recorded as its deploy.", one.host, tags, branch))
			continue
		}
		offered := one.trigger
		if renamed {
			offered += ":" + one.trigger
		}
		said = append(said, fmt.Sprintf("The build integration of %s is set to build pushes to %q, so this push of %q starts no build there and is not recorded as its deploy. To deploy it there, bring it into %q and push that branch: zerops_deploy targetService=%q strategy=\"git-push\" branch=%q.", one.host, one.trigger, branch, one.trigger, source, offered))
	}
	return strings.Join(said, " ")
}

// deployGitPushResponse wraps the push-git result with the structured
// WorkSessionState lifecycle signal (F5 closure). Same shape as the
// local/batch wrappers; the three exist because their underlying result
// types differ and Go can't embed an interface-typed field the way we'd
// want.
type deployGitPushResponse struct {
	*ops.GitPushResult
	Warnings         []string          `json:"warnings,omitempty"`
	WorkSessionState *WorkSessionState `json:"workSessionState,omitempty"`
	// Envelope is the post-mutation lifecycle state (docs/spec-mate.md §1.3).
	// Absent when its computation failed — the rest of the response is
	// unaffected.
	Envelope *workflow.StateEnvelope `json:"envelope,omitempty"`
}

// finishGitPushWithBuildWatch follows every build an integration makes of the
// push to its end (spec-git-delivery-target §6.1), records each on the service
// it builds, and tells them in the push's result. A push that nothing builds
// from says what the agent can do instead.
func finishGitPushWithBuildWatch(ctx context.Context, d KeptCallDeps, steps *gitPushSteps, takenUp bool, kept *keptCall, onProgress ops.ProgressCallback) {
	input, result := steps.Input, steps.Result
	manualBridge := fmt.Sprintf(
		"Watch the build via zerops_events serviceHostname=%q until Status=ACTIVE, then ack with zerops_workflow action=\"record-deploy\" targetService=%q.",
		input.TargetService, input.TargetService,
	)

	meta, _ := workflow.FindServiceMeta(d.StateDir, input.TargetService)
	if meta == nil {
		result.NextActions = manualBridge
		return
	}
	builds := anticipatedBuilds(meta)
	if len(builds) == 0 {
		builds = []topology.StageRef{{Hostname: meta.Hostname}}
	}
	if len(steps.Targets) > 0 {
		builds = slices.DeleteFunc(builds, func(b topology.StageRef) bool { return !slices.Contains(steps.Targets, b.Hostname) })
	}
	buildHost := builds[0].Hostname
	result.BuildTarget = buildHost
	if len(builds) > 1 {
		for _, b := range builds {
			result.BuildTargets = append(result.BuildTargets, b.Hostname)
		}
	}

	// No integration declared → nothing will fire. Surface the standing
	// three-way choice (spec-git-delivery-target §2, L1-incomplete) —
	// never a silent PUSHED.
	if meta.BuildIntegration == "" || meta.BuildIntegration == topology.BuildIntegrationNone {
		result.NextActions = fmt.Sprintf(
			"Push landed, but NO build integration is wired — nothing rebuilds %s from the repo. Choose: (1) wire it (recommended): zerops_workflow action=\"build-integration\" service=%q integration=\"actions|webhook\"; (2) one-time sync deploy: zerops_deploy targetService=%q breakGlass=true; (3) leave the service on its current version. %s",
			quotedHostList(builds), meta.Hostname, meta.Hostname, manualBridge,
		)
		return
	}

	if d.Client == nil || d.ProjectID == "" {
		result.NextActions = manualBridge
		return
	}
	// One commit, all parts (spec-mate §2.8a): every service of builds is built from the push.
	built := make([]*ops.DeployResult, 0, len(builds))
	for _, build := range builds {
		one := d.watchIntegrationBuildOn(ctx, steps, kept, onProgress, build.Hostname)
		attempt := gitPushAttempt(input.Setup, steps.PushedAt)
		attempt.End = one.End
		recordPushEnd(d.StateDir, build.Hostname, attempt, takenUp)
		built = append(built, one)
	}
	tellPushEnds(steps, built, meta.BuildIntegration, takenUp)
}

// gitPushAttempt is a push made at pushedAt as a deploy of what it builds.
func gitPushAttempt(setup string, pushedAt time.Time) workflow.DeployAttempt {
	return workflow.DeployAttempt{AttemptedAt: pushedAt.UTC().Format(time.RFC3339), Strategy: deployStrategyGitPush, Setup: setup}
}

// recordGitPush records a push that went out, on each of targets, the services
// an integration builds from it. Its end is open until a build is read.
func recordGitPush(stateDir string, targets []string, setup, commit string, pushedAt time.Time) error {
	var failed error
	for _, target := range targets {
		attempt := gitPushAttempt(setup, pushedAt)
		attempt.SHA, attempt.End = commit, deployend.Unseen(target, nil, "", pushedAt)
		failed = errors.Join(failed, workflow.RecordDeployAttempt(stateDir, target, attempt))
	}
	return failed
}

// refusedGitPush is the end of a push from source that did not go out. It is
// recorded on each of targets, the services the push would have built, unless
// record is false.
func refusedGitPush(stateDir, source string, targets []string, setup, said string, class topology.FailureClass, record bool) deployend.End {
	now := time.Now()
	attempt := gitPushAttempt(setup, now)
	if len(targets) == 0 {
		meta, _ := workflow.FindServiceMeta(stateDir, source)
		targets = deployBuildHosts(source, anticipatedBuilds(meta))
	}
	fix := fmt.Sprintf("Fix what the reason names, then push again: zerops_deploy targetService=%q strategy=\"git-push\".", source)
	var first deployend.End
	for i, target := range targets {
		attempt.End = deployend.NotSent(target, class, said, fix, now)
		if i == 0 {
			first = attempt.End
		}
		if record {
			_ = workflow.RecordDeployAttempt(stateDir, target, attempt)
		}
	}
	return first
}

// recordPushEnd records how the build of a push on target ended, in place of
// the open attempt recordGitPush left when the work session holds it.
func recordPushEnd(stateDir, target string, attempt workflow.DeployAttempt, takenUp bool) {
	ws, _ := workflow.CurrentWorkSession(stateDir)
	if open, isOpen := workflow.OpenDeploy(ws, target); isOpen && open.AttemptedAt == attempt.AttemptedAt {
		_ = workflow.SettleDeploy(stateDir, target, open, attempt.End)
		return
	}
	recordEndedAttempt(stateDir, target, attempt, takenUp)
}

// gitPushStatusDelivered is a push whose integration build landed ACTIVE.
const gitPushStatusDelivered = "DELIVERED"

// watchIntegrationBuildOn follows the build an integration makes of the push
// on buildHost and tells how it ended.
func (d KeptCallDeps) watchIntegrationBuildOn(ctx context.Context, steps *gitPushSteps, kept *keptCall, onProgress ops.ProgressCallback, buildHost string) *ops.DeployResult {
	result := &ops.DeployResult{TargetService: buildHost}
	unseen := func(last *platform.AppVersionEvent, err error) *ops.DeployResult {
		refusal := ""
		if err != nil {
			refusal = refusedRead(ctx, err, "the build of this push")
		}
		result.SetEnd(deployend.Unseen(buildHost, last, refusal, time.Now()))
		return result
	}
	service, err := ops.LookupService(ctx, d.Client, d.ProjectID, buildHost)
	if err != nil {
		return unseen(nil, err)
	}
	result.TargetServiceID = service.ID
	watch, err := ops.WatchIntegrationBuild(ctx, d.Client, service.ID, ops.IntegrationPush{At: steps.PushedAt, BuildID: steps.Builds[buildHost],
		ProjectID: d.ProjectID, Commit: steps.Commit,
		Seen: func(versionID string) {
			if steps.Builds == nil {
				steps.Builds = map[string]string{}
			}
			steps.Builds[buildHost] = versionID
			kept.noteSteps(*steps)
		}}, onProgress)
	switch {
	case err != nil || !watch.Observed || watch.TimedOut:
		return unseen(watch.Event, err)
	case watch.Event.Status.Runs() && !watch.Event.PipelineFailed():
		result.SetEnd(deployend.Read(buildHost, watch.Event, deployend.Cause{}, time.Now()))
	default:
		d.tellFailedEnd(ctx, result, watch.Event, nil, steps.ConfigFile, 100)
	}
	return result
}

// tellPushEnds writes into the push's result how each build of it ended: the
// open ones first, then the failed and cancelled ones, then the deployed. A
// failed one leads what the agent does next.
func tellPushEnds(steps *gitPushSteps, built []*ops.DeployResult, integration topology.BuildIntegration, takenUp bool) {
	source, result := steps.Input.TargetService, steps.Result
	var open, failed, cancelled, landed []*ops.DeployResult
	for _, one := range built {
		result.Warnings = append(result.Warnings, one.Warnings...)
		switch {
		case one.End.Deployed():
			landed = append(landed, one)
		case one.End.Open():
			open = append(open, one)
		case one.End.Failed():
			failed = append(failed, one)
		default:
			cancelled = append(cancelled, one)
		}
	}
	for _, one := range slices.Concat(open, failed, cancelled, landed) {
		result.Ends = append(result.Ends, one.End)
	}
	landedOn := make([]topology.StageRef, 0, len(landed))
	for _, one := range landed {
		landedOn = append(landedOn, topology.StageRef{Hostname: one.TargetService})
	}
	pending := slices.Concat(failed, cancelled, open)
	first := slices.Concat(pending, landed)[0]
	result.BuildObserved = first.End.Version() != ""
	if len(pending) == 0 {
		result.Status = gitPushStatusDelivered
		result.VerifyTarget = first.TargetService
		result.AutoRecorded = !takenUp
		recorded := ""
		if len(landed) == 1 {
			if !takenUp {
				recorded = " Deploy auto-recorded — no record-deploy ack needed."
			}
			result.Message = fmt.Sprintf("Code pushed from %s and the integration build landed on %s (ACTIVE).%s", source, first.TargetService, recorded)
			result.NextActions = fmt.Sprintf("Run zerops_verify serviceHostname=%q for runtime state.", first.TargetService)
			return
		}
		if !takenUp {
			recorded = " Deploys auto-recorded — no record-deploy ack needed."
		}
		result.Message = fmt.Sprintf("Code pushed from %s and the integration builds landed on %s (ACTIVE).%s", source, hostList(landedOn), recorded)
		result.NextActions = fmt.Sprintf("Run zerops_verify on each of %s for runtime state.", hostList(landedOn))
		return
	}
	result.BuildLogs, result.RuntimeLogs = first.BuildLogs, first.RuntimeLogs
	result.FailureClassification = first.FailureClassification
	var said, next []string
	if result.Message != "" {
		said = append(said, result.Message)
	}
	if len(landed) > 0 {
		next = append(next, fmt.Sprintf("Landed on %s (ACTIVE).", hostList(landedOn)))
	}
	for _, one := range pending {
		said = append(said, one.End.Line())
		step := one.End.Next()
		if len(built) > 1 {
			step = "On " + one.TargetService + ": " + step
		}
		next = append(next, step)
	}
	if len(failed)+len(cancelled) > 0 {
		next = append(next, "A fix goes out as a commit and a new push; the same commit again is that build run again in its integration.")
	}
	if slices.ContainsFunc(open, func(one *ops.DeployResult) bool { return one.End.Version() == "" }) {
		next = append(next, fmt.Sprintf("When no build shows, check the repository's CI runs and the service's pipeline: the %q integration may be slow or broken.", integration))
	}
	result.Message, result.NextActions = strings.Join(said, ". "), strings.Join(next, " ")
}
