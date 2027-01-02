---
id: develop-dev-pool-mate
priority: 1
phases: [develop-active, develop-edit]
mate: [in]
runtimes: [pool]
environments: [container]
reference: true
pointer-atoms: [develop-mate-accept]
title: "A part's dev pool: its leases, a part that calls another, a branch across several parts, parallel work, a sleeping pool"
references-fields: [ops.DeployResult.Warnings, ops.LeaseView.Reused, ops.LeaseView.DevServers, ops.LeaseSyncMember.UnwatchedServers, ops.LeaseView.Idle, ops.LeaseIdle.Next, tools.leaseToolResult.Warm, ops.LeaseView.NotAnswering]
---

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
   that Draft's own work is `repair`; on a Draft that holds a person's acceptance every handover
   says one of them, also in a lease you already hold). Work that needs an
   unaccepted Draft, or goes into a Draft that holds a person's acceptance, answers `requested.start`:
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
   <!-- axis-k-keep: signal-#1 — mount-vs-lease-SSH guardrail: git on the mount has no credential -->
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
   For later work on the same draft, acquire its branch again before the
   first edit, also while you still hold its lease: a lease you hold comes
   back `reused: true` with nothing started or changed, and the person sees
   that you work on that Draft. Then push its commits, and hand it over again
   once that work is done.
5. Keep a Draft's lease for its author to try: zcp releases a Draft's leases
   itself; when its dev copies end, `zerops_knowledge uri="zerops://atoms/develop-mate-accept"` says.
   Released earlier, `zerops_lease action=release lease="<alias>"` hands a
   lease back. The
   container is reset as the pool's warm container, or removed when the pool
   already has one, it runs an outdated version, or the pool is full (its
   next acquire creates a container). It refuses while it holds
   anything only it holds, naming it: commits on no remote branch,
   uncommitted files, stashes, and files git ignores that no install or
   build writes again and that are over 20 MB each or 200 MB together.
   Smaller ones (uploads, env files) zcp keeps for up to fourteen days; the
   answer and the branch's next acquire say where. A generated one: delete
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
next acquire has zcp rebuild the pool from `main` in the background:
neither you nor the acquire waits for it.

The stage's own call is wiring of its environment: a service variable of
the calling part's stage at the called part's stage hostname
(`zerops_env action=set serviceHostname="<stage>"`). A stage your Draft adds
is created by its merge, and zcp gives it, its Preview, Stage and Production
every call the pool setup declares, each at its own address: set nothing for
it, and never put a part's address in a Shared variable: it is main's in
every service and build, and only a Preview zcp builds gets its own there. A
stage that ran before a part you plan later gets its call of it from zcp
with the plan, whose answer names it. The change's previews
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
  (for a repository outside this Mate's HQ, fetch with
  `zcp run <alias> git fetch origin`, then the same merge).
  Verify the draft, push and sync the group's other leases; never rebase or
  force-push.

**A sleeping pool.** A pool sleeps after an hour nobody used it — no request to its addresses,
no turn, no lease call: its service stops, keeping each container's number,
hostname, lease, `/var/www` and `/home/zerops`. A turn starting wakes it,
and so does your next `zerops_lease`, `zerops_dev_server` or `zcp git` call
on it, which waits until its leases are mounted and their dev servers run
again. While it sleeps its addresses answer 502: that is sleep, not a
failure; never start or restart the pool yourself.
A copy's folder that refuses every write is not mounted. Never write there
with sudo: `zerops_mount action=mount serviceHostname=<alias>` brings it
back, then write.
