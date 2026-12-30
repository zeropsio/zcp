package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// TestProdCDActionsBlock pins FP-5 (the F7 item that was silently cut):
// a source pair with BuildIntegration=actions gets the tag→prod Actions
// track on the launched response — complete workflow file with CONCRETE
// prod service IDs from the import result, the ZEROPS_TOKEN_PROD secret
// command (user-held value, GH_TOKEN conveyance, never the launch key),
// and the release-act pointer. Webhook/none sources get nil (the
// pipeline atoms own the dashboard story).
func TestProdCDActionsBlock(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
		Hostname:         "weather",
		Mode:             topology.PlanModeSimple,
		GitPushState:     topology.GitPushConfigured,
		RemoteURL:        "https://github.com/acme/xy3",
		BuildIntegration: topology.BuildIntegrationActions,
		FirstDeployedAt:  "2026-06-10T09:00:00Z",
		BootstrapSession: "test",
		BootstrappedAt:   "2026-06-10",
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	state := &launchState{
		LaunchID:              "3f2a9c1e00000000",
		TargetServiceHostname: "weather",
		TargetProjectID:       "prod-1",
		ImportedServices: []importedServiceEntry{
			{ID: "prod-svc-9", Name: "weather"},
		},
		RuntimeProds: []launchRuntimeProd{
			{ProdHostname: "weather", RepoURL: "https://github.com/acme/xy3", SetupName: "weather"},
		},
	}

	block := prodCDActionsBlock(stateDir, state)
	if block == nil {
		t.Fatal("actions source must get the prodCD block")
	}
	wf, _ := block["workflowFile"].(map[string]any)
	content, _ := wf["content"].(string)
	for _, want := range []string{
		"tags: ['v[0-9]+.[0-9]+.[0-9]+']",
		`zcli push --service-id "prod-svc-9" --setup "weather"`,
		"ZEROPS_TOKEN_PROD",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("prod workflow missing %q:\n%s", want, content)
		}
	}
	if strings.Contains(content, " -g") {
		t.Errorf("prod job must NOT ship .git (prod is never git-read):\n%s", content)
	}
	secret, _ := block["secret"].(map[string]any)
	cmd, _ := secret["command"].(string)
	if !strings.Contains(cmd, "GH_TOKEN=") || !strings.Contains(cmd, "-R acme/xy3") {
		t.Errorf("secret command must convey GH_TOKEN per invocation against the right repo: %s", cmd)
	}
	// Single-token lifecycle (T1): the secret value comes from the STAGED
	// ZCP_LAUNCH_TOKEN service secret via a nested ssh read — never a
	// paste placeholder that would route the value through the transcript.
	if strings.Contains(cmd, "<paste") {
		t.Errorf("secret command must not carry a paste placeholder (transcript leak): %s", cmd)
	}
	if !strings.Contains(cmd, `'printf %s "$ZCP_LAUNCH_TOKEN_3F2A9C1E"'`) {
		t.Errorf("secret command must read the staged ZCP_LAUNCH_TOKEN secret over ssh: %s", cmd)
	}
	src, _ := secret["source"].(string)
	if !strings.Contains(src, "staged") || !strings.Contains(src, "ZEROPS_TOKEN_PROD") {
		t.Errorf("secret source must name the staged single-token truth: %s", src)
	}
	// T4: the hardening note carries the honest threat model (write
	// access ≈ read access on plain repo secrets) + the plan-tier truth.
	hardening, _ := block["hardening"].(string)
	if !strings.Contains(hardening, "environment") || !strings.Contains(hardening, "write-access") {
		t.Errorf("prodCD block must carry the environment-secret hardening note: %s", hardening)
	}

	// Webhook source → nil (dashboard story owns it).
	if err := workflow.UpdateServiceMeta(stateDir, "weather", func(m *workflow.ServiceMeta) error {
		m.BuildIntegration = topology.BuildIntegrationWebhook
		return nil
	}); err != nil {
		t.Fatalf("UpdateServiceMeta: %v", err)
	}
	if b := prodCDActionsBlock(stateDir, state); b != nil {
		t.Errorf("webhook source must not get the actions track; got %v", b)
	}
}

// TestProdCDActionsBlock_SecretCmd_HasEmptyTokenGuard pins F9: the launch-prod
// secret command routes through the shared guarded builder, so an empty staged
// launch token (e.g. the service secret didn't propagate) no longer silently
// writes an EMPTY ZEROPS_TOKEN_PROD repo secret — both the GH_TOKEN auth and the
// staged VALUE are guarded for emptiness and a clear marker is echoed instead of
// gh falling through to stored credentials / an empty write.
func TestProdCDActionsBlock_SecretCmd_HasEmptyTokenGuard(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
		Hostname:         "weather",
		Mode:             topology.PlanModeSimple,
		GitPushState:     topology.GitPushConfigured,
		RemoteURL:        "https://github.com/acme/xy3",
		BuildIntegration: topology.BuildIntegrationActions,
		FirstDeployedAt:  "2026-06-10T09:00:00Z",
		BootstrapSession: "test",
		BootstrappedAt:   "2026-06-10",
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	state := &launchState{
		LaunchID:              "3f2a9c1e00000000",
		TargetServiceHostname: "weather",
		TargetProjectID:       "prod-1",
		ImportedServices:      []importedServiceEntry{{ID: "prod-svc-9", Name: "weather"}},
		RuntimeProds:          []launchRuntimeProd{{ProdHostname: "weather", RepoURL: "https://github.com/acme/xy3", SetupName: "weather"}},
	}
	block := prodCDActionsBlock(stateDir, state)
	secret, _ := block["secret"].(map[string]any)
	cmd, _ := secret["command"].(string)
	for _, want := range []string{`[ -n "$_t" ]`, `[ -n "$_v" ]`} {
		if !strings.Contains(cmd, want) {
			t.Errorf("secret command must guard emptiness with %q (no silent empty-secret write): %s", want, cmd)
		}
	}
	if !strings.Contains(cmd, "empty") {
		t.Errorf("secret command must echo a clear empty-token marker, not silently fall through: %s", cmd)
	}
	// Still secret-to-secret (value read over ssh, never a paste placeholder).
	if !strings.Contains(cmd, `'printf %s "$ZCP_LAUNCH_TOKEN_3F2A9C1E"'`) {
		t.Errorf("secret command must still read the staged ZCP_LAUNCH_TOKEN over ssh: %s", cmd)
	}
}
