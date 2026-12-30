package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/zeropsio/zcp/cmd/zcp/analyze"
	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/content"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/httpc"
	zcpinit "github.com/zeropsio/zcp/internal/init"
	"github.com/zeropsio/zcp/internal/knowledge"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/platform/watch"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/server"
	"github.com/zeropsio/zcp/internal/service"
	"github.com/zeropsio/zcp/internal/telemetry"
	"github.com/zeropsio/zcp/internal/telemetry/wire"
	"github.com/zeropsio/zcp/internal/update"
)

// telemetryShutdownTimeout is the fresh flush context both CLI one-shots and
// MCP serve-mode shutdown use before the process's single exit point
// returns (spec-telemetry.md §5.5).
const telemetryShutdownTimeout = 750 * time.Millisecond

func main() {
	// main() is the ONLY caller of os.Exit — run() always returns a code
	// instead of calling os.Exit/log.Fatal directly, so telemetry always
	// gets a chance to flush before the process terminates (spec-telemetry.md
	// §5.5).
	os.Exit(run(os.Args[1:]))
}

// run is the single entry point for both CLI subcommand dispatch and MCP
// server mode. No arguments or a first argument `serve` start runServe
// (telemetry: session_start/session_end); a recognized verb routes to runCLI
// (telemetry: one cli_command event, spec §5.5), except the Mate's where,
// inventory, node-heap and preview requests, whose stdout must remain one JSON answer,
// and visitor, whose stdout is a person's terminal.
// Any other first argument is
// refused with exit 2 before telemetry, the crash log or any credential, so a
// launcher calling a verb this release does not know fails instead of
// starting a server.
func run(args []string) int {
	if isHQGit(args) {
		return runHQGit(args[2:])
	}
	if isHQGitCredential(args) {
		return runHQGitCredential(args[2:], os.Stdin, os.Stdout, os.Stderr, mate.HQIdentity(mate.LiveLookup(mate.LiveEnvStorePath)), httpc.ByContext())
	}
	if isGit(args) {
		return runGit(args[1:])
	}
	if isRun(args) {
		return runRun(args[1:])
	}
	if isWith(args) {
		return runWith(args[1:])
	}
	if len(args) == 0 || args[0] == serveVerb {
		return runServe()
	}
	if dispatch, ok := cliDispatch()[args[0]]; ok {
		// The Mate consumes these answers as one JSON document; visitor prints one line.
		if args[0] == "where" || args[0] == tierRepairVerb || args[0] == "preview" || args[0] == inventoryVerb || args[0] == nodeHeapVerb || args[0] == "links" || args[0] == visitorVerb {
			return dispatch(args[1:], telemetry.Config{})
		}
		return runCLI(args, dispatch)
	}
	fmt.Fprintf(os.Stderr, "zcp: unknown command %q\n", args[0])
	printUsage(os.Stderr)
	return 2
}

// serveVerb names the MCP server on stdio. It stays out of cliDispatch: a
// server mode is not a CLI one-shot, and telemetry disclosure writes to the
// MCP stream.
const serveVerb = "serve"

