---
id: develop-record-external-deploy
title: Record an external deploy back into ZCP state
priority: 4
phases: [develop-active]
deployStates: [never-deployed]
buildIntegrations: [webhook, actions]
coverageExempt: "fires only on never-deployed runtimes with buildIntegrations:[webhook, actions] — narrow intersection; the develop/git-push-configured-webhook scenario uses deployed=true so this atom doesn't fire there. The intersection (never-deployed + webhook/actions) is rare in practice (<1% session frequency)"
---
A deploy that happens outside the synchronous ZCP push path — `zerops_deploy strategy="git-push"` (Zerops builds async after the push lands), a webhook firing on a remote push, GitHub Actions running zcli push, or a teammate running zcli push directly — does not record the deploy in local state on its own. Without that record the service stays at `deployState=never-deployed` here. ZCP-managed BuildIntegration `webhook` / `actions` services rely on this bridge.

`zerops_workflow action="record-deploy" targetService="{hostname}"` is the canonical bridge: it reads how the newest build ended and writes that down. A build that went up flips `deployState` from `never-deployed` to `deployed`; one that failed, was cancelled or still runs is answered with its `end` and marks nothing. The call is idempotent — re-running on an already-recorded service is a no-op. When the service's mode is in the auto-enable allow-list (dev/stage/simple/standard/local-stage), the call also attempts the ONE-TIME subdomain switch-on — it never repeats once it has landed once, and it never fires at all for a runtime whose plan intent is `publicAccess: "none"` (internal-only by design); non-HTTP-shaped stacks (workers, deferred dev-server starts) are detected by the `serviceStackIsNotHttp` response and skipped silently.

Run it once the build should have ended; while it still builds, `end.next` names the wait. It refuses a build older than your last `git-push` here and names the build it judged. Skip it when you triggered the deploy through the synchronous `zerops_deploy` path (default zcli push) — that path records the deploy automatically because the operation completes synchronously.

```
zerops_workflow action="record-deploy" targetService="{hostname}"
```

The response carries `subdomainAccessEnabled` + `subdomainUrl` when that one-time switch-on lands (or the route was already live), plus `firstDeployedAt` so you can confirm the stamp.
