// Tests for: import.go diagnose-before-destruct gate (plan v4 §3.2).
// Pinned by these tests:
//   - override=true on a service with failed appVersion history → first call
//     refused with ErrDiagnosisRequired + structured WouldDestroy
//   - an override of a service that ever ran → the person's consent by name
//   - matching confirmDestructive on second call → proceeds to ImportServices
//   - partial / mismatched confirmDestructive → still refused
//   - non-override import never gates regardless of failed history
package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

func TestImport_OverrideOnFailedRequiresAck(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-1", ServiceStackID: "s1", Status: platform.BuildStatusBuildFailed.Status(), Created: "2026-05-05T10:00:00Z"},
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})

	yaml := "services:\n  - hostname: api\n    type: nodejs@22\n"
	result := callTool(t, srv, "zerops_import", map[string]any{
		"content":  yaml,
		"override": true,
	})
	if !result.IsError {
		t.Fatalf("expected IsError on override of failed service without ack")
	}

	var wire ErrorWire
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &wire); err != nil {
		t.Fatalf("parse error wire: %v", err)
	}
	if wire.Code != platform.ErrDiagnosisRequired {
		t.Errorf("Code = %q, want %q", wire.Code, platform.ErrDiagnosisRequired)
	}
	if wire.WouldDestroy == nil {
		t.Fatalf("WouldDestroy missing on first-call refusal")
	}
	if wire.WouldDestroy.Operation != "import-override" {
		t.Errorf("Operation = %q", wire.WouldDestroy.Operation)
	}
	if len(wire.WouldDestroy.Targets) != 1 || wire.WouldDestroy.Targets[0] != "api" {
		t.Errorf("Targets = %v", wire.WouldDestroy.Targets)
	}
	// R6-P3: the gate carries its OWN per-target verdict — class + the
	// startWithoutCode-needed flag (READY_TO_DEPLOY lacks an ACTIVE version).
	if len(wire.WouldDestroy.Diagnoses) != 1 {
		t.Fatalf("Diagnoses = %v, want 1", wire.WouldDestroy.Diagnoses)
	}
	d := wire.WouldDestroy.Diagnoses[0]
	if d.Hostname != "api" || d.FailureClass != "build" || !d.NeedsStartWithoutCode {
		t.Errorf("Diagnosis = %+v, want api/build/needsStartWithoutCode", d)
	}

	// R2 (docs/spec-workflows.md §8 "Recovery classification"): a
	// failed-build target carries NO ready-made re-import retry — only a
	// fresh-misconfigured target does. The gate's corrective is read-first
	// (Next=zerops_events) then a plain zerops_deploy (Then), never a
	// re-import.
	if wire.WouldDestroy.Retry != nil {
		t.Errorf("Retry = %+v, want nil — no re-import retry on a failed-build target", wire.WouldDestroy.Retry)
	}
	if wire.WouldDestroy.Next == nil || wire.WouldDestroy.Next.Tool != "zerops_events" {
		t.Fatalf("Next = %+v, want zerops_events", wire.WouldDestroy.Next)
	}
	if !strings.Contains(wire.WouldDestroy.Then, "zerops_deploy") {
		t.Errorf("Then = %q, want it to name zerops_deploy as the non-gated corrective", wire.WouldDestroy.Then)
	}
}

// TestImport_OverrideOnPriorAttemptWithoutFailedPhaseRequiresAck pins the Wave-1
// gate-bypass fix: a READY_TO_DEPLOY service whose appVersion is in a
// non-failure-phase state (WAITING_TO_BUILD — the recover-failed 0s-build case,
// where the build process FAILED but the appVersion status has no
// failed phase) still has prior deploy/build history + code
// worth preserving. Override on it MUST require confirmDestructive even though
// LatestFailedAppVersionContext returns nil. Before the fix the gate keyed only
// on a classified failure, so a 0s-build-fail silently bypassed the gate and
// the override wiped the buildFromGit source under diagnosis.
func TestImport_OverrideOnPriorAttemptWithoutFailedPhaseRequiresAck(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")},
		}).
		WithServiceEnv("s1", []platform.ServiceEnvVar{
			{ID: "e1", Key: "DATABASE_URL", Content: "postgresql://..."},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			// WAITING_TO_BUILD: a real prior attempt (Source=GIT_PUSH, so not a
			// startWithoutCode stamp) but NOT a recognized failure phase.
			{ID: "av-q", ServiceStackID: "s1", Status: platform.BuildStatusWaitingToBuild.Status(), Source: "GIT_PUSH", Created: "2026-05-18T14:00:00Z"},
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})

	yaml := "services:\n  - hostname: api\n    type: nodejs@22\n"
	result := callTool(t, srv, "zerops_import", map[string]any{
		"content":  yaml,
		"override": true,
	})
	if !result.IsError {
		t.Fatalf("expected gate to require ack on override of a service with prior deploy history (no classified failure)")
	}
	var wire ErrorWire
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &wire); err != nil {
		t.Fatalf("parse error wire: %v", err)
	}
	if wire.Code != platform.ErrDiagnosisRequired {
		t.Errorf("Code = %q, want %q", wire.Code, platform.ErrDiagnosisRequired)
	}
	if wire.WouldDestroy == nil || len(wire.WouldDestroy.Targets) != 1 || wire.WouldDestroy.Targets[0] != "api" {
		t.Errorf("WouldDestroy targets = %+v, want [api]", wire.WouldDestroy)
	}
}

