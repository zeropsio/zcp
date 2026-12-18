package workflow

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/knowledge"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
)

// Engine orchestrates the workflow lifecycle.
//
// Concurrency model: zcp runs as a STDIO subprocess of a single Claude
// Code instance, so each Engine has exactly one client. Multiple Claude
// Code instances run separate zcp subprocesses with separate Engines;
// cross-process serialization on the state directory is provided by the
// registry flock in registry.go. Within a single process, the
// MCP go-sdk dispatches tool calls asynchronously (jsonrpc2.Async), so
// parallel tool_use blocks in one LLM turn land on concurrent goroutines
// — but the LLM serializes its own calls and the realistic race damage
// is a stale read that the next call corrects. The only operation that
// genuinely crashes Go on concurrent access is map read/write, so
// knowledgeCache uses sync.Map. Session state is load-mutate-save via
// atomic rename; torn reads are not possible and the worst concurrent-
// write outcome is a superseded state file that `reset` clears.
//
// Immutable fields (stateDir, environment, mate, knowledge, recipeCorpus) are
// set in NewEngine and never mutated afterwards.
type Engine struct {
	stateDir       string
	sessionID      string
	completedState *WorkflowState // holds final state after session file is cleaned up
	environment    Environment
	mate           bool
	knowledge      knowledge.Provider
	// knowledgeCache caches zerops_knowledge query results for the session
	// lifetime. sync.Map because concurrent map read+write would panic the
	// runtime; the other Engine fields tolerate the rare parallel tool_use
	// race without corruption.
	knowledgeCache sync.Map
	// repoConfigFiles holds, per dev hostname, the root config file name its
	// repo kept at the latest read ("" when it has none). sync.Map for the
	// same reason as knowledgeCache.
	repoConfigFiles sync.Map
	// recipeCorpus drives BootstrapRoute selection when intent matches a
	// viable recipe. Populated when NewEngine receives a concrete
	// *knowledge.Store (production); nil for test engines using only a
	// Provider mock — those stay on the classic route.
	recipeCorpus *StoreRecipeCorpus
}

// NewEngine creates an engine for a standalone environment.
func NewEngine(baseDir string, env Environment, kp knowledge.Provider) *Engine {
	return newEngine(baseDir, env, kp, false)
}

// NewMateEngine creates an engine whose bootstrap sessions belong to conversations.
func NewMateEngine(baseDir string, env Environment, kp knowledge.Provider) *Engine {
	return newEngine(baseDir, env, kp, true)
}

func newEngine(baseDir string, env Environment, kp knowledge.Provider, mate bool) *Engine {
	e := &Engine{
		stateDir:    baseDir,
		environment: env,
		knowledge:   kp,
		mate:        mate,
	}
	if store, ok := kp.(*knowledge.Store); ok {
		e.recipeCorpus = NewStoreRecipeCorpus(store)
	}

	MigrateRemoveLegacyWorkState(baseDir)
	CleanStaleWorkSessions(baseDir)

	// A Mate launch does not identify the conversation. Only a standalone
	// engine can safely recover its single interrupted bootstrap at startup.
	if !mate {
		sessions, _ := ListSessions(baseDir)
		var candidates []SessionEntry
		for _, s := range sessions {
			if s.Workflow == WorkflowBootstrap && s.PID != os.Getpid() && !isProcessAlive(s.PID, s.StartTime) {
				candidates = append(candidates, s)
			}
		}
		if len(candidates) == 1 {
			c := candidates[0]
			if state, err := LoadSessionByID(baseDir, c.SessionID); err == nil {
				if err := e.claimSession(c.SessionID, state); err == nil {
					fmt.Fprintf(os.Stderr, "zcp: auto-recovered session %s from previous process\n", c.SessionID)
				}
			}
		}
	}
	return e
}

// setSessionID updates the in-memory session reference.
// Registry is the persistent source of session ownership (see InitSessionAtomic).
func (e *Engine) setSessionID(id string) {
	e.sessionID = id
}

// clearSessionID clears the in-memory session reference.
func (e *Engine) clearSessionID() {
	e.sessionID = ""
	e.knowledgeCache = sync.Map{}
}

// GetKnowledgeCache returns a cached knowledge result, or (nil, false) if absent.
func (e *Engine) GetKnowledgeCache(key string) (any, bool) {
	if e == nil {
		return nil, false
	}
	return e.knowledgeCache.Load(key)
}

// SetKnowledgeCache stores a knowledge result in the session-level cache.
func (e *Engine) SetKnowledgeCache(key string, value any) {
	if e == nil {
		return
	}
	e.knowledgeCache.Store(key, value)
}

// RecordRepoConfigFile notes the root config file the repo of dev service
// host keeps, as the latest read of it found it ("" when it has none).
func (e *Engine) RecordRepoConfigFile(host, file string) {
	if e == nil {
		return
	}
	e.repoConfigFiles.Store(host, file)
}

// RepoConfigFile is the config file name every repo read so far that has
// one keeps; "" when none has one or two repos name theirs differently. A
// repo without a config file names none, so it never outvotes one that has.
func (e *Engine) RepoConfigFile() string {
	if e == nil {
		return ""
	}
	common, agree := "", true
	e.repoConfigFiles.Range(func(_, value any) bool {
		file, _ := value.(string)
		switch {
		case file == "" || file == common:
		case common == "":
			common = file
		default:
			agree = false
			return false
		}
		return true
	})
	if !agree {
		return ""
	}
	return common
}

