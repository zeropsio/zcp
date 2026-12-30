package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/deployend"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// WorkflowWork is the registry workflow name for per-PID work sessions.
// Work sessions are ephemeral, PID-scoped artifacts recording an LLM task's
// deploy/verify history. Infrastructure workflows (bootstrap, recipe) live
// alongside a work session but in a different layer.
const WorkflowWork = "work"

const (
	workSessionDirName = "work"
	workSessionVersion = "1"
	workSessionMaxHist = 10

	// CloseReasonExplicit — LLM called action=close.
	CloseReasonExplicit = "explicit"
	// CloseReasonAutoComplete — all services deployed+verified.
	CloseReasonAutoComplete = "auto-complete"
	// CloseReasonAbandoned — orphan cleanup or reset.
	CloseReasonAbandoned = "abandoned"
)

// WorkSession records the lifecycle of one LLM task tied to a process.
// Stored at .zcp/state/work/{pid}.json. Never claimed across PID restart —
// dies with the process. Code work survives in git / filesystem.
type WorkSession struct {
	Version     string   `json:"version"`
	PID         int      `json:"pid"`
	StartTime   string   `json:"startTime,omitempty"` // (pid,startTime) identity — guards against a recycled PID inheriting this session
	ProjectID   string   `json:"projectId"`
	Environment string   `json:"environment"`
	Intent      string   `json:"intent"`
	Services    []string `json:"services"`
	// Roles is the per-service session role keyed by hostname. Absent / empty
	// → RoleRequired (so pre-RC-B sessions and the common case need no entry).
	// Only RoleRequired services gate auto-close (the completion denominator);
	// RoleDeferred / RoleOutOfScope services stay in Services — visible and
	// trackable, surfaced as reminders — but never block completion. This is
	// what makes "iterate dev only, leave staging as it is" expressible without
	// dropping the standard-pair stage half out of the session entirely.
	Roles          map[string]string          `json:"roles,omitempty"`
	CreatedAt      string                     `json:"createdAt"`
	LastActivityAt string                     `json:"lastActivityAt"`
	Deploys        map[string][]DeployAttempt `json:"deploys,omitempty"`
	Verifies       map[string][]VerifyAttempt `json:"verifies,omitempty"`
	ClosedAt       string                     `json:"closedAt,omitempty"`
	CloseReason    string                     `json:"closeReason,omitempty"`
}

// DeployAttempt is one deploy of a hostname that this task made or recorded.
type DeployAttempt struct {
	AttemptedAt string        `json:"attemptedAt"`
	Setup       string        `json:"setup,omitempty"`
	Strategy    string        `json:"strategy,omitempty"`
	End         deployend.End `json:"end"`
	// SHA is the commit of the deployed tree, "" when its source had no
	// repository (docs/spec-workflows.md §4.9).
	SHA string `json:"sha,omitempty"`
	// Dirty is true when uncommitted changes shipped on top of SHA.
	Dirty bool `json:"dirty,omitempty"`
}

// VerifyAttempt is one zerops_verify invocation for a hostname.
//
// FailureClass is populated when Passed=false and the failing check
// distinguishes the category (typically FailureClassVerify, occasionally
// FailureClassStart for service-not-running). Empty when the verify
// passed.
type VerifyAttempt struct {
	AttemptedAt  string                `json:"attemptedAt"`
	PassedAt     string                `json:"passedAt,omitempty"`
	Summary      string                `json:"summary,omitempty"`
	Passed       bool                  `json:"passed"`
	FailureClass topology.FailureClass `json:"failureClass,omitempty"`
}

// workSessionMu serializes work-session file updates within a single process.
// It is load-bearing, not belt-and-braces: the MCP go-sdk dispatches tool
// calls asynchronously (jsonrpc2.Async — see the engine.go concurrency note),
// so parallel tool_use in one turn lands on concurrent goroutines. This mutex
// is the in-process serialization; cross-process serialization is the registry
// flock (registry.go).
var workSessionMu sync.Mutex

