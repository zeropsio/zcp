---
id: develop-dev-pool
priority: 1
phases: [develop-active]
mate: [outside]
runtimes: [pool]
environments: [container]
multiService: aggregate
title: "A part's dev pool — lease a container, work, push, open a draft, release"
references-atoms: [develop-dynamic-runtime-start-container]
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
   <!-- axis-k-keep: signal-#1 — mount-vs-lease-SSH guardrail: git on the mount has no credential -->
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
