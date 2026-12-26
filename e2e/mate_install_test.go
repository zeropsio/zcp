//go:build e2e

// Tests for: e2e — the zcp↔Mate seam (docs/mate-contract.md): the release
// loader installs the newest Mate through zcp's own update call and the Mate
// serves after a restart.
//
// Runs ON a zcp container with Mate enabled. It leaves the newest Mate serving.
//
// Run: /var/www/e2e-test -test.run TestMateInstall_Release_Serves -test.v -test.timeout 1500s

package e2e_test

import (
	"context"
	"encoding/json"
	"os/exec"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
)

// mateStatus is what the case reads of `zcp mate status --json`.
type mateStatus struct {
	Latest string `json:"latest"`
	Error  string `json:"error"`
	Loader *struct {
		Serving string `json:"serving"`
		// Enabled absent is on (the loader's contract).
		Enabled   *bool `json:"enabled"`
		Committed struct {
			Mate struct {
				Version string `json:"version"`
			} `json:"mate"`
		} `json:"committed"`
	} `json:"loader"`
}

// witness: internal/mate/ready.go | http.NewRequestWithContext(ctx, method, updateLoopback+path, bytes.NewReader(body)) → http.NewRequestWithContext(ctx, method, updateLoopback, bytes.NewReader(body))
func TestMateInstall_Release_Serves(t *testing.T) {
	// non-parallel: the case owns the container's one Mate.
	if _, err := exec.LookPath("zcp"); err != nil {
		t.Skip("zcp not found: the case runs in a zcp container")
	}
	if before := readMateStatus(t); before.Loader == nil || before.Loader.Enabled != nil && !*before.Loader.Enabled {
		t.Skipf("the loader reports no enabled Mate in this container: %q", before.Error)
	}

	runLoaderRequest(t, "update", "--targets", "mate")
	updated := readMateStatus(t)
	if updated.Latest == "" || updated.Loader == nil || updated.Loader.Committed.Mate.Version != updated.Latest {
		t.Fatalf("update step: the loader reads %+v, want the newest Mate %q committed", updated.Loader, updated.Latest)
	}

	runLoaderRequest(t, "restart")
	if after := readMateStatus(t); after.Loader == nil || after.Loader.Serving != updated.Latest {
		t.Fatalf("restart step: the loader reads %+v, want Mate %q serving", after.Loader, updated.Latest)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var r mate.UpdateReadiness
	if err := mate.UpdateRequest(ctx, "readiness", nil, &r); err != nil || r.Version != updated.Latest {
		t.Fatalf("health step: the local port answers %q (%v), want %s", r.Version, err, updated.Latest)
	}
	t.Logf("Mate %s serves", r.Version)
}

func readMateStatus(t *testing.T) mateStatus {
	t.Helper()
	out, err := exec.Command("zcp", "mate", "status", "--json").Output()
	if err != nil {
		t.Fatalf("zcp mate status: %v", err)
	}
	var s mateStatus
	if err := json.Unmarshal(out, &s); err != nil {
		t.Fatalf("decode zcp mate status: %v", err)
	}
	return s
}

// runLoaderRequest runs `zcp mate <command> … --wait` and fails the case
// with the loader's verdict unless it committed.
func runLoaderRequest(t *testing.T, command string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	argv := append([]string{"mate", command}, append(args, "--wait")...)
	out, err := exec.CommandContext(ctx, "zcp", argv...).CombinedOutput()
	if err != nil {
		t.Fatalf("zcp %v: %v: %s", argv, err, out)
	}
	t.Logf("zcp %v: %s", argv, out)
}
