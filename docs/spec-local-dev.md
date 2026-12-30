# ZCP Local Development Mode Specification

> **Status**: Authoritative — all local mode code, content, and improvements MUST conform to this document.
> **Scope**: Local mode only. Container mode specs live in `spec-workflows.md`.
> **Date**: 2026-04-22 — Release B refresh (typed enums, dropped
> Environment field, removed hostname-suffix heuristic, removed
> `invertLocalHostname` hack, removed `includeGit` knob).

---

## 1. Philosophy

User's machine IS the development environment. ZCP provides:
- **Data**: env var discovery, credential bridge, service topology
- **Verification**: local health check guidance, Zerops service verification
- **Deploy**: one-command push from local to Zerops via zcli

ZCP does NOT:
- Manage the user's dev server process (too many variants: Valet, IDE, Docker, CLI)
- Create dev services on Zerops (user's machine replaces the dev service)
- Mount remote filesystems (no SSHFS in local mode)

---

## 2. Environment Detection

```go
// workflow/environment.go
type Environment string
const (
    EnvContainer Environment = "container"  // zcp on Zerops
    EnvLocal     Environment = "local"      // user's machine
)
func DetectEnvironment(rt runtime.Info) Environment
```

Detection: `runtime.Info.InContainer` is true on Zerops containers. Local machines return `EnvLocal`.

Environment propagation: `Engine.environment` field, set at `NewEngine()`, passed to guidance assembly, bootstrap outputs, and deploy guidance.

---

## 3. Authentication

### Project-Scoped Token

ZCP requires a "Custom access per project" integration token scoped to exactly one project.

```json
// .mcp.json
{
  "mcpServers": {
    "zcp": {
      "command": "zcp",
      "env": { "ZCP_API_KEY": "<project-scoped-token>" }
    }
  }
}
```

Zerops supports three token scope levels:
1. **Full access** — all projects (rejected by ZCP: `ListProjects` returns multiple)
2. **Read access** — read-only (insufficient for deploy)
3. **Custom per-project** — required by ZCP: full access to exactly one project

zcp reads its key from `ZCP_API_KEY` alone, never from a zcli login on the machine (AU-KEY).
The project is the container's injected `projectId`, else the one project
the token reaches counted across every organization it belongs to (none → `TOKEN_NO_PROJECT`, several → `TOKEN_MULTI_PROJECT`).
Every org-filtered call (service, env, process searches) targets the
organization that owns that project, never the token's first membership
(`TestResolve_BindsTheOrgThatOwnsTheProject`). The launch-production window
acts in the organization that owns the launch's target project — the source
project's for a new project, the existing project's for an existing-project
launch — for its admin client, role grant and searches
(`TestLaunchWindow_ExistingProjectInAnotherOrg_ProdOpsConfirmAndResetReachTheTargetsServices`).

### Multi-Project Isolation

Each project directory has its own `.mcp.json` + `.zcp/state/`. No collision:
```
~/projects/app1/.mcp.json → token A → project A
~/projects/app2/.mcp.json → token B → project B
```

---

## 4. Topology

Under plan phase A.4, local env always writes exactly one ServiceMeta
(eagerly at `server.New` time) representing the project itself, keyed by
the Zerops project name. Mode distinguishes whether a Zerops runtime is
linked:

### Local-Stage (runtime linked)

User develops locally; one Zerops runtime is linked as the stage deploy
target. Auto-adopt picks this shape when exactly one runtime exists in
the project at first run.

| Component | Location | Notes |
|-----------|----------|-------|
| Dev server | User's machine | Hot reload, localhost |
| Stage runtime | Zerops | Linked via `ServiceMeta.Stages` |
| Managed services | Zerops | Accessible via `zcli vpn up` |

ServiceMeta:
```
{
  "hostname":       "<project-name>",
  "stages":         [{"hostname": "<runtime-hostname>"}],
  "mode":           "local-stage",
  "bootstrapSession": ""   // adopted, not bootstrapped
}
```

If the runtime was already ACTIVE when auto-adopt ran, FirstDeployedAt
is stamped — the fizzy-export case where a service was deployed before
ZCP was aware of it.

A new pair bootstrapped on a laptop, by the classic or the recipe route,
takes this shape too: only its stage and managed services are created. Its
meta is keyed by the plan's dev hostname, and the provision check never asks
Zerops for that dev half. A new lone dev gets no runtime and no meta. A
simple service is created and checked as in a container
(`workflow.DevHalfIsLocal`).

### Local-Only (no Zerops runtime linked)

User develops locally; zero or multiple Zerops runtimes exist but none
is linked as stage. Multiple-runtime adoptions land here too — ZCP
refuses to guess which one is stage and asks the user via the
`adopt-local` subaction.

ServiceMeta:
```
{
  "hostname":         "<project-name>",
  "mode":             "local-only",
  "closeDeployMode":  "unset",    // resolved post-deploy via develop-strategy-review
  "bootstrapSession": ""
}
```

Close-mode stays unset until the agent picks via `develop-strategy-review`
(symmetric with container bootstrap). The close-mode values are `auto` and
`manual`; a local-only service takes `manual` only. A local-only project
has no linked Zerops stage, so Zerops-side auto-deploy needs `adopt-local` to
link a runtime first; until then delivery is either a git push to an external
remote (configure via `git-push-setup` → `GitPushState=configured`, which ZCP
doesn't track downstream) or nothing automated (`manual`).

Managed services (databases, caches, storage) are NOT given their own
ServiceMeta; their state stays API-authoritative. The local-only meta
is enough to signal "ZCP knows this project" to the router.

### Resolving ambiguity

When multiple runtimes exist, the user picks which one to link as
stage:

```
zerops_workflow action="adopt-local" targetService="<runtime-hostname>"
```

The handler upgrades `Mode` from `local-only` to `local-stage`, sets
`Stages`, and (if the runtime is ACTIVE) stamps
`FirstDeployedAt`. Container env does not use this subaction — container
adoption happens through the explicit bootstrap workflow.

---

## 5. Deploy Architecture

### Conditional Registration

`server.go` routes by environment — same tool name, different schema:

```go
if s.sshDeployer != nil {
    tools.RegisterDeploySSH(...)   // SSH mode: sourceService, workingDir=/var/www
} else {
    tools.RegisterDeployLocal(...) // Local mode: no sourceService, workingDir=CWD
}
```

Both register `zerops_deploy`. Agent always calls the same tool name.

### DeployLocalInput (no sourceService)

```go
type DeployLocalInput struct {
    TargetService string    // Zerops service hostname
    Setup         string    // zerops.yaml setup block name (omit to resolve from target)
    WorkingDir    string    // Local path (default: ".")
    Strategy      string    // "" (default zcli push) | "git-push"
    RemoteURL     string    // git remote for strategy=git-push (optional — reuses origin)
    Branch        string    // git branch for strategy=git-push (default: HEAD)
    BreakGlass    FlexBool  // override the L1 push-delivery redirect (recovery only)
}
```

Local zcli push always runs with `--no-git`, on a folder that zcp fills for the push (step 7). zcli's own
git path would write objects into the person's repository and prune it, and it needs a commit. A service that
needs committed history takes it through `strategy=git-push`, which uses the user's own git CLI.

**What a deploy from this machine sends:**

| | Working tree, git answers | Working tree without git | A commit (`sha`) |
|---|---|---|---|
| Files that zcp writes with a key: `.mcp.json`, `.cursor/mcp.json`, the generated `.env`, and `.zcp/state/` | stay | stay | stay, also when the commit holds them |
| What git ignores, in a subfolder and in a nested repository too | stays | (none) | (not in the commit) |
| `.git` | stays | stays | (not in the commit) |
| `zerops.yaml` and `.deployignore` in the deployed folder | go, also when ignored | go | as committed |
| Everything else | goes, also uncommitted | goes | goes |

A subfolder that the outer repository ignores as a whole, and of which it tracks nothing, counts as one without git.
A git that is there and does not answer stops the deploy, since zcp cannot tell what is ignored.
`notCarried` in the answer names what stayed.
`strategy=git-push` refuses commits that origin does not have and that hold this project's key or a generated `.env`.

### ops.DeployLocal()

1. Validate zcli in PATH (`exec.LookPath`)
2. Resolve targetService hostname → service ID via API
3. Validate zerops.yaml (or `.yml` fallback) exists at workingDir
4. Run `ValidateZeropsYml(workingDir, setupName, serviceType, DeployClassCross)`
   — `setupName` defaults to the target hostname when `setup` is empty;
   `serviceType` is the resolved target type. Local deploy is always
   cross-deploy (DM-1).
5. `LintDeployignore(workingDir)` — appends artifact-pattern warnings
   (never blocks)
6. `RunPreDeployValidation(...)` — Zerops validates zerops.yaml pre-flight
   so field/syntax errors surface with field-level apiMeta before a build
   cycle is wasted (any failure aborts deploy)
7. Fill a temporary folder with what may leave this machine (the table above), by hard links where the disk
   allows them. For a setup without `buildCommands`, refuse when a path in `deployFiles` stayed here, and
   warn when something inside such a path did (DL-OUTPUT).
8. `zcli push --service-id <id> --project-id <pid> --working-dir <that folder> [--setup <name>] --no-git`
   — the key in `ZEROPS_TOKEN`, and `ZEROPS_CLI_DATA_FILE_PATH` naming an empty data file made for
   this push, so the person's zcli login and region stay as they are (DL-OWNLOGIN)
9. Return `DeployResult{Mode: "local"}`; its `end` is told once the build is followed (below)

### Build Polling

`FollowDeploy()` (`tools/deploy_poll.go`) and `endDeploy()` (`tools/deploy_end.go`) are shared: every door that sends code follows its build and tells its end through them, in both modes. `sshDeployer` can be nil (WaitSSHReady skipped).

---

## 6. ServiceMeta

```go
type ServiceMeta struct {
    Hostname                 string           `json:"hostname"`
    Mode                     Mode             `json:"mode,omitempty"`
    Stages                   []StageRef       `json:"stages,omitempty"`                   // {hostname, setupName}; local-stage holds one
    CloseDeployMode          CloseDeployMode  `json:"closeDeployMode,omitempty"`           // unset | auto | manual (legacy git-push folds to auto at parse)
    CloseDeployModeConfirmed bool             `json:"closeDeployModeConfirmed,omitempty"`
    GitPushState             GitPushState     `json:"gitPushState,omitempty"`              // unconfigured | configured | broken | unknown
    RemoteURL                string           `json:"remoteUrl,omitempty"`                 // git remote (set when GitPushState=configured)
    BuildIntegration         BuildIntegration `json:"buildIntegration,omitempty"`          // none | webhook | actions
    BootstrapSession         string           `json:"bootstrapSession"`
    BootstrappedAt           string           `json:"bootstrappedAt"`
    FirstDeployedAt          string           `json:"firstDeployedAt,omitempty"`           // stamped on successful deploy or adoption at ACTIVE
}
```

The axis-bearing fields (`Mode`, `CloseDeployMode`, `GitPushState`,
`BuildIntegration`) are typed Go enums rather than bare strings — the
vocabulary is shared with plan input and envelope assembly, so the type
system catches drift at compile time. The three deploy-config dimensions
are orthogonal: a service can carry `CloseDeployMode=auto` while
`GitPushState=configured` (push capability provisioned but close still
uses default deploy). `Environment` is not persisted: env is a property
of the currently running ZCP process (runtime-detected via
`runtime.Info.InContainer`), not of a service, and storing it per meta
created a drift vector.

### Local Mode Differences

| Field | Container | Local |
|-------|-----------|-------|
| Hostname | Zerops service hostname | **Zerops project name** |
| Stages | Paired stages (standard mode, explicit on the plan) | Linked Zerops stage (local-stage only) |
| Mode | dev / standard / simple | **local-stage / local-only** |

### filterStaleMetas Compatibility

Local metas use the project name as `Hostname`, which is never a
live Zerops service hostname. `router.go:filterStaleMetas` therefore
keeps all local-* metas unconditionally:

```go
if m.Mode == PlanModeLocalStage || m.Mode == PlanModeLocalOnly {
    result = append(result, m)  // project-keyed, not service-keyed
    continue
}
```

Stage linkage for local-stage metas is validated separately via
`Stages` against the live service list.

---

## 7. Env Var Bridge

### Problem

VPN provides network access but NOT env vars (verified). Local app needs actual values.

### Solution: .env Generation

`ops.EnvGenerateDotenv()` (via `BuildEnvPlan` → `EnvPlan.Render`) generates `.env` content from the resolved project/service env. The MCP tool is `zerops_env action="generate-dotenv" setup="app"` (NOT `zerops_discover`), which merges project vars + zerops.yaml `run.envVariables` + `.env.local` and resolves refs internally. (`setup` names the zerops.yaml setup block, picked on its own when the yaml has one; a `serviceHostname` is refused, since a hostname is not its setup's name — `TestEnvDotenv_DOTENVSETUP_HostnameRefusedSingleSetupPicked`.)

```
# Generated by ZCP from the project vault, zerops.yaml setup app, and .env.local overlay.
# Do not edit directly — changes will be discarded on next regeneration.
# For local-only overrides, edit .env.local instead.

db_host=db
db_port=5432
db_password=<actual-password>
```

### zerops.yaml vs .env

| File | Purpose | Where | References |
|------|---------|-------|-----------|
| zerops.yaml envVariables | Zerops container runtime | Zerops | `${db_connectionString}` |
| .env | Local dev | User's machine | Actual values |

Both coexist. `${hostname_varName}` in zerops.yaml works regardless of push source (verified).

---

## 8. VPN

### Default: Guidance Only

Agent provides exact command: `zcli vpn up <projectId>`

VPN requires admin/root — agent cannot start it without setup.

### Hostname Resolution

Both `hostname` and `hostname.zerops` work over VPN (live-verified macOS 2026-03-26). DNS search domain handles plain hostname resolution.

### Connection Diagnostics

When local app can't connect to managed service:
1. `zerops_discover service="db"` — is service ACTIVE?
2. `nc -zv db 5432 -w 3` — is VPN working?
3. Compare .env vs `zerops_env generate-dotenv preview=true` (or `zerops_discover includeEnvValues=true` for stored values — `includeEnvs` is key templates only) — credentials match?

---

## 9. Guidance System

### Two Independent Paths

**A. Bootstrap guidance** (atom pipeline — Option A, infra-only):
- Atoms tagged `environments: [local]` fire on local-mode bootstrap.
- Active local atoms: `bootstrap-discover-local` (discover step) and
  `bootstrap-provision-local` (provision step). `bootstrap-discover-local`
  is route-agnostic (no `routes` filter — recipe, classic, and adopt
  paths all pick it up on local environments). `bootstrap-provision-local`
  stays `routes: [classic]`: its provision addendum applies only to the
  classic route.
- Bootstrap under Option A does NOT generate code or deploy — those
  atoms were deleted during the Option A migration. Local-specific
  code-and-deploy guidance moved to the develop workflow (see path B).

**B. Develop workflow guidance** (atom-driven, stateless briefing):
- Develop-mode guidance is assembled from `environments: [local]` atoms,
  not from per-step builder functions. The session state machine was
  replaced by a stateless briefing + pre-flight harness, so there is no
  `buildPrepareGuide` / `buildDeployGuide` / `writeLocalWorkflow` —
  guidance composes from the atom corpus filtered by phase, environment,
  and deploy state.
- Local develop atoms: `develop-local-workflow`,
  `develop-platform-rules-local`, `develop-close-mode-auto-local`,
  `develop-close-mode-auto-deploy-local`,
  `develop-dynamic-runtime-start-local`,
  `develop-local-env-channels` / `develop-local-env-troubleshoot`.
- First-deploy branch atoms (`deployStates: [never-deployed]`, e.g.
  `develop-first-deploy-scaffold-yaml`, `develop-first-deploy-write-app`,
  `develop-first-deploy-execute`, `develop-first-deploy-asset-pipeline-local`)
  scaffold `zerops.yaml` + write application code + run the first deploy.
- Local key facts: VPN survives deploys, code unchanged locally, zcli
  push semantics.

---

## 10. Health Verification

### Local Dev Server

Agent checks via Bash: `curl -s localhost:{port}/health`

Port is substituted by the agent from `zerops.yaml` (`run.ports`) — no ZCP-side config file. Guidance templates emit the `{port}` placeholder; the agent resolves it and uses the existing Bash tool.

### Zerops Services

Same as container mode — `zerops_verify` uses API + subdomain HTTP.

---

## 11. Close-Mode + Capability + Build Integration

`zerops_deploy` accepts `strategy=""` (default) or `strategy="git-push"`
on the wire — these are wire-vocabulary mechanism selectors, not the
ServiceMeta close-mode. The on-disk model records three dimensions and
DERIVES the delivery mechanism from `GitPushState` (the legacy
`git-push` close-mode value folds to `auto` at meta parse):

| State | Delivery | Container | Local |
|-------|----------|-----------|-------|
| `CloseDeployMode=auto`, `GitPushState≠configured` | default deploy via `zerops_deploy` | SSH into dev → `zcli push` from `/var/www` | `zcli push` from user's CWD → linked stage |
| `GitPushState=configured` (close-mode auto/unset) | `zerops_deploy strategy="git-push"` — direct deploys answer with the recommended push call | `git push` via GIT_TOKEN + session credential helper (tool-managed) | `git push` via user's local git credentials (SSH keys, credential manager) |
| `CloseDeployMode=manual` | (not a deploy mechanism — declares "ZCP stays out of close") | ZCP records evidence; user owns the deploy | same |

`manual` is a ServiceMeta declaration only — passing `strategy="manual"`
as a `zerops_deploy` param is invalid (the tool refuses with a message
explaining the semantic).

### Git-push capability is a separate axis

When a service should push to an external git remote, capability setup
is independent of close-mode. `GitPushState` tracks whether the
capability is provisioned, and `BuildIntegration` (none/webhook/actions)
chooses what fires after the push lands.

| BuildIntegration | What happens after push | Setup delivered by |
|------------------|-------------------------|--------------------|
| `none` | Push lands at the remote; ZCP doesn't track external CI/CD | (no atom — steady state) |
| `webhook` | Zerops dashboard OAuths the repo; webhook fires build | `setup-build-integration-webhook` atom |
| `actions` | GitHub Actions workflow runs `zcli push` back to Zerops | `setup-build-integration-actions` atom |

`GitPushState` + `RemoteURL` are persisted on ServiceMeta and updated by
`action="git-push-setup"`. `BuildIntegration` is persisted on ServiceMeta
and updated by `action="build-integration"` (which refuses unless
`GitPushState=configured`). Capability (`GitPushState`) and done-ness
ownership (`CloseDeployMode`) are orthogonal as records, but delivery is
derived from `GitPushState`: once `configured`, push is the terminal act
for every close-mode except `manual` (the legacy `git-push` close-mode
value folds to `auto`). The direct-deploy REDIRECT that enforces it is
narrower — it fires only where a ZCP-managed integration consumes the
pushes; on `BuildIntegration=none` nothing rebuilds the target from the
repo, so the direct deploy proceeds as the delivery (spec-workflows.md
§8 S5).

### local-only + default-deploy mechanism is blocked

`local-only` means no Zerops runtime is linked. The default deploy
mechanism (zcli push, `AttemptInfo.Strategy="zcli"`) needs a deploy
target, so the close-mode handler and `zerops_deploy` both refuse
`closeMode=auto` on local-only services. The error points at
`action="adopt-local"` (to link a runtime) or
`zerops_deploy strategy="git-push"` (which doesn't need a stage).

---

## 12. State Directory

```
~/projects/myapp/
  ├── .mcp.json                        ← ZCP_API_KEY (project-scoped token)
  ├── .zcp/
  │   └── state/
  │       ├── sessions/                ← ephemeral workflow sessions
  │       ├── services/<project>.json  ← ServiceMeta, keyed by project name (persistent)
  │       └── registry.json            ← session registry
  ├── .env                             ← generated env vars
  ├── .gitignore                       ← includes .env, .mcp.json and .zcp/state/
  ├── zerops.yaml                      ← build/deploy config
  └── (user's code)
```

`.zcp/state/` always at CWD where Claude is opened (`server.go`).

---

## 13. Decision Log

| # | Decision | Rationale |
|---|----------|-----------|
| D1 | No dev service on Zerops in local mode | User's machine IS dev |
| D2 | Project-scoped token required | Scoping via token, not env var |
| D3 | Conditional registration — same tool name, different schema | No phantom params, no LLM confusion |
| D4 | hostname=project name in local ServiceMeta | Project-keyed (never a live service hostname) so filterStaleMetas keeps it unconditionally (see §4/§6) |
| D5 | Strategy lookup by DevHostname, meta hostname by StageHostname | Strategies map keyed by DevHostname (plan format unchanged) |
| D6 | zcli push with `--service-id` + `--project-id` flags | Non-interactive (no-TTY) mode — avoids the interactive scope prompt |
| D7 | .env generation via zerops_env generate-dotenv | Universal format, VPN-only access |
| D8 | VPN: guidance + diagnostics, optional auto-connect | Admin privileges required |
| D9 | Plan format unchanged — engine adapts per environment | Same agent behavior, different engine routing |

---

## 14. Unverified / Future

| Item | Status |
|------|--------|
| S3 apiUrl accessible without VPN | Needs E2E verification |
| `zcp init vpn` (sudoers setup) | Deferred to Phase 3 |
| Windows VPN auto-connect | Future |
| Docker-Compose local dev | User manages compose, ZCP provides .env |
| Monorepo with single root zerops.yaml + --setup flag | Future enhancement |

---

## 15. Welcome auth-bridge loop (local)

The welcome panel's agent auth-bridge (`spec-welcome-mode.md §4`) is a
browser-only loop — webview button → host gate → broadcast `postMessage` to
`window.top` → the embedding Zerops GUI validates + acks → the webview relays
the ack → the host validates the origin → the tile's phase line updates. It
cannot be exercised by a Go test; the only other way to drive it end-to-end is
the cloud GUI (febridge), which is slow and opaque.

`tools/welcome-bridge-harness/` is a permanent local rig for it. A localhost
page (`gui-harness.html`) stands in for the GUI: it embeds a **real**
code-server (the container over its subdomain, or a local one) in an iframe,
receives the broadcast trigger, validates it by the same contract the frontend
receiver pins, and — in `ack` mode — replies. `run.mjs` (puppeteer-core, Chrome)
drives the whole loop and asserts the outcome:

- `MODE=ack` → the receiver acks; the tile reaches "Opening authorization in
  the Zerops panel…", and the trigger is asserted credential-free (exactly
  `channel, version, type, agentType, eventId, createdAt`).
- `MODE=silent` → the receiver never acks; after the host's 3s ack timeout the
  tile falls back to "Zerops dashboard not detected — use Terminal login".

Run: `ZCP_CS_URL=… ZCP_CS_PASSWORD=… make welcome-bridge-e2e` (runbook +
`AGENT`/`MODE`/`HEADLESS` flags: `tools/welcome-bridge-harness/README.md`). The
page is served from `localhost` because `isAllowedGuiOrigin` trusts
`http://localhost` on any port and the container nginx `frame-ancestors` allows
`http://localhost:*` — `127.0.0.1` matches neither; the code-server auth cookie
is `Partitioned`, so the runner authenticates inside the embedded iframe.

**Covers** the broadcast → receive → origin-gated ack → phase transition.
**Does not cover** the real Zerops auth dialog opening or the frontend
receiver's own validation — the frontend owns those in its own jest spec. The
harness is a test double, so its receiver and the frontend receiver must be
kept in sync (contract-mirror warning in the harness header + README).
