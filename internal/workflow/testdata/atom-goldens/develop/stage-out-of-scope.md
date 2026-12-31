---
id: develop/stage-out-of-scope
atomIds: [develop-intro, develop-stage-out-of-scope, develop-change-drives-deploy, develop-self-deploy-reproducibility, develop-close-mode-auto, develop-dynamic-runtime-start-container, develop-knowledge-pointers, develop-auto-close-semantics, develop-verify-matrix, develop-strategy-awareness]
description: "Outside a Mate, a standard pair whose dev half deployed and whose stage half the session left out of scope: the work ends at dev and the person can ask for the stage next."
---
=== develop-intro ===
### Development & Deploy

Infrastructure is provisioned and at least one runtime already has a
successful first deploy on record. You're in the edit loop: discover
the current state, implement the user's request, redeploy, verify.

---

=== develop-stage-out-of-scope ===
### The stage stays as it is this session

This develop session leaves the stage half of these pairs out of scope:

- `appdev` — its stage `appstage` stays as it is

The work runs on the dev half alone: deploy it, start its dev server and
verify it. The session closes once the dev half is deployed and verified.

Leave the stage untouched: no deploy, cross-deploy or promotion onto it, and
no commit or push for it — putting work on the stage happens only when the
person asks for it.

When the dev half is verified, end by telling the person what runs there. Putting
the work on the stage and trying it at their preview is the next step they can ask for. If
they already asked for it, start a new develop session once this one closes —
with the dev half deployed, its stage is part of the work again.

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

=== develop-close-mode-auto ===
This service is on `closeDeployMode=auto` with no configured git remote. Your delivery pattern is direct `zerops_deploy` calls via zcli — fast, synchronous, the canonical default for tight iteration cycles. `action="close"` itself is a session-teardown call regardless of close-mode; auto-close fires when the deploys you ran during iterations satisfy the green-scope gate.

## How auto-close fires

When auto-close conditions land (every service in scope has a successful deploy + passed verify), ZCP closes the develop session automatically. The deploys that landed during develop iterations ARE the close deploys — there's no separate close-time push, and no special call from the close handler.

The env-specific mechanics (SSH push from `/var/www` for container, `zcli push` from CWD for local) live in the env-scoped deploy guidance fired alongside this atom.

## When you might switch

`auto` is great for "make a change, see it live, repeat." If the workflow grows — multiple contributors landing changes, CI pipelines that should run before deploy, release branches — change the config:

- Configure git-push delivery (`zerops_workflow action="git-push-setup" service="appdev"`) if the repo should become the source of truth: once `gitPush=configured`, delivery is commit + git push (Zerops webhook or GitHub Actions runs the build) and direct deploys answer with the recommended push call instead. Close-mode stays `auto` — it only owns when the session counts as done.
- Switch close-mode to `manual` if external orchestration owns close decisions. ZCP still records every deploy/verify; auto-close just doesn't fire:

```
zerops_workflow action="close-mode" closeMode={"appdev":"manual"}
```

The default stays auto until you explicitly switch.

---

=== develop-dynamic-runtime-start-container ===
### Dynamic-runtime dev server

A dev server runs under the dev service's supervisor (`zcp-devsup`, the dev
setup's `run.start`); its first start declares it in `.zcp/dev-servers.json`.
If the dev setup still runs `zsc noop`, that start adds two supervisor
lines, redeploys once (uncommitted work stays), commits both files or
says how.
Every deploy starts each `autostart` server (see `devServer`), a restart
each not `stop`ped; a start crash is retried once, a later one stays down.
A passing verify means "live now", not "durably shipped" — for an
always-on service use simple mode.

- `command` is the repository's standard dev command (e.g. `npm run dev`),
  not `run.start`; think how it really runs: cold after every deploy, reset
  and wake, sharing memory with your checks.
- `name` each server when one dev service runs several (`web`, `api`);
  stopping one leaves the others running.
- The app binds `0.0.0.0`, not loopback, so the response's `url` reaches
  it. Read
  `running`, `healthStatus`, `reason` and `logTail` before another call.

Don't hand-roll `ssh appdev "cmd &"`: the SSH session ends with
the call and kills the process.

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

Scope follows session topology — standard pairs include both halves, in a Mate the dev half alone, unless a push to its own repository builds the stage. For dev-only work pass `outOfScope=["<stage>"]` on develop start: it closes on dev alone.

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

=== develop-strategy-awareness ===
**Deploy config — recorded dimensions + how delivery derives** — pull on demand: `zerops_knowledge uri="zerops://atoms/develop-strategy-awareness"`
