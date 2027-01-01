// Tests for: ops/deploy_failure.go + deploy_failure_signals.go — the
// DeployFailureClassification pipeline. Table-driven so adding a new
// signal goes alongside its fixture in one PR.
//
// Each case names the signal id it expects to fire (or empty for the
// phase baseline) and a representative log/error sample. Coverage
// targets: every signal in failureSignals() has at least one case
// here; phase baselines have one case each.
package ops

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

func TestClassifyDeployFailure_Build(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name                     string
		input                    FailureInput
		wantCategory             topology.FailureClass
		wantSignal               string
		wantInCause              string
		wantInSuggestedAction    string
		wantNotInSuggestedAction string
	}{
		{
			name: "command-not-found",
			input: FailureInput{
				Phase:     PhaseBuild,
				BuildLogs: []string{"+ thisbinaryisnotreal_xy42", "/bin/sh: 1: thisbinaryisnotreal_xy42: not found"},
			},
			wantCategory: topology.FailureClassBuild,
			wantSignal:   "build:command-not-found",
			wantInCause:  "binary that doesn't exist",
		},
		{
			// R6-P1: a build command whose FILE OPERAND is missing (cp/mv
			// source absent, deployFiles referencing build output that
			// wasn't produced — e.g. nextjs `cp -r public dist` with no
			// public/) must NOT classify as build:command-not-found
			// ("install a binary"). The cp-stat case is correctly handled
			// in PREPARE phase by prepare:var-www-missing; the gap was the
			// BUILD phase, where `No such file or directory` rode the
			// command-not-found regex. Surfaced by deploy-failure-recovery-
			// hint-and-classifier-gaps Finding 2 + the nextjs build error.
			name: "build-operand-missing-not-command",
			input: FailureInput{
				Phase:     PhaseBuild,
				BuildLogs: []string{"+ cp -r public dist", "cp: cannot stat 'public': No such file or directory"},
			},
			wantCategory:             topology.FailureClassBuild,
			wantSignal:               "build:operand-missing",
			wantInCause:              "does not exist",
			wantNotInSuggestedAction: "Install the binary",
		},
		{
			name: "apt-without-update",
			input: FailureInput{
				Phase:     PhaseBuild,
				BuildLogs: []string{"E: Package 'sqlite3' has no installation candidate"},
			},
			wantCategory:          topology.FailureClassBuild,
			wantSignal:            "build:apt-package-not-found",
			wantInCause:           "index is empty",
			wantInSuggestedAction: "sudo apt-get update && sudo apt-get install",
		},
		{
			name: "npm-package-missing",
			input: FailureInput{
				Phase:     PhaseBuild,
				BuildLogs: []string{"npm ERR! 404 Not Found - GET https://registry.npmjs.org/@scope%2fpkg-typo"},
			},
			wantCategory: topology.FailureClassBuild,
			wantSignal:   "build:npm-package-missing",
			wantInCause:  "npm could not resolve",
		},
		{
			// Brownfield gotcha: repo has no committed package-lock.json
			// but buildCommands runs `npm ci`. npm refuses with EUSAGE
			// before any package resolve happens. Surfaced by
			// flow-eval-local brownfield-existing-node-app suite
			// 20260507-133912 — the agent fell to the build baseline
			// and had to read zerops_events to learn the real cause.
			name: "npm-ci-missing-lockfile",
			input: FailureInput{
				Phase: PhaseBuild,
				BuildLogs: []string{
					"npm error code EUSAGE",
					"npm error",
					"npm error The `npm ci` command can only install with an existing package-lock.json or",
					"npm error npm-shrinkwrap.json with lockfileVersion >= 1.",
				},
			},
			wantCategory: topology.FailureClassBuild,
			wantSignal:   "build:npm-ci-missing-lockfile",
			wantInCause:  "no package-lock.json",
		},
		{
			name: "module-not-found",
			input: FailureInput{
				Phase:     PhaseBuild,
				BuildLogs: []string{"Error: Cannot find module 'express'", "Require stack:"},
			},
			wantCategory: topology.FailureClassBuild,
			wantSignal:   "build:module-not-found",
		},
		{
			name: "go-mod-tidy-needed",
			input: FailureInput{
				Phase:     PhaseBuild,
				BuildLogs: []string{"go: github.com/foo/bar@v0.1.0: missing go.sum entry"},
			},
			wantCategory: topology.FailureClassBuild,
			wantSignal:   "build:go-module-error",
		},
		{
			name: "composer-class-missing",
			input: FailureInput{
				Phase:     PhaseBuild,
				BuildLogs: []string{"PHP Fatal error: Class 'App\\Foo' not found in /build/source/index.php"},
			},
			wantCategory: topology.FailureClassBuild,
			wantSignal:   "build:composer-missing",
		},
		{
			name: "build-oom",
			input: FailureInput{
				Phase:     PhaseBuild,
				BuildLogs: []string{"webpack compiling...", "Killed"},
			},
			wantCategory: topology.FailureClassBuild,
			wantSignal:   "build:oom-killed",
		},
		{
			name: "build-baseline-no-pattern",
			input: FailureInput{
				Phase:     PhaseBuild,
				BuildLogs: []string{"some unrecognized build chatter"},
			},
			wantCategory: topology.FailureClassBuild,
			wantSignal:   "phase:build",
		},
		// H3a: when build fails before any logs were captured (sub-10s
		// exits), baseline must NOT direct the agent to read buildLogs —
		// they're empty. Eval evidence:
		// greenfield-fullstack-multi-runtime in suite 20260505-151844.
		{
			// VERIFY-reserved-names.md §C — empty-logs <10s case is
			// dominated by reserved-env-name rejections (HOSTNAME/Path/path
			// in run.envVariables). Baseline must point at that trap, NOT
			// at buildCommands bisection.
			name: "build-baseline-empty-logs",
			input: FailureInput{
				Phase:     PhaseBuild,
				BuildLogs: nil,
			},
			wantCategory:             topology.FailureClassBuild,
			wantSignal:               "phase:build",
			wantInSuggestedAction:    "reserved key in run.envVariables",
			wantNotInSuggestedAction: "Read buildLogs",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ClassifyDeployFailure(tc.input)
			assertClassification(t, got, tc.wantCategory, tc.wantSignal, tc.wantInCause)
			if tc.wantInSuggestedAction != "" && got != nil &&
				!strings.Contains(got.SuggestedAction, tc.wantInSuggestedAction) {
				t.Errorf("SuggestedAction %q must contain %q",
					got.SuggestedAction, tc.wantInSuggestedAction)
			}
			if tc.wantNotInSuggestedAction != "" && got != nil &&
				strings.Contains(got.SuggestedAction, tc.wantNotInSuggestedAction) {
				t.Errorf("SuggestedAction %q must not contain %q (logs unavailable)",
					got.SuggestedAction, tc.wantNotInSuggestedAction)
			}
		})
	}
}

