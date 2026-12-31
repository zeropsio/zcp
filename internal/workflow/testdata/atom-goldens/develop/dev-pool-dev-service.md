---
id: develop/dev-pool-dev-service
atomIds: [develop-intro, develop-dev-pool, develop-dev-pool-pitfalls, develop-strategy-review, develop-change-drives-deploy, develop-dev-server-triage, develop-self-deploy-reproducibility, develop-checklist-dev-mode, develop-dynamic-runtime-start-container, develop-knowledge-pointers, develop-auto-close-semantics, develop-dev-server-reason-codes, develop-verify-matrix, develop-delivery-setup, develop-mode-expansion]
description: "A deployed dev-mode service whose project also holds a Swarm pool the part's dev servers run in by lease, and this zcp holds a lease of it. The dev-pool guidance fires only because the work reaches that pool through its lease."
---
=== develop-intro ===
### Development & Deploy

Infrastructure is provisioned and at least one runtime already has a
successful first deploy on record. You're in the edit loop: discover
the current state, implement the user's request, redeploy, verify.

---

=== develop-dev-pool ===
### A part's dev pool

A pool (`swarm@1`) is not an app runtime: it holds up to ten containers that
its orchestrator hands out by lease, one per branch you work on. The pool's
own hostname reaches a random container — address a leased one by its alias.

**Which pool.** All of this is for a part's dev pool: its zerops.yaml setup
starts `zcp-devsup run`, or the repository's `.zcp/dev-servers.json` names it
as a server's `service`. A pool the app calls through its orchestrator with
`${<pool>_API_TOKEN}` is infrastructure the app uses: leave it to the app —
never lease it, run a dev server on it or deploy to it; a lease takes one of
its containers away from the app.

**The loop**

1. `zerops_lease action=acquire pool="<pool>" branch="<branch>"`
   leases a clean container with no expiry. It writes the alias
   `<pool>-<number>` (SSH), mounts the leased container at `/var/www/<alias>` and
   checks the branch out there; a branch that does not exist yet is cut from
   `main`, or from the branch `from="<branch>"` names. The repository is the
   pool's, recorded by its stand-up.
   The clone uses the pool's `GIT_TOKEN` service secret; zcp clones a
   repository on this Mate's HQ itself with the Mate's project key, storing
   nothing in the pool. You never type a credential. Each lease taken
   carries `devServers`: each server's `status` — `running`, or
   `starting` while it still compiles — and the preview server's `url`.
   Check a `starting` one with
   `zerops_dev_server action=status hostname="<alias>" name="<server>"`.
2. The lease is where the code lives and runs: edit its checkout at
   `/var/www/<alias>` and run its commands with `zcp run <alias>`, as
   your instructions say. Run the part's dev servers with
   `zerops_dev_server action=start hostname="<alias>" ...`.
3. Commit and push from the leased container yourself: run every git
   command inside the lease —
   `zcp run <alias> sh -c "git add -A && git commit -m '<what>' && git push -u origin <branch>"`
   (the first push of a new branch sets its upstream). The same pool secret
   authenticates it there. For a repository on this Mate's HQ run git
   through zcp instead —
   `zcp git <alias> add -A`, `zcp git <alias> commit -m '<what>'`,
   `zcp git <alias> push -u origin <branch>` — which answers HQ for it; a
   plain ssh git there has no credential. Never run git on the mount `/var/www/<alias>`
   from this container: no credential reaches the mount, so a fetch or push
   there fails asking for one. A release never commits for you.
4. Open a draft for the branch in HQ with `zerops_workflow action="open-change" service="<alias>" title="<what it does>"`
   — the repository and the branch come from the lease. Describe it with
   `zerops_workflow action="describe-change" service="<alias>" description="…"`,
   naming which push last built and verified. For each user-facing part, give
   the person a link labelled **Draft** to its preview server's URL from the
   lease's `devServers`. Say it shows the work in progress you are building
   now. Keep the lease while the person needs that address: a released lease
   no longer serves its draft. Keep the draft address in the conversation
   with its author. If the
   draft has no public address, say so. Keep Git terms, lease details and host names in tool calls.
   Describe the new draft work after pushing again. To add work after releasing
   the lease, lease the same branch again.
