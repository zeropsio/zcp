package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/authoring/port"
	"github.com/zeropsio/zcp/internal/authoring/recipe"
	"github.com/zeropsio/zcp/internal/capture"
	"github.com/zeropsio/zcp/internal/content"
	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/knowledge"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/telemetry"
	"github.com/zeropsio/zcp/internal/tools"
	"github.com/zeropsio/zcp/internal/update"
	"github.com/zeropsio/zcp/internal/workflow"
)

// Version, Commit, Built are set by ldflags at build time.
var (
	Version = "dev"
	Commit  = "unknown"
	Built   = "unknown"
)

// Server wraps the MCP server with Zerops-specific configuration.
type Server struct {
	server      *mcp.Server
	client      platform.Client
	schemaCache *schema.Cache
	authInfo    *auth.Info
	store       knowledge.Provider
	logFetcher  platform.LogFetcher
	sshDeployer ops.SSHDeployer
	mounter     ops.Mounter
	rtInfo      runtime.Info
	logger      *slog.Logger
	calls       atomic.Int64
	// telemetry is the anonymous usage-telemetry emitter (spec-telemetry.md
	// §5.3). nil is a legal, cheap no-op — most tests and any caller that
	// hasn't wired telemetry yet leave it unset.
	telemetry telemetry.Emitter
	// wfCtx remembers the last zerops_workflow route/step observed this
	// process, stamped onto every subsequent tool_call telemetry event
	// (spec §5.3 workflow-context stamping, S4). Zero value is a legal
	// empty state (no zerops_workflow call seen yet).
	wfCtx workflowContext
	// background is the work that runs off a caller's path: what New starts
	// off the startup path, and what tool calls start and return without
	// waiting for (WaitBackground).
	background sync.WaitGroup
	// stop ends the context New's own background work runs under (Stop),
	// which closes stopped; nil for a server New did not make.
	stop    context.CancelFunc
	stopped <-chan struct{}
	// recipeFollower is told of every tool call (followRecipe): a Mate's
	// tools.RecipeFollower, nil outside a Mate.
	recipeFollower callWatcher
	// stateDir is the .zcp/state directory under the working directory, ""
	// when there is none: where followRepos reads the pair records the
	// workspace CLAUDE.md's repository imports follow.
	stateDir string
}

// callWatcher is told of a tool call as it starts — its tool and raw
// arguments — and answers what to tell it once the call answered: whether it
// failed.
type callWatcher interface {
	Watch(tool string, args json.RawMessage) func(failed bool)
}

// CallCount returns the number of tool calls served during this server's lifetime.
func (s *Server) CallCount() int64 { return s.calls.Load() }

// WaitBackground waits for the work running off a caller's path: what New
// started off the startup path — the dev-server keeper's retire, a Mate's
// recipe pass — and what tool calls started and returned without waiting
// for: zerops_lease's warm creates and clones (DP-27, DP-32), each bounded by
// its own deadline, the recipe pass a call that changed what the recipe
// reads asked for (tools.RecipeFollower), which Stop drops while it waits,
// and a callers pass that outlived its handover (DP-44). Serve's exit waits
// for it up to exitDrainBound (Run); a caller that tears down what that work
// reads or writes (the state directory, the HTTP transport) waits first, or
// stops the server (Stop).
func (s *Server) WaitBackground() { s.background.Wait() }

// exitDrainBound is how long serve's exit waits for the server's background
// work once the session ended. A lease caller's reservation in flight runs to
// its own deadline (ops.LeaseCallTimeout) whatever the pass's context says,
// then records the lease or hands the container back; the extra minute is for
// that record. Past it the process exits and what still runs is cut short.
const exitDrainBound = ops.LeaseCallTimeout + time.Minute

// stopWithin is Stop bounded: it ends New's own background work and waits
// for everything running off a caller's path, but no longer than bound.
func (s *Server) stopWithin(bound time.Duration) {
	if s.stop != nil {
		s.stop()
	}
	drained := make(chan struct{})
	go func() {
		s.background.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(bound):
		fmt.Fprintf(os.Stderr, "zcp: exiting with background work still running after %s\n", bound)
	}
}

// Stop ends New's own background work — its context is cancelled, so a
// start pass gives up at its next call — and waits for everything running
// off a caller's path (WaitBackground). A test that removes the state
// directory New's work writes stops the server first, in a cleanup that
// runs before the directory's.
func (s *Server) Stop() {
	if s.stop != nil {
		s.stop()
	}
	s.background.Wait()
}