func TestClassifyDeployFailure_JavaScriptHeapMemoryFailure(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		input        FailureInput
		wantCategory topology.FailureClass
		wantSignal   string
	}{
		{
			name: "A JavaScript heap OOM during build is a build memory failure with the Node.js heap remedy",
			input: FailureInput{
				Phase:     PhaseBuild,
				BuildLogs: []string{"FATAL ERROR: Reached heap limit Allocation failed - JavaScript heap out of memory"},
			},
			wantCategory: topology.FailureClassBuild,
			wantSignal:   "build:oom-killed",
		},
		{
			name: "A JavaScript heap OOM during init remains a start memory failure with the Node.js heap remedy",
			input: FailureInput{
				Phase:       PhaseInit,
				RuntimeLogs: []string{"FATAL ERROR: Reached heap limit Allocation failed - JavaScript heap out of memory"},
			},
			wantCategory: topology.FailureClassStart,
			wantSignal:   "init:oom-killed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ClassifyDeployFailure(tc.input)
			if got == nil {
				t.Fatal("ASSERTION: a JavaScript heap OOM has a memory classification")
			}
			if got.Category != tc.wantCategory || !slices.Contains(got.Signals, tc.wantSignal) {
				t.Errorf("ASSERTION: classification = %s %v, want %s %s", got.Category, got.Signals, tc.wantCategory, tc.wantSignal)
			}
			if !strings.Contains(got.SuggestedAction, "--max-old-space-size") {
				t.Errorf("ASSERTION: remedy = %q, want the Node.js --max-old-space-size hint", got.SuggestedAction)
			}
		})
	}
}

func TestClassifyDeployFailure_Prepare(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name                     string
		input                    FailureInput
		wantCategory             topology.FailureClass
		wantSignal               string
		wantNotInSuggestedAction string
	}{
		{
			name: "missing-sudo",
			input: FailureInput{
				Phase:     PhasePrepare,
				BuildLogs: []string{"ERROR: Unable to lock database: Permission denied"},
			},
			wantCategory: topology.FailureClassStart,
			wantSignal:   "prepare:missing-sudo",
		},
		{
			name: "wrong-pkg-name",
			input: FailureInput{
				Phase:     PhasePrepare,
				BuildLogs: []string{"ERROR: unable to select packages: imagemagick-devel (no such package):"},
			},
			wantCategory: topology.FailureClassStart,
			wantSignal:   "prepare:wrong-pkg-name",
		},
		{
			name: "apt-without-update",
			input: FailureInput{
				Phase:     PhasePrepare,
				BuildLogs: []string{"E: Unable to locate package php8.4-gd"},
			},
			wantCategory: topology.FailureClassStart,
			wantSignal:   "prepare:apt-package-not-found",
		},
		{
			name: "php-extension-prefix",
			input: FailureInput{
				Phase:     PhasePrepare,
				BuildLogs: []string{"ERROR: unable to select packages: php-ctype (no such package):"},
			},
			wantCategory: topology.FailureClassStart,
			wantSignal:   "prepare:php-extension-missing",
		},
		{
			name: "var-www-missing-during-prepare",
			input: FailureInput{
				Phase:     PhasePrepare,
				BuildLogs: []string{"cp: cannot stat '/var/www/storage': No such file or directory"},
			},
			wantCategory: topology.FailureClassStart,
			wantSignal:   "prepare:var-www-missing",
		},
		{
			name: "prepare-baseline",
			input: FailureInput{
				Phase:     PhasePrepare,
				BuildLogs: []string{"some prepare chatter"},
			},
			wantCategory: topology.FailureClassStart,
			wantSignal:   "phase:prepare",
		},
		// H3a parity: prepare baseline must condition SuggestedAction on
		// hasLogs same way the build baseline does (commit 410c419f).
		// Empty BuildLogs → SuggestedAction must NOT direct the agent at
		// non-existent buildLogs. Codex fresh review surfaced this as the
		// missed test gap from the original H3a sweep — the production
		// fix is correct (deploy_failure.go:143-153 already conditions),
		// just untested. This row regression-locks it.
		{
			name: "prepare-baseline-empty-logs",
			input: FailureInput{
				Phase:     PhasePrepare,
				BuildLogs: nil,
			},
			wantCategory:             topology.FailureClassStart,
			wantSignal:               "phase:prepare",
			wantNotInSuggestedAction: "Read buildLogs",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ClassifyDeployFailure(tc.input)
			assertClassification(t, got, tc.wantCategory, tc.wantSignal, "")
			if tc.wantNotInSuggestedAction != "" && got != nil &&
				strings.Contains(got.SuggestedAction, tc.wantNotInSuggestedAction) {
				t.Errorf("SuggestedAction %q must not contain %q (logs unavailable)",
					got.SuggestedAction, tc.wantNotInSuggestedAction)
			}
		})
	}
}

