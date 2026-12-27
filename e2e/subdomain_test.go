//go:build e2e

// Tests for: e2e — explicit subdomain enable lifecycle via zerops_subdomain.
//
// This test exercises the EXPLICIT recovery path: provision, deploy, then
// call zerops_subdomain action="enable" to confirm idempotency + HTTP 200.
// As of plans/subdomain-auto-enable-foundation-fix-2026-05-03.md (Phase 1),
// zerops_deploy auto-enables the L7 subdomain on first deploy for eligible
// modes — agents do NOT need to call zerops_subdomain manually in the happy
// path. This test still calls it explicitly to verify the recovery primitive
// (idempotent re-enable, URL retrieval, HTTP reachability). Auto-enable on
// first deploy is covered by the deploy-path tests (deploy_test.go).
//
// Prerequisites:
//   - ZCP_API_KEY set
//   - zcli installed and in PATH
//
// Run: go test ./e2e/ -tags e2e -run TestE2E_Subdomain -v -timeout 600s

package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/deployend"
)

// httpGetStatus sends an HTTP GET to the given URL and returns the status code.
// Returns -1 on error (timeout, DNS, connection refused, etc).
func httpGetStatus(url string, timeout time.Duration) int {
	client := &http.Client{Timeout: timeout}
	resp, err := client.Get(url)
	if err != nil {
		return -1
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// pollHTTPHealth polls a URL until it returns 200 or the deadline is reached.
// Returns the final status code and whether it reached 200.
func pollHTTPHealth(url string, interval, deadline time.Duration) (int, bool) {
	timer := time.NewTimer(deadline)
	defer timer.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		code := httpGetStatus(url, 10*time.Second)
		if code == 200 {
			return code, true
		}
		select {
		case <-timer.C:
			return code, false
		case <-ticker.C:
		}
	}
}

func TestE2E_Subdomain(t *testing.T) {
	// Check zcli is available.
	if _, err := exec.LookPath("zcli"); err != nil {
		t.Skip("zcli not in PATH — skipping subdomain E2E test")
	}

	h := newHarness(t)
	s := newSession(t, h.srv)

	suffix := randomSuffix()
	appHostname := "zcpsub" + suffix

	// Create minimal app in temp directory.
	appDir := createMinimalApp(t, appHostname)
	t.Logf("Created minimal app in %s", appDir)

	// Register cleanup to delete test service even if test fails.
	t.Cleanup(func() {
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
    minContainers: 1
    startWithoutCode: true
    enableSubdomainAccess: true
`, appHostname)
	bootstrapDevServiceForDeploy(t, s, appHostname, "nodejs@22", importYAML, nil)
	t.Log("  Service ready")

	// --- Step 3: Deploy via zerops_deploy (SSH self-deploy) ---
	step++
	logStep(t, step, "zerops_deploy targetService=%s", appHostname)
	// SSH self-deploy reads the SOURCE container's filesystem — push the
	// locally created app into /var/www first (a Mac path in workingDir is
	// meaningless on the container).
	pushDirViaSSH(t, appHostname, appDir, "/var/www")
	deployText := s.mustCallSuccess("zerops_deploy", map[string]any{
		"targetService": appHostname,
	})
	var deployResult struct {
		End deployend.End `json:"end"`
	}
	if err := json.Unmarshal([]byte(deployText), &deployResult); err != nil {
		t.Fatalf("parse deploy result: %v", err)
	}
	if !deployResult.End.Deployed() {
		t.Errorf("end = %s, want deployed", deployResult.End.Line())
	}
	t.Logf("  Deploy: %s", deployResult.End.Line())

	// --- Step 4: Verify service is RUNNING ---
	step++
	logStep(t, step, "verify RUNNING")
	var svcStatus string
	for i := 0; i < 20; i++ {
		discoverText := s.mustCallSuccess("zerops_discover", map[string]any{
			"service": appHostname,
		})
		var disc struct {
			Services []struct {
				Status string `json:"status"`
			} `json:"services"`
		}
		if err := json.Unmarshal([]byte(discoverText), &disc); err != nil {
			t.Fatalf("parse discover: %v", err)
		}
		if len(disc.Services) > 0 {
			svcStatus = disc.Services[0].Status
			if svcStatus == "RUNNING" || svcStatus == "ACTIVE" {
				break
			}
		}
		time.Sleep(5 * time.Second)
	}
	if svcStatus != "RUNNING" && svcStatus != "ACTIVE" {
		t.Fatalf("service status = %s, want RUNNING or ACTIVE", svcStatus)
	}
	t.Logf("  Service status: %s", svcStatus)

	// --- Step 4b: Start the dev server — a dev-mode dynamic runtime serves
	// nothing after its deploy until one runs (PA-1, docs/spec-workflows.md
	// §8 O3), so without it the subdomain below answers 502. ---
	logStep(t, step, "zerops_dev_server action=start on %s", appHostname)
	startDevServerForSubdomain(t, s, appHostname, "node server.js", 3000)

	// --- Step 5: Enable subdomain and get URL from response ---
	step++
	logStep(t, step, "zerops_subdomain action=enable (explicit activation + get URL)")
	enableText := s.mustCallSuccess("zerops_subdomain", map[string]any{
		"serviceHostname": appHostname,
		"action":          "enable",
	})
	var enableResult struct {
		Status        string   `json:"status,omitempty"`
		Action        string   `json:"action"`
		SubdomainUrls []string `json:"subdomainUrls"`
	}
	if err := json.Unmarshal([]byte(enableText), &enableResult); err != nil {
		t.Fatalf("parse enable result: %v", err)
	}
	t.Logf("  Enable result: action=%s status=%s urls=%v", enableResult.Action, enableResult.Status, enableResult.SubdomainUrls)
	if enableResult.Action != "enable" {
		t.Errorf("action = %s, want enable", enableResult.Action)
	}
	if len(enableResult.SubdomainUrls) == 0 {
		t.Fatal("expected subdomainUrls in enable response")
	}
	subdomainURL := enableResult.SubdomainUrls[0]
	t.Logf("  subdomainUrl = %s", subdomainURL)

	// Wait for enable process to complete if one was returned.
	var enableProc struct {
		Process *struct {
			ID string `json:"id"`
		} `json:"process"`
	}
	if err := json.Unmarshal([]byte(enableText), &enableProc); err == nil && enableProc.Process != nil && enableProc.Process.ID != "" {
		t.Logf("  Waiting for enable process %s", enableProc.Process.ID)
		waitForProcess(s, enableProc.Process.ID)
	}

	// --- Step 6: Poll subdomain until HTTP 200 ---
	step++
	logStep(t, step, "HTTP health check AFTER explicit enable (expect 200)")
	healthURL := subdomainURL + "/health"
	code, ok := pollHTTPHealth(healthURL, 5*time.Second, 60*time.Second)
	if !ok {
		t.Fatalf("subdomain health check failed: last status=%d, want 200", code)
	}
	t.Logf("  Post-enable HTTP status: %d", code)

	// --- Step 7: Verify subdomain is idempotent (second enable = safe) ---
	// The Zerops API may return already_enabled, or start a new process that
	// finishes/fails quickly. Either way, the subdomain should remain active.
	step++
	logStep(t, step, "zerops_subdomain action=enable (idempotent check)")
	enable2Result := s.callTool("zerops_subdomain", map[string]any{
		"serviceHostname": appHostname,
		"action":          "enable",
	})
	enable2Text := getE2ETextContent(t, enable2Result)
	if strings.Contains(enable2Text, "already_enabled") {
		t.Log("  Confirmed: idempotent (already_enabled)")
	} else {
		t.Logf("  Second enable response: %s", enable2Text)
		// Wait for any triggered process to complete before cleanup.
		var proc2 struct {
			Process *struct {
				ID string `json:"id"`
			} `json:"process"`
		}
		if err := json.Unmarshal([]byte(enable2Text), &proc2); err == nil && proc2.Process != nil && proc2.Process.ID != "" {
			t.Logf("  Waiting for process %s to settle", proc2.Process.ID)
			// Poll but don't fatal on FAILED — the process failing is acceptable
			// behavior for idempotent re-enable.
			for i := 0; i < maxPollAttempts; i++ {
				pText := s.mustCallSuccess("zerops_process", map[string]any{
					"processId": proc2.Process.ID,
				})
				var ps struct {
					Status string `json:"status"`
				}
				if err := json.Unmarshal([]byte(pText), &ps); err == nil {
					if ps.Status == "FINISHED" || ps.Status == "FAILED" || ps.Status == "CANCELED" {
						t.Logf("  Process settled: %s", ps.Status)
						break
					}
				}
				time.Sleep(pollInterval)
			}
		}
	}
	// Verify subdomain is still active after second enable.
	finalCode := httpGetStatus(healthURL, 10*time.Second)
	if finalCode != 200 {
		t.Errorf("subdomain health after second enable: %d, want 200", finalCode)
	}

	// --- Step 8: Disable ---
	step++
	logStep(t, step, "zerops_subdomain action=disable")
	s.mustCallSuccess("zerops_subdomain", map[string]any{
		"serviceHostname": appHostname,
		"action":          "disable",
	})
	waitForSubdomainOff(t, h, appHostname)

	// --- Step 9: Delete service ---
	step++
	logStep(t, step, "zerops_delete %s", appHostname)
	deleteText := s.mustCallSuccess("zerops_delete", map[string]any{
		"serviceHostname": appHostname,
		"consent":         appHostname,
	})
	deleteProcID := extractProcessID(t, deleteText)
	t.Logf("  Delete process: %s", deleteProcID)
	waitForProcess(s, deleteProcID)
	t.Log("  Service cleaned up successfully")
}

// waitForSubdomainOff polls the service until its public access is off: a
// read right after the disable process can still show it on.
func waitForSubdomainOff(t *testing.T, h *e2eHarness, hostname string) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for {
		services, err := h.client.ListServicesDirect(context.Background(), h.projectID)
		if err != nil {
			t.Fatalf("list services: %v", err)
		}
		for i := range services {
			if services[i].Name == hostname && !services[i].SubdomainAccess {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: public access is still on 45 s after the disable", hostname)
		}
		time.Sleep(2 * time.Second)
	}
}
