// Tests for: ops/deploy_local.go — DeployLocal via zcli push.
package ops

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/platform"
)

// mockRunner is a test mock for commandRunner.
type mockRunner struct {
	lookPathErr error
	runResults  []runResult // consumed in order
	runCalls    []runCall
	callIdx     int
	// onRun, when set, is called with every (name, args) before consuming
	// the next scripted result — lets a test observe a value only known at
	// call time (e.g. a generated temp dir path) without pre-scripting it.
	onRun func(name string, args []string)
	// runEnv is what the last Run added to the environment.
	runEnv []string
}

type runResult struct {
	stdout string
	stderr string
	err    error
}

type runCall struct {
	name string
	args []string
}

func (m *mockRunner) LookPath(_ string) (string, error) {
	if m.lookPathErr != nil {
		return "", m.lookPathErr
	}
	return "/usr/local/bin/zcli", nil
}

func (m *mockRunner) Run(_ context.Context, env []string, name string, args ...string) (string, string, error) {
	m.runEnv = env
	m.runCalls = append(m.runCalls, runCall{name: name, args: args})
	if m.onRun != nil {
		m.onRun(name, args)
	}
	if m.callIdx >= len(m.runResults) {
		return "", "", nil
	}
	r := m.runResults[m.callIdx]
	m.callIdx++
	return r.stdout, r.stderr, r.err
}

func localTestAuth() auth.Info {
	return auth.Info{
		Key:     func() string { return "test-token" },
		APIHost: "api.app-prg1.zerops.io",
		Region:  "prg1",
	}
}

// tmpWithZeropsYml creates a temp dir with a minimal zerops.yaml (uses .yml for fallback testing).
func tmpWithZeropsYml(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "zerops.yml"), []byte("zerops:\n  - setup: app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Note: tests that use OverrideRunnerForTest must NOT use t.Parallel()
// because they mutate the global runner variable.

func TestDeployLocal_Success(t *testing.T) {
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{
				ID:   "svc-1",
				Name: "appstage",
				ServiceStackTypeInfo: platform.ServiceTypeInfo{
					ServiceStackTypeVersionName: "nodejs@22",
				},
			},
		})

	mr := &mockRunner{runResults: []runResult{{}}}
	restore := OverrideRunnerForTest(mr)
	defer restore()

	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "zerops.yml"), []byte("zerops:\n  - setup: appstage\n    build:\n      base: nodejs@22\n"), 0o644)

	result, err := DeployLocal(context.Background(), mock, "proj-1", localTestAuth(),
		"appstage", "", dir, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Status != "BUILD_TRIGGERED" {
		t.Errorf("status = %s, want BUILD_TRIGGERED", result.Status)
	}
	if result.Mode != "local" {
		t.Errorf("mode = %s, want local", result.Mode)
	}
	if result.TargetService != "appstage" {
		t.Errorf("targetService = %s, want appstage", result.TargetService)
	}
	if result.TargetServiceID != "svc-1" {
		t.Errorf("targetServiceID = %s, want svc-1", result.TargetServiceID)
	}
	if result.TargetServiceType != "nodejs@22" {
		t.Errorf("targetServiceType = %s, want nodejs@22", result.TargetServiceType)
	}

	// Verify zcli commands.
	if len(mr.runCalls) != 1 {
		t.Fatalf("expected 1 run call, got %d", len(mr.runCalls))
	}
	pushArgs := strings.Join(mr.runCalls[0].args, " ")
	if !strings.Contains(pushArgs, "push") {
		t.Errorf("push args should contain push, got: %s", pushArgs)
	}
	if !strings.Contains(pushArgs, "--service-id") || !strings.Contains(pushArgs, "--project-id") {
		t.Errorf("push args should contain --service-id and --project-id for non-interactive mode, got: %s", pushArgs)
	}
	if !strings.Contains(pushArgs, "--no-git") {
		t.Errorf("push args should contain --no-git by default, got: %s", pushArgs)
	}
}

// witness: internal/ops/deploy_local.go | "ZEROPS_CLI_DATA_FILE_PATH=" + filepath.Join(dir, "cli.data"), → "",
// witness: internal/ops/deploy_local.go | runner.Run(ctx, zcliEnv, "zcli", args...) → runner.Run(ctx, zcliEnv, "zcli", append(args, authInfo.Key())...)
func TestDeployLocal_DLOwnLogin_KeyOnlyInTheEnvironmentWithAnOwnDataFile(t *testing.T) {
	client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "app"}})
	mr := &mockRunner{}
	defer OverrideRunnerForTest(mr)()

	if _, err := DeployLocal(context.Background(), client, "proj-1", localTestAuth(), "app", "", tmpWithZeropsYml(t), ""); err != nil {
		t.Fatalf("DeployLocal: %v", err)
	}

	if len(mr.runCalls) != 1 {
		t.Fatalf("zcli calls = %v, want one push", mr.runCalls)
	}
	if args := strings.Join(mr.runCalls[0].args, " "); !strings.HasPrefix(args, "push --service-id svc-1 ") || strings.Contains(args, "test-token") {
		t.Errorf("zcli args = %q, want a push without the key", args)
	}
	if !slices.Contains(mr.runEnv, "ZEROPS_TOKEN=test-token") {
		t.Errorf("env = %v, want the key in ZEROPS_TOKEN", mr.runEnv)
	}
	dataFile := ""
	for _, v := range mr.runEnv {
		if path, ok := strings.CutPrefix(v, "ZEROPS_CLI_DATA_FILE_PATH="); ok {
			dataFile = path
		}
	}
	if dataFile == "" {
		t.Fatalf("env = %v, want a data file of its own", mr.runEnv)
	}
	if _, err := os.Stat(filepath.Dir(dataFile)); !os.IsNotExist(err) {
		t.Errorf("the data file's folder stays after the push: %v", err)
	}
}