func TestClassifyDeployFailure_Init(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		input        FailureInput
		wantCategory topology.FailureClass
		wantSignal   string
	}{
		{
			name: "port-in-use",
			input: FailureInput{
				Phase:       PhaseInit,
				RuntimeLogs: []string{"node:events:494", "Error: listen EADDRINUSE: address already in use :::3000"},
			},
			wantCategory: topology.FailureClassStart,
			wantSignal:   "init:port-in-use",
		},
		{
			name: "module-not-found-runtime",
			input: FailureInput{
				Phase:       PhaseInit,
				RuntimeLogs: []string{"Error: Cannot find module 'pg'", "Require stack:", "- /var/www/server.js"},
			},
			wantCategory: topology.FailureClassStart,
			wantSignal:   "init:module-not-found",
		},
		{
			name: "db-conn-refused-postgres",
			input: FailureInput{
				Phase:       PhaseInit,
				RuntimeLogs: []string{"could not connect to server: Connection refused (0x0000274D/10061)", "Is the server running on host \"db\" (10.0.0.5) and accepting TCP/IP connections on port 5432?"},
			},
			wantCategory: topology.FailureClassStart,
			wantSignal:   "init:db-connection-refused",
		},
		{
			name: "db-auth-failed-postgres",
			input: FailureInput{
				Phase:       PhaseInit,
				RuntimeLogs: []string{"FATAL: password authentication failed for user \"app\""},
			},
			wantCategory: topology.FailureClassStart,
			wantSignal:   "init:db-auth-failed",
		},
		{
			name: "missing-env-var",
			input: FailureInput{
				Phase:       PhaseInit,
				RuntimeLogs: []string{"Error: Environment variable JWT_SECRET required"},
			},
			wantCategory: topology.FailureClassStart,
			wantSignal:   "init:missing-env-var",
		},
		{
			name: "migration-failed",
			input: FailureInput{
				Phase:       PhaseInit,
				RuntimeLogs: []string{"Migration 2026_04_01_create_users failed: column already exists"},
			},
			wantCategory: topology.FailureClassStart,
			wantSignal:   "init:migration-failed",
		},
		{
			name: "build-path-baked-into-cache",
			input: FailureInput{
				Phase:       PhaseInit,
				RuntimeLogs: []string{"include(/build/source/bootstrap/cache/services.php): failed to open"},
			},
			wantCategory: topology.FailureClassStart,
			wantSignal:   "init:build-path-baked",
		},
		{
			name: "permission-denied-runtime",
			input: FailureInput{
				Phase:       PhaseInit,
				RuntimeLogs: []string{"Error: EACCES: permission denied, mkdir '/var/log/app'"},
			},
			wantCategory: topology.FailureClassStart,
			wantSignal:   "init:permission-denied",
		},
		{
			name: "init-oom-node",
			input: FailureInput{
				Phase:       PhaseInit,
				RuntimeLogs: []string{"<--- JS stacktrace --->", "FATAL ERROR: Reached heap limit Allocation failed - JavaScript heap out of memory"},
			},
			wantCategory: topology.FailureClassStart,
			wantSignal:   "init:oom-killed",
		},
		{
			name: "init-baseline",
			input: FailureInput{
				Phase:       PhaseInit,
				RuntimeLogs: []string{"some unrecognized init chatter"},
			},
			wantCategory: topology.FailureClassStart,
			wantSignal:   "phase:init",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ClassifyDeployFailure(tc.input)
			assertClassification(t, got, tc.wantCategory, tc.wantSignal, "")
		})
	}
}