// TestImport_RecoveryHint_NoFacilityArg pins that the recovery hint on
// a diagnose-before-destruct refusal does not carry a "facility" arg.
// LogsInput has no Facility field; the MCP layer rejects unknown args
// and the agent's recovery call would fail before the gate could even
// help. Pre-fix the hint included `"facility": "application"`.
func TestImport_RecoveryHint_NoFacilityArg(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-1", ServiceStackID: "s1", Status: platform.BuildStatusBuildFailed.Status(), Created: "2026-05-05T10:00:00Z"},
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})

	yaml := "services:\n  - hostname: api\n    type: nodejs@22\n"
	result := callTool(t, srv, "zerops_import", map[string]any{
		"content":  yaml,
		"override": true,
	})
	if !result.IsError {
		t.Fatalf("expected IsError")
	}
	var wire ErrorWire
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &wire); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if wire.Recovery == nil {
		t.Fatalf("Recovery missing")
	}
	if _, has := wire.Recovery.Args["facility"]; has {
		t.Errorf("Recovery.Args includes forbidden 'facility' key (LogsInput has no Facility field): %v", wire.Recovery.Args)
	}
}

// TestGateOverrideOnFailedHistory_SuggestionIncludesRetryShape pins that
// the first-call rejection's suggestion text includes a copy-pasteable
// JSON snippet of the next zerops_import call (operation +
// acknowledgedTargets matching wouldDestroy). Pre-fix the agent had to
// hand-construct the ack payload from the wouldDestroy shape.
//
// R2 (docs/spec-workflows.md §8 "Recovery classification") restricts the
// ready-made re-import retry to fresh-misconfigured targets — a
// never-deployed READY_TO_DEPLOY service, no appVersion history — so this
// fixture carries none. A failed-build target's suggestion text is pinned
// separately by TestImport_OverrideOnFailedBuild_NoRetrySuggestion_NextIsDeploy.
func TestGateOverrideOnFailedHistory_SuggestionIncludesRetryShape(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")},
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})

	yaml := "services:\n  - hostname: api\n    type: nodejs@22\n"
	result := callTool(t, srv, "zerops_import", map[string]any{
		"content":  yaml,
		"override": true,
	})
	if !result.IsError {
		t.Fatalf("expected IsError")
	}
	var wire ErrorWire
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &wire); err != nil {
		t.Fatalf("parse: %v", err)
	}
	wants := []string{
		"zerops_import",
		`"operation":"import-override"`,
		`"acknowledgedTargets":["api"]`,
	}
	for _, want := range wants {
		if !strings.Contains(wire.Suggestion, want) {
			t.Errorf("Suggestion missing %q; full suggestion:\n%s", want, wire.Suggestion)
		}
	}
}

// TestImport_OverrideOnFailedBuild_NoRetrySuggestion_NextIsDeploy pins R2
// (docs/spec-workflows.md §8 "Recovery classification"): the ready-made
// zerops_import override=true retry is emitted ONLY for fresh-misconfigured
// targets. A failed-build target's wouldDestroy payload carries no retryCall
// at all — Next points at zerops_events and Then names zerops_deploy as the
// non-gated corrective (the prior appVersion keeps serving).
func TestImport_OverrideOnFailedBuild_NoRetrySuggestion_NextIsDeploy(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-1", ServiceStackID: "s1", Status: platform.BuildStatusBuildFailed.Status(), Created: "2026-05-05T10:00:00Z"},
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})

	yaml := "services:\n  - hostname: api\n    type: nodejs@22\n"
	result := callTool(t, srv, "zerops_import", map[string]any{
		"content":  yaml,
		"override": true,
	})
	if !result.IsError {
		t.Fatalf("expected IsError on override of a failed-build service without ack")
	}
	var wire ErrorWire
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &wire); err != nil {
		t.Fatalf("parse error wire: %v", err)
	}
	if wire.Code != platform.ErrDiagnosisRequired {
		t.Errorf("Code = %q, want %q", wire.Code, platform.ErrDiagnosisRequired)
	}
	if wire.WouldDestroy == nil {
		t.Fatalf("WouldDestroy missing")
	}
	if wire.WouldDestroy.Retry != nil {
		t.Errorf("Retry = %+v, want nil — no ready-made re-import retry on a failed-build target", wire.WouldDestroy.Retry)
	}
	if wire.WouldDestroy.Next == nil || wire.WouldDestroy.Next.Tool != "zerops_events" {
		t.Fatalf("Next = %+v, want zerops_events", wire.WouldDestroy.Next)
	}
	if !strings.Contains(wire.WouldDestroy.Then, "zerops_deploy") {
		t.Errorf("Then = %q, want it to name zerops_deploy as the non-gated corrective", wire.WouldDestroy.Then)
	}
}

