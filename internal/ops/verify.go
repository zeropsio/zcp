package ops

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// Verify status constants.
const (
	StatusHealthy   = "healthy"
	StatusDegraded  = "degraded"
	StatusUnhealthy = "unhealthy"
	CheckPass       = "pass"
	CheckFail       = "fail"
	CheckSkip       = "skip"
	CheckInfo       = "info"    // advisory — LLM sees the data but aggregateStatus ignores it
	CheckPending    = "pending" // in-flight state change (e.g. subdomain enable) — never degrades, like skip
)

// HTTPDoer executes HTTP requests (satisfied by *http.Client).
type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// VerifyResult is the verification result for a single service.
type VerifyResult struct {
	Hostname string `json:"hostname"`
	Type     string `json:"type"` // "runtime", "managed", "pool" or "sandbox"
	// TypeVersion is the live stack type-version (e.g. "ubuntu/bun@1.3.9",
	// "php-nginx@8.4"). Carried so callers can classify the RuntimeClass
	// without a second API read — the verify tool uses it to annotate the
	// durability of a deferred-start (dev-mode dynamic) pass (RC-A′).
	TypeVersion           string        `json:"typeVersion,omitempty"`
	RuntimeClass          string        `json:"runtimeClass,omitempty"`
	RuntimeClassification string        `json:"runtimeClassification,omitempty"`
	Status                string        `json:"status"` // "healthy", "degraded", "unhealthy"
	Checks                []CheckResult `json:"checks"`
}

// PassedForLifecycle reports whether this verify result should count as a
// successful verify for work-session auto-close. Healthy always passes. A
// DEGRADED result passes ONLY when its sole failing checks are cosmetic
// http_public 4xx responses — the server is reachable and routing, and a 404 at
// `/` is normal for a REST API with no root route, so the deploy genuinely
// delivered a working app. A 5xx, a connection error, a failed service_running
// check, or any other failing check is a real problem and does NOT pass.
//
// This decouples the auto-close GATE from the cosmetic http_public fail: the
// verify RESPONSE still reports status=degraded (the agent stays honest about
// the 404 and is nudged to verify a real endpoint), but a REST API whose `/`
// 404s no longer blocks the session from auto-closing — which previously
// forced agents to add a throwaway root route just to clear the gate.
func (r *VerifyResult) PassedForLifecycle() bool {
	if r == nil {
		return false
	}
	if r.Status == StatusHealthy {
		return true
	}
	if r.Status != StatusDegraded {
		return false
	}
	for _, c := range r.Checks {
		if c.Status != CheckFail {
			continue
		}
		if c.Name == checkNameHTTPRoot && c.HTTPStatus >= 400 && c.HTTPStatus < 500 {
			continue // cosmetic: server reachable, / just not a 2xx route
		}
		return false // a non-cosmetic failure blocks
	}
	return true
}

// RuntimeMeta carries local deploy metadata into verify without coupling ops to
// workflow's ServiceMeta persistence layer.
type RuntimeMeta struct {
	ServesHTTP bool
	Recorded   bool
	Setup      string
}

func (m RuntimeMeta) recordedServesHTTP() *bool {
	if !m.Recorded {
		return nil
	}
	return &m.ServesHTTP
}

// Recovery is the ops-layer alias of topology.Recovery — promoted to layer-2
// vocabulary so workflow.StepCheck and tools.CheckWire both reference the
// same struct without per-layer mirrors.
type Recovery = topology.Recovery

// PublicAccessInput carries the user's persisted public-access intent plus
// whether the runtime is deferred-start into verify, without coupling ops to
// workflow's ServiceMeta persistence layer (mirrors RuntimeMeta's
// decoupling pattern). DeferredStart is topology.IsDeferredStart(mode,
// class) as computed by the caller — ops has no Mode of its own (topology.
// Mode is a ZCP concept persisted in ServiceMeta, which ops must not
// import per the architecture's layering rule).
type PublicAccessInput struct {
	Record        topology.PublicAccessRecord
	DeferredStart bool
	// DevServer is a runtime a dev server serves — a dev-mode dynamic
	// runtime, whatever its dev server's live state: its HTTP probes give a
	// page its first compile (devServerFirstCompile).
	DevServer bool
	// DevPorts are the dev service's declared dev servers with a port, when
	// it declares more than one (docs/spec-mate.md §2.8a): http_internal,
	// and http_root while the subdomain is on, are checked per server and
	// port. Empty: one check on the service's preferred HTTP port.
	DevPorts []DevPort
	// HealthPath is the path the service's HTTP checks probe when it serves
	// one other than `/`: its one dev server's declared healthPath, or the
	// deployed setup's deploy.readinessCheck.httpGet.path. Empty: `/`.
	HealthPath string
}