// witness: internal/ops/deploy_failure_signals.go | terminal prompts disabled|The requested URL returned error: 403\b → terminal prompts disabled
func TestClassifyDeployFailure_Transport(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		input        FailureInput
		wantCategory topology.FailureClass
		wantSignal   string
	}{
		{
			name: "ssh-killed-oom",
			input: FailureInput{
				Phase: PhaseTransport,
				TransportErr: &platform.SSHExecError{
					Hostname: "builder",
					Output:   "compiling...",
					Err:      errors.New("signal: killed"),
				},
			},
			wantCategory: topology.FailureClassNetwork,
			wantSignal:   "transport:ssh-killed",
		},
		{
			name: "ssh-unreachable",
			input: FailureInput{
				Phase: PhaseTransport,
				TransportErr: &platform.SSHExecError{
					Hostname: "src",
					Err:      errors.New("dial tcp 10.0.0.5:22: connect: connection refused"),
				},
			},
			wantCategory: topology.FailureClassNetwork,
			wantSignal:   "transport:ssh-unreachable",
		},
		{
			name: "zcli-tty-required",
			input: FailureInput{
				Phase: PhaseTransport,
				TransportErr: &platform.SSHExecError{
					Hostname: "src",
					Output:   "✓ Parsing zerops.yml\n✗ ERR allowed only in interactive terminal",
					Err:      errors.New("exit status 1"),
				},
			},
			wantCategory: topology.FailureClassConfig,
			wantSignal:   "transport:zcli-tty-required",
		},
		{
			name: "zcli-auth-failed-zcli",
			input: FailureInput{
				Phase:    PhaseTransport,
				Strategy: "zcli",
				TransportErr: &platform.SSHExecError{
					Hostname: "src",
					Output:   "✗ ERR unauthorized: invalid token",
					Err:      errors.New("exit status 1"),
				},
			},
			wantCategory: topology.FailureClassCredential,
			wantSignal:   "transport:zcli-auth-failed",
		},
		{
			name:         "git-http-forbidden",
			input:        failedGitPush("fatal: unable to access 'https://example.test/': The requested URL returned error: 403", "exit status 128"),
			wantCategory: topology.FailureClassCredential,
			wantSignal:   "transport:git-auth-failed",
		},
		{
			name:         "git-auth-failed-push-git",
			input:        failedGitPush("remote: HTTP Basic: Access denied\nfatal: Authentication failed for 'https://github.com/foo/bar.git/'", "exit status 128"),
			wantCategory: topology.FailureClassCredential,
			wantSignal:   "transport:git-auth-failed",
		},
		{
			// "Repository not found" — a distinct cause from a rejected
			// password: wrong URL OR a private repo the PAT cannot see (B6).
			name:         "git-repo-not-found-push-git",
			input:        failedGitPush("remote: Repository not found.\nfatal: repository 'https://github.com/foo/bar.git/' not found", "exit status 128"),
			wantCategory: topology.FailureClassConfig,
			wantSignal:   "transport:git-repo-not-found",
		},
		{
			// A non-fast-forward push rejection (remote has commits the
			// local push lacks). NOT auth, NOT network — the choice
			// (rebase/merge/replace-remote) belongs to the user, never
			// zcp. Pre-fix this fell through to the transport baseline
			// (category=network), which sent the agent chasing
			// connectivity/PAT instead of the real cause.
			name:         "git-non-fast-forward-push-git",
			input:        failedGitPush(" ! [rejected]        main -> main (fetch first)\nerror: failed to push some refs to 'https://github.com/foo/bar'\nhint: Updates were rejected because the remote contains work that you do not\nhint: have locally.", "exit status 1"),
			wantCategory: topology.FailureClassConfig,
			wantSignal:   "transport:git-non-fast-forward",
		},
		{
			// A protected-branch rejection. The push was authenticated and the
			// objects transferred fine — the server's pre-receive hook refused
			// the ref. NOT auth: a fresh PAT can never fix it, and the standing
			// "auth rejected -> re-run git-push-setup with a fresh PAT" advice
			// sends the agent round a token-minting loop. The fix is a branch
			// and a pull request. Measured on a user's own self-hosted forge
			// whose `main` was protected with the agent off the push whitelist.
			name:         "git-protected-branch-self-hosted-push-git",
			input:        failedGitPush("remote: Gitea: Not allowed to push to protected branch main\n ! [remote rejected] main -> main (pre-receive hook declined)\nerror: failed to push some refs to 'https://git.example.com/mate/shortlink'", "exit status 1"),
			wantCategory: topology.FailureClassConfig,
			wantSignal:   "transport:git-protected-branch",
		},
		{
			// The same wall on GitHub, which names it GH006.
			name:         "git-protected-branch-github-push-git",
			input:        failedGitPush("remote: error: GH006: Protected branch update failed for refs/heads/main.\n ! [remote rejected] main -> main (protected branch hook declined)", "exit status 1"),
			wantCategory: topology.FailureClassConfig,
			wantSignal:   "transport:git-protected-branch",
		},
		{
			// GitLab's phrasing, so the signal is not one vendor's wording.
			name:         "git-protected-branch-gitlab-push-git",
			input:        failedGitPush("remote: GitLab: You are not allowed to push code to protected branches on this project.\n ! [remote rejected] main -> main (pre-receive hook declined)", "exit status 1"),
			wantCategory: topology.FailureClassConfig,
			wantSignal:   "transport:git-protected-branch",
		},
		{
			// F1c: a shallow/incomplete recipe clone missing a delta-base
			// object — the push aborts with "did not receive expected object".
			// NOT network/auth (p2 #2 misclassified it as network → the agent
			// chased connectivity/PAT). Must classify as config (local repo fix).
			name:         "git-shallow-object-missing-push-git",
			input:        failedGitPush("Enumerating objects: 5, done.\nremote: error: unpack failed: unpack-objects abnormal exit\nfatal: did not receive expected object b93b603d4f2c", "exit status 1"),
			wantCategory: topology.FailureClassConfig,
			wantSignal:   "transport:git-shallow-object-missing",
		},
		{
			name: "git-token-missing",
			input: FailureInput{
				Phase:    PhaseTransport,
				Strategy: "git-push",
				APIErr: platform.NewPlatformError(
					platform.ErrGitTokenMissing,
					"GIT_TOKEN missing",
					"Set via zerops_workflow git-push-setup",
				),
			},
			wantCategory: topology.FailureClassCredential,
			wantSignal:   "transport:git-token-missing",
		},
		{
			name: "transport-baseline",
			input: FailureInput{
				Phase:        PhaseTransport,
				TransportErr: errors.New("some unrecognized transport error"),
			},
			wantCategory: topology.FailureClassNetwork,
			wantSignal:   "phase:transport",
		},
		// H1: zcli's local arg validation rejects multi-setup yaml when
		// --setup is omitted. zcli reaches the platform fine, then refuses
		// to push because no setup block matches the target. Pre-fix, this
		// fell through to PhaseTransport baseline → category=network +
		// "Transport-layer error reaching the platform" — sent agents
		// chasing connectivity issues for a yaml-config error. Eval
		// evidence: cross-deploy-stage-promote-from-dev in suite
		// 20260505-151844. Same defect class as
		// `transport:zcli-auth-failed` (commit 821f6113 swept that one).
		{
			name: "zcli-setup-mismatch",
			input: FailureInput{
				Phase: PhaseTransport,
				TransportErr: &platform.SSHExecError{
					Hostname: "appdev",
					Output:   "✓ Parsing zerops.yml\n✗ ERR Cannot find corresponding setup in zerops.yaml, please select with --setup",
					Err:      errors.New("exit status 1"),
				},
			},
			wantCategory: topology.FailureClassConfig,
			wantSignal:   "transport:zcli-setup-mismatch",
		},
		{
			name: "zcli-unknown-base",
			input: FailureInput{
				Phase: PhaseTransport,
				TransportErr: &platform.SSHExecError{
					Hostname: "appdev",
					Output:   "✗ ERR unknown base php-nginx@8.4 — see zcli stack list",
					Err:      errors.New("exit status 1"),
				},
			},
			wantCategory: topology.FailureClassConfig,
			wantSignal:   "transport:zcli-unknown-runtime",
		},
		// B13: git identity errors used to fall through to the network
		// baseline because no signal recognized them. The agent then
		// chased "Transport-layer error reaching the platform" hints
		// (VPN / connectivity) when the actual fix was a git config
		// inside /var/www/.git/. Three regex variants cover the messages
		// modern git emits when user.email / user.name aren't set.
		{
			name: "git-identity-missing-auto-detect",
			input: FailureInput{
				Phase: PhaseTransport,
				TransportErr: &platform.SSHExecError{
					Hostname: "appdev",
					Output:   "[main (root-commit) abc123] deploy\nfatal: unable to auto-detect email address (got 'zerops@runtime.(none)')",
					Err:      errors.New("exit status 128"),
				},
			},
			wantCategory: topology.FailureClassConfig,
			wantSignal:   "transport:git-identity-missing",
		},
		{
			name: "git-identity-missing-empty-ident",
			input: FailureInput{
				Phase: PhaseTransport,
				TransportErr: &platform.SSHExecError{
					Hostname: "appdev",
					Output:   "fatal: empty ident name (for <>) not allowed",
					Err:      errors.New("exit status 128"),
				},
			},
			wantCategory: topology.FailureClassConfig,
			wantSignal:   "transport:git-identity-missing",
		},
		{
			name: "git-identity-missing-tell-me-who",
			input: FailureInput{
				Phase: PhaseTransport,
				TransportErr: &platform.SSHExecError{
					Hostname: "appdev",
					Output:   "*** Please tell me who you are.\nRun\n  git config --global user.email \"you@example.com\"",
					Err:      errors.New("exit status 128"),
				},
			},
			wantCategory: topology.FailureClassConfig,
			wantSignal:   "transport:git-identity-missing",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ClassifyDeployFailure(tc.input)
			assertClassification(t, got, tc.wantCategory, tc.wantSignal, "")
		})
	}
}