// claimSession serializes claiming with pruning and other claims.
func (e *Engine) claimSession(sessionID string, state *WorkflowState) error {
	err := withRegistryLock(e.stateDir, func(reg *Registry) (*Registry, error) {
		found := false
		for _, entry := range reg.Sessions {
			if entry.SessionID == sessionID {
				found = true
				if isProcessAlive(entry.PID, entry.StartTime) {
					return reg, fmt.Errorf("session %s still active (PID %d)", sessionID, entry.PID)
				}
				break
			}
		}
		if !found {
			return reg, fmt.Errorf("session %s is no longer registered", sessionID)
		}
		state.PID = os.Getpid()
		state.StartTime = CurrentProcessStartTime()
		state.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		if err := saveSessionState(e.stateDir, sessionID, state); err != nil {
			return reg, fmt.Errorf("save claimed session: %w", err)
		}
		for i := range reg.Sessions {
			if reg.Sessions[i].SessionID == sessionID {
				reg.Sessions[i].PID = state.PID
				reg.Sessions[i].StartTime = state.StartTime
				reg.Sessions[i].UpdatedAt = state.UpdatedAt
				break
			}
		}
		return reg, nil
	})
	if err != nil {
		return fmt.Errorf("claim session: %w", err)
	}
	e.setSessionID(sessionID)
	return nil
}

// Environment returns the detected execution environment.
func (e *Engine) Environment() Environment {
	return e.environment
}

// Start creates a new workflow session with auto-reset, exclusivity, and registry refresh.
func (e *Engine) Start(projectID, workflowName, intent string) (*WorkflowState, error) {
	if e.sessionID != "" {
		if existing, err := LoadSessionByID(e.stateDir, e.sessionID); err == nil {
			bootstrapDone := existing.Bootstrap != nil && !existing.Bootstrap.Active
			if bootstrapDone {
				if err := ResetSessionByID(e.stateDir, e.sessionID); err != nil {
					return nil, fmt.Errorf("start auto-reset: %w", err)
				}
				e.clearSessionID()
			} else {
				return nil, fmt.Errorf("start: active session %s, reset first", e.sessionID)
			}
		}
	}

	state, err := InitSessionAtomic(e.stateDir, projectID, workflowName, intent, e.mate)
	if err != nil {
		return nil, fmt.Errorf("start: %w", err)
	}
	e.setSessionID(state.SessionID)
	e.completedState = nil
	return state, nil
}

// Reset clears the current session and removes incomplete ServiceMetas
// left by the abandoned session. This prevents bootstrap limbo where
// provisioned-but-not-completed services linger as orphaned metas.
func (e *Engine) Reset() error {
	e.completedState = nil
	if e.sessionID == "" {
		return nil
	}
	sessionID := e.sessionID
	err := ResetSessionByID(e.stateDir, sessionID)
	e.clearSessionID()
	if err != nil {
		return fmt.Errorf("reset session: %w", err)
	}
	cleanIncompleteMetasForSession(e.stateDir, sessionID)
	return nil
}

// Iterate resets bootstrap steps and increments the counter.
// When the iteration cap is reached, any active work session is closed with
// CloseReasonIterationCap so the LLM stops retrying and surfaces the failure
// to the user (3-tier STOP ladder at iteration 5).
func (e *Engine) Iterate() (*WorkflowState, error) {
	state, err := e.loadState()
	if err != nil {
		return nil, fmt.Errorf("iterate: %w", err)
	}
	if state.Iteration >= maxIterations() {
		closeWorkSessionOnCap(e.stateDir)
		return nil, fmt.Errorf("iterate: max iterations reached (%d), reset session to continue", maxIterations())
	}
	return IterateSession(e.stateDir, e.sessionID)
}

// closeWorkSessionOnCap closes the current-PID work session with
// CloseReasonIterationCap. Idempotent and best-effort: errors are swallowed
// because the cap signal itself is already being returned to the caller.
func closeWorkSessionOnCap(stateDir string) {
	ws, err := CurrentWorkSession(stateDir)
	if err != nil || ws == nil || ws.ClosedAt != "" {
		return
	}
	ws.ClosedAt = time.Now().UTC().Format(time.RFC3339)
	ws.CloseReason = CloseReasonIterationCap
	_ = SaveWorkSession(stateDir, ws)
}

// HasActiveSession returns true if this engine has an active session.
func (e *Engine) HasActiveSession() bool {
	return e.sessionID != ""
}

// GetState returns the current workflow state.
func (e *Engine) GetState() (*WorkflowState, error) {
	return e.loadState()
}

// SessionID returns the current session ID.
func (e *Engine) SessionID() string {
	return e.sessionID
}

// StateDir returns the engine's state directory path.
func (e *Engine) StateDir() string {
	return e.stateDir
}

// ListActiveSessions returns all active sessions from the registry.
// Registry access is synchronized via flock inside ListSessions; the
// Engine holds no in-memory state for this operation.
func (e *Engine) ListActiveSessions() ([]SessionEntry, error) {
	return ListSessions(e.stateDir)
}