func TestDeployLocal_ZcliNotFound(t *testing.T) {
	mock := platform.NewMock()
	mr := &mockRunner{lookPathErr: fmt.Errorf("not found")}
	restore := OverrideRunnerForTest(mr)
	defer restore()

	_, err := DeployLocal(context.Background(), mock, "proj-1", localTestAuth(),
		"app", "", ".", "")
	if err == nil {
		t.Fatal("expected error for missing zcli")
	}

	var pe *platform.PlatformError
	if !errorAs(err, &pe) {
		t.Fatalf("expected PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrPrerequisiteMissing {
		t.Errorf("code = %s, want %s", pe.Code, platform.ErrPrerequisiteMissing)
	}
}

// TestDeployLocal_AcceptsZeropsYaml pins that the canonical .yaml
// extension is accepted. Pre-fix the inline stat checked only .yml,
// so an agent following the platform docs (which uniformly say
// `zerops.yaml`) hit a confusing "zerops.yaml not found" error
// while the file was sitting right there. flow-eval-local suite
// 20260506-123002 burned five tool calls on this trap.
func TestDeployLocal_AcceptsZeropsYaml(t *testing.T) {
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{
				ID:   "svc-1",
				Name: "appstage",
				ServiceStackTypeInfo: platform.ServiceTypeInfo{
					ServiceStackTypeVersionName: "nodejs@22",
				},
			},
		})

	mr := &mockRunner{runResults: []runResult{{}}}
	restore := OverrideRunnerForTest(mr)
	defer restore()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "zerops.yaml"),
		[]byte("zerops:\n  - setup: appstage\n    build:\n      base: nodejs@22\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := DeployLocal(context.Background(), mock, "proj-1", localTestAuth(),
		"appstage", "", dir, "")
	if err != nil {
		t.Fatalf("zerops.yaml file present must be accepted; got: %v", err)
	}
	if result.Status != "BUILD_TRIGGERED" {
		t.Errorf("status = %s, want BUILD_TRIGGERED", result.Status)
	}
}

// TestDeployLocal_MissingZeropsYml pins the truthful failure shape:
// when neither extension is present the error MUST mention both so the
// agent doesn't spelunk for a file under one name when the tool was
// looking for another.
func TestDeployLocal_MissingZeropsYml(t *testing.T) {
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "app"}})

	mr := &mockRunner{}
	restore := OverrideRunnerForTest(mr)
	defer restore()

	dir := t.TempDir() // empty dir

	_, err := DeployLocal(context.Background(), mock, "proj-1", localTestAuth(),
		"app", "", dir, "")
	if err == nil {
		t.Fatal("expected error for missing zerops.yaml")
	}

	var pe *platform.PlatformError
	if !errorAs(err, &pe) {
		t.Fatalf("expected PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrInvalidParameter {
		t.Errorf("code = %s, want %s", pe.Code, platform.ErrInvalidParameter)
	}
	if !strings.Contains(pe.Message, "zerops.yaml") || !strings.Contains(pe.Message, "zerops.yml") {
		t.Errorf("message must mention BOTH extensions tried (truthful failure); got: %q", pe.Message)
	}
}

func TestDeployLocal_PushFailed(t *testing.T) {
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "app"}})

	mr := &mockRunner{
		runResults: []runResult{
			{stderr: "Error: push failed\nbuild error\n", err: fmt.Errorf("exit status 1")},
		},
	}
	restore := OverrideRunnerForTest(mr)
	defer restore()

	dir := tmpWithZeropsYml(t)

	_, err := DeployLocal(context.Background(), mock, "proj-1", localTestAuth(),
		"app", "", dir, "")
	if err == nil {
		t.Fatal("expected error for push failure")
	}

	var pe *platform.PlatformError
	if !errorAs(err, &pe) {
		t.Fatalf("expected PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrDeployFailed {
		t.Errorf("code = %s, want %s", pe.Code, platform.ErrDeployFailed)
	}
}