// TestImport_OverrideOnFreshMisconfigured_CarriesRetry pins R2: a
// never-deployed READY_TO_DEPLOY target (no appVersion history at all) is
// the ONLY shape whose gate carries the ready-made override retry, with a
// startWithoutCode:true patch hint.
func TestImport_OverrideOnFreshMisconfigured_CarriesRetry(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")},
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})

	yaml := "services:\n  - hostname: api\n    type: nodejs@22\n"
	result := callTool(t, srv, "zerops_import", map[string]any{
		"content":  yaml,
		"override": true,
	})
	if !result.IsError {
		t.Fatalf("expected IsError — fresh-misconfigured is gated too (R1: Shape != healthy)")
	}
	var wire ErrorWire
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &wire); err != nil {
		t.Fatalf("parse error wire: %v", err)
	}
	if wire.Code != platform.ErrDiagnosisRequired {
		t.Errorf("Code = %q, want %q", wire.Code, platform.ErrDiagnosisRequired)
	}
	if wire.WouldDestroy == nil {
		t.Fatalf("WouldDestroy missing")
	}
	rc := wire.WouldDestroy.Retry
	if rc == nil || rc.Tool != "zerops_import" || rc.Args["override"] != true {
		t.Fatalf("Retry = %+v, want zerops_import override=true", rc)
	}
	hintFound := false
	for _, h := range rc.PatchHints {
		if strings.Contains(h, "startWithoutCode") && strings.Contains(h, "api") {
			hintFound = true
		}
	}
	if !hintFound {
		t.Errorf("retryCall.patchHints missing startWithoutCode hint for api: %v", rc.PatchHints)
	}
}

// TestImport_OverrideOnFailedInit_NoContainer_ThenNamesAppVersionRedeploy
// pins R2's artifact-redeploy amendment (docs/spec-workflows.md §8 R2,
// live-verified 2026-09-14): a never-activated buildFromGit service —
// failed-init (DEPLOY_FAILED), no container — carries NO ready-made
// re-import retry (the built artifact would be destroyed for nothing); Then
// names the in-place `zerops_deploy appVersion=latest` corrective instead.
func TestImport_OverrideOnFailedInit_NoContainer_ThenNamesAppVersionRedeploy(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-2", ServiceStackID: "s1", Status: platform.BuildStatusDeployFailed.Status(), Source: "GIT", Created: "2026-09-14T10:00:00Z"},
		}).
		WithServiceAppVersions("s1", []platform.AppVersionEvent{
			{ID: "av-2", ServiceStackID: "s1", Status: platform.BuildStatusDeployFailed.Status(), Source: "GIT", Sequence: 2},
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})

	yaml := "services:\n  - hostname: api\n    type: nodejs@22\n"
	result := callTool(t, srv, "zerops_import", map[string]any{
		"content":  yaml,
		"override": true,
	})
	if !result.IsError {
		t.Fatalf("expected IsError on override of a never-activated failed-init service without ack")
	}
	var wire ErrorWire
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &wire); err != nil {
		t.Fatalf("parse error wire: %v", err)
	}
	if wire.WouldDestroy == nil {
		t.Fatalf("WouldDestroy missing")
	}
	if wire.WouldDestroy.Retry != nil {
		t.Errorf("Retry = %+v, want nil — the built artifact must not be discarded via re-import", wire.WouldDestroy.Retry)
	}
	if !strings.Contains(wire.WouldDestroy.Then, "appVersion=latest") {
		t.Errorf("Then = %q, want it to name the appVersion=latest in-place redeploy", wire.WouldDestroy.Then)
	}
}

