package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// devServerMigration is what moving a dev service onto the supervisor did
// (orchestrator decision 2026-10-14 23:05, replacing "answer that the dev
// setup needs the supervisor"): nothing is asked of the user and nothing stays
// on the old SSH path.
type devServerMigration struct {
	// redeployed is that the redeploy went up; until then host runs as before.
	redeployed                      bool
	hostname, setup, yamlFile, name string
	// landed says where zcp's edit of both files went (landOwnEdit).
	landed   string
	warnings []string
	times    migrationTimes
}

// migrationTimes is where a move onto the supervisor spent its time: the zcli
// push, the wait for the build to go live and the checks after it, and the
// dev server's start under the supervisor once the build is live.
type migrationTimes struct {
	PushMillis      int64  `json:"pushMillis"`
	BuildMillis     int64  `json:"buildMillis"`
	BuildDuration   string `json:"buildDuration,omitempty"`
	DevServerMillis int64  `json:"devServerMillis"`
}

// sentence tells the agent once what changed in which files, and where the
// edit went.
func (m *devServerMigration) sentence() string {
	return fmt.Sprintf("zcp moved %s onto the dev-server supervisor: setup %q in %s now runs zcp-devsup (run.start), %s declares %q, and %s was redeployed once with uncommitted work kept. %s",
		m.hostname, m.setup, m.yamlFile, devsup.DeclarationPath, m.name, m.hostname, m.landed)
}

// reasonMigrationDeployFailed: the redeploy that moves a dev setup onto the
// supervisor did not finish; the files are written, so a zerops_deploy after
// the fix completes it.
const reasonMigrationDeployFailed = "supervisor_redeploy_failed"

// reasonMigrationDeployOpen: the end of that redeploy is not known yet.
const reasonMigrationDeployOpen = "supervisor_redeploy_open"

// reasonMoveWaits: the move onto the supervisor waits because the container
// holds files its redeploy would lose.
const reasonMoveWaits = "redeploy_would_lose_files"

// lostFilesShown is how many of those files the answer names.
const lostFilesShown = 20

// moveWaits is the answer of a move that waits for lost, the files its redeploy
// of host would lose (ops.RedeployLoses).
func moveWaits(p ops.DevServerParams, lost []string) *ops.DevServerResult {
	host, named, more := p.Hostname, lost, ""
	if n := len(lost) - lostFilesShown; n > 0 {
		named, more = lost[:lostFilesShown], fmt.Sprintf(" and %d more", n)
	}
	return &ops.DevServerResult{
		Action: p.Action, Hostname: host, Reason: reasonMoveWaits,
		Message: fmt.Sprintf("zcp changed nothing and did not start the dev server; %[1]s runs on as it was. The first start redeploys %[1]s once, onto the dev-server supervisor, and that would lose what only its container holds: %[2]s%[3]s. "+
			"Deal with each, then start the dev server again. What belongs to the repository: commit it in the checkout it is in. Generated: delete it, or name its path under build.cache in zerops.yaml. "+
			"What a person or the app put there: stop what writes to it, copy it out here with `%[4]s` (a database with its -wal and -shm files), and delete it on %[1]s; if %[5]s/%[1]s stands from an earlier redeploy, rename it first. Once the dev server has started, stop it, move what the app made meanwhile at those paths aside (a database with its -wal and -shm files), copy back with `cp -a --backup=numbered %[5]s/%[1]s/. %[6]s/%[1]s/` and start it again. Copy a path under .crew/<name>/ back only once .crew/<name>/.git is there again.",
			host, strings.Join(named, ", "), more, topology.KeepOutCommand(host), topology.KeptDir, topology.CodeMountRoot),
	}
}