5. `zerops_lease action=release lease="<alias>"` hands the leased container
   back: reset, as the pool's warm container, or removed when the pool
   already has one, it runs an outdated version, or the pool is full (its
   next acquire creates a container). It refuses while it holds
   anything only it holds, naming it: commits on no remote branch,
   uncommitted files, stashes, and files git ignores that no install or
   build writes again (uploads, a database file). A generated one: delete
   it, or name its path under `build.cache` in zerops.yaml, and later copies
   go by themselves. To discard work, ask the person first. Tell them exactly
   what the refusal names and which copies could not be read. Only if they
   agree to lose that work, repeat the release with `force=true discard=<mark>`
   using the refusal's mark. If the mark changes, ask again.

`zerops_lease action=status` lists your leases: `held`, `parked` (stopped
and kept), `unmounted` (the record has no alias or mount), `lost` (its
container is gone, free, or another holder's now; a plain release drops the
record and touches nothing else), `released` (its return was cut short; a
release drops the record) or `unknown-holder` (reserved, but no
record of yours). A lease marked `unverified` got no answer from its pool's
orchestrator: it may be another holder's, so nothing reads or changes it
until a later status asks again. It
reads each other lease's activity and unsaved work, changing
nothing: a lease untouched for a day is `idle`, its `idle.next` naming the
release or what a release would lose. `warm` shows each pool's warm
container.

**Preview.** With `previewPortBase` in `.zcp/dev-servers.json`, a lease
answers on `previewPortBase + ZEROPS_StableNumber`, and the dev-server
result's `previewUrl` is the pool's subdomain on that port: look at each
edit there. Its first page after a start compiles for a minute or two; sign
in there once. With several servers that listen, mark the one the preview
reaches with `"preview": true` — one per pool.

**Stage.** The part's stage is your test bench, not where edits are seen:
it runs `main` from its birth, then the last work deployed to it for a
check, and nothing puts `main` back on it.

**Stage check.** The production build, once per change, before its first
describe, and again when a push changes dependencies, build or deploy config
or env.
Deploy the pushed branch from its lease,
`zerops_deploy sourceService="<alias>" targetService="<stage>"`, and verify it
with `zerops_verify serviceHostname="<stage>"`. The stage keeps it after the
check. A build that fails leaves the stage on what it ran; fix the branch,
push, and check again. Run one branch's check at a time per stage: a check
from another lease replaces it. Deploy `main` onto a stage only when you or
the person want it there:
`zerops_deploy sourceService="<alias>" targetService="<stage>" sha="origin/main"`
ships `origin/main` as the lease last fetched it: run
`zcp git <alias> fetch origin` first to ship main as HQ has it now. Verify a container with
`zerops_verify serviceHostname="<alias>"` — it reports SSH reachability, the
supervisor and the dev servers.

**A pool or stage that is not built.** zcp builds a part's pool and stage
from `main` at the Mate's birth; `zerops_standup` gives each one's state,
cause and `next` step. A ready pool's failed stage is fixed from a branch
lease, as a stage check; anything else through a change on `main`, then
`zerops_standup` again.

**A branch across several parts.** Give the branch one lease per part whose
code the change edits and runs, each part its own pool; a part it only calls
stays unleased.

1. `zerops_lease action=acquire pools=["<pool>","<pool>"] repo="<https clone url>" branch="<branch>"`
   leases one container per pool, or none. A part added later joins with
   `pool="<pool>"` and the same branch; one already held answers
   `reused: true`.
