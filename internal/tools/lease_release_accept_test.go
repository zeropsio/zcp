package tools

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// acceptTakeRig is change #7 of application app-1 on branch feature, leased
// in repositories appdev (webpool-1) and api (apipool-1), beside a lease of
// another branch (apipool-2): it takes a queued build of origin with an empty
// part set, which HQ answers at the Take, through the release zcp makes
// itself over the real lease operations, the copies' unsaved work as files.
// It answers the leases still held and the lines the build said.
func acceptTakeRig(t *testing.T, origin hq.PreviewBuildOrigin, files map[string]string) ([]string, []string) {
	t.Helper()
	return acceptTakeRigWith(t, origin, files, nil)
}

// acceptTakeRigWith is acceptTakeRig with a copy zcp holds for a caller of
// the Draft (DP-44) on branch feature in each repository of callers, on its
// pool <repository>pool.
func acceptTakeRigWith(t *testing.T, origin hq.PreviewBuildOrigin, files map[string]string, callers []string) ([]string, []string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("ZCP_MATE_ENABLED", "1")
	t.Setenv(mate.EnvStatusFile, filepath.Join(dir, "status.json"))
	const api = "https://hq.example/git/org-1/app-1/api"
	writeHQLeaseRecord(t, dir, "webpool", 1, leaseReleaseHQRepo, "feature")
	writeHQLeaseRecord(t, dir, "apipool", 1, api, "feature")
	writeHQLeaseRecord(t, dir, "apipool", 2, api, "other")
	names := append(make([]string, 0, 2+len(callers)), "webpool", "apipool")
	for _, repo := range callers {
		writeHQLeaseRecord(t, dir, repo+"pool", 1, "https://hq.example/git/org-1/app-1/"+repo, "feature")
		markCallerCopy(t, dir, repo+"pool-1")
		names = append(names, repo+"pool")
	}
	pools := make([]platform.ServiceStack, 0, len(names))
	for _, pool := range names {
		pools = append(pools, platform.ServiceStack{ID: "svc-" + pool, Name: pool, ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}})
	}
	client := platform.NewMock().WithProject(&platform.Project{ID: "p1"}).WithServices(pools)
	for _, pool := range pools {
		client = client.WithServiceEnv(pool.ID, []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: "test-bearer"}})
	}
	deps := ops.LeaseDeps{Client: client, ProjectID: "p1", StateDir: dir, SSH: &guardSSH{files: files},
		Swarm: func(string, string) ops.SwarmAPI { return mateCopySwarm{} }, Env: func(string) (string, bool) { return "", false }}

	state := previewTestState(t, hqtest.Change(t, "state.previewBuild.queued"))
	app := "app-1"
	state.Mate.AppID, state.Mate.Changes[0].Branch = &app, "feature"
	build := state.Mate.PreviewBuilds[0]
	build.Origin = origin
	state.Mate.PreviewBuilds[0] = build
	hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
		return previewTestAnswer(recordedReceipt(t, "take.passed")), nil
	})
	d := previewTestDeps(t)
	d.stateDir, d.release = dir, settledRelease(deps)
	var mu sync.Mutex
	var lines []string
	work := previewTestWork(state, build)
	work.log = func(line string) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, line)
	}
	if err := executePreviewBuild(t.Context(), d, hqc, work, previewPrepared{}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	return leaseRecordsLeft(t, dir), lines
}

// non-parallel: a release publishes through the process environment.
// witness: internal/tools/review_build_run.go | if build.Origin == hq.PreviewBuildAccept && (take.receipt.State == hq.PreviewBuildBuilding || take.receipt.State == hq.PreviewBuildPassed) { → if false {
// witness: internal/tools/hq_lease_completion.go | 		if group.branch != change.Branch { → 		if false {
// witness: internal/tools/hq_lease_completion.go | 		if head == "" { → 		if false {
func TestPreviewTake_LRAccept_TheTakeReleasesTheChangesDevCopies(t *testing.T) {
	held, lines := acceptTakeRig(t, hq.PreviewBuildAccept, nil)
	if !slices.Equal(held, []string{"apipool-2"}) {
		t.Fatalf("held after the Accept's take = %v, lines %q; want only the other branch's apipool-2", held, lines)
	}
	if len(lines) != 2 || !strings.Contains(strings.Join(lines, "\n"), "the build accepting change #7 was taken, so zcp released") {
		t.Errorf("lines = %q, want one release line per repository", lines)
	}
}

// non-parallel: a release publishes through the process environment.
// witness: internal/tools/hq_lease_completion.go | 	return ops.LeaseReleaseGroupAccepted(ctx, deps, repo, branch, confirm) → 	return ops.LeaseReleaseGroupChange(ctx, deps, repo, branch, true)
func TestPreviewTake_LRAcceptUnsaved_UnsavedWorkKeepsItsCopy(t *testing.T) {
	held, lines := acceptTakeRig(t, hq.PreviewBuildAccept, map[string]string{"webpool-1": "?? local.txt\n"})
	if !slices.Equal(held, []string{"apipool-2", "webpool-1"}) {
		t.Fatalf("held after the Accept's take = %v, lines %q; want webpool-1 kept for its unsaved work and api's copy released", held, lines)
	}
	said := strings.Join(lines, "\n")
	if !strings.Contains(said, "webpool-1") || !strings.Contains(said, "local.txt") || !strings.Contains(said, "until the change merges or is dropped") {
		t.Errorf("lines = %q, want the kept copy named with its work and when it ends", lines)
	}
}

// non-parallel: a release publishes through the process environment.
// witness: internal/tools/review_build_run.go | if build.Origin == hq.PreviewBuildAccept && (take.receipt.State → if (take.receipt.State
func TestPreviewTake_LRRebuild_ReleasesNothing(t *testing.T) {
	held, lines := acceptTakeRig(t, hq.PreviewBuildRebuild, nil)
	if !slices.Equal(held, []string{"apipool-1", "apipool-2", "webpool-1"}) || len(lines) != 0 {
		t.Fatalf("held after a Rebuild's take = %v, lines %q; want every copy kept and nothing said", held, lines)
	}
}

// markCallerCopy records the lease at alias as zcp's copy of a Draft's
// caller, as the callers pass leases it.
func markCallerCopy(t *testing.T, stateDir, alias string) {
	t.Helper()
	path := filepath.Join(stateDir, "leases", alias+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rec map[string]any
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	rec["caller"] = true
	if raw, err = json.Marshal(rec); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// non-parallel: a release publishes through the process environment.
// witness: internal/tools/hq_lease_completion.go | 		if lease.MateHeld { → 		if lease.MateHeld || lease.Caller {
func TestPreviewTake_LRAcceptCaller_ACallersCopyGoesWithTheDraftsCopies(t *testing.T) {
	held, lines := acceptTakeRigWith(t, hq.PreviewBuildAccept, nil, []string{"docs"})
	if !slices.Equal(held, []string{"apipool-2"}) {
		t.Fatalf("held after the Accept's take = %v, lines %q; want the caller's docspool-1 released with the Draft's copies", held, lines)
	}
	if said := strings.Join(lines, "\n"); !strings.Contains(said, `repository "docs"`) || !strings.Contains(said, "docspool-1") {
		t.Errorf("lines = %q, want the caller's repository and copy named", lines)
	}
}
