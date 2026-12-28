# spec-architecture — ZCP 4-layer architecture

ZCP is a single Go binary (MCP server + CLI). Internally it is organized
into four layers plus cross-cutting packages. This spec is the reference
for code reviewers and contributors deciding where new code belongs.

Which package may import which is one list, `allowedImports` in
`internal/topology/architecture_test.go` (AR-IMPORTS, run by the gate): a
package's exact internal imports, so an edge the list lacks fails, and so does
a listed edge the code no longer has. This spec says why the layers are drawn
as they are. A new edge between two packages is a line in that list, added
where the layers below allow it. `.golangci.yaml::depguard` holds what the list
cannot see: third-party imports, and who under `cmd/` and `e2e/` may import a
subsystem.

AGENTS.md `## Architecture` routes contributors here for the layer diagram
and dependency rules.

---

## The four layers

### Layer 1 — Raw platform API

**Package**: `internal/platform/`

The Zerops REST API client and the data shapes the API returns
(`ServiceStack`, `EnvVar`, `Process`, `Project`, `User`, etc.). No
ZCP-specific concepts live here; the package would compile against any
caller that speaks Zerops.

**Examples**:
- `platform.Client` — HTTP client + auth.
- `platform.ServiceStack` — REST shape, NOT enriched with ZCP semantics.
- `platform.ErrAPIError` / `ErrNetworkError` — error categorization at
  the wire level.

### Layer 2 — ZCP topology vocabulary

**Package**: `internal/topology/`

The shared **ZCP-specific** vocabulary that names concepts the platform
itself does not name. Zerops API knows about service-stack-type-name
strings; ZCP organizes them into `Mode` (dev/standard/stage/simple),
`RuntimeClass` (dynamic/static/implicit-web/managed/unknown), etc. This
classification is a ZCP organizing principle for the LLM and the user,
not a Zerops API concept.

**Symbols**:
- Types: `Mode`, `RuntimeClass`, `CloseDeployMode`, `GitPushState`,
  `BuildIntegration`, `FailureClass`.
- Constants: `ModeDev/Standard/Stage/Simple/LocalStage/LocalOnly`,
  `RuntimeDynamic/Static/ImplicitWeb/Managed/Pool/Sandbox/Unknown`,
  `CloseModeUnset/Auto/GitPush/Manual`,
  `GitPushUnconfigured/Configured/Broken`,
  `BuildIntegrationNone/Webhook/Actions`.
- Predicates: `IsManagedService`, `ServiceSupportsMode`,
  `IsRuntimeType`, `IsUtilityType`, `IsPoolType`, `IsSandboxType`, `IsPoolOrSandboxType`, `RuntimeClass.IsAppRuntime`
  (+ supporting maps; pools and Box: `docs/spec-workflows.md` §8 PS).
- Aliases: `PlanModeStandard/Dev/Simple/LocalStage/LocalOnly`,
  `DeployRoleDev/Stage/Simple` (semantic synonyms for `Mode`
  constants used by the bootstrap planner; kept as aliases until call
  sites are migrated, after which aliases are deletable).

**Beside it**: `internal/deployend/` holds `End`, how one deploy of one service
ended and what comes next. It imports `platform` and `topology` alone, so ops,
workflow and tools hand on the same value. `internal/held/` holds `Answer`, HQ's on
whether a place of a stage or production holds a value and who fills it. Only HQ's JSON
makes one, and it imports nothing of ours.

**Promotion rule**: any new type that ops AND workflow both need belongs
here — never in workflow/. Any new predicate over Zerops type strings
belongs here.

### Layer 3 — Orchestration + operations (peer layers)

**Packages**: `internal/workflow/`, `internal/ops/`