2. A call from one part to another is a value of the calling part that
   points at the called part, declared in its pool setup's
   `run.envVariables` (or `build.envVariables`): the called part's stage
   hostname (`<stage>`, `http://<stage>:<port>`, `${<stage>_hostname}`),
   never its pool's, or the stage's public address for code that runs in
   the browser. Never in its stage setup, which production builds too: the
   stage's own call is a service variable of the calling part's stage. Each server
   started in a lease runs with every such value pointing at a part the
   branch leases wired to that lease: a hostname to its container hostname,
   the stage's port beside it to the port of its Preview server, the public
   address to its preview URL — resolved again whenever a lease of the
   branch joins or leaves; never copy one by hand. `reaches` in the result
   names each part reached and where. A value pointing at a part the branch
   does not lease keeps its own value. Bind servers a sibling calls to
   `0.0.0.0`: a loopback-only one serves its preview, never a sibling. In a
   declaration several parts share, give each entry
   `"service": "<its pool>"`, or every part's lease runs it.
3. Each lease is a full checkout running its own part's servers. Commit in
   one lease, then `zerops_lease action=sync lease="<alias>"` pushes the
   branch and fast-forwards the other leases (uncommitted files refuse it).
   Sync before you commit in another: a lease with commits of its own or
   changes in the way is left as it was, named. Restart only what
   `unwatchedServers` lists (runtime entries); declared servers reload by
   themselves.
4. The parts share one draft on their branch. Open and describe it from any
   lease of the group (`service="<alias>"`).
5. `zerops_lease action=release branch="<branch>"` releases every lease of
   the branch, or none: unsaved work in one refuses them all.

**Parallel work.** Several pieces of work at once — subagents, or several
conversations — each go on a branch of its own with leases of its own; the
leases are keyed by branch, so they never meet.

- Name each subagent's branch in its brief: unique, short, saying what the
  work is, never `main` and never under `mate/`.
- Each acquires its own group on its branch and pushes there. An
  independent piece opens and describes its own draft (step 4). For subagents
  on one piece, merge their branches into one and open the draft from it.
- Describe each piece of work and give its draft address as above.
- Once a change merges, the other open branches are behind `main`. Bring one up to date
  only when the person asks or it no longer merges cleanly: in a lease of
  it, `zcp git <alias> fetch origin` then `zcp git <alias> merge origin/main`
  (a repository outside this Mate's HQ:
  `zcp run <alias> sh -c 'git fetch origin && git merge origin/main'`), check the preview, push,
  sync the group's other leases and describe it again — never rebase, never
  force-push.
- For a draft that needs work from another open branch, cut the draft from
  that branch and name the work it builds on in the description.

**A stopped pool.** A stopped pool's orchestrator does not answer. A restart, or a stop and
start, keeps each container's number, hostname, lease, `/var/www` and
`/home/zerops`; its processes and `/tmp` are gone.

---

=== develop-dev-pool-pitfalls ===
**Data.** Every lease of a part uses the part's dev database. The part
reaches it through a value built from the database's own references (a
`DATABASE_URL` from `${db_hostname}`, `${db_port}`, `${db_user}`,
`${db_password}`, `${db_dbName}`), declared in its pool setup. A lease's
dev servers and `zcp run` commands get what its own checkout declares there
at their next start, before any deploy or merge. Its stage
setup, which production builds too, carries the same value only where the
database has the same hostname in every environment that setup builds. A
migration one branch runs is
seen by every other branch and by the merged app at once. Keep migrations additive (new tables and
columns; nothing renamed or dropped), and agree a destructive one with
whoever works on the other branches before running it — branches whose
migrations conflict break each other. No lease gets a database or schema of
its own.

**Pitfalls**

- A deploy of the pool changes only containers created after it: leased and
  released ones keep their version, so an acquire can still hand you an
  older one.
  `zerops_lease action=rollout pool="<pool>"` replaces the free outdated
  containers; a held lease keeps its version until you release it and roll
  the pool out again.
