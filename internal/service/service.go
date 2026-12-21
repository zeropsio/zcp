// Package service provides exec wrappers for container services.
// Each wrapper starts the service as a child process and waits for it,
// forwarding signals so the service can shut down gracefully.
package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/tools"
	"github.com/zeropsio/zcp/internal/update"
	"github.com/zeropsio/zcp/internal/workflow"
)

// ErrMateDisabled is returned by Start("mate") when ZCP_MATE_ENABLED is off. Named
// so a unit that outlived a failed removal (internal/init's disableMate, on a
// real `zsc unit remove` failure) cannot resurrect the server just by still
// existing — every launch re-checks the flag.
var ErrMateDisabled = errors.New("mate is disabled: set ZCP_MATE_ENABLED=1 and re-run `zcp init`")

type execConfig struct {
	binary string   // binary name (resolved via PATH) or an absolute path
	args   []string // argv including argv[0]
	// argsFn, when set, builds argv (argv[0] included) from the RESOLVED
	// binary path at launch time, replacing args. It exists for a service
	// whose command depends on what is installed on this container right now,
	// which a package-level literal cannot know.
	argsFn func(binary string) []string
	// extraEnvFn, when set, returns KEY=VALUE entries merged over the
	// inherited environment. For a service whose configuration is delivered
	// by `zcp init` rather than by the unit's own environment.
	extraEnvFn func() []string
	// tasksMax, when > 0, is the systemd TasksMax raised on this service's
	// unit (zerops@<name>.service) before launch. 0 = leave the default.
	tasksMax int
	// guard, when set, is checked before the binary is even resolved; a
	// non-nil error aborts Start without running anything. Only mate sets one —
	// nginx and vscode always launch.
	guard func() error
	// prepare runs after guard and before the binary is resolved: what the
	// service needs on disk before it starts. A non-nil error aborts Start;
	// the returned watch, when non-nil, follows the started process.
	prepare func() (childWatch, error)
}

// childWatch follows a started service process in its launcher until it
// returns; exited delivers, once the process exited, whether the launcher had
// been asked to stop (systemd signals every process of the unit, so the child
// may end before the relay reaches it). The launcher waits for the watch
// before it exits.
type childWatch func(child *os.Process, exited <-chan bool)

// services returns the exec configuration of every supervised service.
//
// A function, not a package-level map: mate's paths are derived from the service
// user's home (runtime.HomeDir), which a map literal would freeze at package
// init — before a caller (or a test) has had any chance to set HOME.
func services() map[string]execConfig {
	return map[string]execConfig{
		"nginx": {
			binary: "nginx",
			// nginx opens its compiled-in error log before reading nginx.conf.
			// Override that bootstrap destination too, so stale rotated files
			// cannot prevent a journal-logging nginx from starting.
			args: []string{"nginx", "-e", "stderr", "-g", "daemon off;"},
		},
		"vscode": {
			binary: "code-server",
			// code-server lets $PORT override the port in --bind-addr, and only --port beats $PORT.
			// A PORT variable that the user sets on the service would otherwise move code-server off the port nginx proxies to.
			args: []string{"code-server", "--auth", "none", "--bind-addr", "0.0.0.0:8081", "--port", "8081", "--disable-workspace-trust", "/var/www"},
			// code-server + the in-container AI agents (claude/codex/…) it hosts
			// spawn many subprocesses (language servers, terminals, tool calls);
			// the unit's default TasksMax (300 observed live, ~121 used at idle)
			// is exhausted under real use → `fork: Resource temporarily
			// unavailable`. Sized against the CONTAINER's shared pid budget, not in
			// isolation: the top cgroup pids.max is 2000 for ALL units. Capping
			// vscode at 1600 (80%) reserves ~400 for everything else (nginx, sshfs
			// mounts, the zerops supervisor, sshd sessions, the zcp MCP — ~70 at
			// idle) so a runaway code-server can't exhaust the whole container and
			// lock out the SSH/MCP access you'd need to recover. Still ~13× idle.
			tasksMax: 1600,
		},
		// mate (Zerops Mate) — the agent server nginx publishes under
		// mate.BasePath on the container's existing 8080 origin. It runs the
		// bundle its start job installed into the prefix, never `npx`: resolving
		// the package at every container start cost 58 s on an image-fresh
		// container, and it is what a hand-delivered dev build replaces.
		"mate": {
			binary:     mate.BinPath(),
			argsFn:     mate.ServeArgv,
			extraEnvFn: mateExtraEnv,
			guard:      mateGuard,
			prepare:    mateStartJob,
			// The unit's default TasksMax is 300; one software-WebGL Chromium
			// takes 90-150 tasks, so 2-3 agent browsers plus Claude Code exhaust it
			// (fork EAGAIN, agent SIGABRT mid-turn). 1600 fits 6 browsers (~900
			// measured on 2 CPUs) plus agent helpers, and like vscode leaves 400 of
			// the container's shared 2000 pid budget for nginx, sshd and the rest.
			tasksMax: 1600,
		},
	}
}