// New creates a new ZCP MCP server with all tools registered.
//
// In local env, New eagerly auto-adopts the project: checks whether any
// ServiceMeta exists under .zcp/state/services/, and if not, writes one
// keyed by the Zerops project name with the appropriate topology
// (local-stage when exactly one runtime exists, local-only otherwise).
// Legacy local metas from the pre-A.4 layout are migrated in place. The
// resulting adoption note is appended to the MCP instructions so the LLM
// sees it in its system prompt from the first turn — no stale
// "not-adopted" window for any tool handler to observe.
//
// Adoption failures (API unreachable, project has no name) are logged
// and propagated as empty note so the server still starts; the LLM will
// see the consequence on the first state-reading tool call. Container
// env skips adoption entirely — container bootstrap is explicit.
//
// tel is the telemetry emitter (spec-telemetry.md §5.3); nil is a legal
// no-op — callers that haven't wired telemetry yet (most tests) pass nil.
func New(ctx context.Context, client platform.Client, authInfo *auth.Info, store knowledge.Provider, logFetcher platform.LogFetcher, sshDeployer ops.SSHDeployer, mounter ops.Mounter, rtInfo runtime.Info, tel telemetry.Emitter) *Server {
	logger := newLogger(os.Stderr)

	// Resolved here as registerTools() resolves it, so the MCP init payload
	// can include a state hint without depending on tool registration. Empty
	// stateDir (no cwd) yields empty hints — same degradation path as a
	// project that has no .zcp state yet.
	stateDir := stateDirOf(rtInfo)
	if stateDir != "" {
		if err := workflow.MigrateServiceMetas(stateDir); err != nil {
			logger.Warn("move pair records off the single-stage keys", "error", err)
		}
	}

	adoptionNote := ""
	if !rtInfo.InContainer && stateDir != "" {
		adoptionNote = runLocalAutoAdopt(ctx, client, authInfo.ProjectID, stateDir, logger)
	}

	rtInfo.ProjectName = authInfo.ProjectName
	rtInfo.ZCPVersion = Version
	refreshAgentContext(stateDir, rtInfo, logger)
	rtInfo.OrgID = authInfo.ClientID

	rc := RuntimeContext{
		AdoptionNote: adoptionNote,
		StateHint:    ComposeStateHint(stateDir, os.Getpid()),
	}

	srv := mcp.NewServer(
		&mcp.Implementation{Name: "zcp", Version: Version},
		&mcp.ServerOptions{
			Instructions: BuildInstructions(rc),
			Logger:       logger,
		},
	)

	background, stop := context.WithCancel(ctx)
	s := &Server{
		server:      srv,
		client:      client,
		authInfo:    authInfo,
		store:       store,
		logFetcher:  logFetcher,
		sshDeployer: sshDeployer,
		mounter:     mounter,
		rtInfo:      rtInfo,
		logger:      logger,
		telemetry:   tel,
		stop:        stop,
		stopped:     background.Done(),
		stateDir:    stateDir,
	}

	s.schemaCache = schema.NewCache(schema.DefaultCacheTTL, s.authInfo.APIHost, s.client.ActiveServiceTypeVersions)

	// A Mate's group recipe follows its project after every tool call that
	// changes what the recipe reads (tools.RecipeFollower): the pass runs off
	// the call's path, as the server's background work under its own
	// context, which Stop ends; its line goes to the log.
	if follower := tools.NewRecipeFollower(background, client, httpc.Within(15*time.Second), rtInfo, stateDir, s.background.Go, func(line string) {
		fmt.Fprintf(os.Stderr, "zcp: the group's recipe: %s\n", line)
	}, s.schemaCache); follower != nil {
		s.recipeFollower = follower
	}

	receive, send := keepAlive(keepAliveInterval, keepAliveGap)
	srv.AddReceivingMiddleware(s.observe(), s.followRecipe(), s.followRepos(), receive, decodeStringifiedArguments(), alwaysLoadTools())
	srv.AddSendingMiddleware(send)
	s.registerTools() //nolint:contextcheck // registerTools wires a lazy background schema provider (schemaCache.Get(context.Background())); no request context applies at startup wiring time

	// Dev servers run under each dev service's supervisor now; the keeper
	// units an older zcp left on this container go (its record stays until
	// each host's deploy carries the kept server over). `zcp init` does the
	// same at every container start; this covers a zcp updated in place
	// since. Best-effort and off the startup path, as the server's
	// background work (Stop).
	if rtInfo.InContainer {
		s.background.Go(func() {
			if err := tools.RetireDevServerKeeper(background, platform.NewSystemUnits()); err != nil {
				fmt.Fprintf(os.Stderr, "zcp: retire dev-server keeper: %v\n", err)
			}
		})
	}
	// A Mate's start is a recipe pass too: a recipe no earlier pass could
	// propose, or one a zcp before root-commit proposals refused onto a
	// recipe repository without main, goes out without waiting for the next
	// bootstrap or adopt. Off the startup path, as the server's background
	// work (Stop); its line goes to the log.
	if rtInfo.InContainer && rtInfo.MateEnabled {
		s.background.Go(func() {
			if line := tools.GroupRecipeAtStart(background, client, httpc.Within(15*time.Second), rtInfo, stateDir, s.schemaCache); line != "" {
				fmt.Fprintf(os.Stderr, "zcp: the group's recipe: %s\n", line)
			}
		})
	}
	return s
}

