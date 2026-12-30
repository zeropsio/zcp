// Package tools — workflow dispatcher entry point.
//
// inline string literals across this file because they are pinned at
// AST level by TestWorkflowActions_WAVocab_DispatcherMatchesTheVocabulary,
// TestAtomLintAcceptedStrategiesMatchGate, and
// TestAtomLintAcceptedWorkflowsMatchDispatcher. Promoting to constants
// would break the pin since those tests inspect *ast.BasicLit nodes. goconst
// is excluded for this file in .golangci.yaml for the same reason.
package tools

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/content"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/workflow"
)

const (
	workflowBootstrap = workflow.WorkflowBootstrap
	workflowDevelop   = workflow.WorkflowDevelop
	// workflowRecipe survives only as a redirect token: the retired v2
	// recipe sub-mode is rejected with routing to bootstrap (consumption)
	// and the ZCP_AUTHORING gate (authoring). Installed agents may still
	// carry workflow="recipe" references in their project CLAUDE.md.
	workflowRecipe = "recipe"
	workflowExport = "export"
	// workflowLaunchProduction routes through handleLaunchProduction (Phase D)
	// for the dev/stage → prod transition. Stateless read-side narrowing
	// (scope-prompt / classify-prompt / ready-to-launch) plus a mutation
	// pipeline (launching / failed / launched) gated by token acquisition:
	// a delegated mint (ZCP mints from a one-time platform delegation on
	// the user's ConfirmLaunch) or an explicit user-supplied LaunchKey,
	// which always takes precedence when present.
	workflowLaunchProduction = "launch-production"
	// actionGitPushSetup names the chained recovery action shared by the
	// launch gate blockers + credentialsRequired asks.
	actionGitPushSetup   = "git-push-setup"
	actionDescribeChange = "describe-change"
)

