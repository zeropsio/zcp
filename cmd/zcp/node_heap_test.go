package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// poolOf2GB answers for the pool apppool, which may grow to 2 GB of RAM.
func poolOf2GB(built *int) func(context.Context) (ops.LeaseDeps, error) {
	deps := gitLeaseDeps(&gitLeaseOrch{renew: ownedLease}, built)
	return func(ctx context.Context) (ops.LeaseDeps, error) {
		d, err := deps(ctx)
		d.Client = platform.NewMock().WithServices([]platform.ServiceStack{{
			ID: "svc-pool", Name: "apppool", ProjectID: "proj", Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"},
			CurrentAutoscaling:   &platform.CustomAutoscaling{MinRAM: 0.125, MaxRAM: 2},
		}})
		return d, err
	}
}

// A crew builder's own build in its lease gets the heap its check gets: 75 %
// of what the pool may grow to, read over the lease check's one client. Where
// Zerops does not answer, the command runs with no heap of zcp's.
// witness: cmd/zcp/run.go | heap, _ := serviceNodeHeap(ctx, host, d.leaseDeps) → heap, _ := serviceNodeHeap(ctx, host, nil)
func TestRunRunCmd_NhShell_HeapFollowsTheRAMThePoolMayGrowTo(t *testing.T) {
	t.Parallel()
	ssh := &fakeGitSSH{}
	deps, _, stderr := runTestDeps(t, ssh)
	writeGitLeaseRecord(t, deps.stateDir, false)
	built := 0
	deps.leaseDeps = poolOf2GB(&built)
	if code := runRunCmd(t.Context(), []string{"apppool-3", "node", "build.mjs"}, "/tmp", deps); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	deps.leaseDeps = func(context.Context) (ops.LeaseDeps, error) { return ops.LeaseDeps{}, errors.New("no key") }
	if code := runRunCmd(t.Context(), []string{"appdev", "node", "build.mjs"}, "/tmp", deps); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	if len(ssh.calls) != 2 || built != 1 ||
		!strings.Contains(remoteScript(t, ssh.calls[0].command), "--max-old-space-size=1536") ||
		strings.Contains(remoteScript(t, ssh.calls[1].command), "max-old-space-size") {
		t.Errorf("clients built %d, ssh calls = %+v; want one client, 1536 MB for the lease and none for the service", built, ssh.calls)
	}
}

// The Mate reads the measure as one JSON line: the service's RAM and the heap,
// or why there is none.
// witness: internal/ops/node_heap.go | host, _, _ = strings.Cut(host, "-") → host, _, _ = strings.Cut(host, "+")
func TestRunNodeHeapCmd_NhAnswer_TheHeapOrWhyThereIsNone(t *testing.T) {
	t.Parallel()
	for host, want := range map[string]struct {
		code int
		line string
	}{
		"apppool-3": {0, `{"maxRamGb":2,"heapMb":1536}`},
		"apppool":   {0, `{"maxRamGb":2,"heapMb":1536}`},
		"help":      {1, `{"error":"Zerops did not say the RAM maximum of help"}`},
		"other":     {1, `{"error":"Zerops did not say the RAM maximum of other"}`},
	} {
		built := 0
		var stdout strings.Builder
		code := runNodeHeapCmd([]string{host}, &stdout, poolOf2GB(&built))
		if code != want.code || strings.TrimSpace(stdout.String()) != want.line {
			t.Errorf("zcp node-heap %s: exit %d, %s; want %d, %s", host, code, stdout.String(), want.code, want.line)
		}
	}
}
