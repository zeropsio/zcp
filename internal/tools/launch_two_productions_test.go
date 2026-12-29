package tools

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

const (
	firstWorkflowPath = ".github/workflows/zerops-prod.yml"
	firstSecretName   = "ZEROPS_TOKEN_PROD"
)

// earlierLaunch is a launch of the same source project under another
// production name.
func earlierLaunch(sourceProjectID, repoURL string, change func(*launchState)) *launchState {
	s := &launchState{
		LaunchID:              generateLaunchID(sourceProjectID, "earlier-prod"),
		SourceProjectID:       sourceProjectID,
		SourceRepoURL:         repoURL,
		TargetProjectName:     "earlier-prod",
		TargetProjectID:       "earlier-pid",
		TargetServiceHostname: "app",
		ImportedServices:      []importedServiceEntry{{ID: "svc-earlier", Name: "app"}},
		RuntimeProds:          []launchRuntimeProd{{ProdHostname: "app", SetupName: "prod"}},
		CreateSent:            true,
		Status:                topology.LaunchStatusLaunched,
		CreatedAt:             time.Now().Add(-time.Hour),
	}
	change(s)
	return s
}

// deliveryNames are the workflow file and repo secret a prodCd block writes.
func deliveryNames(t *testing.T, block map[string]any) (path, secret string) {
	t.Helper()
	file, _ := block["workflowFile"].(map[string]any)
	sec, _ := block["secret"].(map[string]any)
	path, _ = file["path"].(string)
	secret, _ = sec["name"].(string)
	content, _ := file["content"].(string)
	command, _ := sec["command"].(string)
	if path == "" || !strings.Contains(content, "secrets."+secret+" }}") || !strings.Contains(command, secret+" ") {
		t.Errorf("file %q, secret %q: the file and the command must use that secret\n%s\n%s", path, secret, content, command)
	}
	return path, secret
}

// launchAnswers launches "myapp-prod" from the service app both ways.
func launchAnswers() map[string]func(t *testing.T, stateDir string) launchProductionResponse {
	return map[string]func(t *testing.T, stateDir string) launchProductionResponse{
		"a new project": func(t *testing.T, stateDir string) launchProductionResponse {
			t.Helper()
			admin := platform.NewMockProjectAdminClient().WithImportResult(&platform.ImportResult{
				ProjectID: "new-prod-id", ProjectName: "myapp-prod",
				ServiceStacks: []platform.ImportedServiceStack{{ID: "svc-new", Name: "app"}},
			})
			defer installMockAdminFactory(t, admin)()
			input := existingCompleteInput()
			input.ExistingProjectID, input.ExistingProdToken, input.LaunchKey = "", "", sentinelLaunchKey
			return launchAnswer(t, stateDir, input)
		},
		"a given project": func(t *testing.T, stateDir string) launchProductionResponse {
			t.Helper()
			defer setExistingProdTokenClientFactory(func(_, _ string) (platform.Client, error) {
				return existingTargetMock(expectedExistingProjectID, nil), nil
			})()
			return launchAnswer(t, stateDir, existingCompleteInput())
		},
	}
}

func launchAnswer(t *testing.T, stateDir string, input WorkflowInput) launchProductionResponse {
	t.Helper()
	result, _, err := handleLaunchProduction(context.Background(), "source-project-id", pLP3MockClient(), nil, nil, input,
		stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
	if err != nil {
		t.Fatal(err)
	}
	answer := decodeLaunchResp(t, []byte(extractText(result)))
	if answer.Status != topology.LaunchStatusLaunched || answer.ProdCD == nil {
		t.Fatalf("want it launched with its delivery: %s", extractText(result))
	}
	return answer
}

// LT-OWNDELIVERY: every production takes a workflow file and a secret of its
// own, and its answer names the repository's other productions.
// witness: internal/tools/launch_prod_pipeline.go | return launchRepository(stateDir, p.state) == repository → return p.state != nil
// witness: internal/tools/launch_prod_pipeline.go | return strings.ToLower(ownerRepoOf(remote)) → return ownerRepoOf(remote)
// witness: internal/tools/launch_prod_pipeline.go | s.Status != topology.LaunchStatusFailed → s.Status != topology.LaunchStatusFailed+"-"
func TestLaunchDelivery_LTOwndelivery_ASecondProductionLeavesTheFirst(t *testing.T) {
	// non-parallel: the launches swap the package's client factories.
	unchanged := func(*launchState) {}
	earlier := map[string]struct {
		launch *launchState
		named  bool
	}{
		"none":                         {nil, false},
		"launched":                     {earlierLaunch("source-project-id", canonicalLaunchTestRemoteURL, unchanged), true},
		"launched, the address's case": {earlierLaunch("source-project-id", strings.ToUpper(canonicalLaunchTestRemoteURL[len("https://"):]), func(s *launchState) { s.SourceRepoURL = "https://" + strings.TrimSuffix(s.SourceRepoURL, ".GIT") }), true},
		"its create unanswered": {earlierLaunch("source-project-id", canonicalLaunchTestRemoteURL, func(s *launchState) {
			s.Status, s.TargetProjectID = topology.LaunchStatusLaunching, ""
		}), true},
		"refused, nothing made": {earlierLaunch("source-project-id", canonicalLaunchTestRemoteURL, func(s *launchState) {
			s.Status, s.TargetProjectID = topology.LaunchStatusFailed, ""
		}), false},
		"another repository": {earlierLaunch("source-project-id", "https://github.com/example/elsewhere", unchanged), false},
	}
	for into, launch := range launchAnswers() {
		for name, first := range earlier {
			t.Run(into+", earlier "+name, func(t *testing.T) {
				stateDir := t.TempDir()
				installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
				if first.launch != nil {
					if err := writeLaunchState(stateDir, first.launch); err != nil {
						t.Fatal(err)
					}
				}
				block := launch(t, stateDir).ProdCD
				path, secret := deliveryNames(t, block)
				if path == firstWorkflowPath || secret == firstSecretName {
					t.Errorf("file %q, secret %q: may be another production's", path, secret)
				}
				note, _ := block["otherProductions"].(string)
				if named := strings.Contains(note, "earlier-prod"); named != first.named {
					t.Errorf("the first production named = %t, want %t: %q", named, first.named, note)
				}
				if first.launch == nil {
					return
				}
				if own := ownProdPipeline(first.launch); own.WorkflowPath == path || own.SecretName == secret {
					t.Errorf("the two share %v", own)
				}
			})
		}
	}
}
