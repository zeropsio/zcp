package tools

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/deployend"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// localGitPushPreDeployValidate runs the pre-push validation the remote
// build will repeat: zerops.yaml schema validation + the env-ref preflight
// (DEPLOY-3 — parity with the container git-push path, so a bad ${peer_var}
// surfaces actionable feedback now instead of a delayed opaque remote build
// failure). Returns (errResponse, recordMsg, recordClass) when a check
// fails so the caller records the attempt + returns; (nil, "", "") on pass.
// A target that cannot be read skips the validation, and skipped says so and
// why — the push still goes through (validation is best-effort).
func localGitPushPreDeployValidate(ctx context.Context, client platform.Client, projectID, stateDir, hostname, inputSetup, workingDir string) (resp *mcp.CallToolResult, recordMsg string, recordClass topology.FailureClass, skipped string) {
	setupName := inputSetup
	yamlContent := readLocalZeropsYaml(workingDir)
	if yamlContent != "" {
		if resolvedSetup, err := recordDeploySetupMetaFromContent(stateDir, hostname, inputSetup, yamlContent); err != nil {
			return convertError(platform.NewPlatformError(
				platform.ErrPreflightFailed,
				fmt.Sprintf("failed to record deployed setup metadata for %s: %v", hostname, err),
				"Retry after the local .zcp/state directory is writable; verify needs this metadata to distinguish HTTP services from workers.",
			), WithRecoveryStatus()), "deployed setup metadata record failed: " + err.Error(), topology.FailureClassConfig, ""
		} else if resolvedSetup != "" {
			setupName = resolvedSetup
		}
	}
	if setupName == "" {
		setupName = hostname
	}
	if client == nil || projectID == "" {
		return nil, "", "", ""
	}
	target, err := ops.LookupService(ctx, client, projectID, hostname)
	if err != nil {
		return nil, "", "", fmt.Sprintf("zerops.yaml was not validated before the push: %q could not be read%s: %v", hostname, platform.ClassOf(err).Note(), err)
	}
	if vErr := ops.RunPreDeployValidation(ctx, client, target, setupName, workingDir); vErr != nil {
		return convertError(vErr, WithRecoveryStatus()), fmt.Sprintf("zerops.yaml validation failed: %v", vErr), topology.FailureClassConfig, ""
	}
	if yamlContent != "" {
		if resp, detail := gitPushEnvRefPreflight(ctx, client, projectID, hostname, setupName, yamlContent); resp != nil {
			return resp, "env-var pre-flight failed: " + detail, topology.FailureClassConfig, ""
		}
	}
	return nil, "", "", ""
}

// readLocalZeropsYaml reads the local zerops.yaml (zerops.yml fallback)
// from workingDir, returning "" when neither exists or on read error.
// Used by the local git-push env-ref preflight (DEPLOY-3).
func readLocalZeropsYaml(workingDir string) string {
	for _, name := range []string{"zerops.yaml", "zerops.yml"} {
		if data, err := os.ReadFile(filepath.Join(workingDir, name)); err == nil {
			return string(data)
		}
	}
	return ""
}

// localGitRunner adapts the local git binary into an ops.GitRunner: each
// call runs `git -C workingDir <args...>` with terminal prompts disabled.
// Used to probe remote divergence (ops.ProbeGitDivergence) after a
// GIT_PUSH_NON_FAST_FORWARD rejection — never to push or mutate anything.
// Unlike the container path, no credential helper is injected here: local
// git-push already authenticates via the user's own local credentials
// (SSH agent, OS credential manager), and the fetch step inherits them the
// same way the push did.
func localGitRunner(ctx context.Context, workingDir string) ops.GitRunner {
	return func(args ...string) (string, error) {
		return runGitWithEnv(ctx, workingDir, []string{"GIT_TERMINAL_PROMPT=0"}, args...)
	}
}

