package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/platform/watch"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// standupBootRead bounds the boot's first look: the live services and the
// HQ tier. Past it the boot leaves the stand-up to today's path.
const standupBootRead = 15 * time.Second

// standupBootBound bounds the boot's run; a row still building at it is
// failed as unreachable, naming the bound, and the agent's zerops_standup
// waits on what is in flight.
const standupBootBound = 20 * time.Minute

// StandupAtBoot checks the tier and permissions before the Mate server starts.
// When imports can change which parts wait, the run writes rows after importing.
func StandupAtBoot(ctx context.Context, env func() func(string) string, statusPath string, log func(string)) (run func()) {
	lookup := env()
	rt := runtime.DetectFrom(lookup)
	if !rt.InContainer || !rt.MateEnabled {
		return nil
	}
	key := lookup(hq.EnvKey)
	if key == "" {
		log(fmt.Sprintf("the stand-up at boot did not run: %s is not in zcp's environment", hq.EnvKey))
		return nil
	}
	readCtx, cancel := context.WithTimeout(ctx, standupBootRead)
	defer cancel()
	apiHost := mate.ResolveAPIHost(lookup("ZCP_API_HOST"))
	client, err := platform.NewProjectClient(readCtx, key, apiHost, rt.ProjectID)
	var orgID string
	if err == nil {
		orgID, err = client.OrgID(readCtx)
	}
	if err != nil {
		log(fmt.Sprintf("the stand-up at boot did not run: the platform client: %v", err))
		return nil
	}
	rt.OrgID = orgID
	httpClient := httpc.Within(hqCallTimeout)
	d := standupDeps{
		batch: batchDeployer{
			client: client, httpClient: httpClient, projectID: rt.ProjectID,
			sshDeployer: platform.NewSystemSSHDeployer(),
			rtInfo:      rt, stateDir: runtime.ContainerStateDir,
		},
		identity:    func() hq.Identity { return hqIdentity(rt) },
		runtimeWait: standupRuntimeWait,
		pushes:      watch.ProjectPushes(apiHost, func() string { return key }, platform.ProjectOrg(apiHost, func() string { return key }, rt.ProjectID)),
		statusPath:  statusPath,
		status:      newStandupStatus(statusPath),
		source:      ops.NewHQDeploySource(httpClient, hqIdentity(rt)),
		runBound:    standupBootBound,
		warm:        poolWarmer(client, rt.ProjectID, runtime.ContainerStateDir, nil, platform.NewSystemSSHDeployer(), rt),
	}
	progress := newStandupProgress(func(message string, _, _ float64) { log("stand-up: " + message) })
	progress.status = d.status
	return d.bootRun(ctx, readCtx, progress)
}

