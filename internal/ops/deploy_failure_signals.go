package ops

import (
	"fmt"
	"regexp"
	"sync"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// failureSignals returns the ordered classifier pattern library. First match
// wins, so order entries narrowest → broadest within a phase.
//
// The library is built once per process (sync.Once); regex compilation is
// non-trivial and the library is read-only at runtime.
//
// Adding a new signal:
//  1. Pick a stable id ("phase:short-name") so SignalsMatched is grep-able.
//  2. Restrict by Phase (and Strategy / APICode where applicable) before
//     adding broad log patterns — keeps false positives down.
//  3. Write a unit test in deploy_failure_test.go that pins the new signal
//     against a representative log/error sample.
//
// The library does NOT try to enumerate every possible failure — it covers
// the common "agent burns a turn parsing logs" cases. When no signal matches,
// the baseline falls back to a phase-level classification (see
// baselineForPhase) so the response always carries a Category.
func failureSignals() []failureSignal {
	signalsOnce.Do(func() {
		signalsCache = buildSignalLibrary()
	})
	return signalsCache
}

const runtimeOOMSignal = "init:oom-killed"

var (
	signalsOnce  sync.Once
	signalsCache []failureSignal
)

// buildSignalLibrary is a flat registry literal — one entry per failure
// signal. maintidx scores it low because of its size, but it carries no
// branching logic to simplify; splitting a data table by category would scatter
// the ordered match precedence that matters more than the metric.
//
//nolint:maintidx // ordered data-table literal, not control-flow complexity.
func buildSignalLibrary() []failureSignal {
	return []failureSignal{
		// =================================================================
		// BUILD phase
		// =================================================================
		{
			// A tool that starts a job or thread per core it sees — cargo,
			// the Erlang VM — runs into the container's task limit: thread
			// creation fails with EAGAIN ("error = 11"). Narrow, so first.
			id:         "build:thread-limit",
			phases:     []DeployFailurePhase{PhaseBuild},
			logRegex:   threadLimitRegex,
			requireLog: true,
			build:      buildThreadLimit,
		},
		{
			// Missing FILE OPERAND, not a missing binary: a build command
			// referenced a path that doesn't exist (cp/mv source absent;
			// deployFiles / a cp pointing at build output that wasn't
			// produced — e.g. nextjs `cp -r public dist` with no public/).
			// Narrower than build:command-not-found and placed first so
			// `No such file or directory` is attributed to the missing
			// path, NOT to "install a binary". (The /var/www-prefixed PREPARE
			// variant is owned by prepare:var-www-missing.)
			id:         "build:operand-missing",
			phases:     []DeployFailurePhase{PhaseBuild},
			logRegex:   regexp.MustCompile(`(?:cannot stat|No such file or directory)`),
			requireLog: true,
			build:      buildOperandMissing,
		},
		{
			id:         "build:command-not-found",
			phases:     []DeployFailurePhase{PhaseBuild},
			logRegex:   regexp.MustCompile(`(?:command not found|: not found)`),
			requireLog: true,
			build:      buildCommandNotFound,
		},
		{
			// Narrowest npm signal — must precede npm-package-missing
			// because both can match the same log block (the missing-
			// lockfile error often arrives alongside enoent on
			// node_modules paths). Surfaced by flow-eval-local
			// brownfield-existing-node-app suite 20260507-133912 where
			// a brownfield repo with `npm ci` in buildCommands but no
			// committed lockfile fell to the build baseline ("no
			// recognized log pattern matched") and the agent spent a
			// turn on zerops_events to find the real cause.
			id:         "build:npm-ci-missing-lockfile",
			phases:     []DeployFailurePhase{PhaseBuild},
			logRegex:   regexp.MustCompile(`(?i)(?:can only install with an existing package-lock|EUSAGE.*?npm ci|requires.*package-lock\.json or npm-shrinkwrap\.json)`),
			requireLog: true,
			build:      buildNpmCiMissingLockfile,
		},
		{
			id:         "build:npm-package-missing",
			phases:     []DeployFailurePhase{PhaseBuild},
			logRegex:   regexp.MustCompile(`npm (?:ERR! )?(?:404|notarget|enoent)`),
			requireLog: true,
			build:      buildNpmMissing,
		},
		{
			id:         "build:module-not-found",
			phases:     []DeployFailurePhase{PhaseBuild},
			logRegex:   regexp.MustCompile(`Cannot find module ['"][^'"]+['"]`),
			requireLog: true,
			build:      buildModuleNotFound,
		},
		{
			id:            "build:go-module-error",
			phases:        []DeployFailurePhase{PhaseBuild},
			logSubstrings: []string{"go: cannot find module", "missing go.sum entry"},
			requireLog:    true,
			build:         buildGoModule,
		},
		{
			id:         "build:composer-missing",
			phases:     []DeployFailurePhase{PhaseBuild},
			logRegex:   regexp.MustCompile(`(?:Could not find package|composer\.json: not found|Class\s+["'][^"']+["']\s+not found)`),
			requireLog: true,
			build:      buildComposerMissing,
		},
		{
			id:         "build:oom-killed",
			phases:     []DeployFailurePhase{PhaseBuild},
			logRegex:   regexp.MustCompile(`(?:OOM Alert: Process '[^']*' terminated|Killed\b|Out of memory|OOMKilled|JavaScript heap out of memory)`),
			requireLog: true,
			build:      buildOOMKilled,
		},
		{
			id:         "build:apt-package-not-found",
			phases:     []DeployFailurePhase{PhaseBuild},
			logRegex:   aptPackageNotFoundRegex,
			requireLog: true,
			build:      buildAptPackageNotFound,
		},
		{
			id:         "build:wrong-pkg-name",
			phases:     []DeployFailurePhase{PhaseBuild},
			logRegex:   wrongPackageRegex,
			requireLog: true,
			build:      buildWrongPackage,
		},

		// =================================================================
		// PREPARE phase
		// =================================================================
		{
			// The thread limit in run.prepareCommands: a Mate's elixir pool
			// image, PREPARING_RUNTIME_FAILED on "Failed to create dirty cpu
			// scheduler thread … error = 11" (2026-10-27).
			id:         "prepare:thread-limit",
			phases:     []DeployFailurePhase{PhasePrepare},
			logRegex:   threadLimitRegex,
			requireLog: true,
			build:      prepareThreadLimit,
		},
		{
			id:         "prepare:missing-sudo",
			phases:     []DeployFailurePhase{PhasePrepare},
			logRegex:   regexp.MustCompile(`(?:ERROR: Unable to lock database|apt-get install.*permission denied|apk add.*permission denied|must be root|Operation not permitted)`),
			requireLog: true,
			build:      prepareMissingSudo,
		},
		{
			// Before the signals that blame the package's name.
			id:         "prepare:apt-package-not-found",
			phases:     []DeployFailurePhase{PhasePrepare},
			logRegex:   aptPackageNotFoundRegex,
			requireLog: true,
			build:      prepareAptPackageNotFound,
		},
		{
			id:         "prepare:php-extension-missing",
			phases:     []DeployFailurePhase{PhasePrepare},
			logRegex:   regexp.MustCompile(`(?i)(?:ERROR: unable to select packages:\s*php\d*-\S+|No package php\d*-\S+ available)`),
			requireLog: true,
			build:      preparePHPExtension,
		},
		{
			id:         "prepare:wrong-pkg-name",
			phases:     []DeployFailurePhase{PhasePrepare},
			logRegex:   wrongPackageRegex,
			requireLog: true,
			build:      prepareWrongPackage,
		},
		{
			id:         "prepare:var-www-missing",
			phases:     []DeployFailurePhase{PhasePrepare},
			logRegex:   regexp.MustCompile(`(?:/var/www[^\s:]*: (?:No such file or directory|not a directory|cannot access))`),
			requireLog: true,
			build:      prepareVarWwwMissing,
		},

		// =================================================================
		// INIT phase (DEPLOY_FAILED — runtime container started but crashed)
		// =================================================================
		{
			id:         "init:port-in-use",
			phases:     []DeployFailurePhase{PhaseInit},
			logRegex:   regexp.MustCompile(`(?:EADDRINUSE|address already in use|bind: address already in use)`),
			requireLog: true,
			build:      initPortInUse,
		},
		{
			id:         "init:module-not-found",
			phases:     []DeployFailurePhase{PhaseInit},
			logRegex:   regexp.MustCompile(`Cannot find module ['"][^'"]+['"]`),
			requireLog: true,
			build:      initModuleNotFound,
		},
		{
			id:         "init:db-connection-refused",
			phases:     []DeployFailurePhase{PhaseInit},
			logRegex:   regexp.MustCompile(`(?:connection refused.*5432|could not connect to server|ECONNREFUSED.*(?:5432|3306|6379|27017)|MongoNetworkError)`),
			requireLog: true,
			build:      initDBConnRefused,
		},
		{
			id:         "init:db-auth-failed",
			phases:     []DeployFailurePhase{PhaseInit},
			logRegex:   regexp.MustCompile(`(?:password authentication failed|FATAL: password|Access denied for user|MongoServerError: Authentication failed)`),
			requireLog: true,
			build:      initDBAuthFailed,
		},
		{
			id:         "init:missing-env-var",
			phases:     []DeployFailurePhase{PhaseInit},
			logRegex:   regexp.MustCompile(`(?:undefined env var|env var .* not set|Environment variable .* required|process\.env\.[A-Z_]+ is undefined)`),
			requireLog: true,
			build:      initMissingEnvVar,
		},
		{
			id:         "init:migration-failed",
			phases:     []DeployFailurePhase{PhaseInit},
			logRegex:   regexp.MustCompile(`(?:Migration .* failed|migrations.*pending|artisan migrate.*(?:failed|error))`),
			requireLog: true,
			build:      initMigrationFailed,
		},
		{
			id:         "init:build-path-baked",
			phases:     []DeployFailurePhase{PhaseInit},
			logRegex:   regexp.MustCompile(`/(?:build|tmp/build)/source[^\s]*`),
			requireLog: true,
			build:      initBuildPathBaked,
		},
		{
			id:         "init:permission-denied",
			phases:     []DeployFailurePhase{PhaseInit},
			logRegex:   regexp.MustCompile(`(?:EACCES|permission denied)`),
			requireLog: true,
			build:      initPermissionDenied,
		},
		{
			id:         runtimeOOMSignal,
			phases:     []DeployFailurePhase{PhaseInit},
			logRegex:   regexp.MustCompile(`(?:OOMKilled|OOM Alert|Killed\s+(?:node|python|ruby|php|java)|JavaScript heap out of memory)`),
			requireLog: true,
			build:      initOOMKilled,
		},

		// =================================================================
		// TRANSPORT phase (no build was triggered; source/SSH/zcli failed)
		// =================================================================
		{
			// An upload still running when its time ran out — the push's
			// size-scaled budget or the call's ceiling (DM-9). Slow, not
			// broken: never the network baseline, which sent agents to check
			// connectivity and then around zerops_deploy. First, so the size
			// in the message never meets a broader pattern.
			id:            "transport:upload-unfinished",
			phases:        []DeployFailurePhase{PhaseTransport},
			logSubstrings: []string{uploadUnfinishedPhrase},
			requireLog:    true,
			build:         transportUploadUnfinished,
		},
		{
			// Live incident (2026-10-28): zcli's upload of a
			// 1.2 GB tree ended "io: read/write on closed pipe" 65 s in. zcli
			// opens the upload before it packs the tree, so a large tree
			// leaves it idle at first. No build was triggered.
			id:            "transport:zcli-upload-closed",
			phases:        []DeployFailurePhase{PhaseTransport},
			logSubstrings: []string{zcliClosedPipe},
			requireLog:    true,
			build:         transportUploadClosed,
		},
		{
			id:            "transport:ssh-killed",
			phases:        []DeployFailurePhase{PhaseTransport},
			logSubstrings: []string{"signal: killed"},
			requireLog:    true,
			build:         transportSSHKilled,
		},
		{
			id:         "transport:ssh-unreachable",
			phases:     []DeployFailurePhase{PhaseTransport},
			logRegex:   regexp.MustCompile(`(?:connection refused|no route to host|connect: network is unreachable|Could not resolve hostname)`),
			requireLog: true,
			build:      transportSSHUnreachable,
		},
		{
			// B13: when /var/www/.git/ pre-exists from buildFromGit's
			// upstream clone but carries no user.email/user.name, a `git
			// commit` (the user's, over SSH, or the git-push flow's) aborts
			// with one of these messages — the default deploy path no longer
			// commits, so the set-if-absent ensure ordinarily prevents this
			// class outright; a hit here means the ensure step itself broke.
			// Fires before the network baseline so the agent sees a
			// config-class suggestion instead of being pointed at
			// VPN/connectivity.
			id:         "transport:git-identity-missing",
			phases:     []DeployFailurePhase{PhaseTransport},
			logRegex:   regexp.MustCompile(`(?:unable to auto-detect email address|empty ident name|Please tell me who you are)`),
			requireLog: true,
			build:      transportGitIdentityMissing,
		},
		{
			// Live incident (owner-reported, root-caused): a platform-
			// provided /opt/zerops/bin/zcli on an app container was a
			// broken (dev-built, glibc-linked) binary. bash surfaces the
			// exec failure as "cannot execute: required file not found"
			// (missing ELF interpreter — the binary format is wrong for
			// the container's libc) or a bare "No such file or directory"
			// (the file is absent outright). SSH reached the container
			// fine — this is NOT a transport/connectivity fault, it's the
			// platform-owned mount itself. Scoped to lines naming zcli so
			// it doesn't shadow build:operand-missing / prepare:var-www-
			// missing, which own "No such file or directory" in their own
			// phases. Pre-fix this fell through to the transport baseline
			// (category=network), pointing the agent at connectivity for
			// a broken binary.
			id:         "transport:zcli-binary-broken",
			phases:     []DeployFailurePhase{PhaseTransport},
			logRegex:   regexp.MustCompile(`(?i)zcli[^\n]*(?:cannot execute|required file not found|No such file or directory)`),
			requireLog: true,
			build:      transportZCLIBinaryBroken,
		},
		{
			// Live incident (mono-z-dev-in-place): zcli packed /var/www while
			// git repacked it; a file grew between the tar header and its
			// body and zcli aborted with "archive/tar: write too long". No
			// build was triggered and the network is fine — the source
			// changed under the archive. Fires before the network baseline.
			id:            "transport:zcli-archive-source-changed",
			phases:        []DeployFailurePhase{PhaseTransport},
			logSubstrings: []string{"archive/tar: write too long"},
			requireLog:    true,
			build:         transportArchiveSourceChanged,
		},
		{
			id:         "transport:zcli-tty-required",
			phases:     []DeployFailurePhase{PhaseTransport},
			logRegex:   regexp.MustCompile(`(?:allowed only in interactive terminal|requires a terminal|tty required)`),
			requireLog: true,
			build:      transportZCLITTYRequired,
		},
		{
			// Case-insensitive: zcli's actual rejection output is "✗ ERR
			// Not authorized" (capitalized) — the original regex only
			// matched lowercase "unauthorized" and fell through to the
			// network baseline on real zcli output.
			id:         "transport:zcli-auth-failed",
			phases:     []DeployFailurePhase{PhaseTransport},
			logRegex:   regexp.MustCompile(`(?i:invalid token|unauthorized|not authorized|401|forbidden|403)`),
			strategies: []string{"zcli"},
			requireLog: true,
			build:      transportZCLIAuth,
		},
		{
			id:         "transport:git-auth-failed",
			phases:     []DeployFailurePhase{PhaseTransport},
			strategies: []string{"git-push"},
			logRegex:   regexp.MustCompile(`(?:Authentication failed|Permission denied \(publickey\)|fatal: could not read Username|terminal prompts disabled|The requested URL returned error: 403\b)`),
			requireLog: true,
			build:      transportGitAuth,
		},
		{
			// GitHub returns "Repository not found" both for a wrong URL AND
			// for a private repo the token cannot see — a distinct cause from
			// a rejected password (git-auth-failed). Surfacing it lets the
			// agent fix the URL or re-scope the PAT instead of guessing.
			id:         "transport:git-repo-not-found",
			phases:     []DeployFailurePhase{PhaseTransport},
			strategies: []string{"git-push"},
			logRegex:   regexp.MustCompile(`(?i:remote: Repository not found|fatal: repository '[^']+' not found)`),
			requireLog: true,
			build:      transportGitRepoNotFound,
		},
		{
			id:         "transport:git-token-missing",
			phases:     []DeployFailurePhase{PhaseTransport},
			strategies: []string{"git-push"},
			apiCode:    platform.ErrGitTokenMissing,
			build:      transportGitTokenMissing,
		},
		{
			// HQ refuses this push each time it is sent. Placed before the
			// shallow clone, whose words git also prints for a file over
			// HQ's limit ("remote unpack failed").
			id:         "transport:git-push-stopped",
			phases:     []DeployFailurePhase{PhaseTransport},
			strategies: []string{"git-push"},
			logRegex:   topology.HQPushStopPattern,
			requireLog: true,
			build:      transportGitPushStopped,
		},
		{
			// F1c: a shallow/incomplete local clone (recipe-bootstrapped) whose
			// object graph is missing a delta base — the push aborts with
			// "did not receive expected object" / "index-pack failed". NOT a
			// network or auth fault: the bytes never assemble because the local
			// repo can't produce a complete pack. Pre-fix this fell through to
			// the transport baseline (category=network), sending the agent after
			// connectivity/PAT (p2 #2). Placed before non-fast-forward so the
			// object-graph cause wins when both phrasings appear.
			id:         "transport:git-shallow-object-missing",
			phases:     []DeployFailurePhase{PhaseTransport},
			strategies: []string{"git-push"},
			logRegex:   regexp.MustCompile(`(?i:did not receive expected object|index-pack failed|remote unpack failed|unpack-objects failed|fatal: bad object|missing (?:blob|tree|commit) )`),
			requireLog: true,
			build:      transportGitShallowObjectMissing,
		},
		{
			id:         "transport:git-file-too-large",
			phases:     []DeployFailurePhase{PhaseTransport},
			strategies: []string{"git-push"},
			logRegex:   regexp.MustCompile(`\berror: GH001:`),
			requireLog: true,
			build:      transportGitFileTooLarge,
		},
		{
			id:         "transport:git-protected-branch",
			phases:     []DeployFailurePhase{PhaseTransport},
			strategies: []string{"git-push"},
			logRegex: regexp.MustCompile(
				`(?i:pre-receive hook declined|protected branch hook declined|GH006|protected branch|not allowed to push (?:to|code to))`),
			requireLog: true,
			build:      transportGitProtectedBranch,
		},
		{
			// A non-fast-forward push rejection: the remote branch has
			// commits the local push lacks ("fetch first"). NOT auth, NOT
			// network — the fix is to integrate the remote (pull/rebase) or
			// force-push. Pre-fix this fell through to the transport baseline
			// (category=network), sending the agent after connectivity/PAT.
			id:         "transport:git-non-fast-forward",
			phases:     []DeployFailurePhase{PhaseTransport},
			strategies: []string{"git-push"},
			logRegex:   GitNonFastForwardPattern,
			requireLog: true,
			build:      transportGitNonFastForward,
		},
		// H1: zcli's own arg-validation rejects pre-push when a
		// multi-setup zerops.yaml is deployed without an explicit
		// --setup. The error reaches us as SSH stderr; pre-fix the
		// transport baseline emitted "category=network" because no
		// signal matched. Same defect class as the credential sweep in
		// commit 821f6113 (zcli-auth → category=credential, not network).
		{
			id:            "transport:zcli-setup-mismatch",
			phases:        []DeployFailurePhase{PhaseTransport},
			logSubstrings: []string{"Cannot find corresponding setup"},
			requireLog:    true,
			build:         transportZCLISetupMismatch,
		},
		{
			id:         "transport:zcli-unknown-runtime",
			phases:     []DeployFailurePhase{PhaseTransport},
			logRegex:   regexp.MustCompile(`unknown (?:base|stack) [\w@.\-]+`),
			requireLog: true,
			build:      transportZCLIUnknownRuntime,
		},

		// =================================================================
		// PREFLIGHT phase
		// =================================================================
		{
			id:         "preflight:dm2-self-deploy-narrow",
			phases:     []DeployFailurePhase{PhasePreflight},
			apiCode:    platform.ErrInvalidZeropsYml,
			logRegex:   regexp.MustCompile(`deployFiles must be \[\.\]`),
			requireLog: true,
			build:      preflightDM2,
		},
		{
			id:      "preflight:invalid-zerops-yaml",
			phases:  []DeployFailurePhase{PhasePreflight},
			apiCode: platform.ErrInvalidZeropsYml,
			build:   preflightInvalidZeropsYml,
		},
		{
			id:      "preflight:prerequisite-missing",
			phases:  []DeployFailurePhase{PhasePreflight},
			apiCode: platform.ErrPrerequisiteMissing,
			build:   preflightPrerequisite,
		},
	}
}

// =============================================================================
// build phase builders
// =============================================================================

func buildOperandMissing(match string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassBuild,
		LikelyCause:     fmt.Sprintf("A build command referenced a file or directory that does not exist (%q) — a missing operand / wrong path, NOT a missing binary.", match),
		SuggestedAction: "Check the path the command references actually exists in the build container at that step: a cp/mv source, a working-directory assumption, or build output (e.g. `public/`, `dist/`) that an earlier step was supposed to produce. If deployFiles names a path the build never generated, fix the build step or the path.",
		Signals:         []string{"build:operand-missing"},
	}
}