// ErrHostnameOutOfScope is returned by Record{Deploy,Verify}Attempt when the
// hostname is not declared in ws.Services. Prevents silent pollution of
// ws.Deploys/ws.Verifies with entries that EvaluateAutoClose never reads —
// single-source-of-truth invariant (spec-work-session.md §7.5).
var ErrHostnameOutOfScope = errors.New("hostname is not in work session scope")

// ErrBegunBeforeTask is returned by RecordDeployAttempt for a deploy of a
// service of the task that began before the task opened.
var ErrBegunBeforeTask = errors.New("the deploy began before the open task")

// inScope reports whether hostname is declared in ws.Services.
func inScope(ws *WorkSession, hostname string) bool {
	return slices.Contains(ws.Services, hostname)
}

// inResolvedScope extends inScope across the pair seam: evidence is
// RECORDED at the resolved build target (the stage half of a dev-scoped
// pair — where the §6.1 build watch and the record-deploy bridge land),
// while the session SCOPE names the half the user talked about. The gate
// already evaluates ResolvedDeployTargets; without this, a dev-scoped
// pair session could never accumulate the evidence its own gate reads
// (deploys/verifies on the stage hostname bounced as out-of-scope).
func inResolvedScope(stateDir string, ws *WorkSession, hostname string) bool {
	if inScope(ws, hostname) {
		return true
	}
	meta, err := FindServiceMeta(stateDir, hostname)
	if err != nil || meta == nil {
		return false
	}
	return slices.ContainsFunc(meta.Hostnames(), func(h string) bool { return inScope(ws, h) })
}

// Session-scoped service roles (RC-B). The role refines what a *declared*
// service (ws.Services) means for completion. Absent / "" → RoleRequired.
const (
	// RoleRequired — the service must be deployed+verified for the session
	// to auto-complete. The default for every declared service.
	RoleRequired = "required"
	// RoleDeferred — the agent intends to handle this service later, not this
	// session. Excluded from the auto-close denominator; shown as a reminder.
	RoleDeferred = "deferred"
	// RoleOutOfScope — the user asked to leave this service untouched this
	// session (e.g. "leave staging as it is"). Excluded from the denominator;
	// shown as a reminder. The standard-pair stage half lands here when the
	// task is dev-only.
	RoleOutOfScope = "out-of-scope"
)

// RoleFor returns the session role for hostname, defaulting to RoleRequired
// when no explicit role is recorded (back-compat: pre-RC-B sessions have no
// Roles map, so every declared service is required, matching prior behavior).
func RoleFor(ws *WorkSession, hostname string) string {
	if ws == nil || ws.Roles == nil {
		return RoleRequired
	}
	if r := ws.Roles[hostname]; r != "" {
		return r
	}
	return RoleRequired
}

// RequiredServices returns the declared services whose role is RoleRequired —
// the completion denominator the auto-close gate, progress counts, and the
// Next-hint all key off. Deferred / out-of-scope services are filtered out
// (they remain in ws.Services for visibility). Order preserved.
func RequiredServices(ws *WorkSession) []string {
	if ws == nil {
		return nil
	}
	out := make([]string, 0, len(ws.Services))
	for _, h := range ws.Services {
		if RoleFor(ws, h) == RoleRequired {
			out = append(out, h)
		}
	}
	return out
}