// DevPort is one declared dev server with a port and its supervisor status.
type DevPort struct {
	Name   string
	Port   int
	Status devsup.Status
	// HealthPath is the server's declared healthPath (devsup.Server), the
	// path its checks probe. Empty: `/`.
	HealthPath string
	// LoopbackOnly: the server listens only at a loopback address, by
	// design — verify judges it where it listens, not at the hostname.
	LoopbackOnly bool
}

// defaultPublicAccessInput is what meta-less callers (Verify, VerifyAll, and
// any caller not wired to workflow.ServiceMeta) pass: auto intent, not
// deferred-start. This reproduces the historical single-rule verify
// behavior for a service with no recorded intent — subdomain off ⇒ fail +
// enable recovery (docs/spec-workflows.md §8 O3 PA-4's auto∧listener∧off
// case).
func defaultPublicAccessInput() PublicAccessInput {
	return PublicAccessInput{Record: topology.PublicAccessRecord{Intent: topology.PublicAccessAuto}}
}

// CheckResult is the result of a single verification check.
type CheckResult struct {
	Name       string    `json:"name"`                 // "service_running", "error_logs", etc.
	Status     string    `json:"status"`               // "pass", "fail", "skip"
	Detail     string    `json:"detail,omitempty"`     // human-readable detail on fail/skip
	HTTPStatus int       `json:"httpStatus,omitempty"` // HTTP status code (0 = N/A)
	Recovery   *Recovery `json:"recovery,omitempty"`

	// BodyText is document.body.innerText captured by agent-browser after
	// the HTTP probe connected. Best-effort: populated only when an actual
	// browser walk succeeded (so SPA-rendered pages reach a real DOM
	// instead of an unhydrated shell, and framework error pages like
	// Laravel Ignition surface their actual content). Capped at
	// browserBodyTextCap. Absent on connect-failure, when agent-browser
	// is missing, or when the walk fork-recovered / wedged. Never an
	// error signal — its absence is normal in local dev.
	BodyText string `json:"bodyText,omitempty"`

	// ConsoleErrors is at most browserConsoleMax recent console.error /
	// uncaught-exception messages from the same agent-browser walk that
	// produced BodyText. Each entry is capped at browserConsoleEntryCap
	// chars. Absent under the same conditions as BodyText.
	ConsoleErrors []string `json:"consoleErrors,omitempty"`

	// KeptSignIn is set only when the browser walk behind BodyText started
	// a browser that could not restore all of the kept sign-in: what was not
	// restored and what to do (docs/spec-mate.md §2.6c). It concerns that
	// walk alone and never marks the check failed.
	KeptSignIn string `json:"keptSignIn,omitempty"`

	// Server and Port name the dev server a per-port check probed — set only
	// when a dev service declares several (PublicAccessInput.DevPorts).
	Server string `json:"server,omitempty"`
	Port   int    `json:"port,omitempty"`
	// URL is the address a per-port check probed (absent when the server
	// was not probed).
	URL string `json:"url,omitempty"`
}

// isManagedCategory returns true if the API category represents a managed service.
func isManagedCategory(categoryName string) bool {
	switch categoryName {
	case "STANDARD", "SHARED_STORAGE", "OBJECT_STORAGE", "LOCAL_STORAGE":
		return true
	default:
		return false
	}
}

// Verify runs health verification checks for a single service.
func Verify(
	ctx context.Context,
	client platform.Client,
	fetcher platform.LogFetcher,
	httpClient HTTPDoer,
	projectID string,
	hostname string,
) (*VerifyResult, error) {
	return VerifyWithRuntimeMeta(ctx, client, fetcher, httpClient, projectID, hostname, RuntimeMeta{})
}

