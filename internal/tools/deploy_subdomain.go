package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// apiCodeServiceStackIsNotHTTP is the platform's "this service stack is not
// HTTP-shaped" rejection on EnableSubdomainAccess. Returned for workers, for
// dev runtimes whose container has no listening HTTP port yet (F8 deferred
// dev-server start — dynamic dev setups idle on the `zsc noop --silent`
// keepalive, so no app process exists until `zerops_dev_server action=start`
// runs), and for any other stack the
// platform won't route via L7. In the auto-enable context this is not an
// error — just a "not for this service" signal that we silently swallow. In
// the EXPLICIT zerops_subdomain enable context this is a real diagnostic the
// user needs (their yaml is missing httpSupport: true), so
// ops.Subdomain.Enable still returns it as an error to that caller.
const apiCodeServiceStackIsNotHTTP = "serviceStackIsNotHttp"

// ensurePublicAccess is the O3/E9 hook (docs/spec-workflows.md §8 O3 PA-1..
// PA-3, E9): auto-enable the subdomain at most once per runtime, only when
// intent allows it, and record what actually happened in ServiceMeta so a
// later call never re-enables a route the user switched off. Decided purely
// from mode+IsSystem and calling ops.Subdomain unconditionally used to be
// the whole predicate; this version reads the persisted intent
// (ServiceMeta.PublicAccess) and the live observation
// (ops.ObservePublicAccess) and only proceeds when
// topology.ShouldAutoEnableSubdomain agrees.
//
// listenerOverride is variadic so the deploy hooks (deploy_local.go,
// deploy_ssh.go, deploy_batch.go, workflow_record_deploy.go) need no change
// beyond the identifier rename: when omitted, "is a listener up now" is
// derived from the runtime's static deferred-start classification — a
// dev-mode dynamic runtime idling on `zsc noop --silent` has none until
// `zerops_dev_server action=start` runs, so the deploy hook correctly does
// NOT auto-enable there (PA-1's first hook only fires when a listener
// already exists). The dev-server-start hook (ensureDevServerPublicAccess)
// sets it true — a passing health probe just proved a live listener
// regardless of that static classification, which is what fires PA-1's
// second hook.
func ensurePublicAccess(
	ctx context.Context,
	client platform.Client,
	httpClient ops.HTTPDoer,
	projectID, stateDir, hostname string,
	result *ops.DeployResult,
	listenerOverride ...bool,
) {
	var listener *bool
	if len(listenerOverride) > 0 {
		listener = &listenerOverride[0]
	}
	_ = ensurePublicAccessAt(ctx, client, httpClient, projectID, stateDir, hostname, result, listener, nil)
}

// ensureDevServerPublicAccess is PA-1's second hook (docs/spec-workflows.md
// §8 O3): a start or restart the supervisor reports running has just proved a
// live listener, whatever the runtime's static deferred-start classification.
// The address it reports and probes for readiness is the started server's own
// (ops.DevServerSubdomainURL): its port's subdomain on a dev service, and on a
// lease the lease's preview port at its pool's subdomain — never the
// service's first HTTP port, which on a pool forwards to another container
// (DP-19). "" when that server has no public address.
func ensureDevServerPublicAccess(
	ctx context.Context,
	client platform.Client,
	httpClient ops.HTTPDoer,
	projectID, stateDir, hostname string,
	server *ops.DevServerResult,
) *ops.DeployResult {
	result := &ops.DeployResult{}
	listener := true
	_ = ensurePublicAccessAt(ctx, client, httpClient, projectID, stateDir, hostname, result, &listener, func() string {
		url, err := ops.DevServerSubdomainURL(ctx, client, projectID, server)
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("zcp could not read %s's public address: %v", hostname, err))
		}
		return url
	})
	return result
}

