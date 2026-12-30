package workflow

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/workflow/engine.go | if !mate { → if true {
func TestBootstrapOwnership_SO1_ExplicitResumeAfterProcessExit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		ids      []string
		mate     bool
		recovers bool
	}{
		{"Mate, one interrupted session", []string{"first"}, true, false},
		{"Mate, two interrupted sessions", []string{"first", "second"}, true, false},
		{"standalone, one interrupted session", []string{"first"}, false, true},
		{"standalone, two interrupted sessions", []string{"first", "second"}, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for _, id := range tt.ids {
				state := &WorkflowState{SessionID: id, ProjectID: "project", Workflow: WorkflowBootstrap, Bootstrap: &BootstrapState{Active: true, Steps: []BootstrapStep{{Name: "discover", Status: "in_progress"}}}}
				if err := SaveSessionState(dir, id, state); err != nil {
					t.Fatalf("save interrupted bootstrap: %v", err)
				}
				if err := RegisterSession(dir, SessionEntry{SessionID: id, Workflow: WorkflowBootstrap, ProjectID: "project"}); err != nil {
					t.Fatalf("register interrupted bootstrap: %v", err)
				}
			}

			var engine *Engine
			if tt.mate {
				engine = NewMateEngine(dir, EnvContainer, nil)
			} else {
				engine = NewEngine(dir, EnvContainer, nil)
			}
			if got := engine.SessionID(); (got == "first") != tt.recovers || (!tt.recovers && ResolveLifecycle(dir, nil) != FocusIdle) {
				t.Fatalf("startup session = %q, want recovery %v", got, tt.recovers)
			}
			state, err := engine.Resume("first")
			if err != nil {
				t.Fatalf("resume interrupted bootstrap: %v", err)
			}
			if state.SessionID != "first" || state.Bootstrap == nil || !state.Bootstrap.Active || state.Bootstrap.Steps[0].Name != "discover" || ResolveLifecycle(dir, nil) != FocusBootstrap {
				t.Fatalf("resumed bootstrap = %#v, focus = %v", state, ResolveLifecycle(dir, nil))
			}
		})
	}
}

// witness: internal/workflow/registry.go | s.hasPlan = state.Bootstrap != nil && state.Bootstrap.Plan != nil → s.hasPlan = state.Bootstrap != nil && state.Bootstrap.Plan == nil
func TestBootstrapOwnership_SO2_NewBootstrapKeepsInterruptedWork(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		createdAt string
		mate      bool
		plan      bool
		kept      bool
	}{
		{"Mate, old with plan", "2020-01-01T00:00:00Z", true, true, true},
		{"Mate, old without plan", "2020-01-01T00:00:00Z", true, false, false},
		{"Mate, newer without plan", "2099-01-01T00:00:00Z", true, false, true},
		{"standalone, dead", "2099-01-01T00:00:00Z", false, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			var other *Engine
			if tt.mate {
				other = NewMateEngine(dir, EnvContainer, nil)
			} else {
				other = NewEngine(dir, EnvContainer, nil)
			}
			state := &WorkflowState{SessionID: "first", ProjectID: "project", Workflow: WorkflowBootstrap, Bootstrap: &BootstrapState{Active: true, Steps: []BootstrapStep{{Name: "discover", Status: "in_progress"}}}}
			if tt.plan {
				state.Bootstrap.Plan = &ServicePlan{}
			}
			if err := SaveSessionState(dir, "first", state); err != nil {
				t.Fatalf("save interrupted bootstrap: %v", err)
			}
			if err := RegisterSession(dir, SessionEntry{SessionID: "first", Workflow: WorkflowBootstrap, ProjectID: "project", CreatedAt: tt.createdAt}); err != nil {
				t.Fatalf("register interrupted bootstrap: %v", err)
			}
			if _, err := other.Start("project", WorkflowBootstrap, "other conversation"); err != nil {
				t.Fatalf("start another bootstrap: %v", err)
			}
			_, err := LoadSessionByID(dir, "first")
			if !tt.kept {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("pruned interrupted session still exists: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("load interrupted session: %v", err)
			}
			original := NewMateEngine(dir, EnvContainer, nil)
			resumed, err := original.Resume("first")
			if err != nil {
				t.Fatalf("resume original bootstrap after another starts: %v", err)
			}
			if resumed.Bootstrap == nil || !resumed.Bootstrap.Active || resumed.Bootstrap.Steps[0].Name != "discover" {
				t.Fatalf("original progress = %#v", resumed.Bootstrap)
			}
		})
	}
}

