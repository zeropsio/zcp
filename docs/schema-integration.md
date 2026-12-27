# Live Schema Integration

ZCP fetches the official Zerops JSON schemas at runtime and uses them **for validation only**. The LLM never sees the raw schema — it gets curated knowledge from the docs page `agents/configuration`, zcp's own rules from `core.md`, and live service types from `AvailableStacks`.

## What schemas

Two public JSON schemas, no auth required. The host is **derived from `ZCP_API_HOST`** at runtime (`schema.URLs`), so validation hits the instance the user deploys to; dev tooling (`schema sync`/`check`) + the empty-host default pin `schema.CanonicalAPIHost` (`api.app-prg1.zerops.io`):

| Schema | Path | What we extract |
|--------|-----|-----------------|
| **zerops.yaml** | `…/settings/zerops-yml-json-schema.json` | `build.base` + `run.base` enums |
| **import.yaml** | `…/settings/import-project-yml-json-schema.json` | service type enum, corePackage enum, objectStoragePolicy enum |

Embedded-seeded so `Get` is never nil, then refreshed live on a 15-min TTL. Fetches are coalesced (one HTTP fetch at a time), poison-guarded (an `HTTP 200 {error:502}` empty-enum body is rejected, last-good kept), bodies capped at 5MB. All enums precomputed into O(1) lookup sets at parse time.

The public schema is the client-side source of truth for type/base syntax and
existence. Runtime service-version **availability** is a separate fact: the
authenticated platform client reads `/service-stack-type/search`, keeps only
versions whose status is `ACTIVE`, and `schema.Cache` overlays that set on the
public import-schema enum before exposing the catalog to normal server tools.
Build/run-base membership remains public-schema-only because the ACTIVE endpoint
does not own those enums. Managed/runtime/utility **classification** lives in
`internal/topology`; all matching is composite-aware
(`topology.CanonicalBareForm`) so a bare authored type matches a composite-only
live schema.

The ACTIVE read is runtime-only and read-only. It uses the authenticated client
the running ZCP server already needs; it is not part of schema artifact sync or
CI. On an ACTIVE read/filter failure, the cache logs the degradation, marks
`ActiveStatusUnavailable`, and keeps the unfiltered public schema usable; the
platform import API remains the final availability authority.

Local Storage is a third managed storage kind alongside object and shared
storage. Its catalog identity is the exact single-only composite
`local-storage:single@1`: the `:single` token is admissible identity syntax, but
does **not** mean the service accepts a legacy sibling `mode:` field or supports
an HA variant. The variant-syntax guard admits that exact identity without
weakening invalid runtime/object-storage checks; `local-storage:ha@1` remains rejected, and
`SupportsHAVariant` remains the schema-derived HA authority.

## Where we use it — validation only

### 1. Bootstrap target validation

When the LLM completes a bootstrap/recipe plan, the submitted target service **types** are validated against the schema-derived catalog (`internal/workflow/validate.go`: `ValidateBootstrapTargets` → `catalogTypeErrors`):

| Field | Validated against | What it catches |
|-------|------------------|-----------------|
| `RuntimeTarget.Type` | import.yaml service type enum (`HasServiceType`) | Invalid runtime like `foobar@1.0` |
| `RuntimeTarget.StageType` | import.yaml service type enum (`HasServiceType`) | Invalid stage runtime type |
| managed `dep.Type` | import.yaml service type enum (`HasServiceType`) | Invalid managed dependency type |

The normal server supplies the runtime ACTIVE-filtered schema cache. A
`schemas==nil` sim/offline path skips existence checks, and a cache without an
ACTIVE provider can only check public-schema membership. The platform
re-validates at import regardless. Membership is equivalence-aware, so a bare
authored type (`php@8.4`) matches a composite-only live enum
(`alpine/php@8.4`).