// openMainsPreview is PA-1's deploy hook on a main's preview
// (docs/spec-workflows.md §8 O3, docs/spec-mate.md §2.8e). In a Mate the
// agent's tools never deploy a stage half (DP-8): zcp's own commit deploys of
// main — the stand-up's birth and the preview pass — are its only deploys, so
// each one that went active switches the subdomain on as a zerops_deploy
// would, at most once and only as its public-access intent allows. A main with
// no HTTP port has nothing to switch on. Answers what it could not do.
func openMainsPreview(ctx context.Context, client platform.Client, httpClient ops.HTTPDoer, projectID, stateDir, hostname string) []string {
	warnings, _ := openMainsAddress(ctx, client, httpClient, projectID, stateDir, hostname)
	return warnings
}

// openMainsAddress is openMainsPreview with the error that left the subdomain
// unchecked or closed, whose words are among the warnings.
func openMainsAddress(ctx context.Context, client platform.Client, httpClient ops.HTTPDoer, projectID, stateDir, hostname string) (warnings []string, err error) {
	svc, rec, err := recordMainsPublicAccess(ctx, client, projectID, stateDir, hostname)
	if err != nil {
		return []string{err.Error()}, err
	}
	if svc != nil && rec.Intent != topology.PublicAccessNone {
		svc = ops.AwaitHTTPPort(ctx, client, svc)
	}
	if svc != nil && !slices.ContainsFunc(svc.Ports, ops.IsHTTPPort) {
		return nil, nil
	}
	result := &ops.DeployResult{}
	err = ensurePublicAccessAt(ctx, client, httpClient, projectID, stateDir, hostname, result, nil, nil)
	return result.Warnings, err
}

// mainNeedsNoAddress reports a main with no HTTP port and no stamp to clear.
// The reads around its next deploy record a person's switch, so a pass skips it.
func mainNeedsNoAddress(stateDir string, svc *platform.ServiceStack) bool {
	meta, err := workflow.FindServiceMeta(stateDir, svc.Name)
	return err == nil && meta != nil && meta.PublicAccessFor(svc.Name).SubdomainEnabledByZcpAt == "" &&
		!slices.ContainsFunc(svc.Ports, ops.IsHTTPPort)
}

// recordMainsPublicAccess reconciles the public-access record of a main's
// preview with the version it runs now (PA-2), and answers the preview and that
// record. It runs before and after each deploy of main: once a version
// without a port is live, only the project's process history, which is short,
// shows whether a person switched the subdomain.
func recordMainsPublicAccess(ctx context.Context, client platform.Client, projectID, stateDir, hostname string) (*platform.ServiceStack, topology.PublicAccessRecord, error) {
	var rec topology.PublicAccessRecord
	meta, err := workflow.FindServiceMeta(stateDir, hostname)
	if err != nil {
		return nil, rec, fmt.Errorf("read the public-access record of %s: %w", hostname, err)
	}
	svc, eligible, err := serviceEligibleForSubdomain(ctx, client, meta, projectID, hostname)
	if err != nil {
		return nil, rec, fmt.Errorf("read the public access of %s: %w", hostname, err)
	}
	if !eligible || meta == nil {
		return nil, rec, nil
	}
	rec = meta.PublicAccessFor(hostname)
	if rec.Intent == topology.PublicAccessNone && !svc.SubdomainAccess { // a close that holds
		return svc, rec, nil
	}
	_, rec, err = recordPublicAccess(ctx, client, projectID, stateDir, svc, rec)
	return svc, rec, err
}

// readPublicAccess observes svc's public access and answers rec, its record,
// reconciled with what it saw. It records nothing.
func readPublicAccess(ctx context.Context, client platform.Client, projectID, stateDir string, svc *platform.ServiceStack, rec topology.PublicAccessRecord) (ops.PublicAccessObservation, topology.PublicAccessRecord, error) {
	obs, err := ops.ObservePublicAccess(ctx, client, projectID, svc)
	if err != nil {
		return obs, rec, fmt.Errorf("read the public access of %s: %w", svc.Name, err)
	}
	if rec.Intent == topology.PublicAccessNone && obs.Observed.Subdomain == topology.SubdomainOn {
		if switchOnKept(stateDir, svc.Name) { // zcp opened it, and its undo is still to come
			return obs, rec, nil
		}
		if obs.Observed.Asked, _, err = ops.AskedSubdomain(ctx, client, projectID, svc.ID); err != nil {
			return obs, rec, fmt.Errorf("read who switched the subdomain of %s: %w", svc.Name, err)
		}
	}
	return obs, reconcilePublicAccess(rec, obs.Observed), nil
}

