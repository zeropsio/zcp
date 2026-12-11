package workflow

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// Package workflow uses global state (os.Getpid, file-based work sessions),
// so test files here do NOT use t.Parallel(). See CLAUDE.md.

func TestWorkSession_SaveLoad_RoundTrip(t *testing.T) {
	tests := []struct {
		name string
		ws   *WorkSession
	}{
		{
			name: "fresh session",
			ws:   NewWorkSession("proj-1", "container", "add login form", []string{"web", "api"}),
		},
		{
			name: "session with history",
			ws: &WorkSession{
				PID:            os.Getpid(),
				ProjectID:      "proj-1",
				Environment:    "container",
				Intent:         "add login",
				Services:       []string{"web"},
				CreatedAt:      time.Now().UTC().Format(time.RFC3339),
				LastActivityAt: time.Now().UTC().Format(time.RFC3339),
				Deploys: map[string][]DeployAttempt{
					"web": {{AttemptedAt: "2026-04-17T10:00:00Z", SucceededAt: "2026-04-17T10:01:00Z", Setup: "dev"}},
				},
				Verifies: map[string][]VerifyAttempt{
					"web": {{AttemptedAt: "2026-04-17T10:02:00Z", PassedAt: "2026-04-17T10:02:30Z", Summary: "HTTP 200", Passed: true}},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := SaveWorkSession(dir, tt.ws); err != nil {
				t.Fatalf("save: %v", err)
			}
			got, err := LoadWorkSession(dir, tt.ws.PID)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if got == nil {
				t.Fatal("load returned nil")
			}
			if got.Version != workSessionVersion {
				t.Errorf("version = %q, want %q", got.Version, workSessionVersion)
			}
			if got.Intent != tt.ws.Intent {
				t.Errorf("intent = %q, want %q", got.Intent, tt.ws.Intent)
			}
			if len(got.Services) != len(tt.ws.Services) {
				t.Errorf("services len = %d, want %d", len(got.Services), len(tt.ws.Services))
			}
		})
	}
}

func TestWorkSession_LoadMissing_ReturnsNilNil(t *testing.T) {
	dir := t.TempDir()
	ws, err := LoadWorkSession(dir, 99999)
	if err != nil {
		t.Fatalf("load missing: unexpected error: %v", err)
	}
	if ws != nil {
		t.Fatalf("load missing: want nil, got %+v", ws)
	}
}

func TestWorkSession_DeleteIdempotent(t *testing.T) {
	dir := t.TempDir()
	if err := DeleteWorkSession(dir, 12345); err != nil {
		t.Fatalf("delete missing: %v", err)
	}

	ws := NewWorkSession("p", "container", "test", []string{"w"})
	if err := SaveWorkSession(dir, ws); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := DeleteWorkSession(dir, ws.PID); err != nil {
		t.Fatalf("delete present: %v", err)
	}
	if err := DeleteWorkSession(dir, ws.PID); err != nil {
		t.Fatalf("delete again: %v", err)
	}
}

// TestRecordDeployAttempt_DirtyField_PersistsThroughRecord pins
// DeployAttempt.Dirty (docs/spec-workflows.md §4.9) alongside the existing
// SHA/AppVersionID fields — a working-tree deploy that shipped
// uncommitted changes on top of its recorded HEAD.
func TestRecordDeployAttempt_DirtyField_PersistsThroughRecord(t *testing.T) {
	dir := t.TempDir()
	ws := NewWorkSession("p", "container", "test", []string{"web"})
	if err := SaveWorkSession(dir, ws); err != nil {
		t.Fatalf("save: %v", err)
	}

	if err := RecordDeployAttempt(dir, "web", DeployAttempt{
		AttemptedAt:  "t",
		SucceededAt:  "t",
		SHA:          "abc123",
		AppVersionID: "av-1",
		Dirty:        true,
	}); err != nil {
		t.Fatalf("RecordDeployAttempt: %v", err)
	}

	loaded, err := LoadWorkSession(dir, os.Getpid())
	if err != nil {
		t.Fatalf("LoadWorkSession: %v", err)
	}
	attempts := loaded.Deploys["web"]
	if len(attempts) != 1 {
		t.Fatalf("attempts = %d, want 1", len(attempts))
	}
	if !attempts[0].Dirty {
		t.Error("attempts[0].Dirty = false, want true")
	}
}

func TestRecordDeployAttempt_AppendsAndCaps(t *testing.T) {
	dir := t.TempDir()
	ws := NewWorkSession("p", "container", "test", []string{"web"})
	if err := SaveWorkSession(dir, ws); err != nil {
		t.Fatalf("save: %v", err)
	}

	tests := []struct {
		name        string
		n           int
		wantHistory int
	}{
		{"one attempt", 1, 1},
		{"five attempts", 5, 5},
		{"at cap", workSessionMaxHist, workSessionMaxHist},
		{"over cap", workSessionMaxHist + 5, workSessionMaxHist},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Reset.
			ws := NewWorkSession("p", "container", "test", []string{"web"})
			if err := SaveWorkSession(dir, ws); err != nil {
				t.Fatalf("save: %v", err)
			}
			for i := 0; i < tt.n; i++ {
				err := RecordDeployAttempt(dir, "web", DeployAttempt{
					AttemptedAt: time.Now().UTC().Format(time.RFC3339),
					Error:       "build failed",
				})
				if err != nil {
					t.Fatalf("record: %v", err)
				}
			}
			loaded, err := LoadWorkSession(dir, os.Getpid())
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			got := len(loaded.Deploys["web"])
			if got != tt.wantHistory {
				t.Errorf("history len = %d, want %d", got, tt.wantHistory)
			}
		})
	}
}

