package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

func launchCalls(t *testing.T, client *platform.Mock) func(WorkflowInput) string {
	t.Helper()
	dir := t.TempDir()
	installLaunchGateReady(t, dir, "app", canonicalLaunchTestRemoteURL)
	call := func(input WorkflowInput) string {
		t.Helper()
		result, _, err := handleLaunchProduction(t.Context(), "source-project-id", client, nil, nil, input, dir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
		if err != nil {
			t.Fatal(err)
		}
		return extractText(result)
	}
	return call
}

func reviewedLaunch(t *testing.T, client *platform.Mock) func(WorkflowInput) string {
	t.Helper()
	call := launchCalls(t, client)
	if text := call(pLP3CompleteInput()); !strings.Contains(text, "ready-to-launch") {
		t.Fatalf("no preview: %s", text)
	}
	return call
}

// witness: internal/tools/workflow_launch_production.go | launchSourceDriftResponse(corpus, existing, launchBundle) → launchSourceDriftResponse(corpus, nil, launchBundle)
func TestLaunchProduction_LSDrift_RefusesBeforeMintOrCreate(t *testing.T) {
	// non-parallel: setProjectAdminClientFactory changes package state.
	for _, sensitive := range []bool{false, true} {
		client := pLP3MockClient().WithTokenDelegations(usableDelegation())
		set := func(flag bool) {
			client.WithProjectEnv([]platform.ProjectEnvVar{{Key: "LOG_LEVEL", Content: "info", Sensitive: flag}})
		}
		set(sensitive)
		call := reviewedLaunch(t, client)
		set(!sensitive)
		admin := platform.NewMockProjectAdminClient().WithImportError(errSimulatedImport)
		t.Cleanup(installMockAdminFactory(t, admin))
		input := pLP3CompleteInput()
		input.LaunchKey = sentinelLaunchKey
		for _, publish := range []WorkflowInput{input, delegatedPublishInput()} {
			if text := call(publish); !strings.Contains(text, "source-drift") {
				t.Errorf("changing project sensitivity from %t did not stop publish for source drift", sensitive)
			}
			if client.CallCount("MintDelegatedLaunchToken") != 0 || client.CallCount("CreateServiceEnvVar") != 0 || admin.CapturedImportYAML != "" {
				t.Fatal("publish acquired or staged a token or sent the changed import")
			}
		}
	}
}

// witness: internal/tools/launch_existing.go | launchSourceDriftResponse(corpus, existing, launchBundle) → launchSourceDriftResponse(corpus, nil, launchBundle)
func TestLaunchProduction_LSServiceValue_ChecksTheSourceReadForTheGivenProject(t *testing.T) {
	// non-parallel: setExistingProdTokenClientFactory changes package state.
	client := pLP3MockClient()
	set := func(level string) {
		if _, err := ops.EnvSet(t.Context(), client, "source-project-id", "app", false, []string{"LOG_LEVEL=" + level}, nil); err != nil {
			t.Fatal(err)
		}
	}
	set("info")
	call := reviewedLaunch(t, client)
	target := existingTargetMock(expectedExistingProjectID, nil)
	t.Cleanup(setExistingProdTokenClientFactory(func(_, _ string) (platform.Client, error) {
		set("debug")
		return target, nil
	}))
	if text := call(existingCompleteInput()); !strings.Contains(text, "source-drift") {
		t.Errorf("publish missed a service edit during target selection, imported debug = %t", strings.Contains(target.CapturedImportYAML, "debug"))
	}
	if target.CallCount("CreateProjectEnv") != 0 || target.CapturedImportYAML != "" {
		t.Error("publish wrote to the given project after a service edit")
	}
}

// witness: internal/tools/launch_delegation.go | SourceSnapshot:        launch.Baseline(), → SourceSnapshot:        ops.SourceSnapshot{},
func TestLaunchProduction_LSFallback_ManualRetryKeepsTheReview(t *testing.T) {
	// non-parallel: installMockAdminFactory changes package state.
	for _, reviewed := range []bool{true, false} {
		client := pLP3MockClient()
		call := launchCalls(t, client)
		if reviewed {
			client.WithTokenDelegations(usableDelegation()).
				WithError("MintDelegatedLaunchToken", platform.NewPlatformError(platform.ErrDelegationUnavailable, "already used", ""))
			if text := call(pLP3CompleteInput()); !strings.Contains(text, "ready-to-launch") {
				t.Fatalf("no preview: %s", text)
			}
		}
		admin := platform.NewMockProjectAdminClient().WithImportError(errSimulatedImport)
		t.Cleanup(installMockAdminFactory(t, admin))
		if text := call(delegatedPublishInput()); !strings.Contains(text, "delegation-unavailable") {
			t.Fatalf("no manual fallback: %s", text)
		}
		client.WithProjectEnv([]platform.ProjectEnvVar{{Key: "LOG_LEVEL", Content: "debug"}})
		input := pLP3CompleteInput()
		input.LaunchKey = sentinelLaunchKey
		if text := call(input); !strings.Contains(text, "source-drift") || admin.CapturedImportYAML != "" {
			t.Errorf("manual fallback lost the reviewed source (prior preview = %t)", reviewed)
		}
	}
}

// witness: internal/tools/workflow_launch_production.go | if launch.CompareSource(existing.SourceSnapshot) == bundle.SourceUnreviewed { → if existing.Status == topology.LaunchStatusReadyToLaunch {
func TestLaunchProduction_LSAgain_TheFirstPreviewAfterARefusalCounts(t *testing.T) {
	// non-parallel: setExistingProdTokenClientFactory changes package state.
	client := pLP3MockClient()
	call := launchCalls(t, client)
	target := existingTargetMock(expectedExistingProjectID, nil).
		WithError("CreateProjectEnv", platform.NewPlatformError(platform.ErrPermissionDenied, "denied", ""))
	defer setExistingProdTokenClientFactory(func(_, _ string) (platform.Client, error) { return target, nil })()
	if text := call(existingCompleteInput()); !strings.Contains(text, "ended and imported no service") {
		t.Fatalf("the refused launch did not end: %s", text)
	}
	target.WithError("CreateProjectEnv", nil)
	if text := call(pLP3CompleteInput()); !strings.Contains(text, "ready-to-launch") {
		t.Fatalf("no preview: %s", text)
	}
	client.WithProjectEnv([]platform.ProjectEnvVar{{Key: "LOG_LEVEL", Content: "debug"}})
	if text := call(existingCompleteInput()); !strings.Contains(text, "source-drift") || target.CapturedImportYAML != "" {
		t.Error("the retry ignored the preview after a refused launch")
	}
}

// witness: internal/ops/bundle/helpers.go | if b.SourceIncomplete { → if false {
func TestLaunchProduction_LSUnread_AFailedReadIsNoBaseline(t *testing.T) {
	// non-parallel: setExistingProdTokenClientFactory changes package state.
	for _, read := range []string{"GetServiceEnv", "GetService"} {
		client := pLP3MockClient().
			WithServiceEnv("svc-app", []platform.ServiceEnvVar{{ID: "env-1", Key: "LOG_LEVEL", Content: "info"}}).
			WithError(read, platform.NewPlatformError(platform.ErrAPIError, "timeout", ""))
		call := launchCalls(t, client)
		if text := call(pLP3CompleteInput()); !strings.Contains(text, "ready-to-launch") || !strings.Contains(text, "preview again before you publish") {
			t.Fatalf("%s: no preview that says it is incomplete: %s", read, text)
		}
		client.WithError(read, nil)
		if text := call(pLP3CompleteInput()); !strings.Contains(text, "ready-to-launch") {
			t.Fatalf("%s: no second preview: %s", read, text)
		}
		target := existingTargetMock(expectedExistingProjectID, nil)
		restore := setExistingProdTokenClientFactory(func(_, _ string) (platform.Client, error) { return target, nil })
		text := call(existingCompleteInput())
		restore()
		if strings.Contains(text, "source-drift") || target.CapturedImportYAML == "" {
			t.Errorf("%s failed only in the first preview, and publish of an unchanged source answered %s", read, text)
		}
	}
}
