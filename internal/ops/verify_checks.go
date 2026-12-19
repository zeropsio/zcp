package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

const (
	checkNameServiceRunning = "service_running"
	checkNameErrorLogs      = "error_logs"
	// checkNameHTTPRoot names the PUBLIC-reachability check (subdomain URL /
	// custom domain). The identifier is kept from the pre-PA-4 single-check
	// design (verify_lifecycle_test.go, outside this slice's write-set,
	// references it by identifier only) — its value moved from "http_root"
	// to "http_public" because PA-4 (docs/spec-workflows.md §8 O3) splits
	// the old single http_root check into an internal probe
	// (checkNameHTTPInternal) and this public one. Nothing outside ops
	// parses a verify check by the string "http_root" (grepped the eval
	// liveness/internalLiveness families and internal/authoring/port —
	// both derive their booleans independently, never by check name), so
	// the rename needed no other reader updated.
	checkNameHTTPRoot = "http_public"
	// checkNameHTTPInternal names the project-network reachability probe
	// (GET http://<hostname>:<port><health path>) — independent of public-access intent
	// (docs/spec-workflows.md §8 O3 PA-4).
	checkNameHTTPInternal = "http_internal"
	// checkNamePublicDomain names one custom-domain reachability probe
	// (GET https://<domain>/) — one per domain routed to the service.
	checkNamePublicDomain = "public_domain"
	runtimeStatic         = "static"
	runtimeNginx          = "nginx"
	runtimePHPApach       = "php-apache"
	runtimePHPNginx       = "php-nginx"
	// httpRootBodyReadCap bounds the bytes we read from the GET / response
	// body. Detail still calls truncateBody(body, 200) for envelope
	// compactness; the larger read budget exists so the browser-render
	// step (and any future caller that needs more raw content) does not
	// have to re-issue the request.
	httpRootBodyReadCap = 16 << 10
)

// RuntimeClass categorizes services for verify check dispatch.
type RuntimeClass int

const (
	RuntimeDynamic  RuntimeClass = iota // nodejs, go, bun, python, rust, java, deno, dotnet
	RuntimeImplicit                     // php-apache, php-nginx
	RuntimeStatic                       // static, nginx
	RuntimeWorker                       // any runtime with no run.ports
	RuntimeManaged                      // postgresql, valkey, etc.
)

// RuntimeClass canonical display names — the single owner of these strings
// (VerifyResult.Type reuses runtimeClassManaged, runtimeClassPool and
// runtimeClassSandbox for the service kinds that get service_running alone).
const (
	runtimeClassDynamic  = "dynamic"
	runtimeClassImplicit = "implicit"
	runtimeClassStatic   = "static"
	runtimeClassWorker   = "worker"
	runtimeClassManaged  = "managed"
	runtimeClassPool     = "pool"
	runtimeClassSandbox  = "sandbox"
	runtimeClassUnknown  = "unknown"
)

func (rc RuntimeClass) String() string {
	switch rc {
	case RuntimeDynamic:
		return runtimeClassDynamic
	case RuntimeImplicit:
		return runtimeClassImplicit
	case RuntimeStatic:
		return runtimeClassStatic
	case RuntimeWorker:
		return runtimeClassWorker
	case RuntimeManaged:
		return runtimeClassManaged
	default:
		return runtimeClassUnknown
	}
}