// cliDispatch is the single source of truth for first-level CLI verbs: a
// first argument absent from this map and other than serve is refused by
// run(). Built fresh per call (run() invokes it at most
// once per process) rather than as a package-level var, to stay clear of
// any global-mutable-state ambiguity — the map itself is never mutated
// after construction either way.
func cliDispatch() map[string]func(rest []string, cfg telemetry.Config) int {
	return map[string]func(rest []string, cfg telemetry.Config) int{
		"init":         func(rest []string, _ telemetry.Config) int { return runInitCmd(rest) },
		"service":      func(rest []string, _ telemetry.Config) int { return runServiceCmd(rest) },
		"version":      func(_ []string, _ telemetry.Config) int { printVersion(); return 0 },
		"--version":    func(_ []string, _ telemetry.Config) int { printVersion(); return 0 },
		"-v":           func(_ []string, _ telemetry.Config) int { printVersion(); return 0 },
		helpVerb:       func(_ []string, _ telemetry.Config) int { printUsage(os.Stdout); return 0 },
		"--help":       func(_ []string, _ telemetry.Config) int { printUsage(os.Stdout); return 0 },
		"-h":           func(_ []string, _ telemetry.Config) int { printUsage(os.Stdout); return 0 },
		"update":       func(rest []string, _ telemetry.Config) int { return runUpdate(rest) },
		"mate":         func(rest []string, _ telemetry.Config) int { return runMateCmd(rest) },
		"hq":           func(rest []string, _ telemetry.Config) int { return runHQCmd(rest) },
		"lease":        func(rest []string, _ telemetry.Config) int { return runLeaseCmd(rest, os.Stdout, resolveLiveLeaseDeps) },
		"where":        func(rest []string, _ telemetry.Config) int { return runWhereCmd(rest) },
		"ask":          func(rest []string, _ telemetry.Config) int { return runAskCmd(rest, os.Stdout, liveAskDeps) },
		"origin":       func(rest []string, _ telemetry.Config) int { return runOriginCmd(rest, os.Stdout, liveOriginStateDir) },
		"repo":         func(rest []string, _ telemetry.Config) int { return runRepoCmd(rest) },
		tierRepairVerb: func(rest []string, _ telemetry.Config) int { return runTierRepairCmd(rest) },
		"links": func(rest []string, _ telemetry.Config) int {
			cwd, _ := os.Getwd() // an unknown folder finds no checkout and says so
			return runLinksCmd(rest, os.Stdout, os.Stderr, cwd, time.Now())
		},
		"work":         func(rest []string, _ telemetry.Config) int { return runWorkCmd(rest) },
		"cross-loader": func(rest []string, _ telemetry.Config) int { return runCrossLoader(rest) },
		inventoryVerb: func(rest []string, _ telemetry.Config) int {
			return runInventoryCmd(rest)
		},
		nodeHeapVerb: func(rest []string, _ telemetry.Config) int {
			return runNodeHeapCmd(rest, os.Stdout, resolveInitLeaseDeps)
		},
		visitorVerb: func(rest []string, _ telemetry.Config) int {
			return runVisitorCmd(rest, os.Stdout, liveVisitorDeps())
		},
		"preview":      func(rest []string, _ telemetry.Config) int { return runPreviewCmd(rest) },
		"capabilities": func(rest []string, _ telemetry.Config) int { return runCapabilitiesCmd(rest, os.Stdout) },
		"selfcheck": func(rest []string, _ telemetry.Config) int {
			return runSelfcheckCmd(rest, os.Stderr, liveSelfcheckDeps())
		},
		"self": func(rest []string, _ telemetry.Config) int {
			return runSelfCmd(rest, os.Stdout, mate.LiveLookup(mate.LiveEnvStorePath))
		},
		"eval": func(rest []string, _ telemetry.Config) int {
			// Preserve main's capture-scoped eval path: try the scoped-capture
			// wrapper first, fall through to plain runEval when not handled.
			if handled, exitCode := runEvalWithOptionalScopedCapture(rest); handled {
				return exitCode
			}
			return runEval(rest)
		},
		"catalog":   func(rest []string, _ telemetry.Config) int { return runCatalog(rest) },
		"schema":    func(rest []string, _ telemetry.Config) int { return runSchema(rest) },
		"sync":      func(rest []string, _ telemetry.Config) int { return runSync(rest) },
		"analyze":   func(rest []string, _ telemetry.Config) int { return analyze.Run(rest) },
		"capture":   func(rest []string, _ telemetry.Config) int { return runCapture(rest) },
		"agent":     func(rest []string, _ telemetry.Config) int { runAgent(rest); return 0 },
		"skills":    func(rest []string, _ telemetry.Config) int { return runSkills(rest) },
		"studio":    func(rest []string, _ telemetry.Config) int { runStudio(rest); return 0 },
		"telemetry": runTelemetryCmd,
	}
}

