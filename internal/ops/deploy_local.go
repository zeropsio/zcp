package ops

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/ops/git"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// commandRunner abstracts command execution for testability.
type commandRunner interface {
	LookPath(file string) (string, error)
	// Run starts the command with env added to this process's environment.
	Run(ctx context.Context, env []string, name string, args ...string) (stdout, stderr string, err error)
}

// execRunner is the production implementation using os/exec.
type execRunner struct{}

func (execRunner) LookPath(file string) (string, error) { return exec.LookPath(file) }

func (execRunner) Run(ctx context.Context, env []string, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return out.String(), errBuf.String(), err
}

// runner is the active command runner. Tests override via OverrideRunnerForTest.
var runner commandRunner = execRunner{}

// OverrideRunnerForTest replaces the command runner for testing. Returns a restore function.
func OverrideRunnerForTest(r commandRunner) func() {
	old := runner
	runner = r
	return func() { runner = old }
}

// DeployLocal deploys code from the user's local machine to a Zerops service via zcli push.
//
// Uses --service-id and --project-id flags for non-interactive mode (no TTY needed).
// zcli push blocks until the build pipeline completes. The tool handler
// (followDeploy) then reads the build's end via API.
//
// Always runs with --no-git; recipes that need committed history go
// through strategy=git-push (handleLocalGitPush in the tool layer),
// which drives the user's own git CLI on a separate code path.
// sha, when non-empty, resolves via `git rev-parse --verify <sha>^{commit}`
// in workingDir and switches the push to a deploy-from-commit: sha's tree is
// extracted into a fresh temp dir OUTSIDE workingDir (git archive | tar -x,
// never zcli's own --workspace-state archiver — see ops/git.
// ExtractCommitToTemp), and the push runs from THAT tree with
// --version-name <sha> instead of workingDir directly. docs/spec-workflows.md
// §4.9.
func DeployLocal(
	ctx context.Context,
	client platform.Client,
	projectID string,
	authInfo auth.Info,
	targetService string,
	setup string,
	workingDir string,
	sha string,
) (*DeployResult, error) {
	return DeployLocalFromListing(ctx, client, projectID, authInfo, nil, targetService, setup, workingDir, sha)
}