func TestRecordDeployAttempt_NoSessionNoError(t *testing.T) {
	dir := t.TempDir()
	err := RecordDeployAttempt(dir, "web", DeployAttempt{AttemptedAt: "2026-04-17T10:00:00Z"})
	if err != nil {
		t.Fatalf("no session: want no error, got %v", err)
	}
}

// Recording for a hostname outside ws.Services must not pollute ws.Deploys —
// spec-work-session.md §7.5 single-source-of-truth.
func TestRecordDeployAttempt_OutOfScope_RejectedAndNotPolluted(t *testing.T) {
	dir := t.TempDir()
	ws := NewWorkSession("p", "container", "test", []string{"web"})
	if err := SaveWorkSession(dir, ws); err != nil {
		t.Fatalf("save: %v", err)
	}

	err := RecordDeployAttempt(dir, "api", DeployAttempt{AttemptedAt: "t"})
	if err == nil {
		t.Fatal("expected error for out-of-scope hostname, got nil")
	}

	loaded, _ := LoadWorkSession(dir, os.Getpid())
	if _, ok := loaded.Deploys["api"]; ok {
		t.Errorf("ws.Deploys must not contain out-of-scope hostname, got: %v", loaded.Deploys)
	}
}

func TestRecordVerifyAttempt_OutOfScope_RejectedAndNotPolluted(t *testing.T) {
	dir := t.TempDir()
	ws := NewWorkSession("p", "container", "test", []string{"web"})
	if err := SaveWorkSession(dir, ws); err != nil {
		t.Fatalf("save: %v", err)
	}

	err := RecordVerifyAttempt(dir, "api", VerifyAttempt{AttemptedAt: "t", Passed: true})
	if err == nil {
		t.Fatal("expected error for out-of-scope hostname, got nil")
	}

	loaded, _ := LoadWorkSession(dir, os.Getpid())
	if _, ok := loaded.Verifies["api"]; ok {
		t.Errorf("ws.Verifies must not contain out-of-scope hostname, got: %v", loaded.Verifies)
	}
}

// TestAutoCloseProgressOf_Status pins the R5 bool→enum rename: a scoped session
// with no blocking close-mode is "active"; an empty-scope session is "none".
// The "gated" branch is pinned by deploy_local_test (it needs a manual-close
// ServiceMeta).
func TestAutoCloseProgressOf_Status(t *testing.T) {
	t.Parallel()

	t.Run("active_when_unblocked", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		ws := NewWorkSession("p", "container", "test", []string{"web"})
		p := AutoCloseProgressOf(dir, ws)
		if p == nil || p.Status != AutoCloseActive {
			t.Fatalf("status = %+v, want active", p)
		}
	})

	t.Run("none_when_no_targets", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		ws := NewWorkSession("p", "container", "test", nil)
		p := AutoCloseProgressOf(dir, ws)
		if p == nil || p.Status != AutoCloseNone {
			t.Fatalf("status = %+v, want none (empty scope has no auto-close target)", p)
		}
	})
}

// Negative control: in-scope hostname still records successfully.
func TestRecordDeployAttempt_InScope_Accepted(t *testing.T) {
	dir := t.TempDir()
	ws := NewWorkSession("p", "container", "test", []string{"web", "api"})
	if err := SaveWorkSession(dir, ws); err != nil {
		t.Fatalf("save: %v", err)
	}

	if err := RecordDeployAttempt(dir, "api", DeployAttempt{AttemptedAt: "t"}); err != nil {
		t.Fatalf("in-scope deploy: %v", err)
	}
	loaded, _ := LoadWorkSession(dir, os.Getpid())
	if len(loaded.Deploys["api"]) != 1 {
		t.Errorf("want 1 deploy for api, got %d", len(loaded.Deploys["api"]))
	}
}

