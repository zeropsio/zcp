package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// Subdomain* status values surface the short-circuit path the tool took.
// Callers use these to skip post-enable work (HTTP readiness probes) when
// no platform call actually happened.
const (
	SubdomainStatusAlreadyEnabled  = "already_enabled"
	SubdomainStatusAlreadyDisabled = "already_disabled"
	subdomainActionEnable          = "enable"
	subdomainActionDisable         = "disable"
)

// apiCodeNoSubdomainPorts is the platform's "service does not yet have
// HTTP-supporting ports" rejection code returned by EnableSubdomainAccess
// when the L7 port-registration is still propagating after a deploy.
// Run-15 R-14-1 closure: ops.Subdomain absorbs this race with a bounded
// backoff retry so callers don't have to.
const apiCodeNoSubdomainPorts = "noSubdomainPorts"

// enableRetryConfig governs the backoff sequence used when
// EnableSubdomainAccess returns noSubdomainPorts. Tests override via
// OverrideEnableRetryConfigForTest to keep latency negligible.
var (
	enableRetryMu       sync.RWMutex
	enableRetryBackoffs = []time.Duration{
		250 * time.Millisecond,
		500 * time.Millisecond,
		1 * time.Second,
	}
)

// OverrideEnableRetryConfigForTest swaps the retry backoff sequence used
// by Subdomain's EnableSubdomainAccess retry loop. Returns a restorer the
// caller defers. Test-only.
func OverrideEnableRetryConfigForTest(backoffs []time.Duration) func() {
	enableRetryMu.Lock()
	prev := enableRetryBackoffs
	enableRetryBackoffs = backoffs
	enableRetryMu.Unlock()
	return func() {
		enableRetryMu.Lock()
		enableRetryBackoffs = prev
		enableRetryMu.Unlock()
	}
}

func enableRetrySnapshot() []time.Duration {
	enableRetryMu.RLock()
	defer enableRetryMu.RUnlock()
	out := make([]time.Duration, len(enableRetryBackoffs))
	copy(out, enableRetryBackoffs)
	return out
}

// enableSubdomainAccessWithRetry calls EnableSubdomainAccess and retries
// on the platform's noSubdomainPorts rejection up to len(backoffs) times.
// Other errors short-circuit. Run-15 R-14-1 — absorbs the L7 port-
// registration propagation race at the right layer (callers stay simple).
func enableSubdomainAccessWithRetry(ctx context.Context, client platform.Client, serviceID string) (*platform.Process, error) {
	backoffs := enableRetrySnapshot()
	proc, err := client.EnableSubdomainAccess(ctx, serviceID)
	if err == nil || !isNoSubdomainPortsErr(err) {
		return proc, err
	}
	for _, d := range backoffs {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(d):
		}
		proc, err = client.EnableSubdomainAccess(ctx, serviceID)
		if err == nil || !isNoSubdomainPortsErr(err) {
			return proc, err
		}
	}
	return proc, err
}

// isNoSubdomainPortsErr reports whether err is the platform's
// "service does not yet have HTTP-supporting ports" rejection.
func isNoSubdomainPortsErr(err error) bool {
	var pe *platform.PlatformError
	if !errors.As(err, &pe) {
		return false
	}
	return pe.APICode == apiCodeNoSubdomainPorts
}

// SubdomainResult represents the result of a subdomain enable/disable operation.
//
// Warnings collects non-fatal anomalies the caller should surface without
// treating the whole call as failed — e.g. a process that finished in a
// degenerate state (FAILED + URLs-present belt-and-suspenders normalization),
// a poll timeout whose outcome is unknown, or an HTTP readiness probe that
// timed out. Callers that ignore Warnings are unaffected; callers that want
// diagnostic provenance see what the platform actually did.
type SubdomainResult struct {
	Process       *platform.Process `json:"process,omitempty"`
	Hostname      string            `json:"serviceHostname"`
	ServiceID     string            `json:"serviceId"`
	Action        string            `json:"action"`
	Status        string            `json:"status,omitempty"`
	SubdomainUrls []string          `json:"subdomainUrls,omitempty"`
	NextActions   string            `json:"nextActions,omitempty"`
	Warnings      []string          `json:"warnings,omitempty"`
	// AppEnvironments is where else the switch reaches, and where it does not.
	AppEnvironments string `json:"appEnvironments,omitempty"`
}

