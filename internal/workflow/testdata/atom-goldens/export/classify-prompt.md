---
id: export/classify-prompt
atomIds: [export-intro, export-classify-envs, export-validate]
description: "Export workflow, project envs unclassified — agent buckets each env into infrastructure/auto-secret/external-secret/plain-config."
---
=== export-intro ===
You are exporting a deployed runtime so a fresh Zerops project can reproduce the same infrastructure from a single git repo. The output is one repository at the chosen runtime's `/var/www` containing source code, `zerops.yaml` (build/run/deploy pipeline), and `zerops-project-import.yaml` (project + service definitions with `buildFromGit:` pointing back at the same repo). Re-import on a new project happens via `zcli project project-import zerops-project-import.yaml` or the dashboard.

The export workflow is a three-call narrowing — probe, generate, publish — and `zerops_workflow workflow="export"` carries each call. Some companion atoms refer to these as **Phase A** (probe — scope prompt), **Phase B** (generate — classify/validate), and **Phase C** (publish — bundle + push).

## Pick the runtime

If the project has multiple runtime services, the first call returns a `scope-prompt` listing hostnames; pass `targetService=<hostname>` on the next call. For a project with a single runtime, the first call can already include `targetService` and skip this step. For a pair, the dev and stage halves are distinct hostnames in that list — the hostname you pass alone selects which half is packaged (`appdev` → dev tree, `appstage` → stage tree).

## What the next calls do

| Call | Inputs you add | Returns `status=` |
|---|---|---|
| 2 | `targetService` | `classify-prompt` |
| 3 | + `envClassifications` map (key → bucket per env) | `publish-ready` (push-capable source), `compose-ready` (no probe-proven push capability — bundle handed over to commit yourself), or `validation-failed` |

The status-specific section of the response carries content + commands; this table is a call-shape map, not a content cheatsheet.

If `/var/www/zerops.yaml` is missing or git remote is unconfigured, the response carries a status that walks the prereq (zerops.yaml scaffold or `git-push-setup`) instead — complete the prereq, then re-call export.

---

=== export-classify-envs ===
You are at `status="classify-prompt"`. Classify each project env into one of five buckets — `infrastructure`, `auto-secret`, `external-secret`, `plain-config`, `exclude` — before re-calling with `envClassifications` populated.

The export bundle's project `vault:` block holds the values that re-imported services see at boot. Each project env needs a bucket so the generator knows whether to drop it (managed services regenerate the value), inject a preprocessor directive (auto-secret or external-secret placeholder), or emit it verbatim. Classification is your job — `zerops_workflow` does NOT auto-bucket.

## The five buckets

| Bucket | Detection signal | Emit in `zerops-project-import.yaml` |
|---|---|---|
| `infrastructure` | Value (or a component thereof) comes from a managed-service reference (`${db_*}`, `${redis_*}`, `${mongo_*}`, plus documented per-service prefixes). Includes app-built compound URLs assembled in code from `${...}` components. | DROP from the project vault. The reference still lives in `zerops.yaml`'s `run.envVariables`, and the re-imported managed service emits a fresh value. |
| `auto-secret` | Source code or framework convention uses the var as a local encryption / signing key. Even when the encryption call lives inside the framework. | `{value: <@generateRandomString(<32>)>, sensitive: true}`. Each re-import gets a fresh secret. |
| `external-secret` | Source calls a third-party SDK using the var (Stripe, OpenAI, Mailgun, GitHub, …). Includes aliased imports and webhook verification secrets. | `{value: REPLACE_ME, sensitive: true}`. The new project's owner sets the real key in its vault before deploying. |
| `plain-config` | Source uses the var as literal runtime config (LOG_LEVEL, NODE_ENV, FEATURE_FLAGS, …). | The literal value verbatim (sensitive when its name reads as a secret). |
| `exclude` | The env is STALE — nothing in the source tree or `zerops.yaml` references it anymore (leftover from a removed feature). Verify with a grep over the source plus the discover response before excluding. | DROPPED entirely — no value, no reference. A warning fires if `zerops.yaml`'s `run.envVariables` still references it. |

`zerops_workflow workflow="export"` returns each unclassified env's key but NOT its value — fetch values via `zerops_discover service="{targetHostname}" includeEnvs=true includeEnvValues=true`, grep them against the source tree (a key marked `isSensitive` shows no value — classify it by its key and the source), then call back with an `envClassifications` map (key → bucket per env).

Every row carries `suggestedBucket` + `rationale` computed server-side from the env key NAME alone (never the value, per the no-leak invariant). Treat the suggestion as a starting point — the five-bucket detection table above remains authoritative when you override (e.g. a credential-pattern name whose value is plain config, or a plain-named env whose value resolves to a `${db_*}` reference).