// WorkflowInput is the input type for zerops_workflow.
type WorkflowInput struct {
	// Legacy: workflow name for static guidance (backward compat).
	Workflow string `json:"workflow,omitempty" jsonschema:"Workflow name: bootstrap, develop, export, launch-production, or pool-migrate."`

	// Multi-action fields.
	Action      string                     `json:"action,omitempty"      jsonschema:"Orchestration action: start (workflow=bootstrap in a Mate is one call with intent, repository, code and plan; elsewhere two-phase: first call without route returns kind=\"route-menu\" with ranked options, second call with route=<chosen> commits the session and returns kind=\"session-active\"; agents key off the kind field instead of guessing from field presence), complete, skip, status, close, reset, resume, list, route, close-mode (set per-pair CloseDeployMode auto/manual), git-push-setup (not in a Mate: verify + configure git-push — pass service + remoteUrl + gitToken in container mode; auth probed BEFORE any state is written), build-integration (not in a Mate: wire ZCP CI — pass service + integration), group-recipe (Mate only: propose the recipe tiers HQ lacks, returning the change), open-change (Mate only: open your pushed branch's change in HQ — pass title, description, and branch or service; task when the Draft does the Board task Mate named), describe-change (Mate only: write an open Draft's description in HQ as a working note — pass description; branch or service if several; handover=true hands the Draft over once the requested work is committed and pushed, parts=\"<part>,…\" with it naming the parts the work changes), close-change (Mate only: close your abandoned or folded change by branch or service), connect-computer (Mate only: the next step to connect the person's own computer, a Mac, Windows PC or Linux machine), adopt-local, set-default-setup (write the target service's PrimarySetupName/StageSetupName — resolves requiresSetupInput blockers; pass targetService + setup), record-deploy (stamp FirstDeployedAt for an externally-deployed service — zcli/CI/CD bridge; pass targetService), release (in a Mate: hand off to the person; otherwise: tag + push user-confirmed releaseVersion from a clean, pushed source; pass service and omit releaseVersion for guidance), pool-env (pool-migrate's env step: zcp copies the dev's env to its pool), retire (pool-migrate's last step: deletes the old dev service, diagnosed first)."`
	Intent      string                     `json:"intent,omitempty"      jsonschema:"Non-empty user intent for start action (what you want to accomplish); required for every develop start."`
	Attestation string                     `json:"attestation,omitempty" jsonschema:"Description of what was verified or accomplished (required for complete actions)."`
	Step        string                     `json:"step,omitempty"        jsonschema:"Bootstrap step name for complete/skip actions (discover, provision, close)."`
	Plan        []workflow.BootstrapTarget `json:"plan,omitempty"        jsonschema:"Structured service plan. In a Mate pass it with action=\"start\" workflow=\"bootstrap\": {runtime: {devHostname: \"<part>pool\", type}, dependencies: [{hostname, type}]} per part, the rest filled in. Elsewhere submit it via action=\"complete\" step=\"discover\" — NOT accepted on action=\"start\" (start commits the route only; the plan is produced during the discover step from route-specific materials and submitted on the next call). route=adopt: OMIT plan and pass scope=[\"hostname\",...] to derive from exactly those live adoptable services; submit a plan only to override the derived shape (e.g. adopt a dev/stage pair as bootstrapMode=standard). route=recipe: OMIT plan to accept the recipe's derived shape; submit a plan ONLY to rename a colliding runtime hostname or flip a managed dependency to resolution=EXISTS — type, mode and pairing are the recipe's and are derived, not authored. Shape: array of {runtime: {devHostname, type, bootstrapMode, stageHostname?, isExisting?}, dependencies: [{hostname, type, mode?, resolution}]}. A managed type's variant (postgresql:single@18 or :ha) is its mode; mode is HA, NON_HA or single (= NON_HA), and object storage takes none. bootstrapMode is REQUIRED (dev|simple|standard). bootstrapMode and stageHostname MUST nest inside the runtime object — flattened top-level placement is hard-rejected with an actionable diagnostic. resolution: CREATE (new service), EXISTS (already in project), SHARED (created by another target in this plan). stageHostname: required for bootstrapMode=standard (no hostname-suffix derivation); explicit per-runtime stage hostname (e.g. devHostname=appdev, stageHostname=appstage)."`
	Code        string                     `json:"code,omitempty"        jsonschema:"Mate, start workflow=bootstrap with a plan: where the parts' code comes from — the https address of its repository, the path of a git bundle or zip with its .git the person attached (#branch after it), or \"new\" when you write it. Pass it when the task names a repository or attaches one."`
	Reason      string                     `json:"reason,omitempty"      jsonschema:"Reason for skipping a step (skip action). Defaults to 'skipped by user'."`
	SessionID   string                     `json:"sessionId,omitempty"   jsonschema:"Session ID for resume action."`
	CloseModes  map[string]string          `json:"closeMode,omitempty"   jsonschema:"Per-service close-deploy-mode map for action=close-mode (e.g. {\"appdev\":\"auto\"}). Valid values per service: auto (zcli push direct on develop close), manual (ZCP yields close orchestration). Delivery via git push is a separate dimension — run action=git-push-setup (works under either close-mode)."`
	Integration string                     `json:"integration,omitempty" jsonschema:"ZCP-managed CI integration value for action=build-integration: 'webhook' (Zerops dashboard OAuth — Zerops pulls + builds on git push), 'actions' (GitHub Actions workflow runs zcli push from CI), or 'none' (no ZCP-managed integration; user may have independent CI/CD that ZCP doesn't track)."`
	RemoteURL   string                     `json:"remoteUrl,omitempty"   jsonschema:"Remote git repository URL for action=git-push-setup confirm step. Passed after the walkthrough atom completes; HTTPS only in container env (https://github.com/owner/repo). Omit on first call to receive env-aware setup atom."`
	Service     string                     `json:"service,omitempty"     jsonschema:"Single-target runtime service hostname for action=git-push-setup, action=build-integration, action=open-change, action=describe-change, action=group-recipe (propose that service or part in the tiers) and workflow=pool-migrate (the dev service to move). Pair-keyed lookup honors stage hostnames (one ServiceMeta per dev/stage pair, indexed by either hostname)."`
	Pool        string                     `json:"pool,omitempty"        jsonschema:"Only for workflow=pool-migrate: the part's pool hostname when not <stem>pool; pass it on every call."`
	BuildTarget string                     `json:"buildTarget,omitempty" jsonschema:"Optional for action=build-integration: pair hostname CI should build to, overriding the standard-pair default (stage receives builds). Set to the dev/push-source hostname to wire CI directly on it."`
	GitToken    string                     `json:"gitToken,omitempty"    jsonschema:"Fine-grained PAT for action=git-push-setup confirm step (container env only). Required when remoteUrl is set in container mode. Handler probes the token against the remote BEFORE writing the service-scope secret or restarting — failed probe leaves project state untouched. Never echoed back in any response or state file."`
	TrackedRef  string                     `json:"trackedRef,omitempty"  jsonschema:"Optional tracked ref for action=git-push-setup confirm (the branch stage/prod builds from). Overrides auto-detection; omit to let ZCP detect it. Recorded once."`
	Scaling     string                     `json:"scaling,omitempty"     jsonschema:"For action=group-recipe: propose this service hostname's scale into the group recipe's tiers."`
	FrontDoor   string                     `json:"frontDoor,omitempty"   jsonschema:"For action=group-recipe: the hostname of the part people open (the storefront, not its API), which Mate names as the application's address. Name it only when you know which part people open; never guess, and never ask the person unprompted; when the person asks (from Places), ask them which part people open and name it."`
	MateOnly    map[string]bool            `json:"mateOnly,omitempty"    jsonschema:"For action=group-recipe: the person's answer to what serves only this Mate — {\"<host>\": true} keeps a utility or stage (and a volume only it uses) on the AI Agent tier, false carries it in Stage and Small Production. Never without the person."`
	Keep        map[string]string          `json:"keep,omitempty"        jsonschema:"For action=group-recipe with branch=: the person's answer to the entries main and that branch each have their own way, by the names zcp gave them — {\"<tier>: <entry>\": \"main <code>\"} keeps main's, \"branch <code>\" writes the branch's, the code as zcp's line shows it. Never without the person."`
	Description string                     `json:"description,omitempty" jsonschema:"Markdown for action=open-change or describe-change. Say what the change does and why, the files, configuration and ports it touches, and how you checked it. It may show a kept zerops_browser screenshot as ![what it shows](shot-N), as your answer in the conversation can, or, on describe-change, name the Draft's pages in shoot. Describe the current Draft revision: it replaces the change's description, and the answer's replaced repeats what it left out. Leave it out on describe-change to keep the description the change has."`
	Title       string                     `json:"title,omitempty"       jsonschema:"For action=open-change and describe-change: what this repository's change does, one line of a few words (max 120) — its own title, not the whole task. group-recipe with branch=: your setup change's title."`
	Branch      string                     `json:"branch,omitempty"      jsonschema:"For action=open-change, describe-change and close-change: the change's branch, as pushed. group-recipe: your branch for a tier edit."`
	Task        string                     `json:"task,omitempty"        jsonschema:"For action=open-change: the Board task id Mate gave you, only when this Draft does that task's work; omit for any other work."`
	Force       FlexBool                   `json:"force,omitempty"       jsonschema:"Discard-and-replace flag for action=start workflow=develop. Required when the active session's services include a CloseDeployMode ∈ {manual, unset} and the new intent differs — auto-close cannot fire on those services, so the prior session needs an explicit close (or a force-discard via this flag) before a fresh session takes over (deploy-decomp P6 §3.4 Scenario D). action=retire: leave the unsaved work wouldDestroy names, once the person agreed by name."`

	ExpectedHead string `json:"expectedHead,omitempty" jsonschema:"For describe-change: the pushed commit the description is for, whole or abbreviated as git prints it. Refuses when the addressed copy has moved."`
	// Try is the result's pages, carried in the description's revision.
	Try []TryPage `json:"try,omitempty" jsonschema:"describe-change: the pages the change's card opens for this result, first the one a person checks first, each {setup, page} for a page the service's .zcp/links.jsonl declares or {setup, path, caption} for a page of this result only (port only where the service has several HTTP listeners; repo only for another repository's service). Name only pages your own browser check showed. It ends with this description: pass it again with the next one. Without it the card opens each service's usual page. A page every Draft of the service has belongs in .zcp/links.jsonl (zcp links set page), not here."`
	// Shoot is the pages of the Draft describe-change pictures itself
	// (hq_change_shoot.go).
	// Handover and Parts are describe-change's handover (hq.ChangeEdit).
	Handover FlexBool `json:"handover,omitempty" jsonschema:"For describe-change: true hands the Draft over at the heads your copies stand on, once the requested work is committed and pushed; then Mate offers it to the person. Without it the description is a working note and the Draft stays working."`
	Parts    string   `json:"parts,omitempty"    jsonschema:"For describe-change with handover=true: every part the change changes since main, an earlier hand-over's too, comma-separated, each by its main's preview hostname (apistage,webstage). The person's acceptance builds them, with every part that calls them. Pass the string [] if no existing part changed. Leave it out to name every part of the change's repositories."`
	// Scope and Combine are describe-change's placement (hq.ChangeEdit).
	HandoverScope string      `json:"handoverScope,omitempty" jsonschema:"For describe-change with handover=true: added when the handover brings work the person never accepted into a Draft (it ends an acceptance the Draft holds, so the person accepts again), repair when it repairs the Draft's failed build or clash. Leave it out for the Draft's own requested work."`
	Combine       []int       `json:"combine,omitempty"       jsonschema:"For describe-change: the numbers of this Mate's open changes this change carries as one Draft with it, as HQ answers a hand merge (keep it as one Draft); [] declares none."`
	Shoot         []DraftShot `json:"shoot,omitempty"         jsonschema:"describe-change only (open-change refuses it: open the change, then describe it with shoot): pages of the Draft for zcp to picture with its own browser where the Draft's copy serves it, at most 4, each {path, caption, waitFor?}; zcp waits for each page's load and in-frame images and for waitFor's text when given, and for a dev server still starting when no copy's runs; each picture is appended to the description as ![caption](shot-N). A page that does not answer refuses the describe, naming it and why."`

	// Repository is the HQ repository every part of a Mate's plan shares
	// (docs/spec-mate.md §2.8b B-9): one plan, one repository.
	Repository string `json:"repository,omitempty" jsonschema:"Mate, with plan: the HQ repository all its parts share; one part defaults to its name."`

	// CopyGitToken is the person's yes to the pool getting the dev service's
	// GIT_TOKEN, on the env step outside a Mate (docs/spec-workflows.md §13
	// PM-4). zcp reads and writes the value itself; it never crosses the call.
	CopyGitToken FlexBool `json:"copyGitToken,omitempty" jsonschema:"For action=pool-env outside a Mate: true once the person said yes to the pool getting the dev service's GIT_TOKEN; zcp copies it, never you."`

	// Bootstrap route selection. The first call to action=start workflow=bootstrap
	// omits these — the engine returns a ranked list of route options. The LLM
	// picks one and calls start again with route set.
	Route      string `json:"route,omitempty"      jsonschema:"Bootstrap route: adopt, recipe, classic, or resume. In a Mate classic, with the plan. Elsewhere omit on first start call to receive ranked route options; set on second call to commit the chosen route."`
	RecipeSlug string `json:"recipeSlug,omitempty" jsonschema:"Recipe slug when route=recipe (pick one from the discovery response's routeOptions[].recipeSlug)."`

	// RecipeNarrow opts a standard recipe into a dev-only provision at
	// action="complete" step="discover" (route=recipe). Set ONLY when the user
	// explicitly asked for dev only — never as a default. See RecipeNarrowDevOnly.
	RecipeNarrow string `json:"recipeNarrow,omitempty" jsonschema:"Recipe route only (action='complete' step='discover'): set to 'dev-only' to narrow a STANDARD recipe to a dev-only provision — the dev container + managed deps are created and the paid stage is skipped (PlanModeDev, no promote target). Use ONLY when the user explicitly asked for dev only; omit to provision the recipe's full shape. Rejected (with the reason) for recipes that are already simple/dev or have no single standard pair."`

	// Develop/adopt workflow scope. For develop start, the runtime service
	// hostnames this task works on. For bootstrap route=adopt complete
	// step=discover with an omitted plan, the runtime service hostnames to
	// adopt; empty scope lists candidates and commits nothing.
	Scope []string `json:"scope,omitempty" jsonschema:"Targets in scope. Required for action='start' workflow='develop' and for action='complete' step='discover' route=adopt when plan is omitted. In a linked Mate an edit may name a pair's dev pool, a lease alias, or a running dev half. A deploy scopes runtime services and its tracked session auto-closes when each required service is deployed and verified. Adopt derives from exactly these live adoptable hostnames; empty scope lists candidates and commits nothing."`

	// OutOfScope marks declared services that must NOT block this session's
	// auto-close (RC-B). Use when the user scoped the task to part of a
	// standard pair — e.g. "redesign the dev homepage, leave staging as it is"
	// → outOfScope=["appstage"]. The standard-pair stage half is auto-included
	// in scope by default (so the common promote-to-stage flow still completes
	// only when stage is deployed); listing it here flips it to a visible,
	// non-blocking reminder so the session can auto-close on the dev half alone.
	// At least one declared service must remain required.
	OutOfScope []string `json:"outOfScope,omitempty" jsonschema:"Hostnames to exclude from this session's auto-close requirement (action='start' workflow='develop'). For dev-only work on a standard pair where the user said leave staging untouched: list just the dev half in scope (scope=[\"appdev\"]) and the stage half here (outOfScope=[\"appstage\"]) — the stage half is auto-included into scope, so you do NOT need to repeat it in scope. Excluded services stay visible as non-blocking reminders. At least one service must remain required."`

	// TargetService is used by action="adopt-local" to specify which
	// Zerops runtime service should be linked as this local project's
	// stage, by action="record-deploy" to stamp FirstDeployedAt on a
	// specific service's meta, and by workflow="export" (action="start")
	// to identify the runtime service to package into a self-referential
	// single-repo bundle. Resolves the ambiguity that surfaces when
	// multiple runtimes exist in the project.
	TargetService string `json:"targetService,omitempty" jsonschema:"Runtime service hostname. Used by: action=\"adopt-local\" (local env stage link target — must be a live runtime service, not managed); action=\"record-deploy\" (external-deploy ack target — stamps FirstDeployedAt on its ServiceMeta, no-op when meta is missing); workflow=\"export\" (the runtime service to package into a self-referential single-repo bundle — buildFromGit + zerops.yaml + code); workflow=\"launch-production\" (the runtime service to promote into the new production project — pair-keyed dev-half hostname; in a container a stage-half is normalized to the dev half)."`

	// EnvClassifications carries the per-env user-resolved classification
	// bucket map for workflow="export" Phase B. Empty on the first
	// export calls (classify prompt); populated on the publish call
	// after the user accepts or corrects the per-env review table per
	// plan §3.4. Keys are env var names; values are one of
	// "infrastructure" / "auto-secret" / "external-secret" /
	// "plain-config" / "exclude" (see topology.SecretClassification).
	// Stateless per-request input — no server-side persistence, agent
	// threads it across calls.
	EnvClassifications map[string]string `json:"envClassifications,omitempty" jsonschema:"Export and launch-production workflows: per-env classification map. Keys are env var names; values are one of 'infrastructure' (drops from the bundle's vault; keeps ${...} reference in zerops.yaml), 'auto-secret' (emits <@generateRandomString>, sensitive), 'external-secret' (emits the REPLACE_ME placeholder, sensitive), 'plain-config' (verbatim literal), 'exclude' (stale env no longer used by the app — drops entirely, no value and no ${...} reference; verify nothing references it before excluding). Empty on first calls (read-side narrowing); populated on the publish call after the agent surfaces the per-env review table and the user accepts or corrects."`

	// ConfirmDestructive is the diagnose-before-destruct ack used by
	// `action="reset"` for `workflow="launch-production"` (FIX 1 PR 2).
	// The first call without this field returns a `wouldDestroy` payload
	// listing the launch state-file path + target project name; the agent
	// reads the payload, then re-calls with this field populated to match
	// `operation="launch-production-reset"` + `acknowledgedTargets=[<targetProjectName>]`.
	// Same shape as the import-override gate; structure pinned in
	// internal/tools/destructive_ack.go.
	ConfirmDestructive *DestructiveAck `json:"confirmDestructive,omitempty" jsonschema:"Diagnose-before-destruct acknowledgment. Required on the second call after action=\"reset\" workflow=\"launch-production\" or action=\"retire\" (also used by zerops_import override). Set operation to the wouldDestroy.operation echoed in the first-call refusal, and acknowledgedTargets to the same hostname / target-project-name set."`

	// Launch-production workflow (Phase D.1 read-side, D.2 mutation).
	// Per-request inputs threaded across calls — same stateless pattern
	// as export's WorkflowInput.{TargetService, EnvClassifications}.
	ProductionProjectName string   `json:"productionProjectName,omitempty" jsonschema:"Launch-production only: target project name in Zerops. Must not collide with existing projects in the org. Required for ready-to-launch."`
	Region                string   `json:"region,omitempty"                jsonschema:"Launch-production only: target region code (default 'eu-central')."`
	ProdOperation         string   `json:"prodOperation,omitempty"         jsonschema:"Bring-up management operation for action=prod-ops: which operation to run on the launched production project. One of: status, logs, env-keys, restart, stop, start, scale (container range via runtimeScaling={host:{minContainers,maxContainers}}), enable-subdomain (prod service's zerops.app subdomain, off by default), delete-service. Every call also needs productionProjectName; the launch-window token is read from the secret this launch staged on the source push service (pass launchKey, which wins, only when that secret is gone or refused)."`
	CorePackage           string   `json:"corePackage,omitempty"           jsonschema:"Launch-production only: production project core tier. SERIOUS (dedicated core) is the default and recommendation for production; LIGHT (shared core) is an allowed cheaper choice — the readiness check surfaces a recommendation, never a block."`
	KeepNonHA             []string `json:"keepNonHa,omitempty"             jsonschema:"Launch-production: HA-capable managed hostnames to keep NON_HA. Storage/single-only services are excluded."`
	// LaunchKey is the Zerops API token with project-creation permission
	// used during the mutation window — the FALLBACK acquisition path,
	// used when no platform delegation is available (see ConfirmLaunch
	// for the primary, delegated path). Generated by the user in Zerops
	// dashboard (Settings → Access Tokens Management → Custom access per
	// project + Allow creating projects toggle ON), passed on the publish
	// call only, and discarded after launched/failed status. P-LP-1 is
	// enforced at the OUTPUT boundary — no field on
	// launchProductionResponse, launchState, or launchAuditEntry carries
	// this value, and the auth-failure error wrapper never echoes it.
	// The input tag accepts the field so the mcp-go schema exposes it
	// (without this, the agent gets "unexpected additional properties
	// [launchKey]" on every call).
	LaunchKey string `json:"launchKey,omitempty" jsonschema:"Launch-production publish only: the Zerops integration token with project-creation permission, passed ONCE on the mutation call (ready-to-launch → launching). The workflow stages it; later launch-window calls re-read the staged copy, so re-pass it, and it wins, only when that copy is gone or is another launch's. ZCP holds it in memory per invocation — never persisted to state, audit log, or response payloads."`
	// ConfirmLaunch is the delegated-mint publish trigger — the platform
	// alternative to a user-supplied LaunchKey
	// (plans/archive/token-delegation-implementation-spec-2026-07-10.md
	// D-4). Set true ONLY after the
	// user's explicit go-ahead; the mutation then resolves a launch
	// token from the token's platform delegation itself (list → mint,
	// D-3: late, exactly once, after every refusal gate) instead of
	// asking for a value. If LaunchKey is also supplied, LaunchKey wins
	// and no delegation is consulted (D-5) — zero delegation API calls.
	ConfirmLaunch FlexBool `json:"confirmLaunch,omitempty" jsonschema:"Launch-production publish only: set true ONLY after the user explicitly confirmed launching production via the delegated-token path (ZCP mints the launch token from the user-granted one-time platform delegation; no token value crosses the conversation). If launchKey is also provided, launchKey wins and no delegation is consumed."`
	// ExistingProjectID + ExistingProdToken together drive the launch-
	// production existing-project mutation path (plans/workflow-family-
	// architecture-2026-05-14.md §6.2 + §6.6). When both set, the
	// workflow imports services into an existing target project instead
	// of creating a fresh one — Phase 6b will add the Q1 method prompt
	// that emits these fields explicitly; Phase 2c plumbing accepts
	// them already.
	ExistingProjectID string `json:"existingProjectId,omitempty" jsonschema:"Launch-production existing-project path: ID of the pre-existing target project. Pairs with existingProdToken (the project-scoped Zerops token for that project)."`
	// ExistingProdToken — same credential-handling rules as LaunchKey:
	// P-LP-1 invariant (never persisted to state/response/audit log).
	// Pinned by sentinel scans + TestExistingProdToken_NeverInResponse.
	ExistingProdToken string `json:"existingProdToken,omitempty" jsonschema:"Launch-production existing-project path: project-scoped Zerops API token for the existing target project, generated in that project's dashboard. MUST be scoped to exactly one project matching existingProjectId — ZCP validates scope before mutation. Held in memory for the workflow invocation only; never persisted to state, audit log, or response payloads."`
	// SkipPipelineSetup is the launch-production v1 escape hatch: when
	// true, the handler skips the configuring-pipeline status check and
	// proceeds directly to launched. Use when the user explicitly does
	// not want ongoing CD configured for the new prod project (manual
	// `zcli push` workflow, or pre-existing integration the user wants
	// preserved). See plans/archive/production-lifecycle-part2-2026-05-12.md §5.5.
	SkipPipelineSetup FlexBool `json:"skipPipelineSetup,omitempty" jsonschema:"Launch-production only: skip configuring-pipeline status and proceed straight to launched. Use when ongoing CD setup is not wanted (manual zcli push only)."`
	// ConfirmFunctional is the explicit user ack for
	// action="confirm-production": the production project has been
	// verified fully functional (first release live + smoke check done),
	// so the launch window may close — the token this launch
	// staged is deleted and further launch-window operations stop
	// resolving a token.
	ConfirmFunctional FlexBool `json:"confirmFunctional,omitempty" jsonschema:"confirm-production only: explicit user acknowledgment that the production project is verified fully functional (first release live on the prod runtimes + smoke check passed). Closing the launch window DELETES the token this launch staged. Ask the user before setting true."`
	// SkipStageRecommendation acks the no-stage consent question on the
	// launch scope-prompt (proceed with direct promotion).
	SkipStageRecommendation FlexBool `json:"skipStageRecommendation,omitempty" jsonschema:"Launch-production only: acknowledge the stage-first recommendation and proceed with direct promotion of a no-stage runtime."`
	// ManagedDeps records the per-dependency include/exclude decisions
	// for the production bundle (gap plan P2.0 — the 'jen weather' case:
	// unreferenced managed services must be excludable).
	ManagedDeps map[string]string `json:"managedDeps,omitempty" jsonschema:"Launch-production only: per-managed-dependency decision map {hostname: include|exclude}. Omitted deps default to include."`
	// RuntimeScaling records the consented production container counts
	// per promoted runtime (gap plan P2.1 — HA consent: 2 recommended,
	// 1 allowed with explicit consent, more for load).
	RuntimeScaling map[string]launchRuntimeScaling `json:"runtimeScaling,omitempty" jsonschema:"Launch-production only: per-runtime consented container counts {hostname:{minContainers,maxContainers}}. Default (no entry) applies the production HA floor of 2."`
	// ReleaseVersion applies only outside HQ; an HQ release is always handed
	// to the person in Mate. It confirms action="release" (the §7
	// source-side release act): vMAJOR.MINOR.PATCH, tagged at the
	// verified pushed HEAD. Empty → the handler returns release-prompt
	// with the suggested next version derived from the remote's tags.
	ReleaseVersion string `json:"releaseVersion,omitempty" jsonschema:"Release action outside HQ only (HQ always hands off to the person in Mate): the version tag to create (vMAJOR.MINOR.PATCH). Omit to get a release-prompt with the suggested next version; confirm with the user before re-calling with the value."`
	// ReleaseCommit is the commit a release-prompt of a pair keyed by its dev
	// pool named (docs/spec-workflows.md §10 P-LP-21): the confirming call
	// tags that commit only while it is still the origin's tip.
	ReleaseCommit string `json:"releaseCommit,omitempty" jsonschema:"Release of a pair whose dev half is a dev pool: the commit its release-prompt named, sent with releaseVersion; tagged only while still the origin's tip. Any other pair: optional, the release is refused when HEAD is another commit."`
	// PipelineTagRegex overrides the default tag-trigger regex
	// (^v\\d+\\.\\d+\\.\\d+$, the Zerops-documented production
	// recommendation). Surface only — the value is embedded in the
	// recommendation payload of the not-configured blocker so the agent
	// can echo it to the user when guiding dashboard setup. ZCP itself
	// never PUTs to the platform's integration endpoint in v1 (Path B).
	PipelineTagRegex string `json:"pipelineTagRegex,omitempty" jsonschema:"Launch-production only: tag-trigger regex to recommend when guiding dashboard setup (default '^v\\d+\\.\\d+\\.\\d+$')."`
	// ProdSetupNameOverride lets the agent point the launch composer at a
	// setup block named something other than "prod". Surfaces when the
	// source zerops.yaml uses generic-named blocks (e.g. `setup: app`,
	// `setup: appprod`, `setup: web`) instead of the canonical "prod".
	// Without this knob the source-control gate refuses every launch
	// attempt against a non-canonically-named source. Plumbs into
	// ops.LaunchBundleInputs.SetupName as well.
	ProdSetupNameOverride string `json:"prodSetupNameOverride,omitempty" jsonschema:"Launch-production only: override the source zerops.yaml setup name used as the production reference. Default 'prod' — set when the source uses a different name (e.g. 'app', 'appprod', 'web'). Source-control gate uses this name and the launch composer references it as the runtime's setup block."`

	// SkipBuildIntegration is the per-hostname acknowledgement for
	// build-integration-recommended warn-blockers raised by the
	// source-control gate. List the hostnames whose missing
	// `meta.BuildIntegration` the user has explicitly chosen NOT to
	// configure before promotion. Each subsequent gate evaluation
	// suppresses the warn for those hostnames so the workflow can
	// advance to classify-prompt. Hostnames not listed continue to
	// surface the warn until either configured or acknowledged.
	SkipBuildIntegration []string `json:"skipBuildIntegration,omitempty" jsonschema:"Launch-production only: source hostnames the user opted out of build-integration for. The warn does NOT block launch (workflow advances either way); listing a hostname only suppresses that warn on re-call."`

	// Promotables names the multi-runtime list of services the launch
	// composer promotes into the production project. Each entry's
	// Hostname accepts either the dev OR stage half of a standard
	// pair (the handler normalizes to the canonical dev-half via the
	// pair-keyed ServiceMeta). When empty, the handler falls back to
	// single-runtime promotion derived from TargetService (legacy /
	// single-promotable path). Composer emits one runtime services[]
	// entry per Promotables entry and deduplicates managed deps so
	// shared infra lands once.
	//
	// Production runtime hostnames are derived from each promotable's
	// dev-half hostname (`appdev` / `appstage` → `app`, `workerstage`
	// → `worker`) unless ProdHostname is set on the entry.
	Promotables []LaunchPromotableInput `json:"promotables,omitempty" jsonschema:"Launch-production only: list of runtimes to promote into the production project. Each entry's hostname accepts either the dev or stage half of a standard pair (handler normalizes). Empty list falls back to single-runtime promotion via targetService."`

	// MergeStrategy answers the hostnames an existing target project
	// already uses (existing-project launch path). Keys are prod-side
	// hostnames (after derivation); "skip" is the one value, and any other
	// leaves the conflict open.
	MergeStrategy map[string]string `json:"mergeStrategy,omitempty" jsonschema:"Launch-production existing-project only: per-prod-hostname conflict resolution. Keys are prod-side hostnames; the only value is 'skip', which keeps the existing service and drops the entry from the launch. A launch never replaces a service of the given project."`

	// Setup is the canonical zerops.yaml setup-block name for the
	// targetService runtime. Used by action="set-default-setup" to
	// resolve the requiresSetupInput / staleMetaSetup blocker by
	// writing ServiceMeta.PrimarySetupName explicitly. Validated
	// against any available zerops.yaml (workingDir for local mode,
	// per-service SSHFS mount for container mode) before the write.
	Setup string `json:"setup,omitempty" jsonschema:"Used by action=set-default-setup: canonical zerops.yaml setup-block name to write into the target service's local ServiceMeta as PrimarySetupName. Validated against any readable yaml (workingDir or per-service mount) before write — failure surfaces availableSetups so the agent can re-call with a corrected value."`

	// StageSetup is the canonical zerops.yaml setup-block name for the
	// targetService runtime's stage half (pair shapes only). When
	// supplied, writes ServiceMeta.StageSetupName. Singleton runtimes
	// (PlanModeDev / PlanModeSimple) ignore this field.
	StageSetup string `json:"stageSetup,omitempty" jsonschema:"Used by action=set-default-setup: optional stage-half setup-block name (pair shapes only). Writes ServiceMeta.StageSetupName when supplied. Singletons (dev/simple) ignore this field."`
}

