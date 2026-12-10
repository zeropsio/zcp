// Package devsup is zcp-devsup, the dev-server supervisor a dev service runs as
// its run.start (docs/spec-mate.md §2.8a.2): it holds the named dev servers the
// repo declares in .zcp/dev-servers.json, each as the leader of its own process
// group with its own log, and keeps the start/stop state in $HOME so it
// survives a container restart while a redeploy (a fresh $HOME) starts every
// declared server again. A server that exits on its own stays down and is
// reported as crashed with its exit; one that crashes within its start window
// is started once more first.
//
// The package imports the standard library and golang.org/x/sys only: zcp's
// dev-server tool reads its declaration and state types, and the binary runs
// inside every dev container.
package devsup

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Formats lists the declaration format versions this supervisor runs. A
// declaration in another version is not run; zcp reports the supervisor as
// older than the declaration.
var Formats = []int{1}

// CapabilityEnv names the `ctl env` verb (the lease-wide env overlay).
const CapabilityEnv = "env"

// CapabilityActivity names the preview activity `ctl status` reports beside
// the preview server's port: previewLastConnAt and previewOpenConns.
const CapabilityActivity = "activity"

// CapabilityHold names the preview port that answers whatever its server's
// status: the holding page while the preview server is not running, its held
// request on HoldPath, and `running` once the server's healthPath answered.
// A client that sees it leaves saying starting, stopped or restarting to the
// page.
const CapabilityHold = "hold"

// CapabilityLogsSince names `ctl logs --since <cursor>`: the lines a server's
// log gained after a cursor an earlier read answered (LogSince).
const CapabilityLogsSince = "logs-since"

// CapabilityStartPhase names a starting server's startPhase in `status`:
// whether a start is under way, its healthPath is still awaited, it stalled,
// or it answered once and refuses now.
const CapabilityStartPhase = "start-phase"

// CapabilityWait names the read-only `ctl wait` verb.
const CapabilityWait = "wait"

// CapabilityCopyState names the read-only preview state snapshot and wait.
const CapabilityCopyState = "copy-state"

// CapabilityCopyServers names the copy-state wait's --after-servers flag.
const CapabilityCopyServers = "copy-servers"

// CapabilityRun names runtime entries added with `ctl run`, including its
// --health-path flag. Older supervisors have a run verb but do not promise
// this complete contract, so zcp never sends it without the capability.
const CapabilityRun = "run"

// Capabilities lists the ctl verbs, flags and answer fields this supervisor
// has that an older one lacks, and the behaviours a client reads off it;
// `ctl version` reports them. An older ctl fails on a verb or flag it does
// not know, so zcp sends one only to a supervisor that lists it, and reads
// such a field only from one that lists it.
var Capabilities = []string{CapabilityEnv, CapabilityActivity, CapabilityHold, CapabilityLogsSince, CapabilityStartPhase, CapabilityWait, CapabilityCopyState, CapabilityCopyServers, CapabilityRun}

// DeclarationPath is where a repo declares its dev servers, relative to the
// repo root.
const DeclarationPath = ".zcp/dev-servers.json"

// PoolContainerCeiling is the platform's maximum number of containers in a
// pool, and the last stable slot reserved for a preview forward.
const PoolContainerCeiling = 10

// ReservedPreviewPort reports whether port belongs to a copy's forward in a
// pool that declares base.
func ReservedPreviewPort(base, port int) bool {
	return base > 0 && port > base && port <= base+PoolContainerCeiling
}

// Declaration is the repo's .zcp/dev-servers.json: the authored set of named
// dev servers. A supervisor only reads it; zcp may add a classic dev service's
// first entry or a pool's first Preview server. Once that pool has one, another
// undeclared lease server stays a runtime entry.
type Declaration struct {
	Version int `json:"version"`
	// PreviewPortBase, when set, has a supervisor whose container has a
	// ZEROPS_StableNumber forward PreviewPortBase+ZEROPS_StableNumber to the
	// preview server's port (PreviewServer): a dev pool's containers each get
	// a public port of their own. Absent: no forward.
	PreviewPortBase int `json:"previewPortBase,omitempty"`
	// SiblingEnv maps an environment variable a part's dev server reads to
	// the pool whose lease of the same branch it reaches. zcp reads it and
	// hands the servers that lease's container hostname through `ctl env`;
	// the supervisor validates it with the rest of the file and never puts it
	// into any environment itself.
	SiblingEnv map[string]string `json:"siblingEnv,omitempty"`
	// SiblingPreviewEnv maps an environment variable a part's dev server
	// reads to the pool whose lease of the same branch it reaches from a
	// browser: zcp hands the servers that lease's preview URL through `ctl
	// env`, as it hands SiblingEnv's container hostnames, which only
	// server-side code can resolve. It is a top-level key of its own, so a
	// supervisor that predates it ignores it; it follows SiblingEnv's rules
	// and never names a variable SiblingEnv names. The supervisor never puts
	// it into any environment itself.
	SiblingPreviewEnv map[string]string `json:"siblingPreviewEnv,omitempty"`
	// Prepare, when set, is the shell command a dev pool's lease runs in the
	// repo root after its checkout and before the supervisor starts or
	// reloads (docs/spec-mate.md §2.8a.1): what a branch's own lockfile needs
	// on top of the dependencies the pool's image baked into it. zcp runs it;
	// the supervisor never does.
	Prepare string   `json:"prepare,omitempty"`
	Servers []Server `json:"servers"`
}