// witness: internal/workflow/registry.go | if s.alive || !old || s.hasPlan || s.hasIncompleteMeta || s.unread { → if s.alive || !old || s.hasPlan || s.hasIncompleteMeta || s.unread || old {
func TestPruneDeadSessions_SO4_RetainsOnlyHeldOrRecentMateBootstraps(t *testing.T) {
	t.Parallel()
	cutoff := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		mate bool
		fact sessionRetention
		keep bool
	}{
		{"Mate old dead empty", true, sessionRetention{entry: SessionEntry{SessionID: "s", Workflow: WorkflowBootstrap, CreatedAt: "2020-01-01T00:00:00Z"}}, false},
		{"Mate recent dead empty", true, sessionRetention{entry: SessionEntry{SessionID: "s", Workflow: WorkflowBootstrap, CreatedAt: "2026-01-02T00:00:01Z"}}, true},
		{"Mate exactly at cutoff", true, sessionRetention{entry: SessionEntry{SessionID: "s", Workflow: WorkflowBootstrap, CreatedAt: "2026-01-02T00:00:00Z"}}, true},
		{"Mate old dead plan", true, sessionRetention{entry: SessionEntry{SessionID: "s", Workflow: WorkflowBootstrap, CreatedAt: "2020-01-01T00:00:00Z"}, hasPlan: true}, true},
		{"Mate old dead meta", true, sessionRetention{entry: SessionEntry{SessionID: "s", Workflow: WorkflowBootstrap, CreatedAt: "2020-01-01T00:00:00Z"}, hasIncompleteMeta: true}, true},
		{"Mate old dead unread", true, sessionRetention{entry: SessionEntry{SessionID: "s", Workflow: WorkflowBootstrap, CreatedAt: "2020-01-01T00:00:00Z"}, unread: true}, true},
		{"Mate old live", true, sessionRetention{entry: SessionEntry{SessionID: "s", Workflow: WorkflowBootstrap, CreatedAt: "2020-01-01T00:00:00Z"}, alive: true}, true},
		{"standalone dead recent", false, sessionRetention{entry: SessionEntry{SessionID: "s", Workflow: WorkflowBootstrap, CreatedAt: "2026-01-02T00:00:01Z"}}, false},
		{"standalone live old", false, sessionRetention{entry: SessionEntry{SessionID: "s", Workflow: WorkflowBootstrap, CreatedAt: "2020-01-01T00:00:00Z"}, alive: true}, false},
		{"standalone live recent", false, sessionRetention{entry: SessionEntry{SessionID: "s", Workflow: WorkflowBootstrap, CreatedAt: "2026-01-02T00:00:01Z"}, alive: true}, true},
		{"standalone live malformed date", false, sessionRetention{entry: SessionEntry{SessionID: "s", Workflow: WorkflowBootstrap, CreatedAt: "invalid"}, alive: true}, true},
		{"standalone live missing date", false, sessionRetention{entry: SessionEntry{SessionID: "s", Workflow: WorkflowBootstrap}, alive: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := pruneDeadSessions([]sessionRetention{tc.fact}, tc.mate, cutoff)
			if (len(got) == 1 && got[0].SessionID == "s") != tc.keep || len(got) > 1 {
				t.Fatalf("retained = %v, want keep %v", got, tc.keep)
			}
		})
	}
}