`build.base` / `run.base` enum validation is **separate** — it does not happen here. It runs against the zerops.yaml schema in `internal/schema/validate_bases.go` (`CheckZeropsBasesLive`, using `HasBuildBase`/`HasRunBase`) and is invoked only from the authoring recipe gate (`internal/authoring/recipe/validators_zerops_yaml_schema.go`).

**Why this matters:** `build.base` and `run.base` enums are different from service types — only the zerops.yaml JSON schema carries which values are valid for `build.base`. The (now-deleted) stack-types API never carried build bases at all (its BUILD category was only `*/build_runtime`), which is precisely why the schema is the irreplaceable single source.

### 2. Import (`zerops_import`) — server-side only

`zerops_import` takes **no client-side validator** (`internal/tools/import.go`: "takes no client-side type catalog"). The Zerops API is the sole validator for everything the import YAML declares — fields, types, modes, hostnames — and returns structured `apiMeta` on the error response when anything is wrong. There is no client-side type/mode/policy enum check on this path.

(`mode:`/HA is in any case retired as an import field — HA is now a type variant `postgresql:ha@16`, not a `services[].mode` value — so nothing client-side reads it.)

### 3. Export / launch structure validation

The export and launch bundle builders validate the YAML they emit against a **structure-only** schema (`internal/schema/validate_structure.go`: `ValidateImportYAMLStructure` / `ValidateZeropsYAMLStructure`), called from `internal/ops/bundle/export.go` + `launch.go` (and the recipe push path in `internal/sync/push_recipes.go`). The volatile membership enums (`services[].type`, `zerops[].build.base`, `zerops[].run.base`) are stripped, but the **stable** enums are preserved — so a bad `objectStoragePolicy` / `corePackage` / `location` / `cpuMode` value, a typo'd field (`additionalProperties:false`), or a missing required field still rejects client-side here. See `validate_structure_test.go` ("bad objectStoragePolicy still rejected"). This is NOT the `zerops_import` path.

### 4. Group recipe proposals

Decision: Every generated or targeted group tier is checked against the cached published Zerops import schema before it is proposed, and a failure names the service, the tier file, the schema path and the correction.

Decision: Configuration is validated against the schema Zerops publishes, never against a zcp field list; a missing or uncompilable schema is "validation unavailable", never "invalid recipe".

Decision: A tier that fails validation is not proposed; the agent's tool result says what to fix, and an edited (agent- or person-owned) proposal is never overwritten.

The server shares its host-derived `schema.Cache` with every recipe pass. `Cache.ImportValidator`
compiles the cached publication's full import document with its declared JSON Schema draft,
retaining the source URL and canonical JSON SHA-256. The embedded seed remains the catalog and
offline-validator floor; it cannot establish a published-schema verdict before the first
successful fetch. A refresh failure retains the last fetched publication. The runtime ACTIVE
overlay affects the extracted type catalog, not this document.

Composition validates every generated tier, and `writeRecipeChange` validates the final tier
bytes after scaling and service splices, before opening or pushing a change. Findings carry
service identity, tier path, instance pointer, schema pointer and a correction derived from the
same document. Nested `verticalAutoscaling`, `objectStorageSize` and the unversioned
`object-storage` type follow the publication; there is no additional field list. An edited
proposal keeps its existing ownership protection. This checks configuration only: placement,
closure and HQ delivery remain their existing owners, and Zerops' import API remains the final
import authority. `zerops_import` retains its API-only contract above.

Tests: `TestImportValidator_CachedPublication_UsesPublishedConstraints`,
`TestImportValidator_PublicationUnavailable_NeverUsesEmbeddedFloor`,
`TestGroupRecipeScaling_FlatMinCPU_RefusesBeforeProposal`,
`TestGroupRecipe_RPSchema_ProposesAgainstPublishedSchema`,
`TestGroupRecipe_SchemaUnavailable_ReportsUnavailableWithoutProposal`.

## What we explicitly do NOT use schema for

### LLM knowledge injection

The LLM gets its knowledge from two existing mechanisms:

