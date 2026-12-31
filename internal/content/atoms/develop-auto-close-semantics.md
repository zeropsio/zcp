---
id: develop-auto-close-semantics
priority: 4
phases: [develop-active, develop-closed-auto]
title: "Work session auto-close semantics"
references-fields: [workflow.WorkSessionSummary.ClosedAt, workflow.WorkSessionSummary.CloseReason, workflow.StateEnvelope.Phase, workflow.ServiceSnapshot.CloseDeployMode]
---

### Work session auto-close

Auto-close fires only when EVERY in-scope service carries `closeDeployMode=auto` AND has a successful deploy + a passing verify that ran AFTER that deploy (`closeReason: auto-complete`). On a pair that delivers by git push, the deploy evidence is the delivered push build on the build target — the same gate, fed by the watched build instead of a direct deploy. Re-deploying re-opens verify: a deploy replaces the running app version, so a verify that passed before it no longer describes what is live — re-verify after the latest deploy. `unset` / `manual` services BLOCK it: the session stays open until you set a close-mode or call `action="close"` explicitly.

Scope follows session topology — standard pairs include both halves, in a Mate the dev half alone, unless a push to its own repository builds the stage. For dev-only work pass `outOfScope=["<stage>"]` on develop start: it closes on dev alone.