// witness: internal/workflow/registry.go | owners[meta.BootstrapSession] = true → owners[meta.Hostname] = true
func TestBootstrapOwnership_SO5_IncompleteMetaKeepsItsSession(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, completed string
		keep            bool
	}{
		{"incomplete", "", true},
		{"complete", "2020-01-01T00:00:00Z", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			state := &WorkflowState{SessionID: "first", Workflow: WorkflowBootstrap, Bootstrap: &BootstrapState{Active: true}}
			if err := SaveSessionState(dir, "first", state); err != nil {
				t.Fatalf("save session: %v", err)
			}
			if err := RegisterSession(dir, SessionEntry{SessionID: "first", Workflow: WorkflowBootstrap, CreatedAt: "2020-01-01T00:00:00Z"}); err != nil {
				t.Fatalf("register session: %v", err)
			}
			if err := WriteServiceMeta(dir, &ServiceMeta{Hostname: "dev", BootstrapSession: "first", BootstrappedAt: tc.completed}); err != nil {
				t.Fatalf("write meta: %v", err)
			}
			if _, err := NewMateEngine(dir, EnvContainer, nil).Start("project", WorkflowBootstrap, "other"); err != nil {
				t.Fatalf("start bootstrap: %v", err)
			}
			_, err := LoadSessionByID(dir, "first")
			if tc.keep && err != nil || !tc.keep && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("session load error = %v, want kept %v", err, tc.keep)
			}
		})
	}
}

// witness: internal/workflow/engine.go | if !found { → if found {
func TestBootstrapOwnership_SO6_PrunedSessionCannotBeClaimed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		createdAt string
		claim     bool
	}{
		{"pruned before claim", "2020-01-01T00:00:00Z", false},
		{"retained before claim", "2099-01-01T00:00:00Z", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			state := &WorkflowState{SessionID: "first", Workflow: WorkflowBootstrap, Bootstrap: &BootstrapState{Active: true}}
			if err := SaveSessionState(dir, "first", state); err != nil {
				t.Fatalf("save session: %v", err)
			}
			if err := RegisterSession(dir, SessionEntry{SessionID: "first", Workflow: WorkflowBootstrap, CreatedAt: tc.createdAt}); err != nil {
				t.Fatalf("register session: %v", err)
			}
			if _, err := NewMateEngine(dir, EnvContainer, nil).Start("project", WorkflowBootstrap, "other"); err != nil {
				t.Fatalf("start bootstrap: %v", err)
			}
			engine := NewMateEngine(dir, EnvContainer, nil)
			err := engine.claimSession("first", state)
			if (err == nil) != tc.claim {
				t.Fatalf("claim error = %v, want claim %v", err, tc.claim)
			}
			_, err = LoadSessionByID(dir, "first")
			if tc.claim && err != nil || !tc.claim && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("session load error = %v, want claimed %v", err, tc.claim)
			}
		})
	}
}

// witness: internal/workflow/engine.go | if s.SessionID != e.sessionID && (e.mate || isProcessAlive(s.PID, s.StartTime)) { → if s.SessionID != e.sessionID && isProcessAlive(s.PID, s.StartTime) {
func TestBootstrapOwnership_SO3_HostnameLockSurvivesProcessExit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                        string
		mate, registered, live, own bool
		stage, locked               bool
	}{
		{"Mate, dead session", true, true, false, false, false, true},
		{"Mate, dead session's stage", true, true, false, false, true, true},
		{"Mate, live session", true, true, true, false, false, true},
		{"Mate, own session", true, true, false, true, false, false},
		{"Mate, removed session", true, false, false, false, false, false},
		{"standalone, dead session", false, true, false, false, false, false},
		{"standalone, live session", false, true, true, false, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			var engine *Engine
			if tt.mate {
				engine = NewMateEngine(dir, EnvContainer, nil)
			} else {
				engine = NewEngine(dir, EnvContainer, nil)
			}
			if err := WriteServiceMeta(dir, &ServiceMeta{Hostname: "dev", Stages: []topology.StageRef{{Hostname: "stage"}}, BootstrapSession: "first"}); err != nil {
				t.Fatalf("write incomplete pair: %v", err)
			}
			if tt.registered {
				entry := SessionEntry{SessionID: "first", Workflow: WorkflowBootstrap}
				if tt.live {
					entry.PID, entry.StartTime = os.Getpid(), CurrentProcessStartTime()
				}
				if err := RegisterSession(dir, entry); err != nil {
					t.Fatalf("register bootstrap: %v", err)
				}
			}
			if tt.own {
				engine.setSessionID("first")
			}
			target := BootstrapTarget{Runtime: RuntimeTarget{DevHostname: "dev"}}
			if tt.stage {
				target.Runtime.DevHostname = "other"
				target.Runtime.BootstrapMode = topology.PlanModeStandard
				target.Runtime.Stages = []topology.StageRef{{Hostname: "stage"}}
			}
			err := engine.checkHostnameLocks([]BootstrapTarget{target})
			if (err != nil) != tt.locked {
				t.Fatalf("hostname lock error = %v, want locked %v", err, tt.locked)
			}
			if tt.mate && tt.locked && !tt.live {
				if err := UnregisterSession(dir, "first"); err != nil {
					t.Fatalf("remove session: %v", err)
				}
				if err := engine.checkHostnameLocks([]BootstrapTarget{target}); err != nil {
					t.Fatalf("hostname remains locked after session removal: %v", err)
				}
			}
		})
	}
}