1. **`core.md` and the docs page `agents/configuration`** — `core.md` holds the rules that only zcp has, and the docs page describes both YAML files. Both give context that the JSON schema doesn't have.

2. **`AvailableStacks`** — the runtime cache's public-schema catalog with the
   ACTIVE service-version overlay (`FormatStackList` / `FormatServiceStacks`
   over `*schema.Schemas`), injected into the bootstrap discover response and
   the knowledge briefing. Shows currently active concrete service versions
   grouped compactly by canonical bare base (e.g., `nodejs@{20,22}`), `[B]`
   markers for runtimes whose base is also a public-schema `build.base`, and a
   `Build-only:` line for build bases with no runtime (e.g. `php`).

These two cover everything the LLM needs. Adding the formatted JSON schema on top would duplicate both without adding new information.

## Schema freshness and drift policy

Schema drift answers one question only: whether either canonical public
`/settings` JSON schema differs from the committed embedded copy, apart from the
order of `allOf` branches, which has no meaning in JSON Schema. `schema sync`,
`schema check`, and the version snapshot derived by sync consume only those
public schemas. They do not query service-type activity state, resolve
credentials, or modify platform state.

Runtime refresh is deliberately different: it fetches the host-derived public
schemas and then applies the authenticated, read-only ACTIVE service-version
overlay before publishing the cached catalog. This separation keeps the
committed artifact byte-comparable to its public authority without advertising
disabled concrete service versions during normal operation.

`zcp schema check` keeps its developer-friendly compatibility behavior: an
upstream failure reports `SKIP` and exits `0`. `zcp schema check --strict` is the
CI policy surface and must never turn an inconclusive public-schema fetch into
green:

| Outcome | Exit |
|---|---:|
| committed artifacts match the public schemas | `0` |
| either public schema differs from its committed artifact | `2` |
| public schema fetch, parsing, or poison validation fails | `1` |

The scheduled/manual GitHub workflow runs only from `main`, uses
`permissions: contents: read`, has no pull-request trigger, carries no Zerops
secret or GitHub Environment, and invokes strict mode. It performs read-only
HTTPS GETs against the canonical public schema endpoints.

## Code locations

| Package | File | What it does |
|---------|------|-------------|
| `internal/schema` | `schema.go` | Parse JSON schemas, extract enums, build O(1) lookup sets |
| `internal/schema` | `cache.go` | 15-min TTL runtime cache, embedded-seeded + poison guard, concurrent-fetch coalescing, ACTIVE-provider composition |
| `internal/schema` | `active_filter.go` | Runtime-only ACTIVE overlay for concrete import service versions; keeps versionless/rolling forms |
| `internal/schema` | `validate_jsonschema.go` | `Cache.ImportValidator` compiles the cached publication for group tiers; source URL/digest and service/schema-path/correction findings; existing embedded validators remain offline floors |
| `internal/schema` | `validate_structure.go` | Structure-only validators for export/launch (`ValidateImportYAMLStructure`/`ValidateZeropsYAMLStructure`; volatile type/base enums stripped, stable enums kept) |
| `internal/schema` | `validate_bases.go` | `CheckZeropsBasesLive` — validate `zerops[].build.base`/`run.base` against the live base enums (`HasBuildBase`/`HasRunBase`) |
| `internal/schema` | `sync.go` | `schema sync`/`check`: canonicalize public schemas, refresh embedded copies, and detect exact drift |
| `internal/platform` | `zerops_search.go` | Read current `ACTIVE` service-stack versions for the runtime cache; no platform mutation |
| `internal/workflow` | `validate.go` | `ValidateBootstrapTargets`/`catalogTypeErrors` — validate bootstrap target service types via `HasServiceType` |
| `internal/authoring/recipe` | `validators_zerops_yaml_schema.go` | `gateZeropsYamlSchema` — authoring recipe gate; runs the structure + base-enum validators over the session's zerops.yaml |