// mateStorePath is the container's live env store the guard consults. A var so
// a test can point it at a temp file instead of the real root-owned path.
var mateStorePath = mate.LiveEnvStorePath

// mateGuard refuses to start mate when the container says Zerops Mate is off.
//
// It must NOT read this process's own environment alone. `zcp service start
// mate` IS the unit's ExecStart, and a systemd unit inherits almost nothing —
// HOME and PATH — so the service env carrying ZCP_MATE_ENABLED is simply not
// here. That is the same reason mateExtraEnv exists at all. Reading only
// os.Environ alone can refuse every start on a container where mate is
// enabled, crash-looping the unit.
//
// So the flag is resolved from the live env store — the same source a login
// shell is populated from, and the same one this supervisor already merges
// into the child — with this process's own environment as an override for the
// dev loop, where the store may be absent.
func mateGuard() error {
	if mateFlagEnabled(mateStorePath) {
		return nil
	}
	return ErrMateDisabled
}

// mateFlagEnabled answers whether this container has Zerops Mate turned on.
//
// An UNREADABLE store fails OPEN, deliberately: the unit only exists because a
// `zcp init` that saw the flag on created it, and `zcp init` is also what
// removes it when the flag goes off — so on a container whose env store is
// broken, starting is strictly better than crash-looping, and the reconcile on
// the next boot still has the last word.
func mateFlagEnabled(storePath string) bool {
	if runtime.Detect().MateEnabled {
		return true
	}

	store, err := mate.LoadLiveEnv(storePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[zcp] service mate: live env store %s: %v (starting: a registered unit means `zcp init` saw the flag on)\n", storePath, err)
		return true
	}
	for _, line := range store {
		if key, value, ok := strings.Cut(line, "="); ok && key == "ZCP_MATE_ENABLED" {
			return runtime.EnvEnabled(value)
		}
	}
	return false
}

// mateExtraEnv builds mate's process environment: the container's live env store
// (mate.LiveEnvStorePath) over the unit's own inherited environment, then the
// Zerops identity contract `zcp init` wrote (mate.EnvFilePath, the T3CODE_*
// lines) over that. So mate's process environment = the container's live env
// store + the T3CODE_* file, so the agents and `zcp` it spawns see what a
// login shell sees; the store is read at unit start — a change to the
// service env needs `sudo systemctl restart zerops@mate` (or a future re-read).
//
// A missing or unreadable store or env file is reported (non-fatal, on
// stderr) and mate starts anyway: the server falls back to its upstream
// pairing behaviour, which is a diagnosable state. A unit that refuses to
// launch is not.
func mateExtraEnv() []string {
	env := append(mergeMateEnv(mate.LiveEnvStorePath, mate.EnvFilePath()), mate.LaunchEnvLines()...)
	if mateCandidate {
		env = append(env, update.CandidateEnv+"=1")
	}
	return env
}

// mergeMateEnv reads and merges the live env store and the T3CODE_* env file
// from the given paths, so the precedence logic is testable without touching
// the real, root-owned mate.LiveEnvStorePath — tests pass a temp path instead.
// mateExtraEnv is the thin production wrapper that calls this with the real
// constants.
func mergeMateEnv(storePath, envFilePath string) []string {
	store, err := mate.LoadLiveEnv(storePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[zcp] service mate: live env store %s: %v (starting with the process environment only)\n", storePath, err)
	}

	file, err := mate.ParseEnvFile(envFilePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[zcp] service mate: %v (starting without the Zerops environment — re-run `zcp init`)\n", err)
	}

	return mergeEnvLines(store, file)
}

