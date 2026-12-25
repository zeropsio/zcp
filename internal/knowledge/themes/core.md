# Zerops YAML rules of zcp

How zcp sets up services and deploys them. The platform's own rules for both YAML files are on the docs page `zerops_knowledge uri="zerops://docs/agents/configuration"`, which scope="infrastructure" returns after this text. Where the two differ, follow this text.

## Shared values

The docs say that a service has every Shared value, one from the `vault` of the project, by its name. Don't rely on that. List each Shared value that the application reads in `run.envVariables` of every service that needs it, under a different name:

```yaml
run:
  envVariables:
    APP_KEY: ${APP_KEY_SECRET}
```

`APP_KEY: ${APP_KEY}`, with the same name on both sides, gives the application the literal text `${APP_KEY}`.

## Other variables

- A value in the service's own vault needs no line. Name it what the application reads, and the application has it after a restart of the service.
- A secret that several services must share, such as the encryption key of a common database, goes to the Shared vault. A secret of one service goes to the vault of that service.
- Never write a secret into `zerops.yaml` or the chat. Generate it in the vault, for example `API_TOKEN: {value: <@generateRandomString(<32>)>, sensitive: true}`.
- `envVariables`, `envSecrets` and `dotEnvSecrets` in an import YAML are deprecated. Write `vault`. A service-level `envVariables` still creates the values, but each of them is readable.
- `zerops_env` runs the preprocessor only for a value that contains `<@...>`. It stores any other value as written, so don't escape it.
- `run.envVariables` apply from the deploy on. A service started with `startWithoutCode` doesn't have them before its first deploy.
- Set the variable that the framework builds absolute URLs from, such as `APP_URL`, to `${zeropsSubdomain}`, the full `https://` address of a service with one HTTP port. With more, it holds one address per line, so write `https://<hostname>-${zeropsSubdomainHost}-<port>.prg1.zerops.app` (port 80 has no `-<port>`). Otherwise redirects, mail links and signed URLs point to `localhost`.

## Services

| | Dev service, `appdev` | Stage service, `appstage` | Simple service, `app` |
|---|---|---|---|
| `startWithoutCode` | `true` | omit, it waits for the first deploy from dev | `true` |
| `maxContainers` | `1`, because its files are mounted over SSHFS | omit | omit |
| `minRam` | higher than stage, because it also compiles | enough for the start of the application | enough for the start of the application |

- Name managed services `db`, `cache`, `queue`, `search` and `storage`.
- Use the highest version in the live catalog, unless the application needs an older one.
- Always write the `profile` of PostgreSQL and Valkey. For development, use `oltp-hobby` and `hobby`. For production, use `oltp-staging` and `staging`, and a higher one only when the load clearly needs it. Without a profile, a PostgreSQL in HA gets a dedicated CPU.
- Treat the disk of a service as one that only grows. Don't count on a smaller one later.
- Write `zeropsSetup` only together with `buildFromGit`. For other services, pass the name to `zerops_deploy setup="..."`.
- zcp turns on the subdomain itself: `zerops_deploy` after the first deploy, and for a dev service `zerops_dev_server` when the application starts. Don't use zCLI for it. Call `zerops_subdomain` only when `zerops_verify` says so in its `recovery` field.

## Setups in zerops.yaml

**Use generic `setup` names**: `dev`, `prod` and `worker`, not the hostnames of the services. The same file then works in every environment.

| Deploy | `deployFiles` | `start` |
|---|---|---|
| Dev service, from itself | `[.]` | `zsc noop --silent`. The container idles and `zerops_dev_server` runs the application. |
| Stage service, from dev | The build output, as in the recipe | The production command |
| Simple service, from itself | `[.]` | The production command |
| Any service, with `buildFromGit` | The build output, as in the recipe | The production command |

- A service that deploys from itself loses its source code with any other `deployFiles` than `[.]`.
- With `[.]`, build output stays in its folder, so change the paths in a `start` taken from a recipe. `deployFiles: dist/~` with `start: bun index.js` becomes `deployFiles: [.]` with `start: bun dist/index.js`.
- Write `build.cache` into every setup that stage or production builds: `cache: true`, or the paths to keep, such as `node_modules`. Without it, and without `build.prepareCommands`, Zerops deletes the build container after each build. In a project with the `SERIOUS` core, that can cut off every service for up to 4 seconds.
- `zerops_deploy` needs a git repository. It uploads the tracked files, and the untracked ones that `.gitignore` doesn't exclude. To make the upload smaller, read `zerops_knowledge uri="zerops://themes/deploy-upload"`.
- Most projects need no `.deployignore`. Add it only for a path that is committed to git and must not reach the runtime. Never list `dist`, `node_modules` or anything that `deployFiles` selects, because the runtime then starts without it.

## Health and readiness checks

- Give every setup that answers HTTP in stage or production a `deploy.readinessCheck` with `httpGet`. Without it, Zerops sends visitors to the new container before the application listens, and they get a 502 until it does.
- A worker without an HTTP port gets no visitors, so it needs no `readinessCheck`. Never give it an `httpGet` check: nothing answers, so the deploy fails. If its deploy must wait until the worker is ready, use `exec.command` with a command that exits with 0 only then.
- Add `run.healthCheck` and `deploy.readinessCheck` only to a setup whose `start` runs the application. In a dev setup nothing answers, so a health check would restart the container while you work.
- Point the `readinessCheck` at a path that answers without a signed-in user and without another service. It runs on every start of a container, so a check that needs the database also fails a restart while the database is down.
- When a deploy fails and the runtime log is empty, the framework may be showing the error only in its response. Remove both checks, deploy, and request the path in the container: `ssh {host} "curl -s http://localhost:{port}{path}"`. Put the checks back after the fix.