// handleLocalGitPush performs `git push` from the user's local git repo
// without ever touching the user's credentials — the local git binary
// inherits whatever auth the user has configured (SSH keys, macOS
// Keychain, credential manager). No GIT_TOKEN, no tool-managed credential. ZCP's role is
// orchestration: validate the repo state, resolve branch, run push,
// record the attempt.
//
// Fail-fast pre-flights (in order):
//  1. workingDir is a git repo.
//  2. HEAD points at a commit.
//  3. origin remote resolvable — set via RemoteURL if not already configured
//     (auto-add only when the user explicitly passed a URL; if origin exists
//     with a different URL we refuse rather than silently rewrite).
//
// Dirty-tree warning is non-blocking; the push still goes through.
// GIT_TERMINAL_PROMPT=0 so a passphrase-protected key without an agent
// fails fast instead of hanging the MCP channel.
func handleLocalGitPush(ctx context.Context, client platform.Client, projectID string, authInfo auth.Info, input DeployLocalInput, stateDir string) *mcp.CallToolResult {
	hostname := input.TargetService
	workingDir := input.WorkingDir
	if workingDir == "" {
		workingDir = "."
		if cwd, err := os.Getwd(); err == nil {
			workingDir = cwd
		}
	}
	branch, branchErr := localPushBranch(ctx, input.Branch, workingDir)
	builds := pushBuildsOf(ctx, client, projectID, stateDir, hostname, branch)
	// A push no build can ever follow records no failure either (GF-13).
	elsewhere := false
	refused := func(said string, class topology.FailureClass) deployend.End {
		return refusedGitPush(stateDir, hostname, builds.on, input.Setup, said, class, !elsewhere && len(builds.on) > 0)
	}

	// Meta-based source-of-push + setup-state pre-flight (deploy-decomp P4).
	// Parity with handleGitPush — local + container reject identical shapes.
	if blocked := gitPushMetaPreflight(stateDir, hostname, refused, false); blocked != nil {
		return blocked
	}

	// Pre-push zerops.yaml validation + env-ref preflight (DEPLOY-3).
	// Extracted to keep handleLocalGitPush under the maintainability-index
	// ceiling; the helper validates the candidate the remote build will
	// consume (schema + ${peer_var} refs) before the push transmits.
	var warnings []string
	resp, msg, class, skipped := localGitPushPreDeployValidate(ctx, client, projectID, stateDir, hostname, input.Setup, workingDir)
	if resp != nil {
		refused(msg, class)
		return resp
	}
	if skipped != "" {
		warnings = append(warnings, skipped)
	}

	// 1–2. The working dir is a git repo with a commit on HEAD.
	if blocked := localGitRepoPreflight(ctx, workingDir, refused); blocked != nil {
		return blocked
	}

	// 3. Resolve effective remote URL via shared helper — see
	// deploy_git_push.go::resolveEffectiveRemote for the rationale.
	effectiveRemote := resolveEffectiveRemote(stateDir, hostname, input.RemoteURL)

	// 4. Resolve origin URL.
	// git exits non-zero when origin is not set; its words say so, or why
	// else origin could not be read.
	currentOrigin, originErr := runGit(ctx, workingDir, "remote", "get-url", "origin")
	current := topology.RepoURLWithoutCredential(strings.TrimSpace(currentOrigin))
	// A push to another repository than the recorded one goes to its address:
	// it leaves a checkout without origin as it is.
	recorded, pushTo := resolveEffectiveRemote(stateDir, hostname, ""), configuredRemote
	switch {
	case current == "" && effectiveRemote == "":
		end := refused("no origin + no remoteUrl + no stamped meta.RemoteURL", topology.FailureClassConfig)
		return convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			fmt.Sprintf("no origin remote configured (git said: %v), no remoteUrl provided, and no remote stamped in service meta", originErr),
			"Either configure origin in your repo (git remote add origin <url>), pass remoteUrl=<url> on this call, or run zerops_workflow action=\"git-push-setup\" service=<hostname> remoteUrl=<url> first.",
		), WithRecoveryStatus(), WithEnd(end))
	case current == "" && pushesElsewhere(recorded, effectiveRemote):
		elsewhere, pushTo = true, effectiveRemote
	case current == "" && effectiveRemote != "":
		if _, err := runGit(ctx, workingDir, "remote", "add", "origin", effectiveRemote); err != nil {
			end := refused(fmt.Sprintf("git remote add origin failed: %v", err), topology.FailureClassConfig)
			return convertError(platform.NewPlatformError(
				platform.ErrInvalidParameter,
				fmt.Sprintf("git remote add origin %s failed: %v", effectiveRemote, err),
				"",
			), WithRecoveryStatus(), WithEnd(end))
		}
	case current != "" && input.RemoteURL != "" && !topology.SameRepoURL(current, effectiveRemote):
		end := refused("remoteUrl mismatch with existing origin", topology.FailureClassConfig)
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("origin is %q, you passed remoteUrl=%q — ZCP won't silently rewrite the remote", current, effectiveRemote),
			"Reconcile manually (git remote set-url origin <url>) or re-run without remoteUrl to use the configured origin.",
		), WithRecoveryStatus(), WithEnd(end))
	case current != "" && recorded != "":
		current = originPushAddress(ctx, workingDir, recorded, current)
		effectiveRemote = current
		elsewhere = pushesElsewhere(recorded, current)
	}

	if branchErr != nil {
		end := refused(fmt.Sprintf("detect branch: %v", branchErr), topology.FailureClassConfig)
		return convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			fmt.Sprintf("could not detect branch in %s: %v", workingDir, branchErr),
			"Pass branch=<name> explicitly, or check your repo state.",
		), WithRecoveryStatus(), WithEnd(end))
	}

	// 5. Dirty-tree warning (non-blocking) — shared owner with the container
	// path (handleGitPush) via dirtyTreeWarning so the "committed HEAD only"
	// contract is stated once and cannot drift between the two git-push halves.
	if warn := localGitTreeWarning(ctx, workingDir); warn != "" {
		warnings = append(warnings, warn)
	}

	withKey, err := filesWithKeyInPush(ctx, workingDir, branch, keyOf(authInfo))
	if err != nil {
		return handleLocalGitPushFailure(ctx, hostname, pushTo, effectiveRemote, branch, workingDir, err, refused)
	}
	if len(withKey) > 0 {
		names := strings.Join(withKey, ", ")
		end := refused("commits hold a key: "+names, topology.FailureClassConfig)
		return convertError(platform.NewPlatformError(
			platform.ErrPreflightFailed,
			fmt.Sprintf("nothing was pushed: commits of %s that origin does not have hold %s with this project's key or passwords", branch, names),
			"Take it out of those commits too, since a push sends every one of them (git commit --amend, or a rebase). "+ops.KeyInGitAdvice(withKey),
		), WithRecoveryStatus(), WithEnd(end))
	}

	// 6. Push with prompt disabled so credential failures are fast and visible.
	// runGitPushCapture, not runGitWithEnv: `git push` writes its routine
	// status line ("Everything up-to-date") to stderr, not stdout — unlike
	// every other command this file runs, whose callers parse a clean
	// stdout (branch name, porcelain status).
	commit := ""
	if args := pushedCommitArgs(branch); len(builds.on)+len(builds.beside) > 0 && args != nil {
		if out, err := runGit(ctx, workingDir, args...); err == nil {
			commit = wholeCommit(out)
		}
	}
	pushedAt := time.Now()
	pushOut, pushErrOut, pushErr := runGitPushCapture(ctx, workingDir,
		[]string{"GIT_TERMINAL_PROMPT=0"},
		"push", "--no-follow-tags", pushTo, branch,
	)
	if pushErr != nil {
		return handleLocalGitPushFailure(ctx, hostname, pushTo, effectiveRemote, branch, workingDir, pushErr, refused)
	}

	status2 := "PUSHED"
	message := fmt.Sprintf("Pushed %s to origin (%s)", branch, currentEffectiveOrigin(current, effectiveRemote))
	if elsewhere {
		message = fmt.Sprintf("Pushed %s to %s", branch, effectiveRemote)
	}
	if strings.Contains(pushOut, "Everything up-to-date") || strings.Contains(pushErrOut, "Everything up-to-date") {
		status2 = statusNothingToPush
		message = fmt.Sprintf("Nothing to push on %s — remote already up-to-date", branch)
	}

	result := &ops.GitPushResult{
		Status:    status2,
		RemoteURL: currentEffectiveOrigin(current, effectiveRemote),
		Branch:    branch,
		Message:   message,
	}

	landed := pushLanded(branch, pushOut+pushErrOut)
	if landed != branch {
		result.Branch = landed
		builds = pushBuildsOf(ctx, client, projectID, stateDir, hostname, landed)
	}
	push := localPush{input: input, commit: commit, at: pushedAt, builds: builds, renamed: landed != branch, result: result}
	if elsewhere {
		push.elsewhereThan = recorded
	}
	return push.answer(ctx, client, projectID, stateDir, warnings)
}