func buildCommandNotFound(match string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassBuild,
		LikelyCause:     fmt.Sprintf("buildCommands referenced a binary that doesn't exist in the build container (%q).", match),
		SuggestedAction: "Check buildCommands typos. Install the binary via prepareCommands (with sudo) or pick a base image that ships it.",
		Signals:         []string{"build:command-not-found"},
	}
}

func buildNpmMissing(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassBuild,
		LikelyCause:     "npm could not resolve a package (404 / notarget / enoent).",
		SuggestedAction: "Verify package name + version in package.json. Re-run `npm install` locally to regenerate package-lock.json, then commit.",
		Signals:         []string{"build:npm-package-missing"},
	}
}

func buildNpmCiMissingLockfile(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassBuild,
		LikelyCause:     "buildCommands runs `npm ci` but the repo has no package-lock.json (or npm-shrinkwrap.json). `npm ci` is reproducible-install only — it refuses without a committed lockfile.",
		SuggestedAction: "Either commit a lockfile (run `npm install` locally, commit package-lock.json) or change buildCommands to `npm install` (slower but tolerates a missing lockfile). Brownfield repos imported without a committed lockfile hit this on first deploy.",
		Signals:         []string{"build:npm-ci-missing-lockfile"},
	}
}

func buildModuleNotFound(match string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassBuild,
		LikelyCause:     fmt.Sprintf("Build step referenced a module not in dependencies (%s).", match),
		SuggestedAction: "Add the module to package.json/composer.json/go.mod and reinstall, or check the build step's working directory.",
		Signals:         []string{"build:module-not-found"},
	}
}

