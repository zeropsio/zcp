---
id: develop-standard-unset-promote-stage
priority: 3
phases: [develop-active]
mate: [outside]
deployStates: [deployed]
modes: [standard]
stageScope: [in-scope]
runtimes: [dynamic, implicit-webserver]
closeDeployModes: [unset]
environments: [container]
multiService: aggregate
title: "Standard pair — promote dev to stage"
references-fields: [workflow.ServiceSnapshot.Stages, ops.DeployResult.SHA, ops.DeployResult.Dirty, ops.DeployResult.AppVersionID, workflow.ServiceSnapshot.Rollback]
references-atoms: [develop-strategy-review, develop-auto-close-semantics]
---

### Promote dev to stage

After each successful `zerops_deploy` + `zerops_verify` on the dev half, cross-deploy the dev tree into the paired stage so the stage's public artifact reflects current code:

```
{services-list:{one-stage:{each-stage:zerops_deploy sourceService="{hostname}" targetService="{stage-hostname}" setup="{stage-setup}"}}{many-stages:zerops_deploy_batch targets={stage-targets}}
{each-stage:zerops_verify serviceHostname="{stage-hostname}"}}
```

Cross-deploy builds the dev source on stage (dev side unchanged); stage runs its own `run.start`.{services-list:{many-stages: `{hostname}` feeds several stages: one `zerops_deploy_batch` builds them in parallel.}} Independent of close-mode — close-mode picks the per-mode iteration cadence on the dev side, not whether the stage half stays current. Standard-pair auto-close requires both halves to carry a successful deploy + passing verify and `closeDeployMode = auto` (`manual` keeps the session open); while `unset`, the session stays open until you pick a close-mode.

Commit the dev half over SSH before cross-deploying — not the mount —
so the stage receives a commit: the response then carries `sha` with
`dirty: false` and an `appVersionId`. Cross-deploying uncommitted work
still succeeds, but the response marks `dirty: true` and that stage
build isn't reproducible from git alone. To ship an exact or older
commit without touching the dev working tree, add `sha="<commit>"` to
a `zerops_deploy` cross-deploy — never on a self-deploy. To roll the stage back
without a rebuild, re-activate a recorded build instead: `zerops_deploy
targetService="{stage-hostname}" appVersion="<id>"`, with the status
envelope's `rollback.previous`, the build that ran before, or an older id from
`zerops_events serviceHostname="{stage-hostname}"`.
