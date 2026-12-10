---
id: develop-first-deploy-write-app
priority: 3
phases: [develop-active]
runtimes: [dynamic, implicit-webserver]
environments: [container]
envelopeDeployStates: [never-deployed]
zeropsYaml: [absent]
title: "Write the application code"
references-fields: []
---

### Write the application code

Inspect `/var/www/<hostname>/` first. If the mount carries source — adapt
to the user's intent; preserve the existing scaffold rather than rewriting.
If empty — scaffold from scratch using the runtime + env-var catalog.
If `ls` errors (stale SSHFS), run `zerops_mount action="mount"` to recover
before deciding.

**Checklist for code you write** (a repo you did not write follows
*A repository that already exists*):

| Check | Requirement |
|---|---|
| Env vars | Read OS env at startup. Never hardcode connection strings, hosts, ports, or credentials; use bootstrap's discovered catalog. |
| Bind | Listen on `0.0.0.0`, not loopback, which passes local tests but fails `zerops_verify`. |
| Proxy | Trust `X-Forwarded-*` from `10.0.0.0/8` (the Zerops L7 balancer, which terminates TLS) in the framework's trusted-proxy setting; a framework recipe keeps its own. |
| Start | `run.start` launches the production entry point as a long-running process. |
| Routes | Match on the request's path, never the whole URL: `/?utm_source=x` must serve what `/` serves (in Node, compare `new URL(req.url, "http://x").pathname`, not `req.url`). |
| Health | Add `/health` returning HTTP 200 for `zerops_verify`; a cheap dependency check helps. |
| Framework defaults | For Streamlit, Gradio, Vite, Jupyter, etc., pin container-correct dev/proxy/headless settings in the framework config. Push-dev creates `/var/www/.git`, so auto-detecting dev mode from parent `.git/` misfires. Don't suppress dev mode — fix the operational mismatch and keep hot-reload. |

**`git init` on the ZCP-side mount breaks deploys**: over SSHFS it creates
root-owned `.git/objects/`, which the runtime's `git add` cannot write.
Recovery: `ssh <hostname> "sudo rm -rf
/var/www/.git"` — the next redeploy re-initializes it.