func buildGoModule(match string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassBuild,
		LikelyCause:     "Go module path mismatch or stale go.sum.",
		SuggestedAction: "Run `go mod tidy` locally and commit go.sum. If using a private repo, ensure GOPRIVATE is set in build env.",
		Signals:         []string{"build:go-module-error"},
	}
}

func buildComposerMissing(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassBuild,
		LikelyCause:     "Composer could not find a package or class.",
		SuggestedAction: "Verify composer.json + composer.lock are committed. Add `composer install --no-dev` to buildCommands if not already present.",
		Signals:         []string{"build:composer-missing"},
	}
}

// buildOOMKilled: the platform reports a build container out of memory as
// "OOM Alert: Process '…' terminated" on the build's service stack. Build
// containers get the same resources for every runtime, 8 GB RAM at most
// (zerops-docs features/pipeline.mdx, "Build hardware resources").
func buildOOMKilled(match string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:    topology.FailureClassBuild,
		LikelyCause: fmt.Sprintf("The build container ran out of memory (the log says %q).", match),
		SuggestedAction: "A build container gets at most 8 GB RAM, the same for every runtime; scaling the service does not raise it. " +
			"Lower the peak memory of the build step that was running (e.g. fewer parallel build workers), or split it into smaller steps. " +
			"For Node.js, also consider `--max-old-space-size`.",
		Signals: []string{"build:oom-killed"},
	}
}

