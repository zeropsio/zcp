---
id: develop-dev-pool-pitfalls
priority: 1
phases: [develop-active, develop-edit]
runtimes: [pool]
environments: [container]
multiService: aggregate
reference: mate
title: "A part's dev pool: its database, image and dependencies, memory and process limits, tokens"
references-fields: [ops.LeaseView.Reused, ops.LeaseView.Idle, tools.leaseToolResult.Warm, ops.LeaseView.NotAnswering]
---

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