// stateDirOf is where this zcp keeps the project's records: the container's
// one state directory in a container, whatever directory the agent started
// zcp in — a crewmate works in its copy of the code — else .zcp/state under
// the working directory.
func stateDirOf(rt runtime.Info) string {
	if rt.StateDir != "" {
		return rt.StateDir
	}
	return stateDirFromCwd()
}

// stateDirFromCwd is the .zcp/state directory under the working directory,
// or "" when there is none.
func stateDirFromCwd() string {
	if cwd, err := os.Getwd(); err == nil {
		return filepath.Join(cwd, ".zcp", "state")
	}
	return ""
}

// refreshAgentContext idempotently refreshes AGENTS.md (canonical body) and
// CLAUDE.md (the @AGENTS.md wrapper with the workspace's repository imports)
// from the embedded templates and the pair records if the on-disk managed
// sections drifted. Long-lived installs (container OR local) otherwise hold
// the snapshot from the last manual `zcp init`, which can be days old and
// carry wording the current description-drift lint would refuse (G9).
// First-install (no files present) is left for `zcp init` — this is
// incremental refresh only. Pair records it cannot read leave CLAUDE.md as
// it is (workspaceRepos).
func refreshAgentContext(stateDir string, rtInfo runtime.Info, logger *slog.Logger) {
	if stateDir == "" {
		return
	}
	projectRoot := filepath.Dir(filepath.Dir(stateDir))
	agentsPath := filepath.Join(projectRoot, "AGENTS.md")
	claudePath := filepath.Join(projectRoot, "CLAUDE.md")
	// Guided is a local per-project preference (.zcp marker) — read it so
	// the refresh keeps the guided block a `zcp init --guided` wrote,
	// instead of regenerating without it.
	guided := content.GuidedEnabled(projectRoot)
	repos, ok := workspaceRepos(stateDir, rtInfo, logger)
	var agentsChanged, claudeChanged bool
	var err error
	if ok {
		agentsChanged, claudeChanged, err = content.RefreshAgentContext(agentsPath, claudePath, rtInfo, guided, repos)
	} else {
		agentsChanged, err = content.RefreshAgentsMD(agentsPath, rtInfo, guided)
	}
	if err != nil {
		logger.Warn("agent context refresh failed", "agents", agentsPath, "claude", claudePath, "err", err)
		return
	}
	if agentsChanged {
		logger.Info("AGENTS.md refreshed from embedded template", "path", agentsPath)
	}
	if claudeChanged {
		logger.Info("CLAUDE.md wrapper refreshed", "path", claudePath)
	}
}

// RefreshAgentContext is the same refresh run outside a session: `zcp work`
// runs it as each release starts, so the managed block of AGENTS.md (and the
// CLAUDE.md wrapper) carry the new zcp's text before any agent reads them,
// not only after the first session's serve has started (docs/spec-mate.md
// §2.0). rt must be what serve would hold: its ProjectName and ZCPVersion.
func RefreshAgentContext(rt runtime.Info, logger *slog.Logger) {
	refreshAgentContext(stateDirOf(rt), rt, logger)
}

// workspaceRepos is the repositories the workspace CLAUDE.md imports: the
// pair records' (workflow.WorkspaceRepos), read only where the wrapper
// renders them (content.WorkspaceImports). ok is false when the records
// cannot be read — logged, and the caller leaves CLAUDE.md as last written
// rather than dropping every repository's import over one broken record.
func workspaceRepos(stateDir string, rtInfo runtime.Info, logger *slog.Logger) (repos []string, ok bool) {
	if !content.WorkspaceImports(rtInfo) {
		return nil, true
	}
	repos, err := workflow.WorkspaceRepos(stateDir)
	if err != nil {
		logger.Warn("CLAUDE.md repository imports left as they are", "err", err)
		return nil, false
	}
	return repos, true
}

// followRepos returns middleware that keeps the workspace CLAUDE.md's
// repository imports on the pair records once each tool call answered —
// whatever it answered, since a call that failed may still have moved them.
// A pair is bootstrapped, adopted, stood up, moved onto its pool or deleted
// inside a tool call, and Claude Code reads CLAUDE.md when a session starts,
// so the next session reads the list current without waiting for its own
// zcp's start (docs/spec-workflows.md §5.1). The refresh is a read of the
// records and of CLAUDE.md, written only when the block differs; it runs
// only where the imports render, and the handler's answer goes back as it
// was.
func (s *Server) followRepos() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != methodCallTool || s.stateDir == "" || !content.WorkspaceImports(s.rtInfo) {
				return next(ctx, method, req)
			}
			result, err := next(ctx, method, req)
			repos, ok := workspaceRepos(s.stateDir, s.rtInfo, s.logger)
			if !ok {
				return result, err
			}
			projectRoot := filepath.Dir(filepath.Dir(s.stateDir))
			claudePath := filepath.Join(projectRoot, "CLAUDE.md")
			changed, refreshErr := content.RefreshClaudeWrapper(filepath.Join(projectRoot, "AGENTS.md"), claudePath, s.rtInfo, repos)
			switch {
			case refreshErr != nil:
				s.logger.Warn("CLAUDE.md repository imports refresh failed", "path", claudePath, "err", refreshErr)
			case changed:
				s.logger.Info("CLAUDE.md repository imports follow the pairs", "path", claudePath, "repos", repos)
			}
			return result, err
		}
	}
}