// witness: internal/ops/deploy_local.go | if !isSSHBuildTriggered(output) { → if output == "" {
func TestDeployLocal_BWLaptop_ZCLIThatAskedForNoBuildIsToldInItsOwnWords(t *testing.T) {
	mock := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "app"}}).
		WithServiceAppVersions("svc-1", []platform.AppVersionEvent{{ID: "av-colleague", ServiceStackID: "svc-1", Sequence: 9, Status: platform.AppVersionStatusActive.Status(), Build: &platform.BuildInfo{}}})
	defer OverrideRunnerForTest(&mockRunner{runResults: []runResult{{stderr: "Error: upload refused\n", err: fmt.Errorf("exit status 1")}}})()

	result, err := DeployLocal(t.Context(), mock, "proj-1", localTestAuth(), "app", "", tmpWithZeropsYml(t), "")
	var pe *platform.PlatformError
	if !errorAs(err, &pe) || !strings.Contains(pe.Error()+pe.Diagnostic, "upload refused") {
		t.Fatalf("DeployLocal = %+v, %v, want zcli's own error", result, err)
	}
}

func TestDeployLocal_NoTargetService(t *testing.T) {
	mock := platform.NewMock()
	mr := &mockRunner{}
	restore := OverrideRunnerForTest(mr)
	defer restore()

	_, err := DeployLocal(context.Background(), mock, "proj-1", localTestAuth(),
		"", "", ".", "")
	if err == nil {
		t.Fatal("expected error for empty targetService")
	}

	var pe *platform.PlatformError
	if !errorAs(err, &pe) {
		t.Fatalf("expected PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrInvalidParameter {
		t.Errorf("code = %s, want %s", pe.Code, platform.ErrInvalidParameter)
	}
}

func TestDeployLocal_ServiceNotFound(t *testing.T) {
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "other"}})

	mr := &mockRunner{}
	restore := OverrideRunnerForTest(mr)
	defer restore()

	_, err := DeployLocal(context.Background(), mock, "proj-1", localTestAuth(),
		"nonexistent", "", ".", "")
	if err == nil {
		t.Fatal("expected error for nonexistent service")
	}

	var pe *platform.PlatformError
	if !errorAs(err, &pe) {
		t.Fatalf("expected PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrServiceNotFound {
		t.Errorf("code = %s, want %s", pe.Code, platform.ErrServiceNotFound)
	}
}

// TestDeployLocal_Dirty_WarnsNotReproducible pins the GF-5 visibility rule
// (docs/spec-workflows.md §4.9, §12.6): a working-tree (no explicit sha)
// local deploy whose source has uncommitted changes on top of HEAD must
// say so in Warnings — the target now runs code that isn't reproducible
// from git alone. Local deploy is always cross-deploy (DM-1), so this
// applies unconditionally whenever the source is dirty.
func TestDeployLocal_Dirty_WarnsNotReproducible(t *testing.T) {
	if testing.Short() {
		t.Skip("shells out to the real git binary")
	}
	dir, sha := initGitRepoWithZerops(t)
	if err := os.WriteFile(filepath.Join(dir, "zerops.yaml"), []byte("zerops:\n  - setup: app\n  - setup: app2\n"), 0o644); err != nil {
		t.Fatalf("dirty the tree: %v", err)
	}

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "appstage", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		})
	mr := &mockRunner{runResults: []runResult{{}}}
	restore := OverrideRunnerForTest(mr)
	defer restore()

	result, err := DeployLocal(context.Background(), mock, "proj-1", localTestAuth(),
		"appstage", "", dir, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.Dirty {
		t.Fatalf("result.Dirty = false, want true")
	}
	want := fmt.Sprintf(
		"appstage received HEAD %s plus uncommitted changes — not reproducible from git. Commit and redeploy, or pass sha=%q to ship an exact commit.",
		sha[:7], sha,
	)
	found := false
	for _, w := range result.Warnings {
		if w == want {
			found = true
		}
	}
	if !found {
		t.Errorf("Warnings = %#v, want to contain %q", result.Warnings, want)
	}
}

// TestDeployLocal_Clean_NoReproducibilityWarning pins the negative case: a
// clean working-tree deploy never carries the reproducibility warning.
func TestDeployLocal_Clean_NoReproducibilityWarning(t *testing.T) {
	if testing.Short() {
		t.Skip("shells out to the real git binary")
	}
	dir, _ := initGitRepoWithZerops(t)

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "appstage", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		})
	mr := &mockRunner{runResults: []runResult{{}}}
	restore := OverrideRunnerForTest(mr)
	defer restore()

	result, err := DeployLocal(context.Background(), mock, "proj-1", localTestAuth(),
		"appstage", "", dir, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Dirty {
		t.Fatalf("result.Dirty = true, want false (clean tree)")
	}
	for _, w := range result.Warnings {
		if strings.Contains(w, "not reproducible from git") {
			t.Errorf("a clean deploy must not carry the reproducibility warning, got: %q", w)
		}
	}
}