// migrateToSupervisor moves hostname's dev setup onto the supervisor and then
// starts the server under it: declares the server, makes zcp-devsup the dev
// setup's run.start, redeploys the dev service once from inside (the supervisor then
// starts every declared server) and answers as the start would.
func migrateToSupervisor(ctx context.Context, req *mcp.CallToolRequest, d DevServerDeps, p ops.DevServerParams) (*devServerMigration, *ops.DevServerResult, error) {
	host := p.Hostname
	if d.AuthInfo == nil {
		return nil, nil, platform.NewPlatformError(platform.ErrInvalidParameter,
			host+"'s dev setup does not run the dev-server supervisor, and this zcp cannot redeploy it",
			"Run zcp where it can deploy (the zcp service of the project) and start the dev server again.")
	}
	url, err := d.Devsup.URL()
	if err != nil {
		return nil, nil, platform.NewPlatformError(platform.ErrInvalidParameter,
			host+"'s dev setup does not run the dev-server supervisor yet: "+err.Error(), "")
	}
	// A variant-B dev service's repository is on the code volume: its dev
	// setup is edited there, the supervisor runs on it, and the redeploy
	// runs from it (ServiceMeta.WorkingDirFor; "" is /var/www).
	setup, root := "", supervisorRoot(d.StateDir, host)
	// The move redeploys host unasked.
	lost, err := ops.RedeployLoses(ctx, d.SSH, host, root)
	if err != nil {
		return nil, nil, err
	}
	if len(lost) > 0 {
		return nil, moveWaits(p, lost), nil
	}
	if meta, _ := workflow.FindServiceMeta(d.StateDir, host); meta != nil {
		setup = meta.SetupNameFor(host)
	}
	base := readOwnEditBase(ctx, d.SSH, host, root)
	name, err := ops.DeclareDevServerForStart(ctx, d.SSH, p)
	if err != nil {
		return nil, nil, err
	}
	adopted, err := ops.AdoptSupervisorInDevSetup(ctx, d.SSH, host, setup, url, root, root)
	if err != nil {
		return nil, nil, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("cannot move %s onto the dev-server supervisor: %v", host, err),
			"Fix zerops.yaml on "+host+" (or deploy it once with zerops_deploy setup=<dev setup>), then start the dev server again.")
	}
	file, setup := adopted.File, adopted.Setup
	onProgress := buildProgressCallback(ctx, req)
	// Landed before the redeploy, so the redeploy ships it from git.
	m := &devServerMigration{hostname: host, setup: setup, yamlFile: file, name: name,
		landed: landOwnEdit(ctx, d.SSH, onProgress, base, supervisorEdit(host, root, setup, []string{file, devsup.DeclarationPath},
			fmt.Sprintf("It declares %s's dev server %q in %s, so the supervisor starts it.", host, name, devsup.DeclarationPath)))}
	began := time.Now()
	// The server numbers the call's notifications and holds the answer after
	// the last one (keepAlive), so a step failing at once is safe after say.
	say := func(message string) {
		if onProgress != nil {
			onProgress(message, 0, 0)
		}
	}
	say("moving " + host + " onto the dev-server supervisor: redeploying it once")
	deployed := redeployForSupervisor(ctx, onProgress, d, host, setup, root, &m.times)
	if end := deployed.End; !end.Deployed() {
		reason, finishes := reasonMigrationDeployFailed, "Once "+host+" is deployed, the supervisor starts the server."
		if end.Open() {
			reason, finishes = reasonMigrationDeployOpen, "Once it goes up, the supervisor starts the server."
		}
		return m, &ops.DevServerResult{
			Action: p.Action, Hostname: host, Reason: reason,
			Message: fmt.Sprintf("The redeploy that brings up the supervisor: %s. %s and %s are written. %s %s",
				end.Line(), file, devsup.DeclarationPath, deployed.NextActions, finishes),
		}, nil
	}
	m.redeployed, m.warnings = true, deployed.Warnings
	say(fmt.Sprintf("%s redeployed in %s; starting its dev server under the supervisor", host, time.Since(began).Round(time.Second)))
	started := time.Now()
	result, err := ops.ExecuteDevServer(ctx, d.SSH, d.Client, d.ProjectID, p)
	m.times.DevServerMillis = time.Since(started).Milliseconds()
	return m, result, err
}

// DevsupSource says where a dev setup's zcp-devsup comes from.
type DevsupSource struct {
	// Override (ZCP_DEVSUP_URL) is a build to download in place of the
	// zcp-devsup Zerops puts in every container.
	Override string
}

// URL is the download a dev setup installs zcp-devsup from, "" for the file
// Zerops provides.
func (s DevsupSource) URL() (string, error) {
	return ops.DevsupURL(s.Override)
}

// devSetupMove is what a deploy carried onto the dev-server supervisor.
type devSetupMove struct {
	// sentence says what changed, "" when nothing did.
	sentence string
	// failedSentence replaces sentence on a deploy that did not go up, when
	// what sentence says the deploy does depends on that.
	failedSentence string
}

// told is what a deploy that ended in result (nil: it never reached the
// build) says about the dev setup: a deploy that neither succeeded nor is
// still building installed nothing.
func (m devSetupMove) told(result *ops.DeployResult) string {
	if m.failedSentence != "" && (result == nil || !result.End.Deployed() && !result.End.Open()) {
		return m.failedSentence
	}
	return m.sentence
}