// bootRun is the boot's first look under readCtx and, where a pooled part
// has no build, the rest of the run under ctx; nil where there is nothing
// for it. The section is begun only then: a classic Mate's is never touched.
func (d standupDeps) bootRun(ctx, readCtx context.Context, progress *standupProgress) func() {
	hqc, src, stop := d.openTier(readCtx, progress)
	if stop != nil {
		progress.say("did not run: " + stop.message)
		return nil
	}
	if err := d.gateStandup(readCtx, hqc, &src); err != nil {
		progress.say("did not run: " + err.Error())
		return nil
	}
	classic := func(p workflow.MateTierPair) bool { return !p.DevPool }
	if slices.ContainsFunc(src.tier.Pairs, classic) {
		if !src.gate.permitsPart() {
			progress.say("the agent's zerops_standup stands up the classic pairs")
			return nil
		}
		src.tier.Pairs = slices.DeleteFunc(src.tier.Pairs, classic)
	}
	live := src.gate.live
	if len(src.tier.Pairs) == 0 || !projectHasPool(live) && !src.gate.permitsPart() {
		return nil
	}
	tier := src.tier
	if !pooledPartToBuild(tier, live) && !failedOnAnotherService(tier, d.statusPath) {
		progress.say("did not run: every pooled service has a build")
		return nil
	}
	release, held, err := holdStandup(d.batch.stateDir)
	switch {
	case err != nil:
		progress.say(fmt.Sprintf("did not run: %v", err))
		return nil
	case !held:
		progress.say(runningStandupLine(d.statusPath))
		return func() { d.afterRunning(ctx, progress) }
	}
	progress.st().begin()
	var rows *standupVerdictRows
	if len(src.gate.allowed) == 0 {
		rows = d.startPooledRows(readCtx, src)
	}
	return func() {
		defer release()
		ctx, cancel := context.WithTimeout(ctx, d.runBound)
		defer cancel()
		d.session = newStandupPushes(d.pushes)
		if err := src.importAbsentParts(ctx, progress); err != nil {
			progress.say(err.Error())
			progress.st().end(err.Error())
			return
		}
		if len(src.tier.Pairs) == 0 {
			progress.st().end("")
			return
		}
		if rows == nil {
			rows = d.startPooledRows(ctx, src)
		}
		pairs, live := d.preparePairs(ctx, hqc, src, progress)
		outcome := d.buildPooled(ctx, hqc, pairs, live, rows, progress)
		publishMateRuns(ctx, d.batch.client, d.batch.projectID, d.batch.stateDir, d.batch.rtInfo)
		progress.st().end("")
		if len(src.gate.waiting) > 0 {
			progress.say("main's preview waits for " + strings.Join(src.gate.waiting, ", "))
			return
		}
		progress.say(fmt.Sprintf("ended %s; %s", outcome.verdict.Headline, standupPooledNext(outcome)))
	}
}

// standupLockPause is between looks at whether the stand-up that runs ended.
const standupLockPause = 5 * time.Second

// afterRunning starts over once the stand-up that runs ended: it read HQ before
// the permission or merge this one was called for.
func (d standupDeps) afterRunning(ctx context.Context, progress *standupProgress) {
	for free := false; !free; {
		select {
		case <-ctx.Done():
			return
		case <-time.After(standupLockPause):
		}
		release, held, err := holdStandup(d.batch.stateDir)
		if err != nil {
			progress.say(fmt.Sprintf("did not run: %v", err))
			return
		}
		if free = held; held {
			release()
		}
	}
	readCtx, cancel := context.WithTimeout(ctx, standupBootRead)
	defer cancel()
	if run := d.bootRun(ctx, readCtx, progress); run != nil {
		run()
	}
}

// failedOnAnotherService reports a recorded stand-up that failed only on
// services no part of the tier runs: nobody builds one again, so the failure
// would stand for ever, and a run judges the parts the tier has.
func failedOnAnotherService(tier workflow.MateTier, statusPath string) bool {
	st, err := mate.ReadStatus(statusPath)
	if err != nil || st.Standup.State != mate.StandupFailed {
		return false
	}
	ofTier := map[string]bool{}
	for _, p := range tier.Pairs {
		for _, rt := range append([]workflow.MateTierRuntime{p.Dev}, p.Stages...) {
			ofTier[rt.Hostname] = true
		}
	}
	var failed []string
	for _, s := range st.Standup.Services {
		if s.State == mate.StepFailed {
			failed = append(failed, s.Hostname)
		}
	}
	return len(failed) > 0 && !slices.ContainsFunc(failed, func(host string) bool { return ofTier[host] })
}

// pooledPartToBuild reports a pooled part of the tier whose pool or a stage
// the boot builds: one the project lacks, which the run imports from the tier
// first (importAbsentParts), or one with no build — no active version with
// code, whatever versions failed, were cancelled or are in flight (a build in
// flight is joined, never built again: ops.CommitDeploy).
func pooledPartToBuild(tier workflow.MateTier, live map[string]*platform.ServiceStack) bool {
	for _, p := range tier.Pairs {
		for _, rt := range append([]workflow.MateTierRuntime{p.Dev}, p.Stages...) {
			if svc := live[rt.Hostname]; svc == nil || !svc.HasDeployedCode() {
				return true
			}
		}
	}
	return false
}