// witness: internal/workflow/engine.go | planned[hostname] = s → planned[s.SessionID] = s
func TestBootstrapOwnership_SO7_PlanHoldsItsHostnamesBeforeMetas(t *testing.T) {
	t.Parallel()
	pair := BootstrapTarget{Runtime: RuntimeTarget{DevHostname: "appdev", BootstrapMode: topology.PlanModeStandard, ExplicitStage: "appstage"}}
	dev := BootstrapTarget{Runtime: RuntimeTarget{DevHostname: "appdev", BootstrapMode: topology.PlanModeDev}}
	stage := BootstrapTarget{Runtime: RuntimeTarget{DevHostname: "webdev", BootstrapMode: topology.PlanModeStandard, ExplicitStage: "appstage"}}
	replay := pair // a pooled plan completes discover again with its parts standing
	replay.Runtime.IsExisting = true
	tests := []struct {
		name            string
		mate, live, own bool
		first           string // what session "first" left: planned, reset, completed, unreadable, provisioned
		target          BootstrapTarget
		want            string
		prefix          bool // want begins the refusal; the rest is the read's own error
	}{
		{"Mate, dead session's planned dev", true, false, false, "planned", dev,
			`service "appdev" is being bootstrapped by session first (PID 0) — finish or reset that session first`, false},
		{"Mate, dead session's planned stage", true, false, false, "planned", stage,
			`service "appstage" is being bootstrapped by session first (PID 0) — finish or reset that session first`, false},
		{"Mate, dead session's incomplete meta", true, false, false, "provisioned", dev,
			`service "appdev" is being bootstrapped by session first (PID 0) — finish or reset that session first`, false},
		{"Mate, reset session", true, false, false, "reset", dev, "", false},
		{"Mate, own re-plan", true, false, true, "planned", replay, "", false},
		{"Mate, completed bootstrap", true, false, false, "completed", dev, "", false},
		{"Mate, unreadable session", true, false, false, "unreadable", dev,
			`bootstrap session first (PID 0) may hold this plan's hostnames, and its state cannot be read (`, true},
		{"standalone, dead session", false, false, false, "planned", dev, "", false},
		{"standalone, live session", false, true, false, "planned", dev,
			`service "appdev" is being bootstrapped by session first (PID ` + strconv.Itoa(os.Getpid()) + `) — finish or reset that session first`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			var engine *Engine
			if tt.mate {
				engine = NewMateEngine(dir, EnvContainer, nil)
			} else {
				engine = NewEngine(dir, EnvContainer, nil)
			}
			entry := SessionEntry{SessionID: "first", Workflow: WorkflowBootstrap}
			if tt.live {
				entry.PID, entry.StartTime = os.Getpid(), CurrentProcessStartTime()
			}
			if err := RegisterSession(dir, entry); err != nil {
				t.Fatalf("register first bootstrap: %v", err)
			}
			state := &WorkflowState{SessionID: "first", Workflow: WorkflowBootstrap, Bootstrap: &BootstrapState{Active: tt.first != "completed", Plan: &ServicePlan{Targets: []BootstrapTarget{pair}}}}
			switch tt.first {
			case "provisioned":
				if err := WriteServiceMeta(dir, &ServiceMeta{Hostname: "appdev", Stages: []topology.StageRef{{Hostname: "appstage"}}, BootstrapSession: "first"}); err != nil {
					t.Fatalf("write incomplete pair: %v", err)
				}
			default:
				if err := SaveSessionState(dir, "first", state); err != nil {
					t.Fatalf("save first bootstrap: %v", err)
				}
			}
			switch tt.first {
			case "reset":
				if err := ResetSessionByID(dir, "first"); err != nil {
					t.Fatalf("reset first bootstrap: %v", err)
				}
			case "unreadable":
				if err := os.WriteFile(sessionFilePath(dir, "first"), []byte("{"), 0o600); err != nil {
					t.Fatalf("break first bootstrap's state: %v", err)
				}
			}
			if tt.own {
				engine.setSessionID("first")
			} else {
				engine.setSessionID("second")
			}
			got := ""
			if err := engine.checkHostnameLocks([]BootstrapTarget{tt.target}); err != nil {
				got = err.Error()
			}
			if tt.prefix && !strings.HasPrefix(got, tt.want) || !tt.prefix && got != tt.want {
				t.Fatalf("hostname lock refusal = %q, want %q", got, tt.want)
			}
		})
	}
}