// Subdomain enables or disables the zerops.app subdomain for a service.
//
// Enable is idempotent via check-before-enable: GetService (REST,
// authoritative) reports current SubdomainAccess, and we short-circuit when
// the subdomain is already active. The previous version called
// EnableSubdomainAccess blindly; the platform accepts the call and creates a
// garbage FAILED process with error.code=noSubdomainPorts for every such
// redundant invocation — the process pollutes the event log and triggers
// GUI error notifications even though ZCP reported success. Empirical
// evidence: plans/archive/subdomain-robustness.md §1.1.
//
// TOCTOU race (subdomain flips to enabled between our GetService and our
// EnableSubdomainAccess) is handled by the tool-layer FAILED-normalization
// workaround at internal/tools/subdomain.go — when the platform returns a
// FAILED process but URLs resolve, the tool normalizes to already_enabled
// and preserves FailReason in Warnings. No dedicated error-code branch in
// the ops layer: the platform simply does not emit SUBDOMAIN_ALREADY_ENABLED
// as an error code for enable anymore.
func Subdomain(
	ctx context.Context,
	client platform.Client,
	projectID string,
	hostname string,
	action string,
) (*SubdomainResult, error) {
	if action != subdomainActionEnable && action != subdomainActionDisable {
		return nil, platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"action must be 'enable' or 'disable'",
			"Use action='enable' or action='disable'",
		)
	}

	services, err := client.ListServicesDirect(ctx, projectID)
	if err != nil {
		return nil, err
	}

	svc, err := FindService(services, hostname)
	if err != nil {
		return nil, err
	}

	// The service itself, read by its id.
	detail, err := client.GetService(ctx, svc.ID)
	if err != nil {
		return nil, err
	}

	result := &SubdomainResult{
		Hostname:  hostname,
		ServiceID: svc.ID,
		Action:    action,
	}

	if action == subdomainActionEnable {
		if detail.SubdomainAccess {
			// Already enabled on the platform side — do NOT call
			// EnableSubdomainAccess. This prevents the garbage-FAILED-process
			// generation documented above.
			result.Status = SubdomainStatusAlreadyEnabled
			attachSubdomainUrlsToResult(ctx, client, result, projectID, svc.ID)
			return result, nil
		}
		proc, err := enableSubdomainAccessWithRetry(ctx, client, svc.ID)
		if err != nil {
			// No special-case for SUBDOMAIN_ALREADY_ENABLED: the platform
			// doesn't emit that code — empirically (plan §1.2) a redundant
			// enable call surfaces as an HTTP 200 with a FAILED Process, not
			// as an error. The check-before-enable gate above catches the
			// normal idempotent case; the FAILED Process belt-and-suspenders
			// at the tool layer covers the TOCTOU race window. Run-15
			// R-14-1: noSubdomainPorts (L7 port-registration propagation
			// race) is absorbed by the retry loop above.
			return nil, err
		}
		result.Process = proc
		attachSubdomainUrlsToResult(ctx, client, result, projectID, svc.ID)
	} else {
		if !detail.SubdomainAccess {
			// A switch-on that still runs would open the subdomain after this answer.
			switches, err := readSubdomainSwitches(ctx, client, projectID, svc.ID, "")
			if err != nil {
				return nil, fmt.Errorf("read whether %s is being switched on: %w", hostname, err)
			}
			if switches.enabling != "" {
				if _, err := FollowProcess(ctx, client, switches.enabling, nil); err != nil {
					return nil, platform.NewPlatformError(platform.ErrAPITimeout,
						fmt.Sprintf("the subdomain of %s is not switched off: its switch-on %s was not seen to end: %v", hostname, switches.enabling, err),
						"disable it again once that process ended")
				}
				if detail, err = client.GetService(ctx, svc.ID); err != nil {
					return nil, err
				}
			}
		}
		if !detail.SubdomainAccess {
			// Symmetric to enable: skip the platform API call when the
			// subdomain is already disabled. Platform behavior on redundant
			// disable is not empirically characterized but the same garbage
			// FAILED process pattern is plausible; short-circuiting is safe
			// defense in depth either way.
			result.Status = SubdomainStatusAlreadyDisabled
			return result, nil
		}
		proc, err := client.DisableSubdomainAccess(ctx, svc.ID)
		if err != nil {
			return nil, err
		}
		result.Process = proc
	}

	return result, nil
}