// TestRecordDeployAttempt_StampsFirstDeployedAt pins the persistence side of
// the "service has been deployed" signal. On success, the session's
// recording path stamps the meta so the fact outlives the session itself.
func TestRecordDeployAttempt_StampsFirstDeployedAt(t *testing.T) {
	dir := t.TempDir()
	meta := &ServiceMeta{
		Hostname:         "appdev",
		Mode:             topology.PlanModeDev,
		BootstrappedAt:   "2026-04-18T10:00:00Z",
		BootstrapSession: "sess-1",
	}
	if err := WriteServiceMeta(dir, meta); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	ws := NewWorkSession("p", "container", "deploy", []string{"appdev"})
	if err := SaveWorkSession(dir, ws); err != nil {
		t.Fatalf("save: %v", err)
	}

	// Failed attempt: no SucceededAt → no stamp.
	if err := RecordDeployAttempt(dir, "appdev", DeployAttempt{
		AttemptedAt: "2026-04-19T09:00:00Z",
		Error:       "boom",
	}); err != nil {
		t.Fatalf("RecordDeployAttempt (fail): %v", err)
	}
	got, _ := ReadServiceMeta(dir, "appdev")
	if got.FirstDeployedAt != "" {
		t.Errorf("failed deploy must not stamp FirstDeployedAt, got %q", got.FirstDeployedAt)
	}

	// Successful attempt: SucceededAt set → stamp fires.
	if err := RecordDeployAttempt(dir, "appdev", DeployAttempt{
		AttemptedAt: "2026-04-19T09:01:00Z",
		SucceededAt: "2026-04-19T09:02:00Z",
	}); err != nil {
		t.Fatalf("RecordDeployAttempt (success): %v", err)
	}
	got, _ = ReadServiceMeta(dir, "appdev")
	if got.FirstDeployedAt == "" {
		t.Error("successful deploy must stamp FirstDeployedAt on the meta")
	}

	// Idempotent: a second success doesn't overwrite.
	first := got.FirstDeployedAt
	if err := RecordDeployAttempt(dir, "appdev", DeployAttempt{
		AttemptedAt: "2026-04-19T10:00:00Z",
		SucceededAt: "2026-04-19T10:01:00Z",
	}); err != nil {
		t.Fatalf("RecordDeployAttempt (second success): %v", err)
	}
	got, _ = ReadServiceMeta(dir, "appdev")
	if got.FirstDeployedAt != first {
		t.Errorf("FirstDeployedAt must be first-stamp-wins; was %q, became %q", first, got.FirstDeployedAt)
	}
}

// TestRecordDeployAttempt_StampsViaStageHostname guards the container+standard
// case: the meta is keyed by dev hostname with StageHostname set. A deploy
// to the stage half must still stamp the shared meta — otherwise after a
// dev→stage cross-deploy the meta reports never-deployed and develop
// re-enters the first-deploy branch.
func TestRecordDeployAttempt_StampsViaStageHostname(t *testing.T) {
	dir := t.TempDir()
	meta := &ServiceMeta{
		Hostname:         "appdev",
		Stages:           []topology.StageRef{{Hostname: "appstage"}},
		Mode:             topology.PlanModeStandard,
		BootstrappedAt:   "2026-04-18T10:00:00Z",
		BootstrapSession: "sess-1",
	}
	if err := WriteServiceMeta(dir, meta); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	ws := NewWorkSession("p", "container", "deploy", []string{"appdev", "appstage"})
	if err := SaveWorkSession(dir, ws); err != nil {
		t.Fatalf("save: %v", err)
	}

	if err := RecordDeployAttempt(dir, "appstage", DeployAttempt{
		AttemptedAt: "t",
		SucceededAt: "t+1",
	}); err != nil {
		t.Fatalf("RecordDeployAttempt: %v", err)
	}
	got, _ := ReadServiceMeta(dir, "appdev")
	if got.FirstDeployedAt == "" {
		t.Error("stage deploy must stamp FirstDeployedAt on the dev-keyed meta")
	}
}

