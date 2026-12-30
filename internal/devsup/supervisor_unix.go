//go:build linux || darwin

package devsup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Config is how one supervisor runs.
type Config struct {
	// Root is the repo root: the declaration is Root/.zcp/dev-servers.json
	// and a server's cwd is relative to it.
	Root string
	// StateDir holds state.json, the control socket and the logs; it is
	// $HOME/.zcp/devsup, so it survives a container restart and a redeploy
	// starts from nothing.
	StateDir string
	// Service is this dev service's hostname: an entry naming another
	// service is not run here (variant B).
	Service string
	// Env is the environment every server starts with (the service's).
	Env []string
	// LiveEnv reads the service's variables as they are now (the live env
	// store), whose values replace Env's at each start, so a variable set
	// after the supervisor started reaches the next start; nil reads none.
	LiveEnv func() map[string]string
	// Grace is how long a stopped group gets between SIGTERM and SIGKILL.
	Grace time.Duration
	// PortWait bounds the wait for a server's port to be free before it starts.
	PortWait time.Duration
	// StartWindow is how long after a start the server is still starting: a
	// crash within it, or before a server with a port first listens, is
	// started once more, and a watched change within it may be the server's
	// own (watchLoopLimit).
	StartWindow time.Duration
	// Stagger is the gap between servers started together, so they do not
	// all fork their toolchains at once.
	Stagger time.Duration
	// LimitBackoff is the wait before the first start after a server met the
	// service's task limit; it doubles with each such start, up to
	// maxLimitBackoff.
	LimitBackoff time.Duration
	// Tasks reads the task budget the servers share; nil is the supervisor's
	// own cgroup.
	Tasks func() (Tasks, bool)
	// PreviousRun reads systemd's result for the previous run of the
	// supervisor's unit; nil reads the journal.
	PreviousRun func() (string, bool)
	// OOMKills reads how many processes of the supervisor's cgroup an
	// out-of-memory killer has killed; nil reads the cgroup's memory.events.
	OOMKills func() (int64, bool)
	// Version is the release reported in the state.
	Version string
	// Log receives the supervisor's own lines (the service's runtime log).
	Log io.Writer
}

// Defaults for Config (docs/spec-mate.md §2.8a.2).
const (
	DefaultGrace        = 10 * time.Second
	DefaultPortWait     = 10 * time.Second
	DefaultStartWindow  = 10 * time.Second
	DefaultStagger      = time.Second
	DefaultLimitBackoff = 2 * time.Second
)

// maxLimitStarts bounds the starts after a server met the task limit, in a
// row; maxLimitBackoff caps the wait before one.
const (
	maxLimitStarts  = 6
	maxLimitBackoff = time.Minute
)

// watchLoopLimit is how many starts in a row may each be restarted by a
// watched change made within its start window; past it, such a change is the
// server's own output and restarts nothing.
const watchLoopLimit = 10

// logRotateSize is the size above which a server's log moves to .log.1 when
// the server starts.
const logRotateSize = 10 << 20

// answerProbeWait bounds one probe's wait for the server's first reaction to
// its GET: a dev server compiling its first page holds the request, and one
// that holds it past this is asked again.
const answerProbeWait = 30 * time.Second

type server struct {
	name   string
	spec   Server
	source Source
	// entry is a declared server's entry as last read, empty until then; own
	// is what this copy runs instead of it, nil when it runs the entry.
	entry    Server
	own      *ownRun
	desired  Desired
	g        *group
	starting bool
	// startedAt, starts and exit carry over from state.json.
	startedAt *time.Time
	starts    int
	exit      *Exit
	// left is the group a previous instance recorded, reaped on boot.
	leftPgid        int
	leftLeaderStart int64
	watch           *watcher
	// retry: this start is the one more start after a start crash, or after
	// the preview server's exit (onceMore); retryPending: that start is
	// scheduled and has not run yet.
	retry, retryPending bool
	// answered: this start's healthPath answered once, or the listen wait
	// passed without an answer; from then on its status follows the port.
	// listenWaitEnded: the listen wait passed without an answer.
	answered, listenWaitEnded bool
	// preview is what its preview forwards saw, kept across them; nil until
	// the first opens.
	preview *previewSeen
	// tasks is the task budget read when this start began; tasksOK says it
	// was read.
	tasks   Tasks
	tasksOK bool
	// oomKills is the cgroup's out-of-memory kill count read when this start
	// began; oomKillsOK says it was read.
	oomKills   int64
	oomKillsOK bool
	// limitStarts counts the starts in a row made because the task limit was
	// met; taskLimit is the budget read when it last was, nil when the last
	// exit did not meet it.
	limitStarts int
	taskLimit   *Tasks
	// restartReason says why it last restarted, or why a watched change
	// did not restart it; outOfMemory: that restart is the one after systemd
	// restarted the service because it ran out of memory.
	restartReason string
	outOfMemory   bool
	// windowChanged: a watched change came within this start's window;
	// selfChanged counts the starts in a row that saw one; selfPaths are the
	// paths those changes held — the server's own output — nil once a burst
	// named too many to keep.
	windowChanged bool
	selfChanged   int
	selfPaths     map[string]bool
	selfOverflow  bool
	// startBegun is when the latest start began, before its process: a
	// watched change made before it is on disk when that process starts.
	startBegun time.Time
	// env is the overlay the live group started under.
	env map[string]string
}

// Supervisor holds the dev servers of one repo.
type Supervisor struct {
	cfg       Config
	startedAt time.Time
	// op serialises everything that starts or stops servers.
	op sync.Mutex
	// mu guards servers and decl; never held across a start or a stop.
	mu      sync.Mutex
	servers map[string]*server
	decl    DeclarationInfo
	// persistMu orders state.json writes so the newest snapshot lands last.
	persistMu sync.Mutex
	// closed: Shutdown ran; nothing starts, and no watch is set up.
	closed bool
	// outOfMemory: systemd restarted the service because it ran out of
	// memory. Set once, before Boot starts anything.
	outOfMemory bool
	// slot is the container's ZEROPS_StableNumber, 0 when it has none; with
	// the declaration's previewPortBase it names the preview port.
	slot int
	// previewBase and previewName are the declaration's previewPortBase and
	// the name of its preview server, as last read; guarded by mu.
	previewBase int
	previewName string
	// fwdMu serialises syncPreview's decisions, shuts and listens; it is
	// never held while taking op, nor while an ended forward is waited for.
	fwdMu sync.Mutex
	// fwd is the preview forward, nil when there is none: it lives with the
	// supervisor, whatever its server's status. Written only by
	// syncPreviewLocked; guarded by mu.
	fwd *forward
	// changed is closed at the next change of the servers' state (persist)
	// and then replaced: what a held preview request waits on. Nil until a
	// reader asks for it (changedLocked); guarded by mu.
	changed chan struct{}
	// env is the overlay every start adds to cfg.Env (SetEnv); it is
	// replaced, never changed in place, so a start may keep the map it read.
	// envRestarting: restartForEnv runs. Both guarded by mu.
	env           map[string]string
	envRestarting bool
}

