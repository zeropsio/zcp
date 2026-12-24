package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/capture"
	"github.com/zeropsio/zcp/internal/eval"
	"github.com/zeropsio/zcp/internal/eval/farm"
	"github.com/zeropsio/zcp/internal/knowledge"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/tools"
)

const (
	statusPass  = "PASS"
	statusFail  = "FAIL"
	statusError = "ERROR"
)

func runEval(args []string) int {
	if len(args) == 0 {
		printEvalUsage()
		return 1
	}

	switch args[0] {
	case "run":
		return runEvalRun(args[1:])
	case "suite":
		return runEvalSuite(args[1:])
	case "cleanup":
		return runEvalCleanup(args[1:])
	case "results":
		return runEvalResults(args[1:])
	case "behavioral":
		return runEvalBehavioral(args[1:])
	case "farm":
		return runEvalFarm(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown eval subcommand: %s\n", args[0])
		printEvalUsage()
		return 1
	}
}

func printEvalUsage() {
	fmt.Fprintln(os.Stderr, `Usage: zcp eval <command>

Commands:
  run            --recipe <name>[,name...]      Run evaluation for specific recipes
  suite          [--tag <tag>]                  Run evaluation for all recipes
  cleanup        [--prefix <prefix>]            Full project cleanup (or prefix-only with --prefix)
  results        [--suite <id>]                 Show latest results summary
  behavioral     <list|run|all> [args...]       Two-shot resume scenario runs (interactive C4 eval)
  farm           <push|run|status|pull|report|coverage|gc> [args...]
                                                 Parallel disposable farm runs (ZCP_AUTHORING=1 required)`)
}

func runEvalRun(args []string) int {
	var recipes string
	for i := 0; i < len(args); i++ {
		if args[i] == "--recipe" && i+1 < len(args) {
			recipes = args[i+1]
			i++
		}
	}
	if recipes == "" {
		fmt.Fprintln(os.Stderr, "error: --recipe required")
		return 1
	}

	recipeList := strings.Split(recipes, ",")
	for i, r := range recipeList {
		recipeList[i] = strings.TrimSpace(r)
	}

	runner, store, ctx, ok := initEvalRunner()
	if !ok {
		return 1
	}
	suite := eval.NewSuite(runner)

	// Validate recipes exist
	for _, r := range recipeList {
		if _, err := store.Get("zerops://recipes/" + r); err != nil {
			fmt.Fprintf(os.Stderr, "error: recipe %q not found\n", r)
			return 1
		}
	}

	result, err := suite.RunAll(ctx, recipeList)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}

	printSuiteResult(result)
	return 0
}

func runEvalSuite(_ []string) int {
	runner, store, ctx, ok := initEvalRunner()
	if !ok {
		return 1
	}
	suite := eval.NewSuite(runner)

	recipes := store.ListRecipes()

	if len(recipes) == 0 {
		fmt.Fprintln(os.Stderr, "no recipes to evaluate")
		return 1
	}

	fmt.Fprintf(os.Stderr, "Running eval suite: %d recipes\n", len(recipes))
	result, err := suite.RunAll(ctx, recipes)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}

	printSuiteResult(result)
	return 0
}

func runEvalCleanup(args []string) int {
	var prefix string
	for i := 0; i < len(args); i++ {
		if args[i] == "--prefix" && i+1 < len(args) {
			prefix = args[i+1]
			i++
		}
	}

	client, info, ctx, ok := initPlatformClient()
	if !ok || !requireEvalProject(info) {
		return 1
	}

	if prefix != "" {
		// Prefix mode: only delete services matching the prefix
		fmt.Fprintf(os.Stderr, "Cleaning up eval services with prefix %q...\n", prefix)
		if err := eval.CleanupEvalServices(ctx, client, info.ProjectID, prefix); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
	} else {
		// Full cleanup: delete all services (except zcp), clean files, reset workflow
		workDir, ok := evalWorkDir()
		if !ok {
			return 1
		}
		fmt.Fprintf(os.Stderr, "Full project cleanup (workDir=%s)...\n", workDir)
		if err := eval.CleanupProject(ctx, client, info.ProjectID, workDir); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
	}
	fmt.Fprintln(os.Stderr, "Cleanup complete.")
	return 0
}

func runEvalResults(args []string) int {
	resultsDir := evalResultsDir()

	var suiteID string
	for i := 0; i < len(args); i++ {
		if args[i] == "--suite" && i+1 < len(args) {
			suiteID = args[i+1]
			i++
		}
	}

	if suiteID == "" {
		// Find the latest suite
		entries, err := os.ReadDir(resultsDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: no results found in %s\n", resultsDir)
			return 1
		}
		if len(entries) == 0 {
			fmt.Fprintln(os.Stderr, "no results found")
			return 1
		}
		suiteID = entries[len(entries)-1].Name()
	}

	suiteFile := filepath.Join(resultsDir, suiteID, "suite.json")
	data, err := os.ReadFile(suiteFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}

	var result eval.SuiteResult
	if err := json.Unmarshal(data, &result); err != nil {
		fmt.Fprintf(os.Stderr, "error: parse suite.json: %v\n", err)
		return 1
	}

	printSuiteResult(&result)
	return 0
}