// DeployLocalFromListing is DeployLocal resolving its target from services —
// the project's services as one listing the caller already read for its own
// checks — rather than a listing of its own. nil services: it lists them.
func DeployLocalFromListing(
	ctx context.Context,
	client platform.Client,
	projectID string,
	authInfo auth.Info,
	services []platform.ServiceStack,
	targetService string,
	setup string,
	workingDir string,
	sha string,
) (*DeployResult, error) {
	// 1. Validate zcli.
	if _, err := runner.LookPath("zcli"); err != nil {
		return nil, platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			"zcli not found in PATH",
			"Install zcli: https://docs.zerops.io/references/cli",
		)
	}

	// 2. Validate targetService.
	if targetService == "" {
		return nil, platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"targetService is required",
			"Provide targetService hostname for deploy.",
		)
	}

	if services == nil {
		listed, err := client.ListServicesDirect(ctx, projectID)
		if err != nil {
			return nil, fmt.Errorf("list services: %w", err)
		}
		services = listed
	}
	target, err := FindService(services, targetService)
	if err != nil {
		return nil, err
	}

	// A redeploy of a FAILED / READY_TO_DEPLOY-with-failed-history target is
	// NOT gated: a failed deploy is non-destructive (the prior appVersion
	// keeps serving until a new one activates), so refusing the corrective
	// redeploy was a category error that deadlocked recovery (the only thing
	// clearing the refusal was a successful deploy, which it blocked) and
	// pushed the agent into the destructive zerops_import override escape.
	// The failed-deploy response already carries failureClassification — the
	// agent diagnoses from that and redeploys. Hard gates live only on
	// genuinely destructive ops (zerops_import override) + DM-2 self-deploy.
	// See plans/deploy-gate-category-error-2026-06-04.md.

	// 3. Default workingDir.
	if workingDir == "" {
		workingDir = "."
	}

	// 3b. Resolve sha (docs/spec-workflows.md §4.9). Explicit sha only —
	// empty sha runs today's zcli push args unchanged (no git commands at
	// all: no resolve, no extraction, no --version-name). The RESPONSE is
	// not byte-identical, though: followDeploy always fills
	// AppVersionID from the resolved build event regardless of sha (tools/
	// deploy_poll.go), so every successful deploy's JSON gains that field
	// — a strict superset addition (omitempty), not a behavior change to
	// any existing field. On sha resolution, sha's tree is extracted into
	// a fresh temp dir OUTSIDE workingDir; every step below (yaml
	// validation, push) reads from deployDir instead of workingDir, since
	// deployDir is the exact
	// tree being pushed.
	deployDir := workingDir
	var resolvedSHA, branch string
	var dirty bool
	var dirtyWarning string
	var cleanupTemp func()
	if sha != "" {
		var newDeployDir string
		var prepErr error
		resolvedSHA, newDeployDir, cleanupTemp, prepErr = deployLocalFromCommitPrep(ctx, workingDir, sha)
		if prepErr != nil {
			return nil, prepErr
		}
		deployDir = newDeployDir
	} else {
		// Record every zcp deploy, not only the sha path (docs/spec-
		// workflows.md §4.9): if the SOURCE (the local working dir) has a
		// git repo with a reachable HEAD, record what actually shipped —
		// read-only, before the push, never altering the push args
		// themselves. No repo / no HEAD ⇒ no source revision, no warning, no
		// behaviour change.
		if headSHA, headBranch, isDirty, hasRepo, _ := git.HeadStatus(ctx, git.LocalRunner{}, workingDir); hasRepo {
			resolvedSHA = headSHA
			branch = headBranch
			dirty = isDirty
			// GF-5: DeployLocal is always cross-deploy (DM-1) — a dirty
			// working tree shipped code that isn't reproducible from git
			// alone. Empty source selects the LOCAL wording (there is no
			// named Zerops source service to point at).
			if dirty {
				dirtyWarning = dirtyCrossDeployWarning(targetService, "", resolvedSHA)
			}
		}
	}
	if cleanupTemp != nil {
		defer cleanupTemp()
	}

	// 4. Validate zerops.yaml exists. Try .yaml first (canonical Zerops
	// convention — what every doc, recipe, and atom uses), fall back to
	// .yml for repos created before the rename. Mirrors the same
	// fallback ParseZeropsYml does in deploy_validate.go; the error
	// must name BOTH extensions so an agent doesn't spelunk for a file
	// under one name when the tool was looking for another (flow-eval-
	// local suite 20260506-123002 burned five tool calls on the .yml-
	// only check + .yaml-named error message disagreement).
	yamlPath := filepath.Join(deployDir, "zerops.yaml")
	if _, statErr := os.Stat(yamlPath); statErr != nil {
		ymlPath := filepath.Join(deployDir, "zerops.yml")
		if _, statErr := os.Stat(ymlPath); statErr != nil {
			return nil, platform.NewPlatformError(
				platform.ErrInvalidParameter,
				fmt.Sprintf("zerops.yaml not found in %s (also tried zerops.yml)", deployDir),
				"Create zerops.yaml in your project directory. Use zerops_knowledge for examples.",
			)
		}
	}

	setupName := setup
	if setupName == "" {
		setupName = targetService
	}
	serviceType := target.ServiceStackTypeInfo.ServiceStackTypeVersionName
	// Local deploy is always cross-deploy (DM-1): the local working dir is
	// the source, the Zerops service is a distinct target. The deploy artifact
	// overwrites the target's /var/www/ without touching the local working
	// dir, so DM-2 (source-destruction) does not apply.
	warnings, vErr := ValidateZeropsYml(deployDir, setupName, serviceType, DeployClassCross)
	if vErr != nil {
		return nil, vErr
	}
	if dirtyWarning != "" {
		warnings = append(warnings, dirtyWarning)
	}
	// .deployignore lint surfaces every finding (artifact patterns and
	// redundant entries alike) as warnings. The TEACH-side teaching
	// lives in internal/knowledge/themes/core.md; deploy never blocks
	// on filename-pattern matches here.
	ignoreLint, ignoreErr := LintDeployignore(deployDir)
	if ignoreErr != nil {
		return nil, fmt.Errorf("lint .deployignore: %w", ignoreErr)
	}
	warnings = append(warnings, ignoreLint.Warnings...)

	// Pre-deploy API validation: Zerops validates zerops.yaml pre-flight so
	// field/syntax errors surface with field-level apiMeta before any build
	// cycle is wasted. Any failure (validation, transport, auth) aborts
	// deploy — no fallback: if Zerops is unreachable the push step would
	// fail anyway.
	if err := RunPreDeployValidation(ctx, client, target, setupName, deployDir); err != nil {
		return nil, err
	}

	buildFrom, err := readBuildFrom(ctx, client, target.ID)
	if err != nil {
		return nil, fmt.Errorf("deploy %s: %w", targetService, err)
	}

	// 5. Push with explicit --service-id + --project-id → non-interactive (no TTY needed).
	// zcli blocks until build+deploy completes, then followDeploy confirms via API.
	args := []string{
		"push",
		"--service-id", target.ID,
		"--project-id", projectID,
		"--working-dir", deployDir,
	}
	if setup != "" {
		args = append(args, "--setup", setup)
	}
	args = append(args, "--no-git")
	// --version-name (GF-10, docs/spec-workflows.md §12.6): an explicit
	// deploy-from-commit names the checked-out branch when the commit is
	// its tip, else "commit", and its short sha (commitVersionName, never
	// dirty — it ships exactly sha's tree); a plain
	// working-tree deploy passes its branch and short sha when the source
	// has a reachable HEAD, with a "-dirty" suffix when the working tree
	// carries uncommitted changes on top (versionNameFor). versionName is
	// "" (flag omitted) only when there is no reachable HEAD at all.
	versionName := versionNameFor(branch, resolvedSHA, dirty)
	if sha != "" {
		headSHA, headBranch, _, _, _ := git.HeadStatus(ctx, git.LocalRunner{}, workingDir)
		versionName = commitVersionName(resolvedSHA, headSHA, headBranch)
	}
	if versionName != "" {
		args = append(args, "--version-name", versionName)
	}
	zcliEnv, removeZcliData, err := isolatedZcliEnv(authInfo.Key())
	if err != nil {
		return nil, err
	}
	defer removeZcliData()
	result := localTriggeredResult(target, targetService, sha, resolvedSHA, versionName, dirty, warnings)
	result.buildFrom = buildFrom
	stdout, stderr, err := runner.Run(ctx, zcliEnv, "zcli", args...)
	if err != nil && !pushMadeBuild(ctx, client, result, stdout+stderr) {
		return nil, zcliFailure("zcli push", stdout, stderr, err)
	}
	return result, nil
}

