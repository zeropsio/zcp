---
id: develop-env-var-channels
priority: 2
phases: [develop-active]
envelopeDeployStates: [never-deployed]
title: "Env var channels"
reference: true
references-fields: [tools.envChangeResult.Readers, tools.envChangeResult.RestartedServices, tools.envChangeResult.RestartWarnings, tools.envChangeResult.RestartSkipped, tools.envChangeResult.RestartedProcesses, tools.envChangeResult.Stored, tools.envChangeResult.ShadowWarnings]
---

### Env var channels

Channel determines when a value goes live.

| Channel | Set with | When live |
|---|---|---|
| Vault value (Shared or a service's own) | `zerops_env action="set"` | Restart of its readers: `readers` names the services whose deployed `run.envVariables` reference the key, `restartedServices` the ones cycled, `restartedProcesses` the Process details. |
| `run.envVariables` | Edit `zerops.yaml`, commit, deploy | Full redeploy. `zerops_manage action="reload"` does NOT pick them up. |
| `build.envVariables` | Edit `zerops.yaml`, commit, deploy | Next build uses them; not visible at runtime. |

**An empty `readers` list means nothing restarted.** A service's own
value needs no line: restart the service, and the app has it by its
name. For a Shared value, add the `NAME: ${KEY}` line to each service
that needs it, then deploy, with NAME other than KEY: a line named as
its key reaches the app as the literal `${KEY}`, and a hand-over
refuses it. A new line goes live with the deploy, a changed value with
the restart.

**A value that appears later is live only in processes started after
it.** A reference to it — another service's `zeropsSubdomain` before
that service is deployed with its subdomain on — stays the literal
`${…}` in every process already running, and in a dev server a
still-running supervisor restarts. A shell opened afterwards already
reads the value, so its `env` proves nothing. Restart the service
(`zerops_manage action="restart"`) or redeploy it.

**One URL per variable.** `zeropsSubdomain` holds one `https://` address
per HTTP port, one per line. A variable that needs one URL writes
`https://<hostname>-${zeropsSubdomainHost}-<port>.prg1.zerops.app`.

**Suppress restart**: pass `skipRestart=true`; response reports
`restartSkipped: true`, `nextActions` names the readers to restart, and
the value is **not live** until then. Partial failures land in
`restartWarnings`; `stored` confirms landed keys.

**A line beats the vault.** A key a service's `run.envVariables` declares
can't also be stored in its own vault (`userDataDuplicateKey`) — edit
`zerops.yaml` + redeploy to change it. A Shared value of the same name
stores fine, but that service reads its line, not the Shared value —
`shadowWarnings` names the key + service and `nextActions` won't call it
live.