// runCLI resolves telemetry once (disclosure → stdout, spec §3.3), runs the
// matched subcommand, emits exactly one cli_command event (spec §4.2), and
// flushes before returning the exit code (spec §5.5 "CLI one-shots ...
// flushed before the single exit point returns").
func runCLI(args []string, dispatch func([]string, telemetry.Config) int) int {
	home, _ := os.UserHomeDir()
	cfg := telemetry.Resolve(os.Getenv, home, server.Version, wireRuntimeEnv(runtime.Detect()), os.Stdout)
	tc := telemetry.New(cfg)

	start := time.Now()
	code := dispatch(args[1:], cfg)
	emitCLICommand(tc, args, start, code == 0)

	ctx, cancel := context.WithTimeout(context.Background(), telemetryShutdownTimeout)
	defer cancel()
	_ = tc.Shutdown(ctx)

	return code
}

// runInitCmd implements `zcp init [nginx|sshfs] [--guided] [--vscode]`. args is
// everything after "init" (mirrors the original inline switch exactly:
// identical stderr messages + exit codes, log.Fatalf converted to
// log.Printf + return 1).
func runInitCmd(args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "nginx":
			if _, code, done := commandFlags("usage: zcp init nginx", args[1:]); done {
				return code
			}
			if err := zcpinit.RunNginx(); err != nil {
				log.Printf("init nginx: %v", err)
				return 1
			}
			return 0
		case "sshfs":
			if _, code, done := commandFlags("usage: zcp init sshfs", args[1:]); done {
				return code
			}
			if err := zcpinit.RunSSHFS(initOptions()...); err != nil {
				log.Printf("init sshfs: %v", err)
				return 1
			}
			return 0
		}
	}
	flags, code, done := commandFlags("usage: zcp init [nginx|sshfs] [--guided] [--vscode]", args, "--guided", "--vscode")
	if done {
		return code
	}
	rt := runtime.Detect()
	opts := initOptions()
	// A container with no Mate yet gets the release loader this zcp carries (loader design section 8);
	// one that holds today's Mate crosses on today's updater's tick, which init starts now (nudgeTick).
	if rt.InContainer && rt.MateEnabled && !loaderCrossed() {
		born, err := birthWithIdentity(rt, zcpinit.WriteMateEnv, birthLoader)
		switch {
		case born:
			opts = append(opts, zcpinit.WithLoaderBorn())
		case err != nil:
			fmt.Fprintf(os.Stderr, "  ! release loader: %v\n    (continuing — the next container start installs it again)\n", err)
			opts = append(opts, zcpinit.WithLoaderBirthFailed())
		default:
			nudgeTick("init", liveSelfCrossDeps(), os.Stderr)
		}
	}
	// Ahead of the steps, so an init that fails still retires them.
	retireDevServerKeeperAtBoot(context.Background(), rt, platform.NewSystemUnits(), os.Stderr)
	// `--guided` is a user-only flag: record the local per-project
	// preference (.zcp marker) before setup reads it. Present → guided
	// mode ON; absent → plain `zcp init` turns it OFF (clean tree).
	// Authoring never gets guided.
	guided := flags["--guided"] && !rt.Authoring
	if err := content.SetGuided(".", guided); err != nil {
		log.Printf("init: record guided preference: %v", err)
		return 1
	}
	if err := zcpinit.Run(".", rt, opts...); err != nil {
		log.Printf("init: %v", err)
		return 1
	}
	endDeadCaptureAtBoot(context.Background(), rt, os.Stderr)
	// `--vscode` installs the Zerops Studio (Managed Data) extension after
	// the standard init (main's init behavior). InstallVSCodeStudio
	// dispatches on rt.
	if flags["--vscode"] {
		if err := zcpinit.InstallVSCodeStudio(rt); err != nil {
			log.Printf("init --vscode: %v", err)
			return 1
		}
	}
	return 0
}

