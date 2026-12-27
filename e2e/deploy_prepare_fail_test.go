//go:build e2e

// Tests for: e2e — deploy with PREPARING_RUNTIME_FAILED status.
//
// Verifies that when prepareCommands fail during deploy, the polling
// terminates immediately (not 15-min timeout) and the response includes
// the actual PREPARING_RUNTIME_FAILED status with build logs.
//
// Prerequisites:
//   - ZCP_API_KEY set
//   - zcli vpn up <project-id> active (SSH access to zcp)
//
// Run: go test ./e2e/ -tags e2e -run TestE2E_DeployPrepareCommandsFailed -v -timeout 600s

package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/deployend"
	"github.com/zeropsio/zcp/internal/platform"
)

func TestE2E_DeployPrepareCommandsFailed(t *testing.T) {
	requireSSH(t, "zcp")
	h := newHarness(t)
	s := newSession(t, h.srv)

	suffix := randomSuffix()
	appHostname := "zcppf" + suffix

	// Register cleanup.
	t.Cleanup(func() {
		s.callTool("zerops_workflow", map[string]any{"action": "reset"})
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		cleanupServices(ctx, h.client, h.projectID, appHostname)
	})

	step := 0

	// --- Step 1: Bootstrap + adopt (deploy gate refuses un-adopted targets) ---
	step++
	logStep(t, step, "bootstrap dev service %s (full close — deploy gate needs adoption)", appHostname)
	importYAML := fmt.Sprintf(`services:
  - hostname: %s
    type: nodejs@22
    startWithoutCode: true
    minContainers: 1
`, appHostname)
	bootstrapDevServiceForDeploy(t, s, appHostname, "nodejs@22", importYAML, nil)
	t.Log("  Service ready")

	// --- Step 4: Write app with broken prepareCommands ---
	step++
	logStep(t, step, "writing app with broken prepareCommands to %s:/var/www", appHostname)

	// zerops.yml with valid build but broken run.prepareCommands.
	zeropsYml := fmt.Sprintf(`zerops:
  - setup: %s
    build:
      base: nodejs@22
      buildCommands:
        - echo "build ok"
      deployFiles: ./
    run:
      base: nodejs@22
      prepareCommands:
        - nonexistent_prepare_cmd_xyz_12345
      ports:
        - port: 3000
          httpSupport: true
      start: node server.js
`, appHostname)

	serverJS := `const http = require("http");
http.createServer((req, res) => res.end("ok")).listen(3000);
`

	writeAppViaSSH(t, appHostname, "/var/www", zeropsYml, serverJS)

	// Verify the broken prepareCommand is in the written file.
	out, err := sshExec(t, appHostname, "cat /var/www/zerops.yml")
	if err != nil {
		t.Fatalf("verify zerops.yml: %s (%v)", out, err)
	}
	if !strings.Contains(out, "nonexistent_prepare_cmd_xyz_12345") {
		t.Fatalf("broken prepareCommand not found in zerops.yml: %s", out)
	}
	t.Log("  App with broken prepareCommands written")

	// --- Step 5: Deploy and measure time ---
	step++
	logStep(t, step, "zerops_deploy targetService=%s", appHostname)

	deployStart := time.Now()
	deployResult := s.callTool("zerops_deploy", map[string]any{
		"targetService": appHostname,
	})
	deployDuration := time.Since(deployStart)

	deployText := getE2ETextContent(t, deployResult)
	t.Logf("  Deploy completed in %s", deployDuration.Truncate(time.Second))
	t.Logf("  Deploy response: %.500s", deployText)

	// Should NOT be an MCP error — failed deploy is a valid response.
	if deployResult.IsError {
		t.Fatalf("zerops_deploy returned MCP error (unexpected): %s", deployText)
	}

	// Should complete in < 5 minutes (not the 15-min timeout).
	if deployDuration > 5*time.Minute {
		t.Errorf("deploy took %s — expected < 5 minutes (defensive polling should terminate quickly)", deployDuration)
	}

	var parsed struct {
		End             deployend.End `json:"end"`
		BuildLogs       []string      `json:"buildLogs"`
		BuildLogsSource string        `json:"buildLogsSource"`
		NextActions     string        `json:"nextActions"`
	}
	if err := json.Unmarshal([]byte(deployText), &parsed); err != nil {
		t.Fatalf("parse deploy result: %v", err)
	}

	// --- Step 6: Verify PREPARING_RUNTIME_FAILED status ---
	step++
	logStep(t, step, "verifying PREPARING_RUNTIME_FAILED status")
	if !parsed.End.Failed() || parsed.End.Phase() != platform.VersionPhasePrepare {
		t.Errorf("end = %s, want a failed prepare", parsed.End.Line())
	}

	// --- Step 7: Verify buildLogs populated ---
	step++
	logStep(t, step, "verifying buildLogs populated")
	if len(parsed.BuildLogs) == 0 {
		t.Error("buildLogs is empty — expected pipeline output")
	} else {
		t.Logf("  buildLogs: %d lines", len(parsed.BuildLogs))
		for i, line := range parsed.BuildLogs {
			t.Logf("    [%d] %s", i, line)
		}
	}
	if parsed.BuildLogsSource != "build_container" {
		t.Errorf("buildLogsSource = %q, want %q", parsed.BuildLogsSource, "build_container")
	}

	// --- Step 8: Verify nextActions ---
	step++
	logStep(t, step, "verifying nextActions")
	if parsed.NextActions == "" {
		t.Error("expected non-empty nextActions")
	}
	// The curated prepare-failure suggestion names the failing phase
	// (run.prepareCommands) with concrete causes — it no longer echoes the
	// status constant.
	if !strings.Contains(parsed.NextActions, "prepareCommands") {
		t.Errorf("nextActions should target run.prepareCommands, got: %q", parsed.NextActions)
	}
	t.Logf("  nextActions: %s", parsed.NextActions)

	// --- Step 9: Delete service ---
	step++
	logStep(t, step, "cleaning up %s", appHostname)
	deleteText := s.mustCallSuccess("zerops_delete", map[string]any{
		"serviceHostname": appHostname,
		"consent":         appHostname,
	})
	deleteProcID := extractProcessID(t, deleteText)
	waitForProcess(s, deleteProcID)
	t.Logf("  Service %s deleted", appHostname)

	t.Log("")
	t.Log("=== PREPARE FAIL E2E RESULT ===")
	t.Logf("  status:           %s", parsed.End.Line())
	t.Logf("  buildLogs lines:  %d", len(parsed.BuildLogs))
	t.Logf("  deploy duration:  %s", deployDuration.Truncate(time.Second))
	t.Log("  PASS: PREPARING_RUNTIME_FAILED detected immediately with logs")
}