// CurrentWorkSession returns the work session for the current PID, or nil
// if none exists. Errors other than not-found are returned as-is.
//
// Recycled-PID guard: a work file keyed by our PID whose recorded StartTime
// differs from ours belongs to a dead predecessor that happened to share the
// PID number — it is NOT our session, so treat it as absent. An empty
// StartTime (old file or unreadable creation time) trusts the bare PID.
func CurrentWorkSession(stateDir string) (*WorkSession, error) {
	ws, err := LoadWorkSession(stateDir, os.Getpid())
	if err != nil || ws == nil {
		return ws, err
	}
	// Bias-alive on an unreadable clock (mirrors isProcessAlive): treat the file
	// as foreign ONLY when our own start-time is readable AND differs. A transient
	// read failure (CurrentProcessStartTime()=="") must NOT discard our live
	// session — that would drop in-flight work and silently no-op Record* calls.
	if ws.StartTime != "" {
		if cur := CurrentProcessStartTime(); cur != "" && cur != ws.StartTime {
			return nil, nil //nolint:nilnil // not-our-session sentinel
		}
	}
	return ws, nil
}

// LoadWorkSession reads the per-PID work session from disk.
// Returns (nil, nil) when no file exists.
func LoadWorkSession(stateDir string, pid int) (*WorkSession, error) {
	if stateDir == "" {
		return nil, nil //nolint:nilnil // not-found sentinel
	}
	path := workSessionPath(stateDir, pid)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil //nolint:nilnil
		}
		return nil, fmt.Errorf("read work session: %w", err)
	}
	var ws WorkSession
	if err := json.Unmarshal(data, &ws); err != nil {
		// Surface as PlatformError so handleLifecycleStatus and any other
		// recovery surface can attach the canonical reset suggestion.
		// Recovery primitive (action="status") is the agent's only
		// re-orientation call after compaction; if it dies on a corrupt
		// file it must teach the next step itself.
		pe := platform.NewPlatformError(
			platform.ErrWorkSessionCorrupt,
			fmt.Sprintf("Work session file is corrupt: %v", err),
			`Discard the file and start fresh: zerops_workflow action="reset" workflow="develop". Code work survives in git/filesystem; only attempt history is lost.`,
		)
		pe.Diagnostic = fmt.Sprintf("path=%s; parser-detail=%v", path, err)
		return nil, pe
	}
	return &ws, nil
}

// SaveWorkSession atomically writes the work session to disk.
func SaveWorkSession(stateDir string, ws *WorkSession) error {
	if stateDir == "" {
		return fmt.Errorf("save work session: empty state dir")
	}
	if ws == nil {
		return fmt.Errorf("save work session: nil session")
	}
	ws.Version = workSessionVersion
	dir := filepath.Join(stateDir, workSessionDirName)
	return atomicWriteJSON(dir, ".work-*.tmp", workSessionPath(stateDir, ws.PID), ws)
}

// DeleteWorkSession removes the per-PID work session file. Idempotent.
func DeleteWorkSession(stateDir string, pid int) error {
	if stateDir == "" {
		return nil
	}
	path := workSessionPath(stateDir, pid)
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("delete work session: %w", err)
	}
	return nil
}

// NewWorkSession constructs a fresh work session for the current PID.
func NewWorkSession(projectID, environment, intent string, services []string) *WorkSession {
	now := time.Now().UTC().Format(time.RFC3339)
	return &WorkSession{
		Version:        workSessionVersion,
		PID:            os.Getpid(),
		StartTime:      CurrentProcessStartTime(),
		ProjectID:      projectID,
		Environment:    environment,
		Intent:         intent,
		Services:       append([]string(nil), services...),
		CreatedAt:      now,
		LastActivityAt: now,
		Deploys:        map[string][]DeployAttempt{},
		Verifies:       map[string][]VerifyAttempt{},
	}
}