// superviseDevSetup makes zcp-devsup the run.start of the dev setup a dev
// service deploys for the first time (docs/spec-mate.md §2.8a.2), so its first
// dev-server start finds the supervisor and redeploys nothing. A dev setup
// deployed before stays as written, except its zcp-devsup download line
// (replaceDevsupDownload). It changes nothing when the target is not a
// dev-mode dynamic runtime's self-deploy.
// It edits the dev setup in workingDir, the folder the deploy runs from, and a
// variant-B dev service's supervisor runs on its code volume; what it edits it
// lands as a commit of its own before the push (landOwnEdit). It returns the
// sentences saying what changed, none when nothing did.
func superviseDevSetup(ctx context.Context, say ops.ProgressCallback, client platform.Client, projectID string, ssh ops.SSHDeployer, stateDir string, src DevsupSource, source, target, setup, workingDir string) (devSetupMove, error) {
	if source != "" && source != target {
		return devSetupMove{}, nil
	}
	meta, _ := workflow.FindServiceMeta(stateDir, target)
	if meta == nil {
		return devSetupMove{}, nil
	}
	svc, err := ops.LookupService(ctx, client, projectID, target)
	if err != nil || !isDeferredStartTarget(meta, svc, target) {
		return devSetupMove{}, nil //nolint:nilerr // not a dev-mode dynamic runtime here, or no service read: the first start migrates it
	}
	url, err := src.URL()
	if err != nil {
		return devSetupMove{}, fmt.Errorf("dev-server supervisor: %w", err)
	}
	if meta.IsDeployed() {
		return replaceDevsupDownload(ctx, say, ssh, target, setup, url, workingDir, meta.WorkingDirFor(target))
	}
	base := readOwnEditBase(ctx, ssh, target, workingDir)
	adopted, err := ops.AdoptSupervisorInDevSetup(ctx, ssh, target, setup, url, workingDir, meta.WorkingDirFor(target))
	if err != nil {
		return devSetupMove{}, fmt.Errorf("dev-server supervisor: %w", err)
	}
	if !adopted.Changed {
		return devSetupMove{}, nil
	}
	landed := landOwnEdit(ctx, ssh, say, base, supervisorEdit(target, workingDir, adopted.Setup, []string{adopted.File}, ""))
	return devSetupMove{sentence: fmt.Sprintf("Before this first deploy zcp put %s under the dev-server supervisor: setup %q in %s now runs zcp-devsup (run.start), which runs your dev servers — zerops_dev_server action=start hostname=%q starts one. %s",
		target, adopted.Setup, adopted.File, target, landed)}, nil
}

// replaceDevsupDownload takes the zcp-devsup download line out of the dev setup
// of a deployed dev service, or points it at url when that is set. It does so
// only when the supervisor running there cannot run what zcp writes
// (ops.DevServers.CannotRunWhatZcpWrites; docs/spec-mate.md §2.8a.2), because
// any other time it would change the person's file in the middle of their
// change. The deploy the agent asked for puts it in effect. root is the
// repository root the supervisor runs on.
func replaceDevsupDownload(ctx context.Context, say ops.ProgressCallback, ssh ops.SSHDeployer, target, setup, url, workingDir, root string) (devSetupMove, error) {
	// A read that fails names no supervisor zcp knows to be too old, and
	// nothing moves.
	ds, _ := ops.ReadDevServers(ctx, ssh, target, root)
	why := ds.CannotRunWhatZcpWrites()
	if why == "" {
		return devSetupMove{}, nil
	}
	base := readOwnEditBase(ctx, ssh, target, workingDir)
	file, used, from, err := ops.ReplaceDevsupDownloadInDevSetup(ctx, ssh, target, setup, url, workingDir)
	if err != nil {
		return devSetupMove{}, fmt.Errorf("dev-server supervisor: %w", err)
	}
	if from == "" {
		return devSetupMove{}, nil
	}
	subject := "zcp: run the zcp-devsup Zerops provides in setup " + used
	did := fmt.Sprintf("zcp removed the zcp-devsup download line (%s) from setup %q of %s", devsupRelease(from), used, file)
	effect := "runs the zcp-devsup Zerops provides"
	if url != "" {
		subject = fmt.Sprintf("zcp: install zcp-devsup %s in setup %s", devsupRelease(url), used)
		did = fmt.Sprintf("zcp changed the zcp-devsup download in setup %q of %s from %s to %s", used, file, devsupRelease(from), devsupRelease(url))
		effect = "installs that download"
	}
	landed := landOwnEdit(ctx, ssh, say, base, ownEdit{host: target, dir: workingDir, files: []string{file},
		subject: subject,
		body:    fmt.Sprintf("%s, because %s. This commit holds only that edit.", did, why)})
	edited := fmt.Sprintf("Before this deploy %s, because %s", did, why)
	return devSetupMove{
		sentence:       fmt.Sprintf("%s; after this deploy %s %s. %s", edited, target, effect, landed),
		failedSentence: fmt.Sprintf("%s; this deploy failed, so %s %s only after its next successful deploy. %s", edited, target, effect, landed),
	}, nil
}

