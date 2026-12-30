package tools

import (
	"context"
	"fmt"
	"os"
	"reflect"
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
	"github.com/zeropsio/zcp/internal/topology"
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

// The returned run keeps the exclusion through imports and builds.
func (d standupDeps) bootRun(ctx, readCtx context.Context, progress *standupProgress) (run func()) {
	release, held, err := holdStandup(d.batch.stateDir)
	switch {
	case err != nil:
		progress.say(fmt.Sprintf("did not run: %v", err))
		return nil
	case !held:
		progress.say(runningStandupLine(d.statusPath, "Call zerops_standup again"))
		return func() { d.afterRunning(ctx, progress) }
	}
	defer func() {
		if run == nil {
			release()
		}
	}()
	before, _ := mate.ReadStatus(d.statusPath)
	st := before.Standup
	d.failedBefore = failedHosts(st)
	named := len(st.Services) != 0 || st.Verdict != nil && len(st.Verdict.Rows) != 0
	hqc, src, stop := d.openTier(readCtx, progress)
	if stop != nil {
		if stop.nothing && st.State == mate.StandupFailed && !named {
			d.status.update(func(current *mate.StandupStatus) {
				if reflect.DeepEqual(*current, st) {
					*current = mate.StandupStatus{State: mate.StandupIdle}
				}
			})
		}
		progress.say("did not run: " + stop.message)
		return nil
	}
	if err := d.gateStandup(readCtx, hqc, &src); err != nil {
		progress.say("did not run: " + err.Error())
		return nil
	}
	classic := func(p workflow.MateTierPair) bool { return !p.DevPool }
	hasClassic := slices.ContainsFunc(src.tier.Pairs, classic)
	var resume mate.StandupStatus
	// An unnamed failure beside a classic pair may be that pair's.
	if st.State == mate.StandupFailed && (named || !hasClassic) {
		resume = d.failuresLeft(readCtx, st, src, false)
	}
	if hasClassic {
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
	if !pooledPartToBuild(tier, live) && (resume.State == "" || len(resume.Services) > 0 || resume.Verdict != nil) {
		progress.say("did not run: every pooled service has a build")
		return nil
	}
	progress.st().begin(resume, "")
	var rows *standupVerdictRows
	if len(src.gate.allowed) == 0 {
		rows = d.startPooledRows(readCtx, src, resume.Verdict)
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
			rows = d.startPooledRows(ctx, src, resume.Verdict)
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

// failedHosts are the services whose part st says failed.
func failedHosts(st mate.StandupStatus) map[string]bool {
	hosts := map[string]bool{}
	for _, service := range st.Services {
		hosts[service.Hostname] = service.State == mate.StepFailed
	}
	if st.Verdict != nil {
		for _, row := range st.Verdict.Rows {
			hosts[row.Hostname] = hosts[row.Hostname] || row.State == mate.RowFailed
		}
	}
	return hosts
}

// failuresOutside are the section's failures that a run of src's tier does not judge.
// It notes in d which services had failed before the run.
func (d *standupDeps) failuresOutside(ctx context.Context, src standupSource) mate.StandupStatus {
	before, _ := mate.ReadStatus(d.statusPath)
	st := before.Standup
	d.failedBefore = failedHosts(st)
	self := mate.StandupProcess{PID: os.Getpid(), Start: workflow.CurrentProcessStartTime()}
	if st.State != mate.StandupFailed && !carried(st, self) {
		return mate.StandupStatus{}
	}
	live, _ := d.liveServices(ctx)
	src.gate = &tierGate{live: live}
	left := d.failuresLeft(ctx, st, src, true)
	left.StartedAt = ""
	return left
}

// failuresLeft are st's failures a run cannot clear: a Draft pool's that has no code or no bearer yet (asleep it is usable), another service's that does not run, a stage's that waits for
// permission and, unless the run stands up classic pairs too, a classic pair's. Unread services clear nothing.
func (d standupDeps) failuresLeft(ctx context.Context, st mate.StandupStatus, src standupSource, classic bool) mate.StandupStatus {
	outside := func(host string) bool {
		for _, pair := range src.tier.Pairs {
			if slices.Contains(pairHosts(pair), host) {
				if classic {
					return false
				}
				return !pair.DevPool || pair.Dev.Hostname != host && len(src.gate.waiting) > 0
			}
		}
		if src.gate.live == nil {
			return true
		}
		svc := src.gate.live[host]
		if svc == nil {
			return false
		}
		if !topology.IsPoolType(svc.ServiceStackTypeInfo.ServiceStackTypeVersionName) {
			return !svc.IsLive()
		}
		bearer, err := d.bearerOf(ctx, host)
		return !svc.HasDeployedCode() || err != nil || bearer == ""
	}
	st.Services = slices.DeleteFunc(st.Services, func(service mate.StandupService) bool {
		return (service.State != mate.StepFailed && service.State != mate.StepRunning) || !outside(service.Hostname)
	})
	if v := st.Verdict; v != nil {
		v.Rows = slices.DeleteFunc(v.Rows, func(row mate.StandupRow) bool {
			return row.State != mate.RowFailed || !outside(row.Hostname)
		})
		if len(v.Rows) == 0 {
			st.Verdict = nil
		} else {
			v.Headline = mate.StandupHeadlineOf(v.Rows)
		}
	}
	return st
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