// RecordDeployAttempt writes down one deploy of hostname in the current
// session, in the order the deploys began: an earlier one that ends last does
// not replace the end of a later one. Without a session it is a no-op.
// Returns ErrHostnameOutOfScope when hostname is not declared in ws.Services.
// An attempt begun before the session is an earlier task's: only the first
// deploy it lands is marked, and ErrBegunBeforeTask is returned.
func RecordDeployAttempt(stateDir, hostname string, attempt DeployAttempt) error {
	workSessionMu.Lock()
	defer workSessionMu.Unlock()

	ws, err := CurrentWorkSession(stateDir)
	if err != nil {
		return err
	}
	if ws == nil {
		return nil
	}
	earlier := begunBefore(ws, attempt.AttemptedAt)
	if earlier && attempt.End.Deployed() {
		_ = stampFirstDeployedAt(stateDir, hostname)
	}
	if !inResolvedScope(stateDir, ws, hostname) {
		return fmt.Errorf("%w: %q", ErrHostnameOutOfScope, hostname)
	}
	if earlier {
		return fmt.Errorf("%w (%s)", ErrBegunBeforeTask, ws.CreatedAt)
	}
	if ws.Deploys == nil {
		ws.Deploys = map[string][]DeployAttempt{}
	}
	deploys := ws.Deploys[hostname]
	// A version is built from one tree: an attempt that names no commit has
	// the one an earlier attempt named for the same version, and no other's.
	if version := attempt.End.Version(); attempt.SHA == "" && version != "" {
		for _, earlier := range slices.Backward(deploys) {
			if earlier.End.Version() == version && earlier.SHA != "" {
				attempt.SHA, attempt.Dirty = earlier.SHA, earlier.Dirty
				break
			}
		}
	}
	at := len(deploys)
	for at > 0 && begunAfter(deploys[at-1].AttemptedAt, attempt.AttemptedAt) {
		at--
	}
	deploys = slices.Insert(deploys, at, attempt)
	ws.Deploys[hostname] = deploys[max(0, len(deploys)-workSessionMaxHist):]
	ws.LastActivityAt = time.Now().UTC().Format(time.RFC3339)
	// Auto-complete is DERIVED at read time (DeriveCloseState), not stamped here —
	// so the gate can never desync from what's displayed (the old inline stamp +
	// MaybeFireAutoClose lazy-fire bug class). The session file stays open;
	// develop-closed-auto is computed from the gate.
	// Persistent deploy marker: once a deploy lands successfully, stamp the
	// meta so the fact survives session closure. Only the first successful
	// deploy stamps (idempotent). FindServiceMeta resolves both halves
	// of a container+standard dev/stage pair to the single meta file.
	if attempt.End.Deployed() {
		_ = stampFirstDeployedAt(stateDir, hostname)
	}
	return SaveWorkSession(stateDir, ws)
}

// OpenDeploy is the last deploy of hostname in ws whose end is not known yet.
// One before a deploy that made a version is no longer asked about; a refused
// one, of which nothing was built, hides none.
func OpenDeploy(ws *WorkSession, hostname string) (DeployAttempt, bool) {
	if ws == nil {
		return DeployAttempt{}, false
	}
	for _, attempt := range slices.Backward(ws.Deploys[hostname]) {
		if attempt.End.Open() {
			return attempt, true
		}
		if attempt.End.Version() != "" {
			break
		}
	}
	return DeployAttempt{}, false
}

// SettleDeploy writes how open, a deploy OpenDeploy answered, ended. A version
// that open did not name yet may be built from another commit than its own.
func SettleDeploy(stateDir, hostname string, open DeployAttempt, end deployend.End) error {
	workSessionMu.Lock()
	defer workSessionMu.Unlock()

	ws, err := CurrentWorkSession(stateDir)
	if err != nil || ws == nil {
		return err
	}
	for i := range slices.Backward(ws.Deploys[hostname]) {
		attempt := &ws.Deploys[hostname][i]
		if !attempt.End.Open() || attempt.AttemptedAt != open.AttemptedAt || attempt.End.Version() != open.End.Version() {
			continue
		}
		if attempt.End.Version() == "" && end.Version() != "" {
			attempt.SHA, attempt.Dirty = "", false
		}
		attempt.End = end
		if end.Deployed() {
			_ = stampFirstDeployedAt(stateDir, hostname)
		}
		ws.LastActivityAt = time.Now().UTC().Format(time.RFC3339)
		return SaveWorkSession(stateDir, ws)
	}
	return nil
}

