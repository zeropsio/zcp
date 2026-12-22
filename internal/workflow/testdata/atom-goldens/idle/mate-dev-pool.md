---
id: idle/mate-dev-pool
atomIds: [idle-dev-pool-entry-mate, idle-develop-entry]
description: "A Mate's idle project whose part is a dev pool, worked on in a lease."
---
=== idle-dev-pool-entry-mate ===
### A Swarm pool in the project

A Swarm pool (`swarm@1`) is no runtime to bootstrap, adopt or deploy. It is
one of two things — tell which before you touch it:

- **A part's dev pool.** Its zerops.yaml setup starts `zcp-devsup run`, or
  the repository's `.zcp/dev-servers.json` names it as a server's `service`.
  Each branch you work on leases one of its containers, and you work in that
  leased container:
  - `zerops_lease action=status` lists the leases you hold — alias, branch,
    state — and each pool's `warm` container.
  - `zerops_lease action=acquire pool="<pool>" repo="<https clone url>" branch="<branch>"`
    leases a container on the branch, checks the branch out in it and starts
    its dev servers; `pools=["<pool>","<pool>"]` leases one per part for a
    branch that spans several parts. `repo` is needed on a pool's first
    acquire only.
  - `zerops_workflow action="start" workflow="develop" intent="{task-description}" scope=["<pool>"]`
    answers with the loop — work, commit and push, sync, release. In a linked
    Mate a paired pool gets edit guidance; otherwise a paired pool opens a
    deploy session on its stage. An unpaired pool opens no session: nothing
    deploys or verifies a pool itself.
  - Look at each edit at the Draft's address:
    `zerops_dev_server action=status hostname="<alias>" name="<server>"`
    names its `draftUrl`, and `zerops_verify serviceHostname="<alias>"`
    opens it in the browser.
- **Infrastructure an app uses.** The app calls its orchestrator with
  `${<pool>_API_TOKEN}`. Leave it to the app: a lease takes one of its
  containers away from it.

---

=== idle-develop-entry ===
The project has at least one bootstrapped service ready to receive
code. Start a develop session:

```
zerops_workflow action="start" workflow="develop" intent="{task-description}" scope=["",…]
```

The envelope will flip to `phase: develop-active`; subsequent status
calls show `workSession.deploys[]` and `workSession.verifies[]` as
you iterate. Once the develop session is active, auto-close semantics
land in the develop response.

**To add a NEW service to this project** — run bootstrap workflow
again with a non-colliding hostname (`route="classic"`, or outside a
Mate `route="recipe"`). The new service exists alongside the bootstrapped
ones; bootstrap never modifies or replaces existing services.