// threadLimitRegex reads a thread or process the container's task limit
// refused, by each runtime's words: the Erlang VM's "Failed to create dirty cpu
// scheduler thread …, error = 11", rustc's "failed to spawn helper thread" and
// "os error 11", Python's "can't start new thread", a shell's or make's fork.
// A lock held elsewhere is EAGAIN too ("Could not get lock"), so the bare
// "Resource temporarily unavailable" is not read.
var threadLimitRegex = regexp.MustCompile(`(?i:failed to (?:create|spawn) [^\n]*thread|can't start new thread|\b(?:v?fork|pthread_create|spawn)\b[^\n]*Resource temporarily unavailable)|\b(?:os )?error (?:= )?11\b`)

// threadLimitAdvice is how the jobs and threads of a build or a prepare are
// capped. The limits were read inside build containers on 2026-12-25.
const threadLimitAdvice = "A build container and run.prepareCommands allow 300 processes and threads together on Ubuntu, 2000 on Alpine; the compiler and the linker are not at fault. " +
	"Cap the tool at four, in build.envVariables for a build command, on the command itself in run.prepareCommands: `CARGO_BUILD_JOBS=4` (Rust), `MAKEFLAGS=-j4`, `GOMAXPROCS=4` (Go), " +
	"`ELIXIR_ERL_OPTIONS=\"+S 4:4 +SDcpu 2:2 +A 4\"` (Elixir, Erlang), or another tool's own jobs or workers option."