// TestImport_OverrideOnFailedBuild_GitNoContainer_CarriesRetry pins R2's
// amendment: a never-activated buildFromGit service whose BUILD failed (no
// artifact ever produced, no container) has nothing deployed to lose — the
// gate now carries the ready-made override retry for this shape too (not
// just fresh-misconfigured), alongside Then naming the fix-then-re-import
// sequence.
func TestImport_OverrideOnFailedBuild_GitNoContainer_CarriesRetry(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-1", ServiceStackID: "s1", Status: platform.BuildStatusBuildFailed.Status(), Source: "GIT", Created: "2026-09-14T10:00:00Z"},
		}).
		WithServiceAppVersions("s1", []platform.AppVersionEvent{
			{ID: "av-1", ServiceStackID: "s1", Status: platform.BuildStatusBuildFailed.Status(), Source: "GIT", Sequence: 1},
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})

	yaml := "services:\n  - hostname: api\n    type: nodejs@22\n"
	result := callTool(t, srv, "zerops_import", map[string]any{
		"content":  yaml,
		"override": true,
	})
	if !result.IsError {
		t.Fatalf("expected IsError on override of a never-activated failed-build service without ack")
	}
	var wire ErrorWire
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &wire); err != nil {
		t.Fatalf("parse error wire: %v", err)
	}
	if wire.WouldDestroy == nil {
		t.Fatalf("WouldDestroy missing")
	}
	rc := wire.WouldDestroy.Retry
	if rc == nil || rc.Tool != "zerops_import" || rc.Args["override"] != true {
		t.Fatalf("Retry = %+v, want zerops_import override=true — no version was ever activated, nothing is lost", rc)
	}
	if !strings.Contains(wire.WouldDestroy.Then, "override=true") {
		t.Errorf("Then = %q, want it to name the fix-then-re-import sequence", wire.WouldDestroy.Then)
	}
}

// overrideFixture registers zerops_import over a project with a running app, a
// running database and a service that never started.
func overrideFixture(t *testing.T) (*mcp.Server, *platform.Mock) {
	t.Helper()
	mock := overrideMock()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})
	return srv, mock
}

func overrideMock() *platform.Mock {
	service := func(id, name, typ, status string) platform.ServiceStack {
		return platform.ServiceStack{ID: id, Name: name, Status: platform.ReadServiceStatus(status),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: typ}}
	}
	return platform.NewMock().
		WithServices([]platform.ServiceStack{
			service("s1", "api", "nodejs@22", "ACTIVE"),
			service("s2", "db", "postgresql:single@16", "ACTIVE"),
			service("s3", "idle", "nodejs@22", "READY_TO_DEPLOY"),
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{{ID: "av-1", ServiceStackID: "s1", Status: platform.AppVersionStatusActive.Status(), Created: "2026-05-05T10:00:00Z"}}).
		WithImportResult(&platform.ImportResult{ProjectID: "proj-1", ServiceStacks: []platform.ImportedServiceStack{
			{ID: "s1", Name: "api", Processes: []platform.Process{{ID: "p-1", ActionName: "serviceStackImport", Status: "RUNNING"}}},
		}}).
		WithProcess(&platform.Process{ID: "p-1", Status: platform.ProcessStatusFinished})
}

const (
	ovrAPI  = "  - hostname: api\n    type: nodejs@22\n"
	ovrDB   = "  - hostname: db\n    type: postgresql@16\n    mode: NON_HA\n"
	ovrIdle = "  - hostname: idle\n    type: nodejs@22\n    startWithoutCode: true\n"
)

// witness: internal/ops/import_targets.go | delete(entry, "override") → entry["override"] = true
func TestImportOverride_IMOverrideCreate_AnOverrideCannotAcquireANewTarget(t *testing.T) {
	t.Parallel()
	api := builtService("api")
	api.ID = "s1"
	active := []platform.ServiceStack{api}
	for _, tc := range []struct {
		name   string
		stages [][]platform.ServiceStack
		all    bool
	}{
		{"entry, created during import", [][]platform.ServiceStack{{}, active}, false},
		{"call, created during import", [][]platform.ServiceStack{{}, active}, true},
		{"entry, gone after consent check", [][]platform.ServiceStack{active, {}}, false},
		{"call, gone after consent check", [][]platform.ServiceStack{active, {}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := &importingClient{Mock: platform.NewMock().WithImportResult(&platform.ImportResult{}), stages: tc.stages}
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterImport(srv, client, "proj-1", testEngine(t), "", nil, runtime.Info{})
			content := "services:\n" + ovrAPI + "    verticalAutoscaling: {minRam: 0.5}\n"
			if !tc.all {
				content += "    override: true\n"
			}
			result := callTool(t, srv, "zerops_import", map[string]any{"content": content, "override": tc.all})
			if len(tc.stages[0]) > 0 {
				if !result.IsError || !strings.Contains(getTextContent(t, result), platform.ErrConsentRequired) || client.CapturedImportYAML != "" {
					t.Fatalf("want consent before replacing api, got %s", getTextContent(t, result))
				}
				return
			}
			sent := client.CapturedImportYAML
			if result.IsError || !strings.Contains(sent, "hostname: api") || strings.Contains(sent, "override: true") {
				t.Fatalf("want creation only, sent %q", sent)
			}
			if strings.Contains(getTextContent(t, result), "The import replaced") {
				t.Error("the import reported a replacement for a new service")
			}
		})
	}
}