// witness: internal/workflow/engine.go | if registryErr != nil { → if registryErr == nil {
func TestBootstrapOwnership_SO8_UnreadableRegistryHoldsEveryPlannedHostname(t *testing.T) {
	t.Parallel()
	pair := BootstrapTarget{Runtime: RuntimeTarget{DevHostname: "appdev", BootstrapMode: topology.PlanModeStandard, ExplicitStage: "appstage"}}
	web := BootstrapTarget{Runtime: RuntimeTarget{DevHostname: "webdev", BootstrapMode: topology.PlanModeDev}}
	app := BootstrapTarget{Runtime: RuntimeTarget{DevHostname: "appdev", BootstrapMode: topology.PlanModeDev}}
	tests := []struct {
		name     string
		registry string // corrupt, empty, holder: "first" records the pair's plan
		targets  []BootstrapTarget
		want     string
		suffix   string // with want as prefix: the read's own error stands between them
	}{
		{"corrupt registry", "corrupt", []BootstrapTarget{pair, web},
			`"appdev", "appstage", "webdev" may be held by another bootstrap session, and the session registry cannot be read (`,
			`) — make the registry readable first`},
		{"readable empty registry", "empty", []BootstrapTarget{pair, web}, "", ""},
		{"one holder, another hostname", "holder", []BootstrapTarget{web}, "", ""},
		{"one holder, its hostname", "holder", []BootstrapTarget{app},
			`service "appdev" is being bootstrapped by session first (PID 0) — finish or reset that session first`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			engine := NewMateEngine(dir, EnvContainer, nil)
			engine.setSessionID("second")
			if err := RegisterSession(dir, SessionEntry{SessionID: "first", Workflow: WorkflowBootstrap}); err != nil {
				t.Fatalf("register first bootstrap: %v", err)
			}
			switch tt.registry {
			case "corrupt":
				if err := os.WriteFile(filepath.Join(dir, registryFileName), []byte("{"), 0o600); err != nil {
					t.Fatalf("break the registry: %v", err)
				}
			case "empty":
				if err := UnregisterSession(dir, "first"); err != nil {
					t.Fatalf("empty the registry: %v", err)
				}
			case "holder":
				state := &WorkflowState{SessionID: "first", Workflow: WorkflowBootstrap, Bootstrap: &BootstrapState{Active: true, Plan: &ServicePlan{Targets: []BootstrapTarget{pair}}}}
				if err := SaveSessionState(dir, "first", state); err != nil {
					t.Fatalf("save first bootstrap: %v", err)
				}
			}
			got := ""
			if err := engine.checkHostnameLocks(tt.targets); err != nil {
				got = err.Error()
			}
			if tt.suffix == "" && got != tt.want || tt.suffix != "" && (!strings.HasPrefix(got, tt.want) || !strings.HasSuffix(got, tt.suffix)) {
				t.Fatalf("hostname lock refusal = %q, want %q … %q", got, tt.want, tt.suffix)
			}
		})
	}
}