// localPush is a push from the person's machine that ran.
type localPush struct {
	input         DeployLocalInput
	commit        string // "" when git did not say it
	at            time.Time
	builds        pushBuilds
	renamed       bool   // by remote.origin.push, so it landed as result.Branch
	elsewhereThan string // the recorded repository it did not go to
	result        *ops.GitPushResult
}

// answer records the push as a deploy when a build follows it and says what is
// left to do. Nothing watches the build here: its ends stay open until
// record-deploy reads them (GF-13, docs/spec-workflows.md §12.6).
func (p localPush) answer(ctx context.Context, client platform.Client, projectID, stateDir string, warnings []string) *mcp.CallToolResult {
	hostname, result := p.input.TargetService, p.result
	hosts := p.builds.on
	if len(hosts) == 0 {
		meta, _ := workflow.FindServiceMeta(stateDir, hostname)
		hosts = deployBuildHosts(hostname, anticipatedBuilds(meta))
	}
	if localGitPushTrackable(result.Status, p.elsewhereThan == "" && len(p.builds.on) > 0) {
		if err := recordGitPush(stateDir, p.builds.on, p.input.Setup, p.commit, p.at); err != nil {
			warnings = append(warnings, fmt.Sprintf("the push from %q is not recorded as a deploy in the work session, so status does not ask how it ended: %v", hostname, err))
		}
		for _, target := range hosts {
			result.Ends = append(result.Ends, deployend.Unseen(target, nil, "", p.at))
		}
		warnings = append(warnings, p.builds.warnings...)
		if len(p.builds.beside) > 0 {
			warnings = append(warnings, pushedBesideTrigger(hostname, result.Branch, p.renamed, p.builds.beside))
		}
	}
	switch {
	case p.elsewhereThan != "":
		result.NextActions = pushedElsewhere(hostname, p.elsewhereThan)
	case len(p.builds.on) == 0 && len(p.builds.beside) > 0 && result.Status != statusNothingToPush:
		result.NextActions = pushedBesideTrigger(hostname, result.Branch, p.renamed, p.builds.beside)
	default:
		result.NextActions = fmt.Sprintf(
			"Watch the build via zerops_events serviceHostname=%q until Status=ACTIVE, then ack with zerops_workflow action=\"record-deploy\" targetService=%q. The push transmitted bytes; the platform build runs async and FirstDeployedAt will not stamp until you bridge it.",
			hosts[0], hosts[0],
		)
		if len(hosts) > 1 {
			result.NextActions += " Do the same for " + strings.Join(hosts[1:], ", ") + "."
		}
		// Without an integration the push succeeded and nothing builds from it.
		if warn := trackTriggerMissingWarning(stateDir, hostname); warn != "" {
			warnings = append(warnings, warn)
		}
	}

	// deploy_local_git always runs on a developer box — zero-value runtime.Info.
	return jsonResult(localGitPushResponse{
		GitPushResult:    result,
		Warnings:         warnings,
		WorkSessionState: sessionAnnotations(stateDir),
		Envelope:         freshEnvelope(ctx, stateDir, client, projectID, runtime.Info{}),
	})
}

