---
id: develop/first-deploy-recipe-implicit-standard
atomIds: [develop-first-deploy-intro, develop-env-var-model, develop-change-drives-deploy, develop-deploy-modes, develop-env-cheatsheet-sql, develop-env-var-channels, develop-first-deploy-env-vars, develop-first-deploy-scaffold-yaml, develop-http-diagnostic, develop-implicit-webserver, develop-platform-rules-common, develop-reserved-env-names, develop-self-deploy-reproducibility, develop-deploy-files-self-deploy, develop-first-deploy-write-app, develop-knowledge-pointers, develop-auto-close-semantics, develop-first-deploy-execute, develop-verify-matrix, develop-first-deploy-asset-pipeline-container, develop-first-deploy-promote-stage, develop-first-deploy-verify, develop-strategy-awareness]
description: "develop-active, mode=standard pair, php-nginx implicit-webserver runtime + db, never-deployed; bootstrap arrived via recipe route."
---
=== develop-first-deploy-intro ===
### You're in the develop first-deploy branch

The envelope reports at least one in-scope service with
`deployed: false` (bootstrapped but never received code). Finish that
here: establish `zerops.yaml` and the app, deploy, verify.

That includes an adopted service imported without code: ACTIVE, maybe
with the repository's source already in its working directory, but
with nothing built, installed or started.

Flow for each never-deployed runtime:

1. **Establish `zerops.yaml`** — scaffold if absent, refine in place if
   already present.
2. **Establish the application code** — adapt existing source if the
   mount carries it, scaffold real code otherwise.
3. **Run `zerops_deploy targetService=<hostname>`** with NO `strategy`
   argument. Every first deploy uses the default push path;
   `strategy=git-push` requires `GIT_TOKEN` + committed code
   (container) or a configured git remote (local), neither ready yet.
4. **Verify** the service responds on its expected surface (web /
   worker / managed). Close and completion semantics fire once the
   close-mode is set and the deploy + verify pass.

Auto-close stays blocked while `closeDeployMode` is `unset` — the
DECISION section of this response carries the call to set it (it can
precede the first deploy).

Don't skip to edits before the first deploy lands — HTTP probes
return errors before any code is delivered.

---

=== develop-env-var-model ===
### What needs a line in `zerops.yaml`

Values live in the **vault** — the project's **Shared** one
(`zerops_env project=true`) and each service's own (`serviceHostname=…`).
A service has its **own** values by their names, so they need no line.
Everything else the app reads is a line in `run.envVariables`:

```yaml
run:
  envVariables:
    APP_KEY: ${APP_KEY_SECRET}           # Shared value
    DATABASE_URL: postgresql://${db_user}:${db_password}@${db_hostname}:${db_port}/${db_dbName}
    REDIS_URL: ${cache_connectionString} # another service's value
    API_BASE_URL: http://api:3000        # literal
    NODE_ENV: production                 # literal mode flag
```

- A **Shared** value reaches every service by its name today, but never
  rely on it: list it in each service that needs it.
- `${host_KEY}` reads another service's value (managed-service
  credentials, a sibling's entries) — fetch the keys, never guess them.
- Another runtime's HTTP endpoint has no env ref: use the internal-DNS
  literal `http://<hostname>:<port>`, http never https.
- `build.envVariables` is the build's list; there only Shared values and
  `${host_KEY}` resolve. The build has a Shared value `KEY` as `KEY`, with no line,
  and the service's own value as `RUNTIME_KEY`.

A reference nothing provides reaches the app as the literal `${NAME}`
and fails the deploy preflight — store the value first.

### Never the same name on both sides

`APP_KEY: ${APP_KEY}` reaches the app as the literal `${APP_KEY}`, and so
does every other line referencing `APP_KEY`. For the service's own value,
remove the line. For a Shared one, store `APP_KEY_SECRET` and write
`APP_KEY: ${APP_KEY_SECRET}`.

### Secrets go in the vault as sensitive

