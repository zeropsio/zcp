package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// LT-HELD: a reset or a confirm of a launch that another call holds changes
// nothing, and goes on once that call has ended.
// witness: internal/tools/launch_reset.go | takeLaunch(stateDir, launchID) → takeLaunch(stateDir, "none")
// witness: internal/tools/launch_confirm.go | takeLaunch(stateDir, launchID) → takeLaunch(stateDir, "none")
func TestLaunchLock_LTHeld_ResetAndConfirmWait(t *testing.T) {
	// non-parallel: captureAdminFactory mutates the package-global factory.
	launchID := generateLaunchID("src-proj", "myapp-prod")
	for _, tt := range []struct {
		name string
		call func(stateDir string, client platform.Client) (*mcp.CallToolResult, any, error)
	}{
		{"reset", func(stateDir string, client platform.Client) (*mcp.CallToolResult, any, error) {
			return handleLaunchReset(context.Background(), stateDir, "src-proj", client, WorkflowInput{
				ProductionProjectName: "myapp-prod",
				ConfirmDestructive:    &DestructiveAck{Operation: launchResetOperation, AcknowledgedTargets: []string{"myapp-prod"}},
			}, "")
		}},
		{"confirm", func(stateDir string, client platform.Client) (*mcp.CallToolResult, any, error) {
			return handleLaunchConfirmProduction(context.Background(), "src-proj", client, confirmInput(true), stateDir, "")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stateDir := t.TempDir()
			seedConfirmState(t, stateDir, topology.LaunchStatusLaunched, time.Time{})
			statePath := filepath.Join(stateDir, launchStateDir, launchID+".json")
			before, err := os.ReadFile(statePath)
			if err != nil {
				t.Fatal(err)
			}
			client := stagedSourceClient()
			captureAdminFactory(t, platform.NewMockProjectAdminClient())
			held, err := tryLaunchLock(stateDir, launchID)
			if err != nil {
				t.Fatal(err)
			}
			result, _, err := tt.call(stateDir, client)
			held.release()
			if err != nil {
				t.Fatal(err)
			}
			if text := getTextContent(t, result); !result.IsError || !strings.Contains(text, "another call holds this launch") {
				t.Errorf("while the launch is held: %s, want it refused as held", text)
			}
			if after, err := os.ReadFile(statePath); err != nil || string(after) != string(before) {
				t.Errorf("the held launch's record changed (%v)", err)
			}
			if stagedTokenValue(t, client, "svc-dev") == "" {
				t.Error("the held launch's staged token was deleted")
			}

			if result, _, err = tt.call(stateDir, client); err != nil || result.IsError {
				t.Errorf("once the launch is free: %v, %s, want it done", err, getTextContent(t, result))
			}
			if stagedTokenValue(t, client, "svc-dev") != "" {
				t.Error("the staged token is still there after the call")
			}
		})
	}
}
