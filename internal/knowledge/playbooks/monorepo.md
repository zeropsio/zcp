---
description: Procedural playbook for repos with more than one deployable part (pnpm/turbo workspaces, polyglot repos, docker-compose, SPA + API) — detect parts, give every part its own dev pool and its own stage on one repository, write one setup per part.
---

# Monorepo — several parts in one repo

Applies only when the repo holds more than one deployable part. A repo with one
deployable app follows the ordinary develop flow unchanged — stop reading here.

## 1. Detect the parts

Parts are the setups in the repo's `zerops.yaml`. The file is the only truth once
it exists: when it already has several setups, take them as the parts and do not
re-detect.

Without a `zerops.yaml`, read the repo for these signals:

| Signal | Reading |
|---|---|
| `pnpm-workspace.yaml`, `workspaces` in `package.json`, `nx.json`, `turbo.json` | JS workspace — parts are the packages with a start script (`apps/*`) |
| `package.json` packages without a start script | libraries, not parts |
| `go.mod`, `pyproject.toml`, `requirements.txt` in a subfolder | one more part in that language |
| several `Dockerfile`s | one part per Dockerfile |
| `docker-compose.yml` | see §6 |
| one `package.json` with a bundler (vite) and a server | one part — SPA and API in one folder are one app; ask only if the person wants the web as a separate static service |