// witness: internal/ops/import.go | plan, err := readImport(client, projectID, content, filePath) → plan, err := PrepareImport(ctx, client, projectID, content, false)
func TestImportOverride_IMTierCreate_ATierCannotReplaceAnotherRunsService(t *testing.T) {
	t.Parallel()
	t.Run("stand-up", func(t *testing.T) {
		t.Parallel()
		pool, stage := builtService("apipool"), builtService("apistage")
		client := &importingClient{Mock: platform.NewMock().WithImportResult(&platform.ImportResult{}),
			stages: [][]platform.ServiceStack{{pool}, {pool, stage}}}
		d := standupDeps{batch: batchDeployer{client: client, projectID: "proj-1", stateDir: t.TempDir()}}
		src := standupSource{tier: bootTier, tierYAML: "services:\n  - hostname: apistage\n    type: nodejs@22\n    override: true\n"}
		src.tier.Pairs = src.tier.Pairs[:1]
		src.gate = &tierGate{client: client, project: d.batch.projectID, stateDir: d.batch.stateDir, yaml: src.tierYAML, live: bootLive(pool), allowed: map[string]string{"apistage": "ask"}}
		if err := src.importAbsentParts(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		if sent := client.CapturedImportYAML; !strings.Contains(sent, "hostname: apistage") || strings.Contains(sent, "override: true") {
			t.Errorf("want creation of apistage, sent %q", sent)
		}
	})
	t.Run("new utility", func(t *testing.T) {
		t.Parallel()
		client := platform.NewMock().WithImportResult(&platform.ImportResult{}).WithServices([]platform.ServiceStack{builtService("mailpit")})
		const tier = "services:\n  - hostname: mailpit\n    type: alpine@3.21\n    buildFromGit: https://github.com/example/mailpit\n    override: true\n"
		if _, err := importTierServices(t.Context(), client, "proj-1", "", tier, []string{"mailpit"}); err != nil {
			t.Fatal(err)
		}
		if sent := client.CapturedImportYAML; !strings.Contains(sent, "hostname: mailpit") || strings.Contains(sent, "override: true") {
			t.Errorf("want creation of mailpit, sent %q", sent)
		}
	})
}

// A running service is replaced only once the person agreed to it by name,
// whether the call or the document's own entry asks for the override.
// witness: internal/tools/import.go | !svc.Status.Is(platform.ServiceStatusNew) && !slices.Contains(input.Consent, svc.Name) → !svc.Status.Is(platform.ServiceStatusNew) && len(input.Consent) == 0
func TestImportOverride_IMOverrideConsent_ARunningServiceNeedsThePersonsYes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args map[string]any
		want string // the refusal's code, "" for an import that went
	}{
		{"by the call", map[string]any{"content": "services:\n" + ovrAPI, "override": true}, platform.ErrConsentRequired},
		{"by the entry", map[string]any{"content": "services:\n" + ovrAPI + "    override: true\n"}, platform.ErrConsentRequired},
		{"consent to another", map[string]any{"content": "services:\n" + ovrAPI, "override": true, "consent": []string{"db"}}, platform.ErrConsentRequired},
		{"consent by name", map[string]any{"content": "services:\n" + ovrAPI, "override": true, "consent": []string{"api"}}, ""},
		{"consent to the entry", map[string]any{"content": "services:\n" + ovrAPI + "    override: true\n", "consent": []string{"api"}}, ""},
		{"a service that never started", map[string]any{"content": "services:\n" + ovrIdle, "override": true}, platform.ErrDiagnosisRequired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv, mock := overrideFixture(t)
			result := callTool(t, srv, "zerops_import", tt.args)
			text := getTextContent(t, result)
			if tt.want == "" {
				if result.IsError || !strings.Contains(mock.CapturedImportYAML, "override: true") {
					t.Fatalf("want to replace api, sent %q, got %s", mock.CapturedImportYAML, text)
				}
				return
			}
			var wire ErrorWire
			if err := json.Unmarshal([]byte(text), &wire); err != nil {
				t.Fatalf("parse %q: %v", text, err)
			}
			if wire.Code != tt.want {
				t.Fatalf("code = %q, want %q: %s", wire.Code, tt.want, text)
			}
			if mock.CapturedImportYAML != "" {
				t.Errorf("a refused import was sent: %s", mock.CapturedImportYAML)
			}
			if tt.want == platform.ErrConsentRequired {
				for _, want := range []string{"api (nodejs@22, ACTIVE)", "every file on its containers", `\"api\"`} {
					if !strings.Contains(text, want) {
						t.Errorf("the refusal lacks %q: %s", want, text)
					}
				}
			}
		})
	}
}