// mergeEnvLines combines KEY=VALUE lines from the live env store with the
// T3CODE_* env file, keeping exactly one line per key. A key present in both
// takes the file's value — mate.env is the more specific, more recently
// written source (rewritten by `zcp init` on every boot); a store-only key
// (including PATH — the unit's own PATH under systemd carries none of the
// container's fuller one) passes through unchanged.
func mergeEnvLines(store, file []string) []string {
	fileKeys := make(map[string]bool, len(file))
	for _, line := range file {
		if key, _, ok := strings.Cut(line, "="); ok {
			fileKeys[key] = true
		}
	}

	merged := make([]string, 0, len(store)+len(file))
	for _, line := range store {
		key, _, ok := strings.Cut(line, "=")
		if ok && fileKeys[key] {
			continue
		}
		merged = append(merged, line)
	}
	return append(merged, file...)
}

// mateCandidate says this launch runs a Mate candidate the updater judges; a zcp candidate carries
// the mark in its inherited environment (execZCPCandidate).
var mateCandidate bool

// execZCPCandidate is the exec rule (design §2.1): the unit's ExecStart is last-good's zcp, which
// becomes the zcp candidate the record judges in this boot, marked ZCP_UPDATE_CANDIDATE. Any other
// record, a later boot or a failed candidate starts last-good, so a restart never resurrects one.
// It returns only when no exec is due or the exec failed.
func execZCPCandidate() error {
	store := update.MateStore()
	rec, err := store.ReadRecord()
	if err != nil {
		return err
	}
	to := update.ExecTarget(rec, update.WhatZCP, update.BootID(), store.LastGood())
	if to == "" {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	bin := store.Binary(to)
	if resolved, err := filepath.EvalSymlinks(self); err == nil && resolved == bin {
		return nil
	}
	fmt.Fprintf(os.Stderr, "[zcp] service mate: zcp candidate %s\n", to)
	env := append(os.Environ(), update.CandidateEnv+"=1")
	return syscall.Exec(bin, append([]string{bin}, os.Args[1:]...), env)
}

// mateStartJob is the Mate unit's start job (docs/spec-mate.md §2.1a): the
// status file and the dev services' git first, then the version to run
// (mate.BeginStart). The returned watch judges whether the launched server
// came up (mate.Start.Judge); one that did not ends this process with it, so
// systemd starts the unit again.
func mateStartJob() (childWatch, error) {
	mateLaunchSetup()
	start, err := mate.BeginStart(func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "[zcp] service mate: "+format+"\n", args...)
	})
	if err != nil {
		return nil, fmt.Errorf("start mate: %w", err)
	}
	mateCandidate = start.Candidate()
	return func(child *os.Process, exited <-chan bool) {
		if err := start.Judge(child, exited); err != nil {
			fmt.Fprintf(os.Stderr, "[zcp] service mate: %v\n", err)
			return
		}
		fmt.Fprintf(os.Stderr, "[zcp] service mate: mate %s is up\n", start.Version())
	}, nil
}