// New prepares a supervisor and loads the state an earlier instance left in
// cfg.StateDir.
func New(cfg Config) (*Supervisor, error) {
	if cfg.Root == "" || cfg.StateDir == "" {
		return nil, errors.New("devsup: root and state dir are required")
	}
	if cfg.Grace <= 0 {
		cfg.Grace = DefaultGrace
	}
	if cfg.PortWait <= 0 {
		cfg.PortWait = DefaultPortWait
	}
	if cfg.StartWindow <= 0 {
		cfg.StartWindow = DefaultStartWindow
	}
	if cfg.Stagger <= 0 {
		cfg.Stagger = DefaultStagger
	}
	if cfg.LimitBackoff <= 0 {
		cfg.LimitBackoff = DefaultLimitBackoff
	}
	if cfg.Tasks == nil {
		cfg.Tasks = readTasks
	}
	if cfg.PreviousRun == nil {
		cfg.PreviousRun = readPreviousRun
	}
	if cfg.OOMKills == nil {
		cfg.OOMKills = readOOMKills
	}
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	if err := os.MkdirAll(filepath.Join(cfg.StateDir, logsDir), 0o700); err != nil {
		return nil, fmt.Errorf("devsup state dir: %w", err)
	}
	s := &Supervisor{cfg: cfg, startedAt: time.Now().UTC(), servers: map[string]*server{}, slot: stableNumber(cfg.Env)}
	if prev, err := ReadState(cfg.StateDir); err == nil {
		if checkOverlay(prev.Env) == nil {
			s.env = prev.Env
		}
		for name, p := range prev.Servers {
			sv := &server{
				name: name, source: p.Source, desired: p.Desired, exit: p.Exit, startedAt: p.StartedAt,
				leftPgid: p.Pgid, leftLeaderStart: p.LeaderStart, restartReason: p.LastRestartReason,
			}
			if p.StartedAt != nil {
				sv.starts = p.Restarts + 1
			}
			if p.Source == SourceRuntime {
				sv.spec = Server{Name: name, Command: p.Command, Cwd: p.Cwd, Port: p.Port, HealthPath: p.HealthPath}
			} else if p.Replaces != nil {
				sv.own = &ownRun{command: p.Command, cwd: p.Cwd, healthPath: p.HealthPath, over: *p.Replaces}
			}
			s.servers[name] = sv
		}
	}
	return s, nil
}

func (s *Supervisor) logf(format string, a ...any) {
	fmt.Fprintf(s.cfg.Log, "%s zcp-devsup: %s\n", time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, a...))
}

// Run starts every server the declaration and the kept state ask for, serves
// the control socket, reloads on SIGHUP and stops every server when ctx ends.
// ctx only ends the loop: a boot, reload, control call or shutdown under way
// runs to completion, so no server is left half started or half stopped.
//
//nolint:contextcheck // see above
func (s *Supervisor) Run(ctx context.Context) error {
	ln, err := listenControl(s.cfg.StateDir)
	if err != nil {
		return err
	}
	defer ln.Close()
	s.logf("up pid=%d version=%s root=%s state=%s service=%s", os.Getpid(), s.cfg.Version, s.cfg.Root, s.cfg.StateDir, s.cfg.Service)
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	s.Boot()
	go s.serveControl(ln)
	for {
		select {
		case <-hup:
			s.logf("SIGHUP: reload")
			s.Reload()
		case <-ctx.Done():
			s.Shutdown()
			return nil
		}
	}
}

// Boot is the first reconcile of this instance: it reaps the groups an earlier
// instance left running, then starts every server whose desired state is
// running, crashed ones included. When the previous run of the supervisor's
// unit ended because the kernel's OOM killer killed one of its processes,
// systemd stopped every server with it (OOMPolicy=stop on the platform's unit)
// and their restart reason says so.
func (s *Supervisor) Boot() {
	s.op.Lock()
	defer s.op.Unlock()
	if result, ok := s.cfg.PreviousRun(); ok {
		s.logf("the previous run of the unit ended: %s", result)
		s.outOfMemory = result == unitResultOOMKill
	}
	s.reapLeft()
	s.reconcile(true)
}

// Reload re-reads the declaration: an added server starts, a removed one stops
// and is dropped, a changed one restarts; the rest is untouched.
func (s *Supervisor) Reload() {
	s.op.Lock()
	defer s.op.Unlock()
	s.reconcile(false)
}

// reapLeft stops the groups state.json recorded, when they are still the ones
// that instance started.
func (s *Supervisor) reapLeft() {
	s.mu.Lock()
	type left struct {
		name        string
		pgid        int
		leaderStart int64
	}
	var all []left
	for name, sv := range s.servers {
		if sv.leftPgid > 1 {
			all = append(all, left{name, sv.leftPgid, sv.leftLeaderStart})
		}
		sv.leftPgid, sv.leftLeaderStart = 0, 0
	}
	s.mu.Unlock()
	var wg sync.WaitGroup
	for _, l := range all {
		if !ownsGroup(l.pgid, l.leaderStart) {
			continue
		}
		wg.Go(func() {
			s.logf("reap %s: group %d an earlier supervisor left running", l.name, l.pgid)
			if err := stopGroup(l.pgid, s.cfg.Grace); err != nil {
				s.logf("reap %s: %v", l.name, err)
			}
		})
	}
	wg.Wait()
}