// begunAfter is false when either time does not read.
func begunAfter(one, other string) bool {
	a, errA := time.Parse(time.RFC3339, one)
	b, errB := time.Parse(time.RFC3339, other)
	return errA == nil && errB == nil && a.After(b)
}

// begunBefore reports whether something begun at the time at precedes ws;
// false when either time does not read.
func begunBefore(ws *WorkSession, at string) bool {
	begun, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return false
	}
	created, err := time.Parse(time.RFC3339, ws.CreatedAt)
	return err == nil && begun.Before(created)
}

// stampFirstDeployedAt writes FirstDeployedAt on the meta for hostname if
// unset. Resolves hostname through FindServiceMeta so a stage-side
// deploy stamps the dev-keyed meta file (container+standard case).
// Best-effort: meta-less services (adopted without a local record) return
// nil without error — stamping a missing file is a no-op, not a bug.
func stampFirstDeployedAt(stateDir, hostname string) error {
	// Locked RMW: re-check FirstDeployedAt on the FRESH meta so the
	// idempotent first-stamp can't lost-update a concurrent orthogonal-field
	// write on the same pair (XCUT-1). A missing meta is a silent no-op
	// (meta-less services have nothing to stamp), matching the prior
	// meta==nil early-return. Safe to call while holding workSessionMu — the
	// .services.lock flock is a distinct lock, so no deadlock.
	err := UpdateServiceMeta(stateDir, hostname, func(m *ServiceMeta) error {
		if m.FirstDeployedAt != "" {
			return ErrSkipWrite
		}
		m.FirstDeployedAt = time.Now().UTC().Format(time.RFC3339)
		return nil
	})
	if errors.Is(err, ErrServiceMetaNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stamp first deployed: %w", err)
	}
	return nil
}

// RecordVerifyAttempt appends one verify attempt for a hostname. Triggers
// auto-close evaluation.
// Returns ErrHostnameOutOfScope when hostname is not declared in ws.Services.
//
// Under plan phase A.3 this no longer mutates ServiceMeta. "Deployed" is
// derived at envelope build time from platform.Status and the session's
// own deploy attempts; a persistent FirstDeployedAt flag turned into a
// cross-boundary write from session state into bootstrap state and stuck
// adopted services at "never deployed" forever.
func RecordVerifyAttempt(stateDir, hostname string, attempt VerifyAttempt) error {
	workSessionMu.Lock()
	defer workSessionMu.Unlock()

	ws, err := CurrentWorkSession(stateDir)
	if err != nil {
		return err
	}
	if ws == nil {
		return nil
	}
	if !inResolvedScope(stateDir, ws, hostname) {
		return fmt.Errorf("%w: %q", ErrHostnameOutOfScope, hostname)
	}
	if ws.Verifies == nil {
		ws.Verifies = map[string][]VerifyAttempt{}
	}
	ws.Verifies[hostname] = append(ws.Verifies[hostname], attempt)
	if len(ws.Verifies[hostname]) > workSessionMaxHist {
		ws.Verifies[hostname] = ws.Verifies[hostname][len(ws.Verifies[hostname])-workSessionMaxHist:]
	}
	ws.LastActivityAt = time.Now().UTC().Format(time.RFC3339)
	// Auto-complete is DERIVED, not stamped here (see RecordDeployAttempt).
	return SaveWorkSession(stateDir, ws)
}

// TouchWorkSession updates LastActivityAt without recording a deploy/verify.
// Used by tools that are activity-worthy but not lifecycle events (mount).
func TouchWorkSession(stateDir string) error {
	workSessionMu.Lock()
	defer workSessionMu.Unlock()

	ws, err := CurrentWorkSession(stateDir)
	if err != nil || ws == nil {
		return err
	}
	ws.LastActivityAt = time.Now().UTC().Format(time.RFC3339)
	return SaveWorkSession(stateDir, ws)
}