## Worked examples per bucket

### Infrastructure

```
DB_HOST=${db_hostname}
REDIS_URL=${redis_connectionString}
```

Both resolve from a managed-service reference. Bucket is `infrastructure` even though the source code reads them. The re-imported `db` and `redis` services emit fresh `${db_hostname}` / `${redis_connectionString}` values at boot.

Compound case: `DATABASE_URL` is built in app code from `${DB_USER}`, `${DB_PASSWORD}`, etc. The COMPONENT envs are `infrastructure`. The composed `DATABASE_URL` may itself be a project env or may be assembled in app code at runtime. If `DATABASE_URL` is a project env that resolves to a managed reference, bucket it `infrastructure`. If it's a project env you assembled manually with literal credentials, bucket it `external-secret` (the value is sensitive, not auto-derived).

### Auto-secret

```
APP_KEY=existing-key    # Laravel — encrypts cookies/session
SECRET_KEY=django…      # Django — signs sessions, CSRF, password tokens
JWT_SECRET=long-bytes   # Node/Express — signs tokens
```

Source code rarely shows the encryption call directly — the framework owns it. Detect via framework convention: Laravel `APP_KEY`, Django `SECRET_KEY`, Rails `SECRET_KEY_BASE`, Express `SESSION_SECRET` / `JWT_SECRET`. **Stability warning**: if any persisted state (encrypted cookies, signed session tokens, password reset links, encrypted DB columns) depends on the existing key, regenerating breaks it. When in doubt, ask the user before bucketing as `auto-secret` — the alternative is `plain-config` (carry the existing key forward).

### External secret

```
STRIPE_SECRET=sk_live_xyz…
OPENAI_API_KEY=sk-proj-…
MAILGUN_API_KEY=key-…
GITHUB_TOKEN=ghp_…    # also: GH_TOKEN, GH_PAT
```

Source code contains the SDK call (`stripe(env.STRIPE_SECRET)`, `OpenAI({apiKey: env.OPENAI_API_KEY})`, `Mailgun.client({key: env.MAILGUN_API_KEY})`). **Aliased imports** still count: `from stripe import Stripe as PaymentProvider; client = PaymentProvider(env.SECRET)` — the SDK is Stripe even if the local name isn't. **Webhook verification secrets** (`stripe.webhooks.constructEvent`) also bucket `external-secret`. **Empty / sentinel values** (`STRIPE_SECRET=`, `disabled`, `sk_test_*`, `pk_test_*`, `rk_test_*`, `test_xxx`, `none`, `null`, `false`, `off`, `n/a`, `noop`) are review-required — do NOT blindly substitute `REPLACE_ME` for them; bucket as `external-secret` only if the value is a real production secret. The generator surfaces a warning when it detects sentinel patterns. **Test-fixture values** like `TEST_API_KEY=test_xxx` (M6) used only by mocked tests usually want `plain-config` — verify by grepping whether the env is read at runtime; if every reference is inside a test file, drop or comment it out before publish unless source proves runtime dependency.

### Plain config

```
LOG_LEVEL=info
NODE_ENV=production
FEATURE_FLAGS=experiments_v2,beta_signups
APP_URL=${zeropsSubdomainHost}
```

Literal runtime config. **Privacy flag**: real emails (`MAIL_FROM_ADDRESS=ops@acme.com`), customer names, internal domain names, webhook URLs, and sender identities are technically `plain-config` but emitting them verbatim into a public export bundle leaks PII. Surface the value to the user before bucketing — they may want to redact or rotate before publishing.

## Source-tree grep commands

Each command searches tracked and untracked files of the service's checkout and leaves ignored ones out. No match prints nothing and exits 1.

Find where the app reads a key:

```
# Node
zcp git {targetHostname} grep --untracked -nE 'process\.env\.<KEY>'
# Python
zcp git {targetHostname} grep --untracked -nE 'os\.(environ|getenv).*<KEY>'
# PHP
zcp git {targetHostname} grep --untracked -nE 'env\(.<KEY>'
# Go
zcp git {targetHostname} grep --untracked -nE 'os\.Getenv\("<KEY>"\)'
```

Find third-party SDKs and encryption:

```
# Node
zcp git {targetHostname} grep --untracked -nE 'stripe|openai|mailgun|@octokit|jwt\.sign|bcrypt|crypto\.create'
# Python
zcp git {targetHostname} grep --untracked -nE '(import|from) (stripe|openai|mailgun)|Fernet|signing\.dumps'
# PHP
zcp git {targetHostname} grep --untracked -nE 'Stripe|OpenAI|Mailgun|Crypt::|Hash::'
# Go
zcp git {targetHostname} grep --untracked -nE 'crypto/|jwt\.New|stripe-go|openai-go'
```