// BootstrapDiscover inspects project state and returns the ranked list of
// route options without creating a session. The LLM then picks one by calling
// BootstrapStart with the chosen route (and recipe slug, when applicable).
//
// Options are ordered resume > adopt > recipe (top MaxRecipeOptions ≥
// MinRecipeConfidence) > classic. Classic is always last so the LLM can
// force a manual plan even when another route would auto-score higher.
//
// `existing` comes from the caller (the tool layer holds the platform
// client); metas are read from stateDir.
func (e *Engine) BootstrapDiscover(projectID, intent string, existing []platform.ServiceStack, self runtime.Info) (*BootstrapDiscoveryResponse, error) {
	metas, err := ListServiceMetas(e.stateDir)
	if err != nil {
		return nil, fmt.Errorf("bootstrap discover: list metas: %w", err)
	}
	// A part a Mate plans is born pooled by the classic route (docs/spec-mate.md
	// §2.8b B-9); a recipe import would give it an unpooled dev/stage pair.
	var recipes RecipeCorpus
	if e.recipeCorpus != nil && !e.mate {
		recipes = e.recipeCorpus
	}
	options, err := BuildBootstrapRouteOptions(context.Background(), intent, existing, metas, recipes, self)
	if err != nil {
		return nil, fmt.Errorf("bootstrap discover: %w", err)
	}
	return &BootstrapDiscoveryResponse{
		Kind:         BootstrapKindRouteMenu,
		Intent:       intent,
		ProjectID:    projectID,
		RouteOptions: options,
		Message:      buildDiscoveryMessage(options),
	}, nil
}

// BootstrapStart commits a bootstrap session with classic route (manual
// plan, no preselection). Thin wrapper around BootstrapStartWithRoute so
// callers that don't care about route explicit-ness (most tests, simple
// drivers) stay terse.
func (e *Engine) BootstrapStart(projectID, intent string) (*BootstrapResponse, error) {
	return e.BootstrapStartWithRoute(projectID, intent, "", "")
}

// BootstrapStartWithRoute creates a new session with bootstrap state and
// commits the chosen route. Called after BootstrapDiscover — the LLM picks
// a route from the discovery response and submits it here.
//
// Route semantics:
//   - classic  — manual plan, no preselection. Empty string is accepted as
//     classic so the zero-value path produces a sane default.
//   - recipe   — recipeSlug MUST be set; the engine resolves the import YAML
//     via the recipe corpus and pre-populates RecipeMatch on state.
//   - adopt    — existing runtime services are flagged for adoption; the
//     discover step's plan is expected to mirror them.
//   - resume   — not handled here; callers detect resume at the tool layer
//     and dispatch to engine.Resume with the session ID from discovery.
func (e *Engine) BootstrapStartWithRoute(projectID, intent string, route BootstrapRoute, recipeSlug string) (*BootstrapResponse, error) {
	switch route {
	case "", BootstrapRouteClassic, BootstrapRouteAdopt, BootstrapRouteRecipe:
		// Accepted.
	case BootstrapRouteResume:
		return nil, fmt.Errorf("bootstrap start: route=resume must be dispatched to engine.Resume, not BootstrapStart")
	default:
		return nil, fmt.Errorf("bootstrap start: unknown route %q (want adopt, recipe, classic, or resume)", route)
	}

	if route == BootstrapRouteRecipe && strings.TrimSpace(recipeSlug) == "" {
		return nil, fmt.Errorf("bootstrap start: route=recipe requires recipeSlug")
	}
	if route != BootstrapRouteRecipe && recipeSlug != "" {
		return nil, fmt.Errorf("bootstrap start: recipeSlug set for non-recipe route %q", route)
	}

	// Resolve recipe slug BEFORE creating a session. Corpus lookup can fail
	// on typos or retired slugs — failing fast here avoids leaving an orphan
	// session behind. Everything else validated above is pure arg-shape; the
	// only I/O-ish step is this lookup.
	var preloadedMatch *RecipeMatch
	if route == BootstrapRouteRecipe {
		match, resolveErr := e.resolveRecipeMatch(recipeSlug)
		if resolveErr != nil {
			return nil, fmt.Errorf("bootstrap start: %w", resolveErr)
		}
		preloadedMatch = match
	}

	state, err := e.Start(projectID, WorkflowBootstrap, intent)
	if err != nil {
		return nil, fmt.Errorf("bootstrap start: %w", err)
	}

	bs := NewBootstrapState()
	bs.Steps[0].Status = stepInProgress

	switch route {
	case BootstrapRouteRecipe:
		bs.Route = BootstrapRouteRecipe
		bs.RecipeMatch = preloadedMatch
	case BootstrapRouteAdopt:
		bs.Route = BootstrapRouteAdopt
	case BootstrapRouteClassic, BootstrapRouteResume:
		// Classic leaves bs.Route unset — matches prior behaviour
		// (downstream treats missing route as classic). Resume cannot
		// reach this switch: BootstrapStartWithRoute rejects it earlier.
	}

	state.Bootstrap = bs

	if err := saveSessionState(e.stateDir, e.sessionID, state); err != nil {
		return nil, fmt.Errorf("bootstrap start save: %w", err)
	}
	return bs.BuildResponse(state.SessionID, intent, state.Iteration, e.environment), nil
}

// resolveRecipeMatch looks up the canonical import YAML for the slug the LLM
// picked. Returns error when the slug is unknown — guards against typos or
// stale LLM context pointing at a retired recipe.
func (e *Engine) resolveRecipeMatch(slug string) (*RecipeMatch, error) {
	if e.mate {
		return nil, fmt.Errorf("recipe route unavailable in a Mate: a part a Mate plans is born pooled, so plan it with route=classic and the runtime type it needs")
	}
	if e.recipeCorpus == nil {
		return nil, fmt.Errorf("recipe route unavailable: recipe corpus not configured")
	}
	cand := e.recipeCorpus.LookupRecipe(slug)
	if cand == nil {
		return nil, fmt.Errorf("recipe route: unknown slug %q", slug)
	}
	mode, _ := InferRecipeShape(cand.ImportYAML)
	return &RecipeMatch{
		Slug:        slug,
		Title:       cand.Title,
		Description: cand.Description,
		Confidence:  1.0, // LLM picked explicitly — no longer a score
		ImportYAML:  cand.ImportYAML,
		Mode:        mode,
		GUISlug:     cand.GUISlug,
	}, nil
}