// classifyRuntime determines the runtime class from service type and port presence.
//
// `serviceType` is the live API `ServiceStackTypeVersionName` — post-
// Sunday-release that carries the composite OS-prefixed form
// (`alpine/php-nginx@8.4`). Strip the OS prefix and mode suffix via
// `topology.CanonicalBareForm` before the switch so the bare-name cases
// (`runtimePHPNginx`, `runtimeNginx`, etc.) match regardless of which
// shape the API returns.
//
// A recorded "serves HTTP" never stands in for ports the service does not
// declare: the record is what the host last deployed through ZCP, the ports
// are what it declares now.
func classifyRuntime(serviceType string, hasPorts bool, recordedServesHTTP *bool) RuntimeClass {
	if recordedServesHTTP != nil && !*recordedServesHTTP {
		return RuntimeWorker
	}
	canonical := topology.CanonicalBareForm(serviceType)
	base, _, _ := strings.Cut(canonical, "@")
	switch base {
	case runtimePHPApach, runtimePHPNginx:
		return RuntimeImplicit
	case runtimeStatic, runtimeNginx:
		return RuntimeStatic
	}
	// Dynamic runtimes become workers when they have no ports.
	if !hasPorts {
		return RuntimeWorker
	}
	return RuntimeDynamic
}

func checkServiceRunning(ctx context.Context, client platform.Client, fetcher platform.LogFetcher, projectID string, svc *platform.ServiceStack) CheckResult {
	if svc.IsLive() {
		return CheckResult{Name: checkNameServiceRunning, Status: CheckPass}
	}
	return CheckResult{
		Name:     checkNameServiceRunning,
		Status:   CheckFail,
		Detail:   fmt.Sprintf("service status: %s", svc.Status),
		Recovery: NonRunningRecovery(ctx, client, fetcher, projectID, svc.Name, svc.Status),
	}
}

// batchLogChecks fetches error logs once and produces a single "error_logs" check.
func batchLogChecks(
	ctx context.Context, fetcher platform.LogFetcher,
	logAccess *platform.LogAccess, logErr error,
	serviceID string,
) []CheckResult {
	name := checkNameErrorLogs
	if logErr != nil {
		return []CheckResult{{Name: name, Status: CheckSkip, Detail: fmt.Sprintf("log backend unavailable: %v", logErr)}}
	}
	entries, err := fetcher.FetchLogs(ctx, logAccess, platform.LogFetchParams{
		ServiceID: serviceID,
		Severity:  "error",
		Since:     time.Now().Add(-5 * time.Minute),
		Limit:     5,
	})
	if err != nil {
		return []CheckResult{{Name: name, Status: CheckSkip, Detail: fmt.Sprintf("log backend unavailable: %v", err)}}
	}
	if len(entries) > 0 {
		msgs := make([]string, 0, 3)
		for i := range entries {
			if isBenignBootNoise(entries[i].Message) {
				continue // platform/OS boot artifact, zero app signal
			}
			if len(msgs) >= 3 {
				break
			}
			msgs = append(msgs, entries[i].Message)
		}
		if len(msgs) > 0 {
			return []CheckResult{{Name: name, Status: CheckInfo, Detail: strings.Join(msgs, " | ")}}
		}
		// Every error-severity line fetched was benign boot noise → no real
		// app errors to surface.
		return []CheckResult{{Name: name, Status: CheckPass}}
	}
	return []CheckResult{{Name: name, Status: CheckPass}}
}

// benignBootNoise are container boot lines the platform tags error-severity but
// that carry ZERO app signal — systemd/alpine artifacts present in every
// container. Filtered from error_logs so the check surfaces only app-relevant
// errors; without this the agent reads "Failed to start Commit a transient
// machine-id" / "/etc/fstab does not exist" as a deploy error on every verify
// (recurring noise across flow-eval waves 1-3). Conservative + substring-exact
// — only these known-benign lines, never a broad pattern that could mask a real
// error.
var benignBootNoise = []string{
	"Failed to start Commit a transient machine-id",
	"/etc/fstab does not exist",
}

func isBenignBootNoise(msg string) bool {
	for _, sub := range benignBootNoise {
		if strings.Contains(msg, sub) {
			return true
		}
	}
	return false
}