Trace one alias hop — wrapper modules that re-export an SDK still count. Beyond two hops, ask the user instead of guessing.

## The per-env review table

The Phase B response (`status="classify-prompt"`) carries a row per project env:

```
{ "key": "APP_KEY",    "currentBucket": "", "suggestedBucket": "auto-secret",  "rationale": "key matches credentialPattern …" },
{ "key": "DB_HOST",    "currentBucket": "", "suggestedBucket": "plain-config", "rationale": "no credential-pattern match …" },
{ "key": "STRIPE_KEY", "currentBucket": "", "suggestedBucket": "auto-secret",  "rationale": "key matches credentialPattern …" }
```

Build your classification map from the keys, then call back with `envClassifications`:

```
zerops_workflow workflow="export" \
  targetService="{targetHostname}" \
  envClassifications={"APP_KEY":"auto-secret","DB_HOST":"infrastructure","STRIPE_KEY":"external-secret"}
```

If you skip an env, the next response re-prompts with the remaining unclassified keys. Extra keys that don't match any project env are informational — the generator ignores them.

## Common mis-classification traps

- **APP_KEY across a stateful app** (M3): auto-generating breaks existing encrypted columns / session cookies. If state continuity matters, bucket `plain-config` and carry the existing value forward.
- **`STRIPE_SECRET=` empty in staging** (M4): the live value is empty because staging doesn't process payments. `REPLACE_ME` placeholder breaks startup if the app validates the key on init. Bucket `external-secret` only if a real value is needed; otherwise `plain-config` keeps the empty string.
- **Compound DATABASE_URL with literal credentials in source** (M2): the value LOOKS like infrastructure but it's a hand-rolled URL. Bucket `external-secret` so the new project owner replaces it after import.
- **`MAIL_FROM_ADDRESS=ops@acme.com`** (M5): literal config, but the email is real. Flag privacy concern; consider replacing with a placeholder before export.
- **`TEST_API_KEY=test_xxx` consumed only by tests** (M6): bucket `plain-config` only if the env is read at runtime; if every reference is inside a test file or a fixture loader, bucket `exclude` — the bundle drops it and the source project keeps it untouched.
- **Stale env after a refactor** (M8): an env that once served the app still sits in the source project (e.g. a leftover signing key whose consumer was removed). Don't force it into a semantic bucket — grep the source tree for the key; zero runtime references means `exclude`.
- **Non-default managed-service prefixes** (M7): a custom Mongo/Postgres/MySQL service may emit envs as `${mongo_connectionString}` / `${postgres_password}` / `${mysql_dbName}` instead of the documented `${db_*}` shape. The protocol still buckets these `infrastructure` if the live `zerops_discover` shows the value resolving to a managed-service env — verify by inspecting the discover response's `services[].envs` array, not just the `${db_*}` sample. False-negative `plain-config` here would emit a literal hostname/password into the bundle.

If a row's bucket is genuinely ambiguous, the safest default is `plain-config` (carries the existing value) plus a follow-up review with the user — wrong-direction errors there are fixable post-import without breaking deploy.

---

=== export-validate ===
This atom fires across both `classify-prompt` (where `bundle.warnings` is the actionable signal — composer hints to act on before the next call) AND `validation-failed` (where `bundle.errors` is the blocker — schema validation failed, the bundle cannot publish). At classify-prompt, `bundle.errors` is empty and you act on warnings; at validation-failed, `bundle.errors` is non-empty and you fix those first. Read every relevant field before re-calling — corrections are cheaper here than after publish.

## What the response carries

| Field | What it contains | Why it matters |
|---|---|---|
| `bundle.importYaml` | The `zerops-project-import.yaml` body. | Inspect the runtime entry's `buildFromGit:`, `zeropsSetup:`, `enableSubdomainAccess:`, and the project `vault:`. The `services:` list also carries managed deps so `${db_*}`/`${redis_*}` resolve at re-import. |
| `bundle.zeropsYaml` | The repo's live `zerops.yaml` body, verbatim. | Confirm the chosen `setup:` block matches the runtime you packaged. The `run.envVariables` references must resolve against envs that survived classification. |
| `bundle.warnings` | Per-env hints from the composer (visible at classify-prompt). | M4 empty externals, sentinel patterns, unset classifications, and M2 indirect references all surface here. Don't publish with an unresolved warning. |
| `bundle.errors` | Blocking JSON-Schema failures (visible at validation-failed). | Each entry has `path` (JSON pointer) + `message`. Fix each error at its source. |
| `bundle.repoUrl` | Live `git remote get-url origin` from the chosen runtime container. | If wrong (stale remote, accidental fork), fix via `git remote set-url origin <url>` on the runtime container — or re-run `git-push-setup` to refresh the cached `RemoteURL`. |

