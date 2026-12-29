---
id: launch-delete-key
priority: 1
phases: [launch-production-active]
title: "Close the launch window (confirm-production)"
references-fields: []
---

### Close the launch window (confirm-production)

The production project is live, but the launch window STAYS OPEN until production is verified fully functional — keep it open while wiring delivery, shipping the first release, and fixing anything that surfaces. The secret this launch staged on the source push service is the single working copy of its token: prod-ops, pipeline re-checks and reset read it server-side, so you never re-send the value.

When everything works end-to-end:

1. Ask the user to confirm production is fully functional (first release live on the production runtimes + smoke check passed).
2. Call `zerops_workflow action="confirm-production" productionProjectName="<name>" confirmFunctional=true`. This **deletes the token this launch staged**; the token of another launch of the service stays.
3. Surface the response's `tokenLifecycle` note to the user: the integration token itself stays valid (GitHub Actions keeps its repo-secret copy). Recommended hygiene — regenerate the token `tokenLifecycle.token` names in [Settings → Access Tokens Management](https://app.zerops.io/settings/token-management); regeneration keeps all settings and immediately invalidates the old value everywhere (including every copy this conversation ever saw). The user then updates the GitHub repo secret with the new value in their own terminal — the fresh value never enters the conversation. Ask the user BEFORE regenerating whether another production was given the same token: its releases stop too. For each one listed in `otherLaunches` that was, run its own refresh command as well.

**Tearing a project zcp created down instead (test launch, wrong name, abandoned)?** Do NOT reach for zcli or the raw token value — `zerops_workflow action="reset" workflow="launch-production" productionProjectName="<name>"` deletes the production project (the staged token is read server-side), this launch's staged secret, and the launch state, behind a diagnose-then-ack gate. This works only while the launch window is open: after `confirm-production` the launch has no token to read, so zcp deletes the project only when the user gives one as `launchKey`; otherwise it is deleted from the dashboard. On a project the user already had (`existingProjectId`) reset removes only the staged token and the launch's record; the project stays.
