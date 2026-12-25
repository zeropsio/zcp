package topology

import "time"

// PublicAccessIntent is the user's persisted intent for whether a runtime is
// publicly reachable — orthogonal to the live observed state (docs/spec-
// workflows.md §8 O3/E9). "" is NOT a valid PublicAccessIntent value; callers
// default an empty/absent value to PublicAccessAuto at the I/O boundary
// (plan JSON, ServiceMeta accessor) rather than treating empty as a fifth
// state.
type PublicAccessIntent string

const (
	// PublicAccessAuto is the default: zcp auto-enables the subdomain once
	// (PA-1) the first time a listener exists, then never touches it again.
	PublicAccessAuto PublicAccessIntent = "auto"
	// PublicAccessSubdomain records the user's choice of a Zerops subdomain.
	PublicAccessSubdomain PublicAccessIntent = "subdomain"
	// PublicAccessDomain is what is shown of a service a custom domain routes to
	// (PA-3). It is read live and never recorded.
	PublicAccessDomain PublicAccessIntent = "domain"
	// PublicAccessNone means the runtime is internal-only by intent — planned
	// so, or a person switched the subdomain off, here or in Zerops (PA-2). It
	// ends when a person switches the subdomain on.
	PublicAccessNone PublicAccessIntent = "none"
)

// IsValid reports whether i is one of the four defined PublicAccessIntent
// values. "" is deliberately excluded — see the type doc-comment.
func (i PublicAccessIntent) IsValid() bool {
	switch i {
	case PublicAccessAuto, PublicAccessSubdomain, PublicAccessDomain, PublicAccessNone:
		return true
	default:
		return false
	}
}

// ParsePublicAccessIntent parses a string into a PublicAccessIntent, ok=false
// for "" or any value IsValid rejects. I/O-boundary callers that want the
// empty-string-means-auto default do that themselves; this parser stays a
// strict round-trip of the four defined values.
func ParsePublicAccessIntent(s string) (PublicAccessIntent, bool) {
	i := PublicAccessIntent(s)
	if !i.IsValid() {
		return "", false
	}
	return i, true
}

// SubdomainState is the live-observed state of a service's Zerops subdomain
// (`GetService.SubdomainAccess`, REST-authoritative, plus an in-flight
// enable process) — never persisted, always read fresh (§8 O3).
type SubdomainState string

const (
	SubdomainOn       SubdomainState = "on"
	SubdomainOff      SubdomainState = "off"
	SubdomainEnabling SubdomainState = "enabling"
)

// PublicAccessObserved is the live state O3 reads per call — never stored.
// Domains and Listener are read from other platform surfaces (the project
// routing list, topology.IsDeferredStart); Subdomain from the service DTO.
type PublicAccessObserved struct {
	Subdomain SubdomainState
	Domains   []string // custom domains routed to this service
	Listener  bool     // an HTTP listener exists now (false for a deferred-start dev runtime before the dev server runs)
	// Portless is true when the version the runtime runs declares no HTTP port.
	// Zerops itself switches the subdomain off when such a version goes live.
	Portless bool
	// Asked is what the newest request to switch the subdomain asked for: on, off,
	// or "" when the request is unknown.
	Asked SubdomainState
	// FormerAsked is Asked of the services that had this one's name before it.
	FormerAsked SubdomainState
	// Created is when Zerops created the service, RFC 3339.
	Created string
}

// PublicAccessRecord is what ServiceMeta persists per hostname (E9): the
// user's intent plus the one-time auto-enable stamp. Everything else about
// public access is read live (O3).
type PublicAccessRecord struct {
	Intent PublicAccessIntent `json:"intent"`
	// SubdomainEnabledByZcpAt is the mark that the subdomain was on, the RFC 3339
	// time zcp switched it on or first saw it on. While it is set, zcp never
	// switches it on again (PA-2). It is of the service that ran then: one older
	// than the service says nothing of it (Marks).
	SubdomainEnabledByZcpAt string `json:"subdomainEnabledByZcpAt,omitempty"`
}

// Marks reports whether the record's mark is of the service created then, and
// not of one that had its name before. A creation time not known is this one's.
func (r PublicAccessRecord) Marks(created string) bool {
	if r.SubdomainEnabledByZcpAt == "" {
		return false
	}
	marked, err := time.Parse(time.RFC3339, r.SubdomainEnabledByZcpAt)
	if err != nil {
		return true
	}
	born, err := time.Parse(time.RFC3339, created)
	return err != nil || !marked.Before(born.Truncate(time.Second))
}

// Shown is the intent a surface shows: a routed custom domain goes before what
// is recorded (PA-3).
func (r PublicAccessRecord) Shown(domains []string) PublicAccessIntent {
	if len(domains) > 0 {
		return PublicAccessDomain
	}
	return r.Intent
}

// ReconcilePublicAccess applies the table of docs/spec-workflows.md §8 O3 to a
// stored record given a fresh live observation. Pure — no I/O, no clock reads.
// Returns the reconciled record and whether it differs from rec. The same
// observation leaves the reconciled record unchanged. A custom domain changes
// nothing: a close is recorded with one too.
func ReconcilePublicAccess(rec PublicAccessRecord, obs PublicAccessObserved) (PublicAccessRecord, bool) {
	out := rec
	open := rec.Intent == PublicAccessAuto || rec.Intent == PublicAccessSubdomain
	running := obs.Subdomain == SubdomainOn || obs.Subdomain == SubdomainEnabling
	marked := rec.Marks(obs.Created)
	wished := rec.Intent == PublicAccessSubdomain && rec.SubdomainEnabledByZcpAt == ""
	switch {
	case rec.Intent == PublicAccessNone && running && obs.Asked != SubdomainOff:
		out.Intent = PublicAccessSubdomain // a person opened it
	case !open || obs.Subdomain != SubdomainOff:
	case obs.Asked == SubdomainOff:
		out.Intent = PublicAccessNone // a person closed it
	case !marked && !wished && obs.Asked == "" && obs.FormerAsked == SubdomainOff:
		out.Intent = PublicAccessNone // a person closed the service that had the name
	case marked && obs.Asked != SubdomainOn && !obs.Portless:
		out.Intent = PublicAccessNone // it was on, and nothing but a person switches it off
	default: // new, or Zerops switched it off with the port
		out.SubdomainEnabledByZcpAt = ""
	}
	return out, out != rec
}

// ShouldAutoEnableSubdomain is PA-1's meta half — whether zcp should perform
// its one-time auto-enable. The mode allow-list (which runtime classes are
// eligible at all) stays the caller's job; this only evaluates the
// record/observation state.
func ShouldAutoEnableSubdomain(rec PublicAccessRecord, obs PublicAccessObserved) bool {
	return (rec.Intent == PublicAccessAuto || rec.Intent == PublicAccessSubdomain) &&
		rec.SubdomainEnabledByZcpAt == "" &&
		len(obs.Domains) == 0 &&
		obs.Subdomain == SubdomainOff &&
		obs.Listener
}

// DeriveAdoptedIntent is PA-6's adopt rule: derive the persisted intent from
// observed state alone (an adopted service has no prior recorded intent): an
// observed-on subdomain becomes subdomain, else auto.
func DeriveAdoptedIntent(obs PublicAccessObserved) PublicAccessIntent {
	if obs.Subdomain == SubdomainOn {
		return PublicAccessSubdomain
	}
	return PublicAccessAuto
}