// Server is one named dev server: the shell command, its working directory
// relative to the repo root, the port it listens on (0 when it has none), the
// HTTP path its health probe reads on that port (absent: /; the supervisor
// counts the server running once it answers there), the paths whose
// change restarts it, the dev service that runs it (variant B) and whether it
// starts before anyone asks (absent: it does). Preview marks the server the
// preview port reaches when several have a port (PreviewServer).
type Server struct {
	Name       string `json:"name"`
	Port       int    `json:"port,omitempty"`
	HealthPath string `json:"healthPath,omitempty"`
	Command    string `json:"command"`
	Cwd        string `json:"cwd,omitempty"`
	Watch      *Watch `json:"watch,omitempty"`
	Service    string `json:"service,omitempty"`
	Autostart  *bool  `json:"autostart,omitempty"`
	Preview    bool   `json:"preview,omitempty"`
}

// PreviewServer is the server the preview port reaches: the only one with a
// port, else the one marked preview. ok is false when there is none.
func PreviewServer(servers []Server) (Server, bool) {
	var withPort []Server
	for _, s := range servers {
		if s.Port != 0 {
			withPort = append(withPort, s)
		}
	}
	if len(withPort) == 1 {
		return withPort[0], true
	}
	for _, s := range withPort {
		if s.Preview {
			return s, true
		}
	}
	return Server{}, false
}

// FirstDesired is the desired state of a name the state file does not hold
// yet; from then on only ctl changes it.
func (s Server) FirstDesired() Desired {
	if s.Autostart != nil && !*s.Autostart {
		return DesiredStopped
	}
	return DesiredRunning
}

// Watch names the repo paths whose change restarts a server; .git,
// node_modules and the ignore patterns never do.
type Watch struct {
	Paths  []string `json:"paths"`
	Ignore []string `json:"ignore,omitempty"`
}

// SameRun reports whether two entries run the same thing; a change of
// command, cwd, port, health path or watch restarts the server.
func (s Server) SameRun(o Server) bool {
	if s.Command != o.Command || s.Cwd != o.Cwd || s.Port != o.Port || s.HealthPath != o.HealthPath || (s.Watch == nil) != (o.Watch == nil) {
		return false
	}
	return s.Watch == nil || (slices.Equal(s.Watch.Paths, o.Watch.Paths) && slices.Equal(s.Watch.Ignore, o.Watch.Ignore))
}

// SharesSupervisor is whether one supervisor runs both entries: the same
// service, or either naming none, which every supervisor runs (ForService).
func (s Server) SharesSupervisor(o Server) bool {
	return s.Service == "" || o.Service == "" || s.Service == o.Service
}

// ForService keeps the entries the supervisor of the dev service hostname
// runs: those without a service (variant A) and those naming it.
func (d Declaration) ForService(hostname string) []Server {
	out := make([]Server, 0, len(d.Servers))
	for _, s := range d.Servers {
		if s.Service == "" || s.Service == hostname {
			out = append(out, s)
		}
	}
	return out
}

// RunnableForService separates a container's declared servers from entries
// whose listener would take a pool copy's preview forward.
func (d Declaration) RunnableForService(hostname string, pool bool) (runnable, reserved []Server) {
	mine := d.ForService(hostname)
	if !pool {
		return mine, nil
	}
	for _, s := range mine {
		if ReservedPreviewPort(d.PreviewPortBase, s.Port) {
			reserved = append(reserved, s)
		} else {
			runnable = append(runnable, s)
		}
	}
	return runnable, reserved
}

// PreviewForPool selects a pool's preview server from runnable entries.
func (d Declaration) PreviewForPool(hostname string) (Server, bool) {
	servers, _ := d.RunnableForService(hostname, true)
	return PreviewServer(servers)
}

var serverName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)

// envName is an environment variable name a shell can export.
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// reservedEnv are names the container's own value must reach every server
// with: the overlay and siblingEnv never set them, nor any ZEROPS_ name.
var reservedEnv = []string{"hostname", "serviceId", "projectId", "PATH", "HOME"}