// mateLaunchSetup writes the status file the server reads (ZCP_STATUS_FILE,
// mate.LaunchEnvLines), starts the one watch of the Mate's state
// (tools.ShareMateState) whose reads keep the wired dev services' git on the
// Mate's HQ (tools.KeepMateDevGit) and take Preview builds
// (tools.KeepMatePreviewBuild) and run the preview pass
// (tools.KeepMatePreviews), wakes the dev pools when a turn starts
// (tools.KeepMatePools), replaces the runs value beside the launch
// (tools.PublishMateRunsAtBoot) and takes the stand-up's bounded first look
// (tools.StandupAtBoot) beside it: where a pooled part has no build, the verdict says
// building before the server launches, so the server never reads a pooled
// tier without one; the run itself goes on beside the server. The Mate's key
// and project come from the live env store, as the guard's flag does: a unit's
// own environment carries neither. A restart cut short finds what the keeping
// and the run left by looking.
func mateLaunchSetup() {
	// The release starting here moves zcp's pair records before anything reads them (spec-mate §2.8a.4).
	if err := workflow.MigrateServiceMetas(runtime.ContainerStateDir); err != nil {
		fmt.Fprintf(os.Stderr, "[zcp] service mate: %v\n", err)
	}
	// The goroutines read the store path taken here, never the var: it is the
	// launch's, and it outlives it.
	store := mateStorePath
	path := mate.DefaultStatusFilePath()
	if err := mate.MarkLaunch(path, time.Now()); err != nil {
		fmt.Fprintf(os.Stderr, "[zcp] service mate: %v\n", err)
	}
	env := func() func(string) string { return mate.LiveLookup(store) }
	// The release's move of older leases and pools runs beside the launch:
	// its writes are the platform's processes, and nothing waits on them.
	go migrateAtMateStart(env)
	devGitShared, previewReads, passShared, recipeReads, codeMainReads := make(chan hq.MateRead, 1), make(chan hq.MateRead, 1), make(chan hq.MateRead, 1), make(chan hq.MateRead, 1), make(chan hq.MateRead, 1)
	go shareMateState(env, devGitShared, previewReads, passShared, recipeReads, codeMainReads)
	// The dev git observer and the preview pass judge their last read again
	// each time a main's preview moves and at a merged change's bound: its
	// copies and previews wait for main to run it (tools.WakeMergedWaits).
	devGitAgain, passAgain := make(chan struct{}, 1), make(chan struct{}, 1)
	mainMoved := func() {
		for _, again := range []chan struct{}{devGitAgain, passAgain} {
			select {
			case again <- struct{}{}:
			default:
			}
		}
	}
	devGitReads, passReads := make(chan hq.MateRead, 1), make(chan hq.MateRead, 1)
	go tools.ReadAgainOn(context.Background(), devGitShared, devGitAgain, devGitReads)
	go tools.ReadAgainOn(context.Background(), passShared, passAgain, passReads)
	tools.WakeMergedWaits(mainMoved)
	go keepStandupOnRecipeMerge(env, recipeReads, path)
	go keepRecipeOnCodeMain(env, codeMainReads)
	go keepMateDevGit(env, devGitReads)
	mains := tools.NewPreviewMains()
	go keepMatePreviews(env, passReads, mains)
	go keepMatePools(env)
	go keepMateCopies(env, path)
	standupDone := make(chan struct{}, 1)
	go keepMatePreviewBuild(env, previewReads, standupDone, mains)
	runsSet := make(chan struct{})
	replaceRuns := bootRuns
	go func() {
		defer close(runsSet)
		replaceRuns(env, path)
	}()
	run := standupFirstLook(env, path)
	// The server launches beside the runs' replacement, a set of Zerops reads that took 4-12 s
	// while a whole fleet restarted for one release: it relays the status file on each change.
	// The stand-up's run still follows the replacement, so its own publishes come after it.
	go func() {
		<-runsSet
		if run != nil {
			standupRun(run)
			standupDone <- struct{}{}
		}
	}()
}

// migrateAtMateStart isolates the release's move (tools.MigrateAtMateStart)
// from the supervised server.
func migrateAtMateStart(env func() func(string) string) {
	defer func() {
		if r := recover(); r != nil {
			logMate(fmt.Sprintf("the release's move at start stopped: %v", r))
		}
	}()
	tools.MigrateAtMateStart(context.Background(), env, runtime.ContainerStateDir, logMate)
}

// bootRuns is mateBootRuns; a var so a test can hold the replacement.
var bootRuns = mateBootRuns

// mateBootRuns replaces the runs value the previous launch left, isolated
// from the supervised server.
func mateBootRuns(env func() func(string) string, statusPath string) {
	defer func() {
		if r := recover(); r != nil {
			logMate(fmt.Sprintf("the runs at boot stopped: %v", r))
		}
	}()
	tools.PublishMateRunsAtBoot(context.Background(), env, runtime.ContainerStateDir, statusPath, logMate)
}

// keepMatePreviews isolates the preview pass from the supervised server.
func keepMatePreviews(env func() func(string) string, stateRead <-chan hq.MateRead, mains *tools.PreviewMains) {
	defer func() {
		if r := recover(); r != nil {
			logHQ(fmt.Sprintf("the preview pass stopped: %v", r))
		}
	}()
	tools.KeepMatePreviews(context.Background(), env, stateRead, mains, logHQ)
}