// A database is never replaced: its entry leaves the import, which says so,
// and an import of nothing else is refused. No consent changes that.
// witness: internal/ops/import_targets.go | if holdsData(s) { → if false {
func TestImportOverride_IMOverrideData_AServiceWithDataIsNeverReplaced(t *testing.T) {
	t.Parallel()
	srv, mock := overrideFixture(t)
	result := callTool(t, srv, "zerops_import", map[string]any{
		"content": "services:\n" + ovrAPI + ovrDB, "override": true, "consent": []string{"api", "db"},
	})
	text := getTextContent(t, result)
	if result.IsError {
		t.Fatalf("import: %s", text)
	}
	if strings.Contains(mock.CapturedImportYAML, "postgresql") || !strings.Contains(mock.CapturedImportYAML, "api") {
		t.Errorf("the import sent the database or lacks the app:\n%s", mock.CapturedImportYAML)
	}
	if !strings.Contains(text, "left db as it is") {
		t.Errorf("the answer does not say the database stayed: %s", text)
	}

	srv, mock = overrideFixture(t)
	result = callTool(t, srv, "zerops_import", map[string]any{
		"content": "services:\n" + ovrDB, "override": true, "consent": []string{"db"},
	})
	if text := getTextContent(t, result); !result.IsError || !strings.Contains(text, "db holds data") {
		t.Errorf("an import of the database alone = %s, want a refusal", text)
	}
	if mock.CapturedImportYAML != "" {
		t.Errorf("a refused import was sent: %s", mock.CapturedImportYAML)
	}
}

// A service whose version ran is the person's to give up whatever its status
// reads now, and one whose versions never got that far is not. The agent
// reads the failure first, so the person is asked by one that knows it.
// witness: internal/tools/import.go | if ran && !slices.Contains(input.Consent, svc.Name) { → if false && ran {
func TestImportOverride_IMOverrideRan_AFailedServiceThatRanNeedsThePersonsYes(t *testing.T) {
	t.Parallel()
	active := &platform.ActiveAppVersionDigest{ID: "av-1", Source: "CLI", Built: true}
	tests := []struct {
		name    string
		status  string
		active  *platform.ActiveAppVersionDigest
		version string
		asks    bool
	}{
		{"failed with an active version", "ACTION_FAILED", active, "ACTIVE", true},
		{"failed with a version that was active", "READY_TO_DEPLOY", nil, "BACKUP", true},
		{"failed before any version ran", "READY_TO_DEPLOY", nil, "BUILD_FAILED", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock := platform.NewMock().
				WithServices([]platform.ServiceStack{{ID: "s1", Name: "api", Status: platform.ReadServiceStatus(tt.status), ActiveAppVersion: tt.active}}).
				WithAppVersionEvents([]platform.AppVersionEvent{{ID: "av-1", ServiceStackID: "s1", Status: platform.ReadVersionStatus(tt.version), Created: "2026-05-05T10:00:00Z"}}).
				WithImportResult(&platform.ImportResult{ProjectID: "proj-1"})
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})
			args := map[string]any{"content": "services:\n" + ovrAPI, "override": true}
			call := func() (string, bool) {
				result := callTool(t, srv, "zerops_import", args)
				var wire ErrorWire
				if result.IsError {
					if err := json.Unmarshal([]byte(getTextContent(t, result)), &wire); err != nil {
						t.Fatal(err)
					}
				}
				return wire.Code, mock.CapturedImportYAML != ""
			}
			if code, sent := call(); code != platform.ErrDiagnosisRequired || sent {
				t.Fatalf("first call: code %q, sent %v, want the diagnosis", code, sent)
			}
			args["confirmDestructive"] = map[string]any{"operation": "import-override", "acknowledgedTargets": []string{"api"}}
			if tt.asks {
				if code, sent := call(); code != platform.ErrConsentRequired || sent {
					t.Fatalf("diagnosed: code %q, sent %v, want the person's consent", code, sent)
				}
				args["consent"] = []string{"api"}
			}
			if code, sent := call(); code != "" || !sent {
				t.Errorf("last call: code %q, sent %v, want the import sent", code, sent)
			}
		})
	}
}

// witness: internal/tools/import.go | args["filePath"] = filePath → args["filePath"] = input.FilePath
func TestImportOverride_IMOverrideFile_TheRetryNamesTheCallersFile(t *testing.T) {
	t.Parallel()
	srv, _ := overrideFixture(t)
	path := filepath.Join(t.TempDir(), "import.yaml")
	if err := os.WriteFile(path, []byte("services:\n"+ovrIdle), 0o600); err != nil {
		t.Fatal(err)
	}
	var wire ErrorWire
	text := getTextContent(t, callTool(t, srv, "zerops_import", map[string]any{"filePath": path, "override": true}))
	if err := json.Unmarshal([]byte(text), &wire); err != nil || wire.WouldDestroy == nil || wire.WouldDestroy.Retry == nil {
		t.Fatalf("no retry in the answer: %s", text)
	}
	if got := wire.WouldDestroy.Retry.Args["filePath"]; got != path || strings.Contains(text, "Re-send the same") {
		t.Errorf("retry filePath = %v, want %s and no word of an inline document: %s", got, path, text)
	}
}

