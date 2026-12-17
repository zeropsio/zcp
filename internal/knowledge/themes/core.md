# Zerops YAML Reference

YAML generation reference: import.yaml and zerops.yaml schemas, rules, pitfalls, and complete multi-service examples.

---

## import.yaml Schema

```
project:                               # OPTIONAL (omit in ZCP context)
  name: string                         # REQUIRED if project: exists
  corePackage: LIGHT | SERIOUS         # default LIGHT
  vault: map<string, value | {value: string, sensitive: bool}>  # the project's Shared vault; sensitive = write-only
  tags: string[]

services[]:                            # REQUIRED
  hostname: string                     # REQUIRED, max 40, a-z and 0-9 ONLY (no hyphens/underscores), IMMUTABLE
  type: <type>@<version>               # REQUIRED. Runtimes: <runtime>@<ver>. Managed: HA is encoded in the type — <svc>:single@<ver> | <svc>:ha@<ver> (variant IMMUTABLE)
  profile: string                      # PostgreSQL/Valkey ONLY — scaling tier (oltp-hobby/oltp-staging…; hobby/staging…). Omit → platform default (HA → dedicated CPU). See zerops://docs/agents/choose-database and choose-cache
  # mode: HA | NON_HA — DEPRECATED legacy of the variant (NON_HA ≡ :single, HA ≡ :ha); still imports but ignored by validation — do NOT author it
  priority: int                        # higher = starts first (DB=10, app=5)
  enableSubdomainAccess: bool          # zerops.app subdomain
  startWithoutCode: bool               # start without deploy (runtimes only)
  minContainers: 1-10                  # RUNTIME ONLY, default 1 (managed services have fixed containers)
  maxContainers: 1-10                  # RUNTIME ONLY (managed counts fixed by variant: :single=1, :ha=3)
  vault: map<string, value | {value: string, sensitive: bool}>  # the service's own vault
  # envVariables / envSecrets / dotEnvSecrets: DEPRECATED at both levels — never write them; write vault
  # Non-secret config the app reads belongs in zerops.yaml run.envVariables
  buildFromGit: url                    # one-time build from repo — use ONLY with verified URLs (utility recipes like mailpit). Do NOT guess URLs.
  objectStorageSize: 1-100             # GB, object-storage only (changeable in GUI later)
  objectStoragePolicy: private | public-read | public-objects-read | public-write | public-read-write
  objectStorageRawPolicy: string       # custom IAM Policy JSON (alternative to objectStoragePolicy)
  override: bool                       # re-imports existing service with same hostname (updates config, can activate READY_TO_DEPLOY services)
  nginxConfig: string                  # custom nginx config for PHP/static/nginx services
  zeropsSetup: string                  # inline zerops.yaml setup name
  zeropsYaml: object                   # inline zerops.yaml configuration in import
  verticalAutoscaling:                 # runtime + every managed service (db, cache, broker, search, vector store) + seaweedfs/local-storage; EXCEPT object-storage
    cpuMode: SHARED | DEDICATED        # default SHARED
    minCpu/maxCpu: int                 # CPU threads
    startCpuCoreCount: int             # CPU at container start
    minRam/maxRam: float               # GB
    minFreeRamGB: float                # absolute free threshold
    minFreeRamPercent: float            # percentage free threshold
    minFreeCpuCores: float             # absolute free CPU threshold
    minFreeCpuPercent: float            # percentage free CPU threshold
    minDisk/maxDisk: float              # GB, disk never shrinks
    swapEnabled: bool                  # enable swap memory (safety net, default varies by service type)
```

### Preprocessor Functions
Enable with `#zeropsPreprocessor=on` as first line. Syntax: `<@function(<args>)>`, chain modifiers with `|`: `<@generateRandomString(<32>)|sha256>`. Write a space after each comma between arguments (`<@f(<a>, <b>)>`): without it the preprocessor fails.