// recordPublicAccess observes svc's public access and records what it says of
// rec, the record read before. A record changed meanwhile is kept as it is: the
// observation is older than that decision. A service with no record gets rec reconciled.
func recordPublicAccess(ctx context.Context, client platform.Client, projectID, stateDir string, svc *platform.ServiceStack, rec topology.PublicAccessRecord) (ops.PublicAccessObservation, topology.PublicAccessRecord, error) {
	obs, reconciled, err := readPublicAccess(ctx, client, projectID, stateDir, svc, rec)
	if err != nil {
		return obs, rec, err
	}
	kept, err := workflow.ChangePublicAccess(stateDir, svc.Name, func(now topology.PublicAccessRecord) topology.PublicAccessRecord {
		if now != rec {
			return now
		}
		return reconciled
	})
	if errors.Is(err, workflow.ErrServiceMetaNotFound) {
		return obs, reconciled, nil
	}
	return obs, kept, err
}

// reconcilePublicAccess is topology.ReconcilePublicAccess for a record to be
// kept. An address that is on and bears no mark of its service gets one, whoever
// opened it, so a person's close is told from a new service also once Zerops
// lists the switch no more.
func reconcilePublicAccess(rec topology.PublicAccessRecord, obs topology.PublicAccessObserved) topology.PublicAccessRecord {
	out, _ := topology.ReconcilePublicAccess(rec, obs)
	if out.Intent != topology.PublicAccessNone && obs.Subdomain == topology.SubdomainOn && !out.Marks(obs.Created) {
		out = stampedPublicAccess(out)
	}
	return out
}

// stampedPublicAccess marks a subdomain on now.
func stampedPublicAccess(rec topology.PublicAccessRecord) topology.PublicAccessRecord {
	rec.SubdomainEnabledByZcpAt = time.Now().UTC().Format(time.RFC3339)
	return rec
}