// HasSuccessfulDeployFor reports whether ws recorded a deploy of hostname that
// went up. Envelope derivation decides Deployed by it.
func HasSuccessfulDeployFor(ws *WorkSession, hostname string) bool {
	if ws == nil || hostname == "" {
		return false
	}
	for _, a := range ws.Deploys[hostname] {
		if a.End.Deployed() {
			return true
		}
	}
	return false
}

// EvaluateAutoClose returns true when every service in scope has at least
// one succeeded deploy + one passed verify AND every service in scope has a
// CloseDeployMode that participates in auto-close (auto only; the legacy
// git-push value folds to auto at meta-parse — see foldLegacyCloseMode).
// Manual / unset close-modes block auto-close entirely — the workflow
// stays open until the agent calls action=close explicitly. Empty scope
// → false.
//
// Gate added by deploy-strategy decomposition Phase 6 (per plan §3.3
// interaction matrix + §4 F1 decision). stateDir threads through so the
// gate can read meta.CloseDeployMode for each in-scope service.
func EvaluateAutoClose(stateDir string, ws *WorkSession) bool {
	if ws == nil || len(ws.Services) == 0 {
		return false
	}
	if !autoCloseGateOpen(stateDir, ws) {
		return false
	}
	targets := ResolvedDeployTargets(stateDir, ws)
	if len(targets) == 0 {
		return false
	}
	for _, h := range targets {
		if !serviceAutoCloseReady(ws, h) {
			return false
		}
	}
	return true
}

// DeriveCloseState resolves the unified close state of a work session. A
// PERSISTED close (explicit / iteration-cap, or a back-compat auto-complete
// stamped by an older binary) takes its stored ClosedAt+CloseReason. Otherwise
// auto-complete is DERIVED from the gate (EvaluateAutoClose: every declared
// service deployed+verified, every in-scope close-mode auto) — never stamped, so
// the gate cannot desync from what's displayed (the lazy-fire bug class the old
// MaybeFireAutoClose introduced). The derived completion time is LastActivityAt
// (the last deploy/verify that completed the gate): a STABLE value, so the
// envelope stays byte-deterministic for compaction recovery. Returns
// closed=false when the session is genuinely still active. The single source
// of close state — every consumer (phase, summary, response annotation) calls
// it so they never disagree.
// IsOpen reports whether ws is an active work session the agent is still
// working in — NOT explicitly closed and NOT derived auto-complete. Under
// pure-derive an auto-completed session keeps ClosedAt=="" on disk (the close
// state is computed, never stamped), so callers MUST use this predicate instead
// of a raw `ws.ClosedAt == ""` read — the raw read treats a done session as
// open and stuck-loops the agent on close+start-next. A nil ws is not open.
// (An explicitly-closed session is already absent: the close action DELETES the
// file, so CurrentWorkSession returns nil.)
func IsOpen(stateDir string, ws *WorkSession) bool {
	if ws == nil {
		return false
	}
	closed, _, _ := DeriveCloseState(stateDir, ws)
	return !closed
}

func DeriveCloseState(stateDir string, ws *WorkSession) (closed bool, closedAt, reason string) {
	if ws == nil {
		return false, "", ""
	}
	if ws.ClosedAt != "" {
		return true, ws.ClosedAt, ws.CloseReason
	}
	if EvaluateAutoClose(stateDir, ws) {
		return true, ws.LastActivityAt, CloseReasonAutoComplete
	}
	return false, "", ""
}