// witness: internal/ops/deploy_failure_signals.go | `\berror: GH001:` → `\bGH001:`
func TestClassifyDeployFailure_LPFileLimit_FileSizeTakesPrecedenceOverHookDecline(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, refusal, signal, action string }{
		{"oversized file", "remote: error: GH001: Large files detected.", "transport:git-file-too-large", "every commit"},
		{"large file only warned of", "remote: warning: GH001: Large files detected.\nremote: error: GH006: Protected branch update failed for refs/heads/main.", "transport:git-protected-branch", "pull request"},
		{"protected branch", "remote: error: GH006: Protected branch update failed for refs/heads/main.", "transport:git-protected-branch", "pull request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			output := tc.refusal + "\n ! [remote rejected] main -> main (pre-receive hook declined)"
			got := ClassifyDeployFailure(failedGitPush(output, "exit status 1"))
			assertClassification(t, got, topology.FailureClassConfig, tc.signal, "")
			if !strings.Contains(got.SuggestedAction, tc.action) {
				t.Errorf("SuggestedAction = %q, want %q", got.SuggestedAction, tc.action)
			}
		})
	}
}

// failedGitPush is a git push over ssh that ended in exit with output.
func failedGitPush(output, exit string) FailureInput {
	return FailureInput{
		Phase:        PhaseTransport,
		Strategy:     "git-push",
		TransportErr: &platform.SSHExecError{Hostname: "app", Output: output, Err: errors.New(exit)},
	}
}

func TestClassifyDeployFailure_Preflight(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		input        FailureInput
		wantCategory topology.FailureClass
		wantSignal   string
	}{
		{
			name: "dm2-narrow-deployfiles",
			input: FailureInput{
				Phase: PhasePreflight,
				APIErr: platform.NewPlatformError(
					platform.ErrInvalidZeropsYml,
					`self-deploy setup "appdev": deployFiles must be [.] or [./]`,
					"Set deployFiles: [.] for self-deploy.",
				),
			},
			wantCategory: topology.FailureClassConfig,
			wantSignal:   "preflight:dm2-self-deploy-narrow",
		},
		{
			name: "invalid-yaml-baseline",
			input: FailureInput{
				Phase: PhasePreflight,
				APIErr: platform.NewPlatformError(
					platform.ErrInvalidZeropsYml,
					"yaml validation failed",
					"see apiMeta",
				),
			},
			wantCategory: topology.FailureClassConfig,
			wantSignal:   "preflight:invalid-zerops-yaml",
		},
		{
			name: "prerequisite-missing",
			input: FailureInput{
				Phase: PhasePreflight,
				APIErr: platform.NewPlatformError(
					platform.ErrPrerequisiteMissing,
					"zcli not in PATH",
					"install zcli",
				),
			},
			wantCategory: topology.FailureClassConfig,
			wantSignal:   "preflight:prerequisite",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ClassifyDeployFailure(tc.input)
			assertClassification(t, got, tc.wantCategory, tc.wantSignal, "")
		})
	}
}

// TestClassifyDeployFailure_NoPhase pins that classification refuses to run
// without a phase — the field is required, no guessing from logs alone.
func TestClassifyDeployFailure_NoPhase(t *testing.T) {
	t.Parallel()
	got := ClassifyDeployFailure(FailureInput{
		BuildLogs: []string{"some logs"},
	})
	if got != nil {
		t.Errorf("expected nil for missing phase, got %+v", got)
	}
}

// TestClassifyDeployFailure_GitAuthRejected_EnumeratesClosedCauseSet pins the
// F7 enrichment. A git-push auth rejection — which BOTH the deploy path and the
// git-push-setup write-auth probe route through transportGitAuth — must name the
// closed cause-set the agent can act on (the read-only "Public repositories" PAT
// trap; SAML for org repos) and derive the re-scope link + push-minimum scope
// from the single topology owner, not a hand-authored duplicate.
func TestClassifyDeployFailure_GitAuthRejected_EnumeratesClosedCauseSet(t *testing.T) {
	t.Parallel()
	got := ClassifyDeployFailure(FailureInput{
		Phase:    PhaseTransport,
		Strategy: "git-push",
		TransportErr: &platform.SSHExecError{
			Hostname: "appdev",
			Output:   "remote: HTTP Basic: Access denied\nfatal: Authentication failed for 'https://github.com/foo/bar.git/'",
			Err:      errors.New("exit status 128"),
		},
	})
	if got == nil {
		t.Fatal("expected a classification")
	}
	if got.Category != topology.FailureClassCredential {
		t.Errorf("git-auth rejection must stay credential-class; got %s", got.Category)
	}
	// Names the likeliest cause: the read-only "Public repositories" PAT trap.
	if !strings.Contains(got.LikelyCause, "Public repositories") {
		t.Errorf("LikelyCause must name the read-only Public-repositories PAT trap; got: %s", got.LikelyCause)
	}
	// Recovery derives link + push-min scope from the topology owner + names SAML.
	for _, want := range []string{topology.GHPATSettingsURL, topology.GHPATPushMinScope, "SAML"} {
		if !strings.Contains(got.SuggestedAction, want) {
			t.Errorf("SuggestedAction missing %q; got: %s", want, got.SuggestedAction)
		}
	}
	// Still refuses to fabricate a token.
	if !strings.Contains(got.SuggestedAction, "NEVER generate") {
		t.Errorf("SuggestedAction must keep the never-fabricate contract; got: %s", got.SuggestedAction)
	}
}

// TestClassifyDeployFailure_RepoNotFound_DerivesScopeFromOwner pins that the
// repo-not-found recovery derives its PAT link + push-min scope from the same
// topology owner (the hand-authored duplicate at transportGitRepoNotFound is
// retired), so the link/scope can't drift from ghPATScopeRecommendation.
func TestClassifyDeployFailure_RepoNotFound_DerivesScopeFromOwner(t *testing.T) {
	t.Parallel()
	got := ClassifyDeployFailure(FailureInput{
		Phase:    PhaseTransport,
		Strategy: "git-push",
		TransportErr: &platform.SSHExecError{
			Hostname: "appdev",
			Output:   "remote: Repository not found.\nfatal: repository 'https://github.com/foo/bar.git/' not found",
			Err:      errors.New("exit status 128"),
		},
	})
	if got == nil {
		t.Fatal("expected a classification")
	}
	for _, want := range []string{topology.GHPATSettingsURL, topology.GHPATPushMinScope} {
		if !strings.Contains(got.SuggestedAction, want) {
			t.Errorf("SuggestedAction missing %q (must derive from topology owner); got: %s", want, got.SuggestedAction)
		}
	}
}

