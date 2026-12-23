---
id: develop/mate-edit-dev-pool
atomIds: [develop-edit, develop-dev-pool-mate, develop-dev-pool-pitfalls, develop-mate-accept, develop-mate-pages]
description: "A Mate's edit of a part whose dev is a pool: lease, work, push, open a draft, release."
---
=== develop-edit ===
### Edit the code

Work in your dev copy, the Draft's running copy: edit its checkout, run its commands with `zcp run <copy> <command>` and its git with `zcp git <copy> <command>`, and look at each page you change at its Draft address. Commit and push as you go: a push moves nothing.

Once the requested work is done, commit, push, open its change and hand the Draft over in one go: `zerops_workflow action="describe-change" handover=true service="<copy>" parts="<parts>" expectedHead=<the commit you pushed> try=[{setup, path, caption} of each page to open] description="…"`. The description is whole each time, with what the Draft already did. Without `handover` it is a working note and moves nothing.

When a check or build of record fails, read `zerops_check_log`, fix it in the same Draft, then commit, push and hand over again with `handoverScope=repair`: a failed build runs again only on the next handover.

---

=== develop-dev-pool-mate ===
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
   checks the branch out there. For new work pass `place`: `grouping`
   `same-draft:<N>` when the person judges it with your open Draft #N,
   `separate` for a Draft of its own, `unrelated` for nothing in common;
   `needs` `change:<N>` when it needs #N's code, else `none`; `work`, its
   name in a few words. Say the answer's `placed` sentence. On `placed.into`,
   work on that branch and hand over with `handoverScope: added` (a fix of
   that Draft's own work is `repair`; on a Draft set to merge every handover
   says one of them, also in a lease you already hold). Work that needs an
   unaccepted Draft, or goes into a Draft set to merge, answers `requested.start`:
   do what its `nextActions` says. When the person names a starting base, pass
   `base` with `main` or the chosen `change` and `version` instead. On
   `candidates.start` with no Draft open, call acquire with `ask`, `work`,
   `likely` (a change's number or `main`) and `reason` (`same-files` or
   `nothing-in-common`). On `requested.start`, say one sentence and end your turn.
   For `main`, acquire with `base="main"`. For `change:<number>@<version>`, pass
   those `change` and `version` values in `base`; the version can be newer than
   the one listed. To put this Mate's open changes whose current work the person
   accepted together, pass their numbers in `combine`; work that needs an
   unaccepted Draft states `place` instead. The repository defaults to the pool's recorded repository.
   The clone uses the pool's `GIT_TOKEN` service secret; zcp clones a
   repository on this Mate's HQ itself with the Mate's project key, storing
   nothing in the pool. You never type a credential. Each lease taken
   carries `devServers`: each server's `status` — `running`, or
   `starting` while it still compiles — and the preview server's `url`.
   Check a `starting` one with
   `zerops_dev_server action=status hostname="<alias>" name="<server>"`.