// devsupRelease names a zcp-devsup download by its release tag, by the whole
// URL when it is no release's.
func devsupRelease(url string) string {
	_, rest, ok := strings.Cut(url, "/releases/download/")
	tag, _, found := strings.Cut(rest, "/")
	if !ok || !found || tag == "" {
		return url
	}
	return tag
}

// redeployForSupervisor self-deploys hostname with setup from workingDir ("" is
// /var/www), records the attempt like every other deploy path, and writes the
// push's and the build's time into times.
func redeployForSupervisor(ctx context.Context, onProgress ops.ProgressCallback, d DevServerDeps, host, setup, workingDir string, times *migrationTimes) *ops.DeployResult {
	attempt := workflow.DeployAttempt{
		AttemptedAt: time.Now().UTC().Format(time.RFC3339),
		Setup:       setup,
		Strategy:    deployStrategyZCLILabel,
	}
	pushed := time.Now()
	result, err := ops.DeploySSH(ctx, d.Client, d.ProjectID, d.SSH, *d.AuthInfo, host, host, setup, workingDir, "")
	times.PushMillis = time.Since(pushed).Milliseconds()
	if err != nil {
		refused := &ops.DeployResult{TargetService: host}
		end, _ := refusedPush(d.StateDir, host, attempt, err, "")
		refused.SetEnd(end)
		return refused
	}
	built := time.Now()
	calls := KeptCallDeps{Client: d.Client, HTTPClient: d.HTTPClient, SSH: d.SSH, LogFetcher: d.LogFetcher, ProjectID: d.ProjectID, StateDir: d.StateDir, RtInfo: d.RtInfo}
	calls.FollowDeploy(ctx, result, "", onProgress)
	times.BuildMillis, times.BuildDuration = time.Since(built).Milliseconds(), result.BuildDuration
	calls.endDeploy(ctx, sentDeploy{Target: host, Result: result, Attempt: attempt})
	return result
}

// supervisorRoot is the repository root hostname's supervisor runs on: the
// code volume's mount for a variant-B dev service, "" (/var/www) otherwise.
func supervisorRoot(stateDir, hostname string) string {
	if meta, _ := workflow.FindServiceMeta(stateDir, hostname); meta != nil {
		return meta.WorkingDirFor(hostname)
	}
	return ""
}

// deployListener is "is something listening" after a deploy of hostname
// (docs/spec-workflows.md §8 O3 PA-1, MODEL §9/1b): the supervisor's word when
// the dev setup runs one — it starts every declared server on a redeploy, and
// a dev service with one declared server reports it as result.DevServer —
// else nothing, and ensurePublicAccess falls back to the runtime's class.
func deployListener(ctx context.Context, ssh ops.SSHDeployer, stateDir, hostname string, result *ops.DeployResult) []bool {
	if ssh == nil {
		return nil
	}
	ds, devServer, err := ops.DevServersAfterDeploy(ctx, ssh, hostname, supervisorRoot(stateDir, hostname))
	if err != nil {
		var noSup *ops.NoSupervisorError
		if !errors.As(err, &noSup) {
			result.Warnings = append(result.Warnings, "dev servers: "+err.Error())
		}
		return nil
	}
	result.DevServer = devServer
	return []bool{ds.Listening()}
}

// keeperUnitPrefix names the units the deleted dev-server keeper ran on the
// zcp container (zerops@devservers-<hash>).
const keeperUnitPrefix = "devservers-"

// RetireDevServerKeeper removes the units an older zcp's dev-server keeper
// left on this container: dev servers run under each dev service's supervisor
// now, and one mechanism runs them.
func RetireDevServerKeeper(ctx context.Context, units ops.UnitRemover) error {
	if units == nil {
		return nil
	}
	if err := units.RemoveUnits(ctx, keeperUnitPrefix); err != nil {
		return fmt.Errorf("retire the dev-server keeper: %w", err)
	}
	return nil
}