// witness: internal/tools/import.go | if input.Override.Bool() { → if !input.Override.Bool() {
func TestImportOverride_IMOverrideEntry_TheRetryReplacesNoMoreThanTheCall(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		args  map[string]any
		whole bool
	}{
		"by the entry": {map[string]any{"content": "services:\n" + ovrIdle + "    override: true\n" + ovrAPI}, false},
		"by the call":  {map[string]any{"content": "services:\n" + ovrIdle, "override": true}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv, _ := overrideFixture(t)
			var wire ErrorWire
			text := getTextContent(t, callTool(t, srv, "zerops_import", tt.args))
			if err := json.Unmarshal([]byte(text), &wire); err != nil || wire.WouldDestroy == nil || wire.WouldDestroy.Retry == nil {
				t.Fatalf("no retry in the answer: %s", text)
			}
			_, args := wire.WouldDestroy.Retry.Args["override"]
			if said := strings.Contains(wire.Suggestion, "override=true"); args != tt.whole || said != tt.whole {
				t.Errorf("override of the whole import: in the retry %v, in the words %v, want %v: %s", args, said, tt.whole, text)
			}
		})
	}
}

func TestImport_AcknowledgedOverrideProceeds(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-1", ServiceStackID: "s1", Status: platform.BuildStatusBuildFailed.Status(), Created: "2026-05-05T10:00:00Z"},
		}).
		WithImportResult(&platform.ImportResult{
			ProjectID:   "proj-1",
			ProjectName: "myproject",
			ServiceStacks: []platform.ImportedServiceStack{
				{ID: "s1", Name: "api", Processes: []platform.Process{
					{ID: "p-1", ActionName: "serviceStackImport", Status: "RUNNING"},
				}},
			},
		}).
		WithProcess(&platform.Process{ID: "p-1", Status: platform.ProcessStatusFinished})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})

	yaml := "services:\n  - hostname: api\n    type: nodejs@22\n"
	result := callTool(t, srv, "zerops_import", map[string]any{
		"content":  yaml,
		"override": true,
		"confirmDestructive": map[string]any{
			"operation":           "import-override",
			"acknowledgedTargets": []string{"api"},
		},
	})
	if result.IsError {
		t.Fatalf("matching ack should proceed; got error: %s", getTextContent(t, result))
	}
}

func TestImport_PartialAckRejected(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")},
			{ID: "s2", Name: "worker", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-1", ServiceStackID: "s1", Status: platform.BuildStatusBuildFailed.Status(), Created: "2026-05-05T10:00:00Z"},
			{ID: "av-2", ServiceStackID: "s2", Status: platform.BuildStatusDeployFailed.Status(), Created: "2026-05-05T11:00:00Z"},
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})

	yaml := "services:\n  - hostname: api\n    type: nodejs@22\n  - hostname: worker\n    type: nodejs@22\n"
	result := callTool(t, srv, "zerops_import", map[string]any{
		"content":  yaml,
		"override": true,
		"confirmDestructive": map[string]any{
			"operation":           "import-override",
			"acknowledgedTargets": []string{"api"}, // missing "worker"
		},
	})
	if !result.IsError {
		t.Fatalf("partial ack must be rejected; got success")
	}
	var wire ErrorWire
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &wire); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if wire.Code != platform.ErrDiagnosisRequired {
		t.Errorf("Code = %q, want %q", wire.Code, platform.ErrDiagnosisRequired)
	}
}

func TestImport_AckOperationMismatchRejected(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-1", ServiceStackID: "s1", Status: platform.BuildStatusBuildFailed.Status(), Created: "2026-05-05T10:00:00Z"},
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})

	yaml := "services:\n  - hostname: api\n    type: nodejs@22\n"
	result := callTool(t, srv, "zerops_import", map[string]any{
		"content":  yaml,
		"override": true,
		"confirmDestructive": map[string]any{
			"operation":           "env-set", // wrong operation
			"acknowledgedTargets": []string{"api"},
		},
	})
	if !result.IsError {
		t.Fatalf("operation mismatch must be rejected")
	}
	if !strings.Contains(getTextContent(t, result), "operation") {
		t.Errorf("error text should mention operation mismatch: %s", getTextContent(t, result))
	}
}

func TestImport_NonOverrideImportNotGated(t *testing.T) {
	t.Parallel()
	// New service, no override — failed history on a same-named service in
	// the project should NOT block a new import; failed history only matters
	// when override=true would replace the failed service.
	mock := platform.NewMock().
		WithImportResult(&platform.ImportResult{
			ProjectID:   "proj-1",
			ProjectName: "myproject",
			ServiceStacks: []platform.ImportedServiceStack{
				{ID: "s2", Name: "newsvc", Processes: []platform.Process{
					{ID: "p-1", ActionName: "serviceStackImport", Status: "RUNNING"},
				}},
			},
		}).
		WithProcess(&platform.Process{ID: "p-1", Status: platform.ProcessStatusFinished})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})

	yaml := "services:\n  - hostname: newsvc\n    type: nodejs@22\n"
	result := callTool(t, srv, "zerops_import", map[string]any{
		"content": yaml,
		// no override
	})
	if result.IsError {
		t.Errorf("non-override import should pass: %s", getTextContent(t, result))
	}
}