// originPushAddress is where a push to origin goes: a checkout can fetch from
// one repository and push to several others. It is the recorded repository when
// one of them is, the last of them when none is, and fetched, origin's fetch
// address, when git does not answer.
func originPushAddress(ctx context.Context, workingDir, recorded, fetched string) string {
	destinations, err := runGit(ctx, workingDir, "remote", "get-url", "--push", "--all", "origin")
	if err != nil {
		return fetched
	}
	address := fetched
	for line := range strings.Lines(destinations) {
		address = topology.RepoURLWithoutCredential(strings.TrimSpace(line))
		if !pushesElsewhere(recorded, address) {
			break
		}
	}
	return address
}

// originPushesOnlyTo reports whether a push to origin from run's checkout goes
// to the recorded repository and nowhere else; true when git does not answer.
func originPushesOnlyTo(run ops.GitRunner, recorded string) bool {
	destinations, err := run("remote", "get-url", "--push", "--all", "origin")
	if err != nil {
		return true
	}
	for line := range strings.Lines(destinations) {
		if pushesElsewhere(recorded, topology.RepoURLWithoutCredential(strings.TrimSpace(line))) {
			return false
		}
	}
	return true
}

// localPushBranch is the branch a push sends: the one named, else the branch
// checked out in workingDir.
func localPushBranch(ctx context.Context, named, workingDir string) (string, error) {
	if named != "" {
		return named, nil
	}
	out, err := runGit(ctx, workingDir, "rev-parse", "--abbrev-ref", "HEAD")
	return strings.TrimSpace(out), err
}