// runServiceCmd implements `zcp service start <nginx|vscode>`. args is
// everything after "service".
func runServiceCmd(args []string) int {
	const usage = "usage: zcp service start <nginx|vscode>"
	if slices.ContainsFunc(args, isHelpArg) {
		fmt.Fprintln(os.Stdout, usage)
		return 0
	}
	if len(args) != 2 || args[0] != "start" {
		log.Print(usage)
		return 1
	}
	if args[1] == mate.UnitName && loaderCrossed() {
		return wakeLoader("service start mate")
	}
	if err := service.Start(args[1]); err != nil {
		log.Printf("service start: %v", err)
		return 1
	}
	return 0
}

// helpVerb asks zcp for its commands.
const helpVerb = "help"

// printUsage names serve and every first-level verb, so `zcp help` answers
// instead of starting serve mode.
func printUsage(w io.Writer) {
	verbs := make([]string, 0, len(cliDispatch()))
	for verb := range cliDispatch() {
		if !strings.HasPrefix(verb, "-") && verb != helpVerb {
			verbs = append(verbs, verb)
		}
	}
	sort.Strings(verbs)
	fmt.Fprintln(w, "usage: zcp <command> [args]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "  "+serveVerb)
	fmt.Fprintln(w, "    the MCP server on stdio, which an agent starts")
	for _, verb := range verbs {
		fmt.Fprintf(w, "  %s\n", verb)
	}
}

func printVersion() {
	fmt.Fprintf(os.Stdout, "zcp %s (%s, %s)\n", server.Version, server.Commit, server.Built)
}

func runUpdate(args []string) int {
	if len(args) == 1 && args[0] == runVerbName {
		if loaderCrossed() {
			return wakeLoader("update run")
		}
		if selfCross(liveSelfCrossDeps(), os.Stderr) {
			return 0
		}
		return 1
	}
	if loaderCrossed() {
		req, a, err := loaderZCPUpdate(args)
		if err != nil {
			fmt.Fprintf(os.Stderr, "update: %v\nusage: zcp update [--wait] [--request <id>] [vX.Y.Z | <dev zcp binary>]\n", err)
			return 2
		}
		return submitLoaderRequest(req, a.flags["--wait"], false, os.Stdout)
	}
	if update.MateStore().Crossed() {
		return crossOrRefuse("update")
	}
	if _, code, done := commandFlags("usage: zcp update", args); done {
		return code
	}
	if runtime.DetectFrom(mate.LiveLookup(mate.LiveEnvStorePath)).MateEnabled {
		fmt.Fprintln(os.Stderr, "update: in a Mate container zcp never replaces its own binary; its updater does (zcp mate status)")
		return 1
	}
	ctx := context.Background()

	fmt.Fprintln(os.Stderr, "Checking for updates...")
	checker := update.NewChecker(server.Version)
	info, err := checker.Check(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Update check failed: %v\n", err)
		return 1
	}
	if !info.Available {
		fmt.Fprintf(os.Stderr, "Already up to date (%s).\n", server.Version)
		return 0
	}

	fmt.Fprintf(os.Stderr, "Update available: %s → %s\n", info.CurrentVersion, info.LatestVersion)
	fmt.Fprintln(os.Stderr, "Downloading...")

	binary, err := os.Executable()
	if err != nil {
		log.Printf("resolve executable: %v", err)
		return 1
	}

	if err := checker.Take(ctx, info, binary); err != nil {
		log.Printf("update: %v", err)
		return 1
	}

	fmt.Fprintln(os.Stderr, "Updated successfully. Restart ZCP to use the new version.")
	return 0
}

// logStartup names the build once as serving starts, on stderr — the log a
// Mate's container and an MCP client keep — so which zcp ran is read there
// rather than guessed from the release it should have been.
func logStartup(w io.Writer, version, commit, built string) {
	fmt.Fprintf(w, "zcp %s (%s, %s) serving, pid %d\n", version, commit, built, os.Getpid())
}

// setupCrashLog opens ~/.zcp/serve.log for append, creating the directory if
// needed. Returns nil if the log cannot be created (non-fatal).
func setupCrashLog() io.WriteCloser {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	dir := filepath.Join(home, ".zcp")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(dir, "serve.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil
	}
	fmt.Fprintf(f, "[%s] zcp serve started (version=%s, pid=%d)\n",
		time.Now().Format(time.RFC3339), server.Version, os.Getpid())
	return f
}

// logShutdown writes a categorized shutdown reason to the crash log and, if
// tel is non-nil, emits the session_end event (spec §5.5): uptime →
// duration_ms, shutdown reason enum → dims[shutdown_reason], dropped is the
// caller's already-read Client.DroppedCount() (spec §5.1/§5.2 cumulative
// count). Categories: client disconnected (stdin EOF), signal (SIGINT/
// SIGTERM), stdin closed, broken pipe, or error with details.
func logShutdown(f io.WriteCloser, err error, startedAt time.Time, srv *server.Server, tel telemetry.Emitter, dropped int64) {
	ts := time.Now().Format(time.RFC3339)
	pid := os.Getpid()
	uptime := time.Since(startedAt).Truncate(time.Second)

	var calls int64
	if srv != nil {
		calls = srv.CallCount()
	}

	var reason, shutdownReason string
	switch {
	case err == nil:
		reason, shutdownReason = "client disconnected", wire.ShutdownClientDisconnect
	case errors.Is(err, context.Canceled):
		reason, shutdownReason = "signal", wire.ShutdownSignal
	case errors.Is(err, io.EOF):
		reason, shutdownReason = "stdin closed", wire.ShutdownStdinClosed
	case errors.Is(err, syscall.EPIPE):
		reason, shutdownReason = "broken pipe", wire.ShutdownBrokenPipe
	default:
		reason, shutdownReason = fmt.Sprintf("error: %v", err), wire.ShutdownError
	}

	if tel != nil {
		tel.Emit(wire.Event{
			EventType:    wire.EventSessionEnd,
			DurationMs:   time.Since(startedAt).Milliseconds(),
			Dims:         map[string]string{wire.DimShutdownReason: shutdownReason},
			DroppedCount: dropped,
		})
	}

	if f == nil {
		return
	}
	defer f.Close()

	fmt.Fprintf(f, "[%s] shutdown: %s (pid=%d, uptime=%s, calls=%d)\n",
		ts, reason, pid, uptime, calls)
}

// runServe starts the MCP server on STDIO, for no arguments or a first
// argument `serve`. Telemetry: session_start after consent resolve, session_end
// inside logShutdown, final Shutdown(750ms) flush before returning.
func runServe() int {
	// Ignore SIGPIPE: when Claude Code closes the stdio pipe, Go's default
	// behavior kills the process on writes to fd 1/2. Converting SIGPIPE to
	// EPIPE errors lets the MCP SDK shut down gracefully instead.
	signal.Ignore(syscall.SIGPIPE)

	// The MCP stdio transport owns fd 1 (the JSON-RPC stream). Repoint
	// os.Stdout at stderr BEFORE runServer() so any stray stdout write from
	// a dependency — notably the zerops-go SDK's fmt.Println on transport
	// errors, which runServer()'s auth + GetUserInfo can trigger before the
	// server is even built — cannot corrupt the protocol. The saved real
	// stdout is handed to the transport explicitly.
	mcpStdout := os.Stdout
	os.Stdout = os.Stderr
	logStartup(os.Stderr, server.Version, server.Commit, server.Built)

	crashLog := setupCrashLog()
	if crashLog != nil {
		watch.JournalTo(crashLog)
	}
	startedAt := time.Now()

	home, _ := os.UserHomeDir()
	cfg := telemetry.Resolve(os.Getenv, home, server.Version, wireRuntimeEnv(runtime.Detect()), os.Stderr)
	tc := telemetry.New(cfg)
	tc.Emit(wire.Event{EventType: wire.EventSessionStart})

	srv, err := runServer(mcpStdout, tc)
	logShutdown(crashLog, err, startedAt, srv, tc, tc.DroppedCount())

	ctx, cancel := context.WithTimeout(context.Background(), telemetryShutdownTimeout)
	defer cancel()
	_ = tc.Shutdown(ctx)

	if err != nil && !errors.Is(err, context.Canceled) {
		log.Print(err)
		return 1
	}
	return 0
}

func runServer(mcpStdout io.Writer, tel telemetry.Emitter) (*server.Server, error) {
	// The container's identity and its gates are read through its live env
	// store, so the zcp of an agent whose MCP launcher strips the environment
	// (an agent whose MCP launcher passes on only what its config names) is still the Mate's and still reaches HQ
	// (docs/spec-mate.md §2.0).
	getenv := mate.LiveLookup(mate.LiveEnvStorePath)
	rtInfo := runtime.DetectFrom(getenv)
	// Org mode (docs/spec-mate.md §2.11, §3.11): the Chief HQ says this Mate
	// answers to names the project this serve belongs to.
	if rtInfo.MateEnabled {
		if id := mate.HQIdentity(getenv); chiefAccess(id, os.Stderr) {
			rtInfo.Chief = true
			return runOrgServer(mcpStdout, tel, id, rtInfo)
		}
	}

	// Bootstrap: resolve credentials (ZCP_API_KEY) to create platform client.
	creds, err := auth.ResolveCredentials()
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}

	client, err := platform.NewKeyedZeropsClient(creds.Key, creds.APIHost)
	if err != nil {
		return nil, fmt.Errorf("create platform client: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Full auth: validate token via API and discover project.
	authInfo, err := auth.Resolve(ctx, client)
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}

	// Log fetcher for zerops_logs tool.
	logFetcher := platform.NewLogFetcher()

	// Knowledge store for zerops_knowledge tool.
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		return nil, fmt.Errorf("knowledge store: %w", err)
	}
	startDocsRefresh(store)

	if rtInfo.MateEnabled {
		watchLiveKeyRefusal(client)
	}

	// Headless hygiene: warn when neither AGENTS.md nor CLAUDE.md is
	// present in cwd. Doctrine lives in AGENTS.md (canonical) + CLAUDE.md
	// (Claude's @AGENTS.md include wrapper) — TestBuildInstructions_
	// NoStaticRulesLeak forbids injecting it into MCP Instructions.
	// Without either file the agent has only tool descriptions and lacks
	// workflow guidance. `zcp init` writes both.
	if cwd, cwdErr := os.Getwd(); cwdErr == nil {
		zcpinit.WarnMissingAgentContext(cwd, os.Stderr)
	}

	// Mounter requires SSHFS — only available inside Zerops containers.
	var mounter ops.Mounter
	if rtInfo.InContainer {
		mounter = platform.NewSystemMounter()
	}

	// SSH deployer for deploy — only available inside Zerops containers.
	var sshDeployer ops.SSHDeployer
	if rtInfo.InContainer {
		sshDeployer = platform.NewSystemSSHDeployer()
	}

	// Create and run MCP server on STDIO.
	srv := server.New(ctx, client, authInfo, store, logFetcher, sshDeployer, mounter, rtInfo, tel)

	// Silent background update — completely invisible to LLM.
	// Checks GitHub, downloads if newer. Binary is replaced on disk
	// but the running server is NOT restarted — new version activates on next start.
	// In a Mate container the release loader is zcp's only update
	// (docs/spec-mate.md MU-4), so serve makes no check of its own there.
	if !rtInfo.MateEnabled && os.Getenv("ZCP_AUTO_UPDATE") != "0" {
		go update.Once(ctx, server.Version, os.Stderr)
	}

	err = srv.Run(ctx, mcpStdout)
	if err != nil && !errors.Is(err, context.Canceled) {
		return srv, fmt.Errorf("server: %w", err)
	}
	return srv, err
}