**Functions:**
- `<@generateRandomString(<len>)>` -- random alphanumeric string
- `<@generateRandomBytes(<len>)>` -- random bytes (binary)
- `<@generateRandomInt(<min>, <max>)>` -- random integer in range
- `<@pickRandom(<opt1>, <opt2>, ...)>` -- pick random from options
- `<@setVar(<name>, <content>)>` / `<@getVar(<name>)>` -- store and retrieve variables
- `<@generateRandomStringVar(<name>, <len>)>` -- generate + store string variable
- `<@generateJWT(<secret>, <payload>)>` -- JWT token generation
- `<@getDateTime(<format>, [<tz>])>` -- formatted datetime
- `<@generateED25519Key(<name>)>`, `<@generateRSA2048Key(<name>)>`, `<@generateRSA4096Key(<name>)>` -- key pairs (stores pubKey/privKey)

**Modifiers** (applied with `|`): `sha256`, `sha512`, `bcrypt`, `argon2id` (hashing) | `toHex`, `toString` (encoding) | `upper`, `lower`, `title` (case) | `noop` (testing)

**Rules:** Functions return strings. Two-phase processing: preprocessing then YAML parsing. Values generated once at import -- fixed after, not regenerated. Escape special characters where the preprocessor reads them — an import YAML with `#zeropsPreprocessor=on`, and a `zerops_env` value holding a `<@…>` expression: `\<`, `\>`, `\|` (double-escape `\\` for backslash). A `zerops_env` value without `<@` — and so a `project.vault` value in `zerops_import` — is stored exactly as written: no escaping there.

**Always-available** `${...}` functions: `${random(length)}`, `${randomInt(min,max)}`, `${sha256(value)}`, `${bcrypt(value,rounds)}`, `${argon2id(value)}`, `${jwt(algo,secret,payload)}`, `${generateRSAKeyPair(bits)}`, `${generateEd25519KeyPair()}`

**WARNING**: API `dryRun` validates YAML schema only -- it does NOT enforce service-type restrictions (e.g., `minContainers` on managed services passes dry-run but fails real import). The rules in this document ARE the validation layer.

---

## zerops.yaml Schema

```
zerops[]:
  setup: string                        # REQUIRED, matches service hostname
  build:
    base: string | string[]            # <os>/<tech>@<ver> — OS is part of the value (ubuntu/nodejs@22); multi-base: [ubuntu/php@8.4, ubuntu/nodejs@22]
    prepareCommands: string[]          # cached in base layer
    buildCommands: string[]            # runs every build
    deployFiles: string | string[]     # MANDATORY -- nothing auto-deploys
    cache: bool | string | string[]    # paths to cache
    addToRunPrepare: string | string[] # copy files from build to /home/zerops/ in prepare container
    envVariables: map<string, string|number|bool>
  deploy:
    temporaryShutdown: bool            # false = zero-downtime (default)
    readinessCheck:                    # gates traffic switch
      httpGet: { port: int, path: string }
      exec: { command: string }
  run:
    base: string                       # <os>/<tech>@<ver>, same OS prefix as build; omit to keep the service's current base
    start: string                      # run command. Implicit-webserver runtimes (php-nginx/php-apache/nginx/static) supply their own; dynamic-DEV runtimes set `zsc noop --silent` (no-op keepalive — container idles, agent drives the real server via zerops_dev_server)
    ports[]: { port: 10-65435, httpSupport: bool, protocol: tcp|udp }  # httpSupport: true = receives HTTP via L7 LB (REQUIRED for web); false = raw TCP/UDP only
    initCommands: string[]             # every container start (migrations, seeding)
    prepareCommands: string[]          # runtime image customization
    documentRoot: string               # webserver runtimes only (PHP/Nginx/Static)
    healthCheck: { httpGet | exec, restart: container|service }  # 2xx or exit 0; after configurable failureTimeout (no fixed schema default) restarts the container (default) or, with restart: service, only its start commands
    envVariables: map<string, string|number|bool>
    crontab[]: { timing: cron, command: string, allContainers: bool }
    routing: { cors, redirects[], headers[] }
    startCommands[]: { command, name, workingDir, initCommands[] }
```

---

## Provision Rules