// keepMatePools isolates the dev pools' wake on a turn from the supervised
// server.
func keepMatePools(env func() func(string) string) {
	defer func() {
		if r := recover(); r != nil {
			logHQ(fmt.Sprintf("the dev pools' wake on a turn stopped: %v", r))
		}
	}()
	tools.KeepMatePools(context.Background(), env, logHQ)
}

// keepMateCopies isolates the copy observer from the supervised Mate server.
func keepMateCopies(env func() func(string) string, statusPath string) {
	defer func() {
		if recover() != nil {
			logMate("copy observer stopped unexpectedly")
		}
	}()
	tools.KeepMateCopies(context.Background(), env, statusPath, logMate)
}

// shareMateState isolates the one watch of the Mate's state from the
// supervised server; its readers close when it stops.
func shareMateState(env func() func(string) string, readers ...chan hq.MateRead) {
	defer func() {
		if r := recover(); r != nil {
			logHQ(fmt.Sprintf("the Mate's state watch stopped: %v", r))
		}
	}()
	tools.ShareMateState(context.Background(), env, logHQ, readers...)
}

// keepMatePreviewBuild isolates the Preview observer from the supervised server.
func keepMatePreviewBuild(env func() func(string) string, stateRead <-chan hq.MateRead, standupDone <-chan struct{}, mains *tools.PreviewMains) {
	defer func() {
		if r := recover(); r != nil {
			logHQ(fmt.Sprintf("Preview build observer stopped: %v", r))
		}
	}()
	tools.KeepMatePreviewBuild(context.Background(), env, stateRead, standupDone, mains, logHQ)
}

// keepMateDevGit runs tools.KeepMateDevGit for as long as this process
// does. A panic in it stops only the keeping, said on stderr: this process
// supervises the Mate's server, which must outlive it.
func keepMateDevGit(env func() func(string) string, stateRead <-chan hq.MateRead) {
	defer func() {
		if r := recover(); r != nil {
			logHQ(fmt.Sprintf("keeping the dev services' git stopped: %v", r))
		}
	}()
	tools.KeepMateDevGit(context.Background(), env, stateRead, logHQ)
}

// keepStandupOnRecipeMerge runs the stand-up each time the recipe
// repository's main moves (tools.KeepStandupOnRecipeMerge): its first look
// and its run, as at the start. A panic in it stops only that, said on
// stderr: this process supervises the Mate's server, which must outlive it.
func keepStandupOnRecipeMerge(env func() func(string) string, stateRead <-chan hq.MateRead, statusPath string) {
	defer func() {
		if r := recover(); r != nil {
			logMate(fmt.Sprintf("the stand-up on the recipe's merges stopped: %v", r))
		}
	}()
	tools.KeepStandupOnRecipeMerge(context.Background(), stateRead, func() {
		if run := standupFirstLook(env, statusPath); run != nil {
			standupRun(run)
		}
	})
}

// keepRecipeOnCodeMain proposes the group's first recipe when a code
// repository's main moves while the recipe repository has none
// (tools.KeepRecipeOnCodeMain). A panic in it stops only that, said on
// stderr: this process supervises the Mate's server, which must outlive it.
func keepRecipeOnCodeMain(env func() func(string) string, stateRead <-chan hq.MateRead) {
	defer func() {
		if r := recover(); r != nil {
			logMate(fmt.Sprintf("the recipe on main's moves stopped: %v", r))
		}
	}()
	tools.KeepRecipeOnCodeMain(context.Background(), env, stateRead, logMate)
}

// standupFirstLook takes tools.StandupAtBoot's bounded first look and hands
// back the run, nil when there is none. A panic in it ends only the stand-up,
// said on stderr: this process supervises the Mate's server, which must
// outlive it.
func standupFirstLook(env func() func(string) string, statusPath string) (run func()) {
	defer func() {
		if r := recover(); r != nil {
			logMate(fmt.Sprintf("the stand-up at boot stopped: %v", r))
			run = nil
		}
	}()
	return tools.StandupAtBoot(context.Background(), env, statusPath, logMate)
}

// standupRun runs the stand-up's run beside the server; a panic in it stops
// only the stand-up, as in standupFirstLook.
func standupRun(run func()) {
	defer func() {
		if r := recover(); r != nil {
			logMate(fmt.Sprintf("the stand-up at boot stopped: %v", r))
		}
	}()
	run()
}

func logMate(line string) { fmt.Fprintf(os.Stderr, "[zcp] service mate: %s\n", line) }