// witness: internal/workflow/registry.go | if err != nil || state.Bootstrap == nil || !state.Bootstrap.Active { → if err != nil || state.Bootstrap == nil {
func TestBootstrapOwnership_SO9_InterruptedUntilResumedOrReset(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	save := func(id string, entry SessionEntry, active bool) {
		t.Helper()
		state := &WorkflowState{SessionID: id, ProjectID: "project", Workflow: WorkflowBootstrap, Bootstrap: &BootstrapState{Active: active, Plan: &ServicePlan{},
			Steps: []BootstrapStep{{Name: StepDiscover, Status: stepInProgress}}}}
		if err := SaveSessionState(dir, id, state); err != nil {
			t.Fatalf("save %s: %v", id, err)
		}
		entry.SessionID, entry.Workflow, entry.ProjectID = id, WorkflowBootstrap, "project"
		if err := RegisterSession(dir, entry); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
	}
	save("interrupted", SessionEntry{}, true)
	save("abandoned", SessionEntry{}, true)
	save("finished", SessionEntry{}, false)
	save("running", SessionEntry{PID: os.Getpid(), StartTime: CurrentProcessStartTime()}, true)
	if err := RegisterSession(dir, SessionEntry{SessionID: "work-0", Workflow: WorkflowWork}); err != nil {
		t.Fatalf("register a work session: %v", err)
	}
	named := func() string {
		interrupted := InterruptedBootstraps(dir)
		ids := make([]string, 0, len(interrupted))
		for _, s := range interrupted {
			ids = append(ids, s.SessionID)
		}
		return strings.Join(ids, " ")
	}

	if got := named(); got != "interrupted abandoned" {
		t.Fatalf("after the restart, interrupted = %q; want the two unfinished bootstraps whose process ended", got)
	}
	if _, err := NewMateEngine(dir, EnvContainer, nil).Resume("interrupted"); err != nil {
		t.Fatalf("resume: %v", err)
	}
	abandoning := NewMateEngine(dir, EnvContainer, nil)
	if _, err := abandoning.Resume("abandoned"); err != nil {
		t.Fatalf("resume to abandon: %v", err)
	}
	if err := abandoning.Reset(); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if got := named(); got != "" {
		t.Fatalf("after a resume and a reset, interrupted = %q; want none", got)
	}
}

