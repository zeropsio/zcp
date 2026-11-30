// Package runtime detects whether ZCP is running inside a Zerops container.
// The Info struct is resolved once at startup and passed down as a value parameter.
package runtime

import (
	"net/url"
	"os"
	"strings"

	"github.com/google/uuid"
)

// Info holds runtime environment detection results.
type Info struct {
	InContainer bool   // true when running in a Zerops container
	ServiceName string // hostname from container env (empty when not in container)
	ServiceID   string // Zerops service ID (only in container)
	ProjectID   string // Zerops project ID (only in container)

	// ZCPVersion is the version of this zcp, set by the entry point.
	ZCPVersion string

	// StateDir is where zcp keeps the project's records in a container:
	// ContainerStateDir, whatever directory the agent started zcp in, so
	// every zcp of the container reads one set of records
	// (docs/spec-mate.md §6.3). "" outside a container, where the records
	// belong to the directory the session opens in.
	StateDir string

	// SubdomainOrigin is the origin of this container's own zerops.app
	// subdomain — scheme and host of the Zerops-injected zeropsSubdomain
	// (https://zcp-1df2-8080.prg1.zerops.app) — where Mate's container
	// client is served under /mate/. "" outside a container, or when the
	// service has no subdomain URL.
	SubdomainOrigin string

	// Authoring is the single source of truth for the ZCP_AUTHORING gate:
	// when true, the maintainer-only authoring domain (recipe v3 engine +
	// its tools) registers its MCP surface AND the emitted agent context
	// (AGENTS.md/CLAUDE.md) carries recipe-authoring guidance. Read once
	// here so the tool-registration gate (internal/server) and the agent
	// context renderer (internal/content) cannot drift. Independent of
	// InContainer — recipe authoring is also done on a local dev machine.
	// Spec: docs/spec-authoring-boundary.md.
	Authoring bool

	// MateEnabled is the single source of truth for the ZCP_MATE_ENABLED gate:
	// when false, NOTHING mate-shaped happens — no bundle is downloaded or
	// installed, no zerops@mate unit is registered, nginx publishes no /mate/
	// location and leaves port 3773 reachable through code-server's own
	// proxy, and the container's readiness marker is not written. `zcp init`
	// converges the OTHER direction too: a container whose flag was turned
	// off stops and removes the unit it finds. Read once here so the init
	// step (internal/init) and the nginx renderer cannot drift.
	// Spec: docs/spec-mate.md §2.
	MateEnabled bool

	// TakenTask is the Board task the Mate supplied to this provider session's zcp.
	TakenTask string

	// Chief is org mode: this project is the Chief's — the person's Mate for
	// the whole organization, which reads the organization instead of acting on
	// this project. HQ's mark decides it (the Mate's state names this
	// project), so Detect never sets it: `zcp serve` sets it after reading
	// the mark. It selects the org tool set in place of the single-project
	// surface and renders the Chief's AGENTS.md section. Spec:
	// docs/spec-mate.md §2.11.
	Chief bool

	// OrgID is the Zerops organisation (clientId) that owns this project:
	// the first segment of every repository address in HQ. The container's
	// environment does not carry it, so `zcp serve` sets it from the API key
	// (auth.Info.ClientID) and Detect never does. "" where none is known; the
	// addresses built from it then report hq.ErrNoOrganisation.
	OrgID string

	// ProjectName is this project's name as the platform holds it — a
	// Mate's is "<application> - <Mate>". The container's environment does
	// not carry it, so `zcp serve` sets it from the API key
	// (auth.Info.ProjectName) before rendering the agent context, and Detect
	// never does. "" where none is known; AGENTS.md then names no Mate.
	ProjectName string

	// HQ, when set, is this container's identity toward HQ in place of the
	// one read from its live env store at each use: a test's container,
	// linked to a fake HQ of its own, so such tests run side by side. Detect
	// never sets it, and `zcp serve` reads the launch environment (spec-mate
	// §3.3).
	HQ *HQLink
}

// HQLink is the identity a test's container presents to HQ (Info.HQ): HQ's
// origin, the project and its key, and the file the Mate's server keeps the
// link's last `state` frame's changes in. A pointer on
// Info, so a test relinking its container mid-way reaches every copy of the
// Info it handed out.
type HQLink struct {
	Origin, ProjectID, Key string
	StatePath              string
}

// ContainerStateDir is the one state directory of a zcp container: .zcp/state
// of the /var/www workspace every agent of the container works from.
const ContainerStateDir = "/var/www/.zcp/state"

// TakenTaskEnv names the Mate's optional launch input for open-change.
const TakenTaskEnv = "ZCP_TAKEN_TASK_ID"

// Detect reads Zerops container env vars and returns runtime info.
// The serviceId env var is injected by Zerops into every container — its
// presence is the definitive signal for container detection. The
// ZCP_AUTHORING and ZCP_MATE_ENABLED gates are read regardless of container
// detection (authoring runs in both envs; mate is acted on only in a container,
// but one read here keeps the value with a single home).
func Detect() Info { return DetectFrom(os.Getenv) }

// DetectFrom is Detect over the environment getenv reads: a process whose own
// environment is not the container's — a unit's — hands it the container's.
func DetectFrom(getenv func(string) string) Info {
	authoring := getenv("ZCP_AUTHORING") == "1"
	mateEnabled := EnvEnabled(getenv("ZCP_MATE_ENABLED"))
	serviceID := getenv("serviceId")
	if serviceID == "" {
		return Info{Authoring: authoring, MateEnabled: mateEnabled}
	}
	info := Info{
		InContainer:     true,
		ServiceName:     getenv("hostname"),
		ServiceID:       serviceID,
		ProjectID:       getenv("projectId"),
		StateDir:        ContainerStateDir,
		SubdomainOrigin: urlOrigin(getenv("zeropsSubdomain")),
		Authoring:       authoring,
		MateEnabled:     mateEnabled,
	}
	if mateEnabled {
		if task, err := uuid.Parse(strings.TrimSpace(getenv(TakenTaskEnv))); err == nil {
			info.TakenTask = task.String()
		}
	}
	return info
}

// urlOrigin is raw's scheme://host[:port] when raw is an http(s) URL with a
// host, else "".
func urlOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// HomeDir returns the container service user's home directory: $HOME, or
// /home/zerops when HOME is unset or "/" — both common in Zerops
// initCommands, which run before anything sets a login shell's environment.
// Every path ZCP writes under the service user's home resolves through here,
// so a test that redirects HOME never touches the real one.
func HomeDir() string {
	home := os.Getenv("HOME")
	if home == "" || home == "/" {
		return "/home/zerops"
	}
	return home
}

// EnvEnabled reads an operator-typed on/off service env: "1" or "true",
// case-insensitive, surrounding space tolerated. Deliberately more forgiving
// than the ZCP_AUTHORING gate's exact "1" — ZCP_AUTHORING is set by a
// maintainer's shell profile, while ZCP_MATE_ENABLED is typed into a service's
// env in the Zerops GUI, where "true" is the form a person reaches for first
// and a silently ignored value is indistinguishable from a broken feature.
// Exported because a value does not always arrive through os.Getenv: a
// systemd unit inherits almost nothing, so the mate supervisor reads
// ZCP_MATE_ENABLED out of the container's live env store and parses it here,
// rather than growing a second, drifting notion of what "on" means.
func EnvEnabled(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true":
		return true
	default:
		return false
	}
}