// checkHTTPRoot performs GET / and asks "is the root endpoint serving a
// real response?" — pass on 2xx/3xx, fail on 4xx/5xx with the HTTP status
// surfaced in detail.
//
// History: this check previously passed on any non-5xx response (the
// "is the server alive?" semantic) because flagging API-only services
// as degraded over a `/` 404 produced noise across showcase runs. Eval
// review 20260518-subset revealed the opposite trap: agents read
// `http_root: pass, httpStatus: 404` as proof their endpoints work and
// signed off broken services. Phase 3 of fix-plan inverted the rule —
// the agent's "did the deploy succeed at delivering the user's app?"
// question is what verify needs to answer; reachability-only probing
// stays in `WaitHTTPReady` (used during L7 propagation polling) where
// the "is the server up at all" semantic is still right.
//
// For API-only services where `/` is legitimately not served, the agent
// reads the fail detail ("HTTP 404: ...") and either verifies a real
// endpoint or accepts the cosmetic failure with a one-line note to the
// user — both are honest about the state. Workflow-specific endpoint-
// shape checks (recipe's feature-sweep, bootstrap's /status curl) live
// in the workflow that knows the path.
func checkHTTPRoot(ctx context.Context, httpClient HTTPDoer, url string) CheckResult {
	return probeHTTP(ctx, httpClient, url, checkNameHTTPRoot)
}

// checkHTTPInternal probes the runtime directly over the project network
// (container mode) or the VPN it already needs (local mode) at
// http://<hostname>:<port><health path> — independent of subdomain/domain public-access
// state (docs/spec-workflows.md §8 O3 PA-4).
//
// deferredStart skips the probe with a "start the dev server first" hint
// instead of failing on the expected connection-refused: a dev-mode dynamic
// runtime idles on `zsc noop --silent` with no app process until
// `zerops_dev_server start` runs (§8 O4). deferredStart is exactly
// topology.IsDeferredStart(mode, class) as computed by the caller (tools
// layer) from the STATIC (mode, runtime-class) pair — it does not read the
// dev server's live status. This means a deferred-start runtime's
// http_internal check keeps skipping even after the dev server actually
// starts, UNTIL something else (the caller's mode/class inputs) changes.
// This is a known, documented limitation shared with every other
// topology.IsDeferredStart call site in the codebase (tools/subdomain.go's
// skipDeferredStartProbe, tools/next_actions.go) — none of them read live
// dev-server status either. http_public is unaffected: once
// zerops_dev_server's PA-1 hook auto-enables the subdomain, the LIVE
// observed subdomain state (on/enabling) — not Listener — drives its
// branch, so a running dev server is reflected there regardless of this
// limitation.
func checkHTTPInternal(ctx context.Context, probe httpProbe, svc *platform.ServiceStack, deferredStart bool, healthPath string) CheckResult {
	name := checkNameHTTPInternal
	if deferredStart {
		return CheckResult{Name: name, Status: CheckSkip, Detail: fmt.Sprintf("dev runtime has no process yet — start it with zerops_dev_server action=start hostname=%q, then verify", svc.Name)}
	}
	port, ok := PreferredHTTPPort(svc.Ports)
	if !ok {
		return CheckResult{Name: name, Status: CheckSkip, Detail: "no HTTP port configured"}
	}
	url := "http://" + net.JoinHostPort(svc.Name, strconv.Itoa(port.Port)) + probePath(healthPath)
	return probe.probe(ctx, url, name)
}

// probePath is the path an HTTP check requests: the declared health path, or
// `/` when none is declared.
func probePath(healthPath string) string {
	if healthPath == "" {
		return "/"
	}
	return healthPath
}

// StageProbe is the observation of a Review build's public health path.
// Private parts have outcome ok without an HTTP observation.
type StageProbe struct {
	Outcome string
	URL     string
	Status  int
	At      time.Time
	Reason  string
}

const stageProbeFailed = "failed"