// NewOrg creates the MCP server for org mode (docs/spec-mate.md §2.11): the
// Chief, a person's Mate for the whole organization. It registers the
// zerops_org_* look and propose tools over org (HQ's Chief read of what the
// Chief's registered person reaches, hq.Client in production), platform knowledge,
// and in a Mate's container the page tool and the tools that list and ask
// its person's other Mates (docs/spec-mate.md §6.10). The single-project surface — workflows,
// deploys, discover, logs, env, manage, scale, import, delete, mount,
// subdomain, dev server, stand-up, and the browser that looks at a service
// of this project — acts on the Chief's own empty project and is not
// registered; no write-capable client exists in org mode.
func NewOrg(_ context.Context, org ops.OrgSource, store knowledge.Provider, rtInfo runtime.Info, tel telemetry.Emitter) *Server {
	logger := newLogger(os.Stderr)
	stateDir := stateDirOf(rtInfo)
	refreshAgentContext(stateDir, rtInfo, logger)

	srv := mcp.NewServer(
		&mcp.Implementation{Name: "zcp", Version: Version},
		&mcp.ServerOptions{Logger: logger},
	)
	s := &Server{
		server:    srv,
		authInfo:  &auth.Info{},
		store:     store,
		rtInfo:    rtInfo,
		logger:    logger,
		telemetry: tel,
	}
	receive, send := keepAlive(keepAliveInterval, keepAliveGap)
	srv.AddReceivingMiddleware(s.observe(), receive, decodeStringifiedArguments(), alwaysLoadTools())
	srv.AddSendingMiddleware(send)

	tools.RegisterOrg(srv, org, uuid.NewString)
	schemaCache := schema.NewCache(schema.DefaultCacheTTL, "", nil)
	tools.RegisterKnowledge(srv, store, nil, schemaCache, ops.NewKnowledgeTracker(), nil)
	if rtInfo.InContainer && rtInfo.MateEnabled && stateDir != "" {
		tools.RegisterPublishPage(srv, stateDir, filepath.Dir(filepath.Dir(stateDir)), false)
	}
	// The Chief is one of its person's Mates too: it lists and asks the
	// others as a project's Mate does. Where it cannot, its person approves a
	// message card to their own Mate instead.
	if !tools.RegisterMateMessages(srv, httpc.Within(15*time.Second), rtInfo) {
		tools.RegisterOrgProposeMessage(srv, org, uuid.NewString)
	} else {
		// Another person's Mate, which no message reaches, gets a board task.
		tools.RegisterChiefBoard(srv, org, func() string {
			installed, _ := mate.RunningVersion()
			return installed
		})
	}
	return s
}

// registerMateCards registers the tools whose answers a Mate's client draws
// as cards, so they are Mate-gated like every mate-shaped effect
// (docs/spec-mate.md §2.0). A Mate's agent asks where the code of the
// repository it came from is kept (§5.10) and asks the person to connect a
// repository to GitHub (§5.11), and proposes changes to its
// application's stage and production, checked against HQ's observation,
// and MCP servers for its agents (§2.11); it lists and asks its person's
// other Mates (§6.10), its person's Chief among them; and it proposes tasks
// for its application's board after reading its open ones (§6.11). Org mode
// is the Chief and registers none of these but the messages.
func (s *Server) registerMateCards(httpClient *http.Client, projectID, stateDir string) {
	if !s.rtInfo.InContainer || !s.rtInfo.MateEnabled {
		return
	}
	tools.RegisterOrigin(s.server, httpClient, projectID, stateDir)
	tools.RegisterMirror(s.server, httpClient, projectID)
	tools.RegisterAppPropose(s.server, httpClient, projectID, s.rtInfo)
	tools.RegisterMcpPropose(s.server, projectID, s.rtInfo)
	_ = tools.RegisterMateMessages(s.server, httpClient, s.rtInfo)
	tools.RegisterBoard(s.server, httpClient, s.rtInfo, func() string {
		installed, _ := mate.RunningVersion()
		return installed
	})
}

func (s *Server) newWorkflowEngine(stateDir string) *workflow.Engine {
	env := workflow.DetectEnvironment(s.rtInfo)
	if s.rtInfo.MateEnabled {
		return workflow.NewMateEngine(stateDir, env, s.store)
	}
	return workflow.NewEngine(stateDir, env, s.store)
}

// registerFactTools registers the v2 fact and manifest tools. They serve
// recipe authoring only (nothing else reads what they write), so a Mate's
// container does not list them.
func (s *Server) registerFactTools(wfEngine *workflow.Engine, recipeProbe tools.RecipeSessionProbe) {
	if rt := s.rtInfo; rt.InContainer && rt.MateEnabled {
		return
	}
	tools.RegisterRecordFact(s.server, wfEngine, recipeProbe)
	tools.RegisterWorkspaceManifest(s.server, wfEngine, recipeProbe)
}