// reconcile brings the servers to the declaration and the kept state, and
// answers what it did to each.
func (s *Supervisor) reconcile(boot bool) map[string]action {
	decl, err := LoadDeclaration(s.cfg.Root)

	s.mu.Lock()
	if err == nil {
		s.previewBase = decl.PreviewPortBase
	}
	want := map[string]wanted{}
	var skipped []Server
	for name, sv := range s.servers {
		// Runtime entries, and every known server while the declaration
		// cannot be read: nothing changes until it reads again.
		if sv.spec.Command != "" && (sv.source == SourceRuntime || err != nil) {
			if s.reservesPreviewPort(sv.spec.Port) {
				skipped = append(skipped, sv.spec)
				continue
			}
			want[name] = wanted{server: sv.spec, desired: sv.desired}
		}
	}
	declared := map[string]Server{}
	if err != nil {
		s.decl.Error = err.Error()
		s.logf("declaration: %v", err)
	} else {
		s.decl = DeclarationInfo{Version: decl.Version}
		mine, reserved := decl.RunnableForService(s.cfg.Service, s.slot > 0)
		for _, spec := range reserved {
			delete(want, spec.Name)
		}
		skipped = append(skipped, reserved...)
		s.previewName = ""
		if p, ok := PreviewServer(mine); ok {
			s.previewName = p.Name
		}
		for _, spec := range mine {
			declared[spec.Name] = spec
			desired, run := spec.FirstDesired(), spec
			if sv, ok := s.servers[spec.Name]; ok {
				if sv.desired != "" {
					desired = sv.desired
				}
				if run, ok = sv.own.of(spec); !ok {
					sv.own = nil
				}
			}
			want[spec.Name] = wanted{server: run, desired: desired}
		}
	}
	have := map[string]held{}
	for name, sv := range s.servers {
		if sv.spec.Command != "" {
			have[name] = held{server: sv.spec, live: sv.g != nil, exited: sv.exit != nil}
		}
	}
	acts := plan(want, have, boot)
	for name, w := range want {
		sv, ok := s.servers[name]
		if !ok {
			sv = &server{name: name}
			s.servers[name] = sv
		}
		if entry, ok := declared[name]; ok {
			sv.source, sv.entry = SourceDeclared, entry
		} else if sv.source == "" {
			sv.source = SourceRuntime
		}
		sv.desired = w.desired
		if acts[name] != actRestart {
			sv.spec = w.server
		}
	}
	for name, sv := range s.servers {
		// A kept entry the declaration no longer holds and nothing runs.
		if _, ok := want[name]; !ok && sv.g == nil && acts[name] != actRemove {
			if err == nil {
				delete(s.servers, name)
			}
		}
	}
	s.mu.Unlock()
	for _, spec := range skipped {
		s.logf("skipping %s: port %d is reserved for a copy's preview forward", spec.Name, spec.Port)
	}

	var stop, start []string
	for name, a := range acts {
		switch a {
		case actStop, actRemove:
			stop = append(stop, name)
		case actRestart:
			stop = append(stop, name)
			start = append(start, name)
		case actStart:
			start = append(start, name)
		case actNone:
		}
	}
	// A server about to start again is starting from now on: through its
	// stop's grace the preview port holds its page and reloads.
	s.mu.Lock()
	for _, name := range start {
		if sv := s.servers[name]; sv != nil {
			sv.starting = true
		}
	}
	s.mu.Unlock()
	s.stopAll(stop)
	s.mu.Lock()
	for name, a := range acts {
		switch a {
		case actRemove:
			if sv := s.servers[name]; sv != nil && sv.watch != nil {
				sv.watch.close()
			}
			delete(s.servers, name)
		case actRestart:
			s.servers[name].spec = want[name].server
		case actNone, actStart, actStop:
		}
	}
	s.mu.Unlock()
	reason := reasonDecl
	switch {
	case boot && s.outOfMemory:
		reason = reasonOutOfMemoryRestart
	case boot:
		reason = reasonBoot
	}
	s.syncPreview()
	s.startAll(start, reason)
	s.syncWatches()
	s.persist()
	return acts
}

// stopAll ends the named servers' groups in parallel and waits for them; the
// preview forward of one of them cuts its connections and keeps listening.
func (s *Supervisor) stopAll(names []string) {
	var wg sync.WaitGroup
	for _, name := range names {
		s.mu.Lock()
		var g *group
		if sv := s.servers[name]; sv != nil {
			g, sv.g = sv.g, nil
		}
		fwd := s.fwd
		s.mu.Unlock()
		// The forward cuts its connections to the server once the server's
		// group ended: a request the proxy repeats on a fresh connection
		// then meets no listener, never the server being stopped.
		cut := func() {
			if fwd != nil && fwd.name == name {
				fwd.cut()
			}
		}
		if g == nil {
			cut()
			continue
		}
		wg.Go(func() {
			s.logf("stop %s pgid=%d", name, g.pgid)
			if err := stopGroup(g.pgid, s.cfg.Grace); err != nil {
				s.logf("stop %s: %v", name, err)
			}
			<-g.done
			cut()
		})
	}
	wg.Wait()
}

// startAll starts the named servers in parallel, a Stagger apart: together
// they share the service's task limit. Each is starting from now on.
func (s *Supervisor) startAll(names []string, reason string) {
	slices.Sort(names)
	s.mu.Lock()
	for _, name := range names {
		if sv := s.servers[name]; sv != nil && sv.g == nil {
			sv.starting = true
		}
	}
	s.mu.Unlock()
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			time.Sleep(time.Duration(i) * s.cfg.Stagger)
			s.start(name, reason)
		})
	}
	wg.Wait()
}

// start waits for the server's port and starts it; reason is why, recorded
// when it is a restart. reasonRetry marks the one more start after a crash
// in the window; reasonLimit a start after the task limit was met, which is
// not that one more start. A failure leaves it crashed with exit
// {code: -1, signal: port_busy|start_failed} and the reason in its log; a
// start the kernel refused at the task limit is started again with backoff.
func (s *Supervisor) start(name, reason string) {
	s.mu.Lock()
	sv := s.servers[name]
	// After Shutdown nothing starts: a ctl call or a watched burst that
	// waited for op would leave a group the supervisor's exit never ends.
	if sv == nil || sv.g != nil || s.closed {
		if sv != nil {
			sv.starting = false
		}
		s.mu.Unlock()
		return
	}
	spec, env := sv.spec, s.env
	sv.starting, sv.startBegun = true, time.Now()
	sv.retryPending, sv.windowChanged, sv.answered, sv.listenWaitEnded = false, false, false, false
	if reason == reasonLimit {
		sv.limitStarts++
	} else {
		sv.retry, sv.limitStarts = reason == reasonRetry || reason == reasonExited, 0
	}
	sv.outOfMemory = false
	if sv.starts > 0 {
		sv.restartReason = reason
		sv.outOfMemory = reason == reasonOutOfMemoryRestart
		if reason == reasonLimit {
			sv.restartReason = limitReason(sv.taskLimit)
		}
	}
	sv.starts++
	starts := sv.starts
	s.mu.Unlock()
	s.persist()

	before, beforeOK := s.cfg.Tasks()
	g, failure, err := s.launch(name, spec, env, starts)
	now := time.Now().UTC()

	s.mu.Lock()
	sv.starting = false
	sv.startedAt = &now
	sv.tasks, sv.tasksOK = before, beforeOK
	sv.oomKills, sv.oomKillsOK = s.cfg.OOMKills()
	if err != nil {
		s.logf("start %s: %v", name, err)
		sv.exit = &Exit{Code: -1, Signal: failure, At: now}
		after, ok := s.cfg.Tasks()
		sv.taskLimit = nil
		if metTaskLimit(err, before, after, ok && beforeOK) {
			s.limitStart(sv, after, starts)
		}
		s.mu.Unlock()
		s.persist()
		return
	}
	s.logf("started %s pgid=%d start#%d", name, g.pgid, starts)
	sv.g, sv.env = g, env
	s.mu.Unlock()
	go s.watchExit(sv, g)
	if spec.Port > 0 {
		go s.awaitAnswer(sv, g, spec.Port, spec.HealthPath)
	}
}

// launch opens the server's log and starts its group once the port is free,
// with the service's environment plus the overlay env.
func (s *Supervisor) launch(name string, spec Server, env map[string]string, starts int) (*group, string, error) {
	lp := LogPath(s.cfg.StateDir, name)
	if fi, err := os.Stat(lp); err == nil && fi.Size() > logRotateSize {
		_ = os.Rename(lp, lp+".1")
	}
	f, err := os.OpenFile(lp, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, ExitStartFailed, fmt.Errorf("open log: %w", err)
	}
	defer f.Close()
	signal, err := s.preflight(spec)
	if err == nil {
		fmt.Fprintf(f, "--- zcp-devsup: start #%d at %s: %s\n", starts, time.Now().UTC().Format(time.RFC3339), spec.Command)
		var g *group
		if g, err = startGroup(spec.Command, filepath.Join(s.cfg.Root, filepath.FromSlash(spec.Cwd)), serverStartEnv(s.cfg.Env, s.cfg.LiveEnv, env), f); err == nil {
			return g, "", nil
		}
		signal = ExitStartFailed
	}
	fmt.Fprintf(f, "--- zcp-devsup: start #%d failed at %s: %v\n", starts, time.Now().UTC().Format(time.RFC3339), err)
	return nil, signal, err
}