// ProbeStage checks a built version without changing lifecycle verification.
// The caller supplies whether the part serves HTTP and the address it is
// asked at (a preview's private hostname and port); a part that serves HTTP
// without an address cannot be verified, and one that serves none passes
// without a request. The active version must be the requested version on
// both sides of the HTTP observation.
func ProbeStage(ctx context.Context, client platform.Client, doer HTTPDoer, serviceID, versionID, baseURL, healthPath string, servesHTTP bool) StageProbe {
	if !servesHTTP {
		return StageProbe{Outcome: "ok"}
	}
	result := StageProbe{Outcome: "unavailable", URL: strings.TrimRight(baseURL, "/") + probePath(healthPath)}
	if serviceID == "" || versionID == "" || baseURL == "" {
		result.Reason = "the version or the address to ask is unavailable"
		return result
	}
	active := func() (string, error) {
		svc, err := client.GetService(ctx, serviceID)
		if err != nil {
			return "", fmt.Errorf("read active stage version: %w", err)
		}
		if svc == nil || svc.ActiveAppVersion == nil {
			return "", nil
		}
		return svc.ActiveAppVersion.ID, nil
	}
	before, err := active()
	if err != nil || before != versionID {
		result.Reason = "the requested version is not known to be active before the probe"
		return result
	}
	requestCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if httpClient, ok := doer.(*http.Client); ok {
		copyClient := *httpClient
		copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		doer = &copyClient
	}
	if doer == nil {
		doer = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	var probeErr error
	for range 3 {
		attempt, stop := context.WithTimeout(requestCtx, 5*time.Second)
		req, requestErr := http.NewRequestWithContext(attempt, http.MethodGet, result.URL, nil)
		if requestErr != nil {
			stop()
			result.Reason = "invalid public health address: " + requestErr.Error()
			return result
		}
		response, requestErr := doer.Do(req)
		result.At = time.Now().UTC()
		result.Status = 0
		if response != nil {
			if requestErr == nil {
				result.Status = response.StatusCode
			}
			if response.Body != nil {
				_ = response.Body.Close()
			}
		}
		stop()
		probeErr = requestErr
		if requestErr == nil && result.Status >= 200 && result.Status < 400 || requestCtx.Err() != nil {
			break
		}
	}
	after, readErr := active()
	result.Outcome = stageProbeVerdict(versionID, before, after, result.Status, readErr != nil || ctx.Err() != nil)
	switch result.Outcome {
	case "unavailable":
		result.Reason = "the stage version moved or could not be read during the probe"
	case stageProbeFailed:
		if probeErr != nil {
			result.Reason = "health probe: " + probeErr.Error()
		} else {
			result.Reason = fmt.Sprintf("health probe returned HTTP %d", result.Status)
		}
	}
	return result
}

func stageProbeVerdict(expected, before, after string, status int, unreadable bool) string {
	if unreadable || expected == "" || before != expected || after != expected {
		return "unavailable"
	}
	if status >= 200 && status < 400 {
		return "ok"
	}
	return stageProbeFailed
}

// devPortInternalChecks probes each declared dev server's port over the
// project network: a server its supervisor runs is probed, a crashed one
// fails with the way to read it, one not running is skipped with the way to
// start it.
func devPortInternalChecks(ctx context.Context, probe httpProbe, svc *platform.ServiceStack, ports []DevPort) []CheckResult {
	checks := make([]CheckResult, 0, len(ports))
	for _, d := range ports {
		var check CheckResult
		switch d.Status {
		case devsup.StatusRunning, devsup.StatusStarting:
			if d.LoopbackOnly {
				check = CheckResult{Name: checkNameHTTPInternal, Status: CheckInfo,
					Detail: fmt.Sprintf("dev server %s listens on loopback only (127.0.0.1:%d) — by design not reachable by hostname; its supervisor sees it accept there, and the web server in front of it reaches it if proxied", d.Name, d.Port)}
				break
			}
			url := "http://" + net.JoinHostPort(svc.Name, strconv.Itoa(d.Port)) + probePath(d.HealthPath)
			check = probe.probe(ctx, url, checkNameHTTPInternal)
			check.URL = url
		case devsup.StatusCrashed:
			check = CheckResult{Name: checkNameHTTPInternal, Status: CheckFail,
				Detail: fmt.Sprintf("dev server %s crashed — read zerops_dev_server action=logs hostname=%q name=%q, fix it, start it again", d.Name, svc.Name, d.Name)}
		case devsup.StatusStopped:
			check = CheckResult{Name: checkNameHTTPInternal, Status: CheckSkip,
				Detail: fmt.Sprintf("dev server %s is stopped — start it with zerops_dev_server action=start hostname=%q name=%q to check it", d.Name, svc.Name, d.Name)}
		default:
			check = CheckResult{Name: checkNameHTTPInternal, Status: CheckSkip,
				Detail: fmt.Sprintf("dev server %s is not started — start it with zerops_dev_server action=start hostname=%q name=%q to check it", d.Name, svc.Name, d.Name)}
		}
		check.Server, check.Port = d.Name, d.Port
		checks = append(checks, check)
	}
	return checks
}

// devPortPublicChecks probes the subdomain URL of each running dev server
// whose port has HTTP support — Zerops gives every such port its own
// subdomain address. A port without HTTP support is internal only.
func devPortPublicChecks(ctx context.Context, client platform.Client, probe httpProbe, projectID string, svc *platform.ServiceStack, ports []DevPort) []CheckResult {
	proj, err := client.GetProject(ctx, projectID)
	if err != nil || proj.SubdomainHost == "" {
		return []CheckResult{{Name: checkNameHTTPRoot, Status: CheckSkip, Detail: "cannot resolve subdomain URL"}}
	}
	var checks []CheckResult
	for _, d := range ports {
		if d.Status != devsup.StatusRunning && d.Status != devsup.StatusStarting {
			continue
		}
		if !slices.ContainsFunc(svc.Ports, func(p platform.Port) bool { return p.Port == d.Port && (p.HTTPSupport || IsHTTPScheme(p)) }) {
			continue
		}
		check := CheckResult{Name: checkNameHTTPRoot, Status: CheckSkip, Detail: "cannot resolve subdomain URL"}
		if url, _ := subdomainURLForPort(ctx, client, proj.SubdomainHost, svc, d.Port, nil); url != "" {
			check = probe.probe(ctx, url+probePath(d.HealthPath), checkNameHTTPRoot)
			check.URL = url + probePath(d.HealthPath)
		}
		check.Server, check.Port = d.Name, d.Port
		checks = append(checks, check)
	}
	return checks
}

// buildHTTPPublicChecks implements PA-4's http_public rule set
// (docs/spec-workflows.md §8 O3): live observed subdomain/domain state wins
// first (on/enabling, regardless of intent — observed truth is never
// suppressed by a stale intent), then domains-present, then the off-state
// rule keyed by intent. listener is !DeferredStart (see checkHTTPInternal's
// doc-comment for the caveat on how DeferredStart is computed).
func buildHTTPPublicChecks(ctx context.Context, client platform.Client, probe httpProbe, projectID string, svc *platform.ServiceStack, intent topology.PublicAccessIntent, obs PublicAccessObservation, listener bool, healthPath string) []CheckResult {
	name := checkNameHTTPRoot
	switch {
	case obs.Observed.Subdomain == topology.SubdomainOn:
		probeURL := obs.URL
		if probeURL == "" {
			probeURL = ResolveSubdomainURL(ctx, client, projectID, svc)
		}
		if probeURL == "" {
			return []CheckResult{{Name: name, Status: CheckSkip, Detail: "cannot resolve subdomain URL"}}
		}
		probeURL += probePath(healthPath)
		check := probe.probe(ctx, probeURL, checkNameHTTPRoot)
		if check.HTTPStatus > 0 {
			bodyText, consoleErrors, keptSignIn := renderHTTPRoot(ctx, probeURL)
			check.BodyText = bodyText
			check.ConsoleErrors = consoleErrors
			check.KeptSignIn = keptSignIn
		}
		return []CheckResult{check}
	case obs.Observed.Subdomain == topology.SubdomainEnabling:
		return []CheckResult{{Name: name, Status: CheckPending, Detail: "subdomain is being enabled"}}
	case intent == topology.PublicAccessDomain || len(obs.Domains) > 0:
		return publicDomainChecks(ctx, probe.doer, obs.Domains)
	case intent == topology.PublicAccessNone:
		return []CheckResult{{Name: name, Status: CheckSkip, Detail: "internal-only by intent"}}
	case intent == topology.PublicAccessAuto && !listener:
		return []CheckResult{{Name: name, Status: CheckSkip, Detail: "subdomain is enabled automatically once the dev server runs"}}
	case intent == topology.PublicAccessAuto && listener:
		return []CheckResult{{
			Name:     name,
			Status:   CheckFail,
			Detail:   "subdomain access not enabled — service is not reachable via HTTP",
			Recovery: &Recovery{Tool: "zerops_subdomain", Action: subdomainActionEnable, Args: map[string]string{"serviceHostname": svc.Name}},
		}}
	case intent == topology.PublicAccessSubdomain:
		return []CheckResult{{
			Name:     name,
			Status:   CheckFail,
			Detail:   "subdomain access not enabled — service is not reachable via HTTP",
			Recovery: &Recovery{Tool: "zerops_subdomain", Action: subdomainActionEnable, Args: map[string]string{"serviceHostname": svc.Name}},
		}}
	default:
		// Unreachable for the four valid PublicAccessIntent values combined
		// with the SubdomainState/domains-present cases above; kept as a
		// safe default so an unexpected combination degrades to skip rather
		// than a missing check crashing aggregateStatus's assumptions.
		return []CheckResult{{Name: name, Status: CheckSkip, Detail: fmt.Sprintf("public access state unresolved for intent %q", intent)}}
	}
}

// publicDomainChecks probes every distinct domain in routes (one
// checkNamePublicDomain result each): a DNS check status other than "OK"
// (PENDING/CHECKING/FAILED/IGNORED) fails without probing — DNS isn't
// pointing at Zerops yet, so an HTTP attempt would only add a confusing
// connect-timeout on top; otherwise the TLS/HTTP GET result IS the domain's
// reported state. Routes are de-duplicated by name (a domain can have
// multiple locations/paths; PA-4 wants one check per domain, not per route).
func publicDomainChecks(ctx context.Context, httpClient HTTPDoer, routes []PublicDomainRoute) []CheckResult {
	seen := make(map[string]bool, len(routes))
	checks := make([]CheckResult, 0, len(routes))
	for _, route := range routes {
		if seen[route.Name] {
			continue
		}
		seen[route.Name] = true
		if route.DNSCheckStatus != "OK" {
			checks = append(checks, CheckResult{
				Name:   checkNamePublicDomain,
				Status: CheckFail,
				Detail: fmt.Sprintf("%s: DNS not pointing at Zerops yet (dnsCheckStatus=%s)", route.Name, route.DNSCheckStatus),
			})
			continue
		}
		check := probeHTTP(ctx, httpClient, "https://"+route.Name+"/", checkNamePublicDomain)
		check.Detail = route.Name + ": " + check.Detail
		checks = append(checks, check)
	}
	return checks
}

// probeHTTP performs GET <url> and classifies the response under check
// `name` — pass on 2xx/3xx, fail on 4xx/5xx with the HTTP status surfaced in
// detail. Shared by checkHTTPRoot (http_public), checkHTTPInternal
// (http_internal), and publicDomainChecks (public_domain).
//
// History: this check previously passed on any non-5xx response (the
// "is the server alive?" semantic) because flagging API-only services
// as degraded over a `/` 404 produced noise across showcase runs. Eval
// review 20260518-subset revealed the opposite trap: agents read
// `http_root: pass, httpStatus: 404` as proof their endpoints work and
// signed off broken services. Phase 3 of fix-plan inverted the rule —
// the agent's "did the deploy succeed at delivering the user's app?"
// question is what verify needs to answer; reachability-only probing
// stays in `WaitHTTPReady` (used during L7 propagation polling) where
// the "is the server up at all" semantic is still right.
//
// For API-only services where `/` is legitimately not served, the agent
// reads the fail detail ("HTTP 404: ...") and either verifies a real
// endpoint or accepts the cosmetic failure with a one-line note to the
// user — both are honest about the state. Workflow-specific endpoint-
// shape checks (recipe's feature-sweep, bootstrap's /status curl) live
// in the workflow that knows the path.
func probeHTTP(ctx context.Context, httpClient HTTPDoer, url, name string) CheckResult {
	check, _ := probeHTTPWithin(ctx, httpClient, url, name, probeWait)
	return check
}

// probeWait is how long one probe waits for an answer.
const probeWait = 5 * time.Second

// probeHTTPWithin is probeHTTP with its own wait; timedOut reports a request
// that got no answer within it (probeTimedOut).
func probeHTTPWithin(ctx context.Context, httpClient HTTPDoer, url, name string, wait time.Duration) (check CheckResult, timedOut bool) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return CheckResult{Name: name, Status: CheckFail, Detail: fmt.Sprintf("request failed: %v", err)}, false
	}
	probed := req.URL.RequestURI()
	resp, err := httpClient.Do(req)
	if err != nil {
		return CheckResult{Name: name, Status: CheckFail, Detail: fmt.Sprintf("request failed: %v", err)}, probeTimedOut(err)
	}
	defer resp.Body.Close()
	// Read up to httpRootBodyReadCap bytes. Detail still truncates to 200
	// chars for compactness; the larger buffer exists so a future
	// caller can forward the full body without re-issuing the request.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, httpRootBodyReadCap))

	// 2xx / 3xx — root path serves a real response. Pass.
	if resp.StatusCode < 400 {
		// The check probes the one path it names (`/` or the service's health
		// path) ONLY. A pass does NOT prove a specific route the agent just
		// added works — without this caveat the agent generalized a / 200 into
		// "the new endpoint works" and reported an unprobed route as healthy
		// (Wave-3 develop-loop: "/version works" off a / 200, never fetched).
		// Nudge the agent to probe added routes itself.
		return CheckResult{
			Name:       name,
			Status:     CheckPass,
			HTTPStatus: resp.StatusCode,
			Detail:     "GET " + probed + " probed only — a specific route you added (e.g. a new endpoint) is NOT covered by this check; curl it to confirm before reporting it works",
		}, false
	}
	// 4xx — server reachable but root path not served (404), auth-gated
	// (401), or rejecting GET (405). Fail with the status + body excerpt
	// so the agent can decide whether to verify a real endpoint or
	// accept the failure as cosmetic and surface to the user.
	// 5xx — server reachable but broken; same shape.
	detail := fmt.Sprintf("HTTP %d", resp.StatusCode)
	if len(body) > 0 {
		detail += ": " + truncateBody(body, 200)
	}
	if resp.StatusCode < 500 {
		detail += " (server reachable but " + probed + " not serving a 2xx/3xx — verify a real endpoint or accept as cosmetic)"
	}
	return CheckResult{Name: name, Status: CheckFail, Detail: detail, HTTPStatus: resp.StatusCode}, false
}