func buildThreadLimit(match string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassBuild,
		LikelyCause:     fmt.Sprintf("A build command could not create a thread (the log says %q): it starts one per core it sees and ran into the container's limit on threads.", match),
		SuggestedAction: threadLimitAdvice,
		Signals:         []string{"build:thread-limit"},
	}
}

// =============================================================================
// prepare phase builders
// =============================================================================

func prepareThreadLimit(match string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassStart,
		LikelyCause:     fmt.Sprintf("A run.prepareCommands command could not create a thread (the log says %q): it starts one per core it sees and ran into the container's limit on threads.", match),
		SuggestedAction: threadLimitAdvice,
		Signals:         []string{"prepare:thread-limit"},
	}
}

func prepareMissingSudo(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassStart,
		LikelyCause:     "prepareCommands ran a privileged operation without sudo (containers run as the zerops user).",
		SuggestedAction: "Prefix every package install in run.prepareCommands with `sudo` (e.g. `sudo apk add --no-cache ...`).",
		Signals:         []string{"prepare:missing-sudo"},
	}
}

var (
	// apt names a package either way when its index does not list it.
	aptPackageNotFoundRegex = regexp.MustCompile(`E: (?:Unable to locate package|Package '[^']+' has no installation candidate)`)
	wrongPackageRegex       = regexp.MustCompile(`(?:ERROR: unable to select packages|No package matching)`)
)

func buildAptPackageNotFound(_ string) *topology.DeployFailureClassification {
	return aptPackageNotFound(topology.FailureClassBuild, "build:apt-package-not-found")
}

func prepareAptPackageNotFound(_ string) *topology.DeployFailureClassification {
	return aptPackageNotFound(topology.FailureClassStart, "prepare:apt-package-not-found")
}

func aptPackageNotFound(category topology.FailureClass, signal string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        category,
		LikelyCause:     "apt does not know the requested package. A new container's package index is empty, so apt finds no package until `apt-get update` has run in it.",
		SuggestedAction: "Install with `sudo apt-get update && sudo apt-get install -y <package>` in prepareCommands. If an update already runs before the install, the package's name is wrong for this Ubuntu release.",
		Signals:         []string{signal},
	}
}

func buildWrongPackage(_ string) *topology.DeployFailureClassification {
	return wrongPackage(topology.FailureClassBuild, "build:wrong-pkg-name")
}

func prepareWrongPackage(_ string) *topology.DeployFailureClassification {
	return wrongPackage(topology.FailureClassStart, "prepare:wrong-pkg-name")
}

func wrongPackage(category topology.FailureClass, signal string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        category,
		LikelyCause:     "The package manager does not know a requested package: its name is likely wrong for the base distro.",
		SuggestedAction: "Check the package's exact name on that distro (e.g. `php84-pdo_pgsql` on Alpine, not `php-pgsql`).",
		Signals:         []string{signal},
	}
}

