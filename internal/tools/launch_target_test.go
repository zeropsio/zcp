package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// notMadeTargets are the failed launch records that do not prove zcp made
// their project: one of a project the person gave, and one written before a
// record named the given project's org.
func notMadeTargets() map[string]*launchState {
	record := func(clientID string) *launchState {
		return &launchState{
			LaunchID:              generateLaunchID("src", "myapp-prod"),
			SourceProjectID:       "src",
			TargetProjectName:     "myapp-prod",
			TargetProjectID:       "given-pid",
			TargetClientID:        clientID,
			TargetServiceHostname: "app",
			ImportedServices:      []importedServiceEntry{{ID: "svc-web", Name: "web"}, {ID: "svc-queue", Name: "queue"}},
			Status:                topology.LaunchStatusFailed,
			LastError:             "service web: process p1 terminal status FAILED",
		}
	}
	return map[string]*launchState{
		"a given project":                         record("org-target"),
		"a record that does not show who made it": record(""),
	}
}

// witness: internal/tools/launch_state.go | 	return s.CreateSent && s.TargetClientID == "" → 	return true
// witness: internal/tools/launch_state.go | 	return s.CreateSent && s.TargetClientID == "" → 	return s.TargetClientID == ""
func TestLaunchReset_LTGIVEN_AProjectZcpDidNotMakeStays(t *testing.T) {
	for name, state := range notMadeTargets() {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := writeLaunchState(dir, state); err != nil {
				t.Fatal(err)
			}
			source := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-app", Name: "app", ProjectID: "src"}})
			if _, err := ops.EnvSetService(context.Background(), source, "svc-app", ops.LaunchTokenEnvKey, sentinelMintedToken, true); err != nil {
				t.Fatal(err)
			}
			admin := platform.NewMockProjectAdminClient()
			defer installMockAdminFactory(t, admin)()

			first, _, _ := handleLaunchReset(context.Background(), dir, "src", source, WorkflowInput{ProductionProjectName: "myapp-prod", LaunchKey: "lk"}, "")
			if body := launchResetTextBody(t, first); !strings.Contains(body, "zcp never deletes project given-pid") || strings.Contains(body, `"projects"`) {
				t.Errorf("the first call must say the project stays and list no project, got %s", body)
			}
			result, _, _ := handleLaunchReset(context.Background(), dir, "src", source, WorkflowInput{
				ProductionProjectName: "myapp-prod",
				LaunchKey:             "lk",
				ConfirmDestructive:    &DestructiveAck{Operation: launchResetOperation, AcknowledgedTargets: []string{"myapp-prod"}},
			}, "")

			report := unmarshalResetReport(t, result)
			if admin.CapturedDeleteProject != "" || report.DeletedProjectID != "" {
				t.Errorf("reset deleted project %q (report %q)", admin.CapturedDeleteProject, report.DeletedProjectID)
			}
			for _, want := range []string{"zcp never deletes project given-pid", "web, queue"} {
				if !strings.Contains(report.Note, want) {
					t.Errorf("note lacks %q: %s", want, report.Note)
				}
			}
			if !report.StagedSecretDeleted {
				t.Errorf("the staged token must go with the reset, got %+v", report)
			}
			if _, err := os.Stat(filepath.Join(dir, launchStateDir, state.LaunchID+".json")); !os.IsNotExist(err) {
				t.Errorf("the launch's record must be gone, stat err = %v", err)
			}
		})
	}
}

// witness: internal/tools/workflow_launch_production.go | 	if stays := state.givenTargetStays(); stays != "" { → 	if stays := ""; stays != "" {
// witness: internal/tools/launch_failure_response.go | 	if stays := state.givenTargetStays(); stays != "" { → 	if stays := ""; stays != "" {
// witness: internal/tools/launch_status_recovery.go | 	if stays := terminal.givenTargetStays(); stays != "" { → 	if stays := ""; stays != "" {
// witness: internal/tools/launch_status_recovery.go | retrying. " + recent.givenTargetStays() + "\n" → retrying.\n"
func TestLaunchFailed_LTWORDS_AnswersSayTheProjectStays(t *testing.T) {
	t.Parallel()
	for name, state := range notMadeTargets() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := writeLaunchState(dir, state); err != nil {
				t.Fatal(err)
			}
			answers := map[string]string{
				"start again":          extractText(launchFailedWithProjectResponse(state)),
				"first deploy failed":  extractText(launchFirstDeployFailedResponse(state, state.TargetProjectID)),
				"status":               extractText(renderLaunchTerminalRecovery(nil, state)),
				"status beside others": launchOverlayAddendum(dir, "src"),
			}
			for which, answer := range answers {
				if !strings.Contains(answer, "zcp never deletes project given-pid") || !strings.Contains(answer, "web, queue") {
					t.Errorf("%s: must say the project stays and what this launch brought:\n%s", which, answer)
				}
				for _, wrong := range []string{"orphan", "delete the target project", "it deletes this production project"} {
					if strings.Contains(answer, wrong) {
						t.Errorf("%s: says %q of a project zcp did not make:\n%s", which, wrong, answer)
					}
				}
			}
		})
	}
}
