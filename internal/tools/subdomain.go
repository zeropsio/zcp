package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

const (
	actionEnable  = "enable"
	actionDisable = "disable"
)

// SubdomainInput is the input type for zerops_subdomain.
type SubdomainInput struct {
	ServiceHostname string `json:"serviceHostname" jsonschema:"Hostname of the service to enable/disable subdomain for."`
	Action          string `json:"action"          jsonschema:"Action: enable or disable. Recovery / production opt-in / disable only — first deploy of an eligible service is handled by zerops_deploy."`
}

// RegisterSubdomain registers the zerops_subdomain tool. httpClient is used
// to verify L7 readiness after a fresh enable — the platform Process reporting
// FINISHED does not guarantee the L7 balancer is serving traffic (propagation
// measured at 440ms–1.3s after Process completion). Tests inject a stub
// HTTPDoer to bypass the wait without real network I/O.
//
// stateDir is the per-pid Work Session directory for ServiceMeta lookup. The
// looked-up meta supplies Mode, which combines with the service's runtime
// class to gate the L7-readiness probe — deferred-start runtimes (dev-mode
// dynamic idling on the `zsc noop --silent` keepalive) skip the probe, since
// 502 is the expected steady state until `zerops_dev_server action=start` runs.
// Empty stateDir (no Work Session, recipe-authoring scaffold path) leaves
// meta nil and the probe runs unconditionally. In a Mate it refuses a change's
// preview (refuseKeptService).
func RegisterSubdomain(srv *mcp.Server, client platform.Client, httpClient ops.HTTPDoer, projectID, stateDir string, rt runtime.Info) {
	addFollowedTool(srv, &mcp.Tool{
		Name:        "zerops_subdomain",
		Description: "Enable or disable the zerops.app subdomain on a service in the CURRENT project. Idempotent. First deploy auto-enables it for eligible modes (dev/stage/simple/standard/local-stage); this tool is for explicit recovery or disable. For a SEPARATE launched production project use zerops_workflow action=\"prod-ops\" prodOperation=\"enable-subdomain\" (this tool can't reach it). Check zerops_discover for status/URL.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Enable or disable subdomain",
			IdempotentHint:  true,
			DestructiveHint: boolPtr(false),
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, input SubdomainInput) (*mcp.CallToolResult, any, error) {
		if err := refuseKeptService(ctx, client, projectID, stateDir, rt.MateEnabled, input.ServiceHostname, ""); err != nil {
			return convertError(err), nil, nil
		}
		// A close is recorded before the switch, so zcp's own switch-on that runs
		// at the same moment sees it, and again after it, over what a pass read between.
		var unrecorded error
		if input.Action == actionDisable {
			unrecorded = recordExplicitPublicAccess(stateDir, input.ServiceHostname, input.Action)
		}
		result, err := ops.Subdomain(ctx, client, projectID, input.ServiceHostname, input.Action)
		unborn := rt.MateEnabled && err != nil && stageNotRunYet(stateDir, input.ServiceHostname, err)
		if unborn {
			result, err = &ops.SubdomainResult{Hostname: input.ServiceHostname, Action: input.Action, Status: subdomainRecorded,
				NextActions: input.ServiceHostname + " does not run yet: it comes with its Draft's merge and takes this from there. The Draft's Preview of it is switched now unless a warning names it, one not built yet follows at its build."}, nil
		}
		if err != nil {
			return convertError(err), nil, nil
		}
		// An opening is recorded once Zerops took it, before its end is awaited, so
		// a close after it is told from the one it ended.
		if input.Action == actionEnable {
			unrecorded = recordExplicitPublicAccess(stateDir, input.ServiceHostname, input.Action)
		}
		failed := false
		if result.Process != nil && result.Process.ID != "" {
			onProgress := buildProgressCallback(ctx, req)
			finalProc, cut := pollManageProcess(ctx, client, result.Process, onProgress)
			// Surface poll timeouts in Warnings. Discarding timedOut silently
			// meant a 10-minute poll timeout produced stale Process state and
			// the tool returned as if enable had succeeded. Now the caller
			// sees the timeout and can distinguish "confirmed enable" from
			// "unknown state, retry recommended".
			if cut.Refused != "" {
				result.Warnings = append(result.Warnings, cut.Refused)
			}
			if cut.TimedOut {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("process poll timed out for action=%s; state may be stale — retry or check zerops_discover", input.Action))
			}
			result.Process = finalProc
			outcome := ops.ProcessOutcomeOf(finalProc.Status)
			failed = outcome == ops.ProcessFailed || outcome == ops.ProcessCanceled
		}
		// Belt-and-suspenders TOCTOU race handling: check-before-enable in
		// ops.Subdomain normally prevents this branch from firing (authoritative
		// GetService read short-circuits before EnableSubdomainAccess is
		// called). But if the subdomain got enabled between our check and our
		// call, the platform returns a Process that immediately FAILs with
		// error.code=noSubdomainPorts. Normalize to already_enabled when the
		// service reads on — but preserve the FailReason in Warnings so a genuine
		// platform error (distinct failure mode not yet observed) never gets
		// silently swallowed.
		if input.Action == actionEnable && result.Process != nil &&
			ops.ProcessOutcomeOf(result.Process.Status) == ops.ProcessFailed && len(result.SubdomainUrls) > 0 &&
			subdomainIsOn(ctx, client, result.ServiceID) {
			reason := "FAILED process normalized to already_enabled (the subdomain is on — likely TOCTOU race with concurrent enable)"
			if result.Process.FailReason != nil && *result.Process.FailReason != "" {
				reason = fmt.Sprintf("%s: %s", reason, *result.Process.FailReason)
			}
			result.Warnings = append(result.Warnings, reason)
			result.Status = ops.SubdomainStatusAlreadyEnabled
			result.Process = nil
			failed = false
		}
		// Plan 1 commit 5: L7 propagation window is 440ms-1.3s after enable.
		// Wait for each SubdomainUrl to respond with <500 before returning,
		// so the agent's next zerops_verify doesn't race the L7 balancer.
		// Best-effort — timeout appends to Warnings, never fails the call.
		//
		// Deferred-start exception: dev-mode dynamic runtimes serve 502 by
		// design (no `run.start` — the container idles; the real app starts
		// only via zerops_dev_server). Skip the probe so the response stays
		// silent on the expected 502 — agents misread the warning as a
		// failure (eval suite 20260503-211240, multiple scenarios).
		if input.Action == actionEnable && len(result.SubdomainUrls) > 0 && !skipDeferredStartProbe(ctx, client, projectID, stateDir, input.ServiceHostname) {
			// Probe only the HTTP-serving URL. Multi-port services expose
			// non-HTTP ports (e.g. SMTP) that never go HTTP-ready — probing every
			// enabled URL would warn falsely. ResolveSubdomainURL picks the HTTP
			// port by scheme; fall back to the first URL.
			probeURL := result.SubdomainUrls[0]
			if svc, lookupErr := ops.LookupService(ctx, client, projectID, input.ServiceHostname); lookupErr == nil && svc != nil {
				if u := ops.ResolveSubdomainURL(ctx, client, projectID, svc); u != "" {
					probeURL = u
				}
			}
			if err := ops.WaitHTTPReady(ctx, httpClient, probeURL); err != nil {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("subdomain %s not HTTP-ready after wait: %v (agent may need to retry verify)", probeURL, err))
			}
		}
		if input.Action == actionEnable && !unborn {
			result.NextActions = nextActionSubdomainEnable
		}
		closed := false
		switch {
		case input.Action == actionDisable:
			unrecorded = errors.Join(unrecorded, recordExplicitPublicAccess(stateDir, input.ServiceHostname, input.Action))
		case unrecorded == nil:
			// A switch-on that failed, and one of a stage that does not run yet, is
			// left unstamped: the next version gets the address asked for.
			_, closed, unrecorded = settleSwitchedOn(ctx, client, projectID, stateDir, input.ServiceHostname, !failed && !unborn)
			if errors.Is(unrecorded, workflow.ErrServiceMetaNotFound) {
				unrecorded = nil
			}
		}
		if err := unrecorded; err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("the choice is not recorded, so a later deploy may switch the subdomain the other way; run it again: %v", err))
		}
		if closed {
			result.NextActions = ""
			result.Warnings = append(result.Warnings, fmt.Sprintf("%s was closed while this switched it on, so it is switched off again and stays closed; enable it again once the person wants it public", input.ServiceHostname))
		}
		if rt.MateEnabled && !failed && !closed {
			if input.Action == actionDisable {
				result.Warnings = append(result.Warnings, devCopyStillPublic(ctx, client, projectID, stateDir, input.ServiceHostname)...)
			}
			result.AppEnvironments = accessInEnvironments(stateDir, input.ServiceHostname, input.Action)
			result.Warnings = append(result.Warnings, switchPreviewsOf(ctx, client, hqIdentity(rt), projectID, stateDir, input.ServiceHostname, input.Action)...)
			publishMateRuns(ctx, client, projectID, stateDir, rt)
		}
		return processResult(result, result.Process, result.Warnings...), nil, nil
	})
}