// TestClassifyDeployFailure_ZcliCannotExecute_PlatformTooling pins the fix for
// a live incident (owner-reported, root-caused): a platform-provided
// /opt/zerops/bin/zcli on an app container was a broken (dev-built,
// glibc-linked) binary. bash's exec failure — "cannot execute: required
// file not found" — matched no signal and fell through to the transport
// baseline (category=network, "Transport-layer error reaching the
// platform"), pointing the agent at connectivity for a broken binary. This
// must classify distinctly, name the broken platform binary, and steer the
// agent to report it — NEVER to repair/replace anything under
// /opt/zerops/**.
func TestClassifyDeployFailure_ZcliCannotExecute_PlatformTooling(t *testing.T) {
	t.Parallel()
	got := ClassifyDeployFailure(FailureInput{
		Phase: PhaseTransport,
		TransportErr: &platform.SSHExecError{
			Hostname: "appdev",
			Output:   "/bin/bash: line 1: /opt/zerops/bin/zcli: cannot execute: required file not found",
			Err:      errors.New("exit status 126"),
		},
	})
	if got == nil {
		t.Fatal("expected a classification")
	}
	if got.Category == topology.FailureClassNetwork {
		t.Errorf("must NOT classify a broken zcli binary as network; got Category=%s", got.Category)
	}
	if !slices.Contains(got.Signals, "transport:zcli-binary-broken") {
		t.Errorf("Signals %v missing transport:zcli-binary-broken", got.Signals)
	}
	for _, want := range []string{"zcli", "broken"} {
		if !strings.Contains(got.LikelyCause, want) {
			t.Errorf("LikelyCause must name the broken platform zcli binary (missing %q); got: %s", want, got.LikelyCause)
		}
	}
	for _, want := range []string{"report", "/opt/zerops"} {
		if !strings.Contains(got.SuggestedAction, want) {
			t.Errorf("SuggestedAction must direct the agent to report, not repair (missing %q); got: %s", want, got.SuggestedAction)
		}
	}
	for _, forbidden := range []string{"sudo apk add", "sudo apt-get install"} {
		if strings.Contains(got.SuggestedAction, forbidden) {
			t.Errorf("SuggestedAction must NEVER instruct the agent to install/patch the platform mount (found %q); got: %s", forbidden, got.SuggestedAction)
		}
	}
}

// TestClassifyDeployFailure_NotAuthorized_CaseInsensitive pins that zcli's
// actual auth-rejection output — "✗ ERR Not authorized" (capital N, capital
// E) — matches the transport:zcli-auth-failed signal. The signal's regex was
// case-sensitive and only matched lowercase "unauthorized", so zcli's real
// output fell through to the network baseline instead of the credential
// classification.
func TestClassifyDeployFailure_NotAuthorized_CaseInsensitive(t *testing.T) {
	t.Parallel()
	got := ClassifyDeployFailure(FailureInput{
		Phase:    PhaseTransport,
		Strategy: "zcli",
		TransportErr: &platform.SSHExecError{
			Hostname: "appdev",
			Output:   "✓ Parsing zerops.yml\n✗ ERR Not authorized",
			Err:      errors.New("exit status 1"),
		},
	})
	if got == nil {
		t.Fatal("expected a classification")
	}
	if got.Category != topology.FailureClassCredential {
		t.Errorf("Category = %q, want %q", got.Category, topology.FailureClassCredential)
	}
	if !slices.Contains(got.Signals, "transport:zcli-auth-failed") {
		t.Errorf("Signals %v missing transport:zcli-auth-failed", got.Signals)
	}
}

func assertClassification(t *testing.T, got *topology.DeployFailureClassification, wantCategory topology.FailureClass, wantSignal string, wantInCause string) {
	t.Helper()
	if got == nil {
		t.Fatalf("expected classification, got nil")
	}
	if got.Category != wantCategory {
		t.Errorf("Category = %q, want %q", got.Category, wantCategory)
	}
	if wantSignal != "" && !slices.Contains(got.Signals, wantSignal) {
		t.Errorf("Signals %v missing %q", got.Signals, wantSignal)
	}
	if wantInCause != "" && !strings.Contains(got.LikelyCause, wantInCause) {
		t.Errorf("LikelyCause %q missing %q", got.LikelyCause, wantInCause)
	}
	if got.SuggestedAction == "" {
		t.Errorf("SuggestedAction empty for %v", got.Signals)
	}
}

// TestClassifyDeployFailure_NamesTheReposConfigFile_QuotedLogTextKeepsItsOwn:
// in a repo that keeps zerops.yml, the cause and the next step the classifier
// writes name zerops.yml, while the log text a cause quotes keeps the name
// the log wrote. An unknown name keeps today's text.
func TestClassifyDeployFailure_NamesTheReposConfigFile_QuotedLogTextKeepsItsOwn(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		in         FailureInput
		wantCause  string
		wantAction string
	}{
		{
			name:       "build baseline",
			in:         FailureInput{Phase: PhaseBuild, BuildLogs: []string{"something unusual"}, ConfigFile: "zerops.yml"},
			wantCause:  "Build pipeline failed; no recognized log pattern matched.",
			wantAction: "fix buildCommands or dependencies in zerops.yml.",
		},
		{
			name: "zcli setup mismatch",
			in: FailureInput{Phase: PhaseTransport, ConfigFile: "zerops.yml",
				TransportErr: errors.New("Cannot find corresponding setup in zerops.yml")},
			wantCause:  "zerops.yml has multiple setup blocks",
			wantAction: "setup keys declared in zerops.yml (one block",
		},
		{
			name: "quoted runtime log",
			in: FailureInput{Phase: PhaseInit, ConfigFile: "zerops.yml",
				RuntimeLogs: []string{"open /build/source/zerops.yaml: no such file"}},
			wantCause:  "(/build/source/zerops.yaml:)",
			wantAction: "from buildCommands to run.initCommands",
		},
		{
			name:       "name unknown",
			in:         FailureInput{Phase: PhaseBuild, BuildLogs: []string{"something unusual"}},
			wantCause:  "Build pipeline failed; no recognized log pattern matched.",
			wantAction: "fix buildCommands or dependencies in zerops.yaml.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := ClassifyDeployFailure(tt.in)
			if got == nil {
				t.Fatal("no classification")
			}
			if !strings.Contains(got.LikelyCause, tt.wantCause) {
				t.Errorf("likelyCause = %q, want it to contain %q", got.LikelyCause, tt.wantCause)
			}
			if !strings.Contains(got.SuggestedAction, tt.wantAction) {
				t.Errorf("suggestedAction = %q, want it to contain %q", got.SuggestedAction, tt.wantAction)
			}
		})
	}
}