// autoCloseGateOpen returns false when any in-scope service has
// CloseDeployMode ∈ {manual, unset} (or empty — pre-Phase-2 metas without
// a migrated value). Missing metas pass through (no gate); legacy
// adopted-without-meta services keep the pre-decomposition auto-close
// behavior. Shared by EvaluateAutoClose and AutoCloseProgressOf.
func autoCloseGateOpen(stateDir string, ws *WorkSession) bool {
	if stateDir == "" {
		return true
	}
	metas, err := ListServiceMetas(stateDir)
	if err != nil {
		return false
	}
	idx := ManagedRuntimeIndex(metas)
	// RC-B: only RoleRequired services participate in the close-mode gate — a
	// deferred / out-of-scope service with unset close-mode must not block the
	// session the agent declared dev-only.
	for _, h := range RequiredServices(ws) {
		m := idx[h]
		if m == nil {
			continue
		}
		if m.CloseDeployMode != topology.CloseModeAuto {
			return false
		}
	}
	return true
}

// AutoCloseStatus names the auto-close participation state of a work session.
// It replaces the earlier `enabled bool`, which read as "feature broken" to the
// agent when a DELIBERATELY manual-close session reported enabled:false (a
// Wave-finding: the agent saw the toggle off and treated it as an error). The
// state is NAMED — active / gated / none — so the agent reads intent, not a
// bare false. R5 Rule 3a.
type AutoCloseStatus string

const (
	// AutoCloseActive — every required in-scope service participates (close-mode
	// auto); the session advances toward auto-close as deploys + verifies land.
	AutoCloseActive AutoCloseStatus = "active"
	// AutoCloseGated — at least one required in-scope service has a manual/unset
	// close-mode, so auto-close will not fire; Reason names the blocked services.
	AutoCloseGated AutoCloseStatus = "gated"
	// AutoCloseNone — no in-scope target to auto-close (empty scope); auto-close
	// is not applicable rather than active or blocked.
	AutoCloseNone AutoCloseStatus = "none"
)

// AutoCloseProgress summarises how many services in scope have crossed the
// auto-close threshold and names the ones still pending. Surfaced to the
// agent in side-effect responses (verify, deploy) so the work session is
// observably advancing — the fizzy log shows that without this the agent
// defaulted to curl because verify's tracking purpose wasn't visible.
//
// Status is `gated` when at least one required in-scope service has
// CloseDeployMode ∈ {manual, unset, ""}; Reason names the blocked services so
// the agent sees why the workflow won't auto-close. Deploy-decomp Phase 6 +
// R5 Rule 3a (bool→enum).
type AutoCloseProgress struct {
	SessionID string          `json:"sessionId"`
	Ready     int             `json:"ready"`
	Total     int             `json:"total"`
	Pending   []string        `json:"pending,omitempty"`
	Status    AutoCloseStatus `json:"autoCloseStatus"`
	Reason    string          `json:"reason,omitempty"`
}

// AutoCloseProgressOf computes the progress snapshot from an already-loaded
// WorkSession. Callers that already hold the struct (e.g. after
// RecordDeployAttempt returned the mutated session) use this to avoid a
// duplicate disk read. stateDir is used to read service metas for the
// CloseDeployMode gate (Phase 6 of the deploy-strategy decomposition).
func AutoCloseProgressOf(stateDir string, ws *WorkSession) *AutoCloseProgress {
	if ws == nil {
		return nil
	}
	targets := ResolvedDeployTargets(stateDir, ws)
	progress := &AutoCloseProgress{
		SessionID: workSessionID(ws.PID),
		Total:     len(targets),
		Status:    AutoCloseActive,
	}
	if len(targets) == 0 {
		progress.Status = AutoCloseNone
	}
	for _, h := range targets {
		if serviceAutoCloseReady(ws, h) {
			progress.Ready++
			continue
		}
		progress.Pending = append(progress.Pending, h)
	}
	// CloseDeployMode gate — auto-close fires only when every in-scope
	// service participates (auto close-mode). Compute
	// blocked-host list explicitly so the Reason string names the
	// offending services.
	if stateDir != "" {
		metas, err := ListServiceMetas(stateDir)
		if err != nil {
			progress.Status = AutoCloseGated
			progress.Reason = "Could not read service records to determine the build targets. Check workflow status again."
		} else {
			idx := ManagedRuntimeIndex(metas)
			var blocked []string
			// RC-B: only required services can block — match the gate.
			for _, h := range RequiredServices(ws) {
				m := idx[h]
				if m == nil {
					continue
				}
				if m.CloseDeployMode != topology.CloseModeAuto {
					blocked = append(blocked, h)
				}
			}
			if len(blocked) > 0 {
				progress.Status = AutoCloseGated
				progress.Reason = fmt.Sprintf("auto-close gated by close-mode: %s. Set close-mode via %s, or close explicitly via action=\"close\".", strings.Join(blocked, ", "), CloseModeCallExample(blocked))
			}
		}
	}
	return progress
}