// probeTimedOut reports a request that got no answer in time — the probe's
// own deadline or the client's timeout — as against one refused or reset.
func probeTimedOut(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var timeout interface{ Timeout() bool }
	return errors.As(err, &timeout) && timeout.Timeout()
}

// Dev-server first compile: a dev server (Next's, Vite's, Nuxt's) compiles a
// page on the first request for it, which outlasts probeWait on a large app —
// the storefront of a Medusa recipe answered its first GET / after well over
// five seconds (2026-10-02), and verify failed a dev half whose page was a
// compile away from serving. A patient probe asks again a request that got no
// answer, each wait twice the last, until devServerFirstCompile has passed;
// the compile goes on while nobody waits, and the next request is answered
// once it is done. Only a request with no answer is asked again: an answer
// of any status, or a refusal, is the server's word.
const devServerFirstCompile = 90 * time.Second

// httpProbe asks one URL. A patient one is for a runtime a dev server serves
// (PublicAccessInput.DevServer): first is its first wait, ceiling the most it
// waits in all; any other waits first once.
type httpProbe struct {
	doer           HTTPDoer
	patient        bool
	first, ceiling time.Duration
}

// newHTTPProbe is the probe verify uses for a service: patient when a dev
// server serves it.
func newHTTPProbe(doer HTTPDoer, devServer bool) httpProbe {
	return httpProbe{doer: doer, patient: devServer, first: probeWait, ceiling: devServerFirstCompile}
}