// ensurePublicAccessAt is ensurePublicAccess's body. listener nil derives
// "is a listener up now" from the runtime's deferred-start classification.
// address nil makes the reported (and probed) address the service's preferred
// HTTP port's; otherwise address names it, read once the route is on. It
// answers the error that left the subdomain unchecked or closed, whose words
// are among the result's warnings.
func ensurePublicAccessAt(
	ctx context.Context,
	client platform.Client,
	httpClient ops.HTTPDoer,
	projectID, stateDir, hostname string,
	result *ops.DeployResult,
	listenerOverride *bool,
	address func() string,
) error {
	// A dev-pool lease is a container of its pool: the pool is the service
	// that has a subdomain, an intent and a stamp (PA-1/PA-2 act on it, never
	// on the alias).
	if lease, ok, _ := ops.LeaseTarget(stateDir, hostname); ok {
		hostname = lease.Pool
	}
	meta, err := workflow.FindServiceMeta(stateDir, hostname)
	if err != nil {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("the subdomain of %s was left as it is: its public-access record could not be read: %v", hostname, err))
		return err
	}
	svc, eligible, err := serviceEligibleForSubdomain(ctx, client, meta, projectID, hostname)
	if err != nil {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("public access was not checked: %s could not be read%s: %v (subdomain state unknown)", hostname, platform.ClassOf(err).Note(), err))
		return err
	}
	if !eligible {
		return nil
	}

	deferredStart := isDeferredStartTarget(meta, svc, hostname)
	listener := !deferredStart
	if listenerOverride != nil {
		listener = *listenerOverride
	}

	obs, rec, err := recordPublicAccess(ctx, client, projectID, stateDir, svc, meta.PublicAccessFor(hostname))
	if err != nil {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("observe public access failed%s: %v (subdomain state unknown)", platform.ClassOf(err).Note(), err))
		return err
	}
	obs.Observed.Listener = listener
	if address == nil && topology.ShouldAutoEnableSubdomain(rec, obs.Observed) { // after a deploy
		if fresh := ops.AwaitHTTPPort(ctx, client, svc); fresh != svc {
			svc = fresh
			if obs, rec, err = recordPublicAccess(ctx, client, projectID, stateDir, svc, rec); err != nil {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("observe public access failed%s: %v (subdomain state unknown)", platform.ClassOf(err).Note(), err))
				return err
			}
			obs.Observed.Listener = listener
		}
	}

	var left error
	enabledNow := false
	if topology.ShouldAutoEnableSubdomain(rec, obs.Observed) {
		var kept *keptCall
		if meta != nil {
			kept = keepSteps(stateDir, projectID, keptSwitchOn, hostname)
		}
		subRes, enableErr := switchPublicSubdomain(ctx, client, projectID, hostname, actionEnable, kept)
		var closed bool
		if meta != nil {
			var err error
			rec, closed, err = settleSwitchedOn(ctx, client, projectID, stateDir, hostname, enableErr == nil)
			enableErr = errors.Join(enableErr, err)
			if err != nil {
				kept.release()
			} else {
				kept.done()
			}
		}
		switch {
		case closed:
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("the subdomain of %s was closed while zcp switched it on, so zcp switched it off again", hostname))
		case enableErr == nil:
			result.SubdomainAccessEnabled = true
			// The URL is the HTTP port's own address — a multi-port
			// service (mailpit: SMTP 1025 + HTTP UI 8025) serves each port
			// at its own one. Ports are read by ID: svc comes from a
			// search, which can lag the deploy that declared them.
			if address != nil {
				result.SubdomainURL = address()
			} else if fresh, getErr := client.GetService(ctx, svc.ID); getErr != nil {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("subdomain enabled, but its URL is unknown: %s could not be read%s: %v", hostname, platform.ClassOf(getErr).Note(), getErr))
			} else if port, ok := ops.PreferredHTTPPort(fresh.Ports); ok {
				result.SubdomainURL = ops.SubdomainURLForPort(ctx, client, projectID, fresh, port.Port)
			}
			for _, w := range subRes.Warnings {
				result.Warnings = append(result.Warnings, "subdomain: "+w)
			}
			enabledNow = true
		case isServiceStackIsNotHTTPErr(enableErr):
			// Platform: "service stack is not http or https" — benign in
			// this context (worker, deferred-start dev runtime not yet
			// started, any other non-HTTP-shaped stack). No stamp, no
			// warning — see isServiceStackIsNotHTTPErr doc.
		default:
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("auto-enable subdomain failed%s: %v", platform.ClassOf(enableErr).Note(), enableErr))
			left = enableErr
		}
	} else if obs.Observed.Subdomain == topology.SubdomainOn {
		// Not eligible for a fresh auto-enable (already stamped, custom
		// domain, or simply already on) but the route IS live — surface
		// it so the deploy result stays accurate.
		result.SubdomainAccessEnabled = true
		result.SubdomainURL = obs.URL
		if address != nil {
			result.SubdomainURL = address()
		}
	}

	// PA-5 (docs/spec-workflows.md §8 O3): fill the structured summary
	// from the same reconciled intent (rec) and observation (obs) this
	// hook already computed — Subdomain reflects "on" whenever this call
	// enabled the route or found it already live (result.SubdomainAccessEnabled),
	// else the pre-enable observed state (off/enabling).
	if result.SubdomainAccessEnabled {
		obs.Observed.Subdomain = topology.SubdomainOn
		obs.URL = result.SubdomainURL
	}
	result.PublicAccess = ops.SummarizePublicAccess(hostname, rec, obs.Observed, result.SubdomainURL)

	// HTTP readiness wait. Skip when the route was already live before this
	// call (meta present — an unmeta'd already-on state can't prove the L7
	// route finished propagating, so still probe) or on deferred-start
	// (container alive, no app process by design — 502 is expected until
	// zerops_dev_server action=start runs).
	skipProbe := (!enabledNow && meta != nil) || deferredStart
	if !skipProbe && result.SubdomainURL != "" {
		if waitErr := ops.WaitHTTPReady(ctx, httpClient, result.SubdomainURL); waitErr != nil {
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("subdomain %s not HTTP-ready: %v (next zerops_verify may need to retry)", result.SubdomainURL, waitErr))
		}
	}
	return left
}