// localGitRepoPreflight refuses a working dir that is no git repo or has no
// commit on HEAD, in git's own words; nil when both hold. refused is invoked
// once on a refusal.
func localGitRepoPreflight(ctx context.Context, workingDir string, refused func(string, topology.FailureClass) deployend.End) *mcp.CallToolResult {
	// 1. git repo check. MCP handlers surface the failure in the
	// CallToolResult (convertError) and return a nil outer error.
	if _, err := runGit(ctx, workingDir, "rev-parse", "--is-inside-work-tree"); err != nil {
		end := refused("working dir is not a git repo: "+err.Error(), topology.FailureClassConfig)
		return convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			fmt.Sprintf("workingDir %q is not a git repository: git said: %v", workingDir, err),
			"Initialize git first: git init && git add -A && git commit -m '<message>'. Then retry.",
		), WithRecoveryStatus(), WithEnd(end))
	}

	// 2. HEAD has commits.
	if _, err := runGit(ctx, workingDir, "rev-parse", "HEAD"); err != nil {
		end := refused("no commits on HEAD: "+err.Error(), topology.FailureClassConfig)
		return convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			fmt.Sprintf("git-push requires at least one commit on HEAD: git said: %v", err),
			"Commit your changes first: git add -A && git commit -m '<message>'. Then retry.",
		), WithRecoveryStatus(), WithEnd(end))
	}
	return nil
}

// filesWithKeyInPush are the files with this project's key or secrets in the commits that a push of branch would bring to origin.
func filesWithKeyInPush(ctx context.Context, workingDir, branch, key string) ([]string, error) {
	from, _, _ := strings.Cut(strings.TrimPrefix(branch, "+"), ":")
	if from == "" {
		return nil, nil // `:branch` deletes a branch and sends nothing
	}
	changes, err := runGit(ctx, workingDir, "log", "--format=", "--raw", "-z", "--no-abbrev", "--no-renames", "-m", "--full-history",
		from, "--not", "--remotes=origin", "--", ":(top,glob)**/.mcp.json*", ":(top,glob)**/.cursor/mcp.json*", ":(top,glob)**/.env*")
	if err != nil {
		return nil, err
	}
	var files []string
	entries := strings.Split(changes, "\x00")
	for i := 0; i+1 < len(entries); i += 2 {
		// ":<old mode> <mode> <old object> <object> <letter>", and then the path.
		change, name := strings.Fields(entries[i]), entries[i+1]
		if len(change) != 5 {
			return nil, fmt.Errorf("git log --raw printed %q", entries[i])
		}
		if change[4] == "D" || !ops.CanHoldZcpKey(name) || slices.Contains(files, name) {
			continue
		}
		content, err := runGit(ctx, workingDir, "cat-file", "-p", change[3])
		if err != nil {
			return nil, err
		}
		if ops.HoldsZcpKey(name, content, key) {
			files = append(files, name)
		}
	}
	return files, nil
}

func keyOf(info auth.Info) string {
	if info.Key == nil {
		return ""
	}
	return info.Key()
}

// localGitTreeWarning is the dirty-tree warning, or — when the tree's state
// could not be read — that whether uncommitted changes are left out is unknown.
func localGitTreeWarning(ctx context.Context, workingDir string) string {
	status, err := runGit(ctx, workingDir, "status", "--porcelain")
	if err != nil {
		return fmt.Sprintf("the working tree's state could not be read, so whether uncommitted changes are left out of this push is unknown: git said: %v", err)
	}
	return dirtyTreeWarning(status, "git add -A && git commit -m '<msg>'")
}