### Import & Service Creation
- **ALWAYS** pick the deployment variant in the `type`: `<svc>:single@<ver>` (single node, default for dev) or `<svc>:ha@<ver>` (HA cluster, production). IMMUTABLE after creation. Legacy `mode: NON_HA`/`HA` is deprecated and ignored by validation (`NON_HA` ≡ `:single`, `HA` ≡ `:ha`) — don't author it. Discover surfaces HA-ness through the type variant, not a `mode:` field.
- **PostgreSQL + Valkey take a `profile`** (autoscaling tier). Recommend the conservative tier, escalate only on a clear signal: dev → PostgreSQL `oltp-hobby` (single only) / Valkey `hobby`; production → PostgreSQL `oltp-staging` / Valkey `staging`. Move up to `oltp-production`/`oltp-enterprise` (pg) or `production` (valkey) only when load clearly needs it. Set `profile` explicitly — omitting it on HA applies `oltp-production` (dedicated CPU). No other managed type takes a profile — scale those with `verticalAutoscaling`.
- **NEVER** put a deployment variant (`:ha`/`:single`) or a `mode` field on runtime services. REASON: the variant/mode is only for managed services. Runtime replica count via `minContainers: 2+` serves two independent axes: throughput (one container can't serve the load) and crash tolerance (a single-container pool drops traffic when its container crashes, even briefly), so prod tiers usually want ≥2 even when a single container carries the load. Rolling-deploy cutover is platform default (`temporaryShutdown: false`) and is zero-downtime at any `minContainers` value — don't conflate it with the replica-count axes.
- **NEVER** set `minContainers`/`maxContainers` for managed services. REASON: managed services have fixed container counts (`:single`=1, `:ha`=3); setting these causes import failure
- **NEVER** set `verticalAutoscaling` for object-storage. REASON: object-storage has a fixed `objectStorageSize` only; setting it causes import failure. (seaweedfs and local-storage, by contrast, DO accept a verticalAutoscaling block.)
- **ALWAYS** set `priority: 10` for databases/storage services. REASON: ensures they start before application services that depend on them
- **ALWAYS** set `enableSubdomainAccess: true` in import.yaml for HTTP-serving runtime services. `zerops_deploy` auto-enables the L7 subdomain route after the first deploy on eligible modes (dev/stage/simple/standard/local-stage); no separate `zerops_subdomain action="enable"` call is needed in the happy path. Manual enable is only a recovery primitive — when `zerops_verify` reports `http_root` failure with a `recovery` field, follow that hint
- **ALWAYS** prefer the **highest available version** from the live catalog for each service type, unless a specific version is required for compatibility. REASON: new projects should start on the latest stable release; older versions exist for migration/compatibility but should not be chosen by default. Example: if PostgreSQL 14/16/17/18 are available, use `postgresql:single@18` (or `postgresql:ha@18` for HA).
- **NEVER** use Docker `:latest` tag. REASON: cached and won't re-pull; always use specific version tags
- **ALWAYS** use `--network=host` for Docker services. REASON: without it, container cannot receive traffic from Zerops routing
- **ALWAYS** use `forcePathStyle: true` / `AWS_USE_PATH_STYLE_ENDPOINT: true` for Object Storage. REASON: Zerops Object Storage serves buckets by path, not by a bucket subdomain
- **ALWAYS** set a region env var to `us-east-1` for Object Storage clients. REASON: Zerops does NOT auto-generate a region variable, but every S3 SDK requires one. Use whichever env var name the framework's S3 client reads for region

### Import Generation (dev/stage patterns)
- **Standard mode:** create dev/stage pairs for runtimes. Naming: `{prefix}dev` and `{prefix}stage` (e.g., `appdev`/`appstage`, `apidev`/`apistage`). Dev mode: single `{prefix}dev`. Simple mode: single `{name}` with real start command
- **ALWAYS** set `startWithoutCode: true` ONLY on dev services (not stage). Simple mode: set on the single service. REASON: dev container starts RUNNING immediately but with only platform-injected vars — `run.envVariables` from zerops.yaml do not exist until first deploy. Stage stays in READY_TO_DEPLOY until code arrives
- **ALWAYS** set `maxContainers: 1` for dev services. REASON: dev uses SSHFS; multiple containers cause file conflicts
- **ONLY** set `zeropsSetup` in import.yaml when using `buildFromGit`. REASON: zeropsSetup requires buildFromGit (API rejects one without the other). For workspace deploys (no buildFromGit), use `zerops_deploy setup="..."` parameter instead
- **ALWAYS** set `minRam` high enough for initial RAM spikes (autoscaling has ~10-20s reaction time). Dev needs higher than stage/prod (compilation on container)
- **Activating READY_TO_DEPLOY services**: re-import with `override: true` + `startWithoutCode: true` to transition the service to ACTIVE without deploying code first
- **ALWAYS** use managed service hostname conventions: `db`, `cache`, `queue`, `search`, `storage`. REASON: standardizes cross-service references
- **Shared secrets** (encryption/session keys): put in `project.vault` when multiple services in the same project share a database — they must share the key or encrypted data becomes unreadable across services. Write them sensitive with the preprocessor: `APP_KEY_SECRET: {value: <@generateRandomString(<32>)>, sensitive: true}`. **Per-service secrets**: put in the service's own `vault`. Determine which pattern applies based on what the framework uses the secret for (encryption = shared, API token = per-service). Either way each service's zerops.yaml references it under a different name (`APP_KEY: ${APP_KEY_SECRET}`).
- **ALWAYS** use generic `setup:` names in zerops.yaml (`dev`, `prod`, `worker`). When deploying to a hostname that differs from the setup name, pass `setup="..."` to `zerops_deploy`. REASON: generic names work across all environments; `zeropsSetup` in recipe import.yaml + `--setup` in workspace deploy both handle the mapping
- **ALWAYS** add `run.healthCheck` and `deploy.readinessCheck` ONLY to stage/prod entries, NEVER to dev. REASON: dev's `run.start` is the `zsc noop --silent` keepalive and the container idles; healthCheck would restart the container during iteration
- **ALWAYS** point a stage/prod `deploy.readinessCheck` (`httpGet: { port: <port>, path: /<route> }`) at a path that answers without a signed-in user and without a backend that may be down. REASON: docs.zerops.io/zerops-yaml/specification, deploy.readinessCheck: "The readiness check runs after every start of a container. That includes a deploy and a restart.", "If it keeps failing for `failureTimeout`, the start fails." and "A readiness check that depends on the database therefore also fails a restart while the database is down."
- **DEBUG** DEPLOY_FAILED with empty runtime logs by temporarily removing `deploy.readinessCheck` and `run.healthCheck` from the setup, redeploying, then SSH-ing in and curling the health path directly (`ssh {host} "curl -s http://localhost{path}"`). REASON: the framework may be rendering a 500 error page with the full stack trace in the response body while writing nothing to stderr. With checks stripped, the container reaches ACTIVE and stays alive long enough to read the real error. Restore checks after fixing the bug.

### Environment Variables — the vault and the zerops.yaml

**A service's `run.envVariables` is the complete list of what its process reads.** Values live in the **vault**: the project's **Shared** vault (`project.vault` in import.yaml; `zerops_env project=true`) and each service's own (its `vault` in import.yaml; `zerops_env serviceHostname=…`), each value plain or sensitive. A vault value reaches the app only through a line that references it. Zerops still injects unreferenced vault values today (non-strict isolation); strict isolation stops that — never rely on it.

| What | Where | How the app reads it |
|------|-------|-----|
| Value shared across services (encryption key when services share a DB, shared config) | Shared vault | A line in each service that needs it: `APP_KEY: ${APP_KEY_SECRET}` |
| Value of one service (its API token) | That service's own vault | A line in that service: `STRIPE_SECRET_KEY: ${STRIPE_SECRET}` |
| Another service's value (DB creds, cache host) | Generated by that service | `${hostname_varname}`: `DATABASE_URL: ${db_connectionString}/${db_dbName}` (a SQL connectionString names no database) |
| Literal config (mode flags, internal URLs) | `run.envVariables` itself | `NODE_ENV: production`, `API_BASE_URL: http://api:3000` |

**How references resolve:**
- `${KEY}` reads the service's own vault value, else the Shared one. Renames and chains of lines resolve (`R2: ${R}-x`).
- `${hostname_varname}` reads another service's value.
- **Same name on both sides does not resolve yet**: `KEY: ${KEY}` reaches the app as the literal `${KEY}`, and so does every other line referencing `KEY`. Name the line what the app reads and the vault value something else (store `APP_KEY_SECRET`, write `APP_KEY: ${APP_KEY_SECRET}`) until Zerops resolves same-name references.
- A reference nothing provides stays the literal text `${NAME}`.
- `build.envVariables` is the build container's list: only Shared values and `${hostname_varname}` resolve there — the service's own vault value does not.

**When they take effect:**
- `run.envVariables` become OS env vars **only after deploy** — NOT present on `startWithoutCode` containers before the first deploy. A new line goes live with the deploy.
- A changed vault value reaches a running process at its restart (`zerops_env` restarts the services whose lines read the key).

**Critical rules:**
- Secrets go in the vault as **sensitive** (write-only; reads return them masked). Never paste a secret into a zerops.yaml or a chat.
- import.yaml values go in `vault:` — `project.vault` and each service's own — as `KEY: value`, or `KEY: {value: …, sensitive: true}` for a secret. `envVariables`, `envSecrets` and `dotEnvSecrets` are deprecated: never write them (a service-level `envVariables` still creates the service's values, but every one plain — a secret there is stored readable).
- Managed services auto-generate connection vars (service-specific) — SQL (postgres/mariadb): hostname, port, user, password, dbName, connectionString; cache (Valkey): hostname, port, password, connectionString (auth REQUIRED — `password` is mandatory, no separate `user`). Do NOT set these in import.yaml.
- `zeropsSubdomain`: platform-injected full HTTPS URL (e.g. `https://app-a001-3000.prg1.zerops.app`), created when `enableSubdomainAccess: true`.
- **Self-URL variable**: most frameworks have an env var that controls absolute URL generation (redirects, signed URLs, mail links, CSRF origin validation). Set it to `${zeropsSubdomain}` in `run.envVariables` so the framework generates correct public URLs. Without it, the framework defaults to `localhost` and any feature producing absolute URLs breaks silently.