// VerifyWithRuntimeMeta runs health verification for one service with optional
// local deploy metadata that records whether the deployed setup serves HTTP.
// Public-access intent defaults to auto/not-deferred-start (see
// defaultPublicAccessInput) — callers that know the service's persisted
// public-access record use VerifyWithMeta directly.
func VerifyWithRuntimeMeta(
	ctx context.Context,
	client platform.Client,
	fetcher platform.LogFetcher,
	httpClient HTTPDoer,
	projectID string,
	hostname string,
	runtimeMeta RuntimeMeta,
) (*VerifyResult, error) {
	return VerifyWithMeta(ctx, client, fetcher, httpClient, projectID, hostname, runtimeMeta, defaultPublicAccessInput())
}

// VerifyWithMeta runs health verification for one service with both local
// deploy metadata and the caller-supplied public-access input (§8 O3 PA-4).
func VerifyWithMeta(
	ctx context.Context,
	client platform.Client,
	fetcher platform.LogFetcher,
	httpClient HTTPDoer,
	projectID string,
	hostname string,
	runtimeMeta RuntimeMeta,
	publicAccess PublicAccessInput,
) (*VerifyResult, error) {
	services, err := client.ListServices(ctx, projectID)
	if err != nil {
		return nil, err
	}
	svc, err := FindService(services, hostname)
	if err != nil {
		return nil, err
	}
	return verifyService(ctx, client, fetcher, httpClient, projectID, svc, runtimeMeta, publicAccess)
}