// preflight checks the cwd and waits for the port; a failure names its exit
// signal.
func (s *Supervisor) preflight(spec Server) (string, error) {
	dir := filepath.Join(s.cfg.Root, filepath.FromSlash(spec.Cwd))
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return ExitStartFailed, fmt.Errorf("cwd %s is not a directory", spec.Cwd)
	}
	if !waitPortFree(spec.Port, s.cfg.PortWait) {
		return ExitPortBusy, fmt.Errorf("port %d is still busy after %s", spec.Port, s.cfg.PortWait)
	}
	return "", nil
}

// watchExit records a server whose leader exited while the supervisor held it
// as crashed, and ends what is left of its group. A start crash, or an exit of
// the preview server, unless that start was already the one more start
// (onceMore), is started once more when the window has passed again and no
// sibling is still starting: servers that crashed racing each other at start
// come back one at a time.
func (s *Supervisor) watchExit(sv *server, g *group) {
	<-g.done
	s.mu.Lock()
	if sv.g != g {
		s.mu.Unlock()
		return
	}
	sv.g = nil
	fwd := s.fwd
	sv.exit = exitOf(g.state)
	kills, ok := s.cfg.OOMKills()
	sv.exit.OutOfMemory = oomKilled(sv.exit, sv.oomKills, kills, ok && sv.oomKillsOK)
	starts := sv.starts
	s.logf("crashed %s: exit %d %s", sv.name, sv.exit.Code, sv.exit.Signal)
	after, ok := s.cfg.Tasks()
	sv.taskLimit = nil
	again := ""
	if metTaskLimit(nil, sv.tasks, after, ok && sv.tasksOK) {
		s.limitStart(sv, after, starts)
	} else {
		again = onceMore(sv.retry, sv.startCrash(s.cfg.StartWindow), s.previewPortLocked(sv.name) != 0)
		sv.retryPending = again != ""
	}
	s.mu.Unlock()
	if fwd != nil && fwd.name == sv.name {
		fwd.cut()
	}
	// The exit is recorded before what is left of the group ends: a held
	// preview request moves on now, never a stop's grace later.
	s.persist()
	_ = stopGroup(g.pgid, s.cfg.Grace)
	if again != "" {
		s.logf("start %s once more in %s: %s", sv.name, s.cfg.StartWindow, again)
		deadline := time.Now().Add(ListenWait)
		time.AfterFunc(s.cfg.StartWindow, func() { s.retryStart(sv, starts, deadline, again) })
	}
}

// limitStart records that the server's start or run met the task limit and,
// unless it has had maxLimitStarts such starts in a row, starts it again
// after backoff — one at a time with its siblings, as a retry does. Callers
// hold mu.
func (s *Supervisor) limitStart(sv *server, t Tasks, starts int) {
	sv.taskLimit = &t
	if sv.limitStarts >= maxLimitStarts {
		s.logf("no start of %s: %s on each of its last %d starts", sv.name, limitReason(&t), maxLimitStarts)
		return
	}
	wait := min(s.cfg.LimitBackoff<<sv.limitStarts, maxLimitBackoff)
	sv.retryPending = true
	s.logf("start %s again in %s: %s (%d tasks)", sv.name, wait, limitReason(&t), t.Current)
	deadline := time.Now().Add(wait + ListenWait)
	time.AfterFunc(wait, func() { s.retryStart(sv, starts, deadline, reasonLimit) })
}

// startCrash: the server's exit came within its start window, or before its
// healthPath first answered (a Maven or Gradle start can outlast any fixed
// window).
func (sv *server) startCrash(window time.Duration) bool {
	if sv.startedAt == nil {
		return false
	}
	return sv.exit.At.Sub(*sv.startedAt) < window || (sv.spec.Port > 0 && !sv.answered)
}

// retryStart starts a server that crashed while starting once more, or one
// that met the task limit again (reason), unless anything started, stopped or
// removed it since. While a sibling is still starting it looks again one
// window later, until deadline.
func (s *Supervisor) retryStart(sv *server, starts int, deadline time.Time, reason string) {
	s.op.Lock()
	defer s.op.Unlock()
	s.mu.Lock()
	still := !s.closed && s.servers[sv.name] == sv && sv.desired == DesiredRunning && sv.g == nil && sv.starts == starts
	wait := still && time.Now().Before(deadline) && s.siblingStarting(sv)
	if !still && sv.starts == starts {
		sv.retryPending = false
	}
	s.mu.Unlock()
	if !still {
		return
	}
	if wait {
		time.AfterFunc(s.cfg.StartWindow, func() { s.retryStart(sv, starts, deadline, reason) })
		return
	}
	s.start(sv.name, reason)
	s.persist()
}

// siblingStarting reports whether another server is still starting: its start
// is under way, or its group lives and has not yet answered (one with a port)
// or passed its start window (one without). Callers hold mu.
func (s *Supervisor) siblingStarting(sv *server) bool {
	for _, o := range s.servers {
		if o == sv {
			continue
		}
		if o.starting {
			return true
		}
		if o.g == nil || o.startedAt == nil {
			continue
		}
		if (o.spec.Port > 0 && !o.answered) || (o.spec.Port == 0 && time.Since(*o.startedAt) < s.cfg.StartWindow) {
			return true
		}
	}
	return false
}

// awaitAnswer records starting → running once the server's healthPath
// answers (answers), or once the listen wait has passed without an answer:
// from then on its status follows the port alone, and a starting one is
// stalled (listenWaitEnded).
func (s *Supervisor) awaitAnswer(sv *server, g *group, port int, path string) {
	deadline := time.Now().Add(ListenWait)
	waitEnded := false
	for {
		select {
		case <-g.done:
			return
		default:
		}
		left := time.Until(deadline)
		if left <= 0 {
			s.logf("%s: %s did not answer within %s; its status follows its port from now on", sv.name, healthPathOf(path), ListenWait)
			waitEnded = true
			break
		}
		if probe(context.Background(), port, healthPathOf(path), min(answerProbeWait, left)) == replyReal {
			break
		}
		// A refused dial returns at once: the port has no listener yet.
		select {
		case <-g.done:
			return
		case <-time.After(250 * time.Millisecond):
		}
	}
	s.mu.Lock()
	if sv.g == g {
		sv.answered, sv.listenWaitEnded = true, waitEnded
	}
	s.mu.Unlock()
	s.persist()
	if waitEnded {
		s.awaitLatePort(sv, g, port)
	}
}

// latePortEvery is how often a server past its listen wait is asked again.
const latePortEvery = 2 * time.Second

// awaitLatePort takes the ended listen wait back once the port accepts, so
// the copy's state says running when the server's own status does.
func (s *Supervisor) awaitLatePort(sv *server, g *group, port int) {
	for !portAccepts(context.Background(), port) {
		select {
		case <-g.done:
			return
		case <-time.After(latePortEvery):
		}
	}
	s.mu.Lock()
	if sv.g == g {
		sv.listenWaitEnded = false
	}
	s.mu.Unlock()
	s.persist()
}

