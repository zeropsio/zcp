# Zerops Environment-Variable Lifecycle — Ground-Truth Specification

> **Method**: triangulated across independent sources; every claim carries an
> evidence tag. Highest authority = live empirical.

## Evidence tiers
| Tag | Source | Authority |
|---|---|---|
| `[LIVE]` | REST and in-container SSH on a test project using `none`, 2026-05-27/28 (+ REST 2026-05-14) | **Highest** — observed |
| `[LIVE 05-28]` | REST on fresh test projects using the default `service` | **Highest** — observed |
| `[SDK]` | `zerops-go@v1.0.20` env DTOs/enums | High — API shape |
| `[GUI]` | `zeropsio/frontend-legacy` (platform's own GUI) | High — platform model |
| `[DOC-A]` | Zerops-authored docs | Medium — documented intent |
| `[DOC-B]` | `features/env-variables.mdx` in `zeropsio/docs`, once partly ZCP prose round-tripped via the retired `sync push guides` | **Weak / circular** — never sole basis |

---

## 1. The model — two scopes, ONE type enum (`USER | SYSTEM`) + a `sensitive` flag, **three read surfaces**

Env is NOT one uniform thing. Two **scopes**, each its own entity, since 2026-08 sharing one type enum `[SDK][GUI][LIVE 08-21]`:

| Scope | Entity / store | Type enum | Extra fields | Set via |
|---|---|---|---|---|
| **Project** | `ProjectEnv` (`project.envList`) | `USER` \| `SYSTEM` | `Sensitive`, `Editable` | `POST/PUT project/{id}/env`, `PUT project/{id}/env/file` (bulk) |
| **Service** | `ServiceStackEnv` / `UserData` | `USER` \| `SYSTEM` (legacy `READ_ONLY`\|`EDITABLE`\|`SECRET`\|`INTERNAL`\|`ENV` retired 2026-08; the pinned SDK enum still lists them but the wire never returns them) | `Sensitive` (**REQUIRED on every write** — `POST service-stack/{id}/user-data` → 400 `invalidUserInput metadata.sensitive:["field is required"]` without it `[LIVE 08-21]`; `PUT user-data/{id}` requires it per OpenAPI `RequestUserDataPut` — not live-observed without the flag), `serviceStackId` (no `Editable`) | `POST service-stack/{id}/user-data` (ZCP hand-rolls it: the SDK body lacks `sensitive`), `PUT user-data/{id}` (in place), `PUT service-stack/{id}/user-data/env-file` (bulk) `[LIVE 08-21]` |

- Both scopes now share `USER | SYSTEM`; a service env is still a userData record (`UserDataId`, not `EnvId`). `[SDK][LIVE 08-21]`
- **Yaml-baked `zerops.yaml run.envVariables`** for the active app version are userData records of type `USER` with `editable:false` on the **app-version** surface `[LIVE 08-21]` (pre-2026-08: type `ENV`) — and since 2026-08 they are ALSO mirrored on the slim `service-stack/{id}/env` as `USER` records that are **read-only**: `POST` of the same key → 400 `userDataDuplicateKey`, `PUT user-data/{id}` → 400 `recordIsReadOnly`, `DELETE user-data/{id}` → 400 `userDataDeleteForbidden` ("Deleting system userData is forbidden"). `[LIVE 08-21]`
- **User-set vs yaml-baked on the slim `/env` is NOT distinguishable by type** (both `USER`; the slim item carries no `editable`). The user-set layer = slim `/env` `USER` records MINUS the keys of the active app-version `userDataList` `USER` entries — user-set vars never appear in that list (`[LIVE 08-21]`, re-read after the env-change process FINISHED). The mirror is the version named by the slim `/env`'s own `appVersionId` (`SYSTEM`): from the start of a build that is the version being built, about half a minute before it is the active one (`[LIVE 12-25]`: rows created 00:03:29, version active 00:03:58), so its keys are subtracted too. A version deleted before it became active stays named there, and its read answers 404 `appVersionNotFound` `[LIVE 12-26]`: nothing is being built then, and only the active version's keys are subtracted (`comingVersionEnvVars`, `TestLeaseBranchEnv_BEBuilding_TheBuildingVersionsVariablesAreNotThePools`). ZCP derives it that way (`ops.FetchServiceUserEnvs`).
- **THREE read surfaces — which one returns yaml-baked is load-bearing:** `[SDK][LIVE 05-28]`
  - `GET service-stack/{id}/env` → `ServiceStackEnvList` (**slim**). What ZCP's `ops.FetchServiceEnv` uses. `[LIVE 08-21]`: `SYSTEM` intrinsics (hostname, serviceId, projectId, appVersionId, appVersionName, zeropsSubdomain, PATH, ZEROPS_*) + `USER` = user-set userData **AND the read-only mirror of yaml-baked `run.envVariables`** (pre-2026-08 the yaml-baked vars were ABSENT here — `[LIVE 05-28]` saw exactly 9 intrinsic `READ_ONLY` keys + user-set).
  - embedded `userData[]` on `GET service-stack/{id}` (**rich, service-scope**) — omitted yaml-baked pre-2026-08 (PENDING-4 original finding); UNVERIFIED since the 2026-08 mirror landed on the slim `/env`.
  - **`GET app-version/{activeAppVersionId}` → `GetAppVersionUserDataList` (the yaml-baked surface). `[LIVE 05-28]` THIS returns the yaml-baked vars** (`[LIVE 08-21]`: typed `USER` with `editable:false`, listed alongside `SYSTEM` intrinsics; user-set vars NEVER appear here) (`FOO=fromyaml`, `DBREF=${db_hostname}` as a *template*, `SELFREF=${zeropsSubdomain}`; `[LIVE 05-28]` it also carried `ZEROPS_YAML` = the whole zerops.yaml, **`[LIVE 2026-10-07]` no longer** — the deployed run entries are the `USER`/`editable:false` rows, templates unresolved, and the deployed yaml text is not on this surface). Build entries (`build.envVariables`) are exposed on no surface `[LIVE 2026-10-07]`. **This is what the GUI's "Environment variables from master" reads.** ZCP reads it via `GetAppVersionUserData` / `ops.AppVersionEnvVars` (env-ref validation, generate-dotenv, project-set shadow check, discover/env-get) — the correct source for yaml-baked vars on ANY service (incl. siblings), server-side, no SSH.
- **GUI categories map (load-bearing for ZCP-vs-platform parity)** `[GUI][LIVE 05-28]`:

  | GUI category | Scope / type | Source surface |
  |---|---|---|
  | Project "Environment variables" | project `USER` | `project/{id}/env` |
  | Project "Generated variables" | project `SYSTEM` (envIsolation, *CdnUrl, sshIsolation…) | `project/{id}/env` |
  | Service "Environment variables from master" | yaml-baked `USER` (`editable:false`; pre-2026-08 `ENV`) | **`app-version/{id}` userDataList** (+ read-only mirror on the slim `/env`) |
  | Service "Secret variables" | service user-set `USER` (+ per-var `sensitive` flag; pre-2026-08 type `SECRET`) | `service-stack/{id}/env` (slim) |
  | Service "Generated variables" | service `SYSTEM`/intrinsic (ZEROPS_*, projectId…) | `service-stack/{id}/env` (slim) |

- **Trap — an update without `sensitive` turns a sensitive value plain** `[LIVE 2026-10-07]`: `PUT /project-env/{id}` or `PUT /user-data/{id}` without the field stores the value `sensitive:false` (content readable). Every write sends the flag. ZCP replaces a held value with one PUT that carries it, in both scopes: the row keeps its id, a hidden value stays hidden, and a refused PUT leaves the value, the flag and `lastUpdate` as they were `[LIVE 2026-12-30]`. A held row is never deleted before its new value is stored (`TestEnvWrite_EWRefused_TheValueTheKeyHadStays`).
- All env mutations are async (return a `Process`); only GETs are synchronous. Input bodies cannot set `type` (server-assigned) but MUST set `sensitive` (`[LIVE 08-21]`; the pinned SDK `body.UserDataPost`/`UserDataPut` lack the field, so ZCP hand-rolls the POST on the SDK transport and guards the drift with `TestSDKUserDataBody_StillLacksSensitive`). `[SDK]`

---

## 2. Precedence — who wins the BARE key in the container

**Verified TOTAL order** `[LIVE E3, E3-ext, PENDING-1✓]`:

```
system/platform  >  yaml-baked run.envVariables (ENV)  >  service userData (user-set / secret)  >  project
 (unoverridable)        (owns the key namespace)               (beats project)                     (lowest)
```

- Every edge directly tested: system top (E3-ext); **yaml-baked > service-secret** (PENDING-1✓, order-independent — confirms `[DOC-A]` FEAT:317, refutes the earlier userData>yaml inference); **service-userData > project** (live `DUP`; `[GUI]` UI copy "service-level variables take precedence over project-level ones"; `[DOC-A]` FEAT:313); **yaml-baked > project** (mailpit). Transitively consistent.
- **Two cross-layer key-uniqueness guards** `[LIVE]`: (a) a service env-file using a reserved **system** key → `userDataUseOfSystemKey` 400; (b) a service env on a key already in **yaml `run.envVariables`** → `userDataDuplicateKey` 400 (*"key not unique in service stack frame of reference"*; case-insensitive `[LIVE 2026-10-07]`). The yaml var literally **owns the key** — a colliding secret is silently dropped at import, removed on override, or rejected post-hoc; the two values never coexist.
- **Direct live proof of (b)** `[LIVE 05-28]`: deployed `app` with yaml `run.envVariables: {FOO: fromyaml}` → `PUT service-stack/{id}/user-data/env-file {envFile:"FOO=fromuserdata"}` → **`userDataDuplicateKey` 400** *"UserData key 'FOO' is not unique in service stack frame of reference."* So yaml-baked `> service userData` is not just a precedence ordering — the lower layer **cannot be written at all** for a yaml-owned key. (Refutes any "service-level shadows the yaml var, delete it to fix" model.)
- **The frame of (b) is the version the slim `/env` mirrors** (its SYSTEM `appVersionId`), not the active one `[LIVE 2026-12-26]`. A key the active version's yaml gives and the next version's does not: at `WAITING_TO_BUILD` a write answers `userDataDuplicateKey`, from `BUILDING` on it is accepted. A write accepted during a build reaches no container of that build: its process waits behind `stack.build`, and is `CANCELED` when the build fails, the row staying. A version that ended `DEPLOY_FAILED` (its readiness check found no such variable) stays the mirrored one while the older version runs on, so the key is free, and the same code built again goes active with it. No order of calls puts a moved key there before the first build that needs it.
- **F1 consequence (sharpened):** a yaml-baked shadow (mailpit's `MAIL_MAILER: log`) is fixable **only by editing the yaml** — overriding it via `zerops_env set service` is *structurally impossible* (platform rejects the duplicate key). "Set at service scope" is not just non-durable, it's disallowed → the F1 warning is single-path: edit the yaml + redeploy.

---

## 3. Bare-vs-aliased model + cross-service injection

| Alias | Meaning | Present when |
|---|---|---|
| `<KEY>` (bare) | §2 precedence winner | always `[LIVE E3]` |
| `PROJECT_<KEY>` | the project-scope value (even when shadowed) | for project vars `[LIVE]`; `[DOC-A]` does NOT document this prefix |
| `<hostname>_<KEY>` | a sibling's resolved value | when the source's isolation rules admit the reader (§4) |
| `RUNTIME_<KEY>` | this service's runtime var, readable during build | `[DOC-A][GUI]` |
| `BUILD_<KEY>` | a build var readable at runtime | ✗ REFUTED `[LIVE 2026-06-02]`: `${BUILD_x}` reaches the runtime process as a literal string — build vars are NOT carried into the runtime env |

- With `none`, siblings receive resolved values, including sensitive and YAML-baked values, as `<host>_KEY` aliases. `[LIVE E4]`
- The default `service` rule keeps automatic sibling aliases off for user-defined and managed variables. `[LIVE PENDING-2✓][LIVE 05-28]`
- **Project→service inheritance is NOT gated:** `PVAR` + `PROJECT_PVAR` reach a service even under `service` mode; only service→service sharing is gated. `[LIVE]` The same holds for a service's own values `[LIVE 2026-10-07]`. ZCP relies on it for own values only (§3b).
- **Explicit refs resolve regardless of isolation:** `BREF=${aaa_AVAR}` resolved to `aval` under `service` even though `aaa_AVAR` is not an injected key — refs resolve at deploy/interpolation, independent of the auto-injection gate. `[LIVE]`
- The parser treats `_` as the cross-service ref delimiter (`local` vs `external` ref). Service hostnames are `[a-z0-9]` only (dashes/underscores/uppercase rejected `serviceStackNameInvalid`), so no dash→underscore rewrite applies — a dashed hostname cannot exist. `[GUI][LIVE 2026-06-02]`
- **Unresolved refs stay literal**: `${db_hostname}` to an absent service reaches the process verbatim — no error, no blank (the self-shadow failure class). `[LIVE E7]`; any unresolved `${NAME}` likewise `[LIVE 2026-10-07]`.

---

## 3b. What ZCP has an app reference

A process has its service's own vault values by their names, so ZCP asks for no entry for them. Zerops hands a Shared value to every service by its name too, but ZCP has an app reference each Shared value it needs, so that it keeps working where the platform stops doing that. In the Mate's own project a restart stops the agent's dev servers, so `zerops_env set`/`delete` restarts only entry readers. It names the running services that have the key only by its name, for the agent to restart those it needs. That is the owner for a service's own key, and every runtime for a Shared key that no entry references. An entry or an own value of the same name shadows a Shared key, so that service isn't named. Resolution of `${NAME}` inside an entry of service S `[LIVE 2026-10-07]`:

| Reference | Resolves to |
|---|---|
| `R: ${SHARED}` | the Shared value — renames resolve, sensitive values too |
| `R: ${OWN}` | S's own vault value (own beats Shared) |
| `R2: ${R}-x` | another entry of S — chains resolve |
| `${app_hostname}`, `${host_KEY}` | that service's value |
| `KEY: ${KEY}`, also with a default or a modifier | the **literal** `${KEY}` — for a Shared key too — and every other entry of S referencing `KEY` gets the literal as well |
| `${NAME}` nothing provides | the literal `${NAME}` |
| `${NAME:-default}` | the value of `NAME`, or the default if nothing provides it; a `NAME` that exists with an empty value gives that empty value, **not** the default `[LIVE 2026-12-26]` |
| `${NAME\|upper}`, `${NAME:-default\|upper}` | the same, changed by each modifier in order (`topology.EnvRef.Modify`) |

- **Build** `[LIVE 2026-10-07]`: in `build.envVariables`, `${SHARED}` resolves; S's **own** vault value `${OWN}` does NOT (literal) — the build runs in a separate container.
- Consequence for authoring: an own value is stored under the name the app reads, with no entry. Any other entry is named what the app reads and the value it references carries a different name (`APP_KEY: ${APP_KEY_SECRET}`, `DATABASE_URL: ${db_connectionString}`) until Zerops resolves same-name references.
- ZCP: `ops.ServiceEnvScope` / `ops.EnvKeyReaders` implement the table on the deployed rows; `zerops_env` set/delete restart only the readers of the key; the deploy preflight fails a `${NAME}` nothing resolves (`<host>_env_unresolved`) and a same-name entry (`<host>_env_self_shadow`).

---

## 4. envIsolation — modes + mutability

`envIsolation` is an editable `SYSTEM` project variable with default `service`.
Set it at import with `project.envIsolation` or `services[].envIsolation`. Update
the existing project entry in place. A duplicate returns `projectEnvDuplicateKey`,
deleting it `userDataDeleteForbidden`. `[LIVE 05-14][LIVE 05-28][LIVE 12-24][SDK]`

The source service's rules govern automatic sharing. A service inherits the
project rules unless it sets its own. `none` shares with all siblings and
`service@<host>` grants sharing to a named sibling. `-service@<host>` takes
precedence over either grant. [Zerops isolation rules](https://docs.zerops.io/features/env-variables#isolation-rules).

ZCP refuses `none` on a Swarm pool, on its own service and on the project, set or
imported. It would hand every service of the project the pool's `API_TOKEN` and
`ADMIN_TOKEN`, or the `ZCP_API_KEY`.

New Mate projects use `service service@<container>` to share with the Mate's
container. [Mate contract C-14](spec-mate.md#28-the-zcpmate-contract).

---

## 5. Propagation & lifecycle

**Mechanism** `[LIVE E1]`: a `zerops-zembed` daemon maintains `/etc/zerops-zembed/env.json` (flat merged map). Project/service env changes are written there **in place, ~5–10 s, NO container restart**. The **running PID1 keeps its boot-time environ** — only newly-spawned processes see the change. This reconciles docs' "restart required" (true for the running process) with reality (the value lands without a restart).

| Event | Reaches container | Restart? | Running process sees it? |
|---|---|---|---|
| set project env | zembed, ~5 s | No | new processes only |
| set service userData | zembed, ~6 s | No | new processes only |
| delete project/service env | removed (+ aliases), ~10 s | No | new processes only |
| change `zerops.yaml run.envVariables` | **only on redeploy** (baked into app version) | new container | yes |
| restart service | re-reads merged env.json at boot | yes | yes |
| sibling change | `<host>_KEY` updates, ~8 s | No | new processes only |

- **A reference whose value appears after a container started stays literal in what already runs** — the sibling-change row: another service's `zeropsSubdomain`, referenced before that service is deployed with its subdomain on, reaches env.json once it exists, so a newly spawned shell reads the value while every process already running keeps the literal `${…}` it booted with — and so does a dev server a still-running supervisor restarts, since `zcp-devsup` hands its servers its own boot environ (`cmd/zcp-devsup/run_unix.go`, `Env: os.Environ()`). Only a restart or redeploy of the service applies it. The pull-on-demand `develop-env-var-channels` atom carries it (the inline first-deploy payload is at its MCP soft cap, `TestCorpusCoverage_OutputUnderMCPCap`).
- Platform does NOT auto-restart on env set; ZCP's `zerops_env set` adds the restart — of the services whose deployed entries read the key (§3b), never a managed service, a Swarm pool or a Zerops Box (a Box applies its variables at once and its API key on a reload — `spec-workflows.md §8 PS-8`). `[DOC-A][LIVE]` A running process keeps its boot env after a write; a restart applies it, and `stack.restart` keeps the container `[LIVE 2026-10-07]`.
- **PHP-FPM caveat — reload does NOT re-read env/config; restart does** `[LIVE 05-28]`: for PHP runtimes, `zerops.yaml`-configured `PHP_INI_*` / `PHP_FPM_*` vars are applied by `zerops-zenv` rewriting the FPM config files on `reload`, but zenv does **not** send the FPM master `SIGUSR2` — so the running master keeps its old config; only a `restart` (or a manual `kill -USR2 <fpm-master-pid>`) re-reads them. `getenv()`-style env likewise stays at the PID1 boot environ until restart. Consequence: for PHP, prefer **restart over reload** when an env or `PHP_*` config change must take effect — which is why `zerops_env set` restarts rather than reloads.

---

## 6. API visibility — NO single endpoint is complete, but the env IS API-observable in pieces

The **single `GET service-stack/{id}/env` (slim)** endpoint that ZCP uses returns only a sliver of the ~511 container keys — `SYSTEM` intrinsics + `USER` (user-set userData + the read-only mirror of yaml-baked `run.envVariables`, `[LIVE 08-21]`). It does NOT return project envs, cross-service `<host>_` aliases, or platform-injected runtime vars. Pre-2026-08 it also omitted the yaml-baked vars (9 intrinsic `READ_ONLY` keys + user-set, `[LIVE 05-28]`). `[SDK]`

- This is an **API-incompleteness** problem for *that one endpoint* — but **the effective env IS reconstructable from the API** by combining surfaces (no SSH required):
  - **project vars** ← `project/{id}/env` (or project-search `EnvList`). `[SDK]`
  - **yaml-baked `run.envVariables`** ← **`app-version/{activeAppVersionId}` userDataList** `[LIVE 05-28]` (the key correction — see §1; this is the GUI "from master" source, works for any service incl. siblings).
  - **service user-set + intrinsic** ← slim `service-stack/{id}/env`.
  - cross-service refs appear in app-version userData as **unresolved templates** (`${db_hostname}`); to see the *resolved* value, read in-container (`/etc/zerops-zembed/env.json` via SSH) or `project/{id}/env-file?overrideEnvIsolation=…` (env-file render resolves refs — `[LIVE 05-28]`).
- **Implication (corrected):** ZCP need NOT be slim-blind. A cross-layer shadow check, an env-ref validation, or a "container env review" can assemble project + app-version-userData + service-env from the API. Reading the local `zerops.yaml` (deploy-preflight) is only the *local-mode* alternative; the app-version endpoint is the server-side, sibling-capable source.

---

## 7. Secrets & the `sensitive` flag (2026-08 model)

- **`sensitive` is an explicit, per-variable, REQUIRED write-side flag** on service userData (`POST service-stack/{id}/user-data` `[LIVE 08-21]`; `PUT user-data/{id}` per OpenAPI `RequestUserDataPut`). The platform migrated every pre-existing service secret (old type `SECRET`) to `type:USER, sensitive:false` — e.g. `VSCODE_PASSWORD` and the `ZCP_AGENT_OAUTH_*` flags read back `sensitive:false` after the change. Import `vault:` items carry their own flag (`{value, sensitive}`); every import YAML ZCP writes or teaches uses `vault:` with the flag explicit for a secret. The deprecated `envSecrets` / `dotEnvSecrets` and the GUI secret editor still create user-set `USER` records; an import's `vault:` item keeps the flag it carries — `{value, sensitive: true}` is stored sensitive on a service as on the project, an item with no flag is stored plain whatever its name (so zcp writes the flag explicitly), and under `#zeropsPreprocessor=on` `<@generateRandomString(<N>)>` expands inside a flow item, bare or single-quoted with a prefix `[LIVE 2026-10-07]`.
- **ZCP writes a secret with `sensitive:true` on either scope**: `zerops_env set` takes an explicit `sensitive` input, else picks by key name (SECRET|TOKEN|KEY|PASSWORD|PASS|DSN|PRIVATE|CREDENTIAL → sensitive, else plain — `topology.DefaultSensitive`), except a public name (PUBLIC|PUBLISHABLE with no SECRET|PASSWORD|PRIVATE beside it), which stays plain, and except a name that ends in a setting's word about the secret (`JWT_SECRET_EXPIRES_IN`, `CACHE_KEY_PREFIX`, `TOKEN_TTL_SECONDS`), plain unless its value may be a key (16 characters or more with no space, and a digit or no separator among them); a sensitive value is hidden, not lost — `GET /project-env/{id}/reveal` and `GET /user-data/{id}/reveal` decrypt it for a token in sudo mode, and a personal access token always is (its `sudoUntil` slides two hours ahead with each call; a password session gets `403 notInSudoMode`) `[LIVE 2026-10-07]`, so Mate's vault shows it to the person who asks; git-push-setup `GIT_TOKEN` and launch-production's staged token (`ZCP_LAUNCH_TOKEN_<ID8>`) always write `sensitive:true`, and so does `zerops_env set` for a pool's `API_TOKEN`/`ADMIN_TOKEN` or a Box's `ZBOX_` variable on that service, whatever its `sensitive` input (spec-workflows §8 PS-6). An empty value is written plain whatever its name or the `sensitive` input, a pool's or a Box's credential aside: there is nothing to hide, and an empty plain variable counts as not given. `zerops_import` sends a service's empty `vault` value plain the same way. The `ZCP_AGENT_OAUTH_*` flags are the one deliberate exception: `zcp agent mark-oauth` writes them `sensitive:false` (matching the GUI's own writer), because the GUI's `/user-data/search` read path redacts sensitive content even for the org owner — a sensitive flag row would read back as NOT authorized in the GUI though the platform holds it `true`. `ops.MarkAgentOAuth` migrates a pre-existing sensitive row (the same row, now non-sensitive) on the next call. Plain config belongs in `zerops.yaml run.envVariables` (§2 channel rule).
- Precedence "yaml basic/runtime overrides secret" is **VERIFIED** `[LIVE PENDING-1✓]`: the yaml-runtime var wins and the colliding secret never registers (see §2). Confirms `[DOC-A]` FEAT:317. (2026-08: the yaml-baked key is now visibly present on `/env` and rejects set/delete — §1.)
- **In-container = PLAINTEXT**: `/etc/zerops-zembed/env.json` carried `SECRET` values unmasked — the running app needs the real value `[LIVE]` (pre-2026-08). For a `sensitive:true` record under the new model this is **VERIFIED** `[LIVE 08-22]`: a `zerops_env set` write (`sensitive:true`, no restart) was visible in a FRESH SSH session on the same service ~10 s later (`printf %s "$KEY"` → the plaintext value), and git-push-setup's step-6c fresh-session auth probe (credential helper reading the just-written `GIT_TOKEN`) passed on the first attempt — the delivery path is the env store → fresh-session env, independent of the flag.
- **API read is PRIVILEGE-GATED** `[LIVE PENDING-3✓]`: on the SAME `GET /service-stack/{id}/env`, an admin/write token gets `content` **verbatim**; a **read-only token gets `content:"REDACTED"`**. Masking is keyed on `sensitive=true` (non-sensitive vars are verbatim for both), applies to `/env` AND the env-file projection, and is server-enforced — the GUI blur is an *additional* layer, not the only one. A low-privilege holder can enumerate that a secret EXISTS (key/type/sensitive/timestamps) but not its value. `GET /user-data/{id}/reveal` returns the decrypted value of a sensitive item and "requires sudo mode" (OpenAPI, `[LIVE 08-21]` spec read).
  - Admin-verbatim re-confirmed `[LIVE 08-21]`: `POST {key:ZCP_PROBE, content:probe, sensitive:true}` → `GET /env` with an owner token → `{key:"ZCP_PROBE", content:"probe", type:"USER", sensitive:true}` (earlier `[LIVE 05-28]` sample read `type:"SECRET"`). Read-only `REDACTED` half is from the earlier pass.
  - **A project-scoped integration token is masked too, ADMIN on the project notwithstanding** `[LIVE 10-26]`: a token minted `roleCode:NO_ACCESS` for the organization with `ADMIN` on one project (`platform.MintProjectScopedToken` — the farm's and the e2e target's `ZCP_API_KEY`) read a fresh managed PostgreSQL's `password` and `superUserPassword` as `REDACTED`, while an organization member's personal token read them verbatim; every non-sensitive row — `user`, `hostname`, and the `connectionString` *template* (`postgresql://${user}:${password}@…`) — was verbatim for both. So the privilege that unmasks is the organization-level role, not the project's. ZCP: a masked row is never used as the value (`ops.FetchServiceEnv` marks it, `Masked`); generate-dotenv refuses a ref that reaches one — directly or through such a template — with `PERMISSION_DENIED`, naming the withheld `<host>_<var>` and the way out (a token that can read sensitive values), never a bare "could not resolve".
- **`sensitive` is the only secret marker now** — there is no `SECRET` type any more; it is still caller-chosen, not authoritative about the key's nature (pre-change `[LIVE 05-14]`: `ZCP_API_KEY` → `Sensitive=false`; managed `secretAccessKey` → `Sensitive=true`). ZCP's value masking (`RedactEnvValue`) is key-based for credentials (ZCP-owned keys, managed-service credential fields, a Swarm pool's `API_TOKEN`/`ADMIN_TOKEN` and a Zerops Box's `ZBOX_` variables on that service — spec-workflows §8 PS-6) AND flag-based for everything else: a `sensitive:true` row is a person's write-only value and never reaches the agent at any presentation site (discover values, the generate-dotenv preview diff) — masked `<redacted: sensitive>`, key annotated `isSensitive`. Internal value paths (ref resolution, shadow detection, the `.env` file render) read it raw. Consequence: every value `zerops_env set` writes sensitive is write-only for the agent too.
- **A set answer carries no value**: `zerops_env set` answers `stored: [{key, isSensitive, replaced?, empty?}]`, the vault in `scope` and `serviceHostname` — never a value it wrote, plain or sensitive, given or generated by `<@…>`; `isSensitive` is always present, so the answer says whether each key is masked; `empty: true` marks a key stored with no value. A set or a delete refused part way is answered as the refusal, with the names of what it stored or deleted before and those keys' readers restarted (`TestEnvWrite_ETPartway_ARefusalSaysWhatChangedAndRestartsItsReaders`). The flag covers every key of one call, so a secret set with `sensitive=false` beside a plain key is stored plain and reads back unmasked; an answer that echoed plain values put it into the conversation. The agent reads a plain value back by name when it needs it (`zerops_discover includeEnvValues=true`); the shadow check reads the written values inside zcp (`ops.StoredEnv.Value`, never marshalled). `TestEnvSet_StoredEcho_NamesKeysNeverValues`.
- **A refused secret write never echoes the value it was sent**: a non-2xx answer to a service userData write is decoded by hand — a malformed body maps to a generic error, never its bytes (`TestUserDataWrite_MalformedResponses_ArePlatformErrorsWithoutBody`) — and a well-formed `{error:{code,message,meta}}` refusal of a `sensitive:true` write has the submitted value removed from its code, message and every string of its meta before it becomes the error's message, suggestion and `apiMeta` (`TestCreateServiceEnvVar_RefusalEchoingTheValue_SurfacesWithoutIt`), an update and a Shared write the same (`TestEnvWrites_E23_ARefusalNeverShowsTheHiddenValue`), as the Swarm and Box clients scrub theirs — verbatim and in the forms JSON encodes it, Go's HTML-safe escaping (`<` as `\u003c`, the body zcp sends) and plain, since a refusal quoting the request body carries it encoded (review R4-11, `TestCreateServiceEnvVar_RefusalEchoingTheEncodedBody_SurfacesWithoutIt`). Named limit: a truncated or partial echo is not recognized. zcp's own writes (the Mate's HQ credential on a pool, a dev's secrets copied to a pool) send values no agent saw, and their callers quote the platform's words. A plain write's value is read back in clear anyway, so its refusal keeps its words. Whether the platform echoes a value at all is not probed live; the scrub holds either way.
- **Project-level `sensitive=true` persists** `[LIVE 2026-10-07]` (import `vault:` and `POST /project/{id}/env`); pre-2026-08 it did not (read back `sensitive:false, type:USER`) `[LIVE]`. ZCP writes project-scope secrets sensitive like service-scope ones.
- **A value only the person has is requested, never asked in chat** — in a Mate only: only a Mate's client draws the card, so outside one (plain zcp, a project not in HQ) `request` is not offered and a call of it asks nothing and records nothing; the agent has the person add the key themselves where the project's values are set, never in the chat (`TestEnvTool_Request_NoMate_OffersNoCardAndAsksNothing`). In a Mate: `zerops_env action=request key=… label=… why=… (project=true | serviceHostname | mate=true) [sensitive] [replace replaceWhy] [again]` writes nothing — it validates the key (letters, digits, `_`, no leading digit, no `ZEROPS_` prefix, none of the names Mate's vault never lists: `ZCP_`, `MATE_`, `GITEA_`, `GIT_TOKEN`) the label (one line, at most 60 characters: what the value is, in people's words; none names it from the key, `STRIPE_SECRET_KEY` → "Stripe secret key") and the why (one line, at most 280 characters — what Mate's engine keeps of it, so the person reads every character zcp takes: what it is for and where they find it; steps go in the chat; `reason`, its old name, is taken for it), resolves the scope, and answers `requested: {key, label, why, scope, serviceHostname?, sensitive}` (flag by name when omitted) or, when the key is already in that vault, `alreadySet` (presence only, the value is never read), whose next step names the way to replace a wrong saved value. Mate's engine records the request on the call and asks the person in the composer ("Milo needs your Stripe secret key, for checkout"); the agent is told to say only why, in one sentence, never how it is given; the value goes straight into a vault write as the person, and the agent hears `saved to <vault>/<KEY>` or `declined` in a message of its own (`ops.EnvRequest`, `TestEnvTool_Request`, spec-mate §5.8).
  - **The Mate's own vault**: `mate=true` names the service zcp runs in, whose user variables minus the hidden names (those above and, there only, the container's own machinery: `T3CODE_*`, `VSCODE_PASSWORD`, `*_LEASE_TOKEN`) are the Mate's own vault — the same service ask, nothing restarted for it, its value used with `zcp with <KEY> -- <command>` or `{{env:<KEY>}}` in a `zerops_browser` command. Its home is spec-mate §5.8a.
  - **Replace**: `replace=true` with `replaceWhy` — one line on what is wrong with the saved value (a placeholder, a value Google refuses) — asks for a key the vault holds: `requested` carries `replace: true` and the why Mate shows becomes `<why> — replacing the saved value: <replaceWhy>`, the two together at most 280 characters. Nothing is written: the saved value stays until the person saves, and a held secret is asked as one. `replace` without `replaceWhy`, or `replaceWhy` without `replace`, is refused; for a key the vault does not hold, `replace` asks as any request does (`TestEnvRequest_Replace`, `TestEnvTool_Request_Replace_AsksForTheHeldKey`).
  - **One ask per key and vault** (Mate-gated, spec-mate §2.0): Mate's engine opens no second card for a key and vault whose card is open; zcp tells the agent the prompt is already open. A Mate's zcp records each ask it opens — `<stateDir>/vault-asks/`, one file per key and vault (`shared.<KEY>.json`, `service.<host>.<KEY>.json`) holding the key, label, vault, when it was asked and the id and `lastUpdate` of the row the vault held then, never a value — claimed by hard link, so two racing requests claim it once. While it is open, a request for that key and vault (replace or not) answers `requested: {…}` as any request does, plus `alreadyAsked` — when the open ask was made, RFC 3339 — and its next step says the person's prompt is already open, not to ask again, and names `again=true` for after a message said declined; a repeat without `replace` for a held key whose open ask replaces it answers that ask (`replace: true`). There is no version gate: a mate older than the engine's dedupe draws a second card for a repeat until it updates. The ask is answered — the record dropped, the request answered from the vault as above — once the vault holds the key written since: a row where there was none, another row (a set replaces the row), or the held row's `lastUpdate` later than recorded (a value replaced in place keeps its id). Both env reads carry `lastUpdate` (`platform.EnvAccessor.GetLastUpdate`, `TestEnvReads_CarryWhenEachRowLastChanged`). A record that cannot be read or written never stops an ask. Outside a Mate nothing is recorded, no answer carries `alreadyAsked` (`TestEnvTool_Request_OpenAsk_AnswersAlreadyAsked`, `TestEnvTool_Request_AnsweredAsk_AsksNoMore`).
  - **The person's card restarts the readers on save.** The client writes the vault and restarts each running reader once. Mate's `saved` message names the services that restarted and any failure. zcp sees neither the save nor the message. `requested` carries `readers` (the services whose deployed run.envVariables read the key, as a set finds them) and `restartAfterSave` (the live user runtimes the card restarts — never a service that has the key only by its name (named instead), never the service running the session, a managed service, a pool or a Box), and its next step names them and tells the agent to restart none of them itself; the service running the session is named as never restarted, a stopped reader as taking the value when it starts, a pool's or a Box's own key with its own rule, and a key nothing references with how an app gets it. A repeat answered `alreadyAsked` names the same restarts.

---

## 8. Platform-injected vars (observed sample, not exhaustive)

An **observed sample** (~119 bare on ONE no-config alpine — not a guaranteed universal set) `[LIVE E6]`: identity (`hostname`/`serviceId`/`projectId`/`appVersionId`), the `ZEROPS_*` networking set (NAT/VxLan/VPN ranges+gateways — **incl. `ZEROPS_VpnPrivateKey`/`VpnPublicKey` exposed in-container**), `zeropsSubdomain*`, `apiCdnUrl`/`staticCdnUrl`/`storageCdnUrl`, `envIsolation`, `sshIsolation`, `ZEROPS_YAML` (full deployed yaml). Project-scope SYSTEM vars split: `Editable=false` (CDN/subdomain, platform-managed) vs `Editable=true` (`envIsolation`/`sshIsolation`). `[LIVE 05-14]`

---

## 8b. Adjacent mechanisms (in scope, lightly covered)
- **build vs run are separate environments** — `build.envVariables` ≠ `run.envVariables`; same names allowed; not auto-shared. Cross-access via `RUNTIME_` (run→build, supported) / `BUILD_` (build→run, **REFUTED** — does not resolve, `[LIVE 2026-06-02]`). `[DOC-A]`
- **`envReplace`** — deploy-time *file* placeholder substitution (yaml spec), distinct from container env injection. Its own source/precedence are untested → PENDING. `[DOC-A]`
- **Import-time `services[].envVariables` CREATES service env — every value plain** `[LIVE 2026-10-23]`: through the same project import API ZCP calls (`zcli project service-import`), a `swarm@1` and a `nodejs@22` (`startWithoutCode: true`) imported with `envVariables: {PLAINPROBE: hello}` both read `PLAINPROBE=hello` back through the REST env API right after import, non-sensitive; a `swarm@1` imported with `envVariables: {sshIsolation: "vpn service@zcp"}` and another with `vault: {sshIsolation: …}` both carried `sshIsolation`, the vault one (no flag) not sensitive either (§7). The import schema marks the field deprecated ("use vault instead", values "non-sensitive"), so ZCP never writes it; on an agent's import `internal/ops/import.go` warns that it is deprecated and lands plain, naming the secret-shaped keys — ZCP's name rule marks those sensitive only under `vault` (§7).

---

## 12. Glossary
- **userData** — per-service env store (`ServiceStackEnv`/`UserData`); `SYSTEM` intrinsics + `USER` records (user-set, each with a caller-set `sensitive` flag) + since 2026-08 a read-only `USER` mirror of the yaml-baked `run.envVariables` (authoritative yaml-baked surface = app-version userDataList; user-set = slim `USER` minus those keys — §1).
- **app-version userDataList** — `GetAppVersion(activeAppVersionId).GetAppVersionUserDataList`; the surface that returns **yaml-baked `run.envVariables`** (as templates; `ZEROPS_YAML` too until `[LIVE 2026-10-07]` showed it gone). GUI "from master" source; ZCP reads it via `platform.Client.GetAppVersionUserData` / `ops.AppVersionEnvVars`.
- **zembed** — in-container daemon owning `/etc/zerops-zembed/env.json`, the flat merged effective env; updated in place on env change.
- **three read surfaces** — slim `service-stack/{id}/env` (ZCP uses; since 2026-08 it ALSO carries the read-only `USER` mirror of yaml-baked vars) · embedded `userData[]` (missed yaml-baked pre-2026-08; UNVERIFIED since) · `app-version/{id}` userDataList (HAS yaml-baked — the authoritative yaml-baked surface).
- **bare key vs alias** — `KEY` (winner) vs `PROJECT_KEY` / `<host>_KEY` (scoped copies).

---

## 13. ZCP production-readiness rule (derived)

In generated setups, reference cross-service values as `${host_var}` in
`run.envVariables` (§3). Reference every Shared and own-service vault value the
app reads there as well (§3b).