### Hostname & Port Conventions
- **ALWAYS** use port range 10-65435 when declaring `run.ports` in zerops.yaml. REASON: ports outside this range are reserved by the platform.
- Service hostnames are IMMUTABLE — they become internal DNS names. Pick conventional names up front (`app`, `db`, `cache`, `queue`, `search`, `storage`). Lowercase alphanumeric only, no hyphens or underscores, max 40 chars.

### Scaling & Platform
- **NEVER** attempt to change a managed service's deployment variant (`:single`/`:ha`) after creation. REASON: the variant is immutable; must delete and recreate the service
- **NEVER** attempt to change hostname after creation. REASON: hostname is immutable; it becomes the internal DNS name
- **NEVER** expect disk to shrink. REASON: auto-scaling only increases disk; to reduce, recreate the service

---

## Generate Rules

### Build & Deploy

**Where to run what** (lifecycle-phase decision matrix):

| Command runs during | Lives in | Working dir | Access | Use for |
|---|---|---|---|---|
| Build image customization (once) | `build.prepareCommands` | `/build/source/` (build container) | Build container only — no services, no runtime env vars | Install OS packages, language extensions, or tools the build needs BEFORE buildCommands run. Cached in build base layer — only re-runs when prepareCommands change. |
| Build pipeline (every build) | `build.buildCommands` | `/build/source/` (build container) | No deploy files at runtime paths, no services, no env vars from zerops.yaml run section | Dependency install, compilation, bundling, asset build, linting. Output goes to `deployFiles`. |
| Runtime image customization (once) | `run.prepareCommands` | `/home/zerops/` (prepare phase, runtime container) | Deploy files NOT yet at `/var/www/` | Install OS packages, configure runtime. Use `addToRunPrepare` to ship build artifacts here. |
| Every container start | `run.initCommands` | `/var/www/` (runtime container) | Full deploy files, env vars, cross-service connectivity | DB migrations (gate with `zsc execOnce`), framework cache warmup (`config:cache`, `cache:warmup`, etc.), anything that needs absolute paths under `/var/www/` or DB access |