// LaunchPromotableInput names one runtime to include in the launch
// bundle. The shape lets the agent override per-runtime production
// hostname / setup-block name on a per-promotable basis without
// forcing every multi-runtime launch through the same defaults.
type LaunchPromotableInput struct {
	// Hostname is the source-side hostname (dev OR stage half of a
	// pair; handler normalizes to dev-half via ServiceMeta).
	Hostname string `json:"hostname" jsonschema:"Source runtime hostname (dev or stage half of a pair). The handler normalizes to the canonical dev-half via the pair-keyed ServiceMeta lookup."`
	// ProdHostname overrides the derived production runtime name. When
	// empty, the handler derives via deriveProdHostnameFromSource:
	// strip the canonical `-dev` / `-stage` / `-worker` suffix and
	// fall back to the hostname itself.
	ProdHostname string `json:"prodHostname,omitempty" jsonschema:"Optional override for the production-side runtime hostname. Default derived from the source hostname (appdev/appstage → app, workerstage → worker); supply only when the convention does not produce the wanted name."`
	// ProdSetupNameOverride targets a specific zerops.yaml setup block
	// for this runtime in the production bundle. Default falls back to
	// WorkflowInput.ProdSetupNameOverride, then to canonical "prod".
	ProdSetupNameOverride string `json:"prodSetupNameOverride,omitempty" jsonschema:"Optional per-runtime override for the zerops.yaml setup block the production runtime references. Default per-input ProdSetupNameOverride (workflow-level), then canonical 'prod'."`
}