// --- Helpers ---

func evalResultsDir() string {
	if dir := os.Getenv("ZCP_EVAL_RESULTS_DIR"); dir != "" {
		return dir
	}
	return ".zcp/eval/results"
}

// evalWorkDir resolves the eval work directory. ok=false means the resolution
// failed and the error has already been printed to stderr — the caller must
// return a nonzero code up to the dispatcher without printing again.
func evalWorkDir() (dir string, ok bool) {
	dir, ok, msg := resolveEvalWorkDir(os.Getenv("ZCP_EVAL_WORK_DIR"), runtime.Detect().InContainer)
	if !ok {
		fmt.Fprintln(os.Stderr, "error: "+msg)
		return "", false
	}
	return dir, true
}

// resolveEvalWorkDir is the testable policy split out of evalWorkDir.
// CleanupProject runs `rm -rf` on workDir between scenarios; an implicit
// /var/www default outside the zcp container fails confusingly when the
// path is missing and is destructive when an unrelated /var/www exists.
// Outside the container, the operator must set ZCP_EVAL_WORK_DIR to a
// disposable scenario directory (the local-mode runner sets it under
// /tmp/zcp-flow-eval-local/...).
func resolveEvalWorkDir(envValue string, inContainer bool) (dir string, ok bool, msg string) {
	if envValue != "" {
		return envValue, true, ""
	}
	if !inContainer {
		return "", false, "ZCP_EVAL_WORK_DIR is required outside the zcp container — the eval runner does rm -rf on workDir between scenarios. Set it to a disposable directory, e.g. /tmp/zcp-eval-workdir."
	}
	return "/var/www", true, ""
}

// evalClaudeHome returns the override for the agent's `.claude/` config dir
// containing `projects/<slug>/memory/`. Empty falls back to ~/.claude inside
// the runner — safe on the zcp container, destructive on a developer's Mac
// where it would wipe every Claude project's memory across the whole
// machine. flow-eval-local.sh sets this to a scenario-scoped temp dir.
func evalClaudeHome() string {
	return os.Getenv("ZCP_EVAL_CLAUDE_HOME")
}

// evalMCPConfig resolves the --mcp-config path. ok=false means workDir
// resolution failed and the error is already on stderr (see evalWorkDir).
func evalMCPConfig() (path string, ok bool) {
	if cfg := os.Getenv("ZCP_EVAL_MCP_CONFIG"); cfg != "" {
		return cfg, true
	}
	// Check work dir first (Zerops container layout: /var/www/.mcp.json).
	workDir, ok := evalWorkDir()
	if !ok {
		return "", false
	}
	workMCP := filepath.Join(workDir, ".mcp.json")
	if _, err := os.Stat(workMCP); err == nil {
		return workMCP, true
	}
	// Fall back to ~/.mcp.json only if it exists — otherwise return empty so the
	// eval runner skips --mcp-config and Claude picks up its own default config
	// (e.g. ~/.claude.json written by `zcp init` on containers).
	home, _ := os.UserHomeDir()
	homeMCP := filepath.Join(home, ".mcp.json")
	if _, err := os.Stat(homeMCP); err == nil {
		return homeMCP, true
	}
	return "", true
}

// initPlatformClient resolves credentials + auth. ok=false means the error
// has already been printed to stderr — the caller must return a nonzero
// code up to the dispatcher without printing again.
func initPlatformClient() (client platform.Client, info *auth.Info, ctx context.Context, ok bool) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)

	creds, err := auth.ResolveCredentials()
	if err != nil {
		stop()
		fmt.Fprintf(os.Stderr, "auth error: %v\n", err)
		return nil, nil, nil, false
	}

	client, err = platform.NewZeropsClient(creds.Token, creds.APIHost)
	if err != nil {
		stop()
		fmt.Fprintf(os.Stderr, "client error: %v\n", err)
		return nil, nil, nil, false
	}

	info, err = auth.Resolve(ctx, client)
	if err != nil {
		stop()
		fmt.Fprintf(os.Stderr, "auth error: %v\n", err)
		return nil, nil, nil, false
	}

	return client, info, ctx, true
}

// evalProjectPrefixes begin the name of every project kept for evaluations.
var evalProjectPrefixes = []string{farm.ProjectPrefix, "zcp-eval", "eval-zcp"}

// requireEvalProject refuses a project that is not kept for evaluations: a run
// and a cleanup delete every service in it but zcp.
func requireEvalProject(info *auth.Info) bool {
	if slices.ContainsFunc(evalProjectPrefixes, func(prefix string) bool { return strings.HasPrefix(info.ProjectName, prefix) }) {
		return true
	}
	fmt.Fprintf(os.Stderr, "error: project %q (%s) is not an evaluation project, and zcp eval deletes every service in the project it runs in; use the ZCP_API_KEY of a project whose name starts with %s\n",
		info.ProjectName, info.ProjectID, strings.Join(evalProjectPrefixes, ", "))
	return false
}