func (s *Server) registerTools() {
	projectID := s.authInfo.ProjectID
	// Host-derive the schema fetch from the resolved ZCP_API_HOST (authInfo is
	// non-nil by construction — ProjectID is dereferenced just above), so recipe
	// base-validation + workflow recipe-plan validation (which share this cache
	// via SetSchemaProvider/RegisterWorkflow) validate against the instance the
	// user actually deploys to. Empty host → CanonicalAPIHost via URLs.
	schemaCache := s.schemaCache

	// Workflow engine: state at stateDirOf — the container's, else .zcp/state/
	// under the working directory.
	var wfEngine *workflow.Engine
	stateDir := stateDirOf(s.rtInfo)
	if stateDir != "" {
		wfEngine = s.newWorkflowEngine(stateDir)
	}

	// Knowledge tracker shared between knowledge and workflow tools.
	knowledgeTracker := ops.NewKnowledgeTracker()

	// THE AUTHORING GATE (docs/spec-authoring-boundary.md): the
	// maintainer-only authoring domain (recipe engine v3 — and any future
	// authoring tool) registers ONLY when ZCP_AUTHORING=1. End users never
	// see the tools or pay their context cost. The gate reads the SINGLE
	// owner s.rtInfo.Authoring (resolved once by runtime.Detect), so this
	// tool-registration switch and the emitted agent-context renderer
	// (content.BuildAgentsMD, gated on the same rt.Authoring) cannot drift.
	// recipeProbe is the C1 cross-boundary contract: v2-shaped tools
	// (record_fact, workspace_manifest, import, mount, deploys) accept an
	// active recipe session as their workflow context through the
	// nil-tolerant tools.RecipeSessionProbe interface — gate off ⇒ untyped
	// nil ⇒ the guards behave exactly as "no recipe session", which is also
	// the only state an end user can be in.
	var recipeProbe tools.RecipeSessionProbe
	if s.rtInfo.Authoring {
		// Mount root defaults to ~/recipes; override with
		// ZCP_RECIPE_MOUNT_ROOT. See docs/zcprecipator3/plan.md §6.
		mountRoot := os.Getenv("ZCP_RECIPE_MOUNT_ROOT")
		if mountRoot == "" {
			if home, err := os.UserHomeDir(); err == nil {
				mountRoot = filepath.Join(home, "recipes")
			}
		}
		recipeStore := recipe.NewStore(mountRoot, Version)
		// Wire the live schema cache into recipe gates: the zerops-yaml gate
		// validates build/run base existence against the current (≤15-min) enums,
		// so a brand-new platform base is not false-rejected during recipe
		// authoring. The cache is embedded-seeded (never nil) + poison-guarded.
		// Background context is correct here: the provider is invoked lazily at
		// session-open time (not during this startup call), so no request context
		// governs it; the cache fetch imposes its own bounded timeout.
		recipeStore.SetSchemaProvider(func() *schema.Schemas {
			return schemaCache.Get(context.Background())
		})
		// zcprecipator3 (v3) recipe engine.
		recipe.Register(s.server, recipeStore)
		recipeProbe = recipeStore
		// OSS port flow (zerops_port) — same gate, same audience. Its
		// per-PID state lives in the authoring-owned .zcp/state/port/
		// namespace (boundary contract C3); the schema provider is the
		// same lazy background closure the recipe store gets (C2).
		port.Register(s.server, port.Deps{
			Schemas: func() *schema.Schemas {
				return schemaCache.Get(context.Background())
			},
			StateDir:    stateDir,
			ProjectID:   projectID,
			Environment: string(workflow.DetectEnvironment(s.rtInfo)),
		})
	}

	// Shared HTTP client for readiness probes (post-deploy subdomain
	// auto-enable, post-subdomain L7 warmup). 15 s ceiling matches the
	// per-tool maximum; individual readiness waits impose their own tight
	// request-level timeouts on top. Constructed before workflow registration
	// so action="record-deploy" can plumb it through to maybeAutoEnableSubdomain
	// (deploy-decomp Phase 7).
	httpClient := httpc.Within(15 * time.Second)

	// The zcp-devsup a dev setup installs (docs/spec-mate.md §2.8a.2): the
	// newest published release's asset unless ZCP_DEVSUP_URL names a build.
	devsup := tools.DevsupSource{
		Latest: func(ctx context.Context) (string, error) {
			return update.NewChecker(Version).LatestAssetURL(ctx, ops.DevsupAsset)
		},
		Override: os.Getenv("ZCP_DEVSUP_URL"),
	}

	// A Mate stands up from its group's recipe in one call (docs/spec-mate.md
	// D32), and its plan creates its parts pooled through the same stand-up
	// (§2.8b B-9). Mate-gated like every mate-shaped effect (§2.0): a
	// container without ZCP_MATE_ENABLED keeps the tool surface it had. One
	// stand-up, so zerops_standup and the plan share its lock and status.
	var standup *tools.Standup
	if s.sshDeployer != nil && s.rtInfo.InContainer && s.rtInfo.MateEnabled {
		standup = tools.NewStandup(s.client, httpClient, projectID, s.sshDeployer, s.mounter, s.authInfo, s.logFetcher, s.rtInfo, stateDir, devsup)
	}

	// Read-only tools
	tools.RegisterWorkflow(s.server, s.client, httpClient, projectID, schemaCache, wfEngine, s.logFetcher, stateDir, s.rtInfo.ServiceName, s.mounter, s.sshDeployer, s.rtInfo, s.authInfo.APIHost,
		tools.WithPoolOrchestratorsForWorkflow(ops.NewSwarmFactory(httpc.Within(ops.LeaseCallTimeout))),
		tools.WithDevsupForWorkflow(devsup),
		tools.WithStandupForWorkflow(standup),
		tools.WithServerWorkForWorkflow(s.stopped, s.background.Go))
	tools.RegisterDiscover(s.server, s.client, projectID, stateDir, wfEngine)
	tools.RegisterKnowledge(s.server, s.store, s.client, schemaCache, knowledgeTracker, wfEngine)
	s.registerFactTools(wfEngine, recipeProbe)
	tools.RegisterLogs(s.server, s.client, s.logFetcher, projectID)
	tools.RegisterEvents(s.server, s.client, s.logFetcher, projectID)
	tools.RegisterProcess(s.server, s.client, projectID)
	tools.RegisterVerify(s.server, s.client, s.logFetcher, projectID, stateDir, s.rtInfo, s.sshDeployer,
		tools.WithPoolOrchestrators(ops.NewSwarmFactory(httpc.Within(ops.LeaseCallTimeout))))
	tools.RegisterPreprocess(s.server)

	// Mutating tools — deploy registration routes by environment.
	// recipeProbe wires the recipe-authoring exemption into requireAdoption:
	// a recipe session whose Plan owns the deploy target satisfies the
	// adoption gate so cross-deploys (e.g. `apidev → apistage`) succeed
	// before any bootstrap workflow runs. Nil outside authoring mode.
	if s.sshDeployer != nil {
		tools.RegisterDeploySSH(s.server, s.client, httpClient, projectID, s.sshDeployer, s.authInfo, s.logFetcher, s.rtInfo, stateDir, wfEngine, recipeProbe, devsup,
			tools.WithPoolOrchestratorsForDeploy(ops.NewSwarmFactory(httpc.Within(ops.LeaseCallTimeout))))
		// v8.94: batch-deploy keeps multi-target parallelism server-side
		// so the MCP STDIO channel isn't saturated (v23 "Not connected"
		// failure class). SSH-only — local deploys don't face the same
		// parallelism problem.
		tools.RegisterDeployBatch(s.server, s.client, httpClient, projectID, s.sshDeployer, s.authInfo, s.logFetcher, s.rtInfo, stateDir, wfEngine, recipeProbe, devsup,
			tools.WithPoolOrchestratorsForDeploy(ops.NewSwarmFactory(httpc.Within(ops.LeaseCallTimeout))))
		// dev_server depends on the SSH deployer — it drives the dev
		// servers' supervisor on target containers. Skipped in local-only
		// mode where SSH to Zerops siblings is not available.
		tools.RegisterDevServer(s.server, tools.DevServerDeps{
			Client: s.client, HTTPClient: httpClient, ProjectID: projectID, SSH: s.sshDeployer, StateDir: stateDir,
			AuthInfo: s.authInfo, LogFetcher: s.logFetcher, RtInfo: s.rtInfo,
			Devsup: devsup,
			Swarm:  ops.NewSwarmFactory(httpc.Within(ops.LeaseCallTimeout)),
		})
		if standup != nil {
			tools.RegisterStandup(s.server, standup)
		}
	} else {
		tools.RegisterDeployLocal(s.server, s.client, httpClient, projectID, s.authInfo, s.logFetcher, stateDir, wfEngine, recipeProbe)
	}
	tools.RegisterObserve(s.server, httpClient, projectID, stateDir, s.rtInfo)
	tools.RegisterCheckLog(s.server, httpClient, s.rtInfo, s.client, s.logFetcher, projectID)
	s.registerMateCards(httpClient, projectID, stateDir)
	tools.RegisterExport(s.server, s.client, projectID)
	tools.RegisterManage(s.server, s.client, projectID, s.rtInfo)
	recipeSteer := tools.NewGroupRecipeSteer(s.client, httpClient, s.rtInfo, stateDir, schemaCache)
	// Lowering a pool's maxContainers deletes its highest-numbered containers,
	// leases included: scale reads the pool's orchestrator first
	// (docs/spec-workflows.md §8 PS-7).
	tools.RegisterScale(s.server, s.client, projectID, s.rtInfo, recipeSteer,
		tools.WithPoolOrchestratorsForScale(stateDir, ops.NewSwarmFactory(httpc.Within(ops.LeaseCallTimeout))))
	// A Mate puts its organization's AI key in the Shared vault for an app
	// (zerops_env action=ai-key, docs/spec-mate.md §5.8): Mate-gated like every
	// Mate effect (§2.0), its key asked of HQ under the project key. A Mate's
	// zcp also records each ask a request opens under the state dir, so a
	// second request for a key whose ask is open shows no second prompt, and a
	// set on a dev pool refuses a link to another part, which belongs in the
	// pool setup.
	var envOpts []tools.EnvOption
	if s.rtInfo.InContainer && s.rtInfo.MateEnabled {
		envOpts = append(envOpts, tools.WithOrgAIKey(httpClient), tools.WithVaultAsks(stateDir), tools.WithPoolLinks(stateDir), tools.WithCardRestarts(func() bool {
			installed, _ := mate.RunningVersion()
			return mate.CarriesCardRestart(installed)
		}))
	}
	tools.RegisterEnv(s.server, s.client, projectID, s.rtInfo.ServiceName, envOpts...)

	// A Zerops Box starts with no base and no sandbox domain: zerops_import
	// finishes the setup of every Box it creates, and zerops_box re-runs or
	// reads it, through zproxy with zcp's own Zerops token
	// (docs/spec-workflows.md §8 PS-11..PS-14). A call outwaits one 30 s
	// operation long-poll.
	boxFactory := ops.NewBoxFactory(httpc.Within(ops.BoxCallTimeout))
	tools.RegisterImportSteered(s.server, s.client, projectID, wfEngine, stateDir, recipeProbe, s.rtInfo, recipeSteer, tools.WithBoxSetup(boxFactory))
	tools.RegisterBox(s.server, s.client, projectID, boxFactory)
	tools.RegisterDelete(s.server, s.client, projectID, stateDir, s.mounter, s.rtInfo,
		tools.NewTakenOutPart(s.client, httpClient, s.rtInfo, stateDir))
	tools.RegisterSubdomain(s.server, s.client, httpClient, projectID, stateDir, s.rtInfo)
	tools.RegisterMount(s.server, s.client, projectID, s.mounter, s.rtInfo, stateDir, wfEngine, recipeProbe,
		tools.WithPoolOrchestratorsForMount(ops.NewSwarmFactory(httpc.Within(ops.LeaseCallTimeout))))
	// A dev pool's container is leased through its orchestrator, which answers
	// only inside the project (docs/spec-workflows.md §8 DP-3/DP-5): the tool
	// is offered in a container only. A start or a reset-release restarts the
	// container, so the client outwaits the 15 s readiness client above.
	// Inside a Mate status reads the Mate's state from HQ for each lease group's change (docs/spec-mate.md §10.10).
	if s.rtInfo.InContainer {
		leaseOpts := []tools.LeaseOption{tools.WithLeaseBackground(s.stopped, s.background.Go)}
		tools.RegisterLease(s.server, s.client, httpClient, projectID, stateDir, ops.NewSwarmFactory(httpc.Within(ops.LeaseCallTimeout)), s.mounter, s.sshDeployer, s.rtInfo,
			leaseOpts...)
	}

	// Container-only: zerops_browser wraps agent-browser with a guaranteed
	// open→work→close lifecycle. agent-browser is pre-installed in the ZCP
	// container but absent from local dev machines, so the tool is gated on
	// both container detection AND binary presence on PATH.
	canBrowse := s.rtInfo.InContainer && ops.AgentBrowserAvailable()
	if canBrowse {
		tools.RegisterBrowser(s.server, stateDir, s.rtInfo.MateEnabled)
	}
	// A page the agent publishes is drawn in a Mate's conversation, read by
	// the Mate server from the state dir (docs/spec-mate.md §5.9): Mate-gated
	// like every mate-shaped effect (§2.0).
	if s.rtInfo.InContainer && s.rtInfo.MateEnabled && stateDir != "" {
		tools.RegisterPublishPage(s.server, stateDir, filepath.Dir(filepath.Dir(stateDir)), canBrowse)
	}
}

