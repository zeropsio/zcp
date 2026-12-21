---
id: develop/closed-iteration-cap
atomIds: [develop-closed-auto, develop-auto-close-semantics]
description: "develop-closed-auto phase, close reason iteration-cap — workflow exhausted retry budget without success."
---
=== develop-closed-auto ===
The envelope's `phase: develop-closed-auto` is set: every in-scope service deployed and verified (`workSession.closeReason` `auto-complete`). Work landed cleanly; pick a new task and start the next session.

A `closeReason` of `iteration-cap` is an older zcp's give-up close: before starting again, **inspect `workSession.deploys[].reason`** for the recurring failure and fix its root cause.

Either way, work is durable: code is in git, infrastructure is on Zerops.

Next actions:

```
zerops_workflow action="start" workflow="develop" intent="{next-task}"
zerops_workflow action="close" workflow="develop"
```

---

=== develop-auto-close-semantics ===
### Work session auto-close

Auto-close fires only when EVERY in-scope service carries `closeDeployMode=auto` AND has a successful deploy + a passing verify that ran AFTER that deploy (`closeReason: auto-complete`; or `iteration-cap` at the retry ceiling — same `ClosedAt`/`CloseReason` shape). On a pair with `gitPush=configured`, the deploy evidence is the delivered push build on the build target — the same gate, fed by the watched build instead of a direct deploy. Re-deploying re-opens verify: a deploy replaces the running app version, so a verify that passed before it no longer describes what is live — re-verify after the latest deploy. `unset` / `manual` services BLOCK it: the session stays open until you set a close-mode or call `action="close"` explicitly.

Scope follows session topology — standard pairs include both halves. For dev-only work pass `outOfScope=["<stage>"]` on develop start; the stage half drops to a non-blocking reminder and the session closes on the dev half alone.
