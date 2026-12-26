//go:build e2e

// Tests for: e2e — import.yaml lifecycle during bootstrap.
//
// Verifies that after bootstrap provision step:
// 1. import.yaml is copied to each mounted service (persists via deployFiles: [.])
// 2. In container mode: import.yaml is removed from project root
// 3. In local mode: import.yaml stays at project root
// 4. Mount readiness probe ensures SSHFS is ready before file operations
//
// Prerequisites:
//   - ZCP_API_KEY set
//   - zcli vpn up <project-id> active (for SSH verification)
//
// Run: go test ./e2e/ -tags e2e -run TestE2E_ImportProvenance -v -timeout 600s

package e2e_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

func TestE2E_ImportProvenance_StoredInState(t *testing.T) {
	h := newHarness(t)
	s := newSession(t, h.srv)

	suffix := randomSuffix()[:4]
	appHostname := "inc" + suffix + "app"
	dbHostname := "inc" + suffix + "db"

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		s.callTool("zerops_workflow", map[string]any{"action": "reset"})
		cleanupServices(ctx, h.client, h.projectID, appHostname, dbHostname)
	})

	step := 0

	// --- Step 1: Start bootstrap ---
	step++
	logStep(t, step, "start bootstrap workflow")
	s.callTool("zerops_workflow", map[string]any{"action": "reset"})
	// Phase 1: discovery (no route).
	s.mustCallSuccess("zerops_workflow", map[string]any{
		"action":   "start",
		"workflow": "bootstrap",
		"intent":   "e2e import provenance test",
	})
	// Phase 2: commit with route=classic — returns progress envelope.
	startText := s.mustCallSuccess("zerops_workflow", map[string]any{
		"action":   "start",
		"workflow": "bootstrap",
		"route":    "classic",
		"intent":   "e2e import provenance test",
	})
	var startResp bootstrapProgress
	if err := json.Unmarshal([]byte(startText), &startResp); err != nil {
		t.Fatalf("parse start (phase 2): %v", err)
	}
	t.Logf("  Session: %s", startResp.SessionID)

	// --- Step 2: Complete discover with plan ---
	step++
	logStep(t, step, "complete discover")
	plan := []any{
		map[string]any{
			"runtime": map[string]any{
				"devHostname":   appHostname,
				"type":          "nodejs@22",
				"bootstrapMode": "simple",
			},
			"dependencies": []any{
				map[string]any{
					"hostname":   dbHostname,
					"type":       "postgresql@16",
					"mode":       "NON_HA",
					"resolution": "CREATE",
				},
			},
		},
	}
	s.mustCallSuccess("zerops_workflow", map[string]any{
		"action": "complete",
		"step":   "discover",
		"plan":   plan,
	})

	// --- Step 3: Import services via file path (not inline content) ---
	step++
	logStep(t, step, "import services from file")
	importContent := buildImportYAML([]importService{
		{Hostname: dbHostname, Type: "postgresql@16", Mode: "NON_HA", Priority: 10},
		{Hostname: appHostname, Type: "nodejs@22", StartWithoutCode: true, EnableSubdomain: true},
	})

	// Write import.yaml to the working directory (the server derives state dir from CWD).
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	stateDir := filepath.Join(cwd, ".zcp", "state")
	projectRoot := cwd
	importPath := filepath.Join(projectRoot, "import.yaml")
	if err := os.WriteFile(importPath, []byte(importContent), 0o644); err != nil {
		t.Fatalf("write import.yaml: %v", err)
	}
	t.Logf("  Wrote import.yaml to %s (%d bytes)", importPath, len(importContent))

	// Import via file path (this is how container agents use it).
	importText := s.mustCallSuccess("zerops_import", map[string]any{
		"filePath": importPath,
	})
	t.Logf("  Import result: %s", truncate(importText, 200))

	// Wait for services.
	waitForServiceStatus(s, appHostname, "RUNNING", "ACTIVE")
	waitForServiceReady(s, dbHostname)

	// Discover env vars (required by provision checker).
	s.mustCallSuccess("zerops_discover", map[string]any{"includeEnvs": true})

	// --- Step 4: Complete provision — this triggers cleanup ---
	step++
	logStep(t, step, "complete provision (triggers import.yaml cleanup)")
	provText := s.mustCallSuccess("zerops_workflow", map[string]any{
		"action":      "complete",
		"step":        "provision",
		"attestation": "All services created for import provenance test.",
	})
	var provResp bootstrapProgress
	if err := json.Unmarshal([]byte(provText), &provResp); err != nil {
		t.Fatalf("parse provision: %v", err)
	}
	assertProvisionPassed(t, provResp)
	t.Logf("  Provision passed: %s", provResp.CheckResult.Summary)

	// --- Step 5: Verify import.yaml stays at root (local mode = noop) ---
	step++
	logStep(t, step, "verify import.yaml at root (local mode keeps it)")
	if _, err := os.Stat(importPath); err != nil {
		t.Fatalf("import.yaml should stay at root in local mode, but got: %v", err)
	}
	t.Log("  Confirmed: import.yaml kept at root (local mode)")

	// Verify no provenance file in state dir (import.yaml belongs on service, not ZCP state).
	provenancePath := filepath.Join(stateDir, "import-provenance.yaml")
	if _, err := os.Stat(provenancePath); err == nil {
		t.Errorf("provenance file should NOT exist in state dir, but found at %s", provenancePath)
	}

	// Verify content matches what was imported.
	rootData, err := os.ReadFile(importPath)
	if err != nil {
		t.Fatalf("read import.yaml: %v", err)
	}
	for _, hostname := range []string{appHostname, dbHostname} {
		if !strings.Contains(string(rootData), hostname) {
			t.Errorf("import.yaml should contain hostname %q, but doesn't", hostname)
		}
	}
	t.Log("  All hostnames present in import.yaml")

	// Clean up the file we created.
	os.Remove(importPath)
}