- A release resets a container to its image: what `run.prepareCommands`
  wrote survives, `/var/www` included; everything written or started since
  is gone. Bake the part's dependencies into `/var/www` there, listing every
  file the install reads in `build.addToRunPrepare` — the lockfile, and in a
  workspace monorepo every member's manifest and the workspace definition —
  so the image rebuilds when one of them changes. A compiled language bakes
  its dependencies compiled, or every Draft compiles them again for minutes
  (Rust: `Cargo.toml`, `Cargo.lock` and a `src/main.rs` of `fn main() {}`, then the
  dev server's own `cargo build`).
  Where the lockfile differs, acquire installs from the one nearest each of
  the pool's servers (npm, pnpm, yarn, bun, Composer) after the checkout,
  before the dev servers start, and reports it as `prepare`. A repository
  that needs another command declares it as `prepare` in
  `.zcp/dev-servers.json` (e.g. `uv sync --frozen`), which then runs alone.
  A failed one leaves the lease held. One that ran a minute or
  longer means the image lags `main`'s dependencies, so every acquire
  reinstalls them. If acquire reports this, once your draft is open,
  deploy the pool from `main`
  (`zerops_deploy sourceService="<alias>" targetService="<pool>" sha="origin/main"`)
  and roll it out, so the next acquire starts in seconds.
- Import the pool with `minContainers: 0`. Containers Zerops creates for the
  minimum cannot be reset, so releasing one deletes it (the release says
  so). The pool's warm container takes their place: after each acquire or
  release one is kept or created through the orchestrator, ready for the
  next acquire at once.
- A lease's dev servers and every command you run in it share its
  container's RAM. An SSH command that ends with exit 255 and no output was
  most likely killed for memory: run heavy checks one at a time and
  single-threaded where a check allows it, or size the pool's `minRam` for
  the dev server plus the heaviest check.
- A lease's container holds at most 2000 tasks (processes and threads),
  and everything you run in it over plain `ssh` — a build included — shares 300 of
  them with every other SSH session there; `zcp run` runs in a scope of its own. A build that starts a worker per
  core or many child processes can use them up: SSH to the lease then fails
  with `fork/exec /bin/bash: resource temporarily unavailable` while memory
  is fine, and the lease may then neither release nor restart cleanly. Cap
  the build's parallelism. A stage or Preview build runs in a container of
  its own, which holds 300 on Ubuntu, 2000 on Alpine: cap it in that setup's
  `build.envVariables` too (`CARGO_BUILD_JOBS: 4` for Rust, `GOMAXPROCS: 4`
  for Go, any tool that starts a job per core by its own setting).
- A lease that stops answering is reported to the person at once, never
  waited on or polled in a loop: `zerops_lease action=status` marks it
  `notAnswering` with why — at its process limit nothing new starts in it
  until what fills it ends.
- A container answers SSH from the zcp service only when the pool's
  `sshIsolation` admits it.
- A dev server runs under the supervisor, `zcp-devsup`, which Zerops provides
  in every container: set `run.start: zcp-devsup run` and install nothing. A
  reused container starts clean — only the image survives its reset — and `run.start` never runs in it again, so
  `zerops_lease` and `zerops_dev_server` start the supervisor in a lease
  themselves.
- A per-port subdomain routes only to containers listening on that port. A
  container's `ZEROPS_StableNumber` starts at 1, so the preview ports
  `previewPortBase + 1` through `previewPortBase + maxContainers` must be
  declared in `run.ports` with `httpSupport: true`.
- The orchestrator answers only inside the project.
- A full pool refuses an acquire, queueing nothing, until a lease
  is released. A pool holds at most ten
  containers — a higher `maxContainers` is capped at ten.
- A lease you will come back to can be parked instead of released:
  `zerops_lease action=park lease="<alias>"` stops its container and keeps
  `/var/www` and `$HOME` (an Ubuntu base empties `/tmp` at every start);
  nothing reaches it, and it still counts
  toward the pool's ten, until `action=unpark` starts it again.
- In a Mate zcp releases a change's leases itself, once the person has
  accepted it and it built, or it is merged or dropped. An acquire that
  finds a pool full releases the copies of the change idle longest there,
  when nobody used them for a day and no release would lose work. Status
  and a full pool's refusal list every lease this zcp service holds, other
  conversations' too: ask the person before releasing one this
  conversation did not take.
- Lowering the pool's `maxContainers` below the containers it holds deletes
  the highest-numbered ones, leased ones included, each with its `/var/www`.
- Never set `envIsolation: none` on the pool: every service of the project
  would get its `ADMIN_TOKEN` and `API_TOKEN`. A service that needs the
  pool's token references it under another name — this zcp service as
  `<pool>_LEASE_TOKEN: ${<pool>_API_TOKEN}`, which zcp writes when it
  creates the pool and, in a Mate, at each of its starts. A variable named
  `<pool>_API_TOKEN` holding `${<pool>_API_TOKEN}` stays the literal text,
  as does any reference to a pool never deployed until its first deploy.
- A container answers from anywhere in the project on every port it listens
  on, at `node-id-<n>.runtime.<pool>.zerops`; `run.ports` governs only the
  public subdomain.
- Code in a leased container reads the project's Shared vault values and the
  pool's own; in a project with `envIsolation: none` it also reads every
  other service's values as `<host>_KEY`, the zcp service's `ZCP_API_KEY`
  included. Run there only code you would trust with them —
  `zerops_knowledge uri="zerops://themes/pools-and-box"`, section "Untrusted code".

The pool's import stanza, setup shape — a workspace monorepo's dependencies
included — and a declaration several parts share:
`zerops_knowledge uri="zerops://themes/pools-and-box"`, section "A part's dev pool".

---

=== develop-strategy-review ===
### DECISION — pick a close-mode now (auto-close stays BLOCKED until set)

Close-mode is `unset` on the listed services — auto-close stays blocked no matter how much you deploy + verify. Set it per in-scope service; it can precede the first deploy. This is the one call that unblocks auto-close:

```
zerops_workflow action="close-mode" closeMode={"partdev":"auto"}
```

Swap `auto` for the close-mode you want:

- `auto` — agent runs `zerops_deploy` directly via zcli; auto-close fires once scope-services are green. Fast for tight iteration.
- `manual` — **you** drive every deploy; ZCP records evidence, never deploys, auto-close stays open until you call `action="close"`.

Delivery is a SEPARATE dimension: close-mode only owns the auto-close gate + iteration cadence, not how you deliver.

close-mode does NOT change what `action="close"` does (always session-teardown) — it selects the per-mode iteration guidance and drives the auto-close gate.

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

=== develop-dev-server-triage ===
### Dev-server state triage

Before deploying, verifying, or iterating on a runtime service, run
the triage rather than blind-starting a process.

**Step 1 — Determine the expectation** from `runtimeClass` + `mode`
in the envelope:

Only `runtimeClass: dynamic` + `mode: dev` needs a manual dev-server
action — its idle runtime container (`run.start: zsc noop --silent`) waits
for `zerops_dev_server action=start hostname="<dev>"`. Implicit-webserver, static, and
dynamic + simple/stage are platform-owned post-deploy; triage ends there.

**Step 2 — Check current state** for dev-mode dynamic:

```
# container env
zerops_dev_server action=status hostname="partdev" port={port} healthPath="{path}"

# local env — runs on your machine
Bash command="curl -s -o /dev/null -w '%{http_code}' --max-time 2 http://localhost:{port}{path}"
```

Read the response:

- `running: true` with HTTP 2xx/3xx/4xx `healthStatus` → proceed to
  `zerops_verify`.
- `running: false` with `reason: health_probe_connection_refused` →
  start (step 3).
- `running: true` with `healthStatus: 5xx` → server runs but is
  broken; read logs and response body; do NOT restart (does not
  fix bugs). Edit code, then iterate per the mode-specific cadence
  (dev: edit + dev-server reload; simple/standard/local: redeploy).

For workers with no HTTP surface (`port=0`, `healthPath=""`), skip
HTTP status; call `zerops_logs` to confirm consumption.

**Step 3 — Act on the delta.**

```
# container env
zerops_dev_server action=start hostname="partdev" command="{start-command}" port={port} healthPath="{path}"

# local env
Bash run_in_background=true command="{start-command}"
```

A redeploy replaces the runtime container: its supervisor starts your dev
servers again right after it — read the deploy response's `devServer`
before `zerops_verify`; start one only when it did not come back.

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

=== develop-checklist-dev-mode ===
### Checklist (dev-mode dynamic-runtime services)

Applies to **dynamic runtimes only** (Node, Bun, Deno, Go, Rust, Python,
Ruby, Java, .NET — anything with a long-running app process under
manual control). For implicit-webserver runtimes (`php-apache`,
`php-nginx`) the implicit-webserver guidance fires instead; for static
runtimes the web server auto-starts and this checklist does not apply.

- Dev setup block in `zerops.yaml`: **`run.start: zsc noop --silent`**
  (a no-op keepalive), **no** `healthCheck`. You start the real dev
  process yourself via `zerops_dev_server action=start hostname="<dev>"`; its supervisor
  starts it again after later redeploys and restarts, until `action=stop`.
- Stage setup block (if a dev+stage pair exists): real `start:`
  command **plus** a `healthCheck`. Stage auto-starts on deploy and
  Zerops probes it on its configured interval.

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

Don't hand-roll `ssh partdev "cmd &"`: the SSH session ends with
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

=== develop-dev-server-reason-codes ===
### `reason` values (DevServerResult)

When `zerops_dev_server` actions fail, the response's `reason` field
classifies the failure so you don't need a follow-up call to
diagnose. Dispatch table:

| `reason` | Meaning | Action |
|---|---|---|
| `health_probe_connection_refused` | The server started but nothing is listening on `port`. | Check that your app binds to `0.0.0.0` (not `localhost`), that `port` matches `run.ports[0].port`, and that your start command actually starts a server. Read `logTail` for crash output. |
| `health_probe_http_<code>` | Server runs but returned `<code>` (e.g. 500, 404). | Do NOT restart — it does not fix bugs. Read `logTail` + response body, edit code, deploy. |
| `crashed` | The server's process ended on its own; it stays down until started again. | Read `logTail` and the exit in `message`, fix the cause, `action=start`. |
| `port_in_use` | Something outside the dev server holds its port. | Find and stop that process (often a server started by hand outside `zerops_dev_server`), then `action=start`. |
| `stopped` | The server was stopped (or is declared to start only on request). | `action=start` when you need it. |

Observable always: `running` (bool), `healthStatus` (HTTP status
when `port` set, 0 otherwise), `startMillis` (time from start to
healthy), `logTail` (last log lines). Use these to confirm state
without a second tool call.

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

=== develop-delivery-setup ===
To deliver via git push, run `zerops_workflow action="git-push-setup"` (then `zerops_deploy strategy="git-push"`); CI wiring is `action="build-integration"`. Both work under either close-mode and do not change who owns the close decision.

---

=== develop-mode-expansion ===
### Mode expansion — add a stage pair

This atom fires once per in-scope `mode: dev` or `mode: simple` (single-slot) service — for each, expanding to **standard** adds a stage sibling without touching the existing service. Expansion is an infrastructure change — it runs through the bootstrap workflow, not develop. Repeat the procedure below per service when multiple in-scope services need stage pairs.

```
zerops_workflow action="start" workflow="bootstrap"
  intent="expand partdev to standard — add stage"
```

Submit a plan that flags the existing runtime and names the new
stage hostname:

```json
{
  "runtime": {
    "devHostname": "partdev",
    "type": "<same type as current service>",
    "isExisting": true,
    "bootstrapMode": "standard",
    "stageHostname": "<new-stage-hostname>"
  },
  "dependencies": [
    { "hostname": "<existing dep>", "type": "<dep type>", "resolution": "EXISTS" }
  ]
}
```

Bootstrap leaves the existing service's code and runtime container untouched,
creates the new stage service via `zerops_import`, and at close the
envelope shows both snapshots:

- the original (now `mode: standard` with its `stages[]`,
  `bootstrapped: true`, `deployed: true`, strategy intact);
- the new stage (`mode: stage`, `bootstrapped: true`,
  `deployed: false`).

After close, run a dev→stage cross-deploy to verify the pair
end-to-end.