Store a secret with `zerops_env action="set" … sensitive=true`; a
secret-shaped key defaults to it (not a `PUBLIC`/`PUBLISHABLE` one),
and reads mask it. Point the person to it in the vault ("Vault → Admin
sign-in → Password, press Show"), never the value. Test with the
stored name (`$API_KEY` on the service), never a literal in a command.

A value only the person has (an API key, a password, a webhook secret)
is never asked for in the chat: call `zerops_env action="request"
key="STRIPE_SECRET_KEY" project=true why="…"` — one sentence on what
it is for and where to find it. Request it when the feature using it is
built, and only if that feature is on the chosen path. The person types it into Mate, which
writes it to the vault; a message says saved. Until then continue without it, or end the
turn. A key already in that vault is answered `alreadySet` — reference
it by name. Without `request`, the person adds it.

A set restarts the services whose deployed lines read the key
(`readers`), never one that has the value only by its name:
`nextActions` names it for you to restart.

---

=== develop-change-drives-deploy ===
### Every code change must reach a durable state

Iteration cadence is mode-specific:

- Dev-mode dynamic runtime: edit code in place; reload via
  `zerops_dev_server` (no full redeploy for code-only changes).
- Simple / standard / local / first-deploy: every change →
  `zerops_deploy`.

Once close-mode is `auto` and every resolved deploy
target is deployed + verified, the work session auto-closes.

---

=== develop-deploy-modes ===
**Deploy modes — self-deploy vs cross-deploy** — pull on demand: `zerops_knowledge uri="zerops://atoms/develop-deploy-modes"`

---

=== develop-env-cheatsheet-sql ===
### SQL database env keys

- **Postgres / MariaDB / MySQL** — `connectionString` is
  `protocol://${user}:${password}@$appdev:${port}` and **omits the
  db name**; append `/${db_dbName}` for Prisma / Drizzle / sqlx /
  SQLAlchemy / Sequelize (worked example in the env-var-model atom).
- **Prisma `migrate dev` P3014** — shadow DB needs DDL the regular user
  lacks: use `npx prisma db push` for fresh schemas, or pass the
  `${db_superUser}:${db_superUserPassword}` URL for that one call.
- **Elevated DDL** — `superUser`/`superUserPassword`, only when DDL
  needs them.

---

=== develop-env-var-channels ===
**Env var channels** — pull on demand: `zerops_knowledge uri="zerops://atoms/develop-env-var-channels"`

---

=== develop-first-deploy-env-vars ===
### Env var catalog from bootstrap

Managed services expose env var keys your runtime references. Fetch
the live key list per managed service with `zerops_discover
service="<hostname>" includeEnvs=true` and use those keys verbatim —
**do not guess alternatives**. The catalog is the authoritative source;
the host key is `hostname` (never `host`), other keys vary per service
type. Values are redacted by default — names suffice; pass
`includeEnvValues=true` only to troubleshoot. A key reaches the app
only via a `run.envVariables` line (`DB_HOST: ${db_hostname}`).

Per-service env KEYS come from the live discover catalog above, never a
cheatsheet menu — use them verbatim. The SQL cheatsheet (SQL dep types
only) adds non-derivable gotchas, not keys. For exotic types,
`zerops_knowledge query="<service>"` returns the canonical page.

**Reserved keys — never set these in `envVariables`:** `hostname`, `PATH`,
`serviceId`, `projectId`, `appVersionId`, `appVersionName`, `zeropsSubdomain`
are rejected at push (zcli names the offender). `HOSTNAME` / `Path` / `path`
in `run.envVariables` crash runtime init — silent `BUILD_FAILED` in 4-5 s with
empty logs (they're fine in `build.envVariables`). Rename (`APP_HOSTNAME`).

---

=== develop-first-deploy-scaffold-yaml ===
### Establish `zerops.yaml`

Scaffold `zerops.yaml` if absent or refine it in place if already
present. The file lives at the repo root and holds `setup: dev` for a
dev service plus one setup per deployable part (`prod` when the repo has
one part); a stage deploys the setup its plan names.

**Shape (one `zerops:` entry per setup):**

```yaml
zerops:
  - setup: <dev or the part's name>
    build:
      base: <os>/<runtime>@<ver>   # same OS prefix as the service type from discover, e.g. ubuntu/nodejs@22; php builds with <os>/php@8.4
      buildCommands: [...]       # optional for pre-built artefacts
      deployFiles: [...]         # [.] for self-deploy; build-output subset for cross-deploy
    run:
      base: <os>/<run key>@<ver>   # same OS prefix as build; may differ in tech (php-nginx@8.4 vs php@8.4)
      ports:
        - port: <app-listens-on>
          httpSupport: true
      envVariables:
        <KEY>: <value or ${service_KEY} cross-ref>
      start: <run command, not a build command>
```

**Env var references** use `${hostname_KEY}` syntax — Zerops rewrites
the placeholder at deploy time from the named service's catalog. Wrong
spelling stays literal and the app fails at connect.

**Mode-aware tips:** `deployFiles` selects which build-container files land in the runtime:
- **Self-deploy** (single service, `sourceService == targetService`): MUST be
  `[.]` — narrower patterns overwrite and destroy the target's own source.
- **Cross-deploy** (dev → stage, `sourceService != targetService`): cherry-pick
  the build output — a dir path like `[./out]` keeps the dir, `[./out/~]` (tilde)
  extracts its contents to the deploy root.

---

=== develop-http-diagnostic ===
### HTTP diagnostics

For 500 / 502 / empty body, stop at the first useful signal; do **not**
default to
`ssh appdev curl localhost` for diagnosis.

1. **`zerops_verify serviceHostname="appdev"`** — start with the
   canonical health probe and structured diagnosis (it picks the right
   check route per service shape).
2. **Subdomain URL** — static / implicit-webserver:
   `https://appdev-${zeropsSubdomainHost}.prg1.zerops.app/`; dynamic
   adds `-{port}`. `${zeropsSubdomainHost}` is a project label, not always
   numeric (`a011`), never a UUID. Read it with
   `env | grep zeropsSubdomainHost`, or use `zerops_discover` for the
   resolved URL.
   A subdomain URL answering 502 (not a connection error — the L7
   balancer is up, the runtime behind it isn't reachable) after it used
   to work often means the subdomain was switched off (`zerops_discover`'s
   `publicAccess.subdomain` reads `"off"`) rather than the app crashing.
3. **`zerops_logs severity="error" since="5m"`** — recent platform errors
   (nginx, crash traces, deploy failures) without opening a shell.
4. **Framework log file** — read via Read tool at the framework's
   project-relative log path (`storage/logs/laravel.log`,
   `var/log/...`). Path resolves against the runtime root configured
   for the active environment.
5. **Last resort: SSH + curl localhost** — only when earlier checks miss
   container-local state (worker-only service, non-default bind). Even
   then, `zerops_verify` usually already encodes the check.

---

=== develop-implicit-webserver ===
### Implicit-Webserver Runtime (`php-apache`, `php-nginx`)

Apache or nginx is bundled into the runtime image — **no manual `start:` and no `zerops_dev_server` cycling**. After deploy, the web server is already running and serves disk contents; before first deploy the runtime container exists but no web server has been provisioned yet (deploy is the moment that lands files + activates the server). **Do not SSH in to start a server** — there is no `{start-command}` to run.

**`zerops.yaml` differences vs. dynamic runtimes:**

- Omit `run.start` — leave the field out entirely.
- Omit `run.ports` — port 80 is fixed; Zerops handles it.
- Set `run.documentRoot` to the web-serving subtree. Laravel / Symfony /
  composer apps use `public`; root-serving apps omit it or set `.`.

**Deploy flow (both strategies):**

1. Write or edit application files.
2. Run the strategy-specific deploy (see the active strategy atom).
3. Verify as a web-facing service via `zerops_verify`.

**When 404/403 follows successful deploy:**

- Wrong `documentRoot` — the web server points at a directory that lacks
  the expected entrypoint.
- `.htaccess` / rewrite rules not shipped — `deployFiles` must include
  the files the web server needs, not just the PHP sources.

`zerops_logs` surfaces Apache / nginx errors for routing / permission
triage; there is no app process to crash.

---

=== develop-platform-rules-common ===
**Platform rules** — pull on demand: `zerops_knowledge uri="zerops://atoms/develop-platform-rules-common"`

---

=== develop-reserved-env-names ===
**Reserved env-var keys** — pull on demand: `zerops_knowledge uri="zerops://atoms/develop-reserved-env-names"`

---

=== develop-self-deploy-reproducibility ===
### The dev container is disposable; the repository isn't

A self-deploy replaces the dev container with a fresh one. Nothing on the
old dev container's disk survives that swap except what git carries with
it — the vault (values, never a file) and
managed-service data (Postgres, object storage, …) are the other two
persistence mechanisms, and neither lives on the dev container's
filesystem either. A file that exists only on today's dev container — an
untracked script, a local SQLite DB, a `.env` — is gone the moment the new
container replaces it.

`zerops_deploy`'s response on a self-deploy carries this as data, not a
guess: `notCarried` names the git-ignored paths (count, bytes, a sample)
that will not exist in the new container, and `envFiles` lists any
`.env`/`.env.*` files found regardless of ignore state — values to
move into the service's own vault with `zerops_env` (secrets
`sensitive=true`), not carry forward as a workaround.
`repoState` reports whether the source is clean, dirty, mid-merge, mid-
rebase, or on a detached HEAD at deploy time.

### After bootstrap or adopt, commit before changing anything

Once a runtime's working tree is ready to iterate on — right after
bootstrap writes the scaffold, or right after adopt inherits an existing
one — write a `.gitignore` for the stack (build output, dependency
directories, local env files) and make a baseline commit before making any
other change. Every self-deploy after that point is then reproducible from
that commit forward; skipping this step means the first self-deploy is the
first moment anyone discovers what wasn't tracked.

---

=== develop-deploy-files-self-deploy ===
### Self-deploy destruction risk

In a self-deploy, `sourceService == targetService` — the runtime is both
the build source AND the destination. `deployFiles` selects which build
artifacts overwrite the runtime's deploy root. When that selection is
narrower than `[.]`, the result destroys the target.

When a self-deploying service uses a narrower deployFiles pattern (e.g. `[./out]`):

1. The build container assembles the artifact from the upload + any `buildCommands` output.
2. `deployFiles` selects — with a cherry-pick pattern, only the selected subset enters the artifact.
3. The runtime container's `/var/www/` is **overwritten** with that subset — source files disappear.
4. On subsequent self-deploys, `zerops_deploy` finds no source to upload — the target is unrecoverable without a manual re-push from elsewhere.

Client-side pre-flight rejects this with `INVALID_ZEROPS_YML` before any build triggers, so this failure mode cannot reach Zerops. (When `gitPush=configured`, direct deploys answer with the recommended push call instead of deploying, so this risk class applies only to the direct-deploy paths that remain.)

---

=== develop-first-deploy-write-app ===
### Write the application code

Inspect `/var/www/<hostname>/` first. If the mount carries source — adapt
to the user's intent; preserve the existing scaffold rather than rewriting.
If empty — scaffold from scratch using the runtime + env-var catalog.
If `ls` errors (stale SSHFS), run `zerops_mount action="mount"` to recover
before deciding.

**Checklist for code you write** (a repo you did not write follows
*A repository that already exists*):

| Check | Requirement |
|---|---|
| Env vars | Read OS env at startup. Never hardcode connection strings, hosts, ports, or credentials; use bootstrap's discovered catalog. |
| Bind | Listen on `0.0.0.0`, not loopback, which passes local tests but fails `zerops_verify`. |
| Proxy | Trust `X-Forwarded-*` from `10.0.0.0/8` (the Zerops L7 balancer, which terminates TLS) in the framework's trusted-proxy setting; a framework recipe keeps its own. |
| Start | `run.start` launches the production entry point as a long-running process. |
| Routes | Match on the request's path, never the whole URL: `/?utm_source=x` must serve what `/` serves (in Node, compare `new URL(req.url, "http://x").pathname`, not `req.url`). |
| Health | Add `/health` returning HTTP 200 for `zerops_verify`. |
| Framework defaults | For Streamlit, Gradio, Vite, Jupyter, etc., pin container-correct dev/proxy/headless settings in the framework config. Push-dev creates `/var/www/.git`, so auto-detecting dev mode from parent `.git/` misfires. Don't suppress dev mode — fix the operational mismatch and keep hot-reload. |

**Don't run `git init` on the ZCP-side mount**: over SSHFS it creates
root-owned `.git/objects/`, which the runtime's `git add` cannot write.
Before recovery, back up the full repository, including Git metadata, outside
the deploy tree. In `/var/www` on `<hostname>`, check for unpushed commits
(`git log --all --not --remotes`) and stashes (`git stash list`).
If you cannot verify the backup or inspect the history, stop.
Restore the runtime user's write access to the affected objects and retry
without deleting `/var/www/.git`.

---

=== develop-knowledge-pointers ===
### Knowledge on demand — pull extra context

- **`zerops.yaml` schema** — `zerops_knowledge query="zerops.yaml schema"`
- **Runtime docs** (build tools, start commands) — `zerops_knowledge
  query="<base stack>"`.
- **Env var keys** — `zerops_discover includeEnvs=true` (`includeEnvValues=true`
  only to troubleshoot).
- **Other platform topics** (scaling, status codes, managed services) —
  `zerops_knowledge query="<topic>"`.
- **Code the app's users send** (snippets, an agent's tool calls, plugins) runs
  in a Zerops Box sandbox, never the app's container:
  `zerops_knowledge uri="zerops://themes/pools-and-box"`, section "Running code
  the app's users send".

---

=== develop-auto-close-semantics ===
### Work session auto-close

Auto-close fires only when EVERY in-scope service carries `closeDeployMode=auto` AND has a successful deploy + a passing verify that ran AFTER that deploy (`closeReason: auto-complete`). On a pair that delivers by git push, the deploy evidence is the delivered push build on the build target — the same gate, fed by the watched build instead of a direct deploy. Re-deploying re-opens verify: a deploy replaces the running app version, so a verify that passed before it no longer describes what is live — re-verify after the latest deploy. `unset` / `manual` services BLOCK it: the session stays open until you set a close-mode or call `action="close"` explicitly.

Scope follows session topology — standard pairs include both halves. For dev-only work pass `outOfScope=["<stage>"]` on develop start; the stage half drops to a non-blocking reminder and the session closes on the dev half alone.

---

=== develop-first-deploy-execute ===
### Run the first deploy

The Zerops container is empty until the deploy call lands, so probing
its subdomain or (in container env) SSHing into it first will fail or
hit a platform placeholder — deploy first, then inspect. `zerops_deploy`
batches build + runtime container provision + start. The call returns
when the deploy ends, or while it still runs once the call's wait is
over. Its `end` says which: `end.line` is how the deploy ended,
`end.next` what comes next. "Still building" and "not known" are not
failures: do what `end.next` names before any other deploy.

For a deploy that failed, `failureClassification` carries the matched
`category`, `likelyCause` and `suggestedAction` distilled from the
logs. Read `buildLogs` / `runtimeLogs` when it is missing or does not
match what you observe. A second attempt on the same broken
`zerops.yaml` burns another deploy slot without new information.

The subdomain switches on once, automatically, the first moment the
platform can accept it — right after this deploy succeeds, for a
runtime whose listener is up by then. Read the response's `publicAccess`
field (`{intent, subdomain, url, domains}`): `subdomain: "on"` with a
`url` means it's live — no manual `zerops_subdomain` call needed. Once
switched off (by you or the user), it stays off — the one-time enable
never repeats. Run verify next.

If the bootstrap plan set `publicAccess: "none"` for this runtime,
it's internal-only by design: `publicAccess.subdomain` stays `"off"`
and no URL ever appears — `zerops_verify` proves reachability from
inside the project instead. To make an already-public runtime
internal-only after the fact, call `zerops_subdomain action="disable"`.

Run for each runtime that hasn't been deployed:

```
zerops_deploy targetService="appdev"
```

---

=== develop-verify-matrix ===
### Per-service verify matrix

Verify every service after deploy — deploy success ≠ working app. Shape from
`zerops_discover`: subdomain URL = web-facing; managed / no HTTP port = non-web.
Run `zerops_verify` first; a check with a `recovery` field → run it, re-verify,
before any browser probe.

| Shape | Check |
|---|---|
| non-web (managed / worker / no HTTP port) | `zerops_verify` → `status=healthy` is the whole check |
| web (dynamic / static / implicit-webserver) | `zerops_verify` → `http_internal` (project-network reachability) always runs; `http_public` (a custom domain instead runs as `public_domain`) reflects public-access intent: a public subdomain/domain → judge `httpStatus` + `bodyText` + `consoleErrors` — healthy + a real body (not a blank shell / error page, no fatal console error) proves it; internal-only by intent → `skip` (expected, not a failure — verify `http_internal` instead); mid-switch-on → `pending`, re-verify shortly |

When `bodyText`/`consoleErrors` are missing, truncated, or the page needs
interaction / SPA routes / non-root / auth, drive the browser **inline** with
`zerops_browser`; pass `screenshot: true` (`fullPage: true`: whole page) for
evidence. Only `wait` polls: wait for an element/text, never a fixed time. Use
`isolation: "fresh-context"` only for the first check after a deploy that
changed sign-in, storage, a service worker or caches. Never spawn a sub-agent
or call raw `agent-browser`.
To make an already-public service internal-only, call `zerops_subdomain action="disable"` — after that, `http_public` reports `skip` on every later verify, same as a `publicAccess: "none"` plan intent.

- **VERDICT: PASS** — healthy + real rendered content; proceed.
- **VERDICT: FAIL** — healthy infra but blank/broken/error page, or a failing check; iterate from the check's `detail` + render evidence.
- **VERDICT: UNCERTAIN** — no render data + URL unreachable; fall back to `zerops_verify`.

---

=== develop-first-deploy-asset-pipeline-container ===
### Frontend asset pipeline

`php-nginx` / `php-apache` services with a frontend build pipeline
(Laravel+Vite, Symfony+Encore, …) typically OMIT `npm run build` from dev
`buildCommands`. Dev assumes HMR via Vite over SSH, not a production asset
rebuild on every `zerops_deploy`.

**Consequence:** after first deploy, `public/build/manifest.json` is
missing. Vite helpers throw HTTP 500 ("Vite manifest not found"), so
`zerops_verify` fails before any framework bug.

**After the first `zerops_deploy` lands, BEFORE `zerops_verify`:**

```
ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null appdev \
  'cd /var/www && npm run build'
```

The build writes `public/build/manifest.json` in the dev container;
SSHFS propagates it without redeploy. PHP-FPM reads it on next request —
no restart needed.

**For iterative frontend work, start Vite via the dev-server primitive** (one durable lifecycle per service — survives this MCP call, restarts cleanly with `action=status` / `action=restart`):

```
zerops_dev_server action=start hostname="appdev" command="npm run dev" port=5173 healthPath="/"
```

Vite drops `public/build/hot`; helpers route assets through it. The dev-server primitive tracks the process via the runtime container's lifecycle, so backgrounding is not your concern. New containers start on every `zerops_deploy`; zcp starts the dev server it keeps again in the new one — the deploy response's `devServer` says whether it came up.

**Do NOT add `npm run build` to dev `buildCommands`.** It defeats
HMR-first dev setup: every push rebuilds assets (~20–30 s penalty).

---

=== develop-first-deploy-promote-stage ===
### Promote the first deploy to stage

Standard mode pairs dev + stage on the same managed services: keep dev
data apart (own database or schema, own queue or key prefix) or accept
shared data. After each dev runtime verifies, cross-deploy it to its paired
stage:

```
zerops_deploy sourceService="appdev" targetService="appstage" setup="prod"
zerops_verify serviceHostname="appstage"
```

Cross-deploy builds the dev source on stage; dev side unchanged.
Auto-close fires once both halves carry a successful deploy +
passing verify.

Commit the dev half over SSH before this cross-deploy — not the mount —
so the stage receives a commit: the response then carries `sha` with
`dirty: false` and an `appVersionId`. Cross-deploying uncommitted work
still succeeds, but the response marks `dirty: true` and that stage
build isn't reproducible from git alone. To ship an exact or older
commit without touching the dev working tree, add `sha="<commit>"` to
a `zerops_deploy` cross-deploy — never on a self-deploy. To roll the stage back
without a rebuild, re-activate a recorded build instead: `zerops_deploy
targetService="appstage" appVersion="<id>"`, with the status
envelope's `rollback.previous`, the build that ran before, or an older id from
`zerops_events serviceHostname="appstage"`.

---

=== develop-first-deploy-verify ===
### Before verify on dev-mode dynamic runtimes

Dev-mode dynamic runtimes deploy with `start: zsc noop --silent` (a
no-op keepalive) — nothing is listening yet. `zerops_verify` reports
`http_internal` and `http_public` as `skip`, and that is NOT a deploy
failure: start the dev process with the call the `http_internal`
`detail` names, then verify.

For simple-mode and standard-mode runtimes the runtime starts on
deploy; verify directly.

### Verify the first deploy

After running `zerops_verify`, the returned `status` is `healthy`,
`degraded`, or `unhealthy`; scan `checks[]` for any with `status: fail`
and read its `detail` for the specific failure. The verify flow picks
the right check route per service shape (web / worker / managed).

**If unhealthy:**

1. Run `zerops_logs severity="error" since="5m"` — the start or
   request error is in the log.
2. Common first-deploy misconfigs, in frequency order:
   - App bound to `localhost` instead of `0.0.0.0`.
   - `run.start` invokes a build command rather than the entry point.
   - `run.ports.port` doesn't match what the app actually listens on.
   - Env var name drift — check `${hostname_KEY}` spelling against
     the discovered catalog.
3. Fix in place, redeploy, re-verify. Stop after 5 unsuccessful
   attempts and reassess.

Run for each runtime that hasn't been deployed:

```
zerops_verify serviceHostname="appdev"
zerops_verify serviceHostname="appstage"
```

---

=== develop-strategy-awareness ===
**Deploy config — recorded dimensions + how delivery derives** — pull on demand: `zerops_knowledge uri="zerops://atoms/develop-strategy-awareness"`