// Run starts the MCP server, framing JSON-RPC over the supplied writer
// (the real stdout captured before cmd/zcp repointed os.Stdout at stderr).
//
// We use an explicit IOTransport rather than mcp.StdioTransport because the
// latter reads the live os.Stdout at Connect time — and the serve path has
// already repointed os.Stdout to stderr so a stray dependency write (the
// zerops-go SDK's fmt.Println on transport errors) cannot corrupt the
// protocol. mcpStdout carries the real fd 1; everything else goes to stderr.
func (s *Server) Run(ctx context.Context, mcpStdout io.Writer) error {
	mcpRecorder, enabled, err := capture.NewMCPRecorderFromEnvironment()
	if err != nil {
		return fmt.Errorf("initialize raw MCP capture: %w", err)
	}
	transport := mcpTransport(mcpStdout)
	if enabled {
		transport.Reader = capture.WrapMCPReader(transport.Reader, mcpRecorder)
		transport.Writer = capture.WrapMCPWriter(transport.Writer, mcpRecorder)
	}

	runErr := s.server.Run(ctx, transport)
	if enabled {
		runErr = errors.Join(runErr, mcpRecorder.Close(mcpCaptureStatus(runErr)))
	}
	// The session ended (its input closed, or a signal ended ctx): the
	// server's own work stops, and what is in flight gets to finish and
	// record before the process exits (exitDrainBound).
	s.stopWithin(exitDrainBound)
	return runErr
}

