---
id: bootstrap-provision-rules
priority: 2
phases: [bootstrap-active]
routes: [classic]
steps: [provision]
title: "Provision rules (classic route — import-yaml construction)"
---

### Hostname format constraint

API rule: 1–40 chars, **lowercase letters and digits only** (`a-z`,
`0-9`), first char a letter. No dashes, underscores, uppercase, or dots.
Violations fail import with `serviceStackNameInvalid`.

Valid: `appdev`, `app42`, `apistorage`, `workersearch`.
Invalid: `42db`, `my-cache`, `my_app`, `MyApp`, `app.dev`,
`app123456789012345678901234567890123456789`.

### Managed service hostname conventions

Canonical hostnames:

| Hostname | Types |
|---|---|
| `db` | postgresql, mariadb |
| `cache` | valkey (a Redis or KeyDB ask too: Zerops has no KeyDB) |
| `queue` | nats (also for RabbitMQ), kafka |
| `search` | elasticsearch, meilisearch, typesense |
| `storage` | object-storage, local-storage (files via `run.volume`, not the retired shared storage), seaweedfs |

**Deployment variant + scaling.** HA vs single node is encoded in the
service `type`, not a separate field: `<svc>:single@<ver>` (default) or
`<svc>:ha@<ver>` (3-node cluster, production-grade). Use `:single@` unless
the user asks for production HA. Set `priority: 10` so managed services
initialize before runtime services (default 5).

PostgreSQL and Valkey also take a `profile` (scaling tier — see
`zerops_knowledge uri="zerops://docs/agents/choose-database"` and
`zerops_knowledge uri="zerops://docs/agents/choose-cache"`). Omitting `profile` applies a
default (PostgreSQL single → `oltp-staging`, HA → `oltp-production` =
dedicated CPU + high minima); set it explicitly — dev → PostgreSQL
`oltp-hobby` / Valkey `hobby`, production → `oltp-staging` / `staging`,
higher only on a clear load signal. A hobby PostgreSQL's connections
(`max_connections` follows its RAM, a few reserved) serve every part's dev
and stage at once, twice for a part that runs in two containers: cap each
part's connection pool so all of them fit, or connect through pgBouncer on
port `6432` with `sslmode=require` (it takes only TLS). Other managed types
(MariaDB, ClickHouse, Kafka, …) have no profile — scale them with
`verticalAutoscaling`.

**OS variant.** The OS is part of the runtime `type` / `base`, never a
separate field: `<os>/<tech>@<ver>` — `ubuntu/nodejs@22` or
`alpine/nodejs@22`. Every runtime ships both (deno: ubuntu only; docker:
alpine only). Write the prefix explicitly in the import `type` AND in both
`build.base` and `run.base` of zerops.yaml, and keep it identical to the
service type `zerops_discover` reports — `run.base` rewrites the service's
OS on every deploy, and a build/run OS mismatch compiles native modules
against the wrong libc. Changing the prefix invalidates the build cache.

**Legacy forms** — older YAML, recipes and docs still carry these; the
platform accepts them, the schema marks them deprecated, never author them;
read each as its equivalent:

- Legacy: `type: <svc>@<ver>` + `mode: NON_HA` / `mode: HA` ≡
  `<svc>:single@<ver>` / `<svc>:ha@<ver>`
- Legacy: `base: nodejs@22` + `os: ubuntu` ≡ `ubuntu/nodejs@22`
- Legacy: a bare `nodejs@22` ≡ `alpine/nodejs@22`, in import and in
  zerops.yaml alike; a version without an Alpine image (such as Deno 2.9)
  resolves to Ubuntu. `run.base` wins at deploy, so when rewriting legacy YAML keep the
  OS equal to the type from `zerops_discover`.

### Runtime service properties

Set these during import-yaml generation:

| Property | Dev service | Stage service | Simple service |
|----------|-----------|---------------|----------------|
| `startWithoutCode` | `true` | omit | `true` |
| `maxContainers` | `1` | omit | omit |
| `enableSubdomainAccess` | `true`* | `true`* | `true`* |
| `verticalAutoscaling.minRam` | `1.0` for compiled runtimes | `1.0` for Node.js | omit |

A Node.js stage at the default minimum RAM is OOM-killed at start; raise
it further when its `run.initCommands` are.

\* Omit `enableSubdomainAccess` entirely for a runtime whose submitted
plan set `publicAccess: "none"` — that runtime is internal-only by
intent, and a stale `true` would surface a subdomain the plan asked to
keep private.

`startWithoutCode: true` lets dev/simple reach ACTIVE before first
deploy; without it they sit at READY_TO_DEPLOY, blocking SSHFS and SSH.
Stage deliberately omits it and waits at READY_TO_DEPLOY for the first
dev→stage cross-deploy.

**Never put `mode`, `:ha`/`:single`, or HA in any form on a runtime
service** — runtimes have no deployment variant. The `mode` field (legacy
`NON_HA`/`HA`) belongs only to managed services, and even there the variant
`type` has replaced it. For runtimes, the dev/standard/simple distinction is
committed in the discover-step plan via `bootstrapMode`, which composes the
runtime properties (`startWithoutCode`, `maxContainers`, paired stage entry)
into the import yaml at provision time. Adding `mode: DEV` (or similar
invented values) silently fails.

Expected post-import states: Dev/Simple → ACTIVE, Stage →
READY_TO_DEPLOY, Managed → ACTIVE, Zerops Box → ACTIVE.

### Zerops Box entry

A Box the plan names takes its `hostname` and `type: ubuntu/zbox@1` —
none of the runtime properties above, no `mode` and no container counts
(it is one VM). Add `enableSubdomainAccess: true` only when its
sandboxes will serve ports through URLs. The app reaches it from the
project at `http://<box>:8080`, with `${<box>_ZBOX_WORKSPACE_API_KEY}`
wired in its zerops.yaml `run.envVariables`.

### Import YAML — `project:` block dichotomy

`zerops_import` operates within an EXISTING project (the one ZCP is
attached to) and **rejects YAML containing a top-level `project:`
block** with `IMPORT_HAS_PROJECT`. The block is only valid for the
`zcli project project-import` create-new-project flow.

If the YAML you constructed (or copied from a recipe template, or saw
in a Zerops doc) starts with `project:` → strip that block before
calling `zerops_import`. If it carried project-level env vars, set
them at project scope FIRST via:

```
zerops_env action="set" scope="project" key="<KEY>" value="<value-or-preprocessor-directive>"
```

Preprocessor directives (e.g. `<@generateRandomString(<32>)>`)
evaluate server-side; pass the literal string, not a pre-rendered
value. After all project-level keys are set, submit `services:`
verbatim to `zerops_import`.