// switchPublicSubdomain switches the subdomain and waits for its process, by
// its id. kept, when there is one, names that process before the wait.
func switchPublicSubdomain(ctx context.Context, client platform.Client, projectID, hostname, action string, kept *keptCall) (*ops.SubdomainResult, error) {
	result, err := ops.Subdomain(ctx, client, projectID, hostname, action)
	if err != nil {
		return nil, fmt.Errorf("%s subdomain: %w", action, err)
	}
	process := result.Process
	if process == nil { // The direct read in ops.Subdomain found the route already as asked.
		return result, nil
	}
	kept.name([]string{process.ID})
	if ops.IsProcessLive(process.Status) {
		// The platform returns an accepted process before changing the route.
		// A failed operation must leave the enable-once stamp unset, and one
		// that succeeds sets it however long it took: the wait ends with the
		// process, within PollProcess's own bound.
		process, err = ops.FollowProcess(ctx, client, process.ID, nil)
		if err != nil {
			return nil, fmt.Errorf("wait for subdomain %s: %w", action, err)
		}
	}
	if ops.ProcessOutcomeOf(process.Status) != ops.ProcessFinished {
		return nil, fmt.Errorf("subdomain %s ended %s", action, process.Status)
	}
	return result, nil
}

// settleSwitchedOn records zcp's own switch-on once it ended: stamped when it
// opened the subdomain. One a person closed meanwhile keeps their close: zcp
// switches it off again, also after a switch-on whose end it could not see,
// and answers closed.
func settleSwitchedOn(ctx context.Context, client platform.Client, projectID, stateDir, hostname string, opened bool) (rec topology.PublicAccessRecord, closed bool, err error) {
	rec, err = recordSwitchedOn(stateDir, hostname, opened)
	if err != nil || rec.Intent != topology.PublicAccessNone {
		return rec, false, err
	}
	if _, err := switchPublicSubdomain(ctx, client, projectID, hostname, actionDisable, nil); err != nil {
		return rec, false, fmt.Errorf("the subdomain of %s was closed while zcp switched it on and may still be public, close it with zerops_subdomain action=disable: %w", hostname, err)
	}
	return rec, true, nil
}

// recordSwitchedOn stamps a switch-on of zcp's own that opened the subdomain,
// and answers the record as it stands.
func recordSwitchedOn(stateDir, hostname string, opened bool) (topology.PublicAccessRecord, error) {
	rec, err := workflow.ChangePublicAccess(stateDir, hostname, func(now topology.PublicAccessRecord) topology.PublicAccessRecord {
		if !opened {
			return now
		}
		return stampedPublicAccess(now)
	})
	if err != nil {
		return rec, fmt.Errorf("zcp's switch-on of the subdomain of %s is not recorded: %w", hostname, err)
	}
	return rec, nil
}

// isDeferredStartTarget reports whether hostname is a deferred-start runtime
// right now — a dev-mode dynamic container idling on `zsc noop --silent`
// with no app process until `zerops_dev_server action=start`. Nil meta or
// svc (recipe-authoring / manual-import / lookup failure) fails closed to
// false (not deferred) so the caller's default listener assumption stays
// permissive, matching the pre-E9 behavior for meta-less services.
func isDeferredStartTarget(meta *workflow.ServiceMeta, svc *platform.ServiceStack, hostname string) bool {
	if meta == nil || svc == nil {
		return false
	}
	class := topology.RuntimeClassFor(svc.ServiceStackTypeInfo.ServiceStackTypeVersionName)
	return topology.IsDeferredStart(meta.ModeFor(hostname), class)
}

