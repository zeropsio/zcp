# Pools and Box — Swarm pools, a part's dev pool, Zerops Box

Read this when an app needs a Swarm pool or a Zerops Box. Either is infrastructure the app uses — never the app's own runtime, and neither is a managed database. Code the app's users send runs in a Box sandbox, never in the app's container: *Running code the app's users send* below.

## Swarm pool

A pool is a service of containers that an app or zcp leases through an HTTP API. The docs describe all of it: creating and sizing a pool (`zerops_knowledge uri="zerops://docs/swarm/how-to/create"`), its address, tokens and SSH (`zerops_knowledge uri="zerops://docs/swarm/how-to/connect"`), leases, exec, resets and errors (`zerops_knowledge uri="zerops://docs/swarm/how-to/use"`), and its image (`zerops_knowledge uri="zerops://docs/swarm/how-to/deploy"`). On top of them:

- **Minimum**: import a pool with `minContainers: 0`, since a container Zerops creates for the minimum cannot be reset. Create warm ones with `POST /container`.
- **SSH**: by default, no service reaches a pool container over SSH. To admit one, set `sshIsolation` on the pool. A dev pool admits the zcp service, see *A part's dev pool* below.
- **Image**: deploy the pool with `zerops_deploy sourceService="<a container with the code>" targetService="<pool>" setup="<its setup>"`, or without `sourceService` from a local checkout. It gives no container before its first deploy, unless it was imported with `startWithoutCode: true`.
- **Token**: an app takes it by reference, `POOL_TOKEN: ${<pool>_API_TOKEN}`, and never as a copied value. Don't name the variable `<pool>_API_TOKEN`: it would stay the literal text, and so would every other reference to that name in the service. The reference resolves once the pool has been deployed, for processes started after that.
- **Isolation**: never set `envIsolation: none` on a pool. Every service of the project would get its `API_TOKEN` and `ADMIN_TOKEN`.
- **Clean containers**: only a command run through the API marks a container dirty, files written over SSH don't. Release with `reset=true`, or the next holder finds them. A lease that expires frees its container without a reset.
- **After a reset**: what `run.prepareCommands` wrote is back, `/var/www` included. `run.initCommands` run again and `run.start` doesn't.
- **Lowering `maxContainers`** below the number of containers deletes the ones with the highest numbers, leased ones too.
- **A changed variable of the pool** reaches the processes that its containers start afterwards, without a restart.
- **Address**: a container answers on `node-id-<n>.runtime.<pool>.zerops` on every port it listens on, from anywhere in the project. `run.ports` is only for the public subdomain.

## A part's dev pool

A part's dev environment may be a pool: each branch gets one leased container (`zerops_lease`), and `zerops_dev_server`, `zerops_deploy` and `zerops_verify` take the lease alias `<pool>-<number>` as the hostname.

**Import**:

```yaml
services:
  - hostname: devpool
    type: swarm@1
    minContainers: 0
    maxContainers: <1-10>
    enableSubdomainAccess: true
    verticalAutoscaling:
      minRam: 0.5
    sshIsolation: "vpn service@<zcp hostname>"
```

- `minContainers: 0`: a container the platform creates for the minimum has no primary snapshot and cannot be reset, so releasing its lease deletes it, and it never counts as the pool's warm container. The pool keeps a warm container through the orchestrator instead (**Warm container** below).
- `enableSubdomainAccess: true`: each lease's preview is the pool's subdomain on the lease's preview port, and it answers 502 until the pool's subdomain access is on.
- `minRam`: 0.5 GB is the least a container pool runs with: zcp imports a pool with it and raises a lower one to it before the pool makes a container, which would otherwise be killed for memory as it is born; a higher one stays. In a Mate, a part's new pool takes the vertical scale of the project's part pool with the most memory, and the 0.5 GB only where the project has no other pool. A lease's dev servers and every check you run in it (a typecheck, tests, a build) share the container's RAM, and a Node dev server gets a heap of 75 % of the pool's max RAM unless its `NODE_OPTIONS` sets a size, so size `minRam` for the dev server plus the heaviest check run beside it where that is more (`zerops_scale`), and run heavy checks one at a time and single-threaded where the tool offers it (TypeScript 7's `tsc --singleThreaded`, a test runner's single-worker mode). A check killed for memory ends its SSH call with exit 255 and no output, while the dev server can run on.
- `sshIsolation`: a pool container answers SSH from the zcp service only when the pool admits it.
- `GIT_TOKEN` is a secret the user owns, so it isn't in the import. Ask for it after the import, with `zerops_env action="request" serviceHostname="<pool>" key="GIT_TOKEN"`. Acquire clones with the pool's own `GIT_TOKEN`.
- The service env reaches the pool's containers.
- zcp calls the orchestrator with the pool's `API_TOKEN`. The zcp service takes it by reference under a different name, `<pool>_LEASE_TOKEN: ${<pool>_API_TOKEN}` in its env, which zcp writes when it imports the pool and, in a Mate, at each of its starts; a Mate reads it from its live env alone. The reference resolves once the pool has been deployed, so no lease works before the pool's first image: that image is an ordinary deploy from a container holding the repository's `main` — a new Mate's `zerops_standup` deploys it from the part's stage, `zerops_deploy sourceService="<that container>" targetService="<pool>" setup="<its setup>"` otherwise.