Two **peer** packages. They must NOT import each other, nor `tools/`,
`authoring/` or `telemetry/` (instrumentation stays at the layer-4 choke point,
the server's middleware); shared types go through `topology/` (layer 2).

#### `internal/workflow/` — orchestration

The MCP `zerops_workflow` engine: state machine, sessions (recipe,
bootstrap, develop work session), atom selection, briefing rendering,
route logic.

Holds **engine state**, not platform calls. When the engine needs a
platform operation, it names the action and its caller runs it through `ops/`.

**Symbols that stay here** (engine concerns):
- `Phase` + lifecycle constants (`PhaseIdle`, `PhaseBootstrapActive`, …).
- `IdleScenario`, `BootstrapRoute`, `DeployState` — engine concepts.
- `StateEnvelope`, `ServiceSnapshot`, `ServiceMeta` — engine output
  structures (their `Mode` field is `topology.Mode`).
- `Engine`, sessions, atoms, briefing, route logic.

#### `internal/ops/` — discrete platform operations

A flat catalog of operations that touch the platform: `Deploy`,
`Discover`, `Subdomain`, `Verify`, `LookupService`, `ListProjectServicesDirect`,
log fetchers, etc. Each operation is a plain function or small struct
that takes `platform.Client` + inputs and returns typed results or
errors.

An operation may also ask HQ (`hq/`) and read this container's Mate install
(`mate/`): both are services beside the platform, below `ops/`.

When `ops/` needs a topology predicate (e.g. `IsManagedService`), it
imports `topology/` — never `workflow/`. Reverse-importing `workflow/`
is the layering violation that motivated extracting `topology/`.

### Layer 4 — Entry points

**Packages**: `cmd/zcp/`, `internal/server/`, `internal/tools/`

CLI entrypoints, MCP server, and the per-tool handlers. This is where
incoming MCP JSON arrives as untyped strings and gets validated +
converted to `topology.Mode`, `topology.CloseDeployMode`, etc., before
being passed down. Inside layers 1–3, types are concrete; only the
boundary deals with strings.

#### Side work — `internal/service/`

`zcp work` (`internal/service/work.go`) runs what a Mate does beside its
server and outside any tool call: previews, the pool's wake, dev git, recipe
follow, the stand-up. Each is a keeper: one long-running function that
`internal/service` starts and that ends with its context. A keeper stands
beside the MCP handlers, not under them: it reaches `ops/`, `hq/` and `mate/`
as a handler does, and no handler waits for it. The keepers are functions of
`internal/tools`, the handlers' package; one that leaves it gets a package of
its own that does not import `tools/`, because a job that runs without a tool
call must not depend on the tools.

`internal/matestart` is what a Mate's start does once: it places older leases
in HQ, writes the pools' bearer references and sets zcp's own minimum free RAM.
`internal/service` runs it beside the launch, and it does not import `tools/`.

A keeper does not recover its own panic. The panic ends `zcp work` and systemd
starts it again, so a crashed job comes back and its stack is in the journal.

---

## Cross-cutting packages

These do not slot strictly into layers 1–4. `topology/` and `platform/` are
below them; what each imports is its line in `allowedImports`.

| Package | Role |
|---|---|
| `internal/auth/` | Pre-engine startup auth flow. Talks directly to `platform/`. Documented exception: this runs before any Engine exists, so it cannot route through `ops/`. |
| `internal/httpc/` | Builds every HTTP client of product code, in every layer. Stdlib only. |
| `internal/hq/` | HQ's API as this container's Mate calls it, with its key and git identity. Below `ops/`. |
| `internal/mate/` | The Mate installed on this container: its files, versions, state and status. Below `ops/`. |
| `internal/state/` | What zcp remembers in its state folder (`.zcp/state`). A package a record (`internal/state/leases/` holds the leases) owns the record's type, path, mode and lock and what an unreadable file means. Each opens its files through `internal/state/internal/disk/`, which nothing else can import. What follows from a record is decided in `ops/`, `workflow/` and `tools/`. |
| `internal/loader/`, `internal/crossing/` | The seam to mate-loader (docs/mate-contract.md): asking it, and moving a container's Mate under it. |
| `internal/runtime/` | Container/local detection (`runtime.Info`). Pure utility; no platform calls. |
| `internal/knowledge/` | Atom corpus loader + briefing renderer. Peer to workflow; called from workflow during briefing. |
| `internal/content/` | Atom storage backend (file system). Peer to knowledge. |
| `internal/authoring/` | Maintainer-only authoring domain (recipe v3 engine + publish + analyze). Own boundary spec: docs/spec-authoring-boundary.md. |
| `internal/eval/` | Test/dev tooling that drives ZCP from the outside. Peer to tools. |
| `internal/capture/` | Developer-only raw provider/MCP/lifecycle recorder, daemon manager, eval bundler, and canonical readers. This remains the shared recording side channel used by server/workflow/eval. Own boundary spec: `docs/spec-capture-inspector.md`. |
| `internal/captureinspector/` | Cold CLI-only inspector facade. Its `internal/projection/` and `internal/web/` implementation is compiler-private to this subtree, and is composed only by `cmd/zcp/capture_ui.go`. It has no dependency edge into MCP server/core and no runtime activation before explicit `Start`. |
| `internal/envclass/` | SDK-driven env-var classifier (Layer 3 — orchestration-level). Sits above `ops/`, never imported by `ops/` or `workflow/`. |
| `internal/preprocess/`, `internal/schema/`, `internal/catalog/`, `internal/sync/`, `internal/init/`, `internal/update/` | Utility / cross-cutting. |
| `internal/service/` | Container exec wrappers (nginx/vscode) and `zcp work`, the side work of layer 4. Name-collision-distinct from `topology/` — that is why the new package is `topology/`, not `service/`. |
| `internal/links/` | A repository's page file, `.zcp/links.jsonl` (docs/spec-mate.md §2.8g): parse, validate, canonical form, three-way merge, difference and one service's answer. Pure, stdlib only. |
| `internal/devsup/` | The dev-server supervisor `cmd/zcp-devsup` runs as a dev setup's `run.start` in every dev container (docs/spec-mate.md §2.8a.2). Standalone: stdlib and `golang.org/x/sys` only, no `internal/` import, so the binary stays small and static. |

---

## OK / not OK examples

### OK — ops uses topology predicate

```go
// internal/ops/discover.go
import (
    "github.com/zeropsio/zcp/internal/platform"
    "github.com/zeropsio/zcp/internal/topology"
)

func classifyService(s platform.ServiceStack) topology.RuntimeClass {
    if topology.IsManagedService(s.ServiceStackTypeVersionName) {
        return topology.RuntimeManaged
    }
    return topology.RuntimeDynamic
}
```

### NOT OK — ops imports workflow

```go
// internal/ops/discover.go
import "github.com/zeropsio/zcp/internal/workflow"  // FORBIDDEN

func reportRecipe(plan *workflow.RecipePlan) error { ... }
```

`architecture_test.go` fails.
Anything genuinely shared between ops and workflow belongs in
`topology/` (ZCP vocabulary) or `platform/` (wire shapes).

### OK — tool boundary converts string → topology type once

```go
// internal/tools/workflow_close_mode.go
func handleCloseMode(input WorkflowInput, stateDir string) (...) {
    cm := topology.CloseDeployMode(raw)  // boundary conversion
    if !validCloseModes[cm] {            // validate against the closed set
        return convertError(...), nil, nil
    }
    // cm is topology.CloseDeployMode from here on; no more string casts.
    // ...persist via workflow.UpdateServiceMeta, comparing typed values.
}
```

### NOT OK — tool casts at the comparison site

```go
if string(topology.BuildIntegrationWebhook) == input.Integration {  // boundary leak
    ...
}
```

Cast-for-comparison is the symptom of unparsed input. Parse once at the
entry, then compare typed values.

### NOT OK — workflow imports ops

```go
// internal/workflow/develop_step.go
import "github.com/zeropsio/zcp/internal/ops"   // FORBIDDEN
```

Workflow describes WHAT, ops execute it. The caller (a tool handler in
layer 4) runs the engine step, observes that the engine returned an
action ("deploy this service", "verify subdomain"), and then invokes
the matching `ops/` operation. Workflow itself never reaches sideways
into ops.

If a true shared piece between workflow and ops surfaces, extract it
into `topology/` (when it's a ZCP-vocabulary type), into `platform/`
(when it's a wire shape), or into a new cross-cutting peer package.
Never an upward or sideways import.

### OK — auth goes direct to platform

```go
// internal/auth/auth.go
import "github.com/zeropsio/zcp/internal/platform"

func Login(...) error {
    return platform.NewClient(...).GetUserInfo(ctx)
}
```

`auth/` runs before the engine exists; it is the bootstrap loop. This is
the documented exception, not a license to add more.

---

## How to add a new shared type

1. **Is it a Zerops API shape?** → goes into `internal/platform/`.
2. **Is it a ZCP organizing concept (mode, classification, predicate)?**
   → goes into `internal/topology/`.
3. **Is it engine state (phase, session, briefing-side struct)?** →
   `internal/workflow/`.
4. **Is it a discrete platform operation result?** → `internal/ops/`.

If you find yourself reaching for `import "github.com/zeropsio/zcp/internal/workflow"`
from `ops/` because of a type, the type is in the wrong package. Move
it to `topology/`.

---

## Why this layering matters

ZCP is increasingly authored and audited by LLMs. A four-layer model with
a single shared-vocabulary package gives an LLM a stable mental map:

- New shared type? → `topology/` first.
- Need to call the platform from workflow? → no, that is the caller's
  job; the engine surfaces an action.
- Adding a predicate over Zerops type strings? → `topology/predicates.go`,
  not yet another helper file.

The pinning (`architecture_test.go`) means these decisions get
flagged automatically when an LLM (or human) drifts. Without the pin,
the layering decays back to the god-package state we extracted out of.
