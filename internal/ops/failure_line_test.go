package ops

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// TestBuildFailureLine_FLCause_NamesTheCauseInRealLogs reads the output of
// real failed commands as the builder frames it: a command that passed before
// and printed an error of its own, the output, then the failed command.
//
// witness: internal/ops/failure_line.go | command, lines := failedCommand(lines) → command, _ := failedCommand(lines)
func TestBuildFailureLine_FLCause_NamesTheCauseInRealLogs(t *testing.T) {
	t.Parallel()
	const (
		before = "┃   RUNNING BUILD.BUILDCOMMANDS    ┃\nError: tolerated by the command before\n━━━━  ✅ npm run lint  ━━━━\n"
		after  = "\n━━━━  ❌ COMMAND  ━━━━\n[BUILD ERROR] running build commands failed"
	)
	cases := []struct{ log, command, want string }{
		{"npm-404", "the command", "Not Found - GET https://registry.npmjs.org/no-such-package-9f2c - Not found"},
		{"npm-ci-lock", "the command", "Missing: left-pad@1.3.0 from lock file"},
		{"npm-peer", "the command", `Could not resolve dependency: peer react@"^18.2.0" from react-dom@18.2.0`},
		{"npm-version", "the command", "No matching version found for left-pad@99.0.0."},
		{"npm-no-script", "the command", `Missing script: "build"`},
		{"npm-postinstall", "the command", "Error: the binary for linux-musl is not available"},
		{"npm-script-throws", "the command", "Error: DATABASE_URL is not set"},
		{"npm-command-missing", "the command", "sh: vite: command not found"},
		{"npm-tsc", "the command", "x.ts(1,7): error TS2322: Type 'string' is not assignable to type 'number'."},
		{"npm-says-nothing", "npm run build", "npm run build failed: checking the assets"},
		{"vite", "the command", `Could not resolve "./gone.js" from "main.js"`},
		{"vitest", "the command", "AssertionError: expected 3 to be 4 // Object.is equality"},
		{"next", "the command", "Type error: Type 'string' is not assignable to type 'number'. (./app/page.tsx:1:7)"},
		{"pnpm-404", "the command", "GET https://registry.npmjs.org/no-such-package-9f2c: Not Found - 404"},
		{"pnpm-lock", "the command", `Cannot install with "frozen-lockfile" because pnpm-lock.yaml is not up to date with <ROOT>/package.json`},
		{"pnpm-script-throws", "the command", "Error: DATABASE_URL is not set"},
		{"yarn1-404", "the command", "Error: https://registry.yarnpkg.com/no-such-package-9f2c: Not found"},
		{"yarn1-script-throws", "the command", "Error: DATABASE_URL is not set"},
		{"yarn4-404", "the command", "no-such-package-9f2c@npm:^1.0.0: Package not found"},
		{"yarn4-lock", "the command", "The lockfile would have been modified by this install, which is explicitly forbidden."},
		{"bun-404", "the command", "error: GET https://registry.npmjs.org/no-such-package-9f2c - 404"},
		{"bun-script-throws", "the command", "Error: DATABASE_URL is not set"},
		{"composer-404", "the command", "Root composer.json requires no-such/package-9f2c, it could not be found in any version, there may be a typo in the package name."},
		{"composer-extension", "the command", "Root composer.json requires PHP extension ext-zzz * but it is missing from your system. Install or enable PHP's zzz extension."},
		{"composer-script-throws", "the command", "Fatal error: Uncaught RuntimeException: APP_KEY is not set in /build/source/b.php:1"},
		{"pip-404", "the command", "ERROR: Could not find a version that satisfies the requirement no-such-package-9f2c==1.0"},
		{"pip-version", "the command", "ERROR: Could not find a version that satisfies the requirement flask==99.0"},
		{"python-import", "the command", "ModuleNotFoundError: No module named 'flask_zz'"},
		{"go-compile", "the command", "./main.go:4:2: declared and not used: x"},
		{"go-module-missing", "the command", "main.go:3:8: no required module provides package github.com/gorilla/mux; to add it: go get github.com/gorilla/mux"},
		{"go-mod", "the command", `go.mod:5: require github.com/gorilla/mux: version "v9.9.9" invalid: should be v0 or v1, not v9`},
		{"go-test", "the command", "a_test.go:5: sum = 3, want 4"},
		{"cargo-compile", "the command", "error[E0308]: mismatched types (src/main.rs:2:18)"},
		{"cargo-404", "the command", "error: no matching package named `no-such-crate-9f2c` found"},
		{"bundler-404", "the command", "Could not find gem 'no-such-gem-9f2c' in rubygems repository"},
		{"cp-missing", "the command", "cp: dist: No such file or directory"},
		{"cd-missing", "the command", "sh: line 0: cd: app: No such file or directory"},
		{"script-says-why", "./check-size.sh", "./check-size.sh failed: checking the size / bundle is 3 MB, the limit is 2 MB"},
	}
	files, err := filepath.Glob("testdata/failed_builds/*.txt")
	if err != nil || len(files) != len(cases) {
		t.Fatalf("%d logs and %d cases, %v", len(files), len(cases), err)
	}
	for _, tc := range cases {
		t.Run(tc.log, func(t *testing.T) {
			t.Parallel()
			raw, err := os.ReadFile(filepath.Join("testdata/failed_builds", tc.log+".txt"))
			if err != nil {
				t.Fatal(err)
			}
			log := before + string(raw) + strings.ReplaceAll(after, "COMMAND", tc.command)
			if got := BuildFailureLine(strings.Split(log, "\n")); got != tc.want {
				t.Errorf("line = %q\nwant   %q", got, tc.want)
			}
		})
	}
}