func (p httpProbe) probe(ctx context.Context, url, name string) CheckResult {
	wait := p.first
	if wait <= 0 {
		wait = probeWait
	}
	start := time.Now()
	for {
		check, timedOut := probeHTTPWithin(ctx, p.doer, url, name, wait)
		waited := time.Since(start)
		if !timedOut || !p.patient || ctx.Err() != nil || waited >= p.ceiling {
			if p.patient && timedOut {
				check.Detail += fmt.Sprintf(" — no answer within %s, the wait a dev server's first compile is given", waited.Round(time.Second))
			}
			if p.patient && check.Status == CheckPass && waited > p.first {
				check.Detail = fmt.Sprintf("answered after %s: the dev server compiled the page on its first request. ", waited.Round(100*time.Millisecond)) + check.Detail
			}
			return check
		}
		wait = min(2*wait, p.ceiling-waited)
	}
}

// truncateBody returns a string-truncated body with "..." if over max bytes.
func truncateBody(b []byte, limit int) string {
	if len(b) <= limit {
		return string(b)
	}
	return string(b[:limit]) + "..."
}

// ResolveSubdomainURL constructs the subdomain URL for a service's
// HTTP-serving port, identified by Port.Scheme (PreferredHTTPPort). Returns ""
// when subdomain access is disabled or no ports are exposed. A multi-port
// service (e.g. mailpit: SMTP 1025 + HTTP UI 8025) resolves to the http-scheme
// port, not Ports[0]. Scheme is populated at deploy time — verified live: a
// 2-port service reports scheme "http" on the httpSupport port and "tcp" on the
// other BEFORE subdomain enable — so no network probe is needed to pick it.
func ResolveSubdomainURL(ctx context.Context, client platform.Client, projectID string, svc *platform.ServiceStack) string {
	if !svc.SubdomainAccess {
		return ""
	}
	port, ok := PreferredHTTPPort(svc.Ports)
	if !ok {
		return ""
	}
	return SubdomainURLForPort(ctx, client, projectID, svc, port.Port)
}

// aggregateStatus computes overall status from checks.
func aggregateStatus(checks []CheckResult) string {
	hasFail := false
	serviceRunningFailed := false
	for _, c := range checks {
		if c.Status == CheckFail {
			hasFail = true
			if c.Name == checkNameServiceRunning {
				serviceRunningFailed = true
			}
		}
	}
	if serviceRunningFailed {
		return StatusUnhealthy
	}
	if hasFail {
		return StatusDegraded
	}
	return StatusHealthy
}

// AddCheck appends c to the result's checks and recomputes its status.
func (r *VerifyResult) AddCheck(c CheckResult) {
	r.Checks = append(r.Checks, c)
	r.Status = aggregateStatus(r.Checks)
}
