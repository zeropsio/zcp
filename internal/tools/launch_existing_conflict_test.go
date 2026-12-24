package tools

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// TestDetectExistingProjectConflicts_NoOverlap pins the no-conflict
// happy path: target services have hostnames disjoint from what the
// launch bundle would create → empty result.
func TestDetectExistingProjectConflicts_NoOverlap(t *testing.T) {
	t.Parallel()
	conflicts := detectExistingProjectConflicts(
		[]string{"app", "worker"},
		[]string{"db", "redis"},
		[]platform.ServiceStack{
			{Name: "different", Status: platform.ReadServiceStatus("ACTIVE")},
		},
	)
	if len(conflicts) != 0 {
		t.Errorf("expected no conflicts, got %+v", conflicts)
	}
}

// TestDetectExistingProjectConflicts_PromotedHostnameMatch fires
// when a promoted runtime collides with an existing target service.
func TestDetectExistingProjectConflicts_PromotedHostnameMatch(t *testing.T) {
	t.Parallel()
	conflicts := detectExistingProjectConflicts(
		[]string{"app", "worker"},
		[]string{"db"},
		[]platform.ServiceStack{
			{
				Name:   "app",
				Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{
					ServiceStackTypeVersionName: "nodejs@22",
				},
			},
		},
	)
	if len(conflicts) != 1 {
		t.Fatalf("expected 1 conflict, got %+v", conflicts)
	}
	if conflicts[0].Hostname != "app" {
		t.Errorf("hostname: got %q want app", conflicts[0].Hostname)
	}
	if conflicts[0].ExistingType != "nodejs@22" {
		t.Errorf("existingType: got %q want nodejs@22", conflicts[0].ExistingType)
	}
}

// TestDetectExistingProjectConflicts_TagsKind pins that the conflict's
// Kind is derived from the desired (bundle) source: a promoted runtime is
// runtime-kind, a managed dep is managed-kind.
func TestDetectExistingProjectConflicts_TagsKind(t *testing.T) {
	t.Parallel()
	conflicts := detectExistingProjectConflicts(
		[]string{"app"},
		[]string{"db"},
		[]platform.ServiceStack{
			{Name: "app", Status: platform.ReadServiceStatus("ACTIVE")},
			{Name: "db", Status: platform.ReadServiceStatus("ACTIVE")},
		},
	)
	kind := map[string]conflictKind{}
	for _, c := range conflicts {
		kind[c.Hostname] = c.Kind
	}
	if kind["app"] != conflictKindRuntime {
		t.Errorf("app kind = %q want runtime", kind["app"])
	}
	if kind["db"] != conflictKindManaged {
		t.Errorf("db kind = %q want managed", kind["db"])
	}
}

// TestDropSkippedFromBundle_LTSkip_TheRestIsLaunched: the skipped entries leave the
// bundle and the others stay. A launched runtime that reads a skipped service
// reads one production runs, so its hostname reaches the composer's closure
// check (docs/spec-workflows.md §10.3 P-LP-19).
// witness: internal/tools/launch_existing_conflict.go | if !slices.Contains(inputs.TargetHostnames, c.Hostname) { → if false {
func TestDropSkippedFromBundle_LTSkip_TheRestIsLaunched(t *testing.T) {
	t.Parallel()
	inputs := ops.LaunchBundleInputs{
		Runtimes: []ops.LaunchRuntimeInput{
			{ProdHostname: "app", ServiceType: "nodejs@22"},
			{ProdHostname: "worker", ServiceType: "nodejs@22"},
		},
		ManagedServices: []ops.ManagedServiceEntry{
			{Hostname: "db", Type: "postgresql@16"},
			{Hostname: "redis", Type: "valkey@7.2"},
		},
	}
	got := dropSkippedFromBundle(inputs, []existingProjectConflict{
		{Hostname: "app", Kind: conflictKindRuntime},
		{Hostname: "db", Kind: conflictKindManaged},
	})
	if len(got.Runtimes) != 1 || got.Runtimes[0].ProdHostname != "worker" {
		t.Errorf("runtimes: got %+v want [worker]", got.Runtimes)
	}
	if len(got.ManagedServices) != 1 || got.ManagedServices[0].Hostname != "redis" {
		t.Errorf("managed: got %+v want [redis]", got.ManagedServices)
	}
	if !slices.Equal(got.TargetHostnames, []string{"app", "db"}) {
		t.Errorf("TargetHostnames = %v, want the skipped [app db]", got.TargetHostnames)
	}
}

// TestLaunchExistingProject_LTReplace_NeverReplacesAService: a call that
// asks to replace a service of the given project, the acknowledgement of the
// earlier contract included, writes nothing there and says what the person can
// do (LT-REPLACE).
// witness: internal/tools/launch_existing_conflict.go | if strings.EqualFold(strings.TrimSpace(mergeStrategy[c.Hostname]), mergeStrategySkip) { → if strings.EqualFold(mergeStrategy[c.Hostname], mergeStrategySkip) || mergeStrategy[c.Hostname] != "" {
func TestLaunchExistingProject_LTReplace_NeverReplacesAService(t *testing.T) {
	// non-parallel: setExistingProdTokenClientFactory mutates package state.
	stateDir := t.TempDir()
	installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
	app := platform.ServiceStack{
		ID: "svc-app", Name: "app", Status: platform.ReadServiceStatus("ACTIVE"),
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeID: "nodejs", ServiceStackTypeVersionName: "nodejs@22"},
	}
	target := existingTargetMock(expectedExistingProjectID, []platform.ServiceStack{app})
	defer setExistingProdTokenClientFactory(func(_, _ string) (platform.Client, error) { return target, nil })()
	input := existingCompleteInput()
	input.MergeStrategy = map[string]string{"app": "replace"}
	input.ConfirmDestructive = &DestructiveAck{Operation: "launch-production-replace", AcknowledgedTargets: []string{"app"}}

	result, _, err := handleLaunchProduction(context.Background(), "source-project-id", pLP3MockClient().WithServices([]platform.ServiceStack{app}), nil, nil,
		input, stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
	if err != nil {
		t.Fatalf("handleLaunchProduction: %v", err)
	}
	if target.CapturedImportYAML != "" || target.CallCount("DeleteService") != 0 {
		t.Errorf("the launch wrote over the given project's service:\n%s", target.CapturedImportYAML)
	}
	text := extractText(result)
	for _, want := range []string{"existing-project-conflict-app", "never replaces or deletes it", "themselves in the Zerops app", "prodHostname"} {
		if !strings.Contains(text, want) {
			t.Errorf("the refusal lacks %q:\n%s", want, text)
		}
	}
}