**zerops.yml setup**:

```yaml
zerops:
  - setup: devpool
    build:
      base: <language base>
      addToRunPrepare:
        - <every file the dependency install reads: the manifest and its lockfile — in a workspace monorepo, every member's manifest and the workspace definition too>
    run:
      base: <language base>
      ports:
        - port: <previewPortBase + 1>
          httpSupport: true
        # ... one entry per preview port, up to previewPortBase + maxContainers
      prepareCommands:
        - <copy them into /var/www, keeping their paths, and install the dependencies there>
      start: zcp-devsup run
```

- Preview ports: with `previewPortBase` in `.zcp/dev-servers.json`, a lease answers on `previewPortBase + ZEROPS_StableNumber`. A per-port subdomain routes only to containers listening on that port, and a container's `ZEROPS_StableNumber` starts at 1, so every port from `previewPortBase + 1` to `previewPortBase + maxContainers` is declared in `run.ports` with `httpSupport: true`.
- Dependencies: bake them into `/var/www` in `run.prepareCommands`. `run.prepareCommands` see only what `build.addToRunPrepare` copies — never the repository — so list there every file the install reads; the image rebuilds when one of them changes. They survive a reset, and the checkout keeps them (ignored files stay). Where a branch's lockfile differs, acquire installs from the one nearest each of the pool's servers (npm, pnpm, yarn, bun, Composer) after the checkout, before the supervisor starts the declared servers, and reports it as `prepare` — a failed one leaves the lease held. A repository that needs another command (Python, Ruby, a build step) declares it as `prepare` in `.zcp/dev-servers.json` (e.g. `"prepare": "uv sync --frozen"`); acquire then runs that alone, in `/var/www`.
- Workspace monorepo (a package manager's workspace — pnpm, yarn, npm and the like): the install resolves every member, so `build.addToRunPrepare` lists every member's manifest (each `package.json` under the workspace's folders), the workspace definition (`pnpm-workspace.yaml`, or the root `package.json` whose `workspaces` lists the members), the lockfile (`pnpm-lock.yaml`, `yarn.lock`, `package-lock.json`) and any patch directory the lockfile references (`patches/`). A build command can gather them from the full tree into one folder that `addToRunPrepare` lists; `run.prepareCommands` copy them into `/var/www` keeping their paths and install the whole workspace from the lockfile (`pnpm install --frozen-lockfile`), so the installed tree matches the lockfile: a package manager that checks the tree before it runs a script (pnpm 11) reads a filtered install as stale — a `--filter "<pkg>..."` that keeps the part's whole closure included — and a later `pnpm run` or `pnpm exec` in a lease starts a full install first, heavy enough to run the lease out of memory. An image kept filtered calls the part's tools by path (`./node_modules/.bin/<tool>`), never through the package manager, and declares the same filtered install as `prepare`: without one an acquire installs the whole workspace. And a part's checks can reach beyond its own package closure: a test or a typecheck that imports another member's sources needs that member's dependencies baked too, or the errors of the missing packages bury the change's own.
- Thread limit: a build container and `run.prepareCommands` allow 300 processes and threads together on `os: ubuntu`, 2000 on Alpine, with 8 GB of memory. A tool that starts one job per core it sees passes 300: threads fail with `Resource temporarily unavailable`, `os error 11`, `WouldBlock` or `failed to spawn helper thread`, which is this limit and never a fault of the compiler or linker. Cap it at four, in `build.envVariables` for a build command and in front of the command in `run.prepareCommands`: `CARGO_BUILD_JOBS=4` (Rust), `MAKEFLAGS=-j4` (make, native modules), `CMAKE_BUILD_PARALLEL_LEVEL=4`, `GOMAXPROCS=4` (Go), `ELIXIR_ERL_OPTIONS="+S 4:4 +SDcpu 2:2 +A 4"` (Elixir, whose VM fails with `Failed to create dirty cpu scheduler thread …, error = 11`, and the deploy with `PREPARING_RUNTIME_FAILED`); another tool by its own jobs or workers option.
- Compiled packages: a language that compiles its dependencies (Rust, Elixir, C++) keeps them between builds in `build.cache` (Rust: `CARGO_HOME: ./.cargo` in `build.envVariables`, then `.cargo/registry` and `target`), and between Drafts in the pool's image: `run.prepareCommands` compile the dependencies alone into `/var/www` (Rust: `Cargo.toml` and `Cargo.lock` in `build.addToRunPrepare`, a `src/main.rs` of `fn main() {}`, `cargo build`), so a new development copy compiles only the app.
- Supervisor: Zerops provides `zcp-devsup` in every container, so the setup installs nothing and carries `start: zcp-devsup run`. `run.start` runs only in a container the pool just created — never again after a reset — so acquire and `zerops_dev_server` start the supervisor in a lease themselves. A dev service's setup carries the same `start` (see `zerops_knowledge uri="zerops://themes/dev-servers"`).
- A deploy of the pool changes only containers created after it; existing containers, leased or free, keep their version until `zerops_lease action=rollout pool="<pool>"` replaces the free outdated ones. A lease is skipped and keeps its version until it is released and the pool is rolled out again.

**Several parts, one branch**: when a change edits and runs code in several parts, each its own dev pool, the branch holds one lease per such part. A part it only calls stays unleased; the branch's servers reach that part's stage, which runs what was last deployed to it. In a Mate, a part whose values point at a part the change edits is a caller: zcp leases it on the same branch itself, so the change runs whole.

- Acquire: `zerops_lease action=acquire pools=["apipool","webpool"] branch="<branch>"` checks every pool, the branch and one repository before it takes any container, then leases one per pool at once, all or none — a failure hands back every container the call took. A branch new to origin is cut from one `main` commit for every part. A pool the branch already holds answers with that lease and `reused: true` (one lease per repository, branch and pool: another conversation on the branch shares it). A part added later joins with `pool="<pool>"` and the same branch. Each lease the acquire took carries `devServers` — each server's `status`, `running` or `starting` while it still compiles, and the preview server's `url` — and `reaches`, each part its servers' values reach and where; check a `starting` one with `zerops_dev_server action=status hostname="<alias>" name="<server>"`.
- Wiring: a call from one part to another is a value of the calling part that points at the called part — the called part's stage hostname (`apistage`, `http://apistage:8080`, `${apistage_hostname}`), never its pool's, or its stage's public address (`https://apistage-${zeropsSubdomainHost}-8080.<domain>`) for code that runs in the browser — declared in `run.envVariables` (or `build.envVariables`) of the calling part's pool setup. Never in the pool's service variables, which stay with that project's pool (another Mate of the application can build its pool without them), and never in the stage setup: production builds that setup too, and no stage hostname runs there. The stage's own call is wiring of its environment: a service variable of the calling part's stage (`zerops_env action=set serviceHostname="webstage" variables=["API_URL=http://apistage:8080"]`; in a Mate, a stage your change adds, created only by its merge, gets it from the pool setup by itself), which a change's previews get wired to the change's version of each part. A part's database value is built from the database's own references in its pool setup; the stage setup carries it too only where the database has the same hostname in every environment that setup builds. A value a branch adds to its pool setup reaches that branch's lease at its next `zerops_dev_server` start or restart and in every `zcp run`; the pool's other containers hold the values of its last deploy, so once the change is on `main`, deploy the pool from `main` and roll it out. Each entry of `.zcp/dev-servers.json` names its part's pool as `service`:

```yaml
zerops:
  - setup: webpool
    run:
      envVariables:
        API_URL: http://apistage:8080
  - setup: apipool
    run:
      envVariables:
        DATABASE_URL: postgresql://${db_user}:${db_password}@${db_hostname}:${db_port}/${db_dbName}
```

```json
{
  "version": 1,
  "servers": [
    { "name": "api", "port": 8080, "command": "<the api's dev command, listening on 0.0.0.0:8080>", "cwd": "apps/api", "service": "apipool" },
    { "name": "web", "port": 3000, "command": "<the web's dev command>", "cwd": "apps/web", "service": "webpool" }
  ]
}
```

- Every server started in a lease runs with each such value pointing at a part the branch leases wired to that lease: the stage hostname to the lease's container hostname (`node-id-<n>.runtime.<pool>.zerops`, its own for its own part), the stage's port beside it to the port of the lease's Preview server, the public address to the lease's preview URL (`https://`) — resolved again whenever a lease of the branch joins or leaves; the port follows the container, so never copy it by hand. A container hostname serves server-side calls (a dev proxy, server rendering); a browser reaches a part only at its public address. A value pointing at a part the branch holds no lease on, or one that also reads a key only the platform resolves (a secret, a port), keeps the container's own value. The start result's `reaches` names, per variable `set`, the part it reaches and where — never the value — and each `leftToContainerEnv`, its message saying why. A join or leave of the branch restarts the servers whose wired values changed. The pool's `zcp-devsup` must be new enough to take the values: on an older one a start that would set one is refused, naming the way to a newer one.
- A server a sibling calls listens on `0.0.0.0`: the preview reaches a loopback-only server, a sibling does not.
- `service`: a lease runs the entries naming its pool and those naming none, so an entry without `service` runs in every part's lease. When the pool declares no Preview server, its lease's first `zerops_dev_server` start adds one naming the pool; once a Preview server is declared, another undeclared server stays runtime state in that one container. `port` and `preview: true` stay unique across the whole file.
- Sync: commit in one lease, then `zerops_lease action=sync lease="<alias>"` pushes the branch and fast-forwards every other lease of it. It never forces, and refuses a lease of `main`, uncommitted or untracked files in the source, and a push origin rejects — when origin moved on, integrate `origin/<branch>` there and sync again. Each other lease answers `up-to-date` or `fast-forwarded`; `has-own-commits`, `local-changes-in-the-way`, `on-another-branch`, `unreachable` and `failed` leave it as it was, with a note — so sync before you commit in another lease. A fast-forwarded lease lists in `unwatchedServers` only its runtime entries (`ctl run`), which serve the old code until restarted; a declared server reloads by itself — through its `watch`, or its command's own watcher — so a sync never names one. A lease whose `.zcp/dev-servers.json` changed has its supervisor reload it (`reloaded`).
- Release: `zerops_lease action=release branch="<branch>"` (with `repo` when the branch is leased for several repositories) reads every lease's unsaved work first; any found refuses them all, naming each lease's files and commits and one mark for them; once the person agreed to lose them, `force=true discard="<mark>"` releases every lease. A lease the orchestrator would not release stays held with an `error`; the same call without `force` finishes the branch.
- Rewire: an acquire or release that adds or removes a lease of the branch hands every other lease the recomputed values (a release, before its container goes), and their supervisors restart the servers running under the old ones (`rewired`); a lease it cannot reach is a note naming `zerops_dev_server action=restart hostname="<alias>" name="<server>"`. A lease that ends outside zcp is not chased: status marks a lease still wired to its container `wiring: "stale"`, with the restart that fixes it.

**Warm container**: each pool keeps one warm container — free, running, reset, on the pool's current version — that an acquire takes at once, where a create takes about 16 s on a container pool and minutes on a VM pool.

- Release: once its check for unsaved work passes, a release keeps its container as the pool's warm one, reset, when the pool has none besides it and the container runs the pool's current version; otherwise it removes the container with its own lease. The result says which — "kept as the pool's warm container", or removed and why (the pool already had its warm container, the container ran an outdated version, or the pool is full). A removal the platform refuses falls back to the reset and is named.
- Full pool: in a pool that serves an HTTP port and holds its maximum — a container being removed or stuck in a failed state counts — a release removes its container rather than keep it warm. A reset takes the container off the pool's subdomain routes, and with no room to create a container nothing puts it back, so the next lease on it would answer 502. The pool's next acquire creates a container instead (a cold start of about 16 s on a container pool, minutes on a VM pool), whose preview answers; the pool has no warm container while it is full, and status's `warm.last` says so.
- Top-up: once a pool can serve, and after every acquire and release, zcp creates what the pool lacks through the orchestrator's `POST /container`, in the background and within `maxContainers` — never through `minContainers`, whose containers cannot be reset and never count as warm.
- Status: `zerops_lease action=status` reports each pool's `warm` — `target`, `ready` (absent with a note when it could not be counted), `preparing` and `last`, what the last top-up did, a failed or full one included.
- Clone: the warm container already holds the pool's repository — the one its last lease checked out — at `main`, cloned by zcp after it creates or keeps the warm container, so an acquire on it only fetches and checks out what its branch changes (z3-sized repository: 3–5 s instead of 9–10 s). An acquire that comes while that clone still runs waits for it; a clone of another repository, or one that did not finish, is removed and the checkout starts clean. The pool image needs `git`, `flock` and `setsid` (Ubuntu bases have them). `zerops_lease action=status` reports the last clone as `warm.clone`.
- An acquire that comes while a container is being created can be refused `containers-preparing`; zcp retries it for up to a minute (on a VM pool, to the acquire's own deadline) and the lease's note names the wait. It waits as long for the place of a container a full pool is removing.

**Idleness**: `zerops_lease action=status` reads each held lease in one SSH call that changes nothing.

- `activity`: `lastChangeAt` is the checkout's last change — the newest of HEAD's last move (a commit, a checkout) and any modified or untracked file git does not ignore; a deleted tracked file or a rename does not move it. `previewLastConnAt` and `previewOpenConns` are the preview's last connection and the connections open now, from a `zcp-devsup` new enough to report them. `acquiredAt` is when the lease was taken.
- `unsaved`: the release's own check — uncommitted and untracked files and those git ignores that nothing writes again (`!! <path>`, counted in `ignored`), the first 20 of each and all counted, and commits on no remote branch with stashes (counted in `stashes`).
- A lease with no activity for 24 h — no change, no preview connection, no acquire — is marked `idle` with `since` (its last activity) and `next`: with nothing unsaved, `zerops_lease action=release lease="<alias>" branch="<branch>"`; with unsaved work, what it holds and how to keep it (commit and push, or park it), never `force`.
- A preview connection open now is in use, however long ago it opened, so that lease is never idle. A fact that could not be read — an older `zcp-devsup`, an unreachable container — leaves the lease unmarked, never idle.
- The leases of one branch across several pools are idle together or not at all, and `next` names the branch's release, or what each lease holds.
- A full pool's refusal lists the leases zcp holds the same way, oldest activity first, each with what a release would lose.

**Parking**: a lease you will come back to need not run meanwhile. `zerops_lease action=park lease="<alias>"` unmounts it, then stops its container and keeps it reserved with its `/var/www` and `$HOME` (an Ubuntu base empties `/tmp` at every start); every process ends, its dev servers and supervisor included. A stopped container still counts toward the pool's maximum.

- While parked, nothing answers on it: status lists it `parked` with `parkedAt`; `zerops_dev_server`, `zerops_deploy` and `zerops_verify` refuse it, naming the unpark; a sync from it is refused, and a sync from another lease of the branch skips it (`parked`). It keeps its hostname, so the branch's other leases stay wired to it and reach nothing there until it runs again.
- `zerops_lease action=unpark lease="<alias>"` starts the container, waits for SSH, mounts `/var/www/<alias>` and starts the supervisor when none runs, with the branch's wiring as it now stands; the declared servers start again.
- The platform routes the pool's subdomain to a container started again only once the pool's containers change, so the unpark replaces the pool's warm container (or creates it when the pool has none) and its preview answers again within seconds. In a full pool whose other containers are all held, its preview answers 502 until an acquire that creates a container or a release that removes one; the unpark's note says so.
- A release of a parked lease starts it first so its unsaved work can be read, and stops it again when the release is refused. One that does not start is refused with `discard` mark `unread`, which gives it up once the person agreed.
- Nothing parks a lease by itself: an idle lease with unsaved work is only offered the park.

**Releasing**: Nothing releases, stops or deletes a lease because it is idle, with one exception. In a Mate, an acquire that finds its pool full releases the copies of the change that is idle longest there, takes the place and says whose copies went. It takes only a change whose copies alone hold nothing but ignored files zcp saves first, and whose conversations took no turn for 24 h. Every other release is yours or a person's. Status and a full pool's refusal list every lease this zcp service holds, other conversations' included. So ask the person before releasing a lease this conversation did not take, and never force one to free a container. A release refuses while a copy alone holds anything, in any of its checkouts, and names it: uncommitted files, commits on no remote branch, stashes, and files git ignores that no install or build writes again (uploads, a SQLite file, a `.env` with a value of its own). In a Mate zcp first saves ignored files of up to 20 MB each and 200 MB together itself, and refuses only for the ignored ones it cannot save; the answer names the folder, which stands for up to fourteen days. To keep what the refusal names, commit and push. An ignored file that is generated: delete it, or name its path under `build.cache` in zerops.yaml, where every later copy then goes by itself. One a person put there never goes into git: copy it from the mount `/var/www/<alias>` to `/var/www/kept-files/<alias>/` on the zcp container, which outlives the copy and a restart but not a redeploy of zcp, then delete it in the copy and tell the person where it is. The values an app needs from an env file belong in `zerops_env`. To delete the work for good, tell the person what the refusal names, and once they agree repeat the release with `force=true` and the refusal's `discard` mark. Work that changed since is refused again with a new mark. Deleting, shrinking or replacing the pool names unsaved work the same way.

## Zerops Box

A Box (`ubuntu/zbox@1`, in beta) is a single VM that runs sandboxes as microVMs. It has no build, no deploy and no container counts. The docs describe the service (`zerops_knowledge uri="zerops://docs/zbox/workspace-service"`), its API, keys, limits and errors (`zerops_knowledge uri="zerops://docs/zbox/access"`), ports and network modes (`zerops_knowledge uri="zerops://docs/zbox/networking"`) and the life of a sandbox (`zerops_knowledge uri="zerops://docs/zbox/lifecycle"`). On top of them:

- **Region**: a Box exists only in a project in region prg1. `zerops_import` and a bootstrap plan refuse it anywhere else before they create anything.
- **Setup**: an imported Box starts with no base and no domain, so no sandbox can boot. `zerops_import` finishes the setup and answers one `boxSetup` block per Box. If a pull still ran, or subdomain access came later, run `zerops_box action=setup serviceHostname=<box>`. With `status: NEEDS_PERSON`, Zerops opens the setup only to a signed-in person: give them the steps from the block, which they do at box.zerops.io.
- **Sandbox URLs** need `enableSubdomainAccess: true` on the Box, or a domain of your own. Without them, sandboxes are reachable only from the project.
- **Restart**: a restart, a stop and every resize stop the VM. The Box first parks its running sandboxes with their memory, but has only 30 seconds for all of them. The rest come back `PARKED` without their memory, so park large ones yourself first. zcp never restarts a Box for a changed variable.
- **Variables** apply at once, except `ZBOX_WORKSPACE_API_KEY`: a new key works after `zerops_manage action=reload`, which keeps the sandboxes running. `ZBOX_WORKSPACE_VOLUME_KEY` cannot be changed, and no app needs it.

## Running code the app's users send

Code the app does not control — a playground's snippets, a grader's submissions, a notebook's cells, an agent's tool calls, plugins — runs in a Box sandbox, never inside the app's own container: namespaces, chroot or a subprocess there still share the container's kernel, its files and its project network. Each sandbox is its own microVM, reads none of the project's values unless they are named for it (*Untrusted code* below), and its network mode decides what it reaches. Import the Box (`ubuntu/zbox@1`) beside the runtime — in a bootstrap plan as a dependency of the runtime (`"resolution": "CREATE"`), or in its own `zerops_import`. It is never a runtime target, and it exists only in a project in region prg1. The whole API is in the Box's OpenAPI document, `http://<box>:8080/api/rest/swagger/openapi.yml`.

**Wiring**: the app's zerops.yaml names the API and the key by reference in `run.envVariables`, so the key reaches only the app's process — never copy its value:

```yaml
run:
  envVariables:
    BOX_API_URL: http://<box>:8080
    BOX_API_KEY: ${<box>_ZBOX_WORKSPACE_API_KEY}
```

Every call below goes to `$BOX_API_URL` with `Authorization: Bearer $BOX_API_KEY`; a wrong key answers `401 unauthorized`.

**Base**: a create names its base by digest. `GET /api/rest/base-list` answers `{"items": [...]}`: take the `digest` of the item named `default` whose `status` is `READY`. The name in place of the digest answers `404 baseNotFound`. Read it when the app starts rather than writing it into code: a base pulled again gets a new digest.

**Create**: `POST /api/rest/sandbox` with a new `Idempotency-Key` header and

```json
{"baseDigest": "<digest>", "networkMode": "AIRGAPPED", "integrations": [], "absoluteTtlSeconds": 600, "waitSeconds": 30}
```

A missing `Idempotency-Key` or `networkMode` answers `400`. `AIRGAPPED` gives the sandbox no network interface at all — the mode for strangers' code, and exec still works; `INTERNET` adds the internet and no project service. With `waitSeconds` the answer holds the finished operation and the sandbox: `operation.status` is `FINISHED`, `sandboxes[0].id` is the sandbox and `sandboxes[0].status` is `RUNNING`. A sandbox gets 1 vCPU and 512 MiB unless the body sets `cpus` and `memoryBytes` (a multiple of 16 MiB, at least 64 MiB). The same key with the same body replays the first answer; with another body it answers `409 idempotencyKeyConflict`.

**Exec**: `POST /api/rest/sandbox/{id}/exec` with

```json
{"command": ["python3", "-c", "<source>"], "timeoutSeconds": 10, "workingDir": "/workspace"}
```

`command` is argv, run with no shell (wrap pipes and redirects in `sh -c`), and there is no stdin — larger input goes in a file first (`PUT /api/rest/sandbox/{id}/file?path=<path>`, the bytes as the body). It runs as root, in `/` unless `workingDir` names another directory. The answer is `{"sessionId": "…", "exitCode": 0, "stdout": "42\n", "stderr": "", "timedOut": false, "stdoutTruncated": false, "stderrTruncated": false}`. A command past its `timeoutSeconds` is killed and keeps what it printed: `timedOut` is true and `exitCode` is null. A program that does not exist exits `127`. Each of `stdout` and `stderr` is cut at 4 MiB, with `stdoutTruncated` / `stderrTruncated` set. The timeout is 60 s by default and 10 min at most. The `default` base is Ubuntu with Python 3, Node.js, gcc and git; in any sandbox `uname -r` reads 6.18.53 and the hostname is the sandbox's id.

**Terminate**: `DELETE /api/rest/sandbox/{id}` with an `Idempotency-Key` answers its `TERMINATE` operation, which finishes within milliseconds: `GET /api/rest/operation/{id}?waitSeconds=30` returns it `FINISHED`, and the sandbox then reads `TERMINATED`. Terminate in a `finally`, and set `absoluteTtlSeconds` on the create for the sandbox that the app forgets anyway: without it, that one keeps running and holds its share of the Box.

**Per run**: for strangers' code, create one sandbox per run and terminate it afterwards — no file or process of one run reaches the next. From an app in the project a create took about 250 ms, an exec tens of milliseconds and a terminate about 10 ms: about 0.3 s a run. A Box as imported (2 CPUs, about 3.25 GiB for sandboxes) holds six default sandboxes at once; the next create answers `409 workspaceFull`, its `metadata` naming the `resource`, `requested` and `free` — tell the user to try again, or give each sandbox less `memoryBytes`.

**Duration**: the 60 s and 50 MiB caps of the Zerops edge apply only through the Box's public API URL. Inside the project, at `http://<box>:8080`, a request lasts as long as its exec: a 70 s exec answered after 70 s.

## Untrusted code

Every container of a project, a pool's included, gets the project's Shared vault values and its own service's, also without a line in zerops.yaml. In a project with `envIsolation: none` it also gets every other service's values as `<host>_KEY`, secrets included — a pool's `<pool>_API_TOKEN`, a database's password, the zcp service's `ZCP_API_KEY`. Code running in a pool container can read all of them. Where that code is not yours (an agent's experiments, users' submissions):

- Keep the project, and every service whose values the code must not read, on `envIsolation: service` (the default): it stops the `<host>_KEY` copies. A service set to `envIsolation: none` hands its values to every other container. Keep secrets out of the Shared vault, which reaches every container either way.
- Run code that must read none of the project's values in a Box sandbox: each sandbox is its own microVM and gets only the variables named for it with `--secret` (`--secrets all` hands it every variable the Box sees, project values included), never a `ZBOX_` one. Its default network mode, `PROJECT_INTERNET`, still reaches every project service, the database included: give untrusted code `INTERNET` or `AIRGAPPED` (a workspace policy's `allowedNetworkModes` enforces it), and hand it API credentials through the credentials proxy (an integration), which keeps the value out of the sandbox. A base built from a Dockerfile runs its `RUN` steps on the Box VM with the project network — build only Dockerfiles you trust.