// pushMadeBuild is whether Zerops shows the build of a push that asked for one,
// by zcli's output, and ended with an error. zcli waits for that build and
// fails with it, so the build's own end says what went wrong, and zcli's error
// does not.
func pushMadeBuild(ctx context.Context, client platform.Client, deploy *DeployResult, output string) bool {
	if !isSSHBuildTriggered(output) {
		return false
	}
	versions, err := client.ListServiceAppVersions(ctx, deploy.TargetServiceID)
	return err == nil && buildAppeared(deployBuild(versions, deploy))
}

// isolatedZcliEnv gives one zcli run zcp's key and a data file of its own.
// The run neither uses nor changes the login and region that the person has in zcli.
func isolatedZcliEnv(key string) (env []string, cleanup func(), err error) {
	dir, err := os.MkdirTemp("", "zcp-zcli-")
	if err != nil {
		return nil, nil, fmt.Errorf("create zcli data dir: %w", err)
	}
	return []string{
		"ZEROPS_TOKEN=" + key,
		"ZEROPS_CLI_DATA_FILE_PATH=" + filepath.Join(dir, "cli.data"),
	}, func() { _ = os.RemoveAll(dir) }, nil
}

// zcliFailure is a local zcli run that failed, in zcli's own words: the exit
// and the last stderr lines in the message with the error's class
// (platform.ClassOf), its whole stdout and stderr in the diagnostic. No next
// step is guessed from the command; zcli's output names what failed.
func zcliFailure(command, stdout, stderr string, err error) *platform.PlatformError {
	return &platform.PlatformError{
		Code:       platform.ErrDeployFailed,
		Message:    fmt.Sprintf("%s failed%s (%v): %s", command, platform.ClassOf(err).Note(), err, strings.TrimSpace(lastLines(stderr, 5))),
		Suggestion: "zcli's own output is in diagnostic: it names what failed (the token, zerops.yaml, the build, the API).",
		Diagnostic: strings.TrimSpace("stdout:\n" + stdout + "\nstderr:\n" + stderr),
		Cause:      err,
	}
}