// witness: internal/workflow/engine.go | if err := ResetSessionByID(e.stateDir, state.SessionID); err != nil { → if err := saveSessionState(e.stateDir, e.sessionID, state); err != nil {
func TestBootstrapOwnership_SO10_SkipThatFinishesEndsTheSession(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := &WorkflowState{SessionID: "managed", ProjectID: "project", Workflow: WorkflowBootstrap, Bootstrap: &BootstrapState{
		Active: true, Plan: &ServicePlan{}, CurrentStep: 2,
		Steps: []BootstrapStep{{Name: StepDiscover, Status: stepComplete}, {Name: StepProvision, Status: stepComplete}, {Name: StepClose, Status: stepInProgress}},
	}}
	if err := SaveSessionState(dir, "managed", state); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := RegisterSession(dir, SessionEntry{SessionID: "managed", Workflow: WorkflowBootstrap, ProjectID: "project"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	engine := NewMateEngine(dir, EnvContainer, nil)
	if _, err := engine.Resume("managed"); err != nil {
		t.Fatalf("resume: %v", err)
	}

	if _, err := engine.BootstrapSkip(StepClose, "managed-only project"); err != nil {
		t.Fatalf("skip close: %v", err)
	}

	sessions, err := ListSessions(dir)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, s := range sessions {
		if s.SessionID == "managed" {
			t.Fatalf("the bootstrap finished by its skip stays registered: %+v", s)
		}
	}
	if resp, err := engine.BootstrapComplete(t.Context(), StepClose, "again", nil); err != nil || resp.Message != "Bootstrap is already complete." {
		t.Fatalf("a later complete = %+v, %v; want the retained terminal progress", resp, err)
	}
}

// witness: internal/workflow/work_session.go | if earlier { → if false {
// witness: internal/workflow/work_session.go | return err == nil && begun.Before(created) → return err == nil && !begun.After(created)
func TestRecordDeployAttempt_SO11_AnEarlierTasksDeployDoesNotCountForThisOne(t *testing.T) {
	dir := t.TempDir()
	if err := WriteServiceMeta(dir, &ServiceMeta{Hostname: "appdev", Mode: topology.PlanModeDev, BootstrappedAt: "2026-12-20T10:00:00Z", BootstrapSession: "sess-1"}); err != nil {
		t.Fatal(err)
	}
	ws := NewWorkSession("p", "container", "the next task", []string{"appdev"})
	ws.CreatedAt = "2026-12-26T10:00:00Z"
	if err := SaveWorkSession(dir, ws); err != nil {
		t.Fatal(err)
	}
	record := func(began string) int {
		t.Helper()
		if err := RecordDeployAttempt(dir, "appdev", DeployAttempt{AttemptedAt: began, End: landed("", "2026-12-26T10:05:00Z")}); err != nil && !errors.Is(err, ErrBegunBeforeTask) {
			t.Fatal(err)
		}
		loaded, err := LoadWorkSession(dir, ws.PID)
		if err != nil {
			t.Fatal(err)
		}
		return len(loaded.Deploys["appdev"])
	}
	if got := record("2026-12-26T09:58:00Z"); got != 0 {
		t.Errorf("a deploy begun before the task counts for it: %d attempts", got)
	}
	if meta, err := ReadServiceMeta(dir, "appdev"); err != nil || meta.FirstDeployedAt == "" {
		t.Errorf("the landed deploy did not mark the service as deployed: %+v, %v", meta, err)
	}
	if got := record("2026-12-26T10:00:00Z"); got != 1 {
		t.Errorf("the task's own deploy left %d attempts, want 1", got)
	}
}

// witness: internal/workflow/deploy_intent_targets.go | sessionBuildHosts(h, ResolveAfterDeploy(target, snaps), → sessionBuildHosts(h, Resolve(target, snaps),
// witness: internal/workflow/deploy_intent_targets.go | roles[build.Hostname] != RoleOutOfScope → roles[host] != RoleOutOfScope
func TestWorkSession_SOTargets_CloseAndProgressRequireTheSameBuilds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		push    topology.GitPushState
		ready   string
		total   int
		pending []string
		closed  bool
		unread  bool
		left    bool
	}{
		{name: "configured push with Stage left out", push: topology.GitPushConfigured, ready: "appdev", total: 1, closed: true, left: true},
		{name: "configured push built Stage", push: topology.GitPushConfigured, ready: "appstage", total: 1, closed: true},
		{name: "configured push still needs Stage", push: topology.GitPushConfigured, ready: "appdev", total: 1, pending: []string{"appstage"}},
		{name: "direct delivery still needs Stage", push: topology.GitPushUnconfigured, ready: "appdev", total: 2, pending: []string{"appstage"}},
		{name: "unreadable delivery", ready: "appdev", unread: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			meta := &ServiceMeta{
				Hostname: "appdev", Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}},
				BootstrappedAt: "2026-10-14", CloseDeployMode: topology.CloseModeAuto, GitPushState: tc.push,
			}
			if err := WriteServiceMeta(dir, meta); err != nil {
				t.Fatal(err)
			}
			ws := &WorkSession{
				Services: []string{"appdev", "appstage"},
				Deploys:  map[string][]DeployAttempt{tc.ready: {{AttemptedAt: "t", End: landed("", "t")}}},
				Verifies: map[string][]VerifyAttempt{tc.ready: {{AttemptedAt: "t", PassedAt: "t", Passed: true}}},
			}
			if tc.left {
				ws.Roles = map[string]string{"appstage": RoleOutOfScope}
			}
			if tc.unread {
				ws.Services = []string{"appdev"}
				if err := os.WriteFile(filepath.Join(dir, "services", "broken.json"), []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			p := AutoCloseProgressOf(dir, ws)
			if tc.unread && p.Status != AutoCloseGated {
				t.Error("unreadable delivery did not block progress")
			}
			if p.Total != tc.total || p.Ready != tc.total-len(tc.pending) || !equalStringSlices(p.Pending, tc.pending) {
				t.Errorf("progress = %+v, want total %d, pending %v", p, tc.total, tc.pending)
			}
			if closed, _, _ := DeriveCloseState(dir, ws); closed != tc.closed {
				t.Errorf("closed = %t, want %t", closed, tc.closed)
			}
		})
	}
}