// initEvalRunner wires the eval.Runner. ok=false means the error has already
// been printed to stderr by the failing step (see initPlatformClient /
// evalMCPConfig / evalWorkDir) — the caller must return a nonzero code up to
// the dispatcher without printing again.
func initEvalRunner() (runner *eval.Runner, store *knowledge.Store, ctx context.Context, ok bool) {
	return initEvalRunnerFor(nil)
}

// initEvalRunnerFor wires the eval.Runner exactly like initEvalRunner, but
// when binding is non-nil it additionally: refuses before the runner is
// built when binding.ProjectID doesn't match the project the credentials
// resolve to (docs/spec-testing-architecture.md §10.4 "initEvalRunner ...
// compares Binding.ProjectID with authInfo.ProjectID"; the two auth reads
// are the only platform-adjacent calls this makes), applies
// binding.WorkDir/ResultsDir as overrides, sets ClaudeHome to
// binding.ClaudeHome, and attaches binding to RunnerConfig.
func initEvalRunnerFor(binding *eval.ExecutionBinding) (runner *eval.Runner, store *knowledge.Store, ctx context.Context, ok bool) {
	client, info, ctx, ok := initPlatformClient()
	if !ok {
		return nil, nil, nil, false
	}
	projectID := info.ProjectID
	if binding == nil && !requireEvalProject(info) {
		return nil, nil, nil, false
	}
	if binding != nil && binding.ProjectID != projectID {
		fmt.Fprintf(os.Stderr, "error: binding: wrong project (candidate binds %s, credentials resolve %s)\n", binding.ProjectID, projectID)
		return nil, nil, nil, false
	}

	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		fmt.Fprintf(os.Stderr, "knowledge store error: %v\n", err)
		return nil, nil, nil, false
	}

	mcpConfig, ok := evalMCPConfig()
	if !ok {
		return nil, nil, nil, false
	}
	workDir, ok := evalWorkDir()
	if !ok {
		return nil, nil, nil, false
	}
	resultsDir := evalResultsDir()
	claudeHome := evalClaudeHome()
	if binding != nil {
		if binding.WorkDir != "" {
			workDir = binding.WorkDir
		}
		if binding.ResultsDir != "" {
			resultsDir = binding.ResultsDir
		}
		if binding.ClaudeHome != "" {
			claudeHome = binding.ClaudeHome
		}
	}

	captureConnection, err := activeEvalCapture(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "capture error: %v\n", err)
		os.Exit(1)
	}
	config := eval.RunnerConfig{
		MCPConfig:    mcpConfig,
		ResultsDir:   resultsDir,
		WorkDir:      workDir,
		ClaudeHome:   claudeHome,
		Capture:      captureConnection,
		CaptureOwned: captureConnection != nil && os.Getenv(evalCaptureOwnerEnv) == captureConnection.CaptureID,
		Binding:      binding,
		// askWhen's "next mutating call" vocabulary (FM-31), derived from
		// the tool registry's annotations.
		MutatingTools: tools.MutatingToolNames(),
	}
	if captureConnection != nil {
		fmt.Fprintf(os.Stderr, "capture: attached %s (%s)\n", captureConnection.CaptureID, captureConnection.SessionDir)
	}

	runner = eval.NewRunner(config, store, client, projectID)
	return runner, store, ctx, true
}

func activeEvalCapture(ctx context.Context) (*capture.Connection, error) {
	connection, configured, err := capture.ConnectionFromEnvironment(ctx)
	if err != nil {
		return nil, err
	}
	if configured {
		return connection, nil
	}
	manager, err := newDefaultCaptureManager()
	if err != nil {
		return nil, err
	}
	connection, status, err := manager.ActiveConnection(ctx)
	if err != nil {
		return nil, fmt.Errorf("global capture state %s: %w", status.State, err)
	}
	return connection, nil
}

func printSuiteResult(result *eval.SuiteResult) {
	pass, fail, errCount := 0, 0, 0
	for _, r := range result.Results {
		switch {
		case r.Error != "":
			errCount++
		case r.Success:
			pass++
		default:
			fail++
		}
	}

	fmt.Fprintf(os.Stderr, "\n=== Suite %s ===\n", result.SuiteID)
	fmt.Fprintf(os.Stderr, "Total: %d | Pass: %d | Fail: %d | Error: %d\n",
		len(result.Results), pass, fail, errCount)
	fmt.Fprintf(os.Stderr, "Duration: %s\n\n", result.Duration)

	for _, r := range result.Results {
		status := statusFail
		if r.Success {
			status = statusPass
		}
		if r.Error != "" {
			status = statusError
		}
		fmt.Fprintf(os.Stderr, "  %-25s %s  %s\n", r.Recipe, status, r.Duration)
		if r.Error != "" {
			fmt.Fprintf(os.Stderr, "    error: %s\n", r.Error)
		}
	}
}