// workflowInputSchema derives the published InputSchema for zerops_workflow
// from WorkflowInput, then replaces the two FlexBool fields with the
// oneOf[boolean,string] shape. zerops_workflow is the only FlexBool-carrying
// tool that previously relied on schema inference (no explicit InputSchema):
// inference reflects FlexBool's underlying bool kind and publishes
// type:boolean, which the SDK validates BEFORE UnmarshalJSON — so force="true"
// (a stringified boolean from some agents) was rejected with a non-actionable
// schema error, the exact class FlexBool exists to absorb. Deriving (not
// hand-authoring) keeps the ~30 other fields' descriptions in sync with their
// struct tags. On the practically-impossible inference error we fall back to
// nil (inference); TestWorkflowInputSchema_FlexBoolPublished pins success.
func workflowInputSchema(rt runtime.Info) *jsonschema.Schema {
	s, err := jsonschema.For[WorkflowInput](nil)
	if err != nil || s == nil {
		return nil
	}
	patchFlexBoolProperty(s, "force")
	patchFlexBoolProperty(s, "skipPipelineSetup")
	patchFlexBoolProperty(s, "confirmLaunch")
	patchFlexBoolProperty(s, "copyGitToken")
	patchEnumProperty(s, "publicAccess", "auto", "subdomain", "none")
	// The plan runtime's codeVolume is derive-only: zcp sets up no new code
	// volume (docs/spec-mate.md §2.8a.4a), so it is not published, and a plan
	// still carrying it is refused by the schema, naming the field.
	unpublishProperty(s, "codeVolume")
	trimForMate(s, rt)
	return s
}

// unpublishProperty removes every property named key from the schema tree,
// wherever the inferred schema nests or references it, so the property is
// neither published nor accepted.
func unpublishProperty(s *jsonschema.Schema, key string) {
	seen := map[*jsonschema.Schema]bool{}
	var walk func(n *jsonschema.Schema)
	walk = func(n *jsonschema.Schema) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		if _, ok := n.Properties[key]; ok {
			delete(n.Properties, key)
			n.PropertyOrder = slices.DeleteFunc(n.PropertyOrder, func(k string) bool { return k == key })
			n.Required = slices.DeleteFunc(n.Required, func(k string) bool { return k == key })
		}
		for _, c := range n.Properties {
			walk(c)
		}
		for _, c := range n.Defs {
			walk(c)
		}
		walk(n.Items)
	}
	walk(s)
}

// patchEnumProperty gives every property named key in the schema tree (the
// plan runtime's, wherever the inferred schema nests or references it) an
// enum, so the allowed values are published rather than guessed.
func patchEnumProperty(s *jsonschema.Schema, key string, values ...string) {
	seen := map[*jsonschema.Schema]bool{}
	var walk func(n *jsonschema.Schema)
	walk = func(n *jsonschema.Schema) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		if prop := n.Properties[key]; prop != nil {
			prop.Enum = prop.Enum[:0]
			for _, v := range values {
				prop.Enum = append(prop.Enum, v)
			}
		}
		for _, c := range n.Properties {
			walk(c)
		}
		for _, c := range n.Defs {
			walk(c)
		}
		walk(n.Items)
	}
	walk(s)
}

// patchFlexBoolProperty replaces an inferred (type:boolean) property with the
// FlexBool oneOf[boolean,string] schema, preserving the inferred description.
func patchFlexBoolProperty(s *jsonschema.Schema, key string) {
	if s.Properties == nil {
		return
	}
	desc := ""
	if prop, ok := s.Properties[key]; ok && prop != nil {
		desc = prop.Description
	}
	s.Properties[key] = flexBoolSchema(desc)
}

// handleDevelopStart starts develop. Work starts here, so the Mate's pairs
// are made current first: a pair an older zcp left without stages gets them
// back before develop takes its scope (spec-mate §2.8a.4), and a dev service
// whose credential HQ revoked gets the current one. The group recipe is
// tried again here too — a recipe that could not be proposed at bootstrap
// (its code not in yet) is a step the Mate's setup is not done without, and
// a project that changed shape since (a pool migration) has tiers of zcp's
// own to propose anew (spec-mate §10.10).
func handleDevelopStart(ctx context.Context, projectID string, engine *workflow.Engine, client platform.Client, httpClient ops.HTTPDoer, schemaCache *schema.Cache, input WorkflowInput, stateDir string, rt runtime.Info, sshDeployer ops.SSHDeployer) (*mcp.CallToolResult, any, error) {
	report := reconcileMateRepositories(ctx, client, httpClient, sshDeployer, rt, stateDir, hqPassNow, schemaCache)
	report.lines = append(report.lines, tellHQOriginMoved(stateDir)...)
	var remotes func(app string) ([]hq.AppRepo, error)
	if hqc, linked := openHQ(httpClient, rt); linked {
		remotes = func(app string) ([]hq.AppRepo, error) {
			callCtx, cancel := context.WithTimeout(ctx, hqCallTimeout)
			defer cancel()
			return hqc.Once().AppRepos(callCtx, app)
		}
	}
	report.lines = append(report.lines, hqKeptOnGitHub(stateDir, mergeGuidanceOf(hqIdentity(rt).ReadMate(hq.MatePartApp)), remotes)...)
	// The passes above are done: nothing from here on changes a service, so
	// one read of the project's list serves the rest of the call.
	result, _, err := handleStart(ctx, projectID, engine, ops.ServicesOnce(client), schemaCache, input, rt, sshDeployer)
	return withRepositoryReport(result, report), nil, err
}

// workflowLaunchClause describes launch-production in zerops_workflow's
// description. A Mate's production is its application's, which the person
// makes and releases in Mate, so there the triggers route to the release
// handoff, and launch-production, which a Mate refuses, is not offered.
func workflowLaunchClause(rt runtime.Info) string {
	if rt.InContainer && rt.MateEnabled {
		return `launch-production (not in a Mate: there "go live", "release" and "deploy to prod" are action="release", the person's in Mate)`
	}
	return "launch-production (PROMOTE an existing working dev/stage Zerops project to a SEPARATE production Zerops project — bundle composition with HA managed deps + production runtime scaling + tag-trigger CD pipeline guidance + delegated-mint-first token trust model (a one-time platform delegation lets ZCP mint the launch token itself with no value crossing the conversation; an explicit launchKey is the fallback); trigger phrases the agent should route here: \"launch production\", \"deploy to prod\", \"promote to production\", \"make a production project\", \"create production environment\", \"transfer to prod\", \"go live\", \"udělej produkční projekt\", \"přesuň to na produkci\", \"nasaď to na prod\" — requires existing source dev/stage, NOT for greenfield-from-scratch which goes through workflow=\"bootstrap\")"
}

// describeOnlyRefusal refuses describe-change's own arguments on a call of
// another action; nil when it carries none.
func describeOnlyRefusal(input WorkflowInput) *platform.PlatformError {
	switch {
	case input.ExpectedHead != "":
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"expectedHead is for describe-change.", "Pass it with the description of the pushed revision.")
	case len(input.Shoot) > 0:
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"shoot is for describe-change.", "Open the change, then describe it with shoot.")
	case len(input.Try) > 0:
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"try is for describe-change: it is part of the change's words, and HQ judges it as it takes them.", "Open the change, then describe it with try.")
	case input.Handover.Bool():
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"handover is for describe-change: opening a change never hands it over.", `Hand the Draft over with zerops_workflow action="describe-change" handover=true once the requested work is done.`)
	case input.Parts != "":
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"parts is for describe-change with handover=true.", `Pass parts="<part>,…" with the handover.`)
	case input.HandoverScope != "" || input.Combine != nil:
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"handoverScope and combine are for describe-change.", `Open the change, then describe it with handoverScope or combine.`)
	}
	return nil
}

// workflowDescription is zerops_workflow's description. It offers
// git-push-setup and build-integration for CI/CD exactly where the handler
// accepts them (hqRepositoryActionsRefused); where a Mate refuses them it says
// CI/CD is HQ's and names neither as a step.
func workflowDescription(rt runtime.Info) string {
	first := "Orchestrate Zerops operations, including CI/CD setup (GitHub Actions or webhook deploys on git push: action=\"git-push-setup\", then action=\"build-integration\")."
	config := "Deploy and CI/CD configuration is three orthogonal actions: action=\"close-mode\" closeMode={hostname:value} sets the per-pair CloseDeployMode (auto/manual); action=\"git-push-setup\" service=hostname remoteUrl=URL gitToken=PAT (container) probes auth + writes GIT_TOKEN as a service-scope secret on the push source + syncs origin + stamps GitPushState=configured (probe-first: failed probe = NO state mutation); action=\"build-integration\" service=hostname integration=webhook|actions|none wires the ZCP-managed CI integration."
	afterStart := "|close-mode|git-push-setup|build-integration"
	recipe := ", INCLUDING projects starting from a Zerops recipe — pass intent describing your stack and the recipe match surfaces as a route option"
	inMate := ""
	if hqRepositoryActionsRefused(rt) {
		first = `Orchestrate Zerops operations. In a Mate, CI/CD is HQ's: HQ deploys the application's environments from its repository's commits, production gets a release the person approves in Mate (action="release" hands off), and a GitHub copy is zerops_mirror's ask; git-push-setup and build-integration do not run here.`
		config = `Deploy configuration is action="close-mode" closeMode={hostname:value}, which sets the per-pair CloseDeployMode (auto/manual).`
		afterStart = "|close-mode|group-recipe"
		recipe = ""
		inMate = " Inside a Zerops Mate, action=\"group-recipe\" proposes the recipe tiers the recipe repository's main in HQ lacks, composed from this project (tier directories with a whole-project import.yaml each), and returns the change — or says main already carries every tier; action=\"group-recipe\" scaling=<hostname> proposes that service's current scale into the tiers main already carries, as the Mate's recipe change; action=\"group-recipe\" service=<hostname> proposes a managed service this project gained (database, cache, storage…) into each tier main carries without it, or a part of the app added or removed, as the Mate's recipe change; action=\"group-recipe\" branch=<your branch> title=<what it does> opens your own setup change for an edit of the tiers no proposal makes, such as a service's settings (zerops_knowledge uri=\"zerops://playbooks/mate-application\", \"Changing the setup of Stage and production\"); action=\"group-recipe\" frontDoor=<hostname> names the part people open as the application's front door (when you know it, or when the person asks from Places: then ask them which part; never ask unprompted), in a change of the Mate's in the recipe repository; action=\"connect-computer\" says the next step to connect the person's own computer (Mac, Windows or Linux) for work that needs it, or to bring back one that stopped answering — call it again after the person does each step."
	}
	return first + " Call with action=\"start\" workflow=\"name\" for guidance; develop opens a tracked session for a deploy and answers an edit without one. Workflows: bootstrap (entry point for ANY new or adopted project" + recipe + "), develop (all development, deployment, fixing, investigating), export (turn a deployed service into a re-importable git repo with import.yaml + buildFromGit), " + workflowLaunchClause(rt) + ", pool-migrate (workflow=\"pool-migrate\" service=<dev> moves one part's dev service onto a dev pool: each call names the part's current step and the next call). " + config + inMate + " After start: action=\"complete|skip|status\" (step progression), action=\"reset|resume|list|route" + afterStart + "\"."
}

