---
id: launch-existing-project-conflict
priority: 4
phases: [launch-production-active]
title: "Existing-project conflicts — the existing service stays"
references-fields: []
---

### Existing-project conflicts — the existing service stays

An existing-project launch (you passed `existingProjectId` + `existingProdToken`) found services in the target project whose hostnames the launch bundle would use. **The launch never replaces or deletes a service of a given project**, and no input makes it do so. Ask the person about each one.

**Per-blocker shape.** Each blocker's `id` is `existing-project-conflict-<hostname>`. The `message` names the existing service, its type and its status.

| What the person wants | What happens | What to do |
|---|---|---|
| **Keep the service** | Its entry leaves the launch. The rest is created, and a launched runtime that reads a kept database uses that database. | `mergeStrategy={"<hostname>": "skip"}` |
| **Run the new part beside it** (runtimes only) | The part is created under a name that is free. | `promotables=[{hostname: <source hostname>, prodHostname: <free name>}]` |
| **Have the service made anew** | The person deletes it in the Zerops app, with its variables and data. The launch then creates it. | Wait until the person says it is deleted, then re-call without a `mergeStrategy` entry for it. |
| **Cancel** | Nothing is created. | Stop calling, and tell the person. |

**Worked example.** The source has `app`, `worker`, `db`, `redis`; the target already has `app` and `db`. The person keeps both and adds `worker` + `redis`:

```
zerops_workflow action="start" workflow="launch-production"
  productionProjectName=<from inputs>
  existingProjectId=<from inputs>
  existingProdToken=<from inputs>
  promotables=[{hostname: appstage}, {hostname: workerstage}]
  envClassifications=<from inputs>
  mergeStrategy={"app": "skip", "db": "skip"}
```

**Do not** choose for the person, and never delete the service yourself to clear the conflict.