// verifyService runs health verification checks for a pre-resolved service.
// Used by Verify (after resolution) and VerifyAll (with pre-fetched list).
func verifyService(
	ctx context.Context,
	client platform.Client,
	fetcher platform.LogFetcher,
	httpClient HTTPDoer,
	projectID string,
	svc *platform.ServiceStack,
	runtimeMeta RuntimeMeta,
	publicAccess PublicAccessInput,
) (*VerifyResult, error) {
	typeVersion := svc.ServiceStackTypeInfo.ServiceStackTypeVersionName
	// A pool or Box is classified by type string, not category: a pool
	// reports USER like a runtime, Box STANDARD like a database (PS-1).
	// Both are verified by service_running alone here — an HTTP or log probe
	// addressed to a pool's hostname reaches one random container of up to
	// ten, so it would answer for none of them (PS-3). The tool layer adds
	// each one's orchestrator check: a pool's through its orchestrator, a
	// Box's keyless ping of its workspace API (PoolOrchestratorCheck,
	// BoxOrchestratorCheck; PS-9).
	leased := topology.IsPoolOrSandboxType(typeVersion)
	managed := leased || isManagedCategory(svc.ServiceStackTypeInfo.ServiceStackTypeCategoryName)

	result := &VerifyResult{
		Hostname:    svc.Name,
		Type:        "runtime",
		TypeVersion: svc.ServiceStackTypeInfo.ServiceStackTypeVersionName,
	}
	switch {
	case topology.IsPoolType(typeVersion):
		result.Type = runtimeClassPool
	case topology.IsSandboxType(typeVersion):
		result.Type = runtimeClassSandbox
	case managed:
		result.Type = runtimeClassManaged
	}

	// Check 1: service_running (must pass first).
	runningCheck := checkServiceRunning(ctx, client, fetcher, projectID, svc)
	result.Checks = append(result.Checks, runningCheck)

	// Managed services, pools and Boxes: only check service_running.
	if managed {
		result.Status = aggregateStatus(result.Checks)
		return result, nil
	}

	// Classify runtime for check dispatch.
	rc := classifyRuntime(
		svc.ServiceStackTypeInfo.ServiceStackTypeVersionName,
		len(svc.Ports) > 0,
		runtimeMeta.recordedServesHTTP(),
	)
	result.RuntimeClass = rc.String()
	result.RuntimeClassification = runtimeClassificationProvenance(rc, runtimeMeta)

	// If not running, skip remaining checks based on runtime class — but
	// preserve the subdomain Recovery emission. Subdomain access is
	// independent of running state (the agent can enable it any time);
	// short-circuiting here would hide it until service_running passes,
	// forcing serial recovery instead of parallel. Plan v4 §2.1 side fix.
	if runningCheck.Status != CheckPass {
		result.Checks = append(result.Checks, skipChecksForClass(rc)...)
		// Replace the http_public skip with a subdomain-disabled fail when
		// the service has neither subdomain access nor a running container,
		// so the agent sees BOTH actionable hints in one verify pass. Only
		// for the auto/subdomain intents (§8 O3 PA-4) — a `none` or
		// `domain` intent means the user opted out of subdomain reachability
		// or is served by a custom domain instead, so no subdomain recovery
		// applies there even while the container is down.
		intent := publicAccess.Record.Intent
		wantsSubdomain := intent == topology.PublicAccessAuto || intent == topology.PublicAccessSubdomain
		if !svc.SubdomainAccess && wantsSubdomain && (rc == RuntimeDynamic || rc == RuntimeImplicit || rc == RuntimeStatic) {
			replaceCheck(result.Checks, checkNameHTTPRoot, CheckResult{
				Name:     checkNameHTTPRoot,
				Status:   CheckFail,
				Detail:   "subdomain access not enabled — service is not reachable via HTTP (independent of service_running)",
				Recovery: &Recovery{Tool: "zerops_subdomain", Action: subdomainActionEnable, Args: map[string]string{"serviceHostname": svc.Name}},
			})
		}
		result.Status = aggregateStatus(result.Checks)
		return result, nil
	}

	// Run checks in parallel groups.
	var (
		mu         sync.Mutex
		logChecks  []CheckResult
		httpChecks []CheckResult
		wg         sync.WaitGroup
	)

	// Group A: log checks (single API call).
	needLogs := rc == RuntimeDynamic || rc == RuntimeImplicit || rc == RuntimeWorker
	if needLogs {
		wg.Go(func() {
			logAccess, logErr := client.GetProjectLog(ctx, projectID)
			checks := batchLogChecks(ctx, fetcher, logAccess, logErr, svc.ID)
			mu.Lock()
			logChecks = checks
			mu.Unlock()
		})
	}

	// Group B: HTTP checks — http_internal (project-network reachability,
	// every HTTP-class runtime) + http_public (subdomain/domain
	// reachability, gated by the user's public-access intent). Each probes
	// the health path the service declares (a dev server's healthPath, the
	// deployed readinessCheck path), else `/`; feature paths stay with the
	// workflows that know them. http_internal/http_public ask the two
	// questions verify is qualified to answer (docs/spec-workflows.md §8 O3
	// PA-4).
	needHTTP := rc == RuntimeDynamic || rc == RuntimeImplicit || rc == RuntimeStatic
	if needHTTP {
		wg.Go(func() {
			listener := !publicAccess.DeferredStart
			// A dev server compiles a page on its first request: the
			// internal probe goes first and is given that compile, so the
			// public one finds the page compiled.
			probe := newHTTPProbe(httpClient, publicAccess.DevServer && rc == RuntimeDynamic)
			perPort := len(publicAccess.DevPorts) > 0
			var checks []CheckResult
			if perPort {
				checks = append(checks, devPortInternalChecks(ctx, probe, svc, publicAccess.DevPorts)...)
			} else {
				checks = append(checks, checkHTTPInternal(ctx, probe, svc, publicAccess.DeferredStart, publicAccess.HealthPath))
			}

			obs, obsErr := ObservePublicAccess(ctx, client, projectID, svc)
			switch {
			case obsErr != nil:
				checks = append(checks, CheckResult{
					Name:   checkNameHTTPRoot,
					Status: CheckFail,
					Detail: fmt.Sprintf("observe public access: %v", obsErr),
				})
			case perPort && obs.Observed.Subdomain == topology.SubdomainOn:
				checks = append(checks, devPortPublicChecks(ctx, client, probe, projectID, svc, publicAccess.DevPorts)...)
			default:
				checks = append(checks, buildHTTPPublicChecks(ctx, client, probe, projectID, svc, publicAccess.Record.Intent, obs, listener, publicAccess.HealthPath)...)
			}
			hostRefusedInside(checks)
			mu.Lock()
			httpChecks = checks
			mu.Unlock()
		})
	}

	wg.Wait()

	// Assemble checks in deterministic order: logs, then HTTP.
	result.Checks = append(result.Checks, logChecks...)
	result.Checks = append(result.Checks, httpChecks...)

	result.Status = aggregateStatus(result.Checks)
	return result, nil
}