// healthPathOf is the path a health probe reads: the declared one, else /.
func healthPathOf(path string) string {
	if path == "" {
		return "/"
	}
	return path
}

// probe GETs path from the server on the loopback port and reads its reply's
// start within wait.
func probe(ctx context.Context, port int, path string, wait time.Duration) reply {
	d := net.Dialer{Timeout: forwardDialTimeout}
	c, err := d.DialContext(ctx, "tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		return replyNone
	}
	defer c.Close()
	// A probe whose asker left ends at once.
	defer context.AfterFunc(ctx, func() { _ = c.Close() })()
	_ = c.SetDeadline(time.Now().Add(wait))
	// A write the server refused is read below as the end it is.
	_, _ = fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: 127.0.0.1:%d\r\nUser-Agent: zcp-devsup\r\nConnection: close\r\n\r\n", path, port)
	// "HTTP/1.1 503": the status line up to its code.
	head := make([]byte, len("HTTP/1.1 503"))
	n, _ := io.ReadFull(c, head)
	return replyOf(head[:n])
}

func exitOf(ps *os.ProcessState) *Exit {
	e := &Exit{Code: -1, At: time.Now().UTC()}
	if ps == nil {
		return e
	}
	e.Code = ps.ExitCode()
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		e.Signal = signalName(ws.Signal())
	}
	return e
}

// signalName is the conventional name (SIGKILL) of a signal.
func signalName(sig syscall.Signal) string {
	if n := sigNames[sig]; n != "" {
		return n
	}
	return sig.String()
}

var sigNames = map[syscall.Signal]string{
	syscall.SIGHUP: "SIGHUP", syscall.SIGINT: "SIGINT", syscall.SIGQUIT: "SIGQUIT", syscall.SIGILL: "SIGILL",
	syscall.SIGABRT: "SIGABRT", syscall.SIGBUS: "SIGBUS", syscall.SIGFPE: "SIGFPE", syscall.SIGKILL: "SIGKILL",
	syscall.SIGSEGV: "SIGSEGV", syscall.SIGPIPE: "SIGPIPE", syscall.SIGTERM: "SIGTERM", syscall.SIGUSR1: "SIGUSR1",
	syscall.SIGUSR2: "SIGUSR2",
}

// syncWatches keeps one watcher per server that has a watch and is meant to
// run; a change restarts it (a crashed one too: the change is the fix). A
// watcher whose watch reads the same — every reconcile parses the
// declaration anew — is kept, with any burst still settling in it: a
// replaced one would drop that burst, and the server would keep the old code.
func (s *Supervisor) syncWatches() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, sv := range s.servers {
		need := !s.closed && sv.desired == DesiredRunning && sv.spec.Watch != nil
		if sv.watch != nil && (!need || !sameWatch(sv.watch.w, sv.spec.Watch)) {
			sv.watch.close()
			sv.watch = nil
		}
		if need && sv.watch == nil {
			w, err := newWatcher(s.cfg.Root, sv.spec.Watch, func(rel string, last time.Time, paths []string) { s.watchFired(name, rel, last, paths) })
			if err != nil {
				s.logf("watch %s: %v", name, err)
				continue
			}
			sv.watch = w
		}
	}
}

// sameWatch reports two watches covering and ignoring the same paths.
func sameWatch(a, b *Watch) bool {
	if a == nil || b == nil {
		return a == b
	}
	return slices.Equal(a.Paths, b.Paths) && slices.Equal(a.Ignore, b.Ignore)
}

// watchFired restarts a server on a burst of watched changes that opened with
// rel, whose last change came at last and which changed paths (nil: too many
// to name). A burst that came before the server's latest start began restarts
// nothing: that start already runs it — a burst that came while a restart
// waited out the old server's stop grace (up to 10 s for one that does not
// end on SIGTERM) would restart the new one again. A change made within the
// start window — by the burst's last change, not by when the burst settled —
// after watchLoopLimit starts in a row each saw one, is the server's own
// output and restarts nothing; a change made outside it restarts, and clears
// the count when the start before it saw no change — except, once the guard
// tripped, a burst of only paths the server's own output changed within its
// windows: a server writing them without a pause keeps each burst open until
// watchSettleMax, so every other burst ends past the window.
func (s *Supervisor) watchFired(name, rel string, last time.Time, paths []string) {
	s.op.Lock()
	defer s.op.Unlock()
	s.mu.Lock()
	sv := s.servers[name]
	if sv == nil || sv.desired != DesiredRunning {
		s.mu.Unlock()
		return
	}
	if last.Before(sv.startBegun) {
		starts := sv.starts
		s.mu.Unlock()
		s.logf("no restart of %s: %s changed before its start #%d began, which runs it", name, rel, starts)
		return
	}
	// Decided by when the change was made, never by when its burst settled:
	// the settle ends watchSettle after the last change, past the window for
	// a write made just inside it.
	switch {
	case sv.startedAt != nil && last.Sub(*sv.startedAt) < s.cfg.StartWindow:
		if !sv.windowChanged {
			sv.windowChanged = true
			sv.selfChanged++
		}
		sv.noteSelfPaths(paths)
		if sv.selfChanged > watchLoopLimit {
			sv.restartReason = fmt.Sprintf("restarts stopped: %s changed during each of its last %d starts; add the path to watch.ignore", rel, watchLoopLimit)
			s.mu.Unlock()
			s.logf("no restart of %s: %s changed during its start, as on each of its last %d starts; add the path to watch.ignore", name, rel, watchLoopLimit)
			s.persist()
			return
		}
	case !sv.windowChanged:
		sv.selfChanged, sv.selfPaths, sv.selfOverflow = 0, nil, false
	case sv.selfChanged > watchLoopLimit && sv.ownOutput(paths):
		s.mu.Unlock()
		s.logf("no restart of %s: %s changed after its start window, among the paths only its own output changes; add them to watch.ignore", name, rel)
		return
	}
	sv.starting = true
	s.mu.Unlock()
	s.logf("restart %s: %s changed", name, rel)
	s.stopAll([]string{name})
	s.start(name, rel+" changed")
	s.persist()
}

// noteSelfPaths keeps the paths of a burst inside the start window: the
// server's own output.
func (sv *server) noteSelfPaths(paths []string) {
	if sv.selfOverflow {
		return
	}
	if paths == nil || len(sv.selfPaths)+len(paths) > burstPathsMax {
		sv.selfPaths, sv.selfOverflow = nil, true
		return
	}
	if sv.selfPaths == nil {
		sv.selfPaths = map[string]bool{}
	}
	for _, p := range paths {
		sv.selfPaths[p] = true
	}
}

// ownOutput reports a burst whose every path the server's own output changed
// inside its windows; a burst that names no set, or the server's output too
// many paths to keep, is not.
func (sv *server) ownOutput(paths []string) bool {
	if sv.selfOverflow || len(paths) == 0 {
		return false
	}
	for _, p := range paths {
		if !sv.selfPaths[p] {
			return false
		}
	}
	return true
}