Propose the parts to the person once, in one sentence ("I found web, api and
packages/shared (a library). Deploy web and api as two parts?"), then write one
setup per part plus a `dev` setup in the single root `zerops.yaml`. The `dev`
setup stays minimal — base, system packages in `run.prepareCommands`, ports —
and installs no dependencies: they are installed in the running dev service
the way the repo's docs install them.

## 2. Every part gets its own dev pool and its own stage

Every part gets a dev environment and a stage of its own, all on one repository:
the part's dev environment is a Swarm dev pool — each branch leases one container
of it — and its stage builds the part's setup. Nothing shares a container. One dev
service serving several parts is never where the repo ends up, and neither is a dev
service per part: each holds a full checkout, and in a Mate each pair asks HQ for a
repository of its own, which splits one repo into several — zcp refuses that split.

1. **In a Mate**, plan each part as a runtime of its own —
   `devHostname="<part>pool"`, `stageHostname="<part>stage"`, `<part>` the part's
   setup name in `zerops.yaml` — all naming the one repository they share
   (`repository="<name>"`). Completing discover creates every pool and stage from
   that repository. When its `main` holds code without the pools' setups, discover
   writes them on this conversation's Draft — the branch of the lease it holds, or
   with no lease the Mate's default change, whose branch its answer names to acquire —
   with the parts' entries in the recipe repository, and creates each new part's pool
   alone, built from that branch: its stage comes when the Draft merges. Its stage setups
   deploy a placeholder page, never the checkout: write each part's build there. A dev service is
   never planned in a Mate; one a project already has moves onto pools with
   `zerops_workflow workflow="pool-migrate" service="<dev>"`.
2. **Outside a Mate**, give each part its own dev pool beside its stage. The pool's
   import stanza, its setup and a declaration several parts share:
   `zerops_knowledge uri="zerops://themes/pools-and-box"`, section "A part's dev pool".
3. A dev service that still serves several parts — set up before this rule, or not
   migrated yet — keeps working until pool-migrate moves it. All its runtimes share
   its container (a second runtime comes from `sudo zsc install <runtime>` on
   Ubuntu, `sudo apk add <package>` on Alpine), and each part's dev server runs under
   its own name in it. A part you add gets its dev server in the same step as its
   setup. Worked example — `appdev` runs the `web` part and the repo gains a `worker`
   part (no port): after adding the `worker` setup to `zerops.yaml`, start the worker
   on the dev service:

   ```
   zerops_dev_server action=start hostname="appdev" name="worker" command="bun worker.ts" noHttpProbe=true
   ```

   The first start declares it in `.zcp/dev-servers.json` beside the running one:

   ```json
   {"version": 1, "servers": [{"name": "web", "port": 3000, "command": "bun index.ts"}, {"name": "worker", "command": "bun worker.ts"}]}
   ```

   Commit the declaration with the setup.
   `zerops_dev_server action=status hostname="appdev"` then lists both servers. Deploying the part's stage
   (`workerstage`) never runs it on `appdev`. Then
   `zerops_workflow workflow="pool-migrate" service="appdev"` moves both parts onto dev
   pools of their own.
   zcp no longer sets up a shared code volume — one Local Storage volume several
   dev services mount for the repository. A project that already keeps its
   repository on one keeps working, and
   `zerops_workflow workflow="pool-migrate" service="<dev>"` moves it onto one
   dev pool per part.
4. More people on the repo means more Mates, never more dev services.

## 3. Write the setups

- One `build` per part. Build always receives the whole repo; narrow it with the
  package-manager filter and `deployFiles`.
- Put shared settings in a `base` setup and let the others `extends` it. `extends`
  replaces lists whole (`buildCommands`, `deployFiles`, ports) and merges maps, so
  repeat a list in the child when it differs.
- Every setup needs a `run` section, including static parts.
- Every setup that Stage or production builds keeps `cache: true` in its `build`, or a
  list of paths to cache. Keep the line when you replace the placeholder's build: without
  it a release can cut off the whole production project for a few seconds.
- pnpm is not in the base image: install it in `build.prepareCommands`. The
  Ubuntu Node run image ships it through Corepack: never `npm i -g pnpm` in
  `run.prepareCommands` or over SSH — it fails with `EEXIST`.
- pnpm `node_modules` are symlinks into the repo root, so a part that deploys
  `node_modules` ships the root `node_modules` and the shared packages too.
- A heavy build: `zsc scale cpu max 10m` in the build commands, then
  `zsc scale cpu auto`; a build killed out of memory (`next build`) also
  takes `zsc scale ram max 10m`.

## 3a. Stages in the bootstrap plan

Outside a Mate, a plan for a repo with several parts names every stage with its setup: put
`"stages": [{"hostname": "webstage", "setupName": "web"}, {"hostname": "apistage", "setupName": "api"}]`
inside `runtime` instead of `stageHostname`, and use one spelling, never both. The dev
service and all its stages are then one pair on one repository — the pair pool-migrate
starts from (§2); a stage left out of `stages` becomes a standalone `simple` service.

When a part is added to a repo that already has setups, nothing is renamed.
An existing setup and its stage keep their names; only the new part gets a new
setup. Never rename a `setup:` the repo already has — its stage deploys under that
name. A repo whose `appstage` deploys `setup: prod` gains a `worker` part as
`"stages": [{"hostname": "appstage", "setupName": "prod"}, {"hostname": "workerstage", "setupName": "worker"}]`.

## 4. Dev servers

- A repo that documents its own dev command runs that command as it stands, with its
  own watcher, ports and host setting; the watcher rule below is for a command you
  write. Never put your own proxy in front of a dev server that listens on loopback.
- Vite rejects unknown hosts: use the repo's own allowed-hosts setting when it has one;
  in an app you write, set `server.allowedHosts` in `vite.config` to accept the
  service subdomain.
- Watch, ignore and heavy servers that do not autostart:
  `zerops_knowledge uri="zerops://themes/dev-servers"`.
- Stop a dev server by its process group, never by a name match — `pkill -f <name>`
  kills sibling parts.
- A static service cannot proxy requests to the API.
- A dev server serving very many unbundled modules (a large Vite app) can stall
  in a browser over the subdomain while curl loads every module: open it in the
  repo's bundled or preview mode.

## 5. Cross-part URLs

A part never hardcodes another part's URL, in its code or in zerops.yaml. One
zerops.yaml serves every environment, and a part runs as `apistage` here and as
`api` in Stage and production. Keep each address in a variable of the service or
the project (`zerops_env`), written with this project's names — `http://apistage:9000`
inside; from a browser, the subdomain address `zerops_discover` shows for it with
this project's part written as `${zeropsSubdomainHost}`
(`https://apistage-${zeropsSubdomainHost}-9000.` and the domain as shown) — and
read that variable at build or run time. How each environment gets
its own value is the application playbook's rule
(`zerops_knowledge uri="zerops://playbooks/mate-application"`, §2). A
`${<service>_zeropsSubdomain}` reference in a project variable resolves only in a
container started after that service was deployed; one started earlier reads it
literally until it restarts. The `${zeropsSubdomainHost}` form has no such order.

A queue, a cache or a bucket is one service this project's Drafts and main's
preview share. Key what one side writes for the other by a variable each service
sets for itself — `QUEUE_PREFIX=draft` on the pools, `QUEUE_PREFIX=stage` on the
stages — and put it in front of every subject, consumer group, key prefix or path,
so a Draft's worker never takes main's preview's jobs. Two Drafts still share the
`draft` prefix; say so when two are open at once.

## 6. docker-compose

Convert compose services to native parts: app services become runtime setups,
databases and caches become managed services. Keep a compose service as a Docker
service only when its image already exists in a registry and the person wants
Docker — say so and ask once.