// subdomainRecorded is the status of a switch asked of a stage that does not
// run yet: the choice is recorded and its first version follows it.
const subdomainRecorded = "recorded"

// stageNotRunYet reports that err is the project not having hostname, a stage
// whose pair is recorded: a part a Draft adds, whose stage comes with the merge.
func stageNotRunYet(stateDir, hostname string, err error) bool {
	var pe *platform.PlatformError
	if !errors.As(err, &pe) || pe.Code != platform.ErrServiceNotFound {
		return false
	}
	meta, err := workflow.FindServiceMeta(stateDir, hostname)
	if err != nil {
		return false
	}
	_, stage := meta.StageFor(hostname)
	return stage
}

// devCopyStillPublic says that the dev service or dev pool of the stage just
// closed keeps an address of its own, and how it is closed: nobody closed it,
// and a Draft being worked on may be looked at there.
func devCopyStillPublic(ctx context.Context, client platform.Client, projectID, stateDir, stage string) []string {
	meta, err := workflow.FindServiceMeta(stateDir, stage)
	if err != nil || meta == nil || meta.Hostname == stage {
		return nil
	}
	dev := meta.Hostname
	svc, err := ops.LookupService(ctx, client, projectID, dev)
	if err != nil || svc == nil || !svc.SubdomainAccess {
		return nil
	}
	return []string{fmt.Sprintf("%s is still public: whoever has its address reaches this part's dev copy while one runs. Tell the person, and close it with zerops_subdomain action=disable serviceHostname=%s if they want it closed there too", dev, dev)}
}