func logHQ(line string) { fmt.Fprintf(os.Stderr, "[zcp] hq: %s\n", line) }

// runFunc starts a service and waits for it to exit. Tests override this.
var runFunc = runCommand

// SetMateStorePath / ResetMateStorePath point the guard's live-env-store lookup at
// a test file instead of the real root-owned path.
func SetMateStorePath(path string) { mateStorePath = path }
func ResetMateStorePath()          { mateStorePath = mate.LiveEnvStorePath }

// SetRunFunc overrides the run function for testing.
func SetRunFunc(fn func(binary string, args, extraEnv []string) error) {
	runFunc = func(binary string, args, extraEnv []string, _ childWatch) error { return fn(binary, args, extraEnv) }
}

// ResetRunFunc restores the default run function.
func ResetRunFunc() { runFunc = runCommand }

// tuneFunc raises a systemd unit's TasksMax. Tests override this.
var tuneFunc = systemdSetTasksMax

// SetTuneFunc overrides the TasksMax tuner for testing. There is deliberately
// no reset: the package's tests restore an inert tuner, never the real one
// that shells out to sudo.
func SetTuneFunc(fn func(string, int) error) { tuneFunc = fn }

// Start runs the named service as a child process and blocks until it exits.
// Signals (SIGINT, SIGTERM) are forwarded to the child; the Mate's SIGHUP is
// zcp's own reload (reloadable).
func Start(name string) error {
	all := services()
	cfg, ok := all[name]
	if !ok {
		return fmt.Errorf("unknown service %q (available: %s)", name, strings.Join(sortedNames(all), ", "))
	}

	if cfg.guard != nil {
		if err := cfg.guard(); err != nil {
			return err
		}
	}
	if name == mate.UnitName {
		if server, ok := adoptedServer(); ok {
			return superviseAdopted(server)
		}
		if err := execZCPCandidate(); err != nil {
			fmt.Fprintf(os.Stderr, "[zcp] service mate: %v; starting with this zcp\n", err)
		}
		release, err := hq.LockMateState(hq.MateStateLockPath())
		if err != nil {
			return fmt.Errorf("start mate: %w", err)
		}
		defer release()
	}

	var watch childWatch
	if cfg.prepare != nil {
		var err error
		if watch, err = cfg.prepare(); err != nil {
			return err
		}
	}
	if name == mate.UnitName {
		watch = reloadable(watch)
	}

	// Raise the systemd unit's TasksMax before launching. `zcp service start
	// <name>` is the ExecStart of zerops@<name>.service, so this tunes the
	// launcher's OWN unit; `set-property --runtime` does not survive a restart,
	// hence re-applying on every start. Non-fatal: a tuning failure (not under
	// systemd, no sudo, missing unit) must never block the service.
	if cfg.tasksMax > 0 {
		unit := fmt.Sprintf("zerops@%s.service", name)
		if err := tuneFunc(unit, cfg.tasksMax); err != nil {
			fmt.Fprintf(os.Stderr, "[zcp] service %s: TasksMax tune failed (non-fatal): %v\n", name, err)
		} else {
			fmt.Fprintf(os.Stderr, "[zcp] service %s: raised %s TasksMax=%d\n", name, unit, cfg.tasksMax)
		}
	}

	binary, err := exec.LookPath(cfg.binary)
	if err != nil {
		return fmt.Errorf("find %s: %w", cfg.binary, err)
	}

	args := cfg.args
	if cfg.argsFn != nil {
		args = cfg.argsFn(binary)
	}
	var extraEnv []string
	if cfg.extraEnvFn != nil {
		extraEnv = cfg.extraEnvFn()
	}

	fmt.Fprintf(os.Stderr, "[zcp] service %s: resolved %s → %s\n", name, cfg.binary, binary)
	fmt.Fprintf(os.Stderr, "[zcp] service %s: args=%v\n", name, args)

	err = runFunc(binary, args, extraEnv, watch)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[zcp] service %s: exited with error: %v\n", name, err)
	} else {
		fmt.Fprintf(os.Stderr, "[zcp] service %s: exited cleanly\n", name)
	}
	return err
}