func TestEvaluateAutoClose(t *testing.T) {
	tests := []struct {
		name string
		ws   *WorkSession
		want bool
	}{
		{"nil", nil, false},
		{"no services", &WorkSession{Services: nil}, false},
		{
			"no deploys",
			&WorkSession{Services: []string{"web"}},
			false,
		},
		{
			"deploy failed",
			&WorkSession{
				Services: []string{"web"},
				Deploys:  map[string][]DeployAttempt{"web": {{AttemptedAt: "t", Error: "x"}}},
			},
			false,
		},
		{
			"deployed not verified",
			&WorkSession{
				Services: []string{"web"},
				Deploys:  map[string][]DeployAttempt{"web": {{AttemptedAt: "t", SucceededAt: "t"}}},
			},
			false,
		},
		{
			"deployed + verified",
			&WorkSession{
				Services: []string{"web"},
				Deploys:  map[string][]DeployAttempt{"web": {{AttemptedAt: "t", SucceededAt: "t"}}},
				Verifies: map[string][]VerifyAttempt{"web": {{AttemptedAt: "t", PassedAt: "t", Passed: true}}},
			},
			true,
		},
		{
			"one service done, another not",
			&WorkSession{
				Services: []string{"web", "api"},
				Deploys: map[string][]DeployAttempt{
					"web": {{AttemptedAt: "t", SucceededAt: "t"}},
					"api": {{AttemptedAt: "t", SucceededAt: "t"}},
				},
				Verifies: map[string][]VerifyAttempt{
					"web": {{AttemptedAt: "t", PassedAt: "t", Passed: true}},
				},
			},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Empty stateDir bypasses the deploy-decomp P6 close-mode gate
			// (autoCloseGateOpen returns true when no metas can be loaded);
			// the table covers the deploy/verify completion logic only.
			got := EvaluateAutoClose("", tt.ws)
			if got != tt.want {
				t.Errorf("EvaluateAutoClose = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestEvaluateAutoClose_CloseDeployModeGate pins the close-mode gate
// added by deploy-strategy decomposition Phase 6: even when every
// service in scope has a successful deploy + passed verify, auto-close
// must NOT fire when any in-scope service has CloseDeployMode ∈
// {manual, unset, ""}. Three rows: auto/git-push enable, manual blocks,
// missing-meta passes through (legacy adopted-without-meta keeps old
// auto-close behavior).
func TestEvaluateAutoClose_CloseDeployModeGate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		closeMode topology.CloseDeployMode
		writeMeta bool
		want      bool
	}{
		{"auto_enables", topology.CloseModeAuto, true, true},
		{"git-push_enables", topology.CloseModeGitPush, true, true},
		{"manual_blocks", topology.CloseModeManual, true, false},
		{"unset_blocks", topology.CloseModeUnset, true, false},
		{"empty_blocks", "", true, false},
		{"no_meta_passes_through", "", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if tc.writeMeta {
				meta := &ServiceMeta{
					Hostname:         "web",
					Mode:             topology.PlanModeStandard,
					BootstrapSession: "test",
					BootstrappedAt:   "2026-04-28",
				}
				if tc.closeMode != "" {
					meta.CloseDeployMode = tc.closeMode
					meta.CloseDeployModeConfirmed = true
				}
				if err := WriteServiceMeta(dir, meta); err != nil {
					t.Fatalf("WriteServiceMeta: %v", err)
				}
			}
			ws := &WorkSession{
				Services: []string{"web"},
				Deploys:  map[string][]DeployAttempt{"web": {{AttemptedAt: "t", SucceededAt: "t"}}},
				Verifies: map[string][]VerifyAttempt{"web": {{AttemptedAt: "t", PassedAt: "t", Passed: true}}},
			}
			got := EvaluateAutoClose(dir, ws)
			if got != tc.want {
				t.Errorf("EvaluateAutoClose with closeMode=%q writeMeta=%v = %v, want %v", tc.closeMode, tc.writeMeta, got, tc.want)
			}
		})
	}
}

// TestHasSuccessfulDeploy covers the helper the close guard keys off.
// Contract: returns true as soon as ONE deploy attempt carries a non-empty
// SucceededAt — no scope coverage required. Distinct from EvaluateAutoClose
// which requires every scope service to be deployed AND verified.
func TestHasSuccessfulDeploy(t *testing.T) {
	tests := []struct {
		name string
		ws   *WorkSession
		want bool
	}{
		{"nil", nil, false},
		{"empty", &WorkSession{}, false},
		{
			"deploys map with no attempts",
			&WorkSession{Deploys: map[string][]DeployAttempt{"web": {}}},
			false,
		},
		{
			"attempt with empty SucceededAt",
			&WorkSession{
				Deploys: map[string][]DeployAttempt{
					"web": {{AttemptedAt: "t", Error: "boom"}},
				},
			},
			false,
		},
		{
			"one successful deploy",
			&WorkSession{
				Deploys: map[string][]DeployAttempt{
					"web": {{AttemptedAt: "t", SucceededAt: "t"}},
				},
			},
			true,
		},
		{
			"mixed — at least one succeeded is enough",
			&WorkSession{
				Deploys: map[string][]DeployAttempt{
					"web": {{AttemptedAt: "t", Error: "fail"}},
					"api": {{AttemptedAt: "t", SucceededAt: "t"}},
				},
			},
			true,
		},
		{
			"failed followed by success (latest succeeded)",
			&WorkSession{
				Deploys: map[string][]DeployAttempt{
					"web": {
						{AttemptedAt: "t1", Error: "first failed"},
						{AttemptedAt: "t2", SucceededAt: "t2"},
					},
				},
			},
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := HasSuccessfulDeploy(tt.ws); got != tt.want {
				t.Errorf("HasSuccessfulDeploy = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestRecordVerifyAttempt_VerifyAfterDeploy_TriggersAutoClose pins the correct
// auto-close cadence: a verify that PASSES AFTER the latest successful deploy
// trips the derived auto-close. (B3: verify is the gate-tripping event, since a
// deploy always re-opens verify.) No service meta on disk → the close-mode gate
// passes through (legacy behavior), so deploy+verify ordering is the only gate.
func TestRecordVerifyAttempt_VerifyAfterDeploy_TriggersAutoClose(t *testing.T) {
	dir := t.TempDir()
	ws := NewWorkSession("p", "container", "test", []string{"web"})
	t1 := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	// Pre-seed a succeeded deploy at t1.
	ws.Deploys = map[string][]DeployAttempt{
		"web": {{AttemptedAt: t1, SucceededAt: t1, Setup: "dev"}},
	}
	if err := SaveWorkSession(dir, ws); err != nil {
		t.Fatalf("save: %v", err)
	}
	// Verify passes AFTER the deploy → auto-close trips.
	t2 := time.Now().UTC().Format(time.RFC3339)
	if err := RecordVerifyAttempt(dir, "web", VerifyAttempt{AttemptedAt: t2, PassedAt: t2, Passed: true}); err != nil {
		t.Fatalf("record verify: %v", err)
	}
	loaded, err := LoadWorkSession(dir, os.Getpid())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	// Auto-complete is DERIVED, not stamped — the persisted session stays open.
	if loaded.ClosedAt != "" {
		t.Errorf("ClosedAt must not be persisted (auto-complete is derived): %q", loaded.ClosedAt)
	}
	if closed, _, reason := DeriveCloseState(dir, loaded); !closed || reason != CloseReasonAutoComplete {
		t.Errorf("DeriveCloseState = (closed=%v, reason=%q), want (true, %q)", closed, reason, CloseReasonAutoComplete)
	}
}

// TestRecordDeployAttempt_DeployAfterVerify_DoesNotAutoClose pins B3/F60: a
// deploy that lands AFTER a passing verify invalidates that verify (it replaced
// the container, killing the dev server), so auto-close must NOT fire — the
// service needs re-verify. This is the exact bug the old
// TestRecordDeployAttempt_TriggersAutoClose asserted the wrong way around.
func TestRecordDeployAttempt_DeployAfterVerify_DoesNotAutoClose(t *testing.T) {
	dir := t.TempDir()
	ws := NewWorkSession("p", "container", "test", []string{"web"})
	t1 := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	// Pre-seed a passed verify at t1.
	ws.Verifies = map[string][]VerifyAttempt{
		"web": {{AttemptedAt: t1, PassedAt: t1, Passed: true}},
	}
	if err := SaveWorkSession(dir, ws); err != nil {
		t.Fatalf("save: %v", err)
	}
	// Deploy succeeds AFTER the verify → verify is stale → not ready.
	t2 := time.Now().UTC().Format(time.RFC3339)
	if err := RecordDeployAttempt(dir, "web", DeployAttempt{AttemptedAt: t2, SucceededAt: t2, Setup: "dev"}); err != nil {
		t.Fatalf("record deploy: %v", err)
	}
	loaded, err := LoadWorkSession(dir, os.Getpid())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if closed, _, _ := DeriveCloseState(dir, loaded); closed {
		t.Errorf("DeriveCloseState closed=true, but the deploy postdates the verify — the stale verify must re-open the gate (B3/F60)")
	}
}

// TestServiceAutoCloseReady_VerifyOrdering pins staleVerify's ordering rule at
// the gate boundary directly: verify-before-deploy is not ready; verify-after
// is; a same-second tie counts as current (ready).
func TestServiceAutoCloseReady_VerifyOrdering(t *testing.T) {
	t.Parallel()
	mk := func(deployAt, verifyAt string) *WorkSession {
		return &WorkSession{
			Deploys:  map[string][]DeployAttempt{"web": {{AttemptedAt: deployAt, SucceededAt: deployAt}}},
			Verifies: map[string][]VerifyAttempt{"web": {{AttemptedAt: verifyAt, PassedAt: verifyAt, Passed: true}}},
		}
	}
	t1 := "2026-06-08T10:00:00Z"
	t2 := "2026-06-08T10:00:05Z"
	cases := []struct {
		name             string
		deployAt, verify string
		wantReady        bool
	}{
		{"verify after deploy → ready", t1, t2, true},
		{"verify before deploy → stale, not ready", t2, t1, false},
		{"same-second tie → current, ready", t1, t1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := serviceAutoCloseReady(mk(tc.deployAt, tc.verify), "web"); got != tc.wantReady {
				t.Errorf("serviceAutoCloseReady = %v, want %v", got, tc.wantReady)
			}
		})
	}
}

func TestMigrateRemoveLegacyWorkState(t *testing.T) {
	dir := t.TempDir()

	// Seed legacy artifacts.
	if err := os.WriteFile(filepath.Join(dir, "active_session"), []byte("oldid"), 0o600); err != nil {
		t.Fatalf("seed active_session: %v", err)
	}
	developDir := filepath.Join(dir, "develop")
	if err := os.MkdirAll(developDir, 0o755); err != nil {
		t.Fatalf("seed develop dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(developDir, "123.json"), []byte("{}"), 0o600); err != nil {
		t.Fatalf("seed develop marker: %v", err)
	}

	MigrateRemoveLegacyWorkState(dir)

	if _, err := os.Stat(filepath.Join(dir, "active_session")); !os.IsNotExist(err) {
		t.Errorf("active_session not removed")
	}
	if _, err := os.Stat(developDir); !os.IsNotExist(err) {
		t.Errorf("develop dir not removed")
	}
}

func TestCleanStaleWorkSessions(t *testing.T) {
	dir := t.TempDir()

	// Seed current-PID session.
	live := NewWorkSession("p", "container", "alive", []string{"web"})
	if err := SaveWorkSession(dir, live); err != nil {
		t.Fatalf("save live: %v", err)
	}

	// Seed a dead-PID session by crafting a file directly.
	deadPID := 99999
	deadWS := &WorkSession{
		PID: deadPID, ProjectID: "p", Intent: "dead",
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := SaveWorkSession(dir, deadWS); err != nil {
		t.Fatalf("save dead: %v", err)
	}
	// Also add an entry to registry so cleanup can remove it.
	_ = RegisterSession(dir, SessionEntry{SessionID: WorkSessionID(deadPID), PID: deadPID, Workflow: WorkflowWork})

	CleanStaleWorkSessions(dir)

	if _, err := os.Stat(workSessionPath(dir, deadPID)); !os.IsNotExist(err) {
		t.Errorf("dead PID file not removed")
	}
	if _, err := os.Stat(workSessionPath(dir, os.Getpid())); err != nil {
		t.Errorf("live PID file removed: %v", err)
	}
}

// TestLoadWorkSession_Corrupt_ReturnsPlatformError pins the recovery
// surface: a malformed work-session JSON file must fail with a typed
// PlatformError(ErrWorkSessionCorrupt) carrying a Suggestion that names
// the canonical recovery action (action="reset" workflow="develop").
//
// Without this, ComputeEnvelope -> handleLifecycleStatus surfaces a leaf
// "unmarshal work session" error with no recovery hint — Codex G3.
// The recovery primitive (zerops_workflow action="status") is the agent's
// only re-orientation call after compaction; if it fails it must teach
// the next step itself, not hand back an opaque parser error.
func TestLoadWorkSession_Corrupt_ReturnsPlatformError(t *testing.T) {
	dir := t.TempDir()
	pid := os.Getpid()
	if err := os.MkdirAll(filepath.Join(dir, workSessionDirName), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(workSessionPath(dir, pid), []byte("{malformed"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	_, err := LoadWorkSession(dir, pid)
	if err == nil {
		t.Fatal("expected error from malformed file, got nil")
	}
	var pe *platform.PlatformError
	if !errors.As(err, &pe) {
		t.Fatalf("expected *platform.PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrWorkSessionCorrupt {
		t.Errorf("expected code %q, got %q", platform.ErrWorkSessionCorrupt, pe.Code)
	}
	if pe.Suggestion == "" {
		t.Fatal("expected non-empty Suggestion to direct the agent to recovery")
	}
	for _, want := range []string{"action=", "reset", "workflow="} {
		if !strings.Contains(pe.Suggestion, want) {
			t.Errorf("Suggestion should contain %q; got: %q", want, pe.Suggestion)
		}
	}
	// Diagnostic should preserve the path and parser detail so a human
	// debugging the file knows which entry to inspect.
	if pe.Diagnostic == "" {
		t.Error("expected Diagnostic to carry the parser detail + path")
	}
}

// TestEvaluateAutoClose_GitPushStandardPair pins Phase 2 of the git-push
// flow redesign: under closeMode=git-push + GitPushConfigured, the
// auto-close gate evaluates the RESOLVED build target (stage half), not
// the raw scope hostnames (which still include the dev half because
// validateDevelopScope auto-includes pair halves). Without this, an
// agent that pushed via git-push and recorded/verified on stage would
// see the session never auto-close because the dev half has no deploy
// in its history.
func TestEvaluateAutoClose_GitPushStandardPair(t *testing.T) {
	cases := []struct {
		name          string
		closeMode     topology.CloseDeployMode
		gitPushState  topology.GitPushState
		devDeployed   bool
		devVerified   bool
		stageDeployed bool
		stageVerified bool
		want          bool
	}{
		{
			name:          "git-push configured, stage green → fires (ignores dev half)",
			closeMode:     topology.CloseModeGitPush,
			gitPushState:  topology.GitPushConfigured,
			stageDeployed: true,
			stageVerified: true,
			want:          true,
		},
		{
			name:          "git-push configured, stage pending → blocks",
			closeMode:     topology.CloseModeGitPush,
			gitPushState:  topology.GitPushConfigured,
			devDeployed:   true,
			devVerified:   true,
			stageDeployed: false,
			want:          false,
		},
		{
			name:          "git-push configured, stage deployed but not verified → blocks",
			closeMode:     topology.CloseModeGitPush,
			gitPushState:  topology.GitPushConfigured,
			stageDeployed: true,
			stageVerified: false,
			want:          false,
		},
		{
			name:          "auto, dev+stage both green → fires (legacy parity)",
			closeMode:     topology.CloseModeAuto,
			devDeployed:   true,
			devVerified:   true,
			stageDeployed: true,
			stageVerified: true,
			want:          true,
		},
		{
			name:          "auto, dev green but stage missing → blocks (legacy parity)",
			closeMode:     topology.CloseModeAuto,
			devDeployed:   true,
			devVerified:   true,
			stageDeployed: false,
			want:          false,
		},
		{
			name:          "git-push unconfigured (capability gap) → falls back to direct gate",
			closeMode:     topology.CloseModeGitPush,
			gitPushState:  topology.GitPushUnconfigured,
			devDeployed:   true,
			devVerified:   true,
			stageDeployed: true,
			stageVerified: true,
			want:          true, // resolver returns Delivery=direct; both halves need to be ready
		},
		{
			name:          "git-push unconfigured, stage missing → falls back to direct gate, blocks",
			closeMode:     topology.CloseModeGitPush,
			gitPushState:  topology.GitPushUnconfigured,
			devDeployed:   true,
			devVerified:   true,
			stageDeployed: false,
			want:          false,
		},
		{
			name:          "manual blocks regardless of state",
			closeMode:     topology.CloseModeManual,
			devDeployed:   true,
			devVerified:   true,
			stageDeployed: true,
			stageVerified: true,
			want:          false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			meta := &ServiceMeta{
				Hostname:                 "appdev",
				Mode:                     topology.PlanModeStandard,
				Stages:                   []topology.StageRef{{Hostname: "appstage"}},
				CloseDeployMode:          tc.closeMode,
				CloseDeployModeConfirmed: true,
				GitPushState:             tc.gitPushState,
				BootstrapSession:         "test",
				BootstrappedAt:           "2026-05-19",
				FirstDeployedAt:          "2026-05-19", // not first deploy — git-push branch eligible
			}
			if err := WriteServiceMeta(dir, meta); err != nil {
				t.Fatalf("WriteServiceMeta: %v", err)
			}
			ws := &WorkSession{
				Services: []string{"appdev", "appstage"},
				Deploys:  map[string][]DeployAttempt{},
				Verifies: map[string][]VerifyAttempt{},
			}
			if tc.devDeployed {
				ws.Deploys["appdev"] = []DeployAttempt{{AttemptedAt: "t", SucceededAt: "t"}}
			}
			if tc.devVerified {
				ws.Verifies["appdev"] = []VerifyAttempt{{AttemptedAt: "t", PassedAt: "t", Passed: true}}
			}
			if tc.stageDeployed {
				ws.Deploys["appstage"] = []DeployAttempt{{AttemptedAt: "t", SucceededAt: "t"}}
			}
			if tc.stageVerified {
				ws.Verifies["appstage"] = []VerifyAttempt{{AttemptedAt: "t", PassedAt: "t", Passed: true}}
			}
			got := EvaluateAutoClose(dir, ws)
			if got != tc.want {
				t.Errorf("EvaluateAutoClose = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestResolvedDeployTargets_StandardPair pins the dedup + build-target
// collapse: for a standard pair the resolved targets should be [stage]
// under git-push (PushSource appdev → BuildTarget appstage; appstage →
// itself), and [appdev, appstage] under auto (self-deploys).
func TestResolvedDeployTargets_StandardPair(t *testing.T) {
	cases := []struct {
		name      string
		closeMode topology.CloseDeployMode
		gitPush   topology.GitPushState
		want      []string
	}{
		{"auto: both halves are targets", topology.CloseModeAuto, topology.GitPushUnconfigured, []string{"appdev", "appstage"}},
		{"git-push configured: collapses to stage", topology.CloseModeGitPush, topology.GitPushConfigured, []string{"appstage"}},
		{"git-push unconfigured: falls back to both", topology.CloseModeGitPush, topology.GitPushUnconfigured, []string{"appdev", "appstage"}},
		{"manual: keeps both (gate blocks elsewhere)", topology.CloseModeManual, topology.GitPushUnconfigured, []string{"appdev", "appstage"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			meta := &ServiceMeta{
				Hostname:         "appdev",
				Mode:             topology.PlanModeStandard,
				Stages:           []topology.StageRef{{Hostname: "appstage"}},
				CloseDeployMode:  tc.closeMode,
				GitPushState:     tc.gitPush,
				BootstrapSession: "test",
				BootstrappedAt:   "2026-05-19",
				FirstDeployedAt:  "2026-05-19",
			}
			if err := WriteServiceMeta(dir, meta); err != nil {
				t.Fatalf("WriteServiceMeta: %v", err)
			}
			ws := &WorkSession{Services: []string{"appdev", "appstage"}}
			got := ResolvedDeployTargets(dir, ws)
			if !equalStringSlices(got, tc.want) {
				t.Errorf("ResolvedDeployTargets = %v, want %v", got, tc.want)
			}
		})
	}
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestResolvedDeployTargets_DeadHostnameDropped pins that a session stops
// waiting on a service no pair names any more — the dev a retire re-keyed
// onto its pool, whatever process's session named it — and on a pool dev
// half, which nothing deploys: the stage alone gates, and the session closes
// once it is deployed and verified.
func TestResolvedDeployTargets_DeadHostnameDropped(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pair, err := devKeyedPair().keyedOnPool(appPoolMove())
	if err != nil {
		t.Fatal(err)
	}
	pair.GitPushState = topology.GitPushUnconfigured
	if err := WriteServiceMeta(dir, pair); err != nil {
		t.Fatal(err)
	}
	for _, scope := range [][]string{{"appdev", "appstage"}, {"apppool", "appstage"}} {
		ws := &WorkSession{Services: scope, Deploys: map[string][]DeployAttempt{}, Verifies: map[string][]VerifyAttempt{}}
		if got := ResolvedDeployTargets(dir, ws); !equalStringSlices(got, []string{"appstage"}) {
			t.Errorf("scope %v: ResolvedDeployTargets = %v, want [appstage]", scope, got)
		}
		if EvaluateAutoClose(dir, ws) {
			t.Errorf("scope %v: closed before the stage deployed", scope)
		}
		ws.Deploys["appstage"] = []DeployAttempt{{AttemptedAt: "2026-10-23T10:00:00Z", SucceededAt: "2026-10-23T10:00:00Z"}}
		ws.Verifies["appstage"] = []VerifyAttempt{{AttemptedAt: "2026-10-23T10:01:00Z", PassedAt: "2026-10-23T10:01:00Z", Passed: true}}
		if !EvaluateAutoClose(dir, ws) {
			t.Errorf("scope %v: still open with the stage deployed and verified", scope)
		}
	}

	// A project whose zcp has no pair at all keeps the degraded behaviour:
	// every required service gates.
	ws := &WorkSession{Services: []string{"appdev", "appstage"}}
	if got := ResolvedDeployTargets(t.TempDir(), ws); !equalStringSlices(got, []string{"appdev", "appstage"}) {
		t.Errorf("no metas: ResolvedDeployTargets = %v, want every required service", got)
	}
}

func TestSnapshotsFromMetas_PoolDevHalf_MarkedAndModeless(t *testing.T) {
	t.Parallel()
	pair, err := devKeyedPair().keyedOnPool(appPoolMove())
	if err != nil {
		t.Fatal(err)
	}
	snaps := SnapshotsFromMetas([]*ServiceMeta{pair})
	if len(snaps) != 2 {
		t.Fatalf("snapshots = %+v, want the pool half and its stage", snaps)
	}
	if pool := snaps[0]; pool.Hostname != "apppool" || !pool.DevIsPool || pool.Mode != "" || pool.FirstStage().Hostname != "appstage" {
		t.Errorf("pool half = %+v, want apppool marked, modeless, naming appstage", pool)
	}
	if st := snaps[1]; st.Hostname != "appstage" || st.Mode != topology.ModeStage || st.DevIsPool {
		t.Errorf("stage = %+v, want appstage in stage mode", st)
	}
}