// buildDiscoveryMessage is the human-readable summary included in the
// discovery response. Enumerates options inline so a client without atom
// rendering still gets an intelligible payload. Leads with the two-call
// pattern (kind="route-menu" now → re-call start with route to get
// kind="session-active") because eval retros showed agents misreading the
// first response as a successful start when no SessionID came back.
func buildDiscoveryMessage(options []BootstrapRouteOption) string {
	var sb strings.Builder
	sb.WriteString(`This is the route-menu phase (kind="route-menu") — NO session is open yet. Pick one option and call `)
	sb.WriteString(`zerops_workflow action="start" workflow="bootstrap" route="<route>"`)
	sb.WriteString(" again to commit the route and open the session (kind=\"session-active\"). ")
	sb.WriteString("Recipe requires `recipeSlug`; resume requires existing session via `action=\"resume\"`.\n\nOptions:\n")
	for i, opt := range options {
		fmt.Fprintf(&sb, "  %d. route=%q", i+1, string(opt.Route))
		if opt.RecipeSlug != "" {
			fmt.Fprintf(&sb, " recipeSlug=%q fit=%q", opt.RecipeSlug, string(opt.Fit))
		}
		sb.WriteString(" — ")
		sb.WriteString(opt.Why)
		if len(opt.Collisions) > 0 {
			fmt.Fprintf(&sb, " [hostname collisions: %s]", strings.Join(opt.Collisions, ", "))
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

// CompletedBootstrap returns the response for a bootstrap the engine has finished.
func (e *Engine) CompletedBootstrap() *BootstrapResponse {
	state, err := e.loadState()
	if err != nil {
		return nil
	}
	return e.completedBootstrapResponse(state)
}

func (e *Engine) completedBootstrapResponse(state *WorkflowState) *BootstrapResponse {
	if state.Bootstrap == nil || state.Bootstrap.Active {
		return nil
	}
	resp := state.Bootstrap.BuildResponse(state.SessionID, state.Intent, state.Iteration, e.environment)
	resp.Message = "Bootstrap is already complete."
	return resp
}

// BootstrapComplete completes the current step and advances to the next.
// Step advancement depends on checker results, not attestation content.
// If checker is nil or passes, step advances. If checker fails, step stays
// and the agent receives the failure details to fix and retry.
//
// The checker may call back into Engine methods (e.g. StoreDiscoveredEnvVars
// during provision); that's safe because Engine holds no mutex. State
// mutations after the checker pick up any writes the checker made via the
// on-disk session file reload pattern used elsewhere in this package.
func (e *Engine) BootstrapComplete(ctx context.Context, stepName string, attestation string, checker StepChecker) (*BootstrapResponse, error) {
	state, err := e.loadState()
	if err != nil {
		return nil, fmt.Errorf("bootstrap complete: %w", err)
	}
	if resp := e.completedBootstrapResponse(state); resp != nil {
		return resp, nil
	}
	if state.Bootstrap == nil {
		return nil, fmt.Errorf("bootstrap complete: bootstrap not active")
	}

	// Defense-in-depth: non-discover steps require a plan from the discover step.
	if stepName != StepDiscover && state.Bootstrap.Plan == nil {
		return nil, fmt.Errorf("bootstrap complete: step %q requires plan from discover step", stepName)
	}

	var checkResult *StepCheckResult
	if checker != nil {
		result, checkErr := checker(ctx, state.Bootstrap.Plan, state.Bootstrap)
		if checkErr != nil {
			return nil, fmt.Errorf("step check: %w", checkErr)
		}
		if result != nil && !result.Passed {
			// Reload: checker may have persisted discovered env vars.
			state, err = e.loadState()
			if err != nil {
				return nil, fmt.Errorf("bootstrap complete reload: %w", err)
			}
			resp := state.Bootstrap.BuildResponse(state.SessionID, state.Intent, state.Iteration, e.environment)
			resp.CheckResult = result
			resp.Message = fmt.Sprintf("Step %q: %s — fix issues and retry", stepName, result.Summary)
			return resp, nil
		}
		checkResult = result

		// Reload after successful check — checker may have persisted env vars.
		state, err = e.loadState()
		if err != nil {
			return nil, fmt.Errorf("bootstrap complete reload: %w", err)
		}
	}

	if err := state.Bootstrap.CompleteStep(stepName, attestation); err != nil {
		return nil, fmt.Errorf("bootstrap complete: %w", err)
	}

	// Write partial metas after provision (no BootstrappedAt = incomplete).
	if stepName == StepProvision {
		e.writeProvisionMetas(state)

		// Fast path: pure adoption plans (all isExisting + all EXISTS deps)
		// skip the administrative close step — adopted services already carry
		// complete metas, so there's nothing left to administratively transition.
		if state.Bootstrap.Plan != nil && state.Bootstrap.Plan.IsAllExisting() {
			if err := state.Bootstrap.SkipStep(StepClose, "all targets adopted"); err != nil {
				return nil, fmt.Errorf("adoption fast path: %w", err)
			}
		}
	}

	sessionID := e.sessionID // capture before outputs may reference it

	state.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	var cleanupErr error
	if !state.Bootstrap.Active {
		e.writeBootstrapOutputs(state)
		cleanupErr = ResetSessionByID(e.stateDir, state.SessionID)
		if cleanupErr != nil {
			fmt.Fprintf(os.Stderr, "zcp: cleanup completed session: %v\n", cleanupErr)
		}
		e.completedState = state
		e.clearSessionID()
	} else if err := saveSessionState(e.stateDir, sessionID, state); err != nil {
		return nil, fmt.Errorf("bootstrap complete save: %w", err)
	}
	resp := state.Bootstrap.BuildResponse(state.SessionID, state.Intent, state.Iteration, e.environment)
	resp.CheckResult = checkResult
	if cleanupErr != nil {
		resp.Message += "\n\nWarning: session cleanup failed: " + cleanupErr.Error()
	}
	return resp, nil
}

// BootstrapCompletePlan validates a structured plan, completes the "plan" step, and stores it.
func (e *Engine) BootstrapCompletePlan(targets []BootstrapTarget, schemas *schema.Schemas, liveServices []platform.ServiceStack) (*BootstrapResponse, error) {
	state, err := e.explicitPlanState(targets)
	if err != nil {
		return nil, err
	}
	return e.completePlanWithTargets(state, targets, "", "", schemas, liveServices)
}

// BootstrapCompletePooledPlan is BootstrapCompletePlan of a Mate's pooled
// plan: the plan is recorded with repository, the HQ repository its parts
// share, so the plan sent again is told from another one, and with draft,
// the branch of the Draft its parts ride on ("" for none).
func (e *Engine) BootstrapCompletePooledPlan(targets []BootstrapTarget, repository, draft string, schemas *schema.Schemas) (*BootstrapResponse, error) {
	state, err := e.explicitPlanState(targets)
	if err != nil {
		return nil, err
	}
	return e.completePlanWithTargets(state, targets, repository, draft, schemas, nil)
}

// BootstrapCheckPlan refuses targets as BootstrapCompletePlan would now,
// recording nothing: a caller whose side effects come before the record asks
// it first.
func (e *Engine) BootstrapCheckPlan(targets []BootstrapTarget, schemas *schema.Schemas) error {
	if _, err := e.explicitPlanState(targets); err != nil {
		return err
	}
	_, err := e.planRefusal(targets, schemas, nil)
	return err
}

// explicitPlanState is the session an explicit plan completes: a classic or
// adopt bootstrap at discover, and a plan of a shape the record takes.
func (e *Engine) explicitPlanState(targets []BootstrapTarget) (*WorkflowState, error) {
	state, err := e.loadState()
	if err != nil {
		return nil, fmt.Errorf("bootstrap complete plan: %w", err)
	}
	if state.Bootstrap == nil || !state.Bootstrap.Active {
		return nil, fmt.Errorf("bootstrap complete plan: bootstrap not active")
	}
	// Recipe route derives its plan from the recipe (the owner) — it never
	// accepts an agent-authored plan through this path. Defense-in-depth: the
	// tool dispatch routes recipe to BootstrapCompleteRecipePlan; this guard
	// keeps a stray recipe session from being validated as a classic plan.
	if state.Bootstrap.Route == BootstrapRouteRecipe {
		return nil, fmt.Errorf("bootstrap complete plan: recipe route derives its plan from the recipe — omit the plan to accept the derived shape, or submit a plan only to rename a colliding hostname / flip a managed dep to EXISTS")
	}
	if state.Bootstrap.CurrentStepName() != StepDiscover {
		return nil, fmt.Errorf("bootstrap complete plan: current step is %q, not %q", state.Bootstrap.CurrentStepName(), StepDiscover)
	}
	if err := plannedCodeVolumeError(targets); err != nil {
		return nil, fmt.Errorf("bootstrap complete plan: %w: %w", ErrPlanShapeInvalid, err)
	}
	return state, nil
}

// BootstrapCompleteRecipePlan completes the discover step for the recipe route
// by DERIVING the plan from the recipe import YAML (the owner) — the agent
// authors nothing in the happy path, mirroring BootstrapCompleteAdoptPlan. A
// submitted plan is reconciled into overrides (hostname renames + managed
// EXISTS flips); an empty/omitted plan derives the recipe verbatim. The derived
// plan is COMPLETE (every runtime, incl. workers + cross-type + secondary-repo
// pairs) so each earns a ServiceMeta — the fix for the slot-matcher's
// provisioned-but-untracked / simple-and-cross-type-rejected failure class.
func (e *Engine) BootstrapCompleteRecipePlan(submitted []BootstrapTarget, devOnly bool, schemas *schema.Schemas, liveServices []platform.ServiceStack) (*BootstrapResponse, error) {
	state, err := e.loadState()
	if err != nil {
		return nil, fmt.Errorf("bootstrap recipe plan: %w", err)
	}
	if state.Bootstrap == nil || !state.Bootstrap.Active {
		return nil, fmt.Errorf("bootstrap recipe plan: bootstrap not active")
	}
	if state.Bootstrap.Route != BootstrapRouteRecipe {
		return nil, fmt.Errorf("bootstrap recipe plan: derive is recipe-route only (route=%q); submit an explicit plan", state.Bootstrap.Route)
	}
	if state.Bootstrap.CurrentStepName() != StepDiscover {
		return nil, fmt.Errorf("bootstrap recipe plan: current step is %q, not %q", state.Bootstrap.CurrentStepName(), StepDiscover)
	}
	if state.Bootstrap.RecipeMatch == nil || state.Bootstrap.RecipeMatch.ImportYAML == "" {
		return nil, fmt.Errorf("bootstrap recipe plan: session has no recipe import YAML to derive from")
	}

	shape, err := ParseRecipeImportShape(state.Bootstrap.RecipeMatch.ImportYAML)
	if err != nil {
		return nil, fmt.Errorf("bootstrap recipe plan: recipe corpus invalid: %w", err)
	}

	// Dev-only narrowing is opt-in (the user explicitly asked for dev only) and
	// gated to standard recipes — reject early with the reason so the agent can
	// relay why this recipe can't be narrowed rather than silently provisioning
	// the full shape.
	if devOnly {
		if err := CanNarrowRecipeDevOnly(shape); err != nil {
			return nil, fmt.Errorf("bootstrap recipe plan: dev-only narrowing unavailable for recipe %q: %w", state.Bootstrap.RecipeMatch.Slug, err)
		}
	}

	overrides, err := reconcileRecipeOverrides(shape, submitted, devOnly)
	if err != nil {
		return nil, fmt.Errorf("bootstrap recipe plan: %w", err)
	}

	targets, err := DeriveRecipePlan(shape, overrides)
	if err != nil {
		// A recipe with no runtime services (managed-only, e.g. a utility
		// recipe) derives no targets — that's a managed-only bootstrap, not an
		// error. Any other derive failure is a genuine corpus problem.
		if len(shape.Runtimes) == 0 {
			targets = nil
		} else {
			return nil, fmt.Errorf("bootstrap recipe plan: %w", err)
		}
	}

	// Persist the overrides so the provision YAML rewrite reproduces the exact
	// shape the plan was derived from (single owner: plan + rewrite both derive
	// from shape+overrides). nil-clear when empty so the session stays tidy.
	// DevOnly must persist even with no renames — the rewrite drops the stage +
	// worker runtimes from it.
	if overrides.RuntimeHostnameByOriginal != nil || overrides.ManagedResolutionByHost != nil || overrides.DevOnly {
		state.Bootstrap.RecipeOverrides = &overrides
	}

	resp, err := e.completePlanWithTargets(state, targets, "", "", schemas, liveServices)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(targets))
	for _, t := range targets {
		names = append(names, t.Runtime.DevHostname)
	}
	derivedMsg := "Derived plan from recipe " + state.Bootstrap.RecipeMatch.Slug
	if len(names) > 0 {
		derivedMsg += ": " + strings.Join(names, ", ")
	} else {
		derivedMsg += " (managed-only — no runtime services)"
	}
	resp.Message = derivedMsg + ".\n\n" + resp.Message
	return resp, nil
}

// completePlanWithTargets validates a structured plan against an already-loaded,
// already-guarded (bootstrap active + current step == discover) state, runs the
// recipe-mode + hostname-lock checks, stores the plan, and advances the discover
// step. It is the shared core of BootstrapCompletePlan (explicit agent plan) and
// BootstrapCompleteAdoptPlan (auto-derived adopt plan); both load state and run the
// active/route/step guards before delegating here.
func (e *Engine) completePlanWithTargets(state *WorkflowState, targets []BootstrapTarget, repository, draft string, schemas *schema.Schemas, liveServices []platform.ServiceStack) (*BootstrapResponse, error) {
	defaulted, err := e.planRefusal(targets, schemas, liveServices)
	if err != nil {
		return nil, err
	}

	defaultedSet := make(map[string]bool, len(defaulted))
	for _, h := range defaulted {
		defaultedSet[h] = true
	}
	var parts []string
	for _, target := range targets {
		entry := target.Runtime.DevHostname + " (" + target.Runtime.Type + ")"
		parts = append(parts, entry)
		for _, dep := range target.Dependencies {
			depEntry := dep.Hostname + " (" + dep.Type
			if dep.Mode != "" {
				depEntry += ", " + dep.Mode
				if defaultedSet[dep.Hostname] {
					depEntry += " [defaulted]"
				}
			}
			depEntry += ")"
			parts = append(parts, depEntry)
		}
	}
	attestation := "Planned targets: " + strings.Join(parts, ", ")

	if err := state.Bootstrap.CompleteStep(StepDiscover, attestation); err != nil {
		return nil, fmt.Errorf("bootstrap complete plan: %w", err)
	}

	state.Bootstrap.Plan = &ServicePlan{
		Targets:    targets,
		Repository: repository,
		Draft:      draft,
		CreatedAt:  time.Now().UTC().Format(time.RFC3339),
	}

	state.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := saveSessionState(e.stateDir, e.sessionID, state); err != nil {
		return nil, fmt.Errorf("bootstrap complete plan save: %w", err)
	}

	return state.Bootstrap.BuildResponse(state.SessionID, state.Intent, state.Iteration, e.environment), nil
}

// planRefusal validates targets and checks their hostname locks, the
// refusals of every plan the session records; it returns the dependency
// hostnames whose mode was defaulted.
func (e *Engine) planRefusal(targets []BootstrapTarget, schemas *schema.Schemas, liveServices []platform.ServiceStack) ([]string, error) {
	defaulted, err := ValidateBootstrapTargets(targets, schemas, liveServices)
	if err != nil {
		return nil, fmt.Errorf("bootstrap complete plan: %w: %w", ErrPlanShapeInvalid, err)
	}

	// (Recipe-route plan validation is gone: the recipe plan is DERIVED from
	// the recipe shape by BootstrapCompleteRecipePlan, so it is mode-correct and
	// rewritable by construction — there is no agent-authored plan to slot-match
	// or mode-check here. The old recipe pre-flight + ValidateBootstrapRecipeMode
	// were the slot-matcher that rejected simple/cross-type recipes; deleted.)

	// Per-hostname lock: a different unfinished session can own a target.
	if err := e.checkHostnameLocks(targets); err != nil {
		return nil, fmt.Errorf("bootstrap complete plan: %w", err)
	}
	return defaulted, nil
}

// BootstrapSkip skips the current step and returns the next.
func (e *Engine) BootstrapSkip(stepName, reason string) (*BootstrapResponse, error) {
	state, err := e.loadState()
	if err != nil {
		return nil, fmt.Errorf("bootstrap skip: %w", err)
	}
	if state.Bootstrap == nil || !state.Bootstrap.Active {
		return nil, fmt.Errorf("bootstrap skip: bootstrap not active")
	}

	if err := state.Bootstrap.SkipStep(stepName, reason); err != nil {
		return nil, fmt.Errorf("bootstrap skip: %w", err)
	}

	state.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if !state.Bootstrap.Active {
		// A skip that finishes the bootstrap ends its session as completion
		// does: a finished session left registered reads as interrupted work
		// once this process ends, and is offered for resume forever.
		resp := state.Bootstrap.BuildResponse(state.SessionID, state.Intent, state.Iteration, e.environment)
		if err := ResetSessionByID(e.stateDir, state.SessionID); err != nil {
			resp.Message += "\n\nWarning: session cleanup failed: " + err.Error()
		}
		e.completedState = state
		e.clearSessionID()
		return resp, nil
	}
	if err := saveSessionState(e.stateDir, e.sessionID, state); err != nil {
		return nil, fmt.Errorf("bootstrap skip save: %w", err)
	}
	return state.Bootstrap.BuildResponse(state.SessionID, state.Intent, state.Iteration, e.environment), nil
}

// StoreDiscoveredEnvVars saves discovered env var names for a service hostname.
func (e *Engine) StoreDiscoveredEnvVars(hostname string, vars []string) error {
	state, err := e.loadState()
	if err != nil {
		return fmt.Errorf("store discovered env vars: %w", err)
	}
	if state.Bootstrap == nil {
		return fmt.Errorf("store discovered env vars: no bootstrap state")
	}
	if state.Bootstrap.DiscoveredEnvVars == nil {
		state.Bootstrap.DiscoveredEnvVars = make(map[string][]string)
	}
	state.Bootstrap.DiscoveredEnvVars[hostname] = vars

	state.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	return saveSessionState(e.stateDir, e.sessionID, state)
}

// StoreDiscoveredStatuses overwrites the per-hostname platform Status map
// captured at the most recent provision check. Read by synthesisEnvelope so
// status-gated atoms (e.g. develop-ready-to-deploy.md gated on
// serviceStatus:[READY_TO_DEPLOY]) fire correctly during bootstrap-active phase.
// Map is overwritten wholesale on each call — each provision check is a fresh
// snapshot of live state, and stale per-hostname entries from a previous step
// would mask a current-state change.
func (e *Engine) StoreDiscoveredStatuses(statuses map[string]string) error {
	state, err := e.loadState()
	if err != nil {
		return fmt.Errorf("store discovered statuses: %w", err)
	}
	if state.Bootstrap == nil {
		return fmt.Errorf("store discovered statuses: no bootstrap state")
	}
	state.Bootstrap.DiscoveredStatuses = make(map[string]string, len(statuses))
	maps.Copy(state.Bootstrap.DiscoveredStatuses, statuses)

	state.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	return saveSessionState(e.stateDir, e.sessionID, state)
}

// StoreDiscoveredDeployHistory overwrites the per-hostname deploy-history
// classification (`none`/`failed`/`ok`, spec-workflows.md §8 R1) captured at
// the most recent provision check. Mirrors StoreDiscoveredStatuses exactly —
// read by synthesisEnvelope so atoms gated on deployHistory (e.g. the R3
// override-scoped atoms) fire correctly during bootstrap-active phase. Map
// is overwritten wholesale on each call, same rationale as
// StoreDiscoveredStatuses. Not yet called by any L4 tool handler — the
// caller must derive the map from ops.ComputeRecoveryState per hostname.
func (e *Engine) StoreDiscoveredDeployHistory(deployHistories map[string]string) error {
	state, err := e.loadState()
	if err != nil {
		return fmt.Errorf("store discovered deploy history: %w", err)
	}
	if state.Bootstrap == nil {
		return fmt.Errorf("store discovered deploy history: no bootstrap state")
	}
	state.Bootstrap.DiscoveredDeployHistory = make(map[string]string, len(deployHistories))
	maps.Copy(state.Bootstrap.DiscoveredDeployHistory, deployHistories)

	state.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	return saveSessionState(e.stateDir, e.sessionID, state)
}

// BootstrapStatus returns the current bootstrap progress with full guidance for context recovery.
func (e *Engine) BootstrapStatus() (*BootstrapResponse, error) {
	state, err := e.loadState()
	if err != nil {
		return nil, fmt.Errorf("bootstrap status: %w", err)
	}
	if state.Bootstrap == nil {
		return nil, fmt.Errorf("bootstrap status: no bootstrap state")
	}
	resp := state.Bootstrap.BuildResponse(state.SessionID, state.Intent, state.Iteration, e.environment)
	// §5.3: surface a coexisting OPEN develop work session as backgrounded so a
	// develop→bootstrap excursion doesn't hide in-flight develop work (SPINE-1).
	if ws, _ := CurrentWorkSession(e.stateDir); IsOpen(e.stateDir, ws) {
		resp.BackgroundedWork = &WorkSessionBrief{Intent: ws.Intent, Services: ws.Services}
	}
	return resp, nil
}

// Resume takes over an abandoned session (dead PID) by updating PID to current process.
// Idempotent: if this engine already owns the session, returns the current state.
func (e *Engine) Resume(sessionID string) (*WorkflowState, error) {
	if e.sessionID == sessionID {
		return LoadSessionByID(e.stateDir, sessionID)
	}
	state, err := LoadSessionByID(e.stateDir, sessionID)
	if err != nil {
		return nil, fmt.Errorf("resume: %w", err)
	}
	if isProcessAlive(state.PID, state.StartTime) {
		return nil, fmt.Errorf("resume: session %s still active (PID %d)", sessionID, state.PID)
	}
	if err := e.claimSession(sessionID, state); err != nil {
		return nil, fmt.Errorf("resume: %w", err)
	}
	return state, nil
}

// checkHostnameLocks verifies that no target hostname is held by another
// unfinished bootstrap session. A session holds the hostnames of its recorded
// plan and of its incomplete ServiceMetas: in a Mate while it exists in the
// registry, standalone while its process is alive. A planned stage another
// complete pair records as its stage is refused too. A registry that cannot be
// read holds every planned hostname, since who holds them is unknown.
func (e *Engine) checkHostnameLocks(targets []BootstrapTarget) error {
	sessions, registryErr := ListSessions(e.stateDir)
	if registryErr != nil {
		held := make([]string, 0, len(targets))
		for _, target := range targets {
			for _, hostname := range targetHostnames(target) {
				held = append(held, strconv.Quote(hostname))
			}
		}
		return fmt.Errorf("%s may be held by another bootstrap session, and the session registry cannot be read (%w) — make the registry readable first",
			strings.Join(held, ", "), registryErr)
	}
	holders := make(map[string]SessionEntry, len(sessions))
	for _, s := range sessions {
		// A Mate's unfinished session holds across process exits; what an
		// unregistered or dead standalone session held is an orphan.
		if s.SessionID != e.sessionID && (e.mate || isProcessAlive(s.PID, s.StartTime)) {
			holders[s.SessionID] = s
		}
	}
	planned, err := e.plannedHostnames(sessions, holders)
	if err != nil {
		return err
	}

	for _, target := range targets {
		for _, hostname := range targetHostnames(target) {
			// Pair-aware (E8): FindServiceMeta matches Hostname OR a stage hostname,
			// so a planned hostname colliding with an existing pair's STAGE half
			// (which has no own file) is detected as locked. ReadServiceMeta —
			// the bare services/{hostname}.json read — returned nil for stage
			// halves, silently skipping the lock (SPINE-4).
			if meta, metaErr := FindServiceMeta(e.stateDir, hostname); metaErr == nil && meta != nil {
				// A stage belongs to one pair: another pair recording it as
				// its stage keeps it (spec-mate §2.8a.4). An orphaned
				// incomplete meta is still overwritten.
				if hostname != target.Runtime.DevHostname && meta.IsComplete() && meta.Hostname != hostname && meta.Hostname != target.Runtime.DevHostname {
					return fmt.Errorf("stage %q is already a stage of pair %q — name another stage hostname", hostname, meta.Hostname)
				}
				if s, held := holders[meta.BootstrapSession]; held && !meta.IsComplete() {
					return hostnameHeldError(hostname, s)
				}
			}
			if s, held := planned[hostname]; held {
				return hostnameHeldError(hostname, s)
			}
		}
	}
	return nil
}

// plannedHostnames maps each hostname the recorded plan of a holding bootstrap
// session names to that session, read from the session's own state file. A
// missing file holds no plan and a completed bootstrap's plan holds nothing;
// a file that cannot be read refuses the plan, since what it holds is unknown.
func (e *Engine) plannedHostnames(sessions []SessionEntry, holders map[string]SessionEntry) (map[string]SessionEntry, error) {
	planned := map[string]SessionEntry{}
	for _, s := range sessions {
		if _, holds := holders[s.SessionID]; !holds || s.Workflow != WorkflowBootstrap {
			continue
		}
		state, err := LoadSessionByID(e.stateDir, s.SessionID)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("bootstrap session %s (PID %d) may hold this plan's hostnames, and its state cannot be read (%w) — finish or reset that session first",
				s.SessionID, s.PID, err)
		}
		if state.Bootstrap == nil || !state.Bootstrap.Active || state.Bootstrap.Plan == nil {
			continue
		}
		for _, target := range state.Bootstrap.Plan.Targets {
			for _, hostname := range targetHostnames(target) {
				if _, taken := planned[hostname]; !taken {
					planned[hostname] = s
				}
			}
		}
	}
	return planned, nil
}

// targetHostnames is every hostname a plan target names: its dev service and
// every stage.
func targetHostnames(target BootstrapTarget) []string {
	stages := target.Runtime.StageHostnames()
	hostnames := make([]string, 0, 1+len(stages))
	if target.Runtime.DevHostname != "" {
		hostnames = append(hostnames, target.Runtime.DevHostname)
	}
	return append(hostnames, stages...)
}

// HostnameHeldError refuses a hostname another unfinished bootstrap holds,
// whether its plan or its incomplete meta says so. Interrupted is true when
// the holder's process has ended, so the holding session can be resumed.
type HostnameHeldError struct {
	Hostname    string
	SessionID   string
	PID         int
	Interrupted bool
}

func (h *HostnameHeldError) Error() string {
	return fmt.Sprintf("service %q is being bootstrapped by session %s (PID %d) — finish or reset that session first",
		h.Hostname, h.SessionID, h.PID)
}

func hostnameHeldError(hostname string, holder SessionEntry) error {
	return &HostnameHeldError{Hostname: hostname, SessionID: holder.SessionID, PID: holder.PID,
		Interrupted: !isProcessAlive(holder.PID, holder.StartTime)}
}

// loadState loads state for the current session.
func (e *Engine) loadState() (*WorkflowState, error) {
	if e.sessionID == "" {
		if e.completedState != nil {
			return e.completedState, nil
		}
		return nil, fmt.Errorf("no active session")
	}
	return LoadSessionByID(e.stateDir, e.sessionID)
}