// RegisterWorkflow registers the zerops_workflow tool.
// rt carries the runtime detection (container vs local, self hostname, project
// ID from container env). selfHostname duplicates rt.ServiceName for handlers
// that haven't migrated yet — Phase 7 consolidates on rt.
// mounter enables auto-mounting runtime services after provision (nil in local env).
// sshDeployer enables post-mount git init on each runtime target
// (ops.InitServiceGit). Nil in local env — the post-mount hook skips naturally
// because mounter is also nil there (see autoMountTargets).
func RegisterWorkflow(srv *mcp.Server, client platform.Client, httpClient ops.HTTPDoer, projectID string, schemaCache *schema.Cache, engine *workflow.Engine, logFetcher platform.LogFetcher, stateDir, selfHostname string, mounter ops.Mounter, sshDeployer ops.SSHDeployer, rt runtime.Info, apiHost string, opts ...WorkflowOption) {
	var cfg workflowToolConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	// What each pool-migrate flow was sent, so its answers carry each
	// guidance atom once (workflow_pool_migrate_guidance.go).
	cfg.poolGuidance = newPoolMigrateGuidanceSent()
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "zerops_workflow",
		Description: workflowDescription(rt),
		Annotations: &mcp.ToolAnnotations{
			Title:          "Workflow orchestration",
			ReadOnlyHint:   false,
			IdempotentHint: false,
			OpenWorldHint:  boolPtr(false),
		},
		InputSchema: workflowInputSchema(rt),
	}, namingRepoConfigFile(engine, func(ctx context.Context, req *mcp.CallToolRequest, input WorkflowInput) (*mcp.CallToolResult, any, error) {
		if input.Action != actionDescribeChange {
			if refusal := describeOnlyRefusal(input); refusal != nil {
				return convertError(refusal), nil, nil
			}
		}
		// retire is pool-migrate's last step: stateless like the flow, and
		// it unmounts the dev and asks the pool's orchestrator about its
		// lease (workflow_pool_migrate_retire.go).
		if input.Action == "retire" {
			return handlePoolMigrateRetire(ctx, projectID, client, sshDeployer, mounter, cfg.swarm, input, stateDir, rt, cfg.poolGuidance)
		}
		// pool-migrate's other calls — the read side and the env step — run
		// with what the tool was configured with (poolMigrateHandler).
		if handler := poolMigrateHandler(input); handler != nil {
			return handler(ctx, poolMigrateDeps{
				projectID: projectID, client: client, ssh: sshDeployer, stateDir: stateDir, rt: rt,
				hqAddress: func() string { return hqAddress(rt) }, guidance: cfg.poolGuidance,
			}, input)
		}
		// New multi-action handler.
		if input.Action != "" {
			if held := workflowHeldByStart(ctx, client, input, rt); held != nil {
				return held, nil, nil
			}
			return handleWorkflowAction(ctx, projectID, engine, client, httpClient, schemaCache, logFetcher, input, stateDir, selfHostname, mounter, sshDeployer, rt, apiHost, cfg.standup.birth(ctx, req, schemaCache), cfg.swarm, cfg.work)
		}

		// Immediate workflows (export) may be fetched without action.
		// Orchestrated workflows (bootstrap, develop, recipe) always require
		// a session and must route through action="start".
		if input.Workflow == "" {
			return convertError(platform.NewPlatformError(
				platform.ErrInvalidParameter,
				"No workflow or action specified",
				`Use action="start" workflow="bootstrap|develop" for orchestrated workflows, or workflow="export" / workflow="launch-production" / workflow="pool-migrate" for the multi-call flows. Configure deploy via action="close-mode" / action="git-push-setup" / action="build-integration".`), WithRecoveryStatus()), nil, nil
		}
		// Export and pool-migrate are the stateless (no-session) workflows
		// reachable without an action, each with handler-side multi-call
		// narrowing. Every other workflow requires action="start".
		if input.Workflow == workflowExport {
			return handleExport(ctx, projectID, engine, client, input, sshDeployer, stateDir, rt)
		}
		// workflow="recipe" without action must not be steered INTO the
		// hard-blocked start combination — reuse the block's routing.
		if input.Workflow == workflowRecipe {
			return convertError(platform.NewPlatformError(
				platform.ErrInvalidParameter,
				"recipe workflow is not available on zerops_workflow",
				"To deploy FROM an existing recipe, use action=\"start\" workflow=\"bootstrap\" — the route menu surfaces recipe matches. "+
					"Recipe AUTHORING (publishing to the corpus) is maintainer tooling enabled by ZCP_AUTHORING=1."), WithRecoveryStatus()), nil, nil
		}
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("Workflow %q requires action=\"start\"", input.Workflow),
			fmt.Sprintf(`Use action="start" workflow=%q intent="..."`, input.Workflow)), WithRecoveryStatus()), nil, nil
	}))
}

// WorkflowOption configures RegisterWorkflow.
type WorkflowOption func(*workflowToolConfig)

type workflowToolConfig struct {
	swarm ops.SwarmFactory
	// standup is the server's one stand-up, nil outside a Mate: a Mate's
	// plan creates its parts pooled through it (pooled_part.go).
	standup *Standup
	// poolGuidance remembers the guidance each pool-migrate flow was sent.
	poolGuidance *poolMigrateGuidanceSent
	// work is the server's own background work: a handover's callers pass
	// that outlives the handover runs on it.
	work serverWork
}

// WithServerWorkForWorkflow gives the workflow tool the server's own
// background work: spawn runs on it, which the server's Stop waits for, and
// stopped closes at Stop.
func WithServerWorkForWorkflow(stopped <-chan struct{}, spawn func(func())) WorkflowOption {
	return func(c *workflowToolConfig) { c.work = serverWork{stopped: stopped, spawn: spawn} }
}

// WithStandupForWorkflow gives a Mate's plan the server's one stand-up, which
// creates the plan's parts pooled under its lock and status (pooled_part.go).
// nil, outside a Mate, gives it none.
func WithStandupForWorkflow(standup *Standup) WorkflowOption {
	return func(c *workflowToolConfig) { c.standup = standup }
}

// WithPoolOrchestratorsForWorkflow lets workflow actions ask a pool's
// orchestrator whether zcp's lease is still held before using it.
func WithPoolOrchestratorsForWorkflow(swarm ops.SwarmFactory) WorkflowOption {
	return func(c *workflowToolConfig) { c.swarm = swarm }
}

// handleEngineFreeAction answers the actions that run without the workflow
// engine; a nil result means input.Action is not one of them.
func handleEngineFreeAction(ctx context.Context, projectID string, client platform.Client, httpClient ops.HTTPDoer, logFetcher platform.LogFetcher, input WorkflowInput, stateDir string, rt runtime.Info) (*mcp.CallToolResult, any, error) {
	// record-deploy bridges manual deployers (zcli, CI/CD outside MCP) to
	// MCP-tracked state by stamping FirstDeployedAt on the meta. Workflow-
	// less — runs without an active session because external deployers may
	// have happened before any develop session existed.
	if input.Action == "record-deploy" {
		return handleRecordDeploy(ctx, KeptCallDeps{Client: client, HTTPClient: httpClient, LogFetcher: logFetcher, ProjectID: projectID, StateDir: stateDir, RtInfo: rt}, input)
	}
	// connect-computer is stateless: every call re-reads the Mate's
	// `computer status` (workflow_connect_computer.go), so it needs no engine.
	if input.Action == "connect-computer" {
		return handleConnectComputer(ctx, rt)
	}
	return nil, nil, nil
}