// mcpTransport builds the stdio transport: stdin in, the supplied writer out.
// The writer is wrapped in a no-op closer (mirroring the SDK's own
// nopCloserWriter) so the SDK's connection teardown does not close fd 1.
func mcpCaptureStatus(runErr error) string {
	if runErr == nil || errors.Is(runErr, context.Canceled) || errors.Is(runErr, io.EOF) || strings.HasSuffix(runErr.Error(), "server is closing: EOF") {
		return capture.CaptureComplete
	}
	return capture.CapturePartial
}

func mcpTransport(mcpStdout io.Writer) *mcp.IOTransport {
	return &mcp.IOTransport{Reader: os.Stdin, Writer: nopWriteCloser{mcpStdout}}
}

// nopWriteCloser is an io.WriteCloser whose Close is a no-op, used to hand
// the real stdout to the MCP transport without surrendering its lifecycle.
type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// MCPServer returns the underlying MCP server (for testing).
func (s *Server) MCPServer() *mcp.Server {
	return s.server
}

const methodCallTool = "tools/call"

// observe returns middleware that counts tool calls, logs timing at Info
// level, and — the sole telemetry tap point (spec §5.3) — emits a
// wire.EventToolCall AFTER the handler returns, never in its response path.
func (s *Server) observe() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != methodCallTool {
				return next(ctx, method, req)
			}
			s.calls.Add(1)
			start := time.Now()
			result, err := next(ctx, method, req)
			elapsed := time.Since(start)
			s.logger.Info("tool call", "ms", elapsed.Milliseconds())
			s.emitToolCallTelemetry(req, result, elapsed.Milliseconds())
			return result, err
		}
	}
}