// ErrUnknownServer marks a control call naming a server the supervisor does
// not hold.
var ErrUnknownServer = errors.New("unknown server")

// Start re-reads the declaration, sets a server to run and starts it unless it
// runs.
func (s *Supervisor) Start(name string) error {
	s.op.Lock()
	defer s.op.Unlock()
	s.reconcile(false)
	if err := s.setDesired(name, DesiredRunning); err != nil {
		return err
	}
	s.mu.Lock()
	live := s.servers[name].g != nil
	s.mu.Unlock()
	if !live {
		s.start(name, reasonStart)
	}
	s.syncWatches()
	s.persist()
	return nil
}

// Stop sets a server to stay stopped and ends its process group.
func (s *Supervisor) Stop(name string) error {
	s.op.Lock()
	defer s.op.Unlock()
	if err := s.setDesired(name, DesiredStopped); err != nil {
		return err
	}
	// Stopped from now on: a held preview request moves on now, never a
	// stop's grace later.
	s.persist()
	s.stopAll([]string{name})
	s.syncWatches()
	s.persist()
	return nil
}

// Restart re-reads the declaration, then stops a server if it runs and starts
// it again, unless the re-read just did.
func (s *Supervisor) Restart(name string) error {
	s.op.Lock()
	defer s.op.Unlock()
	acts := s.reconcile(false)
	if err := s.setDesired(name, DesiredRunning); err != nil {
		return err
	}
	if a := acts[name]; a == actRestart || a == actStart {
		return nil
	}
	s.mu.Lock()
	s.servers[name].starting = true
	s.mu.Unlock()
	s.persist()
	s.stopAll([]string{name})
	s.start(name, reasonAsked)
	s.syncWatches()
	s.persist()
	return nil
}

// RunEntry re-reads the declaration and starts spec in this copy alone: as a
// runtime entry, or for a declared name as this copy's own run of it.
func (s *Supervisor) RunEntry(spec Server) error {
	norm, err := normalizeServer(spec)
	if err != nil {
		return err
	}
	if err := insideRoot(s.cfg.Root, norm.Cwd); err != nil {
		return err
	}
	s.op.Lock()
	defer s.op.Unlock()
	s.reconcile(false)
	s.mu.Lock()
	if s.reservesPreviewPort(norm.Port) {
		s.mu.Unlock()
		return fmt.Errorf("%q cannot listen on port %d reserved for a copy's preview forward", norm.Name, norm.Port)
	}
	sv, ok := s.servers[norm.Name]
	switch {
	case !ok:
		sv = &server{name: norm.Name, source: SourceRuntime}
		s.servers[norm.Name] = sv
	case sv.source == SourceDeclared && sv.entry.Command == "":
		s.mu.Unlock()
		return fmt.Errorf("%q is declared in %s, which cannot be read: %s", norm.Name, DeclarationPath, s.decl.Error)
	case sv.source == SourceDeclared:
		own, err := newOwnRun(norm, sv.entry)
		if err != nil {
			s.mu.Unlock()
			return err
		}
		sv.own = own
		norm, _ = own.of(sv.entry)
	}
	restart := sv.g != nil && !sv.spec.SameRun(norm)
	sv.desired, sv.starting = DesiredRunning, sv.starting || restart
	s.mu.Unlock()
	if restart {
		s.persist()
		s.stopAll([]string{norm.Name})
	}
	s.mu.Lock()
	sv.spec = norm
	live := sv.g != nil
	s.mu.Unlock()
	if !live {
		reason := reasonStart
		if restart {
			reason = reasonRunSpec
		}
		s.start(norm.Name, reason)
	}
	s.syncWatches()
	s.persist()
	return nil
}

// Remove stops and forgets a runtime entry.
func (s *Supervisor) Remove(name string) error {
	s.op.Lock()
	defer s.op.Unlock()
	s.mu.Lock()
	sv, ok := s.servers[name]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("%w: %q", ErrUnknownServer, name)
	}
	if sv.source == SourceDeclared {
		s.mu.Unlock()
		return fmt.Errorf("%q is declared in %s; remove it there", name, DeclarationPath)
	}
	s.mu.Unlock()
	s.stopAll([]string{name})
	s.mu.Lock()
	delete(s.servers, name)
	s.mu.Unlock()
	s.persist()
	return nil
}

func (s *Supervisor) setDesired(name string, d Desired) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sv, ok := s.servers[name]
	if !ok || sv.spec.Command == "" {
		return fmt.Errorf("%w: no server named %q", ErrUnknownServer, name)
	}
	sv.desired = d
	return nil
}

// SetEnv replaces the env overlay with env (docs/spec-mate.md §2.8a.2
// `ctl env`): every server started from now on gets it. It returns once the
// overlay is stored in state.json; the live servers started under another
// overlay are then restarted in the supervisor's own goroutine, one at a time
// a Stagger apart — a stop's grace per server could outlast a ctl call's wait.
// An identical overlay changes nothing; a refused one changes nothing either.
func (s *Supervisor) SetEnv(env map[string]string) error {
	if err := checkOverlay(env); err != nil {
		return err
	}
	s.mu.Lock()
	if maps.Equal(s.env, env) {
		s.mu.Unlock()
		return nil
	}
	s.env = overlayCopy(env)
	run := !s.envRestarting && !s.closed
	if run {
		s.envRestarting = true
	}
	s.mu.Unlock()
	s.logf("env overlay set: %s", overlayNames(env))
	s.persist()
	if run {
		go s.restartForEnv()
	}
	return nil
}

// restartForEnv restarts, a Stagger apart, every live server whose group
// started under another overlay than the current one, until none is left; an
// overlay set meanwhile is picked up by the same loop. A server that crashed
// under another overlay and waits for its one more start takes it now: what it
// crashed for may be the values it lacked.
func (s *Supervisor) restartForEnv() {
	for i := 0; ; i++ {
		if i > 0 {
			time.Sleep(s.cfg.Stagger)
		}
		if !s.restartOneForEnv() {
			return
		}
	}
}

// restartOneForEnv restarts the first live server, by name, that started
// under another overlay than the current one. It answers false, and marks the
// restarts done, when none is left or the supervisor shut down.
func (s *Supervisor) restartOneForEnv() bool {
	s.op.Lock()
	defer s.op.Unlock()
	s.mu.Lock()
	name := ""
	if !s.closed {
		for _, n := range slices.Sorted(maps.Keys(s.servers)) {
			if sv := s.servers[n]; (sv.g != nil || sv.retryPending && sv.taskLimit == nil) && sv.desired == DesiredRunning && !maps.Equal(sv.env, s.env) {
				name = n
				break
			}
		}
	}
	if name == "" {
		s.envRestarting = false
		s.mu.Unlock()
		return false
	}
	s.servers[name].starting = true
	s.mu.Unlock()
	s.logf("restart %s: %s", name, reasonEnv)
	s.stopAll([]string{name})
	s.start(name, reasonEnv)
	s.persist()
	return true
}