func handleWorkflowAction(ctx context.Context, projectID string, engine *workflow.Engine, client platform.Client, httpClient ops.HTTPDoer, schemaCache *schema.Cache, logFetcher platform.LogFetcher, input WorkflowInput, stateDir, selfHostname string, mounter ops.Mounter, sshDeployer ops.SSHDeployer, rt runtime.Info, apiHost string, birth *pooledBirth, swarm ops.SwarmFactory, work serverWork) (*mcp.CallToolResult, any, error) {
	work.schemas = schemaCache
	if result, _, err := handleEngineFreeAction(ctx, projectID, client, httpClient, logFetcher, input, stateDir, rt); result != nil || err != nil {
		return result, nil, err
	}
	if hqRepositoryActionsRefused(rt) && hqRepositoryActions[input.Action] {
		return hqRepositoryActionRefusal(input.Action), nil, nil
	}
	if engine == nil {
		return convertError(platform.NewPlatformError(
			platform.ErrNotImplemented,
			"Workflow engine not initialized",
			"Ensure ZCP is configured with a state directory"), WithRecoveryStatus()), nil, nil
	}

	switch input.Action {
	case "start":
		// Phase 3 — export workflow has handler-based orchestration that
		// MUST run for both invocation shapes (`workflow="export"` no-action
		// AND `action="start" workflow="export"`). Without this fork, the
		// `action="start"` path falls through to `handleStart` and ends up
		// at `synthesizeImmediateGuidance` returning the legacy static atom
		// — split-brain UX flagged by Codex Phase 3 POST-WORK Blocker 2.
		// Phase 4 deletes the static atom; converging both paths here
		// keeps responses coherent in the meantime.
		if input.Workflow == workflowExport {
			return handleExport(ctx, projectID, engine, client, input, sshDeployer, stateDir, rt)
		}
		if input.Workflow == workflowLaunchProduction {
			return handleLaunchProduction(ctx, projectID, client, httpClient, schemaCache, input, stateDir, rt, sshDeployer, apiHost)
		}
		if input.Workflow == workflowDevelop {
			return handleDevelopStart(ctx, projectID, engine, client, httpClient, schemaCache, input, stateDir, rt, sshDeployer)
		}
		if startsMatePlan(input, rt) {
			steps := bootstrapSteps{client: client, httpClient: httpClient, schemaCache: schemaCache, logFetcher: logFetcher, projectID: projectID, stateDir: stateDir, mounter: mounter, sshDeployer: sshDeployer, rt: rt}
			return handleMateStart(ctx, engine, input, steps, birth), nil, nil
		}
		return handleStart(ctx, projectID, engine, client, schemaCache, input, rt, sshDeployer)
	case "reset":
		// Launch-production reset clears the per-launchID state file
		// (.zcp/state/launch-production/<launchID>.json). Separate from
		// the session-scoped handleReset which clears bootstrap /
		// develop / recipe engine state. Diagnose-before-destruct
		// pattern (DiagnosedDestruction + ConfirmDestructive) — same
		// shape as zerops_import override. FIX 1 PR 2.
		return handleResetAction(ctx, engine, client, projectID, stateDir, rt, input, apiHost)
	case "complete":
		// Develop is stateless — step-based completion is never valid.
		if isDevelopStep(input.Step) {
			return convertError(platform.NewPlatformError(
				platform.ErrInvalidParameter,
				"Deploy steps are handled automatically by zerops_deploy pre-flight validation",
				"Use zerops_deploy to deploy, zerops_verify to verify"), WithRecoveryStatus()), nil, nil
		}
		return handleBootstrapComplete(ctx, engine, client, httpClient, schemaCache, input, logFetcher, projectID, stateDir, mounter, sshDeployer, rt, birth)
	case "skip":
		// Develop is stateless — step-based skipping is never valid.
		if isDevelopStep(input.Step) {
			return convertError(platform.NewPlatformError(
				platform.ErrInvalidParameter,
				"Deploy steps are handled automatically by zerops_deploy pre-flight validation",
				"Use zerops_deploy to deploy, zerops_verify to verify"), WithRecoveryStatus()), nil, nil
		}
		return handleBootstrapSkip(ctx, engine, client, projectID, rt, schemaCache, input)
	case "status":
		// SPINE-1 fix: resolve precedence from DISK via the single
		// ResolveLifecycle resolver (not the in-memory detectActiveWorkflow),
		// so the dispatcher and the envelope agree. Focus rule (§5.3/§6.2):
		// infra (bootstrap/recipe) foregrounds an open work session.
		// engine.StateDir() (NOT the stateDir param, which the envelope path also
		// ignores in favor of engine.StateDir()) so the dispatcher's precedence
		// reads the SAME disk the envelope (ComputeEnvelope) does.
		ws, _ := workflow.CurrentWorkSession(engine.StateDir())
		switch workflow.ResolveLifecycle(engine.StateDir(), ws) {
		case workflow.FocusBootstrap:
			// Bootstrap is PRIMARY; the work session (if any) is surfaced as a
			// backgrounded block inside BootstrapResponse so it is not hidden.
			return handleBootstrapStatus(ctx, engine, client, projectID, rt, schemaCache)
		case workflow.FocusWork:
			// Develop is primary. An in-flight launch is a PROJECT OVERLAY,
			// appended inside handleLifecycleStatus (launchOverlayAddendum) — it
			// no longer preempts and hides develop (the old launch-recovery
			// short-circuit ran before handleLifecycleStatus).
			return handleLifecycleStatus(ctx, engine, client, projectID, rt, sshDeployer)
		case workflow.FocusIdle: // no infra, no open work: launch recovery may take over.
			// Mid-flight launch-production recovery: a non-terminal state file
			// for this source project → resumable launch envelope. Read-only
			// (P-LP-2: no ProjectAdminClient construction).
			if launchActive, allLaunches, _ := findActiveLaunchState(stateDir, projectID); launchActive != nil {
				corpus, _ := workflow.LoadAtomCorpus()
				return renderLaunchActiveRecovery(corpus, launchActive, allLaunches), nil, nil
			}
			// Terminal launch recovery: most-recent launch ended failed/launched
			// → dedicated envelope so the agent learns it terminated rather than
			// reading idle and retrying blindly.
			if recent, _, _ := findRecentLaunchState(stateDir, projectID); recent != nil && isTerminalLaunchStatus(recent.Status) {
				corpus, _ := workflow.LoadAtomCorpus()
				return renderLaunchTerminalRecovery(corpus, recent), nil, nil
			}
			return handleLifecycleStatus(ctx, engine, client, projectID, rt, sshDeployer)
		}
		// Unreachable: ResolveLifecycle returns one of the four Focus values
		// handled above; the compiler can't prove the switch exhaustive.
		return handleLifecycleStatus(ctx, engine, client, projectID, rt, sshDeployer)
	case "close":
		return handleWorkSessionClose(ctx, engine, client, projectID, rt, input)
	case "resume":
		return handleResume(ctx, engine, schemaCache, input)
	case "list":
		return handleListSessions(engine)
	case "route":
		return handleRoute(ctx, engine, client, projectID, stateDir, selfHostname, rt)
	case "close-mode":
		return handleCloseMode(input, stateDir, rt)
	case "git-push-setup":
		return handleGitPushSetup(ctx, client, httpClient, sshDeployer, projectID, input, stateDir, rt)
	case "release":
		return handleRelease(ctx, client, projectID, sshDeployer, input, stateDir, rt)
	case "prod-ops":
		return handleLaunchProdOps(ctx, projectID, client, logFetcher, input, stateDir, apiHost)
	case "confirm-production":
		return handleLaunchConfirmProduction(ctx, projectID, client, input, stateDir, apiHost)
	case "build-integration":
		return handleBuildIntegration(ctx, client, sshDeployer, projectID, input, stateDir, rt)
	case "adopt-local":
		return handleAdoptLocal(ctx, client, projectID, stateDir, input, rt)
	case "set-default-setup":
		return handleSetDefaultSetup(ctx, client, projectID, input, stateDir)
	case "group-recipe":
		return handleGroupRecipeAction(ctx, client, httpClient, rt, stateDir, input, schemaCache)
	case "open-change":
		// The agent's own branch, opened as its change (hq_change_open.go).
		deps := work.leaseDeps(LeaseDepsFor(client, projectID, stateDir, swarm, mounter, sshDeployer, rt))
		return handleOpenChange(ctx, httpClient, deps, rt, work, input)
	case actionDescribeChange:
		// The Mate's words about its change, which the person reviews it by:
		// its change's description in HQ (hq_change_description.go).
		deps := work.leaseDeps(LeaseDepsFor(client, projectID, stateDir, swarm, mounter, sshDeployer, rt))
		return handleDescribeChange(ctx, httpClient, deps, rt, work, input)
	case "close-change":
		// The Mate's own abandoned or folded change, closed by its branch
		// (hq_change_close.go).
		deps := work.leaseDeps(LeaseDepsFor(client, projectID, stateDir, swarm, mounter, sshDeployer, rt))
		return handleCloseChange(ctx, httpClient, deps, rt, work, input)
	default:
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("Unknown action %q", input.Action),
			"Valid actions: "+strings.Join(content.AcceptedWorkflowActions, ", ")), WithRecoveryStatus()), nil, nil
	}
}

func handleStart(ctx context.Context, projectID string, engine *workflow.Engine, client platform.Client, schemaCache *schema.Cache, input WorkflowInput, rt runtime.Info, sshDeployer ops.SSHDeployer) (*mcp.CallToolResult, any, error) {
	// In a Mate, decide the edit variant before consulting any session.
	if rt.MateEnabled && input.Workflow == workflowDevelop {
		return handleDevelopBriefing(ctx, engine, client, projectID, input, rt, sshDeployer)
	}
	if result := activeWorkflowStartError(engine, input.Workflow); result != nil {
		return result, nil, nil
	}
	if input.Workflow == workflowDevelop {
		return handleDevelopBriefing(ctx, engine, client, projectID, input, rt, sshDeployer)
	}

	// Bootstrap conductor — discovery + commit split.
	if input.Workflow == workflowBootstrap {
		return handleBootstrapStart(ctx, projectID, engine, client, schemaCache, input, sshDeployer, rt)
	}

	// The retired v2 recipe sub-mode is not reachable through
	// zerops_workflow. Recipe AUTHORING is maintainer tooling behind the
	// ZCP_AUTHORING gate (docs/spec-authoring-boundary.md); deploying
	// FROM an existing recipe is bootstrap's recipe route.
	if input.Workflow == workflowRecipe {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"recipe workflow is not available on zerops_workflow",
			"To deploy FROM an existing recipe, use action=\"start\" workflow=\"bootstrap\" — the route menu surfaces recipe matches. "+
				"Recipe AUTHORING (publishing to the corpus) is maintainer tooling enabled by ZCP_AUTHORING=1."), WithRecoveryStatus()), nil, nil
	}

	// Unknown workflow — return error.
	return convertError(platform.NewPlatformError(
		platform.ErrInvalidParameter,
		fmt.Sprintf("Unknown orchestrated workflow %q", input.Workflow),
		"Valid workflows: bootstrap, develop, export, launch-production, pool-migrate."), WithRecoveryStatus()), nil, nil
}

func activeWorkflowStartError(engine *workflow.Engine, name string) *mcp.CallToolResult {
	// Only one session-backed workflow can be active at a time.
	// Same-workflow starts fall through to their own handler.
	if active, step := detectActiveWorkflow(engine); active != "" && active != name {
		progress := "with no steps remaining"
		suggestion := `zerops_workflow action="status"`
		if step != "" {
			progress = fmt.Sprintf("at step %q", step)
			suggestion += fmt.Sprintf(` shows the step and what completes it. Finish it with action="complete" step=%q. If that call is already running, wait for its result.`, step)
		}
		return convertError(platform.NewPlatformError(
			platform.ErrWorkflowActive,
			fmt.Sprintf("A %q workflow session %s is active %s; a %q workflow cannot start until it ends.", active, engine.SessionID(), progress, name),
			suggestion,
		), WithRecoveryStatus())
	}
	return nil
}

// isDevelopStep returns true if the step name is a develop workflow step.
func isDevelopStep(step string) bool {
	return step == workflow.DeployStepPrepare || step == workflow.DeployStepExecute || step == workflow.DeployStepVerify
}

// detectActiveWorkflow returns the active workflow and its current step.
func detectActiveWorkflow(engine *workflow.Engine) (name, step string) {
	if !engine.HasActiveSession() {
		return "", ""
	}
	state, err := engine.GetState()
	if err != nil {
		return "", ""
	}
	if state.Bootstrap != nil && state.Bootstrap.Active {
		return workflowBootstrap, state.Bootstrap.CurrentStepName()
	}
	return "", ""
}

// handleResetAction routes action=reset to the owner of the named workflow's
// state: develop's reset discards the current work session (close without a
// summary), and only bootstrap's session is the engine's to reset.
func handleResetAction(ctx context.Context, engine *workflow.Engine, client platform.Client, projectID, stateDir string, rt runtime.Info, input WorkflowInput, apiHost string) (*mcp.CallToolResult, any, error) {
	if input.Workflow == workflowLaunchProduction {
		return handleLaunchReset(ctx, stateDir, projectID, client, input, apiHost)
	}
	if input.Workflow == "" || input.Workflow == workflowBootstrap {
		return handleReset(ctx, engine, client, projectID)
	}
	if input.Workflow == workflowDevelop {
		return handleWorkSessionClose(ctx, engine, client, projectID, rt, input)
	}
	return convertError(platform.NewPlatformError(
		platform.ErrInvalidParameter,
		fmt.Sprintf("reset is supported for workflow=\"bootstrap\", \"develop\" or \"launch-production\" (got %q)", input.Workflow),
		""), WithRecoveryStatus()), nil, nil
}

// resetReport is the structured audit returned by handleReset so the agent
// sees exactly what the mutation cleared and what survived — observability
// for a state transition that was previously a one-line "success" message.
//
// No `next` hint: per P4/KD-01 the canonical "what next" surface is
// `zerops_workflow action="status"`. Mutation responses stay terse; the
// agent calls status to get the Plan. Pre-fix every mutation handler
// rolled its own `next` string (G11) — drift class.
type resetReport struct {
	Cleared   resetSnapshot `json:"cleared"`
	Preserved resetSnapshot `json:"preserved"`
}

type resetSnapshot struct {
	BootstrapSessionID string   `json:"bootstrapSessionId,omitempty"`
	CompletedSteps     int      `json:"completedSteps,omitempty"`
	IncompleteMetas    []string `json:"incompleteMetas,omitempty"`
	CompleteMetas      []string `json:"completeMetas,omitempty"`
	OrphanMetas        []string `json:"orphanMetas,omitempty"`
	LiveServices       int      `json:"liveServices,omitempty"`
	WorkSessions       int      `json:"workSessions,omitempty"`
}