// chiefAccess reports whether this project is the Chief: as the Mate's state
// file names it, and as HQ answers only when the file carries no `chief`
// (docs/mate-contract.md; docs/spec-mate.md §2.11).
func chiefAccess(id hq.Identity, stderr io.Writer) bool {
	chief, err := chiefOf(id)
	if err != nil {
		fmt.Fprintf(stderr, "zcp: %v; serving the single-project surface\n", err)
		return false
	}
	return chief
}

// chiefOf is chiefAccess's answer, with the error of an HQ read that did not
// answer: a caller that must not guess (the release-start refresh) writes
// nothing then.
func chiefOf(id hq.Identity) (bool, error) {
	if id.ProjectID == "" || id.Key == "" {
		return false, nil
	}
	if id.State != nil {
		if chief, ok := id.State.Named().Chief(); ok {
			return chief != nil && chief.ProjectID == id.ProjectID, nil
		}
	}
	read := id.ReadMate(hq.MatePartChief)
	chief, err := read.Chief()
	if err != nil {
		return false, err
	}
	return chief != nil && chief.ProjectID == id.ProjectID, nil
}

// runOrgServer serves org mode: the organization read through HQ's Chief
// read, presenting the project's key (docs/spec-mate.md §3.11). No Zerops
// client exists in org mode.
func runOrgServer(mcpStdout io.Writer, tel telemetry.Emitter, id hq.Identity, rtInfo runtime.Info) (*server.Server, error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	org, err := hq.Open(httpc.Within(hqCallTimeout), id)
	if err != nil {
		return nil, fmt.Errorf("org mode: %w", err)
	}
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		return nil, fmt.Errorf("knowledge store: %w", err)
	}
	startDocsRefresh(store)
	if cwd, cwdErr := os.Getwd(); cwdErr == nil {
		zcpinit.WarnMissingAgentContext(cwd, os.Stderr)
	}
	fmt.Fprintln(os.Stderr, "zcp: org mode: this project is the Chief")

	srv := server.NewOrg(ctx, org, store, rtInfo, tel)
	err = srv.Run(ctx, mcpStdout)
	if err != nil && !errors.Is(err, context.Canceled) {
		return srv, fmt.Errorf("server: %w", err)
	}
	return srv, err
}

