---
id: develop/mate-pair-closed
atomIds: [develop-closed-auto, develop-mate-closed, develop-auto-close-semantics]
description: "A Mate's pair after its session closed by itself: the dev half is verified, the Draft may still be due."
---
=== develop-closed-auto ===
The envelope's `phase: develop-closed-auto` is set: every in-scope service deployed and verified (`workSession.closeReason` `auto-complete`). Work landed cleanly; pick a new task and start the next session.

Work is durable: code is in git, infrastructure is on Zerops.

Next actions:

```
zerops_workflow action="start" workflow="develop" intent="{next-task}"
zerops_workflow action="close" workflow="develop"
```

---

=== develop-mate-closed ===
### Changed code still needs its Draft

If this session changed code and no Draft carries it yet, hand it over as a Draft
before you start the next task. zcp deploys the stage from `main` after the merge.

---

=== develop-auto-close-semantics ===
### Work session auto-close

Auto-close fires only when EVERY in-scope service carries `closeDeployMode=auto` AND has a successful deploy + a passing verify that ran AFTER that deploy (`closeReason: auto-complete`). On a pair that delivers by git push, the deploy evidence is the delivered push build on the build target — the same gate, fed by the watched build instead of a direct deploy. Re-deploying re-opens verify: a deploy replaces the running app version, so a verify that passed before it no longer describes what is live — re-verify after the latest deploy. `unset` / `manual` services BLOCK it: the session stays open until you set a close-mode or call `action="close"` explicitly.

Scope follows session topology — standard pairs include both halves, in a Mate the dev half alone, unless a push to its own repository builds the stage. For dev-only work pass `outOfScope=["<stage>"]` on develop start: it closes on dev alone.
