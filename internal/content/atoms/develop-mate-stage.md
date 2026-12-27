---
id: develop-mate-stage
priority: 3
phases: [develop-active]
mate: [in]
modes: [standard]
stageScope: [in-scope]
multiService: aggregate
title: "A pair in a Mate — work on dev, zcp deploys the stage"
---

### The dev half is yours, the stage is zcp's

```
{services-list:zerops_deploy targetService="{hostname}" setup="dev"
zerops_verify serviceHostname="{hostname}"}
```

A dynamic runtime's dev server starts between the two calls; its answer names
the Draft address people try the work at.

zcp alone deploys a stage, which runs only `main`, and refuses your deploy or
cross-deploy onto it. Verify the work on the dev half, then hand it over as a Draft.