func preparePHPExtension(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassStart,
		LikelyCause:     "PHP extension package name mismatch — Alpine PHP extensions use the version prefix (e.g. `php84-ctype`, not `php-ctype`).",
		SuggestedAction: "Replace `php-<ext>` with `php<major><minor>-<ext>` matching your php@N.N runtime. Built-in extensions (json, tokenizer since PHP 8.0) don't need installing.",
		Signals:         []string{"prepare:php-extension-missing"},
	}
}

func prepareVarWwwMissing(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassStart,
		LikelyCause:     "prepareCommands referenced /var/www before deploy files arrived (prepareCommands run BEFORE the artifact extraction).",
		SuggestedAction: "Use `addToRunPrepare` in zerops.yaml to ship needed files to /home/zerops/ during prepare. /var/www is empty until init.",
		Signals:         []string{"prepare:var-www-missing"},
	}
}

// =============================================================================
// init phase builders
// =============================================================================

func initPortInUse(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassStart,
		LikelyCause:     "Application tried to bind a port that's already in use.",
		SuggestedAction: "Check run.start AND run.initCommands — only one should bind the port. Confirm run.ports[] matches the bound port.",
		Signals:         []string{"init:port-in-use"},
	}
}

func initModuleNotFound(match string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassStart,
		LikelyCause:     fmt.Sprintf("Runtime crashed because a module is missing at start (%s).", match),
		SuggestedAction: "Add the module to deployFiles (so it ships to runtime) OR install in run.initCommands. Build-container node_modules/vendor doesn't auto-carry to runtime.",
		Signals:         []string{"init:module-not-found"},
	}
}

func initDBConnRefused(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassStart,
		LikelyCause:     "Application could not reach its database — DB service may be down or env var points at the wrong host/port.",
		SuggestedAction: "Run `zerops_discover` to confirm the DB service is ACTIVE. Check env vars for ${db_*} refs (zerops_env). Inter-service traffic uses the hostname directly, not localhost.",
		Signals:         []string{"init:db-connection-refused"},
	}
}

func initDBAuthFailed(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassStart,
		LikelyCause:     "Database rejected credentials.",
		SuggestedAction: "Check env vars referencing ${db_user}/${db_password} via zerops_env. Managed DB services own the credentials — copy them into the app's env vars rather than hard-coding.",
		Signals:         []string{"init:db-auth-failed"},
	}
}

func initMissingEnvVar(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassStart,
		LikelyCause:     "Application requires an env var that isn't set on the runtime container.",
		SuggestedAction: "Set via `zerops_env action=set` (recommended) or via zerops.yaml `run.envVariables`. Use ${peer_var} refs for cross-service values.",
		Signals:         []string{"init:missing-env-var"},
	}
}

func initMigrationFailed(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassStart,
		LikelyCause:     "Database migration failed during init.",
		SuggestedAction: "Check DB connectivity first (env vars + DB service status). If the migration runs in run.initCommands, ensure the DB is ACTIVE before deploy. For dependent failures, fix and redeploy — migrations resume from the last successful one.",
		Signals:         []string{"init:migration-failed"},
	}
}

func initBuildPathBaked(match string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassStart,
		LikelyCause:     fmt.Sprintf("Build-time cache baked a /build/source path (%s) into runtime artifacts; the build container's path doesn't exist at runtime.", match),
		SuggestedAction: "Move cache commands like `php artisan config:cache` from buildCommands to run.initCommands so caches resolve runtime paths (/var/www).",
		Signals:         []string{"init:build-path-baked"},
	}
}

func initPermissionDenied(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassStart,
		LikelyCause:     "Runtime tried to write to a path the zerops user can't access.",
		SuggestedAction: "Use `addToRunPrepare` to chown directories during prepare phase, or write under /home/zerops/ which is writable.",
		Signals:         []string{"init:permission-denied"},
	}
}

func initOOMKilled(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassStart,
		LikelyCause:     "Runtime container OOM-killed.",
		SuggestedAction: "Scale up memory: `zerops_scale serviceHostname=<svc> minRam=<higher>`. For Node.js, also consider `--max-old-space-size`.",
		Signals:         []string{runtimeOOMSignal},
	}
}

// =============================================================================
// transport phase builders
// =============================================================================

func transportUploadUnfinished(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category: topology.FailureClassOther,
		LikelyCause: "The upload was still running when its time ran out — slow, not broken; nothing is wrong with the connection. " +
			"The push waits 5 min plus 1 s per MiB it carries (at most 60 min); no build started.",
		SuggestedAction: `Make the upload smaller — the error names its size and largest paths; zerops_knowledge uri="zerops://themes/deploy-upload" says what makes it smaller — then deploy again with zerops_deploy. ` +
			"zerops_deploy is the only push from here: never copy ZCP_API_KEY into a container or `zcli login` with it. " +
			"If the upload cannot be made smaller, tell the person what blocks the deploy.",
		Signals: []string{"transport:upload-unfinished"},
	}
}

func transportUploadClosed(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category: topology.FailureClassOther,
		LikelyCause: "The connection carrying zcli's upload closed before the package was sent (io: read/write on closed pipe); no build started. " +
			"zcli opens the upload first and sends nothing until its `git add -A` has read every file of the tree, so a large tree leaves the upload idle at first.",
		SuggestedAction: "Deploy again unchanged — a second pack often reads the files from cache and starts sending sooner. " +
			`If it closes again, make the upload smaller (the error names its size; zerops_knowledge uri="zerops://themes/deploy-upload"). ` +
			"Never push with zcli yourself or `zcli login` with ZCP_API_KEY.",
		Signals: []string{"transport:zcli-upload-closed"},
	}
}