// localGitPushTrackable reports whether a completed local git-push should
// be recorded as a deploy of what it builds: something must
// have transmitted (status != statusNothingToPush), and a wired
// BuildIntegration must exist to later resolve it — the local path runs no
// build watch of its own, only the manual record-deploy bridge names one.
func localGitPushTrackable(status string, buildIntegrationConfigured bool) bool {
	return status != statusNothingToPush && buildIntegrationConfigured
}

// handleLocalGitPushFailure builds the error response for a failed local
// `git push`. Extracted from handleLocalGitPush to keep it under the
// maintainability-index ceiling: classifies the failure (credential /
// network / config) and, for a non-fast-forward rejection, branches to the
// structured GIT_PUSH_NON_FAST_FORWARD path (GF-11) instead of the generic
// ErrDeployFailed — parity with the container path's equivalent branch in
// handleGitPush. refused is invoked exactly once.
func handleLocalGitPushFailure(
	ctx context.Context, hostname, pushTo, effectiveRemote, branch, workingDir string,
	pushErr error, refused func(string, topology.FailureClass) deployend.End,
) *mcp.CallToolResult {
	// runGitWithEnv folds the real git stderr into pushErr.Error() (its
	// first return is stdout only — git writes push progress/rejection
	// text to stderr, so stdout is normally empty on failure). Use
	// pushErr.Error() as the diagnosable detail; mirror it into
	// gitWrap.Output so the classifier's SSHExecError.Output carries the
	// same text the tools.withSSHStderr discipline expects elsewhere.
	detail := truncateStderr(pushErr.Error())
	gitWrap := &platform.SSHExecError{Hostname: "local-git", Output: detail, Err: pushErr}
	classification := classifyTransportError(gitWrap, "git-push", "")
	category := topology.FailureClassNetwork
	if classification != nil {
		category = classification.Category
	}

	// GF-11: a non-fast-forward rejection is a structured, non-destructive
	// decision (rebase / merge / replace-remote) that belongs to the
	// user — never the generic ErrDeployFailed, and zcp never
	// force-pushes or merges on its own to resolve it.
	if ops.IsNonFastForwardRejection(detail) {
		rejection := classifyGitPushNonFastForward(localGitRunner(ctx, workingDir), localGitCall, pushTo, effectiveRemote, branch)
		end := refused(fmt.Sprintf("git push rejected non-fast-forward: %s", detail), topology.FailureClassConfig)
		return convertError(
			newGitPushNonFastForwardError(hostname, detail),
			WithFailureClassification(classification),
			WithGitPushRejection(rejection),
			WithRecoveryStatus(),
			WithEnd(end),
		)
	}

	end := refused(fmt.Sprintf("git push: %v", pushErr), category)
	return convertError(&platform.PlatformError{
		Code:       platform.ErrDeployFailed,
		Message:    fmt.Sprintf("git push %s %s failed%s: %s", pushTo, branch, platform.ClassOf(pushErr).Note(), detail),
		Suggestion: "git's own words are above (whole in diagnostic); the failureClassification says what to try.",
		Diagnostic: pushErr.Error(),
		Cause:      pushErr,
	}, WithRecoveryStatus(), WithFailureClassification(classification), WithEnd(end))
}

// localGitPushResponse wraps the local git-push result with the
// WorkSessionState lifecycle signal, mirroring deployGitPushResponse (the
// container half). Package-scoped so the envelope wire contract can be
// pinned against it (TestJSONCarriers_WireContract).
type localGitPushResponse struct {
	*ops.GitPushResult
	Warnings         []string          `json:"warnings,omitempty"`
	WorkSessionState *WorkSessionState `json:"workSessionState,omitempty"`
	// Envelope is the post-mutation lifecycle state (docs/spec-mate.md §1.3).
	// Absent when its computation failed — the rest of the response is
	// unaffected.
	Envelope *workflow.StateEnvelope `json:"envelope,omitempty"`
}

// runGit runs `git -C <dir> <args...>` with default environment and
// returns stdout (stderr swallowed into the error).
func runGit(ctx context.Context, workingDir string, args ...string) (string, error) {
	return runGitWithEnv(ctx, workingDir, nil, args...)
}