// serviceAutoCloseReady is the per-host gate used by both EvaluateAutoClose
// (boolean all-green) and AutoCloseProgressFor (counts + pending list).
// Extracted to keep the two paths reading off the same definition of "ready".
func serviceAutoCloseReady(ws *WorkSession, host string) bool {
	deploys := ws.Deploys[host]
	if len(deploys) == 0 || !deploys[len(deploys)-1].End.Deployed() {
		return false
	}
	verifies := ws.Verifies[host]
	if len(verifies) == 0 || !verifies[len(verifies)-1].Passed {
		return false
	}
	// The passing verify must not predate the latest successful deploy — a
	// later deploy replaced the container, so the prior PASS is stale and the
	// service is not verified-as-running (B3/F60). Project to the envelope
	// currency so the ordering rule has one owner (staleVerify).
	if staleVerify(deployAttemptsToInfo(deploys), verifyAttemptsToInfo(verifies)) {
		return false
	}
	return true
}

// CleanStaleWorkSessions scans .zcp/state/work/ for files belonging to dead
// PIDs and removes them, also unregistering their registry entries.
// Intended to run at Engine boot.
func CleanStaleWorkSessions(stateDir string) {
	if stateDir == "" {
		return
	}
	dir := filepath.Join(stateDir, workSessionDirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		pidStr := strings.TrimSuffix(entry.Name(), ".json")
		pid, parseErr := strconv.Atoi(pidStr)
		if parseErr != nil {
			continue
		}
		// (pid,startTime) liveness: load the session to recover its recorded
		// start-time. A corrupt/unreadable file is left in place (not pruned) —
		// the recovery surface (action="status") teaches the reset. An empty
		// StartTime (legacy file) falls back to bare-PID liveness.
		ws, loadErr := LoadWorkSession(stateDir, pid)
		if loadErr != nil {
			continue
		}
		recordedStart := ""
		if ws != nil {
			recordedStart = ws.StartTime
		}
		if isProcessAlive(pid, recordedStart) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, entry.Name()))
		_ = UnregisterSession(stateDir, workSessionID(pid))
	}
}

// WorkSessionID returns the registry session ID for a work session.
// Format: "work-{pid}". Stable so registry lookup works across calls.
func WorkSessionID(pid int) string {
	return workSessionID(pid)
}

func workSessionID(pid int) string {
	return "work-" + strconv.Itoa(pid)
}

func workSessionPath(stateDir string, pid int) string {
	return filepath.Join(stateDir, workSessionDirName, strconv.Itoa(pid)+".json")
}

// MigrateRemoveLegacyWorkState deletes pre-WorkSession artifacts:
//   - .zcp/state/active_session file
//   - .zcp/state/develop/ directory (DevelopMarker files)
//
// Idempotent, best-effort. Called from NewEngine at startup.
func MigrateRemoveLegacyWorkState(stateDir string) {
	if stateDir == "" {
		return
	}
	_ = os.Remove(filepath.Join(stateDir, "active_session"))
	_ = os.RemoveAll(filepath.Join(stateDir, "develop"))
}