// hostRefusedInside reads an internal answer of 4xx beside a public answer
// of 2xx/3xx for the same path: the server is reached and serves, and only
// the Host it was asked under differs — the service's hostname inside, its
// subdomain outside — which a dev server's host check refuses (Vite's
// allowedHosts answers 403, measured on a Medusa dev half 2026-10-02). It is
// advisory (CheckInfo), the answer kept as it came: a service reaching this
// one by its hostname gets the same refusal. A 5xx is the server's own
// failure, and a 4xx with no public answer has nothing to set it against;
// both stay failed.
func hostRefusedInside(checks []CheckResult) {
	for i := range checks {
		in := &checks[i]
		if in.Name != checkNameHTTPInternal || in.Status != CheckFail || in.HTTPStatus < 400 || in.HTTPStatus >= 500 {
			continue
		}
		// The public answer for the same port (Port is 0 for the one-port
		// pair of checks).
		served := slices.ContainsFunc(checks, func(c CheckResult) bool {
			return c.Name == checkNameHTTPRoot && c.Port == in.Port && c.Status == CheckPass
		})
		if !served {
			continue
		}
		in.Status = CheckInfo
		in.Detail = fmt.Sprintf("HTTP %d on the internal address while the public address serves the same path: the server answers, and refuses the service's hostname as the Host (a dev server's host check, e.g. Vite's allowedHosts). A service calling this one by its hostname gets the same answer; allow the hostname in the server's host list if one must.", in.HTTPStatus)
	}
}

// replaceCheck overwrites the named check in-place with the replacement.
// No-op when the check is absent. Used by the service-not-running branch
// to upgrade an http_public skip to a subdomain-disabled fail with Recovery
// (plan v4 §2.1 side fix).
func replaceCheck(checks []CheckResult, name string, replacement CheckResult) {
	for i := range checks {
		if checks[i].Name == name {
			checks[i] = replacement
			return
		}
	}
}

func runtimeClassificationProvenance(rc RuntimeClass, runtimeMeta RuntimeMeta) string {
	if !runtimeMeta.Recorded {
		return ""
	}
	if runtimeMeta.ServesHTTP && rc == RuntimeWorker {
		return "classified worker: the service declares no port"
	}
	if runtimeMeta.Setup != "" {
		if runtimeMeta.ServesHTTP {
			return fmt.Sprintf("classified HTTP runtime from deployed setup %q (has HTTP)", runtimeMeta.Setup)
		}
		return fmt.Sprintf("classified worker from deployed setup %q (no HTTP)", runtimeMeta.Setup)
	}
	if runtimeMeta.ServesHTTP {
		return "classified HTTP runtime from recorded deployed setup (has HTTP)"
	}
	if rc == RuntimeWorker {
		return "classified worker from recorded deployed setup (no HTTP)"
	}
	return "classified from recorded deployed setup"
}

// skipChecksForClass returns skip results for all checks applicable to the runtime class.
func skipChecksForClass(rc RuntimeClass) []CheckResult {
	skipDetail := "service not running"
	var checks []CheckResult

	switch rc {
	case RuntimeDynamic:
		checks = append(checks,
			CheckResult{Name: checkNameErrorLogs, Status: CheckSkip, Detail: skipDetail},
			CheckResult{Name: checkNameHTTPInternal, Status: CheckSkip, Detail: skipDetail},
			CheckResult{Name: checkNameHTTPRoot, Status: CheckSkip, Detail: skipDetail},
		)
	case RuntimeImplicit:
		checks = append(checks,
			CheckResult{Name: checkNameErrorLogs, Status: CheckSkip, Detail: skipDetail},
			CheckResult{Name: checkNameHTTPInternal, Status: CheckSkip, Detail: skipDetail},
			CheckResult{Name: checkNameHTTPRoot, Status: CheckSkip, Detail: skipDetail},
		)
	case RuntimeStatic:
		checks = append(checks,
			CheckResult{Name: checkNameHTTPInternal, Status: CheckSkip, Detail: skipDetail},
			CheckResult{Name: checkNameHTTPRoot, Status: CheckSkip, Detail: skipDetail},
		)
	case RuntimeWorker:
		checks = append(checks,
			CheckResult{Name: "error_logs", Status: CheckSkip, Detail: skipDetail},
		)
	case RuntimeManaged:
		// Managed services only get service_running check — no extra skips needed.
	}

	return checks
}