// partClosed reports a part closed to the internet (intent none, §8 O3), whose
// changes' previews are closed with it. A main's preview among services that
// reads on was opened in Zerops after the close (PA-2), so the part is open.
func partClosed(stateDir, part string, services []platform.ServiceStack) (bool, error) {
	meta, err := workflow.FindServiceMeta(stateDir, part)
	if err != nil {
		return false, fmt.Errorf("read the public-access record of %s: %w", part, err)
	}
	if meta.PublicAccessFor(part).Intent != topology.PublicAccessNone {
		return false, nil
	}
	return !slices.ContainsFunc(services, func(svc platform.ServiceStack) bool { return svc.Name == part && svc.SubdomainAccess }), nil
}

// switchPreviewsOf gives the standing previews of changes to part what was just
// asked of it, and names each that may not have followed. One that has no
// deployed version, or serves no HTTP, takes an opening at its next build. A
// close of part meanwhile ends an opening. A close reaches every preview; an
// opening only those proven the application's mateHQ places the Mate in.
func switchPreviewsOf(ctx context.Context, client platform.Client, mateHQ hq.Identity, projectID, stateDir, part, action string) []string {
	var left []string
	const until = "it follows at its next build, or run this again"
	previews, err := ops.ReadPreviewSubdomains(ctx, client, projectID, part, action == actionEnable)
	app := ""
	if action == actionEnable && len(previews) > 0 {
		placed, unplaced := placedIn(mateHQ.ReadMate(hq.MatePartRepos))
		if unplaced != nil {
			return append(left, fmt.Sprintf("no change's preview of %s was opened, because zcp could not read which application this Mate works for; run this again: %v", part, unplaced))
		}
		app = placed
	}
	changes, _ := workflow.ListHQChanges(stateDir)
	for _, preview := range previews {
		hostname, number := preview.Service.Name, preview.Mark.Number
		if action == actionEnable {
			if preview.Mark.Elsewhere(app) {
				continue
			}
			if !ownPreview(changes, app, preview) {
				left = append(left, fmt.Sprintf("the preview %s of change #%d was not opened, because zcp cannot tell that this application's change made it; it follows at its next build", hostname, number))
				continue
			}
			if closed, err := partClosed(stateDir, part, nil); err != nil || closed {
				return left
			}
		}
		if _, err := switchPublicSubdomain(ctx, client, projectID, hostname, action, nil); err != nil {
			left = append(left, fmt.Sprintf("the preview %s of change #%d may still be as it was; %s: %v", hostname, number, until, err))
		}
	}
	if err != nil {
		left = append(left, fmt.Sprintf("a change's preview of %s may still be as it was; %s: %v", part, until, err))
	}
	return left
}

