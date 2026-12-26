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

// existingLaunch publishes input into the given project target runs in, from a
// source that runs app and the database db.
func existingLaunch(t *testing.T, stateDir string, target *platform.Mock, input WorkflowInput) string {
	t.Helper()
	t.Cleanup(setExistingProdTokenClientFactory(func(_, _ string) (platform.Client, error) { return target, nil }))
	result, _, err := handleLaunchProduction(t.Context(), "source-project-id", pLP3MockClient().WithServices([]platform.ServiceStack{launchService("app", "nodejs@22"), launchService("db", "postgresql:single@16")}), nil, nil,
		input, stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
	if err != nil {
		t.Fatalf("handleLaunchProduction: %v", err)
	}
	return extractText(result)
}

func launchService(name, typ string) platform.ServiceStack {
	base, _, _ := strings.Cut(typ, "@")
	return platform.ServiceStack{
		ID: "svc-" + name, Name: name, Status: platform.ReadServiceStatus("ACTIVE"),
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeID: base, ServiceStackTypeVersionName: typ},
	}
}

// witness: internal/tools/launch_existing.go | launchBundle.ManagedHostnames → []string{"db"}
func TestLaunchExistingProject_LTExcluded_TheProjectsOwnDatabaseIsNoConflict(t *testing.T) {
	// non-parallel: setExistingProdTokenClientFactory mutates package state.
	stateDir := t.TempDir()
	installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
	target := existingTargetMock(expectedExistingProjectID, []platform.ServiceStack{launchService("db", "postgresql:single@16")})
	input := existingCompleteInput()
	input.ManagedDeps = map[string]string{"db": "exclude"}

	text := existingLaunch(t, stateDir, target, input)

	if strings.Contains(text, "existing-project-conflict-db") {
		t.Errorf("the launch asks about a database it does not carry:\n%s", text)
	}
	if !strings.Contains(target.CapturedImportYAML, "hostname: app") || strings.Contains(target.CapturedImportYAML, "hostname: db") {
		t.Errorf("import = %q, want app alone:\n%s", target.CapturedImportYAML, text)
	}
}

// witness: internal/ops/bundle/helpers.go | gitLines = append(gitLines, r.SourceHostname+":"+r.GitCommitSHA) → gitLines = append(gitLines, r.ProdHostname+":"+r.GitCommitSHA)
func TestLaunchExistingProject_LTRename_AnotherNameIsNoSourceChange(t *testing.T) {
	// non-parallel: setExistingProdTokenClientFactory mutates package state.
	stateDir := t.TempDir()
	installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
	target := existingTargetMock(expectedExistingProjectID, []platform.ServiceStack{launchService("app", "nodejs@22")})

	if text := existingLaunch(t, stateDir, target, pLP3CompleteInput()); !strings.Contains(text, "ready-to-launch") {
		t.Fatalf("no baseline was taken:\n%s", text)
	}
	input := existingCompleteInput()
	input.Promotables = []LaunchPromotableInput{{Hostname: "app", ProdHostname: "shop"}}
	text := existingLaunch(t, stateDir, target, input)

	if strings.Contains(text, "source-drift") || !strings.Contains(target.CapturedImportYAML, "hostname: shop") {
		t.Errorf("import = %q, want shop beside the project's app:\n%s", target.CapturedImportYAML, text)
	}
}