func transportSSHKilled(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassNetwork,
		LikelyCause:     "SSH process killed (most often OOM on the source container).",
		SuggestedAction: "Scale up the source container: `zerops_scale serviceHostname=<source> minRam=2`. Then retry the deploy.",
		Signals:         []string{"transport:ssh-killed"},
	}
}

func transportSSHUnreachable(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassNetwork,
		LikelyCause:     "Source container unreachable over SSH (connection refused / no route).",
		SuggestedAction: "Verify the source service is ACTIVE via `zerops_discover service=<source>`. If it's not, start it via `zerops_manage action=start`.",
		Signals:         []string{"transport:ssh-unreachable"},
	}
}

func transportGitIdentityMissing(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassConfig,
		LikelyCause:     "Source container's /var/www/.git/ has no user.email/user.name configured — a `git commit` (the git-push flow's, or the user's own) aborts before zcli can push. Common when the service was provisioned via buildFromGit and the upstream clone never set an identity.",
		SuggestedAction: "ZCP normally fills a deploy identity when none is configured (set-if-absent) — if you see this, the safety-net regressed; file a bug. Workaround: `ssh <source> \"cd /var/www && git config user.email agent@zerops.io && git config user.name 'Zerops Agent'\"` and retry.",
		Signals:         []string{"transport:git-identity-missing"},
	}
}

func transportZCLIBinaryBroken(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassOther,
		LikelyCause:     "The platform-provided zcli binary on the source container (/opt/zerops/bin/zcli) is broken — it cannot execute (missing/incompatible interpreter, or the file is absent). This is the platform-owned tooling mount, not an app or ZCP configuration fault.",
		SuggestedAction: "Do NOT attempt to repair or replace anything under /opt/zerops/** — no compat shims (e.g. gcompat), no manual reinstall. It's platform-owned; a broken binary there is report-not-repair. Surface the exact SSH stderr to the user and record it via zerops_workflow action=\"status\" so the incident is visible for platform-side follow-up.",
		Signals:         []string{"transport:zcli-binary-broken"},
	}
}

func transportArchiveSourceChanged(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassOther,
		LikelyCause:     "The source changed while zcli was packing it (archive/tar: write too long) — typically git repacking or a build/watch process writing into the tree. Not a network failure; no build was triggered.",
		SuggestedAction: "Let the writer settle (wait for git gc/repack or stop the process writing into the source tree), then retry the same deploy unchanged.",
		Signals:         []string{"transport:zcli-archive-source-changed"},
	}
}

func transportZCLITTYRequired(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassConfig,
		LikelyCause:     "zcli prompted for terminal input while running over SSH (no TTY).",
		SuggestedAction: "ZCP issues this internally — if you see this, file a bug. As a workaround, retry the deploy; transient state in zcli's config can trigger a one-time prompt.",
		Signals:         []string{"transport:zcli-tty-required"},
	}
}

func transportZCLISetupMismatch(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassConfig,
		LikelyCause:     "zerops.yaml has multiple setup blocks and the deploy didn't pick one — zcli rejected before pushing.",
		SuggestedAction: "Pass setup=<block-name> on zerops_deploy. The valid values are the setup keys declared in zerops.yaml (one block per `setup:` line); they name a build/run profile, not the source/target hostname or recipe role. Cross-deploy from a dev runtime to its stage half typically uses setup=prod or setup=<stage-block-name>.",
		Signals:         []string{"transport:zcli-setup-mismatch"},
	}
}

func transportZCLIUnknownRuntime(match string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassConfig,
		LikelyCause:     fmt.Sprintf("zerops.yaml references a runtime image zcli doesn't recognize (%q).", match),
		SuggestedAction: "Verify the base/stack name against `zerops_knowledge` runtime listing. Common traps: php-nginx is run-only — build.base must be `php@<ver>` (build-capable) paired with `run.base: php-nginx@<ver>` (webserver). Static and nginx are run-only too — build.base needs a real builder runtime (nodejs / go / python).",
		Signals:         []string{"transport:zcli-unknown-runtime"},
	}
}

func transportZCLIAuth(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassCredential,
		LikelyCause:     "Zerops rejected the key that zcli push used.",
		SuggestedAction: "Generate a new access token in the Zerops GUI (Settings → Access Tokens Management) with Custom access per project, this one project at Full access. Replace ZCP_API_KEY where it is set, then restart ZCP.",
		Signals:         []string{"transport:zcli-auth-failed"},
	}
}

func transportGitAuth(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category: topology.FailureClassCredential,
		// The git-receive-pack probe authenticates the credential, so a rejection
		// means the token cannot WRITE to this repo. Name the closed cause-set the
		// agent can act on instead of leaving "Invalid username or token" generic
		// (the read-only "Public repositories" fine-grained-PAT trap dominates;
		// SAML for org repos; a typo'd/expired token or wrong URL fails the same).
		LikelyCause:     "Git remote rejected the push — the credential can't WRITE to this repo. Likeliest: a fine-grained PAT whose Repository access is \"Public repositories\" (read-only — can't push) instead of the specific repo; or (org repos) the PAT not authorized for the org's SAML SSO. A typo'd/expired token or wrong repo URL fails identically. (\"could not read Username … terminal prompts disabled\" is this same rejection surfacing through the credential helper on an empty $GIT_TOKEN — NOT a missing-username problem.)",
		SuggestedAction: "Re-scope or regenerate the PAT at " + topology.GHPATSettingsURL + " — " + topology.GHPATRepoSelectTrap + ", with `" + topology.GHPATPushMinScope + "`; for an org repo also authorize the token for SAML SSO. Then re-supply it (container: the GIT_TOKEN service secret via git-push-setup; local: a cached HTTPS credential / ssh-agent key that can push). NEVER generate a token — ask the user.",
		Signals:         []string{"transport:git-auth-failed"},
	}
}