// TestBuildFailureLine_FLRest_SaysTheRest covers what no command's output
// tells: the builder's own words, a memory alert, a log without a failure.
//
// witness: internal/ops/failure_line.go | |complete log of this run| → |no such pointer|
// witness: internal/ops/failure_line.go | if line.says == saysMemory { → if line.says == saysMemory && i < 0 {
func TestBuildFailureLine_FLRest_SaysTheRest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, log, want string }{
		{"a command that writes nothing", "━━━━  ❌ ./check.sh  ━━━━\n[BUILD ERROR] running build commands failed", "./check.sh failed"},
		{"the builder's own error", "━━━━  ✅ npm ci  ━━━━\n[BUILD ERROR] deployFiles dist not found", "[BUILD ERROR] deployFiles dist not found"},
		{"only the wrapper", "[BUILD ERROR] running build commands failed", "[BUILD ERROR] running build commands failed"},
		{"a memory alert told after the command", "Error: worker ended\n━━━━  ❌ npm run build  ━━━━\nOOM Alert: Process 'node' terminated - memory limit exceeded.", "OOM Alert: Process 'node' terminated - memory limit exceeded."},
		{"a pointer alone", "npm error A complete log of this run can be found in: /home/zerops/.npm/_logs/debug-0.log", ""},
		{"success", "┃   RUNNING BUILD.BUILDCOMMANDS    ┃\n━━━━  ✅ npm ci  ━━━━\n✅ BUILD ARTEFACTS READY TO DEPLOY", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := BuildFailureLine([]string{tc.log}); got != tc.want {
				t.Errorf("line = %q, want %q", got, tc.want)
			}
		})
	}
}

// witness: internal/ops/failure_line.go | line.says >= lines[at].says) → line.says > lines[at].says)
func TestRuntimeFailureLine_FLRuntime_TakesTheLastCause(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, log, want string }{
		{"the error it ended on", "Error: cache not ready, trying again\nListening\nError: DATABASE_URL is not set\n    at main.js:3:9", "Error: DATABASE_URL is not set"},
		{"a request's words are no failure", "GET /old does not exist\ninvalid coupon sent", ""},
		{"nothing said", "Listening on 3000", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := RuntimeFailureLine([]string{tc.log}); got != tc.want {
				t.Errorf("line = %q, want %q", got, tc.want)
			}
		})
	}
}

// witness: internal/ops/build_logs.go | || i == cause { → || i == cause && n < 0 {
func TestFetchBuildLogTail_FLTail_KeepsTheCauseAboveTheTail(t *testing.T) {
	t.Parallel()
	entry := func(message string) platform.LogEntry {
		return platform.LogEntry{Facility: "local0", Tag: "zbuilder@av", Message: message}
	}
	fetcher := platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{
		entry("added 12 packages"), entry("npm error Missing: left-pad@1.3.0 from lock file"), entry("npm error Usage: npm ci"), entry("npm error Run npm help ci"),
	})
	version := &platform.AppVersionEvent{ID: "av", Build: &platform.BuildInfo{PipelineStart: strPtr("2026-12-24T22:00:00Z")}}
	whole, tail := FetchBuildLogTail(context.Background(), platform.NewMock().WithLogAccess(&platform.LogAccess{URL: "https://log.example.com"}), fetcher, "p1", version, 200, 1)
	if got := strings.Join(tail, "|"); len(whole) != 4 || got != "npm error Missing: left-pad@1.3.0 from lock file|npm error Run npm help ci" {
		t.Errorf("tail = %q of %d lines", got, len(whole))
	}
}