// checkOverlay refuses an overlay that would set a name the container's own
// value must reach (OverlayNameError) or a value exec cannot carry.
func checkOverlay(env map[string]string) error {
	for _, name := range slices.Sorted(maps.Keys(env)) {
		if err := OverlayNameError(name); err != nil {
			return fmt.Errorf("env: %w", err)
		}
		if strings.ContainsRune(env[name], 0) {
			return fmt.Errorf("env: %q: its value holds a NUL byte", name)
		}
	}
	return nil
}

// overlayCopy is a copy of env that is never nil.
func overlayCopy(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	maps.Copy(out, env)
	return out
}

// overlayNames names the overlay's variables for the runtime log, which
// project members read: a value never goes there.
func overlayNames(env map[string]string) string {
	if len(env) == 0 {
		return "(none)"
	}
	return strings.Join(slices.Sorted(maps.Keys(env)), ", ")
}

// Shutdown stops every server and keeps what each was set to, so the next
// instance starts the same ones.
func (s *Supervisor) Shutdown() {
	s.op.Lock()
	defer s.op.Unlock()
	s.mu.Lock()
	s.closed = true
	names := make([]string, 0, len(s.servers))
	for name, sv := range s.servers {
		names = append(names, name)
		if sv.watch != nil {
			sv.watch.close()
			sv.watch = nil
		}
	}
	s.mu.Unlock()
	// The preview port goes first (closed): a held page request ends now, and
	// no connection reaches a server while it stops.
	s.syncPreview()
	s.logf("shutdown: stopping %d server(s)", len(names))
	s.stopAll(names)
	s.persist()
}

// State is the current state, each status derived now.
func (s *Supervisor) State() State {
	s.mu.Lock()
	type row struct {
		name    string
		sv      server
		preview int
	}
	rows := make([]row, 0, len(s.servers))
	for name, sv := range s.servers {
		rows = append(rows, row{name, *sv, s.previewPortLocked(name)})
	}
	st := State{
		Format:      StateFormat,
		Supervisor:  SupervisorInfo{Version: s.cfg.Version, Pid: os.Getpid(), StartedAt: s.startedAt, Formats: Formats, Capabilities: Capabilities},
		Declaration: s.decl,
		Env:         overlayCopy(s.env),
		Servers:     make(map[string]ServerState, len(rows)),
	}
	s.mu.Unlock()
	for _, r := range rows {
		st.Servers[r.name] = s.serverState(r.name, &r.sv, r.preview)
	}
	return st
}

// serverState renders one server; it probes the port of a live group, so it
// runs outside mu. The preview server's activity is read under its own lock.
func (s *Supervisor) serverState(name string, sv *server, preview int) ServerState {
	ss := ServerState{
		Source: sv.source, Desired: sv.desired, StartedAt: sv.startedAt, Exit: sv.exit,
		LogPath: LogPath(s.cfg.StateDir, name), LastRestartReason: sv.restartReason, OutOfMemory: sv.outOfMemory,
		PreviewPort: preview,
	}
	if preview != 0 {
		open := 0
		if sv.preview != nil {
			ss.PreviewLastConnAt, open = sv.preview.read()
			ss.PreviewFraming = sv.preview.readFraming()
		}
		ss.PreviewOpenConns = &open
	}
	if sv.starts > 1 {
		ss.Restarts = sv.starts - 1
	}
	if sv.source == SourceRuntime {
		ss.Command, ss.Cwd, ss.Port, ss.HealthPath = sv.spec.Command, sv.spec.Cwd, sv.spec.Port, sv.spec.HealthPath
	} else if sv.own != nil {
		ss.Command, ss.Cwd, ss.HealthPath, ss.Replaces = sv.own.command, sv.own.cwd, sv.own.healthPath, &sv.own.over
	}
	if sv.g != nil {
		ss.Pid, ss.Pgid, ss.LeaderStart = sv.g.pgid, sv.g.pgid, sv.g.leaderStart
		ss.RssKB = groupRSSKB(sv.g.pgid)
	}
	ss.Status = sv.status()
	if ss.Status == StatusStarting {
		ss.StartPhase = startPhaseOf(sv.starting || sv.g == nil, sv.answered, sv.listenWaitEnded)
	}
	if ss.Status == StatusCrashed {
		ss.RetryPending = sv.retryPending
		if sv.taskLimit != nil {
			now, ok := s.cfg.Tasks()
			if !ok {
				now = *sv.taskLimit
			}
			ss.TaskLimit = &TaskLimit{Max: sv.taskLimit.Max, Current: now.Current}
		}
	}
	return ss
}

// facts are the server's status facts but whether its port accepts now,
// which only a probe answers (status).
func (sv *server) facts() statusFacts {
	return statusFacts{
		desired: sv.desired, starting: sv.starting, live: sv.g != nil, port: sv.spec.Port,
		answered: sv.answered, exited: sv.exit != nil,
	}
}

// status derives the server's status now; it probes the port of a live group
// whose healthPath answered, so it runs outside mu, on a copy.
func (sv *server) status() Status {
	return sv.facts().currentStatus(context.Background())
}

func (f statusFacts) currentStatus(ctx context.Context) Status {
	if f.live && f.port > 0 && f.answered {
		f.accepts = portAccepts(ctx, f.port)
	}
	return deriveStatus(f)
}

// persist writes the state to state.json, all but the preview activity,
// which lives in memory only: a file a new supervisor finds never claims
// connections it does not hold. Every change of the servers' state ends in
// it, so it also wakes the held preview requests (changed).
func (s *Supervisor) persist() {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	st := s.State()
	for name, ss := range st.Servers {
		ss.PreviewLastConnAt, ss.PreviewOpenConns, ss.PreviewFraming = nil, nil, nil
		st.Servers[name] = ss
	}
	if err := writeState(s.cfg.StateDir, st); err != nil {
		s.logf("%v", err)
	}
	s.mu.Lock()
	close(s.changedLocked())
	s.changed = nil
	s.mu.Unlock()
}

// changedLocked is the channel the next change of the servers' state closes.
// Callers hold mu.
func (s *Supervisor) changedLocked() chan struct{} {
	if s.changed == nil {
		s.changed = make(chan struct{})
	}
	return s.changed
}

// Wait waits for the supervisor to finish bringing one server up, or for the
// caller's bound. Facts and the change receipt are captured together so a
// transition cannot be missed; deriving status probes outside the lock.
func (s *Supervisor) Wait(name string, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		s.mu.Lock()
		sv, ok := s.servers[name]
		if !ok {
			s.mu.Unlock()
			return fmt.Errorf("%w: no server named %q", ErrUnknownServer, name)
		}
		snapshot := *sv
		preview := s.previewPortLocked(name)
		changed := s.changedLocked()
		s.mu.Unlock()
		state := s.serverState(name, &snapshot, preview)
		if !startAwaited(state.Status, state.StartPhase, state.RetryPending) {
			return nil
		}
		select {
		case <-changed:
		case <-timer.C:
			return nil
		}
	}
}

// CopySnapshot is the supervisor's transition state for its copy: its
// declared preview server's, or, for a copy whose servers have no port, its
// declared processes' together (copyStatusLocked). StatusCrashed includes a start whose listen wait ended
// without an answer.
type CopySnapshot struct {
	Status Status `json:"status"`
}