func transportGitRepoNotFound(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassConfig,
		LikelyCause:     "Git remote returned \"Repository not found\" — the URL is wrong OR the token cannot see the repo (GitHub reports not-found for private repos a fine-grained PAT lacks access to).",
		SuggestedAction: "Confirm the repo URL with the user, then ensure the PAT is scoped to THIS exact repo with `" + topology.GHPATPushMinScope + "` (create/edit at " + topology.GHPATSettingsURL + "). NEVER generate a token — ask the user. Re-call with the corrected URL + PAT.",
		Signals:         []string{"transport:git-repo-not-found"},
	}
}

func transportGitTokenMissing(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassCredential,
		LikelyCause:     "GIT_TOKEN env var missing on the source container.",
		SuggestedAction: "Configure via `zerops_workflow action=\"git-push-setup\" service=\"<svc>\"` — walks through the GIT_TOKEN service secret, credential helper, and remote URL setup (also the rotation + repo-reconstruction owner).",
		Signals:         []string{"transport:git-token-missing"},
	}
}

func transportGitPushStopped(said string) *topology.DeployFailureClassification {
	stop, _ := topology.HQPushStopped(said)
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassConfig,
		LikelyCause:     stop.Why + ".",
		SuggestedAction: stop.Way + " Then push again with zerops_deploy strategy=\"git-push\". Neither the credential nor the network is at fault.",
		Signals:         []string{"transport:git-push-stopped"},
	}
}

func transportGitShallowObjectMissing(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassConfig,
		LikelyCause:     "The source container's git clone is shallow or incomplete (a recipe-bootstrapped service often ships a `--depth 1` clone) and is missing an object the push needs — git can't assemble a complete pack, so the transfer aborts. This is NOT a network or auth fault.",
		SuggestedAction: "Complete the object graph, then re-push. The missing history is only in the repository the clone came from, kept as the remote `" + KeptOriginRemote + "` once origin points elsewhere — a fetch from origin cannot complete it: `zcp git <hostname> fetch --unshallow " + KeptOriginRemote + "`. If that remote is gone or the object is missing there too: flatten to a self-contained snapshot — `zcp git <hostname> checkout --orphan _zcp_flat && zcp git <hostname> add -A && zcp git <hostname> commit -m 'flatten for git-push' && zcp git <hostname> branch -M _zcp_flat main`. Then re-run zerops_deploy strategy=\"git-push\". Do NOT pull/rebase or rotate the PAT — neither addresses a missing local object.",
		Signals:         []string{"transport:git-shallow-object-missing"},
	}
}

func transportGitFileTooLarge(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassConfig,
		LikelyCause:     "A file in the push exceeds the host's file size limit (GH001).",
		SuggestedAction: "Amend or interactively rebase the unpushed commits to remove the oversized file from every commit that contains it. Deleting it in a later commit leaves it in the history. Then push again.",
		Signals:         []string{"transport:git-file-too-large"},
	}
}

func transportGitProtectedBranch(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category: topology.FailureClassConfig,
		LikelyCause: "The remote refused the ref: that branch is protected and this identity is not allowed to push it. " +
			"The push authenticated and the objects transferred — this is NOT a credential fault, and a fresh token cannot change it. " +
			"A repository run this way expects work to arrive as a pull request that a person merges.",
		SuggestedAction: "Do NOT rotate the token or re-run git-push-setup — neither can lift branch protection. " +
			"Push a branch instead and open a pull request against the protected branch: in the source container " +
			"`git checkout -b <topic>` then `git push origin <topic>`, then open the PR through the host's API or web UI and say so in your reply — " +
			"a person reviews and merges. If you believe this branch should be directly pushable, that is a repository setting only its owner can change; ask rather than retrying.",
		Signals: []string{"transport:git-protected-branch"},
	}
}

func transportGitNonFastForward(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:    topology.FailureClassConfig,
		LikelyCause: "Git remote rejected the push as non-fast-forward — the remote branch has commits the local push does not (the repo was pre-seeded with a README/license, or something else pushed).",
		// GF-11: this is a user decision (rebase / merge / replace-remote),
		// never zcp's to make automatically. The GIT_PUSH_NON_FAST_FORWARD
		// error this signal accompanies carries the structured `next` block
		// with the named options and their exact commands — zcp
		// never runs any of them on the user's behalf.
		SuggestedAction: "Read the GIT_PUSH_NON_FAST_FORWARD error's `next` block for the named options (rebase / merge / replace-remote) and their exact commands. zcp will not choose for you and never force-pushes or merges on its own — surface the choice to the user, or run the option they pick, then re-run zerops_deploy strategy=\"git-push\".",
		Signals:         []string{"transport:git-non-fast-forward"},
	}
}

// =============================================================================
// preflight phase builders
// =============================================================================

func preflightInvalidZeropsYml(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassConfig,
		LikelyCause:     "zerops.yaml rejected by the platform validator.",
		SuggestedAction: "Read apiMeta for field-level reasons. Most rejections are missing/misnamed setup, deployFiles type mismatch, or unknown base image.",
		Signals:         []string{"preflight:invalid-zerops-yaml"},
	}
}

func preflightDM2(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassConfig,
		LikelyCause:     "Self-deploy with narrower-than-`[.]` deployFiles destroys the source container's working tree (DM-2 invariant).",
		SuggestedAction: "Set `build.deployFiles: [.]` for the self-deploy setup. To cherry-pick build output, use cross-deploy (sourceService != targetService) or strategy=git-push.",
		Signals:         []string{"preflight:dm2-self-deploy-narrow"},
	}
}

func preflightPrerequisite(_ string) *topology.DeployFailureClassification {
	return &topology.DeployFailureClassification{
		Category:        topology.FailureClassConfig,
		LikelyCause:     "A pre-flight prerequisite was missing (zerops.yaml file, GIT_TOKEN, committed code, etc.).",
		SuggestedAction: "Read the error suggestion field — it names the specific missing prerequisite and the fix.",
		Signals:         []string{"preflight:prerequisite"},
	}
}
