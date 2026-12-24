package tools

import (
	"context"
	"os"
	"path/filepath"
	"slices"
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

// givenProject keeps its variables as Zerops does: one is listed only once
// the process that creates it ended.
type givenProject struct {
	*platform.Mock
	envs, creating []platform.ProjectEnvVar
}

func (p *givenProject) GetProjectEnv(context.Context, string) ([]platform.ProjectEnvVar, error) {
	return slices.Clone(p.envs), nil
}

func (p *givenProject) CreateProjectEnv(ctx context.Context, projectID, key, content string, sensitive bool) (*platform.Process, error) {
	proc, err := p.Mock.CreateProjectEnv(ctx, projectID, key, content, sensitive)
	if err == nil {
		p.creating = append(p.creating, platform.ProjectEnvVar{ID: "env-" + key, Key: key, Content: content})
	}
	return proc, err
}

func (p *givenProject) DeleteProjectEnv(_ context.Context, envID string) (*platform.Process, error) {
	p.envs = slices.DeleteFunc(p.envs, func(e platform.ProjectEnvVar) bool { return e.ID == envID })
	return &platform.Process{ID: "proc-deleted", Status: "FINISHED"}, nil
}

func (p *givenProject) GetProcess(_ context.Context, id string) (*platform.Process, error) {
	p.envs, p.creating = append(p.envs, p.creating...), nil
	return &platform.Process{ID: id, Status: "FINISHED"}, nil
}

// witness: internal/tools/launch_existing_refused.go | 	state.TargetProjectID = "" →
// witness: internal/tools/launch_existing_refused.go | 		if _, err := ops.PollProcess(ctx, target, env.processID, nil); err != nil { → 		if err := error(nil); err != nil {
// witness: internal/tools/launch_existing_refused.go | 	if unstageErr := unstageLaunchToken(ctx, source, state.SourceProjectID, state.tokenHost()); unstageErr != nil { → 	if unstageErr := error(nil); unstageErr != nil {
// witness: internal/tools/launch_status_recovery.go | 			env.NextCall = terminal.givenRetryCall() →
// witness: internal/tools/launch_failure_response.go | pe.Code == platform.ErrPermissionDenied → pe.Code == ""
func TestLaunchExistingProject_LTREFUSED_ARefusedWriteEndsTheLaunchAndLeavesNothing(t *testing.T) {
	for name, refusedWrite := range map[string]string{"the services import": "ImportServices", "a project variable": "CreateProjectEnv"} {
		t.Run(name, func(t *testing.T) {
			stateDir := t.TempDir()
			installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
			source := pLP3MockClient()
			given := &givenProject{
				Mock: existingTargetMock(expectedExistingProjectID, nil).
					WithError(refusedWrite, platform.NewPlatformError(platform.ErrPermissionDenied, "Insufficient permissions", "")),
				envs: []platform.ProjectEnvVar{{ID: "env-theirs", Key: "SHOP_MODE", Content: "live"}},
			}
			defer setExistingProdTokenClientFactory(func(_, _ string) (platform.Client, error) { return given, nil })()
			launch := func() string {
				t.Helper()
				result, _, err := handleLaunchProduction(context.Background(), "source-project-id", source, nil, nil, existingCompleteInput(),
					stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
				if err != nil {
					t.Fatal(err)
				}
				return extractText(result)
			}

			answer := launch()
			for _, want := range []string{"Insufficient permissions", "ended and imported no service", "Its staged token is deleted", "its role does not allow this"} {
				if !strings.Contains(answer, want) {
					t.Errorf("answer lacks %q:\n%s", want, answer)
				}
			}
			if got := slices.Concat(given.envs, given.creating); len(got) != 1 || got[0].Key != "SHOP_MODE" {
				t.Errorf("the project must hold its own variable and none of the launch, got %+v", got)
			}
			staged, err := source.GetServiceEnv(context.Background(), "svc-app")
			if err != nil || len(staged) != 0 {
				t.Errorf("the staged token must be gone, got %+v, %v", staged, err)
			}
			state, err := readLaunchState(stateDir, generateLaunchID("source-project-id", "myapp-prod"))
			if err != nil {
				t.Fatal(err)
			}
			status := extractText(renderLaunchTerminalRecovery(nil, state))
			for _, want := range []string{"launch-failed", "Insufficient permissions", expectedExistingProjectID, "existingProdToken"} {
				if !strings.Contains(status, want) {
					t.Errorf("status lacks %q:\n%s", want, status)
				}
			}

			given.WithError(refusedWrite, nil)
			if again := launch(); !strings.Contains(again, `"status":"launched"`) {
				t.Errorf("the same launch must go through once the cause is fixed, got\n%s", again)
			}
		})
	}
}

// witness: internal/tools/launch_reset.go | with its databases and everything added to it since. Ask the person first and acknowledge only on their yes. → and nothing else.
func TestLaunchReset_LTMADEASK_AMadeProjectsFirstResetSaysWhatGoes(t *testing.T) {
	dir := t.TempDir()
	if err := writeLaunchState(dir, &launchState{
		LaunchID:          generateLaunchID("src", "myapp-prod"),
		SourceProjectID:   "src",
		TargetProjectName: "myapp-prod",
		TargetProjectID:   "made-pid",
		CreateSent:        true,
		Status:            topology.LaunchStatusFailed,
	}); err != nil {
		t.Fatal(err)
	}
	admin := platform.NewMockProjectAdminClient()
	defer installMockAdminFactory(t, admin)()

	first, _, _ := handleLaunchReset(context.Background(), dir, "src", platform.NewMock(), WorkflowInput{ProductionProjectName: "myapp-prod", LaunchKey: "lk"}, "")

	body := launchResetTextBody(t, first)
	for _, want := range []string{"deletes production project made-pid", "with its databases", "Ask the person first"} {
		if !strings.Contains(body, want) {
			t.Errorf("the first reset lacks %q: %s", want, body)
		}
	}
	if admin.CapturedDeleteProject != "" {
		t.Errorf("the first reset deleted project %q", admin.CapturedDeleteProject)
	}
}

// witness: internal/tools/launch_prod_ops.go | return s.ID == svc.ID } → return true }
func TestProdOps_LTPRODDELETE_AServiceTheLaunchDidNotImportStays(t *testing.T) {
	dir := t.TempDir()
	seedProdOpsState(t, dir, topology.LaunchStatusLaunched)
	admin := prodOpsAdminMock(t)

	result, _, _ := handleLaunchProdOps(context.Background(), "src-proj", platform.NewMock(), nil, WorkflowInput{
		ProductionProjectName: "myapp-prod",
		ProdOperation:         "delete-service",
		TargetService:         "db",
		LaunchKey:             "key-123",
		ConfirmDestructive:    &DestructiveAck{Operation: "prod-delete-service", AcknowledgedTargets: []string{"db"}},
	}, dir, "")

	if len(admin.DeletedServiceIDs) != 0 {
		t.Errorf("deleted %v, a database this launch did not import", admin.DeletedServiceIDs)
	}
	body := getTextContent(t, result)
	for _, want := range []string{"zcp did not import service", "they delete it in the Zerops app", "imported into it: app"} {
		if !strings.Contains(body, want) {
			t.Errorf("the answer lacks %q: %s", want, body)
		}
	}
}