// attachSubdomainUrlsToResult fetches project and service detail to compute subdomain URLs.
// Falls back to the zeropsSubdomain env var when SubdomainHost is a bare prefix (no domain suffix).
func attachSubdomainUrlsToResult(ctx context.Context, client platform.Client, result *SubdomainResult, projectID, serviceID string) {
	proj, err := client.GetProject(ctx, projectID)
	if err != nil || proj.SubdomainHost == "" {
		return
	}
	detail, err := client.GetService(ctx, serviceID)
	if err != nil || len(detail.Ports) == 0 {
		return
	}

	// Only the L7-routed (HTTP-support) ports get subdomain URLs. A
	// multi-port service (e.g. mailpit: SMTP 1025 + HTTP UI 8025) must not
	// list the SMTP port as a "subdomain URL" the router won't serve. Fall
	// back to ALL ports when none is flagged http-support (single-port
	// services in the flag's propagation window keep their URL).
	httpPorts := subdomainHTTPPorts(detail.Ports)

	// Try building URLs from SubdomainHost directly.
	urls := make([]string, 0, len(httpPorts))
	for _, p := range httpPorts {
		u := BuildSubdomainURL(result.Hostname, proj.SubdomainHost, p.Port)
		urls = append(urls, u)
	}

	// If all URLs are empty, SubdomainHost was a bare prefix — fall back to env var.
	if AllEmpty(urls) {
		envs, envErr := client.GetServiceEnv(ctx, serviceID)
		if envErr != nil {
			return
		}
		for _, env := range envs {
			if env.Key != envKeyZeropsSubdomain {
				continue
			}
			urls = urls[:0]
			for _, p := range httpPorts {
				u := projectSubdomainURL(detail.Name, proj.SubdomainHost, p.Port, env.Content)
				if u != "" {
					urls = append(urls, u)
				}
			}
			break
		}
		if AllEmpty(urls) {
			return
		}
	}

	result.SubdomainUrls = urls
}

// subdomainHTTPPorts returns the ports flagged HTTPSupport (L7-routed). When
// none is flagged it returns all ports unchanged, so a single-port service
// still gets a URL during the HTTPSupport propagation window.
func subdomainHTTPPorts(ports []platform.Port) []platform.Port {
	http := make([]platform.Port, 0, len(ports))
	for _, p := range ports {
		if p.HTTPSupport {
			http = append(http, p)
		}
	}
	if len(http) == 0 {
		return ports
	}
	return http
}

// ParseSubdomainDomain extracts the domain suffix from the first valid
// zerops subdomain URL, including when zeropsSubdomain lists multiple URLs.
// E.g. "https://app-a001-3000.prg1.zerops.app" → "prg1.zerops.app".
func ParseSubdomainDomain(content string) string {
	for _, u := range parseSubdomainURLs(content) {
		_, domain, found := strings.Cut(u.Hostname(), ".")
		if found && domain != "" {
			return domain
		}
	}
	return ""
}

// SubdomainDomainFromAPIHost derives the zerops.app subdomain domain from the
// API host, WITHOUT reading any service env (the P-LP-5-respecting path for the
// production project, where ZCP must never read env values). The deploy path for
// dev/stage gets this domain from the service's zeropsSubdomain env
// (ParseSubdomainDomain); for prod that's forbidden, but the region is already
// encoded in the API host:
//
//	"api.app-prg1.zerops.io" → "prg1.zerops.app"
//
// Returns "" when the host doesn't match the canonical pattern (caller omits the
// URL rather than emitting a wrong one).
func SubdomainDomainFromAPIHost(apiHost string) string {
	host := apiHost
	if idx := strings.Index(host, "://"); idx >= 0 {
		host = host[idx+3:]
	}
	if idx := strings.IndexByte(host, '/'); idx >= 0 {
		host = host[:idx]
	}
	const prefix, suffix = "api.app-", ".zerops.io"
	if !strings.HasPrefix(host, prefix) || !strings.HasSuffix(host, suffix) {
		return ""
	}
	region := strings.TrimSuffix(strings.TrimPrefix(host, prefix), suffix)
	if region == "" {
		return ""
	}
	return region + ".zerops.app"
}

// AllEmpty returns true if all strings in the slice are empty.
func AllEmpty(ss []string) bool {
	for _, s := range ss {
		if s != "" {
			return false
		}
	}
	return true
}