// localTriggeredResult is the BUILD_TRIGGERED result of a local push. A
// deploy whose target is a pool says it changes only the containers the pool
// creates after it (docs/spec-workflows.md §8 DP-7).
func localTriggeredResult(target *platform.ServiceStack, targetService, sha, resolvedSHA, versionName string, dirty bool, warnings []string) *DeployResult {
	message := fmt.Sprintf("Build triggered for %s via zcli push", targetService)
	if sha != "" {
		message = fmt.Sprintf("Build triggered for %s via zcli push (commit %s)", targetService, resolvedSHA)
	}
	serviceType := target.ServiceStackTypeInfo.ServiceStackTypeVersionName
	toPool := topology.IsPoolType(serviceType)
	if toPool {
		message += PoolDeployNote(targetService, "")
	}
	return &DeployResult{
		Status:            "BUILD_TRIGGERED",
		Mode:              "local",
		TargetService:     targetService,
		TargetServiceID:   target.ID,
		TargetServiceType: serviceType,
		Message:           message,
		MonitorHint:       "Build runs asynchronously. Poll zerops_events for build/deploy FINISHED status.",
		Warnings:          warnings,
		SHA:               resolvedSHA,
		Dirty:             dirty,
		VersionName:       versionName,

		ReachesNewContainersOnly: toPool,
	}
}

// ConfigAtCommitLocal is the parsed config file of sha that a local deploy
// from workingDir ships: the one in workingDir's own folder of the commit.
func ConfigAtCommitLocal(ctx context.Context, workingDir, sha string) (*ZeropsYmlDoc, error) {
	workingDir = cmp.Or(workingDir, ".")
	resolved, err := git.ResolveSHA(ctx, git.LocalRunner{}, workingDir, sha)
	if err != nil {
		return nil, err
	}
	for _, file := range []string{zeropsYmlPrimary, zeropsYmlFallback} {
		var content string
		if content, err = git.ReadFileAtCommit(ctx, git.LocalRunner{}, workingDir, resolved, "./"+file); err == nil {
			return ParseZeropsYmlContent([]byte(content), file)
		}
	}
	return nil, err
}

// deployLocalFromCommitPrep resolves sha and extracts the commit's tree into a fresh temp dir
// OUTSIDE workingDir. Returns the temp dir as the deployDir the caller
// should push from, plus a cleanup func the caller must defer on success.
// docs/spec-workflows.md §4.9.
func deployLocalFromCommitPrep(ctx context.Context, workingDir, sha string) (resolvedSHA, deployDir string, cleanupTemp func(), err error) {
	resolved, resolveErr := git.ResolveSHA(ctx, git.LocalRunner{}, workingDir, sha)
	if resolveErr != nil {
		return "", "", nil, platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("sha %q did not resolve to a commit in %s: %v", sha, workingDir, resolveErr),
			`Pass a commit sha reachable via "git rev-parse" in workingDir.`,
		)
	}
	resolvedSHA = resolved

	tmpDir, mkErr := git.MkTempDir(ctx, git.LocalRunner{})
	if mkErr != nil {
		return "", "", nil, fmt.Errorf("create archive tmp dir: %w", mkErr)
	}
	cleanup := func() {
		cctx, cancel := cleanupTempCtx(ctx)
		defer cancel()
		_ = git.RemoveTemp(cctx, git.LocalRunner{}, tmpDir)
	}
	if extractErr := git.ExtractCommitToTemp(ctx, git.LocalRunner{}, workingDir, resolvedSHA, tmpDir); extractErr != nil {
		cleanup()
		return "", "", nil, fmt.Errorf("extract commit %s: %w", resolvedSHA, extractErr)
	}
	return resolvedSHA, tmpDir, cleanup, nil
}

// lastLines is defined in deploy_classify.go
