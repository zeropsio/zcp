---
id: develop-closed-auto
priority: 1
phases: [develop-closed-auto]
title: "Develop auto-closed — next step"
references-fields: [workflow.StateEnvelope.Phase, workflow.WorkSessionSummary.ClosedAt, workflow.WorkSessionSummary.CloseReason]
references-atoms: [develop-auto-close-semantics]
---

The envelope's `phase: develop-closed-auto` is set: every in-scope service deployed and verified (`workSession.closeReason` `auto-complete`). Work landed cleanly; pick a new task and start the next session.

Work is durable: code is in git, infrastructure is on Zerops.

Next actions:

```
zerops_workflow action="start" workflow="develop" intent="{next-task}"
zerops_workflow action="close" workflow="develop"
```