**Rule of thumb**: if a command reads from `/var/www/`, writes a cache that will be used at runtime, or needs DB/service connectivity — it belongs in `run.initCommands`, NOT `buildCommands`.

- **ALWAYS** include `node_modules` in `deployFiles` for Node.js apps (unless bundled). REASON: runtime container doesn't run `npm install`
- **ALWAYS** deploy fat/uber JARs for Java. REASON: build and run are separate containers; thin JARs lose their dependencies
- **ALWAYS** use Maven/Gradle wrapper (`./mvnw`, `./gradlew`) or install build tools via `prepareCommands`. REASON: build container has JDK only -- Maven, Gradle are NOT pre-installed
- **NEVER** reference `/var/www/` in `run.prepareCommands`. REASON: deploy files arrive AFTER prepareCommands execute; `/var/www` is empty during prepare
- **ALWAYS** use `addToRunPrepare` + `/home/zerops/` path for files needed in `run.prepareCommands`. REASON: this is the only way to get files from build into the prepare phase
- **NEVER** use `initCommands` for package installation. REASON: initCommands run on every container restart; use `prepareCommands` for one-time setup
- **NEVER** compile/cache configuration that embeds absolute paths during `buildCommands`. REASON: build container runs at `/build/source/`, runtime runs at `/var/www/`. Config caches that freeze paths like `storage_path()`, `base_path()`, `Rails.root`, `__dir__` at build time point to `/build/source/...` at runtime — first access crashes with "directory not found / permission denied". Move these to `run.initCommands` (framework examples: Laravel `artisan config:cache|route:cache|view:cache`, Rails `assets:precompile` if paths leak, Symfony `cache:warmup`)
- **PREFER** `run.initCommands` over `buildCommands` for any step that: reads from `/var/www/`, writes runtime-resolvable caches, or needs database access. REASON: buildCommands run in an isolated build container without access to runtime filesystem, deploy files, or services. initCommands run per-container-start with the full runtime environment (deploy files at `/var/www/`, env vars, cross-service connectivity). Use `zsc execOnce ${appVersionId} -- <cmd>` to gate DB migrations so one container runs them while others wait
- **ALWAYS** use `--no-cache-dir` for pip in containers. REASON: prevents wasted disk space on ephemeral containers
- **NEVER** bypass package-manager platform checks to work around missing build dependencies. REASON: suppressing validation hides real problems that crash at runtime. Instead, install missing system packages or extensions in `build.prepareCommands` so the package manager validates everything properly. Build and runtime are separate containers — if a dependency is needed in both, install in both `build.prepareCommands` and `run.prepareCommands`