// TestImport_OverrideSteersTheGroupRecipe: an import override replaces a
// service with the scale its YAML names, so once it lands the answer carries
// the group recipe's steer for each service it replaced; a plain import
// creates services and asks nothing.
func TestImport_OverrideSteersTheGroupRecipe(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		override bool
		want     []string
	}{
		{"an override", true, []string{"steer for api"}},
		{"a plain import", false, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock := platform.NewMock().
				WithServices([]platform.ServiceStack{{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("ACTIVE")}}).
				WithAppVersionEvents([]platform.AppVersionEvent{{ID: "av-1", ServiceStackID: "s1", Status: platform.AppVersionStatusActive.Status(), Created: "2026-05-05T10:00:00Z"}}).
				WithImportResult(&platform.ImportResult{ProjectID: "proj-1", ServiceStacks: []platform.ImportedServiceStack{
					{ID: "s1", Name: "api", Processes: []platform.Process{{ID: "p-1", ActionName: "serviceStackImport", Status: "RUNNING"}}},
				}}).
				WithProcess(&platform.Process{ID: "p-1", Status: platform.ProcessStatusFinished})
			var asked []string
			steer := func(_ context.Context, host string) string {
				asked = append(asked, host)
				return "steer for " + host
			}
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterImportSteered(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{}, steer)
			result := callTool(t, srv, "zerops_import", map[string]any{
				"content": "services:\n  - hostname: api\n    type: nodejs@22\n", "override": tt.override, "consent": []string{"api"},
			})
			if result.IsError {
				t.Fatalf("import: %s", getTextContent(t, result))
			}
			var parsed struct {
				GroupRecipe []string `json:"groupRecipe"`
			}
			_ = json.Unmarshal([]byte(getTextContent(t, result)), &parsed)
			if !slices.Equal(parsed.GroupRecipe, tt.want) {
				t.Errorf("groupRecipe = %q (asked %v), want %q", parsed.GroupRecipe, asked, tt.want)
			}
		})
	}
}

// IM-OVERRIDEWORK: an import that replaces a dev service names the work only
// its container holds, whoever asks for the override, and replaces it only for
// that work; the person's consent to the name still comes on top.
// witness: internal/tools/import.go | held, err := deletedCopies(ctx, copies(), &svc) → held, err := DiagnosedDestruction{}, error(nil)
func TestImportOverride_IMOverrideWork_OnlyTheNamedWorkGoes(t *testing.T) {
	t.Parallel()
	for name, args := range map[string]map[string]any{
		"by the call":  {"content": "services:\n" + ovrAPI, "override": true},
		"by the entry": {"content": "services:\n" + ovrAPI + "    override: true\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			mock, dir := overrideMock(), t.TempDir()
			if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "api", Mode: topology.PlanModeDev}); err != nil {
				t.Fatal(err)
			}
			work := &workSSH{file: "notes.txt"}
			deps := ops.LeaseDeps{Client: mock, ProjectID: "proj-1", StateDir: dir, SSH: work.ssh()}
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{}, WithReplacedCopies(func() ops.LeaseDeps { return deps }))
			args["consent"] = []string{"api"}
			refused := func() []string {
				t.Helper()
				r := parseScaleRefusal(t, callTool(t, srv, "zerops_import", args))
				wd := r.WouldDestroy
				if r.Code != platform.ErrDiagnosisRequired || wd == nil || wd.Operation != "import-override" || len(wd.Targets) != 1 || !strings.HasPrefix(wd.Targets[0], "api@") ||
					!strings.Contains(r.Suggestion, "notes.txt") || !strings.Contains(r.Suggestion, wd.Targets[0]) || mock.CapturedImportYAML != "" {
					t.Fatalf("import = %+v, want it refused naming the work and its mark", r)
				}
				args["confirmDestructive"] = map[string]any{"operation": wd.Operation, "acknowledgedTargets": wd.Targets}
				return wd.Targets
			}
			first := refused()
			work.saved = "saved again"
			if second := refused(); slices.Equal(first, second) {
				t.Fatalf("the mark %v covers a file saved again", first)
			}
			delete(args, "consent")
			if r := parseScaleRefusal(t, callTool(t, srv, "zerops_import", args)); r.Code != platform.ErrConsentRequired {
				t.Errorf("the work confirmed without the person's consent = %+v, want consent asked", r)
			}
			args["consent"] = []string{"api"}
			if res := callTool(t, srv, "zerops_import", args); res.IsError || mock.CapturedImportYAML == "" {
				t.Fatalf("the confirmed import = %s", getTextContent(t, res))
			}
		})
	}
}