## Schema validation errors (validation-failed status)

When `bundle.errors` is non-empty the handler returns `status="validation-failed"` instead of `publish-ready`. Each entry carries a `path` (JSON pointer to the failing field) and a `message` (validator output). Fix each error at its source — env classification, zerops.yaml, or service shape — and re-call. The embedded validators are `import-project-yml-json-schema.json` + `zerops-yml-json-schema.json` (Phase 5); schema drift between the embedded copy and live Zerops schema is possible. If `zcli project project-import` rejects a bundle that the client validator accepted, the embedded testdata needs a refresh.

**Fixing live `/var/www/zerops.yaml` requires the develop workflow**, not export. Export is stateless — `zerops_mount` returns `WORKFLOW_REQUIRED` during export. To edit the runtime container's zerops.yaml: start `zerops_workflow workflow="develop" scope=[<runtime>]`, mount the service via `zerops_mount`, edit the file, deploy, then re-call export with the same `targetService` + `envClassifications`. The export workflow re-reads zerops.yaml fresh on every invocation, so the fix flows through automatically.

## Three classes of warning to act on (classify-prompt status)

### M2 — indirect infrastructure reference

```
env "DB_HOST": classified Infrastructure (drops from the project vault) but zerops.yaml's run.envVariables references ${DB_HOST} — re-import will fail to resolve. Reclassify as PlainConfig or rewrite zerops.yaml to use managed-service refs (${db_*}/${redis_*}) directly.
```

`zerops.yaml` references the project env's name (e.g. `${DB_HOST}`), not the managed-service env's name (`${db_hostname}`). Dropping `DB_HOST` from the project vault makes the reference unresolvable at re-import. Two fixes:

1. **Reclassify as `plain-config`** — the value `${db_hostname}` stays in the bundle, Zerops applies it at boot, and the runtime sees `DB_HOST=${db_hostname}` which resolves to the managed db's hostname. Preserves the indirection.
2. **Rewrite `zerops.yaml`** so `run.envVariables` references managed-service envs directly: `DB_HOST: ${db_hostname}`. This shortens the resolution chain at the cost of editing the live `zerops.yaml` (which is then bundled with the export).

Pick (1) for quick exports; pick (2) if the new project's owner shouldn't need to know about `DB_HOST` as a separate env.

### M4 — empty / sentinel external secret

```
env "STRIPE_SECRET": empty external secret — review before publish
env "STRIPE_KEY": external secret value "sk_test_xyz" matches a known sentinel/test pattern — verify classification (PlainConfig may be more appropriate)
```

You classified the env `external-secret` but the value is empty or matches a known test/sentinel pattern (`sk_test_*`, `pk_test_*`, `rk_test_*`, `disabled`, `none`, `null`, `false`, `off`, `n/a`, `noop`). Re-import would substitute `REPLACE_ME` for an empty production-like key — likely wrong. Two fixes:

1. **Reclassify as `plain-config`** — carry the empty / sentinel value verbatim. Re-imported services boot with the same disabled / staging shape.
2. **Confirm the bucket and edit the bundle**: if a real key SHOULD be set, bucket `external-secret`, accept the `REPLACE_ME` placeholder, and add a "set this value in the vault before deploy" step to the new project's runbook.

### Unclassified env

```
env "MYSTERY_VAR": not classified — emitted as plain-config; classify before publish
```

You did not send a bucket for this env. The bundle defaults to `plain-config` (emits the value verbatim), which may leak secrets. Re-call with the missing entry classified.

## Spot-check before re-call

Whether you're acting on warnings (classify-prompt) or fixing errors (validation-failed), spot-check the rendered shape before re-calling:

- runtime entries carry no `mode` (runtimes are always HA — a mode/variant on a runtime is ignored); managed deps encode HA in the type variant (`postgresql:single@18` / `:ha`), and PostgreSQL/Valkey carry their live `profile` tier.
- `services[].buildFromGit` resolves to a HTTPS or SSH-form remote URL.
- `services[].zeropsSetup` matches a `setup:` name in the bundled `zerops.yaml`.
- The project `vault:` keys are not duplicated.
- `#zeropsPreprocessor=on` header is line 1 if any value contains `<@...>`.