### Base Image & OS
- **NEVER** use `apt-get` on Alpine. REASON: Alpine uses `apk`; apt-get doesn't exist
- **NEVER** use `apk` on Ubuntu. REASON: Ubuntu uses `apt-get`; apk doesn't exist
- **ALWAYS** use `sudo apk add --no-cache` on Alpine. REASON: prevents stale package index caching; sudo required as containers run as `zerops` user
- **ALWAYS** use `sudo apt-get update && sudo apt-get install -y` on Ubuntu. REASON: package index not pre-populated; sudo required as containers run as `zerops` user
- **NEVER** pick `alpine/go@<ver>` for CGO-linked Go binaries. REASON: glibc/musl mismatch -> 502. Use `ubuntu/go@<ver>` on both `build.base` and `run.base` (or `CGO_ENABLED=0`)
- **ALWAYS** use `ubuntu/deno@<ver>` for Deno. REASON: Deno ships no Alpine image. (Gleam runs on both.)

### Build & Runtime
- **ALWAYS** build compiled languages (Rust, Go, Java, .NET) with release/optimized flags for production. REASON: debug builds are dramatically slower and larger
- **ALWAYS** use `CGO_ENABLED=0 go build` when unsure about CGO dependencies. REASON: produces static binary compatible with any container base (avoids glibc/musl mismatch)
- **ALWAYS** bind `0.0.0.0`, not `localhost` or `127.0.0.1`. Many frameworks default to localhost — override in config or env var. REASON: L7 LB routes to container VXLAN IP; localhost binding = 502
- **ALWAYS** configure the framework's proxy trust setting (if it has one). REASON: Zerops L7 balancer terminates SSL and forwards via reverse proxy — frameworks that validate origin/CSRF headers will reject requests unless they trust the proxy. Check the framework's documentation for the specific setting
- **NEVER** listen on port 443 or 80 (exception: PHP uses 80). REASON: Zerops reserves 80/443 for SSL termination. Use 3000, 8080, etc.
- **ALWAYS** set Cloudflare SSL to "Full (strict)" when using Cloudflare proxy. REASON: "Flexible" causes infinite redirect loops

### Deploy Semantics
- Without tilde: `dist` -> `/var/www/dist/` (directory preserved)
- **Tilde syntax**: `dist/~` -> contents extracted to `/var/www/` (directory stripped)
- All files land under `/var/www`
- **INVARIANT**: `run.start` path MUST match where `deployFiles` places files:
  - `deployFiles: [dist]` + `start: bun dist/index.js` -- CORRECT (file at `/var/www/dist/index.js`)
  - `deployFiles: dist/~` + `start: bun index.js` -- CORRECT (file at `/var/www/index.js`)
  - `deployFiles: dist/~` + `start: bun dist/index.js` -- BROKEN (no `/var/www/dist/` exists)
