//go:build api

// Live test harness of internal/tools. Its `api`-tagged files
// exercise ZCP handlers against the real Zerops platform
// (eval-zcp project) and other live infrastructure (GitHub, container
// SSH). They are NOT part of the default test suite; run with:
//
//	go test -tags api ./internal/tools/ -run TestLive -v -timeout 30m
//
// Required environment:
//
//	ZCP_API_KEY            project-scoped token on eval-zcp source project
//	                       (read by the checkout's .mcp.json
//	                       but tests read directly from env to keep harness
//	                       self-contained).
//	ZCP_E2E_LAUNCH_KEY     one-shot LaunchKey with canCreateProjects=true
//	                       (Custom access per project + Allow creating
//	                       projects toggle ON). Required for Test 4
//	                       (launch-production) only.
//	ZCP_E2E_GITHUB_PAT     fine-grained PAT for a writable test repo.
//	                       Required for Tests 2/3 (git-push-setup,
//	                       build-integration) which read the PAT shape.
//
// Why a build tag: live tests cost real platform API calls + may create/
// delete projects. They're operator-driven, not CI-driven. The `api` build
// tag keeps them out of `go test ./...`. A maintainer's directive (2026-05-16): no
// release of v9.92 until each of the four flows (export, git-push-setup,
// build-integration, launch-production) passes a live test against
// eval-zcp.
//
// They are external test files (package tools_test): an `api`-tagged file of
// package tools would make `go vet -tags api` compile a second copy of this
// package and its test archive (about 150 MB together) for every change.
package tools_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// liveAPIHost mirrors `defaultAPIHost` used elsewhere in the e2e tests.
// Tests can override via ZCP_API_HOST if pointing at a non-prg1 region.
func liveAPIHost() string {
	if h := os.Getenv("ZCP_API_HOST"); h != "" {
		return h
	}
	return "api.app-prg1.zerops.io"
}

// requireLiveEnv reads an env var or skips the test. Mirrors the
// e2e/launch_baseline_test.go pattern.
func requireLiveEnv(t *testing.T, key string) string {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		t.Skipf("%s not set — skipping live test", key)
	}
	return v
}

// liveSourceClient builds a platform.Client from ZCP_API_KEY and resolves
// the source project ID (expected to be the only project the token can
// access — eval-zcp), binding the client to the org that owns it.
// Returns (client, sourceProjectID, clientID).
func liveSourceClient(t *testing.T) (platform.Client, string, string) {
	t.Helper()
	apiKey := requireLiveEnv(t, "ZCP_API_KEY")
	c, err := platform.NewZeropsClient(apiKey, liveAPIHost())
	if err != nil {
		t.Fatalf("source client: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	info, err := c.GetUserInfo(ctx)
	if err != nil {
		t.Fatalf("source GetUserInfo: %v", err)
	}
	if info == nil || len(info.Memberships) == 0 {
		t.Fatalf("source token did not resolve to a client")
	}
	projects, err := platform.ListProjectsInEveryOrg(ctx, c, info.Memberships)
	if err != nil {
		t.Fatalf("source ListProjects: %v", err)
	}
	if len(projects) != 1 {
		t.Fatalf("ZCP_API_KEY expected to resolve exactly 1 project (eval-zcp); got %d", len(projects))
	}
	c.BindOrg(projects[0].ClientID)
	return c, projects[0].ID, projects[0].ClientID
}

// liveTestCtx returns a deadline-bound context for the test. d=0 →
// default 5 min. Test 4 (launch-production) passes 15 min.
func liveTestCtx(t *testing.T, d time.Duration) (context.Context, context.CancelFunc) {
	t.Helper()
	if d <= 0 {
		d = 5 * time.Minute
	}
	return context.WithTimeout(context.Background(), d)
}