// followRecipe returns middleware that tells the recipe follower of every
// tool call: as it starts, before the handler can move what the follower
// reads, and once the handler returned, whether the call failed — an error
// result, or none at all. The handler's answer goes back as it was; the
// follower never waits on a pass. A server with no follower tells nothing.
func (s *Server) followRecipe() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != methodCallTool || s.recipeFollower == nil || req == nil {
				return next(ctx, method, req)
			}
			raw, ok := req.GetParams().(*mcp.CallToolParamsRaw)
			if !ok || raw == nil {
				return next(ctx, method, req)
			}
			answered := s.recipeFollower.Watch(raw.Name, raw.Arguments)
			result, err := next(ctx, method, req)
			ctr, isTool := result.(*mcp.CallToolResult)
			answered(err != nil || !isTool || ctr == nil || ctr.IsError)
			return result, err
		}
	}
}

// runLocalAutoAdopt performs the eager local-env state bootstrap and
// always returns a current-state note for MCP instructions:
//
//   - Empty state dir → run LocalAutoAdopt, then format the just-written
//     state.
//   - Already-adopted state → re-list metas and re-format. Pre-Phase-10
//     this returned "" on the second call; agents joining an existing
//     adopted project never saw the actionable hint and could still
//     bounce off the local-only-with-runtimes case without the
//     adopt-local prompt.
//
// Errors are logged but non-fatal — we'd rather start the server with a
// missing note than fail startup on a transient API hiccup.
func runLocalAutoAdopt(ctx context.Context, client platform.Client, projectID, stateDir string, logger *slog.Logger) string {
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		logger.Warn("auto-adopt: list metas failed", "err", err)
		return ""
	}
	if len(metas) == 0 {
		if _, adoptErr := workflow.LocalAutoAdopt(ctx, client, projectID, stateDir); adoptErr != nil {
			logger.Warn("auto-adopt: adoption failed", "err", adoptErr)
			return ""
		}
		metas, err = workflow.ListServiceMetas(stateDir)
		if err != nil {
			logger.Warn("auto-adopt: re-list metas failed", "err", err)
			return ""
		}
	}

	projectName := ""
	if project, projectErr := client.GetProject(ctx, projectID); projectErr == nil && project != nil {
		projectName = project.Name
	} else if projectErr != nil {
		logger.Warn("auto-adopt: get project failed", "err", projectErr)
	}

	services, err := client.ListServices(ctx, projectID)
	if err != nil {
		logger.Warn("auto-adopt: list services failed", "err", err)
		return workflow.FormatLocalStateNote(metas, nil, projectName)
	}
	return workflow.FormatLocalStateNote(metas, services, projectName)
}

// logLevel returns the slog level from ZCP_LOG_LEVEL env var (default: debug).
func logLevel() slog.Level {
	switch strings.ToLower(os.Getenv("ZCP_LOG_LEVEL")) {
	case "warn":
		return slog.LevelWarn
	case "info":
		return slog.LevelInfo
	case "error":
		return slog.LevelError
	default:
		return slog.LevelDebug
	}
}