2. The lease is where the code lives and runs: edit its checkout at
   `/var/www/<alias>` and run its commands with `zcp run <alias>`, as
   your instructions say. The acquire's `devServers[].url` is the Draft
   address, and `draft.url` while the lease runs no preview server yet. For a
   static part, its preview server already serves this checkout: edit the
   files and reload that address; start no other server to look at them.
   Start any server the declaration still needs with
   `zerops_dev_server action=start hostname="<alias>" ...` on the app's own
   port (3000, 8000, ...), never one of `draft.reservedFrom` through
   `draft.reservedTo` (the pool's `run.ports`): those are the Draft
   forwards, and zcp-devsup forwards the Draft address to your server.
3. Run Git inside the lease: commit and push in the lease as you go (a
   push moves nothing) —
   `zcp run <alias> sh -c "git add -A && git commit -m '<what>' && git push -u origin <branch>"`
   (the first push of a new branch sets its upstream). The same pool secret
   authenticates it there. For a repository on this Mate's HQ run git
   through zcp instead —
   `zcp git <alias> add -A`, `zcp git <alias> commit -m '<what>'`,
   `zcp git <alias> push -u origin <branch>` — which answers HQ for it; a
   `zcp run` git there has no credential. A lease keeps the branch it was
   acquired for: another branch is another lease
   (`zerops_lease action="acquire"`). Never run git on the mount `/var/www/<alias>`
   from this container: no credential reaches the mount, so a fetch or push
   there fails asking for one. A release never commits for you.
4. Once the requested work is done, committed and pushed, open its draft in
   HQ with `zerops_workflow action="open-change" service="<alias>" title="<what it does>"`
   — the repository and the branch come from the lease — and hand it over
   with `zerops_workflow action="describe-change" service="<alias>" handover=true parts="<part>,…" try=[{setup, path, caption} of each page to open] description="…"`,
   with `parts` the parts its commits change (each by its
   main's preview hostname), as your instructions' "A Draft ends with a
   commit and your handover" says. Nothing waits on a build: zcp builds the
   Draft's previews once the person accepts it, and the repository's CI runs its
   tests on the pull request.
   Follow the Draft handover and your instructions' "Words for the person".
   A describe-change without `handover` is a working note and moves nothing.
   For later work on the same draft, push its commits, then hand it over
   again once that work is done.
   To add work after releasing the lease, lease the same branch again.
5. Keep a Draft's lease for its author to try: zcp releases a Draft's leases
   itself; when its dev copies end, `zerops_knowledge uri="zerops://atoms/develop-mate-accept"` says.
   Released earlier, `zerops_lease action=release lease="<alias>"` hands a
   lease back. The
   container is reset as the pool's warm container, or removed when the pool
   already has one, it runs an outdated version, or the pool is full (its
   next acquire creates a container). It refuses while it holds
   commits on no remote branch or uncommitted files, naming them;
   `force=true` discards them. Files git ignores and stashes go either way.

`zerops_lease action=status` lists your leases: `held`, `parked` (stopped
and kept), `unmounted` (the record has no alias or mount), `lost` (its
container is gone, free, or another holder's now; a plain release drops the
record and touches nothing else) or `unknown-holder` (reserved, but no
record of yours). A lease marked `unverified` got no answer from its pool's
orchestrator: it may be another holder's, so nothing reads or changes it
until a later status asks again. It
reads each other lease's activity and unsaved work, changing
nothing: a lease untouched for a day is `idle`, its `idle.next` naming the
release or what a release would lose. `warm` shows each pool's warm
container.

**Draft address.** Use the `url` in the acquire's `devServers` (or its `draft.url`); never derive a
port from the lease alias or start a duplicate server to get another address.
With `previewPortBase` in `.zcp/dev-servers.json`, the dev-server result's
`draftUrl` is that same Draft address: look at each edit there. Its first
page after a start compiles for a minute or two; sign in there once. With
several servers that listen, mark the one the preview reaches with
`"preview": true` — one per pool.

**A change's previews.** Read `zerops_knowledge uri="zerops://atoms/develop-mate-accept"`
for Drafts, accepting them and the previews zcp builds.

**A pool or stage that is not built.** zcp builds a part's pool and stage
from `main` at the Mate's birth; `zerops_standup` gives each one's state,
cause and `next` step.

**A part that calls another.** A call from one part to another is a value
of the calling part that points at the called part: the called part's stage
hostname (`<stage>`, `http://<stage>:<port>`, `${<stage>_hostname}`), never
its pool's, for a call from its server, the stage's public address
(`https://<stage>-${zeropsSubdomainHost}-<port>.<domain>`) for code that
runs in the browser. Declare it in the calling part's pool setup, in
`run.envVariables` (or `build.envVariables`) — never in the pool's service
variables, which stay with this project's pool (another Mate of the
application can build its pool without them), and never in its stage
setup: production builds that setup too, and runs no stage hostname. zcp
wires each such value in the branch's leases to the called part's version
of the change. Never write such an address in the code or work it out
from the page's own host: a hand-over refuses the first, and the second
fails in the Preview. A page without a server reads it from a file its
build and its dev server's `command` write from the variable; the
stage's build gets it only by `API_URL: ${RUNTIME_API_URL}` in its
`build.envVariables`. A
reference to any other key of the called part (a secret, a port) keeps
reading its main's preview's value. A value you add to
the pool setup in a lease's checkout reaches that lease at its next
`zerops_dev_server` start or restart and in every `zcp run`, with
no deploy or merge before it. Once the change is on `main`, the
next acquire rebuilds the pool from `main` itself.

The stage's own call is wiring of its environment: a service variable of
the calling part's stage at the called part's stage hostname
(`zerops_env action=set serviceHostname="<stage>"`). The change's previews
get the stage's variables wired to the change's version of each part. The
Draft whose code names it carries it, as it does a Shared variable:
`describe-change` writes it for the app's environments on the Draft's
branch, wired to each one's hostnames, and names it in the description.
No other Mate, Stage or Production has it before the Draft merges.

**A branch across several parts.** Give the branch one lease per part whose
code the change edits and runs, each part its own pool; a part it only calls
stays unleased. A part whose values point at a part the change edits is a
caller: zcp leases it on the same branch itself and runs its servers, so
the Draft runs whole; leave those leases to zcp.

1. `zerops_lease action=acquire pools=["<pool>","<pool>"] repo="<https clone url>" branch="<branch>"`
   leases one container per pool, or none. A part added later joins with
   `pool="<pool>"` and the same branch; one already held answers
   `reused: true`. An acquire takes one repository: for parts in several
   repositories, acquire each repository's pools with the same branch, and
   the leases are one group.
2. Each server started in a lease runs with every value pointing at a part
   the branch leases wired to that lease: a hostname to its container
   hostname, the stage's port beside it to the port of its Preview server,
   the public address to its preview URL — resolved again whenever a lease
   of the branch joins or leaves; never copy one by hand. `reaches` in the
   result names each part reached and where. A value pointing at a part the
   branch does not lease keeps its own value, that part's main's preview.
   Bind servers a sibling calls to `0.0.0.0`: a loopback-only one serves its
   preview, never a sibling. In a declaration several parts share, give each
   entry `"service": "<its pool>"`, or every part's lease runs it.
3. Each lease is a full checkout running its own part's servers. Commit in
   one lease, then `zerops_lease action=sync lease="<alias>"` pushes the
   branch and fast-forwards the other leases (uncommitted files refuse it).
   Sync before you commit in another: a lease with commits of its own or
   changes in the way is left as it was, named. Restart only what
   `unwatchedServers` lists (runtime entries); declared servers reload by
   themselves.
4. The parts share one draft on their branch. Open it from a lease of each
   repository the parts are in (`service="<alias>"`): the first open makes
   the draft, and each later open from another repository's lease adds that
   repository to it, so its one check covers the parts together and its one
   merge lands them in order. Hand it over from any lease of the group.
5. `zerops_lease action=release branch="<branch>"` releases every lease of
   the branch, or none: unsaved work in one refuses them all.

**Parallel work.** Several pieces of work at once — subagents, or several
conversations — each go on a branch of its own with leases of its own; the
leases are keyed by branch, so they never meet.

- Name each subagent's branch in its brief: unique, short, saying what the
  work is, never `main` and never under `mate/`.
- Each acquires its own group on its branch and pushes there. An
  independent piece opens and hands over its own draft (step 4). For subagents
  on one piece, merge their branches into one and open the draft from it.
- Hand each piece of work over as its own draft, unless the person chose one
  Draft for them. Follow-ups continue that draft.
  Unrelated work starts with its own acquire (step 1).
- Behind `main` alone asks nothing of you: a person updates an accepted
  change. When a handed-over draft or an accepted change no longer merges
  cleanly, HQ tells you at once; then, in a lease of it, run
  `zcp git <alias> fetch origin` then `zcp git <alias> merge origin/main`
  (for a repository outside this Mate's HQ, `zcp run <alias> git …`).
  Verify the draft, push and sync the group's other leases; never rebase or
  force-push.

**A sleeping pool.** A pool sleeps after an hour nobody used it — no request to its addresses,
no turn, no lease call: its service stops, keeping each container's number,
hostname, lease, `/var/www` and `/home/zerops`. A turn starting wakes it,
and so does your next `zerops_lease`, `zerops_dev_server` or `zcp git` call
on it, which waits until its leases are mounted and their dev servers run
again. While it sleeps its addresses answer 502: that is sleep, not a
failure; never start or restart the pool yourself.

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
  so the image rebuilds when one of them changes.
  A branch whose lockfile differs declares its incremental install as
  `prepare` in `.zcp/dev-servers.json` (e.g. `npm install --prefer-offline`):
  acquire runs it after the checkout, before the dev servers start, and
  reports it; a failed one leaves the lease held. One that ran a minute or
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
  the build's parallelism; a stage build runs in a container of its own.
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
- A full pool refuses an acquire at once, queueing nothing, until a lease
  is released. A pool holds at most ten
  containers — a higher `maxContainers` is capped at ten.
- A lease you will come back to can be parked instead of released:
  `zerops_lease action=park lease="<alias>"` stops its container and keeps
  `/var/www` and `$HOME` (an Ubuntu base empties `/tmp` at every start);
  nothing reaches it, and it still counts
  toward the pool's ten, until `action=unpark` starts it again.
- In a Mate zcp releases a change's leases itself, once the person has
  accepted it and it built, or it is merged or dropped. No other lease is released by itself,
  however long it sits idle. Status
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

=== develop-mate-accept ===
**Drafts, Accept and a change's previews** — pull on demand: `zerops_knowledge uri="zerops://atoms/develop-mate-accept"`

---

=== develop-mate-pages ===
### Pages

When your browser check shows a page a person would open (the app, an admin,
a tool), record it then: `zcp links set page <setup> <key> --path /… [--label …] [--purpose app|admin|tool|api] [--port N]`,
where `<setup>` is the zerops.yaml setup. When you know where the service
should open, `zcp links set usual <setup> <key>` (or `--nowhere`). Give the
app's own service a short name in the person's language with
`zcp links set name <setup> <name>`; a known tool or product keeps its own
name (Mailpit, Adminer, Grafana), never translated. Record only what your
browser check showed: a recipe's admin at `/app` (Medusa) or a mail UI on port
8025 (Mailpit) is a candidate to confirm, not a page. A person's choice gets
`--stated "<their instruction, short, no names>"`; never change or drop a
stated line on your own judgement. The file is saved with your work: the
Draft shows the pages after your next save, and tool results say them as a
`pages` line. The page this one result is about (a new page only this Draft has,
a deep link) goes in describe-change `try`, not in the file: its `setup` is a
`setup:` of zerops.yaml, as in the file, never a dev server's name, and its
caption one to three words naming the page (Sign-up), never a sentence of what
it shows; a page every Draft of the service has goes in the file.
