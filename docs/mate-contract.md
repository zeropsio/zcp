# The zcp↔Mate contract

zcp (`zeropsio/zcp`) and the Mate server (`zeropsio/mate`) are released separately, on their own
schedules. This file is what each side is built against: the release zcp installs, the launch, the
environment, and the files and commands one side gives the other. What zcp does behind it is
`docs/spec-mate.md`; what the server does behind it is the Mate repository's.

## Version rule

The facts below are **contract 2**. A release declares the contract it satisfies in its `stable.json`
(`docs/spec-mate.md` §2.1c); zcp carries `SupportedContract`, and a release declaring a number zcp
does not know is refused rather than installed. Changing any fact is a contract bump on both sides,
except an environment key every release at or above `MinimumMateVersion` ignores when added or reads
as its own default when absent. A flag zcp starts passing that a release at or above
`MinimumMateVersion` would reject is a bump too: a setting such a release may lack rides the
environment, never a probed flag.

## Facts

| # | The fact | Owned by |
|---|---|---|
| C-1 | The artifact is `zerops-mate-<version>.tgz`, a GitHub release asset on `zeropsio/mate`, whose npm `bin` entry is `mate` at `node_modules/.bin/mate`, and whose release publishes `stable.json` beside it. Only stable `v<major>.<minor>.<patch>` tags make a release, so GitHub's latest release is the stable channel | the fork's `pack` and release workflow |
| C-2 | `serve` accepts `--mode web --host --port --base-path --base-dir --no-browser --auto-bootstrap-project-from-cwd` with the working directory as a trailing **positional** ([The launch](#the-launch)). **An unknown flag is fatal**, so zcp passes only flags every release it drives accepts; it sets the prefix through `T3CODE_BASE_PATH`, not `--base-path` | the fork's `serve` |
| C-3 | `T3CODE_ZEROPS_PROJECT_ID` and `T3CODE_ZEROPS_API_HOST` keep their meaning, and a non-empty `T3CODE_ZEROPS_PROJECT_ID` remains the sole Zerops-environment signal ([The environment](#the-environment)). The server links to HQ with the project key it reads from the env store. The installed package declares the shared HQ origin as `mate.hqOrigin` in `package.json`; zcp reads it when `T3CODE_ZEROPS_HQ_ORIGIN` is unset | the fork |
| C-4 | Liveness is `GET {basePath}/.well-known/t3/environment` → `200 application/json` carrying `basePath` | the fork's environment descriptor |
| C-5 | The server binds loopback only and never claims a declared platform port | zcp's launch, the fork's `--host` |
| C-6 | **`/mate` is the server's public prefix, and the hosted client addresses it.** zcp sets it through `T3CODE_BASE_PATH`, and the container's nginx serves only the server's API and WebSocket there. The released artifact carries no web client and `pack` requires none: the client at `https://mate.zerops.io` is hosted, and zcp neither builds, configures, serves nor updates it. Moving the prefix is a coordinated change of zcp and the hosted client | zcp, the hosted client |
| C-7 | The server keeps the Git credential HQ sends it in its memory only, for the `gitFingerprint` its hello reports; it writes no file, and after a restart it holds none until HQ sends one on the next link. zcp neither reads nor names it: what Git presents to HQ is the project key. The new-Mate import writes `MATE_SETUP` beside the project key; the server checks for that name once in its environment or live env store, and without it settles server-initiated stand-up as not due. Why a new Mate's stand-up waits is the server's own word from its link (`/setup.json`: `not_linked` with the link's reason) | the fork, the hosted client (the import) |
| C-8 | `.zcp/dev-servers.json` in the repository root declares the repository's dev servers (`docs/spec-mate.md` §2.8a.1); an undeclared server started in a lease is supervisor runtime state only when that pool already declares its Preview server, otherwise the start declares the server for the pool | the repository (authored declaration), zcp (classic and first pool entry, lease runtime entry), the supervisor (reads and runs) |
| C-9 | `zcp-devsup`, run by the dev setup's `run.start`, runs the declared servers; its runtime state lives in `$HOME/.zcp/devsup/` and zcp drives it with `zcp-devsup ctl` over SSH (`docs/spec-mate.md` §2.8a.2) | zcp's `cmd/zcp-devsup` |
| C-10 | The envelope's dev-service snapshot carries `stages[]` and `devServers[]`, new keys in the field order of `docs/spec-mate.md` §2.8a.3 | zcp, the fork; the shared fixtures (`docs/spec-mate.md` §2.8a.7) |
| C-11 | A tier names a part by `zeropsSetup` beside its hostname (`docs/spec-mate.md` §2.8a.5) | zcp's composer, HQ |
| C-12 | HQ delivers the IDs of the Preview builds it assigns on the Mate's link, and the server writes them to `builds` in [the state file](#the-state-file); HQ's `merged`, `change-ended`, `preview-closed` and `wake` deliveries reach zcp the same way. The server writes the delivered IDs without interpreting them | HQ's change record |
| C-13 | **A Mate's project admits its container over SSH.** From the import of the `zcp` container, the project's `sshIsolation` is `vpn service@<container>`: people on the VPN and the container may SSH into every service of the project, app code into none. The hosted client's container import (a birth and Finish setup) updates the platform's own entry just before it imports the container; zcp never writes the project's value and relies on it for SSH into every service. A service's own value holds for that service alone | the hosted client |
| C-14 | **A Mate's project shares its services' variables with its container.** Before the import the press sets the project's `envIsolation` to `service service@<container>` (the platform's own entry, updated, never added; equal already, nothing written). Every service that states no isolation of its own inherits it, and the platform writes its variables into the container's live env store as `<hostname>_<key>`; a service that states its own keeps it. A project the press did not set is brought over by the container at its start (`zcp mate configure`, `docs/spec-mate.md` §2.1), which adds `service@<container>` and keeps every other rule; only `-service@<container>` keeps the container out | the hosted client (the press), zcp (`zcp mate configure`) |
| C-15 | **Every variable Mate or zcp writes on a Mate's container for itself is named under a hidden rule.** The Mate's own vault is the container service's user variables minus two rules of names (`docs/spec-mate.md` §5.8a): in every vault `ZCP_*`, `MATE_*`, `GITEA_*` and `GIT_TOKEN`; in the Mate's own vault also `T3CODE_*`, `VSCODE_PASSWORD` and `*_LEASE_TOKEN`. zcp and the client each carry both rules and they agree, name for name, case-sensitive. A variable either side starts writing on the container for itself is named under one of the rules, or both lists gain its name in the same change | zcp, the client |
| C-16 | **zcp names the tool call that holds the browser.** `/run/zcp-browser/default.call` holds `{"callId","client","since","targetId"}` while a call holds the browser: the calling client's own tool-call id from the `tools/call` request's `_meta`, verbatim (Claude Code's `claudecode/toolUseId`), the client's `initialize` name, when the call took the browser (ms since the epoch) and the CDP target of its own tab. zcp writes it in one rename once the call holds the browser lock and has its tab, and removes it when the call lets go. No file is nobody driving; zcp never writes a guessed or generated id. A server without a reader ignores the file, and a zcp without a writer leaves none, so this fact adds no bump | zcp; the fork |

## The launch

zcp starts the installed bundle, never through a registry:

```
~/.zcp/mate/current/node_modules/.bin/mate serve --mode web --host 127.0.0.1 --port 3773 \
  --base-dir ~/.t3 --no-browser --auto-bootstrap-project-from-cwd /var/www
```

- `--auto-bootstrap-project-from-cwd` is **boolean**; the workspace (`/var/www`) is a trailing
  **positional**: written as the flag's value, it would bootstrap the unit's launch directory. The
  explicit flag wins over the `serve` command's own headless opt-out: the first boot that finds no
  project creates one titled from the workspace's base name, with one thread, and every later boot
  reuses both.
- `--base-dir` (`~/.t3`) keeps thread history across a restart; a redeploy starts it empty.
- **No flag depends on the bundle**, and no launch runs `serve --help`: the public prefix rides
  `T3CODE_BASE_PATH`, never `--base-path`.
- **A stop.** zcp relays each SIGINT or SIGTERM it receives to the server and waits for it to exit;
  it never sends SIGKILL to a server it asked to stop. The server closes its sockets and stores and
  exits 130 from an interruption-only shutdown, which zcp counts as a clean stop once it has relayed
  one. The unit's systemd `TimeoutStopSec` (90 s on a Zerops container) then sends SIGKILL to the
  cgroup.

## The environment

`zcp init` writes `~/.zcp/mate.env` (mode 0600) at every boot, while the container's full
environment is present. It holds only non-secret identifiers, never a token:

| Key | Value |
|---|---|
| `T3CODE_ZEROPS_PROJECT_ID` | the container's project ID: the Zerops-environment signal, always written |
| `T3CODE_ZEROPS_API_HOST` | the Zerops API host zcp uses (`ZCP_API_HOST`, else the canonical host) as a bare host: no scheme, no trailing slash, port kept; always written |

Every launch adds these, whatever the file holds:

| Key | Value |
|---|---|
| `T3CODE_BASE_PATH` | `/mate`, the public prefix (C-6) |
| `ZCP_MATE_BOOT_FILE` | the file a booting server reports its progress in until it accepts commands (`docs/spec-mate.md` §2.1d) |
| `ZCP_STATUS_FILE` | zcp's status file, carrying setup and copy state and the runs value (`docs/spec-mate.md` §1.0a) |
| `ZCP_MATE_STATE_FILE` | [the state file](#the-state-file), `~/.zcp/hq/state.json` |

The server's environment is `~/.zcp/mate.env` and the launch's keys merged over the container's live
env store, read once at the unit's start: a changed variable reaches a running server at its next
start. The platform's `zeropsSubdomain` reaches the server this way; it is the public origin its
hello names.

## The state file

The server keeps its link's standing and HQ's deliveries for zcp at the path `ZCP_MATE_STATE_FILE`
names, replaced whole in one rename, never holding a credential:

```
{ "link": "linked"|"not-linked", "reason"?: string, "builds": [string], "merged"?: [string],
  "ended"?: [string], "closed"?: [string], "wake"?: [{ "delivery": string, "number": number }],
  "turn"?: { "running": boolean, "at": string }, "chief"?: { "projectId": string } | null }
```

- `link` and `reason` are its link's standing; a link's opening or end changes only these two.
- `builds` names the Preview builds HQ delivered for the Mate to take (HQ's `build` delivery);
  `merged` the delivery IDs of HQ's `merged` deliveries (`main` of a repository of the Mate's
  application moved); `ended` those of `change-ended` (a change of the Mate's merged or closed);
  `closed` those of `preview-closed` (a change of the Mate's has newer work than its latest Accepted
  version); `wake` HQ's `wake` deliveries, each with the change it names. Each list holds the
  latest 32 heard, the latest last, a delivery once.
- The server replaces the file whenever its link opens or closes and whenever HQ delivers one of
  those five, and acknowledges that delivery to HQ only once the file names it. A server that
  advertises previews to HQ writes `ended` and `closed`, and one that advertises their protocol 2
  also `wake` (`docs/spec-mate.md` §2.8e).
- `turn` says whether a turn works in the Mate now: `running` while a run of any of its
  conversations or crews works, on any provider, never while it only waits on its person's answer;
  `at` is when that last changed, RFC 3339 UTC, dated from the Mate's own record so a restart of
  the server never moves it: while a run works, the latest admission or resumption of a working run;
  otherwise the later of its newest run's end and when its newest waiting run began waiting; with no
  run ever, the creation of its run record. The server carries `turn` from its first write while it
  can read its runs, and replaces the file each time `running` or `at` changes.
- `chief` is the `chief` value the server holds from its link: the project of the Chief the Mate
  answers to, `null` for none. The server writes it from its first write once it holds one, kept
  from an earlier link or heard on this one, and replaces the file with a new one before it restarts
  zcp on it. A file without `chief` is a server's that holds none.
- A server whose launch names no file writes none, and hands the variable to nothing it spawns.

## The Observe credential

The server writes `~/.zcp/hq/observe-credential` atomically with mode `0600`, or removes it on
revocation; zcp reads it for each observation and never writes it. Its value is
`zobs.<orgId>.<32 random bytes as base64url>`, used only as `Authorization: Observe …` on HQ's
`POST /api/mate/observe`. It is not the Git credential, a project key, a provider setting or a model
argument, and no `serve` flag or provider environment carries it.

## The lease tell

The server decides which task a lease is for. At binding it runs
`zcp lease task --lease-id <id> --task <taskId> --json`, once zcp's version has the verb, and
tells each lease separately, the next lease of a group included when it binds it. The id of an
agent's lease is `<alias>/<acquiredAt>`, `acquiredAt` exactly as the lease view sent it; a crew
writer's lease may use its acquire's `lease.id`. The id must still name that holding when the tell
is applied.

- Exit 0 answers `{"leaseId":"…","task":"…"}`; the lease keeps that task until it is released, and
  the same tell again answers the record with no write. When zcp already knows of the Mate's open
  change on the branch, it opens the same branch with the task, and the answer also carries
  `opened: {repo, number}`, or `error` when HQ did not confirm that opening.
- Exit 3 answers `{"refused":{"code":"…","message":"…"}}`: `lease_not_found` for a missing holding,
  `task_differs` when the lease already names another task.
- Exit 1 answers `{"error":"…","code":"…"}` when the tell could not be applied.