// accessInEnvironments is what a switch of hostname does to the places the
// application is made in, "" for a service the recipe does not carry. A close
// is owed to the recipe also when the record held it already: the tiers may
// have been written before it did.
func accessInEnvironments(stateDir, hostname, action string) string {
	owed := false
	_ = workflow.UpdateServiceMeta(stateDir, hostname, func(m *workflow.ServiceMeta) error {
		if action == actionDisable {
			m.OweTierAccess(hostname)
		}
		if _, owed = m.TierAccessOwed[hostname]; action != actionDisable {
			return workflow.ErrSkipWrite
		}
		return nil
	})
	if !owed {
		return ""
	}
	return "zcp carries this into the app's environments within minutes, for new Mates and environments not live yet; " + accessWhereItRuns + "."
}

// recordExplicitPublicAccess records what a person asked of a subdomain (E9):
// disable ⇒ none, enable ⇒ subdomain, unstamped until its end is settled
// (settleSwitchedOn).
// A service with no record is a silent no-op.
func recordExplicitPublicAccess(stateDir, hostname, action string) error {
	_, err := workflow.ChangePublicAccess(stateDir, hostname, func(rec topology.PublicAccessRecord) topology.PublicAccessRecord {
		if action == actionEnable {
			return topology.PublicAccessRecord{Intent: topology.PublicAccessSubdomain}
		}
		rec.Intent = topology.PublicAccessNone
		return rec
	})
	if errors.Is(err, workflow.ErrServiceMetaNotFound) {
		return nil
	}
	return err
}

// subdomainIsOn reads the service itself; an unread one is not on.
func subdomainIsOn(ctx context.Context, client platform.Client, serviceID string) bool {
	svc, err := client.GetService(ctx, serviceID)
	return err == nil && svc != nil && svc.SubdomainAccess
}

// skipDeferredStartProbe returns true when the L7-readiness probe should be
// silenced because the runtime is in deferred-start state (dev-mode dynamic
// idling on the `zsc noop --silent` keepalive — no app process serving yet).
// Combines a ServiceMeta lookup (Mode source) with a platform service
// lookup (RuntimeClass source) and runs them through topology.IsDeferredStart.
//
// Mode is target-relative via ServiceMeta.ModeFor — for a standard pair
// (m.Mode = ModeStandard, m.Stages populated), an explicit
// `zerops_subdomain action=enable` on the stage hostname must NOT skip
// the probe. The stage runtime runs run.start; only the dev half is
// deferred-start (no `run.start`). Reading meta.Mode directly previously
// treated both halves as deferred and silenced legitimate 502 warnings on
// stage subdomains.
//
// Returns false when:
//   - stateDir is empty (no Work Session — recipe-authoring scaffold path).
//   - ServiceMeta is missing (service not bootstrapped under the current
//     session — explicit enable on an unrelated service).
//   - LookupService fails (transient platform failure — fail closed, probe
//     runs and any genuine 502 still surfaces).
//   - The (target-relative mode, class) pair is not deferred-start
//     (stage / simple / local-stage modes, static / implicit-webserver
//     classes — the probe is meaningful there).
//
// Lookup errors are intentionally swallowed: this is a probe-gating
// helper, not an error path. A failed lookup degrades to "probe runs"
// which preserves the original behavior — 502 surfaces if the runtime is
// actually broken; the deferred-start optimization just doesn't apply.
func skipDeferredStartProbe(ctx context.Context, client platform.Client, projectID, stateDir, hostname string) bool {
	if stateDir == "" {
		return false
	}
	meta, _ := workflow.FindServiceMeta(stateDir, hostname)
	if meta == nil {
		return false
	}
	svc, err := ops.LookupService(ctx, client, projectID, hostname)
	if err != nil || svc == nil {
		return false
	}
	class := topology.RuntimeClassFor(svc.ServiceStackTypeInfo.ServiceStackTypeVersionName)
	return topology.IsDeferredStart(meta.ModeFor(hostname), class)
}
