---
id: develop-env-var-model
priority: 1
phases: [develop-active]
envelopeDeployStates: [never-deployed]
title: "Env-var model — what needs a line in zerops.yaml"
references-atoms: [develop-first-deploy-env-vars]
---

### What needs a line in `zerops.yaml`

Values live in the **vault** — the project's **Shared** one
(`zerops_env project=true`) and each service's own (`serviceHostname=…`).
A service has its **own** values by their names, so they need no line.
Everything else the app reads is a line in `run.envVariables`:

```yaml
run:
  envVariables:
    APP_KEY: ${APP_KEY_SECRET}           # Shared value
    DATABASE_URL: postgresql://${db_user}:${db_password}@${db_hostname}:${db_port}/${db_dbName}
    REDIS_URL: ${cache_connectionString} # another service's value
    API_BASE_URL: http://api:3000        # literal
    NODE_ENV: production                 # literal mode flag
```

- A **Shared** value reaches every service by its name today, but never
  rely on it: list it in each service that needs it.
- `${host_KEY}` reads another service's value (managed-service
  credentials, a sibling's entries) — fetch the keys, never guess them.
- Another runtime's HTTP endpoint has no env ref: use the internal-DNS
  literal `http://<hostname>:<port>`, http never https.
- `build.envVariables` is the build's list; there only Shared values and
  `${host_KEY}` resolve. The build has a Shared value `KEY` as `KEY`, with no line,
  and the service's own value as `RUNTIME_KEY`.

A reference nothing provides reaches the app as the literal `${NAME}`
and fails the deploy preflight — store the value first.

### Never the same name on both sides

`APP_KEY: ${APP_KEY}` reaches the app as the literal `${APP_KEY}`, and so
does every other line referencing `APP_KEY`. For the service's own value,
remove the line. For a Shared one, store `APP_KEY_SECRET` and write
`APP_KEY: ${APP_KEY_SECRET}`.

### Secrets go in the vault as sensitive

Store a secret with `zerops_env action="set" … sensitive=true`; a
secret-shaped key defaults to it (not a `PUBLIC`/`PUBLISHABLE` one),
and reads mask it. Point the person to it in the vault ("Vault → Admin
sign-in → Password, press Show"), never the value. Test with the
stored name (`$API_KEY` on the service), never a literal in a command.

A value only the person has (an API key, a password, a webhook secret)
is never asked for in the chat: call `zerops_env action="request"
key="STRIPE_SECRET_KEY" project=true why="…"` — one sentence on what
it is for and where to find it. Request it when the feature using it is
built, and only if that feature is on the chosen path. The person types it into Mate, which
writes it to the vault; a message says saved. Until then continue without it, or end the
turn. A key already in that vault is answered `alreadySet` — reference
it by name. Without `request`, the person adds it.

A set restarts the services whose deployed lines read the key
(`readers`), never one that has the value only by its name:
`nextActions` names it for you to restart.