// VerifyAllResult is the verification result for all services in a project.
type VerifyAllResult struct {
	Summary  string         `json:"summary"`
	Status   string         `json:"status"` // healthy/degraded/unhealthy
	Services []VerifyResult `json:"services"`
}

// VerifyAll runs health verification for all non-system services in a project.
func VerifyAll(
	ctx context.Context,
	client platform.Client,
	fetcher platform.LogFetcher,
	httpClient HTTPDoer,
	projectID string,
) (*VerifyAllResult, error) {
	return VerifyAllWithRuntimeMeta(ctx, client, fetcher, httpClient, projectID, nil)
}

// RuntimeMetaResolver returns optional local deploy metadata by hostname.
type RuntimeMetaResolver func(hostname string) RuntimeMeta

// PublicAccessResolver returns the public-access input for a hostname. A nil
// resolver (or a hostname it has no opinion on) falls back to
// defaultPublicAccessInput.
type PublicAccessResolver func(hostname string) PublicAccessInput

// VerifyAllWithRuntimeMeta runs health verification for all services with
// optional per-service local deploy metadata. Public-access intent defaults
// to auto/not-deferred-start for every service (see defaultPublicAccessInput)
// — callers that know per-service persisted public-access records use
// VerifyAllWithMeta directly.
func VerifyAllWithRuntimeMeta(
	ctx context.Context,
	client platform.Client,
	fetcher platform.LogFetcher,
	httpClient HTTPDoer,
	projectID string,
	runtimeMetaFor RuntimeMetaResolver,
) (*VerifyAllResult, error) {
	return VerifyAllWithMeta(ctx, client, fetcher, httpClient, projectID, runtimeMetaFor, nil)
}

// VerifyAllWithMeta runs health verification for all services with both
// per-service local deploy metadata and per-service public-access input.
func VerifyAllWithMeta(
	ctx context.Context,
	client platform.Client,
	fetcher platform.LogFetcher,
	httpClient HTTPDoer,
	projectID string,
	runtimeMetaFor RuntimeMetaResolver,
	publicAccessFor PublicAccessResolver,
) (*VerifyAllResult, error) {
	started := time.Now()
	services, err := client.ListServices(ctx, projectID)
	if err != nil {
		return nil, err
	}

	// Filter to user-facing services.
	var targets []platform.ServiceStack
	for _, svc := range services {
		if !svc.IsSystem() {
			targets = append(targets, svc)
		}
	}
	defer func() {
		fmt.Fprintf(os.Stderr, "[zcp] verified services=%d elapsedMs=%d\n", len(targets), time.Since(started).Milliseconds())
	}()

	if len(targets) == 0 {
		return &VerifyAllResult{
			Summary:  "0/0 healthy",
			Status:   StatusHealthy,
			Services: []VerifyResult{},
		}, nil
	}

	// Run verifyService per service using the pre-fetched service data.
	results := make([]VerifyResult, len(targets))
	var wg sync.WaitGroup

	for i := range targets {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()

			runtimeMeta := RuntimeMeta{}
			if runtimeMetaFor != nil {
				runtimeMeta = runtimeMetaFor(targets[idx].Name)
			}
			publicAccess := defaultPublicAccessInput()
			if publicAccessFor != nil {
				publicAccess = publicAccessFor(targets[idx].Name)
			}
			r, verifyErr := verifyService(ctx, client, fetcher, httpClient, projectID, &targets[idx], runtimeMeta, publicAccess)
			if verifyErr != nil {
				results[idx] = VerifyResult{
					Hostname: targets[idx].Name,
					Type:     "unknown",
					Status:   StatusUnhealthy,
					Checks: []CheckResult{
						{Name: "verify_error", Status: CheckFail, Detail: verifyErr.Error()},
					},
				}
				return
			}
			results[idx] = *r
		}(i)
	}
	wg.Wait()

	overall, healthy := aggregateAllStatus(results)
	return &VerifyAllResult{
		Summary:  fmt.Sprintf("%d/%d healthy", healthy, len(targets)),
		Status:   overall,
		Services: results,
	}, nil
}