func TestClassifyDeployFailure_ArchiveWriteTooLong_SourceChangedNotNetwork(t *testing.T) {
	t.Parallel()
	got := ClassifyDeployFailure(FailureInput{
		Phase: PhaseTransport,
		TransportErr: &platform.SSHExecError{
			Hostname: "src",
			Output:   "➤ INFO Creating package\n➤ INFO Uploading package\n✗ ERR archive/tar: write too long",
			Err:      errors.New("exit status 1"),
		},
	})
	if got == nil || got.Category == topology.FailureClassNetwork || !slices.Contains(got.Signals, "transport:zcli-archive-source-changed") {
		t.Fatalf("classification = %+v, want source-changed signal, not network", got)
	}
}

// A failed prepare's output ends the build log (the prepare phase logs under
// the build's tag on its own stack), whatever the runtime: the baseline points
// there, names no PHP/Alpine package for a Node or Python service, and leaves
// no unfilled placeholder.
// TestAVMHittingTheThreadLimitIsNamedWithTheCapOnItsThreads: an Erlang VM —
// Elixir's — starts a scheduler thread per core it sees, and in a prepare or
// build container that runs it into the task limit ("Failed to create dirty
// cpu scheduler thread … error = 11", EAGAIN). A Mate's elixir pool image failed
// PREPARING_RUNTIME_FAILED on it (2026-10-27) with only the phase baseline to
// go on; the classification names the limit and how to cap the VM's threads.
func TestAVMHittingTheThreadLimitIsNamedWithTheCapOnItsThreads(t *testing.T) {
	t.Parallel()
	logs := []string{
		"** (Mix) Could not compile dependency :telemetry",
		"erts_thr_create(): Failed to create dirty cpu scheduler thread 3, error = 11",
	}
	for _, phase := range []DeployFailurePhase{PhasePrepare, PhaseBuild} {
		t.Run(string(phase), func(t *testing.T) {
			t.Parallel()
			got := ClassifyDeployFailure(FailureInput{Phase: phase, BuildLogs: logs})
			if got == nil || !slices.ContainsFunc(got.Signals, func(s string) bool { return strings.HasSuffix(s, ":thread-limit") }) {
				t.Fatalf("classification = %+v, want the thread-limit signal", got)
			}
			for _, want := range []string{"thread", "ELIXIR_ERL_OPTIONS", "+S 4:4"} {
				if !strings.Contains(got.LikelyCause+" "+got.SuggestedAction, want) {
					t.Errorf("classification %+v does not name %q", got, want)
				}
			}
		})
	}
	for _, line := range []string{
		"failed to spawn helper thread: Os { code: 11, kind: WouldBlock, message: \"Resource temporarily unavailable\" }",
		"error: could not execute process `rustc` (never executed): Resource temporarily unavailable (os error 11)",
		"RuntimeError: can't start new thread",
		"make: fork: Resource temporarily unavailable",
	} {
		got := ClassifyDeployFailure(FailureInput{Phase: PhaseBuild, BuildLogs: []string{line, "error: linking with `cc` failed: exit status: 1"}})
		if got == nil || !slices.Contains(got.Signals, "build:thread-limit") || !strings.Contains(got.SuggestedAction, "CARGO_BUILD_JOBS=4") {
			t.Errorf("%q classified as %+v, want the thread limit and the cap on jobs", line, got)
		}
	}
	for _, line := range []string{"E: Could not get lock /var/lib/dpkg/lock (11: Resource temporarily unavailable)", "connect: Connection refused (os error 111)"} {
		if got := ClassifyDeployFailure(FailureInput{Phase: PhaseBuild, BuildLogs: []string{line}}); got != nil && slices.Contains(got.Signals, "build:thread-limit") {
			t.Errorf("%q was taken for the thread limit", line)
		}
	}
	// The generic prepare advice names the limit too, for a log the signal
	// does not read.
	baseline := ClassifyDeployFailure(FailureInput{Phase: PhasePrepare, BuildLogs: []string{"some prepare chatter"}})
	if baseline == nil || !strings.Contains(baseline.SuggestedAction, "error = 11") {
		t.Errorf("prepare baseline %+v does not name the thread limit among its causes", baseline)
	}
}

func TestAFailedPrepareReadsItsOutputAtTheEndOfTheBuildLogForEveryRuntime(t *testing.T) {
	t.Parallel()

	withLogs := ClassifyDeployFailure(FailureInput{Phase: PhasePrepare, BuildLogs: []string{"npm error code EEXIST"}})
	if withLogs == nil || !strings.Contains(withLogs.SuggestedAction, "end of the build log") {
		t.Fatalf("SuggestedAction = %+v, want it to point at the end of the build log", withLogs)
	}
	noLogs := ClassifyDeployFailure(FailureInput{Phase: PhasePrepare})
	if noLogs == nil || !strings.Contains(noLogs.SuggestedAction, "zerops_events") {
		t.Fatalf("SuggestedAction = %+v, want it to point at zerops_events, whose buildLogTail carries the prepare output", noLogs)
	}
	for _, cls := range []*topology.DeployFailureClassification{withLogs, noLogs} {
		for _, foreign := range []string{"php84", "Alpine PHP", "{service}", "zerops_logs"} {
			if strings.Contains(cls.SuggestedAction, foreign) {
				t.Errorf("SuggestedAction %q contains %q", cls.SuggestedAction, foreign)
			}
		}
	}
}

// A deploy that failed after its container started names what is known — the
// new container failed — and claims neither that a run.initCommand failed nor
// that some response field names the failing command; it leaves no unfilled
// placeholder either.
func TestAFailedDeployWithNoKnownSignalSaysTheNewContainerFailedAfterStart(t *testing.T) {
	t.Parallel()

	got := ClassifyDeployFailure(FailureInput{Phase: PhaseInit, RuntimeLogs: []string{"some unrecognized output"}})
	if got == nil || !strings.Contains(got.LikelyCause, "new container failed") {
		t.Fatalf("LikelyCause = %+v, want it to say the new container failed", got)
	}
	for _, claim := range []string{"A run.initCommand exited non-zero", "'error' field", "{service}"} {
		if strings.Contains(got.LikelyCause+" "+got.SuggestedAction, claim) {
			t.Errorf("classification %q / %q contains %q", got.LikelyCause, got.SuggestedAction, claim)
		}
	}
}