// envNameError says why name cannot be set for the servers, nil when it can.
func envNameError(name string) error {
	switch {
	case !envName.MatchString(name):
		return fmt.Errorf("%q is not an environment variable name (%s)", name, envName)
	case strings.HasPrefix(name, "ZEROPS_"), slices.Contains(reservedEnv, name):
		return fmt.Errorf("%q is reserved: the container's own value reaches every server (reserved: ZEROPS_*, %s)", name, strings.Join(reservedEnv, ", "))
	}
	return nil
}

// siblingPool is a pool's service hostname, as siblingEnv names it.
var siblingPool = regexp.MustCompile(`^[a-z0-9]{1,40}$`)

// checkSiblingVars checks the variables a sibling map (key: siblingEnv or
// siblingPreviewEnv) names: each a name the servers can be given, each naming
// a pool's hostname.
func checkSiblingVars(key string, vars map[string]string) error {
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		if err := envNameError(name); err != nil {
			return fmt.Errorf("%s %w", key, err)
		}
		if pool := vars[name]; !siblingPool.MatchString(pool) {
			return fmt.Errorf("%s %q: %q is not a pool hostname (%s)", key, name, pool, siblingPool)
		}
	}
	return nil
}

// ErrUnsupportedFormat marks a declaration whose version this supervisor does
// not run.
var ErrUnsupportedFormat = errors.New("unsupported declaration format")

// ParseDeclaration decodes and validates a declaration. Unknown keys are
// ignored within a format version; a version this supervisor does not run is
// an error wrapping ErrUnsupportedFormat.
func ParseDeclaration(b []byte) (Declaration, error) {
	// The version is read first: another format may change the rest.
	var v struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return Declaration{}, fmt.Errorf("parse %s: %w", DeclarationPath, err)
	}
	if v.Version <= 0 {
		return Declaration{}, fmt.Errorf("%s: version is missing", DeclarationPath)
	}
	if !slices.Contains(Formats, v.Version) {
		return Declaration{}, fmt.Errorf("%s: format %d is not one this supervisor runs (%v): %w", DeclarationPath, v.Version, Formats, ErrUnsupportedFormat)
	}
	var d Declaration
	if err := json.Unmarshal(b, &d); err != nil {
		return Declaration{}, fmt.Errorf("parse %s: %w", DeclarationPath, err)
	}
	if d.PreviewPortBase < 0 || d.PreviewPortBase > 65535 {
		return Declaration{}, fmt.Errorf("%s: previewPortBase %d is out of range", DeclarationPath, d.PreviewPortBase)
	}
	if err := checkSiblingVars("siblingEnv", d.SiblingEnv); err != nil {
		return Declaration{}, fmt.Errorf("%s: %w", DeclarationPath, err)
	}
	if err := checkSiblingVars("siblingPreviewEnv", d.SiblingPreviewEnv); err != nil {
		return Declaration{}, fmt.Errorf("%s: %w", DeclarationPath, err)
	}
	for _, name := range slices.Sorted(maps.Keys(d.SiblingPreviewEnv)) {
		if _, both := d.SiblingEnv[name]; both {
			return Declaration{}, fmt.Errorf("%s: %q is in both siblingEnv and siblingPreviewEnv: a variable gets one value, a container hostname or a preview URL", DeclarationPath, name)
		}
	}
	// Names, ports and the preview are one per supervisor: two entries clash
	// only when one supervisor runs both (SharesSupervisor), so two parts of
	// one repository may each run a "web" on 3000 in their own containers.
	for i, s := range d.Servers {
		s, err := normalizeServer(s)
		if err != nil {
			return Declaration{}, fmt.Errorf("%s: %w", DeclarationPath, err)
		}
		for _, other := range d.Servers[:i] {
			if !other.SharesSupervisor(s) {
				continue
			}
			switch {
			case other.Name == s.Name:
				return Declaration{}, fmt.Errorf("%s: %q is declared twice", DeclarationPath, s.Name)
			case s.Port != 0 && other.Port == s.Port:
				return Declaration{}, fmt.Errorf("%s: %q and %q both listen on port %d", DeclarationPath, other.Name, s.Name, s.Port)
			case s.Preview && other.Preview:
				return Declaration{}, fmt.Errorf("%s: %q and %q are both marked preview", DeclarationPath, other.Name, s.Name)
			}
		}
		d.Servers[i] = s
	}
	return d, nil
}