- **Git required**: `zerops_deploy` uses `zcli push` which requires a git repository
- **Self-deploy with `[.]`**: When switching from a recipe's production `deployFiles` to `[.]`, build output stays in its original directory under `/var/www/` instead of being extracted/flattened. The `start` command must reference the full path:
  - Recipe uses `dist/~` + `start: bun index.js` → with `[.]`: `start: bun dist/index.js` (files at `/var/www/dist/`)
  - Recipe uses `./app` + `start: ./app` → with `[.]`: same `start: ./app` (binary at `/var/www/app`)
  - Recipe uses `target/release/~binary` + `start: ./binary` → with `[.]`: `start: ./target/release/binary`
  - Principle: tilde extraction no longer happens, directory structure is preserved as-is. Match `start` to where build output actually lands.
- **`.deployignore`**: Most projects do NOT need this file. The Zerops builder already excludes `.git/`. Editor metadata (`.idea/`, `.vscode/`), log files (`*.log`), and OS junk belong in `.gitignore`, not `.deployignore`. Use `.deployignore` only for the narrow case where a path is committed to git (so `.gitignore` doesn't catch it) AND must NOT ship to the runtime — e.g. fixture data, test artifacts, build-tool config the runtime doesn't read. **Never list `dist/`, `node_modules/`, or anything `deployFiles` selects** — that filters the deploy artifact and bricks the runtime. Place at repo root (gitignore syntax); not recursive into subdirectories by default. Also works with `zcli service deploy`. It does not make the deploy's upload smaller (see What a deploy uploads below).
- **Deploy mode determines `deployFiles`**:

  | Deploy mode | Who deploys? | deployFiles | start |
  |-------------|-------------|-------------|-------|
  | Dev (in dev+stage) | Self-deploy | `[.]` | `run.start: zsc noop --silent` (no-op keepalive — container idles, dev process owned by `zerops_dev_server`) |
  | Stage (in dev+stage) | Cross-deploy from dev | Recipe pattern | Compiled/prod start |
  | Simple (single service) | Self-deploy | `[.]` | Real start command |
  | Production (buildFromGit) | Platform from git | Recipe pattern | Compiled/prod start |

  Self-deploy with specific paths (e.g., `[app]`, `dist/~`) destroys source files + zerops.yaml after deploy, making iteration impossible. Only cross-deploy targets and git-based builds can use specific paths safely.
- **What a deploy uploads**: the source's git snapshot — its tracked files plus untracked files `.gitignore` does not exclude, and on a self-deploy the whole `.git` directory too. `.deployignore` and `deployFiles` do not make it smaller. Its size, how long it may take and how to keep files out of it: `zerops_knowledge uri="zerops://themes/deploy-upload"`.

---

## Runtime Rules

### Cache Architecture (Two-Layer)
- **Base layer**: OS + prepareCommands (invalidated only when prepareCommands change)
- **Build layer**: buildCommands output (invalidated every build)
- `cache: false` only affects `/build/source` -- modules elsewhere remain cached
- **A cached path lies outside every folder `buildCommands` create or copy into**: the cache is restored into `/build/source` before `buildCommands` run, so a cached `.prod/node_modules` brings `.prod` back and the next build's copy into it fails with `Permission denied`. Cache `node_modules` at the source root and build the output folder fresh.

### Public Access
- **Shared IPv4**: free, HTTP/HTTPS only, requires BOTH A and AAAA DNS records
- **Dedicated IPv4**: $3/30 days, all protocols
- **IPv6**: free, dedicated per project
- **zerops.app subdomain**: 50MB limit, not production

### zsc Commands
- `zsc execOnce <key> -- <cmd>`: run once across all containers (HA-safe migrations)
- `sudo zsc install <runtime>@<version>`: install additional runtime in `run.prepareCommands` — sudo required on Ubuntu and Alpine alike (containers run as `zerops` user; without it the deploy ends `PREPARING_RUNTIME_FAILED`) (the build-side `build.prepareCommands` uses `zsc add`; `add` does not exist in the runtime container)

