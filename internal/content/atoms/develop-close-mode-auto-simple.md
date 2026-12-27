---
id: develop-close-mode-auto-simple
priority: 7
phases: [develop-active]
deployStates: [deployed]
modes: [simple]
closeDeployModes: [auto]
gitPushStates: [unconfigured, broken, hq]
multiService: aggregate
title: "Close task — close-mode=auto, simple mode"
---

### Closing the task

Simple-mode services auto-start on deploy; every code change → `zerops_deploy`:

```
{services-list:zerops_deploy targetService="{hostname}" setup="prod"
zerops_verify serviceHostname="{hostname}"}
```
