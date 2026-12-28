package tools

import (
	"context"
	"os"
	"path/filepath"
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

// LT-OWNDELIVERY: a second production of a repository takes a workflow file
// and a secret of its own; the only one has the names it always had.
// witness: internal/tools/workflow_launch_production.go | writeNewLaunch(stateDir, state) → writeLaunchState(stateDir, state)
// witness: internal/tools/launch_existing.go | writeNewLaunch(stateDir, state) → writeLaunchState(stateDir, state)
// witness: internal/tools/launch_prod_pipeline.go | && launchRepository(stateDir, other) == repository →
// witness: internal/tools/launch_prod_pipeline.go | strings.ToLower(owner + "/" + repo) → owner + "/" + repo
// witness: internal/tools/launch_prod_pipeline.go | other.Status != topology.LaunchStatusFailed → other.Status != topology.LaunchStatusReadyToLaunch
func TestLaunchDelivery_LTOwndelivery_ASecondProductionLeavesTheFirst(t *testing.T) {
	// non-parallel: the launches swap the package's client factories.
	unchanged := func(*launchState) {}
	earlier := map[string]struct {
		launch *launchState
		own    bool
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
				if own := path != firstWorkflowPath && secret != firstSecretName; own != first.own {
					t.Errorf("file %q, secret %q: own = %t, want %t", path, secret, own, first.own)
				}
				note, _ := block["otherProductions"].(string)
				if named := strings.Contains(note, "earlier-prod") && strings.Contains(note, firstWorkflowPath); named != first.own {
					t.Errorf("the first production named = %t, want %t: %q", named, first.own, note)
				}
				if first.launch == nil {
					return
				}
				if path, secret = deliveryNames(t, prodCDActionsBlock(stateDir, first.launch)); path != firstWorkflowPath || secret != firstSecretName {
					t.Errorf("the first production moved to %q, %q", path, secret)
				}
			})
		}
	}
}

// LT-OLDDELIVERY: of two launches an older zcp recorded without names, the
// newest keeps the shared ones and the older takes its own, also in the
// command that renews its token.
// witness: internal/tools/launch_prod_pipeline.go | other.CreatedAt.After(state.CreatedAt) → other.CreatedAt.Before(state.CreatedAt)
// witness: internal/tools/launch_confirm.go | prodPipelineOf(stateDir, state).SecretName → firstProdPipeline().SecretName
func TestLaunchDelivery_LTOlddelivery_TheNewestKeepsTheSharedNames(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
	older := earlierLaunch("src", canonicalLaunchTestRemoteURL, func(*launchState) {})
	newest := earlierLaunch("src", canonicalLaunchTestRemoteURL, func(s *launchState) {
		s.LaunchID, s.TargetProjectName, s.CreatedAt = generateLaunchID("src", "newest-prod"), "newest-prod", time.Now()
	})
	for _, s := range []*launchState{older, newest} {
		if err := writeLaunchState(stateDir, s); err != nil {
			t.Fatal(err)
		}
	}
	if path, secret := deliveryNames(t, prodCDActionsBlock(stateDir, newest)); path != firstWorkflowPath || secret != firstSecretName {
		t.Errorf("the newest: %q, %q, want the shared names", path, secret)
	}
	path, secret := deliveryNames(t, prodCDActionsBlock(stateDir, older))
	if path == firstWorkflowPath || secret == firstSecretName {
		t.Errorf("the older: %q, %q, want its own", path, secret)
	}
	if renew := launchSecretRefreshCommand(stateDir, older); !strings.Contains(renew, "gh secret set "+secret+" ") {
		t.Errorf("the older renews another production's secret: %s", renew)
	}
}

// LT-DOUBTDELIVERY: a launch that cannot tell whether it is the repository's
// first takes names of its own; one that takes the shared names has the agent
// read the repository's file before it writes.
// witness: internal/tools/launch_prod_pipeline.go | 			unread = err →
// witness: internal/tools/launch_prod_pipeline.go | "repo-"+generateLaunchID(launchRepository(stateDir, state), "") → "repo-"+state.LaunchID
// witness: internal/tools/workflow_launch_production.go | "1. " + takenStep(state, pipeline) + firstStep → "1. " + firstStep
func TestLaunchDelivery_LTDoubtdelivery_TakesItsOwnNames(t *testing.T) {
	// non-parallel: the launches swap the package's client factories.
	doubts := map[string]func(t *testing.T, stateDir string){
		"a record cannot be read": func(t *testing.T, stateDir string) {
			t.Helper()
			dir := filepath.Join(stateDir, launchStateDir)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "torn.json"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"another launch of the repository starts": func(t *testing.T, stateDir string) {
			t.Helper()
			lock, err := tryLaunchLock(stateDir, "repo-"+generateLaunchID("example/myapp", ""))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(lock.release)
		},
		"": func(*testing.T, string) {},
	}
	for doubt, arrange := range doubts {
		t.Run(doubt, func(t *testing.T) {
			stateDir := t.TempDir()
			installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
			arrange(t, stateDir)
			block := launchAnswers()["a new project"](t, stateDir).ProdCD
			path, secret := deliveryNames(t, block)
			if own := path != firstWorkflowPath && secret != firstSecretName; own != (doubt != "") {
				t.Errorf("file %q, secret %q", path, secret)
			}
			steps, _ := block["steps"].([]any)
			first, _ := steps[0].(string)
			if looks := strings.Contains(first, "First read "+firstWorkflowPath); looks != (doubt == "") {
				t.Errorf("the agent reads the shared file first = %t: %s", looks, first)
			}
		})
	}
}