// runCommand starts a child process and waits for it. Every SIGINT/SIGTERM
// zcp receives is relayed to the child, which shuts down through its own
// handler (a Mate closes its sockets and stores, nginx and code-server
// theirs); zcp never escalates. The stop deadline belongs to the unit:
// systemd's TimeoutStopSec, then SIGKILL of the whole cgroup.
func runCommand(binary string, args, extraEnv []string, watch childWatch) error {
	// Registered before Start, so a stop arriving during the launch is held
	// for the child instead of ending zcp by the default action.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)

	// A context that never cancels: ending the child is the relayed signal's job alone.
	cmd := exec.CommandContext(context.Background(), binary, args[1:]...) //nolint:gosec // binary is resolved from a hardcoded service map via LookPath
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	// extraEnv last: a later entry wins in exec's environment, so what `zcp
	// init` resolved for this container overrides whatever the unit inherited.
	cmd.Env = append(os.Environ(), extraEnv...)

	fmt.Fprintf(os.Stderr, "[zcp] exec: %s %v (pid will follow)\n", binary, args[1:])

	if err := cmd.Start(); err != nil {
		signal.Stop(signals)
		return fmt.Errorf("start: %w", err)
	}
	fmt.Fprintf(os.Stderr, "[zcp] started pid %d\n", cmd.Process.Pid)
	return superviseChild(binary, args[0], cmd.Process, signals, watch)
}

// superviseChild relays signals to the child, runs its watch and waits for it to end; the child is
// one runCommand started or one a reloaded zcp adopted (superviseAdopted). signals is closed here.
func superviseChild(binary, name string, child *os.Process, signals chan os.Signal, watch childWatch) error {
	relayed := make(chan [2]bool, 1)
	go func() {
		received, sent := relaySignals(signals, child)
		relayed <- [2]bool{received, sent}
	}()
	exited := make(chan bool, 1)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		if watch != nil {
			watch(child, exited)
		}
	}()
	state, err := child.Wait()
	signal.Stop(signals)
	close(signals)
	stop := <-relayed
	stopRelayed := stop[1]
	exited <- stop[0]
	close(exited)
	<-watched
	if err != nil {
		return fmt.Errorf("%s: wait: %w", name, err)
	}
	if !state.Success() {
		fmt.Fprintf(os.Stderr, "[zcp] pid %d exited: code=%d state=%s\n", child.Pid, state.ExitCode(), state)
		// Mate's interruption-only Effect shutdown exits 130, including on SIGTERM.
		// After a requested stop, inactive is right regardless of the signal's source.
		if binary == mate.BinPath() && stopRelayed && state.ExitCode() == 130 {
			return nil
		}
		return fmt.Errorf("%s exited: %w", name, &exec.ExitError{ProcessState: state})
	}
	return nil
}

// relaySignals sends each signal zcp receives to the child until the channel
// closes after the child exited. It reports whether a signal arrived and
// whether one was sent.
func relaySignals(signals <-chan os.Signal, child *os.Process) (received, relayed bool) {
	for sig := range signals {
		received = true
		if err := child.Signal(sig); err != nil {
			if !errors.Is(err, os.ErrProcessDone) {
				fmt.Fprintf(os.Stderr, "[zcp] relay %v to pid %d: %v\n", sig, child.Pid, err)
			}
			continue
		}
		relayed = true
		fmt.Fprintf(os.Stderr, "[zcp] relayed %v to pid %d\n", sig, child.Pid)
	}
	return received, relayed
}

// systemdSetTasksMax raises a unit's TasksMax via `systemctl set-property
// --runtime`, which applies live to the cgroup (kernel-enforced pids.max)
// without persisting to /etc/systemd — it is re-applied on every Start.
// Verified live on a Zerops container: set-property moves the unit's
// TasksMax + the cgroup's pids.max in lockstep.
func systemdSetTasksMax(unit string, tasksMax int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	//nolint:gosec // args are derived from the hardcoded service map (unit name + int)
	cmd := exec.CommandContext(ctx, "sudo", "systemctl", "set-property", "--runtime", unit, fmt.Sprintf("TasksMax=%d", tasksMax))
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// List returns the names of all available services.
func List() []string { return sortedNames(services()) }

// sortedNames keeps every name listing (List, the unknown-service error)
// stable — map iteration order is not.
func sortedNames(all map[string]execConfig) []string {
	names := make([]string, 0, len(all))
	for name := range all {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