// runGitWithEnv runs git with additional env vars on top of os.Environ.
// Stdout is returned as string; non-zero exit returns stderr-tail in
// the error message so pre-flight rejections stay informative.
func runGitWithEnv(ctx context.Context, workingDir string, extraEnv []string, args ...string) (string, error) {
	fullArgs := append([]string{"-C", workingDir}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		return stdout.String(), gitExitError(stderr.String(), err)
	}
	return stdout.String(), nil
}

// runGitPushCapture runs `git push` with additional env vars, returning
// stdout and stderr SEPARATELY (unlike runGitWithEnv, which folds a
// non-zero exit's stderr into the error and otherwise discards it): `git
// push` writes its routine status — "Everything up-to-date", "[new
// branch]", the divergence summary on rejection — to stderr, never
// stdout. Kept to this one push call site rather than widening
// runGitWithEnv itself, whose other callers in this file (rev-parse,
// remote get-url, status --porcelain) parse a clean, single-stream stdout
// today and would be harder to reason about combined with stderr noise.
// Non-zero exit still surfaces the same stderr-tail error message as
// runGitWithEnv.
func runGitPushCapture(ctx context.Context, workingDir string, extraEnv []string, args ...string) (stdout, stderr string, err error) {
	fullArgs := append([]string{"-C", workingDir}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	if runErr != nil {
		return outBuf.String(), errBuf.String(), gitExitError(errBuf.String(), runErr)
	}
	return outBuf.String(), errBuf.String(), nil
}

// gitExitError is a git run that failed: its stderr verbatim, then its exit
// (or the reason it did not run), which stays reachable through errors.As.
func gitExitError(stderr string, runErr error) error {
	if msg := strings.TrimSpace(stderr); msg != "" {
		return fmt.Errorf("%s (%w)", msg, runErr)
	}
	return runErr
}

// truncateStderr keeps error reports compact — only the last few lines
// usually matter for git failures (auth, fast-forward rejections).
func truncateStderr(full string) string {
	lines := strings.Split(strings.TrimSpace(full), "\n")
	if len(lines) <= 5 {
		return strings.Join(lines, "; ")
	}
	return strings.Join(lines[len(lines)-5:], "; ")
}

// currentEffectiveOrigin picks whichever URL is actually configured on
// the repo for the response payload. If the repo had origin already, we
// return that; otherwise we return the URL we just added.
func currentEffectiveOrigin(current, provided string) string {
	if current != "" {
		return current
	}
	return provided
}

// trackTriggerMissingWarning builds a soft warning when the target service's
// meta is on git-push close-mode but has no ZCP-managed BuildIntegration
// configured — the push succeeded on the git side, but no Zerops build
// fires unless the user has independent CI/CD (which ZCP doesn't track).
// FindServiceMeta honors the pair-keyed invariant — a stage-hostname target
// resolves to the dev-keyed meta file (spec-workflows.md §8 E8).
//
// Reads CloseDeployMode + BuildIntegration. UTILITY framing: the warning
// says "no ZCP-managed integration is configured", not "no build will
// fire" — the user's external CI may still pick up the push.
func trackTriggerMissingWarning(stateDir, hostname string) string {
	meta, _ := workflow.FindServiceMeta(stateDir, hostname)
	if meta == nil || meta.GitPushState != topology.GitPushConfigured {
		return ""
	}
	declared := meta.BuildIntegration != "" && meta.BuildIntegration != topology.BuildIntegrationNone
	if declared && meta.BuildIntegrationVerifiedAt != "" {
		return "" // earned — a checkable signal confirmed the integration exists
	}
	if declared {
		return fmt.Sprintf("service %q delivers via git push (L1) with build integration %q declared but not verified — the choice was recorded, but ZCP has not confirmed the integration exists (workflow file committed / dashboard OAuth completed), so the push may trigger no build. Finish the steps from zerops_workflow action=\"build-integration\" service=%q integration=%q; the warning clears once a launch gate verifies it.", hostname, meta.BuildIntegration, hostname, meta.BuildIntegration)
	}
	return fmt.Sprintf("service %q delivers via git push (L1) but has no ZCP-managed build integration configured — the push lands in git, but no Zerops build fires unless your own CI/CD picks it up. Run zerops_workflow action=\"build-integration\" service=%q integration=\"webhook|actions\" to finish setup.", hostname, hostname)
}