func handleReset(ctx context.Context, engine *workflow.Engine, client platform.Client, projectID string) (*mcp.CallToolResult, any, error) {
	// Snapshot state before reset — Reset() clears engine memory + removes
	// the session file + deletes incomplete metas for the session.
	// Complete metas tied to live services are preserved; complete metas
	// whose live counterpart is gone (orphan-meta diff) are cleaned here
	// in the handler since Engine.Reset is intentionally session-scoped
	// and would leave them behind otherwise.
	preState, _ := engine.GetState()
	metasBefore, _ := workflow.ListServiceMetas(engine.StateDir())

	cleared := buildClearedSnapshot(preState, metasBefore)
	preserved := resetSnapshot{}

	// Live services for the orphan diff + preserved counter. Liveness is
	// unknown when client is nil or the API call errors — in that case
	// we explicitly skip orphan pruning rather than treating "no live"
	// as "delete everything".
	var liveServices []platform.ServiceStack
	livenessKnown := false
	if client != nil {
		if live, listErr := ops.ListProjectServicesDirect(ctx, client, projectID); listErr == nil {
			liveServices = live
			preserved.LiveServices = len(live)
			livenessKnown = true
		}
	}

	if err := engine.Reset(); err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrSessionNotFound,
			fmt.Sprintf("Reset failed: %v", err),
			""), WithRecoveryStatus()), nil, nil
	}

	// Orphan-meta cleanup: any meta whose live counterpart is gone is
	// stale. Delete after engine.Reset so we don't race the
	// session-scoped incomplete-meta cleanup. Skipped entirely when
	// liveness is unknown (offline / client-less callers must not
	// trigger destructive cleanup based on missing data).
	if livenessKnown {
		cleared.OrphanMetas = workflow.PruneServiceMetas(engine.StateDir(), liveHostnamesMap(liveServices))
	}

	// Recompute preserved metas after reset + orphan cleanup to catch
	// every removal. Complete metas with live counterparts stay; that's
	// the set the agent can adopt or develop against next.
	metasAfter, _ := workflow.ListServiceMetas(engine.StateDir())
	preserved.CompleteMetas = completeMetaNames(metasAfter)

	report := resetReport{
		Cleared:   cleared,
		Preserved: preserved,
	}
	return jsonResult(report), nil, nil
}

// liveHostnamesMap turns a platform service list into the lookup map
// `workflow.PruneServiceMetas` consumes — a thin adapter that keeps the
// pair-keyed pruning logic in one place (service_meta.go) while the
// tool layer owns the platform-client I/O.
func liveHostnamesMap(live []platform.ServiceStack) map[string]bool {
	out := make(map[string]bool, len(live))
	for _, s := range live {
		out[s.Name] = true
	}
	return out
}

// buildClearedSnapshot captures everything reset will destroy: the active
// bootstrap session plus any incomplete ServiceMetas (those with
// no BootstrappedAt). Preserved state (complete metas, live services) is
// computed after reset by the caller since cleanIncompleteMetasForSession
// can only be observed post-mutation.
func buildClearedSnapshot(preState *workflow.WorkflowState, metasBefore []*workflow.ServiceMeta) resetSnapshot {
	cleared := resetSnapshot{}
	if preState != nil {
		if preState.Bootstrap != nil && preState.Bootstrap.Active {
			cleared.BootstrapSessionID = preState.SessionID
			cleared.CompletedSteps = countCompletedBootstrapSteps(preState.Bootstrap)
		}
	}
	for _, m := range metasBefore {
		if m == nil {
			continue
		}
		if m.IsComplete() {
			// Complete metas survive reset.
			continue
		}
		cleared.IncompleteMetas = append(cleared.IncompleteMetas, m.Hostname)
	}
	sort.Strings(cleared.IncompleteMetas)
	return cleared
}

func completeMetaNames(metas []*workflow.ServiceMeta) []string {
	var names []string
	for _, m := range metas {
		if m == nil || !m.IsComplete() {
			continue
		}
		names = append(names, m.Hostname)
	}
	sort.Strings(names)
	return names
}

func countCompletedBootstrapSteps(bs *workflow.BootstrapState) int {
	if bs == nil {
		return 0
	}
	n := 0
	for _, s := range bs.Steps {
		if s.Status == workflow.StepStatusComplete || s.Status == workflow.StepStatusSkipped {
			n++
		}
	}
	return n
}

func handleResume(ctx context.Context, engine *workflow.Engine, schemaCache *schema.Cache, input WorkflowInput) (*mcp.CallToolResult, any, error) {
	if input.SessionID == "" {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"sessionId is required for resume action",
			"Specify the session ID to resume"), WithRecoveryStatus()), nil, nil
	}
	if _, err := engine.Resume(input.SessionID); err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrSessionNotFound,
			fmt.Sprintf("Resume failed: %v", err),
			"Session may not exist or may still be active"), WithRecoveryStatus()), nil, nil
	}
	return bootstrapStatusResult(ctx, engine, schemaCache)
}

// handleBootstrapStart dispatches the bootstrap "start" action into one of
// three sub-paths based on input.Route:
//
//  1. Empty route → discovery mode. Fetches existing services, calls
//     engine.BootstrapDiscover, returns ranked route options without
//     committing a session. The LLM reads the options and calls start
//     again with route set.
//  2. route=resume → delegates to handleResume (existing session resume
//     flow). The LLM passes sessionId from the discovery response's
//     resumeSession field.
//  3. route=adopt|recipe|classic → commits session via
//     BootstrapStartWithRoute with the LLM's explicit choice.
func handleBootstrapStart(ctx context.Context, projectID string, engine *workflow.Engine, client platform.Client, schemaCache *schema.Cache, input WorkflowInput, sshDeployer ops.SSHDeployer, rt runtime.Info) (*mcp.CallToolResult, any, error) {
	// Parse the route at the boundary so all downstream comparisons use the
	// typed BootstrapRoute and the engine API takes its native vocabulary.
	route := workflow.BootstrapRoute(input.Route)

	// Plan is not accepted in start. The two-phase bootstrap (route
	// selection → plan production) intentionally keeps them separate:
	// start commits the route (discovery→decision reasoning space); the
	// plan emerges during the discover step from route-specific materials
	// (recipe YAML, zerops_discover for adopt, reasoning for classic) and
	// is submitted via action="complete" step="discover" plan=[...].
	// Silently accepting plan here hid real bugs — the agent passed it,
	// thought it stuck, and didn't notice until three calls later.
	if len(input.Plan) > 0 {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"plan is not accepted in action=start; submit it via action=\"complete\" step=\"discover\" plan=[...]",
			"Start commits the route only. The discover step is the reasoning space where the plan is produced from route-specific materials; commit it there."), WithRecoveryStatus()), nil, nil
	}

	// Discovery pass — no route specified, no session committed.
	if route == "" {
		existing, listErr := listExistingServices(ctx, client, projectID, rt)
		if listErr != nil {
			return convertError(platform.NewPlatformError(
				platform.ErrAPIError,
				fmt.Sprintf("Bootstrap discovery failed: %v", listErr),
				"Check project access and try again"), WithRecoveryStatus()), nil, nil
		}
		resp, err := engine.BootstrapDiscover(projectID, input.Intent, existing, rt) //nolint:contextcheck,nolintlint // synchronous discovery; nolintlint intermittently misattributes this suppression
		if err != nil {
			return convertError(platform.NewPlatformError(
				platform.ErrAPIError,
				fmt.Sprintf("Bootstrap discovery failed: %v", err),
				""), WithRecoveryStatus()), nil, nil
		}
		resp.Message += multiPartRouteNote(ctx, existing, sshDeployer, rt, engine)
		return jsonResult(bootstrapDiscoveryResponse{
			BootstrapDiscoveryResponse: resp,
			Envelope:                   freshEnvelope(ctx, engine.StateDir(), client, projectID, rt),
		}), nil, nil
	}

	// Resume route — dispatch into the existing resume flow.
	if route == workflow.BootstrapRouteResume {
		if input.SessionID == "" {
			return convertError(platform.NewPlatformError(
				platform.ErrInvalidParameter,
				"route=resume requires sessionId (pick it from the discovery response's resumeSession field)",
				"Call action=start workflow=bootstrap without route first to see resumable sessions"), WithRecoveryStatus()), nil, nil
		}
		return handleResume(ctx, engine, schemaCache, input)
	}

	// Commit pass — start a session with the chosen route.
	//
	// Auto-prune orphan ServiceMetas (E3) BEFORE starting the new session.
	// Stale records would otherwise collide with the new bootstrap's hostnames.
	// Skipped when liveness is unknown so an offline/client-less invocation
	// doesn't trigger destructive cleanup based on missing data.
	cleanedOrphans := pruneOrphanMetasBeforeBootstrap(ctx, client, projectID, engine.StateDir())

	// The adopt route's guidance is about the existing repos: read them first,
	// so it names the config file each keeps (namingRepoConfigFile) even when
	// the agent skipped the route menu that reads them too.
	if route == workflow.BootstrapRouteAdopt {
		if existing, listErr := listExistingServices(ctx, client, projectID, rt); listErr == nil {
			readExistingRepos(ctx, existing, sshDeployer, rt, engine)
		}
	}

	resp, err := engine.BootstrapStartWithRoute(projectID, input.Intent, route, input.RecipeSlug)
	if err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrWorkflowActive,
			fmt.Sprintf("Bootstrap start failed: %v", err),
			"Call action=start workflow=bootstrap without route to discover valid options, or action=reset to clear the existing session"), WithRecoveryStatus()), nil, nil
	}
	resp.CleanedUpOrphanMetas = cleanedOrphans
	// Attach the catalog only at the discover step (where the agent chooses
	// types). start-with-route lands on discover, so it attaches here; gating
	// via needsStacks keeps the "present once, at the decision point" contract
	// rather than re-dumping on later responses.
	if needsStacks(resp) {
		populateStacks(ctx, resp, schemaCache)
	}
	return bootstrapResult(ctx, resp, engine, client, projectID, rt), nil, nil
}

// pruneOrphanMetasBeforeBootstrap deletes ServiceMeta files whose live
// counterpart is gone, returning the sorted list of pruned hostnames so the
// bootstrap-start response can surface the cleanup transparently. Returns
// nil when the platform client is unavailable or the live-services lookup
// fails — destructive cleanup must never run on stale data.
func pruneOrphanMetasBeforeBootstrap(ctx context.Context, client platform.Client, projectID, stateDir string) []string {
	if client == nil || projectID == "" || stateDir == "" {
		return nil
	}
	live, err := ops.ListProjectServicesDirect(ctx, client, projectID)
	if err != nil {
		return nil
	}
	return workflow.PruneServiceMetas(stateDir, liveHostnamesMap(live))
}

// listExistingServices is a best-effort wrapper around ops.ListProjectServicesDirect
// that tolerates a nil client (test fixtures without platform access). In a
// Mate it passes a change's previews by: bootstrap and adopt discovery never
// offer one (passPreviews).
func listExistingServices(ctx context.Context, client platform.Client, projectID string, rt runtime.Info) ([]platform.ServiceStack, error) {
	if client == nil || projectID == "" {
		return nil, nil
	}
	services, err := ops.ListProjectServicesDirect(ctx, client, projectID)
	if err != nil {
		return nil, fmt.Errorf("list existing services: %w", err)
	}
	return passPreviews(ctx, client, rt.MateEnabled, services)
}

func handleListSessions(engine *workflow.Engine) (*mcp.CallToolResult, any, error) {
	sessions, err := engine.ListActiveSessions()
	if err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrSessionNotFound,
			fmt.Sprintf("List sessions failed: %v", err),
			""), WithRecoveryStatus()), nil, nil
	}
	return jsonResult(sessions), nil, nil
}

// leaseStatusTimeout bounds the pool-orchestrator reads a status call makes: a
// pool's orchestrator answers only inside the project, and status must not
// hang when it does not.
const leaseStatusTimeout = 10 * time.Second

// envelopeLeaseTimeout bounds the same reads when they only fill the envelope
// of another tool's result: every JSON tool in a project with a pool pays it,
// so an orchestrator that does not answer costs seconds, not the status budget,
// and the records stand in, marked unverified.
const envelopeLeaseTimeout = 3 * time.Second