// aggregateAllStatus computes the project-wide verify status + healthy count
// from per-service results. overall is `unhealthy` ONLY on a total outage (a
// hard-down service AND nothing healthy left); a partial outage (some healthy)
// or purely cosmetic degradation (e.g. a lone http_public 4xx, no hard-down) is
// `degraded`, never `unhealthy` — so the project status can't contradict the
// lifecycle accepting the deploy (see VerifyResult.PassedForLifecycle).
func aggregateAllStatus(results []VerifyResult) (overall string, healthy int) {
	unhealthy := 0
	for i := range results {
		switch results[i].Status {
		case StatusHealthy:
			healthy++
		case StatusUnhealthy:
			unhealthy++
		} // StatusDegraded counts as neither — captured by the default below
	}
	switch {
	case healthy == len(results):
		return StatusHealthy, healthy
	case unhealthy > 0 && healthy == 0:
		return StatusUnhealthy, healthy
	default:
		return StatusDegraded, healthy
	}
}

// VerifyTypeLease is VerifyResult.Type of a lease: a pool container zcp holds
// by lease (docs/spec-workflows.md §8 DP), not a service.
const VerifyTypeLease = "lease"

// VerifyLease reports a lease: whether its container answers over SSH and the
// dev servers its supervisor reports. A lease is never resolved as a service
// or a service meta — its alias names no service of the project (DP-1) and a
// pool is never probed by service hostname as one container (PS-3).
//
// unreachable is why `ssh <alias> true` failed ("" when it answered): the
// tools layer owns the probe so its stderr is worded in one place. The dev
// servers are read only from a container that answered. No supervisor is no
// failure — a lease need not run one.
func VerifyLease(ctx context.Context, ssh SSHDeployer, lease LeaseTargetInfo, unreachable string) *VerifyResult {
	return VerifyLeaseWithPreview(ctx, ssh, lease, unreachable, LeasePreviewProbe{})
}

// LeasePreviewProbe is what verify of a lease asks its preview with from
// outside: the platform client and project the pool's subdomain is read in,
// and the HTTP client the preview URL is asked through. The zero value asks
// nothing.
type LeasePreviewProbe struct {
	Client    platform.Client
	ProjectID string
	HTTP      HTTPDoer
}

// checkNameLeasePreview is the check of a lease's preview asked from outside:
// its pool's subdomain on the preview server's preview port.
const checkNameLeasePreview = "preview_public"

// VerifyLeaseWithPreview is VerifyLease that also asks, from outside, the
// preview URL of each dev server that has one — the pool's subdomain on the
// server's preview port — so a lease whose dev server answers inside while its
// preview answers 502 outside is degraded, never healthy.
func VerifyLeaseWithPreview(ctx context.Context, ssh SSHDeployer, lease LeaseTargetInfo, unreachable string, preview LeasePreviewProbe) *VerifyResult {
	result := &VerifyResult{Hostname: lease.Alias, Type: VerifyTypeLease}
	identity := fmt.Sprintf("pool %s, container %s", lease.Pool, lease.ContainerHostname)
	if lease.Branch != "" {
		identity += ", branch " + lease.Branch
	}
	result.Checks = append(result.Checks, CheckResult{Name: "lease", Status: CheckInfo, Detail: identity})
	if unreachable != "" {
		result.Checks = append(result.Checks, CheckResult{Name: "ssh_reachable", Status: CheckFail, Detail: unreachable})
		result.Status = StatusUnhealthy
		return result
	}
	result.Checks = append(result.Checks, CheckResult{Name: "ssh_reachable", Status: CheckPass})
	result.Checks = append(result.Checks, leaseDevServerChecks(ctx, ssh, lease.Alias, lease.Pool, preview)...)
	result.Status = StatusHealthy
	for _, c := range result.Checks {
		if c.Status == CheckFail {
			result.Status = StatusDegraded
		}
	}
	return result
}