// The platform's OOM alert for a build container names the cause: the build
// ran out of memory at the build container's cap, which is 8 GB for every
// runtime, so the next step lowers the build's memory instead of pointing at
// a build setting that does not exist.
func TestABuildContainerOutOfMemoryAlertNamesTheAlertAndTheFixedBuildMemoryCap(t *testing.T) {
	t.Parallel()

	got := ClassifyDeployFailure(FailureInput{
		Phase: PhaseBuild,
		BuildLogs: []string{
			"Creating an optimized production build ...",
			"granted 8.00GB, max: 8.00GB, minFree: 1.00GB",
			"OOM Alert: Process 'next-build (v16' terminated - memory limit exceeded. Consider increasing the memory limits (min or minFree) in the service configuration.",
			"┃   ZEROPS BUILD CONTAINER STARTED   ┃",
		},
	})
	assertClassification(t, got, topology.FailureClassBuild, "build:oom-killed", "OOM Alert: Process 'next-build (v16' terminated")
	if !strings.Contains(got.SuggestedAction, "8 GB") {
		t.Errorf("SuggestedAction = %q, want it to name the build container's 8 GB cap", got.SuggestedAction)
	}
	if strings.Contains(got.SuggestedAction, "containerOptions") {
		t.Errorf("SuggestedAction = %q names build.containerOptions, which zerops.yaml does not have", got.SuggestedAction)
	}
}

// A build that failed with no known signal does not claim its log tail holds
// the failing stderr: the tail may end mid-build with no error line. The
// reply says so and names what is established — the build container's caps.
func TestABuildFailureWithNoKnownSignalSaysTheTailMayHoldNoErrorLine(t *testing.T) {
	t.Parallel()

	got := ClassifyDeployFailure(FailureInput{Phase: PhaseBuild, BuildLogs: []string{"Creating an optimized production build ..."}})
	if got == nil {
		t.Fatal("no classification")
	}
	if strings.Contains(got.SuggestedAction, "for the exact stderr") {
		t.Errorf("SuggestedAction = %q claims the tail holds the exact stderr", got.SuggestedAction)
	}
	for _, want := range []string{"without an error line", "no reason", "8 GB RAM and 1 hour"} {
		if !strings.Contains(got.SuggestedAction, want) {
			t.Errorf("SuggestedAction = %q, want it to contain %q", got.SuggestedAction, want)
		}
	}
}

// The platform reports a container that ran out of memory at start as
// "OOM Alert: Process '…' terminated" (turbo stage at the 0.12 GB default).
func TestAnOOMAlertInTheRuntimeLogIsClassifiedAsOutOfMemory(t *testing.T) {
	t.Parallel()

	got := ClassifyDeployFailure(FailureInput{
		Phase:       PhaseInit,
		RuntimeLogs: []string{"OOM Alert: Process 'zerops-zembed' terminated - memory limit exceeded. Consider increasing the memory limits (min or minFree) in the service configuration."},
	})
	assertClassification(t, got, topology.FailureClassStart, "init:oom-killed", "")
}

// witness: internal/ops/deploy_failure.go | if in.Unready != nil { → if false {
func TestClassifyDeployFailure_ZFUnreadyTold_NamesTheCheckAndItsTime(t *testing.T) {
	t.Parallel()
	answer := "containerAction: httpGet failed, status code 503"
	for _, tc := range []struct {
		code, says string
		reason     *string
	}{{"500", "Zerops gave no reason (process proc-9): it ends so a check that hangs or is given 12 minutes or more. One that passes late still puts the new version live", nil}, {"containerAction", "Any earlier version keeps running. The check's last answer: httpGet failed, status code 503", &answer}} {
		cls := ClassifyDeployFailure(FailureInput{Phase: PhaseInit, Unready: &platform.Process{ID: "proc-9", Status: "FAILED", ErrorCode: tc.code, FailReason: tc.reason,
			AppVersion: &platform.ProcessAppVersion{ID: "v", ReadinessRanOut: 90 * time.Second}}})
		if cls == nil || cls.Category != topology.FailureClassStart || !strings.Contains(cls.LikelyCause, "did not pass within 1m30s. "+tc.says) ||
			!strings.Contains(cls.SuggestedAction, "readinessCheck") || !strings.Contains(cls.SuggestedAction, "runtime log") {
			t.Errorf("a check that ran out with %s is told as %+v", tc.code, cls)
		}
	}
}

// witness: internal/ops/deploy_failure.go | if in.Phase == "" && in.Unready == nil { → if in.Phase == "" || in.Unready != nil {
func TestClassifyDeployFailure_ZFUnreadyCause_TheLogsReasonComesBeforeTheCheck(t *testing.T) {
	t.Parallel()
	cls := ClassifyDeployFailure(FailureInput{Phase: PhaseInit,
		RuntimeLogs: []string{"OOM Alert: Process 'app' terminated - memory limit exceeded."},
		Unready:     &platform.Process{ID: "proc-9", Status: "FAILED", ErrorCode: "containerAction", AppVersion: &platform.ProcessAppVersion{ID: "v", ReadinessRanOut: time.Minute}}})
	assertClassification(t, cls, topology.FailureClassStart, "init:oom-killed", "")
}

// witness: internal/ops/deploy_failure.go | if in.ZeropsProcess != "" { → if in.ZeropsProcess != "" && in.Phase == "" {
func TestClassifyDeployFailure_ZFTold_ZeropsOwnFailureIsNotPutOnTheCode(t *testing.T) {
	t.Parallel()
	cls := ClassifyDeployFailure(FailureInput{Phase: PhaseBuild, BuildLogs: []string{"npm ERR! missing script: build"}, ZeropsProcess: "proc-9"})
	if cls == nil || cls.Category != topology.FailureClassBuild || !strings.Contains(cls.LikelyCause, "Zerops itself") || !strings.Contains(cls.LikelyCause, "proc-9") || !strings.Contains(cls.SuggestedAction, "again") {
		t.Fatalf("a build Zerops failed is told as %+v", cls)
	}
}