// copyStatusLocked is the copy's state from transition facts alone: its
// preview server's when the declaration has one, since that is what its
// address serves; with none, its declared processes' together
// (ProcessesStatus) when none of them has a port, so no address can exist
// for a preview flag to move; else stopped. A server the supervisor knows only
// from its saved state (no command while the declaration cannot be read)
// counts for none. ops.copyServersToWake reads the same servers to start
// on a press: keep the two together.
func (s *Supervisor) copyStatusLocked() Status {
	transition := func(sv *server) Status {
		f := sv.facts()
		f.accepts = f.answered
		status := deriveStatus(f)
		if status == StatusRunning && sv.listenWaitEnded {
			return StatusCrashed
		}
		return status
	}
	if sv := s.servers[s.previewName]; sv != nil {
		return transition(sv)
	}
	var statuses []Status
	for _, sv := range s.servers {
		if sv.source != SourceDeclared || sv.spec.Command == "" {
			continue
		}
		if sv.spec.Port != 0 {
			return StatusStopped
		}
		statuses = append(statuses, transition(sv))
	}
	return ProcessesStatus(statuses)
}

// WaitCopy captures the state and receipt under the same lock. The preview
// state uses transition facts alone. When the caller includes named statuses,
// each receipt also checks those against the same status read as ctl status.
func (s *Supervisor) WaitCopy(ctx context.Context, after Status, afterServers map[string]Status) (CopySnapshot, error) {
	switch after {
	case "", StatusStopped, StatusStarting, StatusRunning, StatusCrashed:
	default:
		return CopySnapshot{}, fmt.Errorf("invalid copy state %q", after)
	}
	for {
		s.mu.Lock()
		status := s.copyStatusLocked()
		if after == "" || status != after || (afterServers != nil && len(s.servers) != len(afterServers)) {
			s.mu.Unlock()
			return CopySnapshot{Status: status}, nil
		}
		changed := s.changedLocked()
		var servers map[string]statusFacts
		if len(afterServers) > 0 {
			servers = make(map[string]statusFacts, len(s.servers))
			for name, sv := range s.servers {
				servers[name] = sv.facts()
			}
		}
		s.mu.Unlock()
		for name, facts := range servers {
			if facts.currentStatus(ctx) != afterServers[name] {
				return CopySnapshot{Status: status}, nil
			}
		}
		select {
		case <-ctx.Done():
			return CopySnapshot{}, fmt.Errorf("copy state wait: %w", ctx.Err())
		case <-changed:
		}
	}
}

// previewView is what the preview port answers for server name now, and the
// channel closed at the next change of the servers' state. It never probes:
// for a live server that answered, the forward's own dial and the reply it
// relays are the probe, and a refused dial or a reply that never came answers
// the page (forward.serve, forward.relay, forward.now). A start past its
// listen wait is final though its process lives: nothing starts it again.
func (s *Supervisor) previewView(name string) (previewView, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := s.changedLocked()
	sv, ok := s.servers[name]
	if !ok {
		return previewView{kind: previewFinal, name: name, status: StatusStopped}, changed
	}
	f := sv.facts()
	f.accepts = true
	v := previewView{name: name, status: deriveStatus(f), exit: sv.exit, healthPath: sv.spec.HealthPath, startedAt: sv.startedAt}
	if sv.starts > 1 {
		v.reason = sv.restartReason
	}
	v.kind = previewAnswer(v.status, sv.retryPending)
	if v.kind == previewForward && sv.g != nil {
		v.silence = &sv.g.preview
	}
	if v.status == StatusRunning && sv.listenWaitEnded {
		v.kind, v.status = previewFinal, StatusStarting
	}
	return v, changed
}

// stableNumber is the container's ZEROPS_StableNumber in env (the last entry
// wins, as for a started process); 0 when it is absent or not a positive
// number.
func stableNumber(env []string) int {
	value := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "ZEROPS_StableNumber="); ok {
			value = v
		}
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 {
		return 0
	}
	return n
}

// Callers hold mu.
func (s *Supervisor) reservesPreviewPort(port int) bool {
	return s.slot > 0 && ReservedPreviewPort(s.previewBase, port)
}

// previewPortLocked is the preview port of server name: previewPortBase plus
// the container's slot when name is the declaration's preview server; 0 when
// there is no base, no slot, another server, or a sum past the port range.
// Callers hold mu.
func (s *Supervisor) previewPortLocked(name string) int {
	if s.previewBase <= 0 || s.slot <= 0 || name != s.previewName {
		return 0
	}
	if port := s.previewBase + s.slot; port <= 65535 {
		return port
	}
	return 0
}

// syncPreview brings the preview forward to what the declaration says: the
// preview server's preview port is forwarded to its port while the
// supervisor runs, whatever the server's status — the forward answers the
// holding page while it is not running (forward_unix.go) — and any other
// forward ends. A forward that cannot listen (its port is busy) is logged and
// the server runs on without one. The forward it ended is waited for — its
// copies, a dial to the server not yet finished — once fwdMu is let go, so
// another sync never waits on it.
func (s *Supervisor) syncPreview() {
	for _, f := range s.syncPreviewLocked() {
		f.wait()
	}
}

// previewWantLocked is the server the preview forward reaches and the port it
// listens on, nil and 0 for none: the declaration's preview server while
// previewForwarded. Callers hold mu.
func (s *Supervisor) previewWantLocked() (*server, int) {
	sv := s.servers[s.previewName]
	if sv == nil {
		return nil, 0
	}
	listen := s.previewPortLocked(s.previewName)
	if !previewForwarded(s.closed, listen, sv.facts()) {
		return nil, 0
	}
	return sv, listen
}

// syncPreviewLocked is syncPreview's work under fwdMu, answering the forwards
// it shut. The listen stays under the lock with the shut: a forward takes the
// one preview port, so two syncs must never both open one, nor open one while
// an ended one still listens there — a shut and a listen return at once,
// unlike the wait that follows a shut.
func (s *Supervisor) syncPreviewLocked() []*forward {
	s.fwdMu.Lock()
	defer s.fwdMu.Unlock()
	s.mu.Lock()
	sv, listen := s.previewWantLocked()
	var stale *forward
	if f := s.fwd; f != nil && (sv == nil || f.name != sv.name || f.listenPort != listen || f.targetPort != sv.spec.Port) {
		stale, s.fwd = f, nil
	}
	open := sv != nil && s.fwd == nil
	var name string
	var target int
	var seen *previewSeen
	if open {
		if sv.preview == nil {
			sv.preview = &previewSeen{}
		}
		name, target, seen = sv.name, sv.spec.Port, sv.preview
	}
	s.mu.Unlock()
	var ended []*forward
	if stale != nil {
		stale.shut()
		ended = append(ended, stale)
	}
	if !open {
		return ended
	}
	f, err := openForward(name, listen, target, seen, func() (previewView, <-chan struct{}) { return s.previewView(name) })
	if err != nil {
		s.logf("preview %s: cannot listen on :%d: %v", name, listen, err)
		return ended
	}
	s.mu.Lock()
	s.fwd = f
	s.mu.Unlock()
	s.logf("preview %s: :%d -> 127.0.0.1:%d", name, listen, target)
	return ended
}