// TestE2E_ImportProvenance_MountWriteAfterReadiness mounts a service that was
// created a moment ago with zcp's own mounter and writes through the mount. It
// runs in the zcp container, the only place the mounter works.
func TestE2E_ImportProvenance_MountWriteAfterReadiness(t *testing.T) {
	if _, err := exec.LookPath("zsc"); err != nil {
		t.Skip("zsc not found: the mounter works only in a zcp container")
	}
	h := newHarness(t)
	s := newSession(t, h.srv)

	appHostname := "zcpapp" + randomSuffix()[:4]
	mountPath := "/var/www/" + appHostname
	mounter := platform.NewSystemMounter()

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		_ = mounter.ForceUnmount(ctx, appHostname, mountPath)
		_ = os.Remove(mountPath)
		cleanupServices(ctx, h.client, h.projectID, appHostname)
	})

	logStep(t, 1, "import %s", appHostname)
	s.callTool("zerops_workflow", map[string]any{"action": "reset"})
	s.mustCallSuccess("zerops_workflow", map[string]any{
		"action": "start", "workflow": "bootstrap", "intent": t.Name(),
	})
	s.mustCallSuccess("zerops_workflow", map[string]any{
		"action": "start", "workflow": "bootstrap", "route": "classic", "intent": t.Name(),
	})
	s.mustCallSuccess("zerops_import", map[string]any{"content": buildImportYAML([]importService{
		{Hostname: appHostname, Type: "nodejs@22", StartWithoutCode: true},
	})})
	waitForServiceReady(s, appHostname)

	logStep(t, 2, "mount %s at %s", appHostname, mountPath)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	started := time.Now()
	if err := mounter.Mount(ctx, appHostname, mountPath); err != nil {
		t.Fatalf("mount %s: %v", appHostname, err)
	}
	t.Logf("  mounted in %s", time.Since(started).Round(time.Millisecond))

	logStep(t, 3, "write through the mount and read on %s", appHostname)
	const content = "services:\n  - hostname: test\n    type: nodejs@22"
	if err := os.WriteFile(filepath.Join(mountPath, "import_test.yaml"), []byte(content), 0o600); err != nil {
		t.Fatalf("write through the mount: %v", err)
	}
	out, err := sshExec(t, appHostname, "cat /var/www/import_test.yaml")
	if err != nil {
		t.Fatalf("read on %s: %s (%v)", appHostname, out, err)
	}
	if !strings.Contains(out, content) {
		t.Errorf("the file on %s reads %q, want %q", appHostname, out, content)
	}

	logStep(t, 4, "unmount")
	if err := mounter.Unmount(ctx, appHostname, mountPath); err != nil {
		t.Errorf("unmount %s: %v", mountPath, err)
	}
}
