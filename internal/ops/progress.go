package ops

import (
	"context"
	"fmt"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// ProgressCallback is called by PollProcess to report progress.
type ProgressCallback func(message string, progress, total float64)

// ProcessGetter is the minimal interface PollProcess needs from a
// platform client. Both platform.Client and platform.ProjectAdminClient
// satisfy this structurally, so PollProcess works against either the
// session-bound Client (existing callers: deploy_ssh, deploy_local,
// scale, manage, subdomain, import) OR the cross-project
// ProjectAdminClient (new caller: launch-production mutation pipeline).
//
// Extracted to allow launch-production to poll first-deploy processes
// without duplicating the timeout / progress-coalescing-guard logic.
type ProcessGetter interface {
	GetProcess(ctx context.Context, processID string) (*platform.Process, error)
}

type pollConfig struct {
	initialInterval time.Duration
	stepUpInterval  time.Duration
	stepUpAfter     time.Duration
	timeout         time.Duration
	// now and after are the poll's clock (nil: the wall clock); a test drives
	// them so a poll's timing never depends on machine speed.
	now   func() time.Time
	after func(time.Duration) <-chan time.Time
}

func (c pollConfig) clockNow() time.Time {
	if c.now == nil {
		return time.Now()
	}
	return c.now()
}

func (c pollConfig) wait(d time.Duration) <-chan time.Time {
	if c.after == nil {
		return time.After(d)
	}
	return c.after(d)
}

var defaultPollConfig = pollConfig{
	initialInterval: 2 * time.Second,
	stepUpInterval:  5 * time.Second,
	stepUpAfter:     30 * time.Second,
	timeout:         10 * time.Minute,
}

// PollProcess polls a process until terminal state.
// onProgress may be nil (no notifications sent).
//
// Accepts ProcessGetter (narrow interface) so the same poll loop serves
// both bound-project Client and cross-project ProjectAdminClient
// callers. See type docs for the boundary rationale.
func PollProcess(
	ctx context.Context,
	client ProcessGetter,
	processID string,
	onProgress ProgressCallback,
) (*platform.Process, error) {
	return pollProcess(ctx, client, processID, onProgress, defaultPollConfig)
}

var defaultBuildPollConfig = pollConfig{
	initialInterval: 1 * time.Second,
	stepUpInterval:  5 * time.Second,
	stepUpAfter:     30 * time.Second,
	timeout:         15 * time.Minute,
}

// PollBuild follows the build a deploy started until it ends: the target's
// newest app version whose sequence is at least the deploy's buildFrom, read
// from the service's direct (non-search) list. A version older than the
// deploy — the previous ACTIVE one above all — is never its build, so a
// search that has not yet indexed the new version cannot pass the old one off
// as deployed (docs/spec-workflows.md §3.6).
// A poll that gives up — its timeout, or ctx ending — returns its error beside
// the build it was following (nil while none showed), so the caller can name it.
// onProgress may be nil (no notifications sent).
func PollBuild(
	ctx context.Context,
	client platform.Client,
	result *DeployResult,
	onProgress ProgressCallback,
) (*platform.AppVersionEvent, error) {
	return pollBuild(ctx, client, result.TargetServiceID, result.buildFrom, onProgress, defaultBuildPollConfig)
}

func pollBuild(
	ctx context.Context,
	client platform.Client,
	serviceStackID string,
	buildFrom int,
	onProgress ProgressCallback,
	cfg pollConfig,
) (*platform.AppVersionEvent, error) {
	start := cfg.clockNow()
	interval := cfg.initialInterval

	for {
		versions, err := client.ListServiceAppVersions(ctx, serviceStackID)
		if err != nil {
			return nil, fmt.Errorf("poll build for service %s: %w", serviceStackID, err)
		}
		latest := deployBuild(versions, buildFrom)

		// Terminal states return before onProgress to avoid the Claude Code MCP
		// JS client race (same-chunk progress+response → "unknown token" error
		// and transport teardown). See pollProcess for the full rationale.
		if latest != nil && isBuildTerminal(latest, true) {
			return latest, nil
		}

		// Race avoidance — see pollProcess for the full rationale. Every return
		// path in this loop runs BEFORE onProgress so progress notifications are
		// always at least one poll interval before any response on the wire.
		elapsed := cfg.clockNow().Sub(start)
		if elapsed > cfg.timeout {
			return latest, platform.NewPlatformError(
				platform.ErrAPITimeout,
				fmt.Sprintf("Build for service %s timed out after %s", serviceStackID, cfg.timeout),
				"Check build status manually with zerops_events",
			)
		}
		if err := ctx.Err(); err != nil {
			return latest, err
		}
		if onProgress != nil {
			status := "waiting"
			if latest != nil {
				status = latest.Status
			}
			progress := float64(elapsed) / float64(cfg.timeout) * 100
			if progress > 100 {
				progress = 100
			}
			onProgress(
				fmt.Sprintf("Build %s: %s", serviceStackID, status),
				progress, 100,
			)
		}

		if elapsed > cfg.stepUpAfter {
			interval = cfg.stepUpInterval
		}

		select {
		case <-ctx.Done():
			return latest, ctx.Err()
		case <-cfg.wait(interval):
		}
	}
}

// deployBuild is the deploy's build among a service's versions: the newest
// whose sequence is at least buildFrom, nil while none is.
func deployBuild(versions []platform.AppVersionEvent, buildFrom int) *platform.AppVersionEvent {
	var latest *platform.AppVersionEvent
	for i := range versions {
		if versions[i].Sequence < buildFrom {
			continue
		}
		if latest == nil || versions[i].Sequence > latest.Sequence {
			latest = &versions[i]
		}
	}
	return latest
}

// readBuildFrom is the first sequence a build started now can have on
// serviceID. A deploy reads it before its push.
func readBuildFrom(ctx context.Context, client platform.Client, serviceID string) (int, error) {
	from, err := client.NextAppVersionSequence(ctx, serviceID)
	if err != nil {
		return 0, fmt.Errorf("read the app versions before the push: %w", err)
	}
	return from, nil
}

// isStartWithoutCodeEvent returns true if an AppVersionEvent was created by
// startWithoutCode (no real build). These events have Source="NONE" and no
// build pipeline info. They must be skipped during poll to avoid treating
// a pre-existing ACTIVE as a successful deploy result.
func isStartWithoutCodeEvent(ev *platform.AppVersionEvent) bool {
	return ev.Source == "NONE" && ev.Build == nil
}

// BuildFailed reports an observed pipeline failure or cancellation. The
// pipelineFailed timestamp is authoritative even when the status has not
// caught up. Reuse the failure-phase owner rather than another status list.
func BuildFailed(event *platform.AppVersionEvent) bool {
	if event.Build != nil && event.Build.PipelineFailed != nil {
		return true
	}
	if FailurePhaseFromStatus(event.Status) != "" {
		return true
	}
	switch event.Status {
	case "FAILED", "CANCELED", "CANCELLED":
		return true
	}
	return false
}

// isBuildTerminal shares known lifecycle outcomes while preserving each
// observer's unknown-status policy: PollBuild stops, integration watch waits.
func isBuildTerminal(event *platform.AppVersionEvent, unknownIsTerminal bool) bool {
	return BuildFailed(event) || event.Status == "ACTIVE" ||
		(unknownIsTerminal && !isBuildInProgress(event.Status))
}

// isBuildInProgress returns true only for known in-progress build states.
// Unknown statuses are treated as terminal (fail-safe: stop polling immediately).
// Full lifecycle: UPLOADING → WAITING_TO_BUILD → BUILDING → PREPARING_RUNTIME → WAITING_TO_DEPLOY → DEPLOYING → ACTIVE
func isBuildInProgress(status string) bool {
	switch status {
	case "UPLOADING", "WAITING_TO_BUILD", "BUILDING", "PREPARING_RUNTIME", "WAITING_TO_DEPLOY", "DEPLOYING":
		return true
	default:
		return false
	}
}

func pollProcess(
	ctx context.Context,
	client ProcessGetter,
	processID string,
	onProgress ProgressCallback,
	cfg pollConfig,
) (*platform.Process, error) {
	start := cfg.clockNow()
	interval := cfg.initialInterval

	for {
		proc, err := client.GetProcess(ctx, processID)
		if err != nil {
			return nil, fmt.Errorf("poll process %s: %w", processID, err)
		}

		// Race avoidance — every return path in this loop runs BEFORE onProgress.
		//
		// User-visible symptom this prevents: recurring "shutdown: client
		// disconnected (err=<nil>)" entries in ~/.zcp/serve.log appearing
		// shortly after a long-running poll completes (manage/scale/delete/
		// subdomain/import/deploy). PRE-FIX: the iteration that detected
		// timeout emitted progress, then ~µs later returned the error response;
		// PRE-FIX measured gap = 1.7–4.9µs; POST-FIX gap = ≥ initialInterval
		// (1–5s). The bug crashed an interactive Claude session at exactly the
		// 10-min mark on 2026-04-25 (zerops_manage start appdev) — see commit
		// log for the full forensics.
		//
		// Mechanism: Claude Code's MCP TS client has a documented race
		// (modelcontextprotocol/typescript-sdk #245-class) where _onresponse
		// synchronously deletes the progress handler while _onnotification
		// dispatches via microtask. If a progress notification and its tool
		// response land in the same stdin data chunk, the microtask fires after
		// the delete and the client errors with "Received a progress notification
		// for an unknown token", tearing down the stdio transport. Empirically
		// reproduced 7/7 times in 2026-04 testing against mcptest with 200ms-
		// interval progress; pinned by TestPollProcess_TimeoutSkipsProgressEmit
		// and TestPollBuild_TimeoutSkipsProgressEmit.
		//
		// Return paths handled:
		//   - terminal status (this if-block)
		//   - timeout (below, before onProgress)
		//   - ctx canceled at iteration boundary (below, before onProgress)
		//   - ctx canceled during interval wait (post-emit select; gap is the
		//     remaining wait, ≥ a few ms in practice — corner case accepted)
		//
		// If recurrence is suspected:
		//  1. Confirm symptom — is the disconnect closely following a long poll?
		//     Look for "shutdown: client disconnected" in ~/.zcp/serve.log with
		//     uptime matching cfg.timeout (10m/15m by default).
		//  2. Run the pinning tests:
		//       go test -run "TestPoll(Process|Build)_TimeoutSkipsProgressEmit" \
		//             ./internal/ops/ -count=1
		//     Failure = workaround was reverted; gap is back in microseconds.
		//  3. Audit new emit sites — grep "Session.NotifyProgress\|onProgress("
		//     across internal/. The only choke-point is convert.go::
		//     buildProgressCallback fed exclusively by pollProcess/pollBuild;
		//     any new direct caller is a regression risk.
		//  4. Reproduce upstream race independently — build a minimal go-sdk
		//     server tool that emits progress every 200ms then returns a
		//     non-nil result; drive it via interactive Claude Code; observe
		//     "client disconnected" within ~ms of tool completion.
		if !IsProcessLive(proc.Status) {
			return proc, nil
		}

		now := cfg.clockNow()
		elapsed := now.Sub(start)
		if elapsed > cfg.timeout {
			return nil, platform.NewPlatformError(
				platform.ErrAPITimeout,
				fmt.Sprintf("Process %s timed out after %s", processID, cfg.timeout),
				"Check process status manually with zerops_process",
			)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if onProgress != nil {
			progress := float64(elapsed) / float64(cfg.timeout) * 100
			if progress > 100 {
				progress = 100
			}
			message := "Process " + processID + ": " + proc.Status
			if v := proc.AppVersion; v != nil {
				message += ", app version " + v.ID + " " + v.Status
			}
			message += ProcessElapsedSuffix(proc, now)
			onProgress(message, progress, 100)
		}

		if elapsed > cfg.stepUpAfter {
			interval = cfg.stepUpInterval
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-cfg.wait(interval):
		}
	}
}

// ProcessElapsedSuffix reports whole seconds since the process started. A
// pending process has no start time, so its progress has no elapsed part.
func ProcessElapsedSuffix(proc *platform.Process, now time.Time) string {
	if proc.Started == nil {
		return ""
	}
	started, err := time.Parse(time.RFC3339, *proc.Started)
	if err != nil {
		return ""
	}
	return fmt.Sprintf(", %d s", max(0, now.Sub(started)/time.Second))
}