// wireRuntimeEnv maps runtime.Info to the wire's closed runtime_env enum
// (spec §4.2/§4.3).
func wireRuntimeEnv(rt runtime.Info) string {
	if rt.InContainer {
		return wire.RuntimeContainer
	}
	return wire.RuntimeLocal
}

// cliActionVerbs is the closed set of top-level commands whose second
// positional argument is a small, stable verb (spec §5.5 item 2: "action =
// second arg for sync|schema|catalog|service|telemetry"). Every other
// command's second argument is free-form (a scenario id, a path, a flag)
// and must never reach the wire (spec B2).
var cliActionVerbs = map[string]bool{
	"sync": true, "schema": true, "catalog": true, "service": true, "telemetry": true,
}

// emitCLICommand builds and emits the cli_command wire.Event for one CLI
// dispatch (spec §4.2 table). command/action are shape-checked against the
// same identifier pattern the MCP middleware uses (spec §5.3 "Values
// failing shape checks → unknown") so a stray value collapses to the
// UnknownIdentifier sentinel instead of silently dropping the whole event
// at ValidateLite. Takes the Emitter seam (not the concrete *Client) so
// tests can inject an in-memory recorder.
func emitCLICommand(tc telemetry.Emitter, args []string, start time.Time, success bool) {
	e := wire.Event{
		EventType:  wire.EventCLICommand,
		Command:    shapeOrUnknownCLI(args[0]),
		DurationMs: time.Since(start).Milliseconds(),
		Success:    success,
	}
	if cliActionVerbs[args[0]] && len(args) > 1 {
		e.Action = shapeOrUnknownCLI(args[1])
	}
	tc.Emit(e)
}

// shapeOrUnknownCLI mirrors internal/server's identical private helper
// (spec §5.3) for the CLI tap point — the two packages can't share it
// directly, so both call sites reuse wire's exported
// ValidIdentifierShape/UnknownIdentifier (the single owner of the shape +
// sentinel) instead of each re-authoring the substitution rule.
func shapeOrUnknownCLI(v string) string {
	if v == "" || wire.ValidIdentifierShape(v) {
		return v
	}
	return wire.UnknownIdentifier
}