// leaseReader is the workflow.LeaseReader of a status call: the project's
// leases, reconciled by ops.LeaseList against each pool's orchestrator. A
// pool whose orchestrator does not answer (stopped, outside the project)
// marks only its own leases unverified — zcp's records stand in for them —
// while every other pool's are confirmed. An error (the services or the
// records could not be read) is the reader's "could not ask" signal —
// ComputeEnvelope then falls back to zcp's own records, all unverified. Only
// the lease's non-secret view crosses over; the lease string never leaves ops
// (DP-3). A held lease whose alias or mount is missing on host reads
// `unmounted`, as action=status reports it (DP-2).
func leaseReader(client platform.Client, projectID, stateDir string, host ops.LeaseHost, timeout time.Duration) workflow.LeaseReader {
	return leaseReaderWith(client, projectID, stateDir, ops.NewSwarmFactory(httpc.Within(timeout)), host, timeout)
}

// leaseReaderWith is leaseReader over a given orchestrator factory and time
// budget (the lease tool reads through the factory and host side it was
// registered with). It asks the orchestrators only: its deps carry no ssh, so
// it never reads a lease's checkout, and a lease's activity and unsaved work
// reach leases[] only from the zerops_lease call that read them
// (workflow.WithLeaseActivity) — every other tool's envelope pays no ssh read
// (TestLeaseReader_NeverReadsActivity).
func leaseReaderWith(client platform.Client, projectID, stateDir string, swarm ops.SwarmFactory, host ops.LeaseHost, timeout time.Duration) workflow.LeaseReader {
	return func(ctx context.Context) ([]workflow.LeaseSnapshot, error) {
		if client == nil || stateDir == "" {
			return nil, fmt.Errorf("lease reader: no platform client or state directory")
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		views, err := ops.LeaseList(ctx, ops.LeaseDeps{Client: client, ProjectID: projectID, StateDir: stateDir, Swarm: swarm, Host: host}, "")
		if err != nil {
			return nil, fmt.Errorf("list leases: %w", err)
		}
		out := make([]workflow.LeaseSnapshot, 0, len(views))
		for _, v := range views {
			out = append(out, workflow.LeaseSnapshot{
				Alias: v.Alias, Pool: v.Pool, Branch: v.Branch,
				ContainerHostname: v.ContainerHostname, State: v.State, Unverified: v.Unverified, PoolDown: v.PoolDown,
				AcquiredAt: v.AcquiredAt, Repo: v.Repo, Task: v.Task,
			})
		}
		return out, nil
	}
}

// handleLifecycleStatus returns the canonical orientation block. Used when
// no bootstrap/recipe session is active — covers both idle and develop phases.
//
// Pipeline: ComputeEnvelope (parallel I/O) → Synthesize (typed knowledge
// atoms) → BuildPlan (typed NextActions) → RenderStatus (markdown). A loader
// error on the atom corpus is fatal — the atoms ship embedded so a failure
// here means a malformed build, not a runtime condition.
//
// Local-mode addendum: when running on a developer machine (rt is not in
// a Zerops container), the lifecycle status also runs the dotenv-freshness
// check and surfaces non-fresh / non-skipped results as a guidance line
// so agents notice when `.env` has drifted from sources without having
// to invoke generate-dotenv preview manually.
func handleLifecycleStatus(ctx context.Context, engine *workflow.Engine, client platform.Client, projectID string, rt runtime.Info, sshDeployer ops.SSHDeployer) (*mcp.CallToolResult, any, error) {
	// One read of the Mate's state in HQ serves the envelope's lease starts
	// and the changes and problems.
	read := mateStatusRead(rt, true)
	envelope, err := workflow.ComputeEnvelope(ctx, client, engine.StateDir(), projectID, rt, time.Now(),
		leaseEnvelopeOptions(client, projectID, engine.StateDir(), rt, leaseStatusTimeout, workflow.WithLeaseHQ(read))...)
	if err != nil {
		return convertError(wrapStageErr("Compute envelope", err), WithRecoveryStatus()), nil, nil
	}
	changes, asLastRead, problems, standing, mateState := statusHQChanges(rt, engine.StateDir(), time.Now(), read, true)
	envelope.HQChanges, envelope.HQChangesAsLastRead, envelope.HQProblems, envelope.HQStateStanding = changes, asLastRead, problems, standing
	attachHQStateOrigins(envelope.Services, engine.StateDir(), mateState)
	// Both read the dev halves over ssh, each its own fields: beside each
	// other, a half that does not answer holds status once, not twice.
	var reads sync.WaitGroup
	reads.Go(func() { attachRepoStatus(ctx, envelope.Services, sshDeployer, rt, engine.StateDir()) })
	reads.Go(func() { attachHQCheckoutOrigin(ctx, envelope.Services, sshDeployer, rt, engine.StateDir()) })
	reads.Wait()
	attachPartsSignal(ctx, envelope.Services, sshDeployer, rt, engine)
	if rt.MateEnabled {
		envelope.Required = recipeStatusSteps(engine.StateDir(), mateState)
	}
	attachRollbackInfo(ctx, envelope.Services, client, projectID)
	corpus, err := workflow.LoadAtomCorpus()
	if err != nil {
		return convertError(wrapStageErr("Load knowledge atoms", err), WithRecoveryStatus()), nil, nil
	}
	edit, hasEdit, err := statusEditBriefing(ctx, client, projectID, engine.StateDir(), rt, sshDeployer, envelope, corpus)
	if err != nil {
		return convertError(wrapStageErr("Edit briefing", err), WithRecoveryStatus()), nil, nil
	}
	envelope.HQStateStanding = withAsks(standing, askedWords(engine.StateDir(), mateState, changes, workflow.WhereFacts{Copies: edit.copies}, strings.Join(edit.lines, "\n")))
	matches, err := workflow.Synthesize(envelope, corpus)
	if err != nil {
		return convertError(wrapStageErr("Synthesize guidance", err), WithRecoveryStatus()), nil, nil
	}
	plan := workflow.BuildPlan(envelope)
	guidance, plan := statusGuidance(&envelope, corpus, matches, plan, edit, hasEdit)
	if !rt.InContainer && projectID != "" {
		if extra := localDotenvGuidanceAddendum(ctx, client, projectID); extra != "" {
			guidance = append(guidance, extra)
		}
	}
	// Launch-production is a PROJECT overlay (plan I10): recoverable by any PID,
	// independent of the work session. Surface it as a uniform element on develop
	// status so an open work session (FocusWork) no longer hides an in-flight or
	// terminal launch — the pre-rebuild dispatch surfaced launch unconditionally.
	if extra := launchOverlayAddendum(engine.StateDir(), projectID); extra != "" {
		guidance = append(guidance, extra)
	}
	// A variant-B pair keeps working; status names the pool migration that
	// moves it onto one dev pool per part (docs/spec-mate.md §2.8a.4a).
	if extra := codeVolumeStatusAddendum(engine.StateDir()); extra != "" {
		guidance = append(guidance, extra)
	}
	if taken := takenLeaseWords(engine.StateDir(), nil); taken != "" {
		guidance = append([]string{taken}, guidance...)
	}
	return statusResult(workflow.Response{
		Envelope: envelope,
		Guidance: guidance,
		Plan:     &plan,
	}), nil, nil
}

func statusGuidance(envelope *workflow.StateEnvelope, corpus []workflow.KnowledgeAtom, matches []workflow.MatchedRender, plan workflow.Plan, edit editBriefingContent, hasEdit bool) ([]string, workflow.Plan) {
	matches, plan = addEditStatus(envelope, matches, plan, edit.matches, edit.plan, hasEdit)
	return composeEditGuidance(*envelope, corpus, matches, edit.lines), plan
}

func addEditStatus(envelope *workflow.StateEnvelope, guidance []workflow.MatchedRender, plan workflow.Plan, editGuidance []workflow.MatchedRender, editPlan workflow.Plan, hasEdit bool) ([]workflow.MatchedRender, workflow.Plan) {
	if hasEdit {
		if envelope.Phase == workflow.PhaseIdle {
			guidance, plan = nil, editPlan
			envelope.Phase = workflow.PhaseDevelopEdit
			envelope.IdleScenario = ""
		}
		guidance = append(guidance, editGuidance...)
	}
	return guidance, plan
}

// localDotenvGuidanceAddendum runs checkLocalDotenvFresh against the
// caller's CWD and returns a guidance-block string when the dotenv is
// non-fresh and non-skipped. Empty string when fresh (or not
// applicable). Errors are swallowed silently — the dotenv check is a
// best-effort UX surface, not a status correctness gate.
func localDotenvGuidanceAddendum(ctx context.Context, client platform.Client, projectID string) string {
	cwd, err := os.Getwd()
	if err != nil || cwd == "" {
		return ""
	}
	res := checkLocalDotenvFresh(ctx, client, projectID, "", cwd)
	switch res.Status {
	case LocalDotenvFresh, LocalDotenvSkipped:
		return ""
	case LocalDotenvStale, LocalDotenvUnownedEdits, LocalDotenvMissing, LocalDotenvVPNDown:
		return formatLocalDotenvGuidance(res)
	default:
		return ""
	}
}

// formatLocalDotenvGuidance renders a LocalDotenvCheckResult into a
// status-friendly markdown block. Stable phrasing — agents key on the
// "Local .env" heading to attribute the line.
func formatLocalDotenvGuidance(res LocalDotenvCheckResult) string {
	var b strings.Builder
	b.WriteString("### Local .env state — ")
	b.WriteString(string(res.Status))
	b.WriteString("\n\n")
	b.WriteString(res.Detail)
	b.WriteString("\n")
	if res.RecoveryHint != nil {
		b.WriteString("\nRecovery: `")
		b.WriteString(res.RecoveryHint.Tool)
		b.WriteString(" action=\"")
		b.WriteString(res.RecoveryHint.Action)
		b.WriteByte('"')
		for k, v := range res.RecoveryHint.Args {
			b.WriteByte(' ')
			b.WriteString(k)
			b.WriteString("=\"")
			b.WriteString(v)
			b.WriteByte('"')
		}
		b.WriteString("` — ")
		b.WriteString(res.RecoveryHint.Comment)
		b.WriteByte('\n')
	}
	return b.String()
}

// handleWorkSessionClose closes the current-PID work session. Always
// succeeds — close is session cleanup, not commitment. Any edits live on
// the SSHFS mount and any deploys live on the platform; close only removes
// the per-PID session file. Auto-close is the "task done, objectively
// verified" signal (scope-all-green); manual close is "I'm done here, for
// whatever reason".
//
// 1 task = 1 session invariant: callers restart with a new intent to open
// the next task. New-intent starts auto-close prior in handleDevelopBriefing
// already, so explicit close is rarely needed except for investigation
// tasks with no deploy activity.
func handleWorkSessionClose(ctx context.Context, engine *workflow.Engine, client platform.Client, projectID string, rt runtime.Info, input WorkflowInput) (*mcp.CallToolResult, any, error) {
	if input.Workflow != "" && input.Workflow != workflowDevelop {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("close is only supported for workflow=\"develop\" (got %q)", input.Workflow),
			""), WithRecoveryStatus()), nil, nil
	}
	pid := os.Getpid()
	stateDir := engine.StateDir()

	_ = workflow.DeleteWorkSession(stateDir, pid)
	_ = workflow.UnregisterSession(stateDir, workflow.WorkSessionID(pid))
	// Terse confirmation: per P4/KD-01 the canonical "what next" surface
	// is `zerops_workflow action="status"`. Pre-fix this returned a
	// hand-rolled hint with a hardcoded `scope=["hostname",...]` literal
	// (G6-class drift) — agent now calls status to get the real Plan
	// against the actual envelope.
	// Carry a fresh envelope: closing is a lifecycle transition the mate
	// client's strip must see without waiting for the next status call.
	return withFreshEnvelope(ctx, textResult("Work session closed."),
		stateDir, client, projectID, rt), nil, nil
}