// leaseDevServerChecks reads the lease's supervisor (`zcp-devsup ctl status
// --json` over SSH) into one check per dev server it holds — the declared
// entries naming pool, or none — and, with preview set, a check of each
// running server's preview URL asked from outside.
func leaseDevServerChecks(ctx context.Context, ssh SSHDeployer, alias, pool string, preview LeasePreviewProbe) []CheckResult {
	ds, err := ReadDevServers(ctx, ssh, alias, "")
	if ds != nil {
		ds.Service = pool
	}
	var noSup *NoSupervisorError
	var unresponsive *SupervisorUnresponsiveError
	switch {
	case errors.As(err, &noSup):
		return []CheckResult{{Name: "dev_servers", Status: CheckInfo, Detail: leaseNoSupervisorDetail(alias, noSup.Installed)}}
	case errors.As(err, &unresponsive):
		return []CheckResult{{Name: "dev_servers", Status: CheckFail, Detail: unresponsive.Error()}}
	case err != nil:
		return []CheckResult{{Name: "dev_servers", Status: CheckInfo, Detail: "dev servers unreadable: " + err.Error()}}
	}
	servers := ds.Servers()
	if len(servers) == 0 {
		return []CheckResult{{Name: "dev_servers", Status: CheckInfo, Detail: "the supervisor runs no dev server"}}
	}
	checks := make([]CheckResult, 0, len(servers))
	for _, s := range servers {
		status := ds.State.Servers[s.Name].Status
		check := CheckResult{Name: "dev_server", Server: s.Name, Port: s.Port, Detail: string(status), Status: CheckInfo}
		switch status {
		case devsup.StatusRunning:
			check.Status = CheckPass
		case devsup.StatusCrashed:
			check.Status = CheckFail
		case devsup.StatusStopped, devsup.StatusStarting:
			// An advisory state: a stopped server was asked to stop, a
			// starting one is not yet a verdict.
		}
		checks = append(checks, check)
		if c, ok := leasePreviewCheck(ctx, preview, alias, pool, s, ds.State.Servers[s.Name]); ok {
			checks = append(checks, c)
		}
	}
	return checks
}

// firstLine is an error's message without the stack agent-browser appends.
func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// leasePreviewCheck asks the preview URL of server s from outside — the
// pool's subdomain on its preview port, at its health path — patiently, as a
// dev server's first compile is given — then opens it in the browser, failing
// a page that renders nothing and throws. A starting server is not asked: its
// healthPath has not answered, so the preview port answers its holding page
// (503), which says nothing of the code; the check says so, advisory. ok is
// false when there is nothing to ask: no probe, no preview port, a server not
// running or starting, or no preview URL (the pool's subdomain off).
func leasePreviewCheck(ctx context.Context, preview LeasePreviewProbe, alias, pool string, s devsup.Server, st devsup.ServerState) (CheckResult, bool) {
	if preview.Client == nil || preview.HTTP == nil || st.PreviewPort <= 0 {
		return CheckResult{}, false
	}
	if st.Status != devsup.StatusRunning && st.Status != devsup.StatusStarting {
		return CheckResult{}, false
	}
	url := LeasePreviewURL(ctx, preview.Client, preview.ProjectID, pool, st.PreviewPort)
	if url == "" {
		return CheckResult{}, false
	}
	probeURL := url + probePath(s.HealthPath)
	if st.Status == devsup.StatusStarting {
		return CheckResult{
			Name: checkNameLeasePreview, Status: CheckInfo, URL: probeURL, Server: s.Name, Port: st.PreviewPort,
			Detail: fmt.Sprintf("not asked: %s is still starting (its %s has not answered yet), so its preview URL shows the page that waits for it — no verdict on the code. Verify again once zerops_dev_server action=status hostname=%q name=%q says running",
				s.Name, probePath(s.HealthPath), alias, s.Name),
		}, true
	}
	check := newHTTPProbe(preview.HTTP, true).probe(ctx, probeURL, checkNameLeasePreview)
	check.URL, check.Server, check.Port = probeURL, s.Name, st.PreviewPort
	if check.Status == CheckPass {
		// A 2xx proves the page arrived, not that it runs: the browser walk
		// reads what the page itself (the root, never a health endpoint)
		// rendered, as the stage's http_root does. An empty page with an
		// uncaught error is an app that did not start — or one that renders
		// late, which a look in the browser tells apart.
		check.BodyText, check.ConsoleErrors, check.KeptSignIn = renderHTTPRoot(ctx, url+"/")
		if check.BodyText == "" && len(check.ConsoleErrors) > 0 {
			check.Status = CheckFail
			check.Detail = fmt.Sprintf("the page arrived, but the browser found it empty with an uncaught error: %s. Look at %s/ with zerops_browser; a page that stays blank needs its dev server restarted (zerops_dev_server action=restart hostname=%q name=%q), and when a fresh one stays blank too, the branch's code breaks it",
				firstLine(check.ConsoleErrors[0]), url, alias, s.Name)
		}
	}
	return check, true
}