// LoadDeclaration reads root's declaration; a missing file is an empty
// declaration. Beyond ParseDeclaration it resolves symlinks: a cwd that
// resolves outside root makes the file invalid.
func LoadDeclaration(root string) (Declaration, error) {
	b, err := os.ReadFile(filepath.Join(root, DeclarationPath))
	if errors.Is(err, os.ErrNotExist) {
		return Declaration{Version: Formats[len(Formats)-1], Servers: []Server{}}, nil
	}
	if err != nil {
		return Declaration{}, fmt.Errorf("read %s: %w", DeclarationPath, err)
	}
	d, err := ParseDeclaration(b)
	if err != nil {
		return Declaration{}, err
	}
	for _, s := range d.Servers {
		if err := insideRoot(root, s.Cwd); err != nil {
			return Declaration{}, fmt.Errorf("%s: %q: %w", DeclarationPath, s.Name, err)
		}
	}
	return d, nil
}

// insideRoot checks that rel, with symlinks resolved, stays under root. A
// path that does not exist yet passes; starting the server reports it.
func insideRoot(root, rel string) error {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("repo root: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return nil //nolint:nilerr // a missing cwd fails visibly when the server starts
	}
	if r, err := filepath.Rel(realRoot, resolved); err != nil || r == ".." || strings.HasPrefix(r, "../") {
		return fmt.Errorf("cwd %s resolves outside the repo", rel)
	}
	return nil
}

// normalizeServer validates one entry and fills the default cwd.
func normalizeServer(s Server) (Server, error) {
	if !serverName.MatchString(s.Name) {
		return Server{}, fmt.Errorf("%q: name must match %s", s.Name, serverName)
	}
	if strings.TrimSpace(s.Command) == "" {
		return Server{}, fmt.Errorf("%q: command is empty", s.Name)
	}
	if s.Port < 0 || s.Port > 65535 {
		return Server{}, fmt.Errorf("%q: port %d is out of range", s.Name, s.Port)
	}
	if s.Preview && s.Port == 0 {
		return Server{}, fmt.Errorf("%q: preview needs a port", s.Name)
	}
	if s.HealthPath != "" && !strings.HasPrefix(s.HealthPath, "/") {
		return Server{}, fmt.Errorf("%q: healthPath %q must start with /", s.Name, s.HealthPath)
	}
	cwd, err := cleanRel(s.Cwd)
	if err != nil {
		return Server{}, fmt.Errorf("%q: cwd: %w", s.Name, err)
	}
	s.Cwd = cwd
	if s.Watch != nil {
		w := Watch{Ignore: s.Watch.Ignore}
		if len(s.Watch.Paths) == 0 {
			return Server{}, fmt.Errorf("%q: watch has no paths", s.Name)
		}
		for _, p := range s.Watch.Paths {
			c, err := cleanRel(p)
			if err != nil {
				return Server{}, fmt.Errorf("%q: watch path %q: %w", s.Name, p, err)
			}
			w.Paths = append(w.Paths, c)
		}
		for _, p := range s.Watch.Ignore {
			if _, err := path.Match(p, ""); err != nil {
				return Server{}, fmt.Errorf("%q: watch ignore %q: %w", s.Name, p, err)
			}
		}
		s.Watch = &w
	}
	return s, nil
}

// cleanRel keeps a repo-relative path inside the repo.
func cleanRel(p string) (string, error) {
	if p == "" {
		return ".", nil
	}
	if strings.HasPrefix(p, "/") {
		return "", errors.New("must be relative to the repo root")
	}
	c := path.Clean(p)
	if c == ".." || strings.HasPrefix(c, "../") {
		return "", errors.New("must stay inside the repo")
	}
	return c, nil
}

// ignored reports whether a change at rel (repo-relative, slash-separated)
// must not restart a server watching with w: anything under .git or
// node_modules, or at or under a path an ignore entry matches. An entry is
// matched segment by segment with path.Match, and a `**` segment matches any
// number of directories.
func (w *Watch) ignored(rel string) bool {
	segs := strings.Split(rel, "/")
	for _, seg := range segs {
		if seg == ".git" || seg == "node_modules" {
			return true
		}
	}
	for _, ig := range w.Ignore {
		if matchesLeading(strings.Split(path.Clean(ig), "/"), segs) {
			return true
		}
	}
	return false
}

// matchesLeading reports whether the pattern segments match the leading
// segments of a path: the path is what the pattern names or lies under it.
func matchesLeading(pat, segs []string) bool {
	for ; len(pat) > 0; pat, segs = pat[1:], segs[1:] {
		if pat[0] == "**" {
			for i := range len(segs) + 1 {
				if matchesLeading(pat[1:], segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		if ok, _ := path.Match(pat[0], segs[0]); !ok {
			return false
		}
	}
	return true
}

// covers reports whether rel lies under one of the watched paths.
func (w *Watch) covers(rel string) bool {
	for _, p := range w.Paths {
		if p == "." || rel == p || strings.HasPrefix(rel, p+"/") {
			return true
		}
	}
	return false
}