// modeAllowsSubdomain is the topology-side guard: production and unknown
// modes default to no auto-enable — explicit opt-in via extending the
// switch when a new mode lands. Dev/stage/simple/standard name live
// Zerops runtimes that serve HTTP; local-stage is the stage half of a
// local standard pair (the remote runtime that serves traffic).
// ModeLocalOnly has no remote runtime at all, so there is nothing to
// auto-enable.
func modeAllowsSubdomain(mode topology.Mode) bool {
	switch mode {
	case topology.PlanModeDev,
		topology.PlanModeStandard,
		topology.ModeStage,
		topology.PlanModeSimple,
		topology.PlanModeLocalStage:
		return true
	case topology.ModeLocalOnly:
		return false
	}
	return false
}

// serviceEligibleForSubdomain decides whether to attempt auto-enable, and
// returns the service's current direct state alongside the boolean so callers that
// proceed to enable can read its TypeVersion for runtime-class
// classification (used by the deferred-start probe-skip predicate).
//
//  1. Mode allow-list (when meta is supplied with a non-empty Mode).
//     Empty Mode or nil meta → permissive: pass through to the system
//     check. Recipe-authoring and manual-import paths are meta-less; their
//     intent is signaled by import yaml's enableSubdomainAccess: true and
//     verified by the Enable response (success or serviceStackIsNotHttp).
//
//  2. IsSystem() defensive guard via ops.LookupService (one ListServicesDirect
//     RT). Five upstream filters already keep system stacks off this code-
//     path (discover.go:101, route.go:210/238/276, compute_envelope.go:186,
//     adopt_local.go:75, workflow_adopt_local.go:91), but explicit-hostname
//     paths through FindService/GetService accept any input. The guard
//     defends against future call sites and maintains the invariant that
//     L7 routing is never auto-enabled on platform-internal stacks.
//
// A lookup failure is returned: the caller says public access was not
// checked, and why.
func serviceEligibleForSubdomain(
	ctx context.Context,
	client platform.Client,
	meta *workflow.ServiceMeta,
	projectID, targetService string,
) (*platform.ServiceStack, bool, error) {
	if meta != nil && meta.Mode != "" && !modeAllowsSubdomain(meta.Mode) {
		return nil, false, nil
	}
	svc, err := ops.LookupService(ctx, client, projectID, targetService)
	if err != nil {
		return nil, false, fmt.Errorf("resolve service hostname: %w", err)
	}
	if svc == nil || svc.IsSystem() {
		return nil, false, nil
	}
	// A search resolves the hostname but can still show a route as off after
	// the enable completes. Reconciliation must use the direct state.
	fresh, err := client.GetService(ctx, svc.ID)
	if err != nil {
		return nil, false, fmt.Errorf("read service by ID: %w", err)
	}
	if fresh == nil {
		return nil, false, errors.New("service was not returned")
	}
	return fresh, true, nil
}

// isServiceStackIsNotHTTPErr classifies a platform error as the
// "stack is not HTTP-shaped" rejection. Used by ensurePublicAccess
// to swallow this specific signal silently — workers, F8 deferred dev-
// servers, and any non-HTTP stack land here without polluting result.Warnings.
//
// Lives in tools/ (caller-side), not in ops/, so ops.Subdomain.Enable stays
// honest: explicit zerops_subdomain enable callers still receive the error
// as a real diagnostic ("your yaml is missing httpSupport: true on the
// port"). The downgrade is contextual to auto-enable, not structural.
func isServiceStackIsNotHTTPErr(err error) bool {
	var pe *platform.PlatformError
	if !errors.As(err, &pe) {
		return false
	}
	return pe.APICode == apiCodeServiceStackIsNotHTTP
}
