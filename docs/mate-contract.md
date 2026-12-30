# The zcp↔Mate contract

zcp (`zeropsio/zcp`) and the Mate server (`zeropsio/mate`) are released separately, on their own
schedules. This file is what each side is built against: the release zcp installs, the launch, the
environment, and the files and commands one side gives the other. What zcp does behind it is
`docs/spec-mate.md`; what the server does behind it is the Mate repository's.

## Version rule

The facts below are **contract 2**. A release declares the contract it satisfies in its `stable.json`
(The release manifest, below); zcp carries `SupportedContract`, and a release declaring a number zcp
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
| C-3 | `T3CODE_ZEROPS_PROJECT_ID` and `T3CODE_ZEROPS_API_HOST` keep their meaning, and a non-empty `T3CODE_ZEROPS_PROJECT_ID` remains the sole Zerops-environment signal ([The environment](#the-environment)). The server links to HQ with the project key it reads from the env store. zcp resolves the same origin without reading the package: `T3CODE_ZEROPS_HQ_ORIGIN`, else production when the live env store reads, else none (spec-mate §3.5) | the fork |
| C-4 | Liveness is `GET {basePath}/.well-known/t3/environment` → `200 application/json` carrying `basePath` | the fork's environment descriptor |
| C-5 | The server binds loopback only and never claims a declared platform port | zcp's launch, the fork's `--host` |
| C-6 | **`/mate` is the server's public prefix, and the hosted client addresses it.** zcp sets it through `T3CODE_BASE_PATH`, and the container's nginx serves only the server's API and WebSocket there. The released artifact carries no web client and `pack` requires none: the client at `https://mate.zerops.io` is hosted, and zcp neither builds, configures, serves nor updates it. Moving the prefix is a coordinated change of zcp and the hosted client | zcp, the hosted client |
| C-7 | The server keeps the Git credential HQ sends it in its memory only, for the `gitFingerprint` its hello reports; it writes no file, and after a restart it holds none until HQ sends one on the next link. zcp neither reads nor names it: what Git presents to HQ is the project key. The new-Mate import writes `MATE_SETUP` beside the project key; the server checks for that name once in its environment or live env store, and without it settles server-initiated stand-up as not due. Why a new Mate's stand-up waits is the server's own word from its link (`/setup.json`: `not_linked` with the link's reason) | the fork, the hosted client (the import) |
| C-8 | `.zcp/dev-servers.json` in the repository root declares the repository's dev servers (`docs/spec-mate.md` §2.8a.1); a start in a lease writes it only to declare its pool's first Preview server; every other server or command a lease starts is that copy's supervisor state | the repository (authored declaration), zcp (classic and first pool entry, lease runtime entry), the supervisor (reads and runs) |
| C-9 | `zcp-devsup`, run by the dev setup's `run.start`, runs the declared servers; its runtime state lives in `$HOME/.zcp/devsup/` and zcp drives it with `zcp-devsup ctl` over SSH (`docs/spec-mate.md` §2.8a.2) | zcp's `cmd/zcp-devsup` |
| C-10 | The envelope's dev-service snapshot carries `stages[]` and `devServers[]`, new keys in the field order of `docs/spec-mate.md` §2.8a.3 | zcp, the fork; the shared fixtures (`docs/spec-mate.md` §2.8a.7) |
| C-11 | A tier names a part by `zeropsSetup` beside its hostname (`docs/spec-mate.md` §2.8a.5) | zcp's composer, HQ |
| C-12 | HQ delivers the IDs of Preview builds it assigns or withdraws on the Mate's link, and the server writes them to `builds` in [the state file](#the-state-file); HQ's `merged`, `change-ended`, `preview-closed`, `wake` and `stage` deliveries reach zcp the same way. The server writes the delivered IDs, and each delivery's value in `deliveries`, without interpreting them | HQ's change record |
| C-13 | **A Mate's project admits its container over SSH.** From the import of the `zcp` container, the project's `sshIsolation` is `vpn service@<container>`: people on the VPN and the container may SSH into every service of the project, app code into none. The hosted client's container import (a birth and Finish setup) updates the platform's own entry just before it imports the container; zcp never writes the project's value and relies on it for SSH into every service. A service's own value holds for that service alone | the hosted client |
| C-14 | **A Mate's project shares its services' variables with its container.** Before the import the press sets the project's `envIsolation` to `service service@<container>` (the platform's own entry, updated, never added; equal already, nothing written). Every service that states no isolation of its own inherits it, and the platform writes its variables into the container's live env store as `<hostname>_<key>`; a service that states its own keeps it. A project the press did not set is brought over by the container at its start (`zcp mate configure`, `docs/spec-mate.md` §2.1), which adds `service@<container>` and keeps every other rule; only `-service@<container>` keeps the container out | the hosted client (the press), zcp (`zcp mate configure`) |
| C-15 | **Every variable Mate or zcp writes on a Mate's container for itself is named under a hidden rule.** The Mate's own vault is the container service's user variables minus two rules of names (`docs/spec-mate.md` §5.8a): in every vault `ZCP_*`, `MATE_*`, `GITEA_*` and `GIT_TOKEN`; in the Mate's own vault also `T3CODE_*`, `VSCODE_PASSWORD` and `*_LEASE_TOKEN`. zcp and the client each carry both rules and they agree, name for name, case-sensitive. A variable either side starts writing on the container for itself is named under one of the rules, or both lists gain its name in the same change | zcp, the client |
| C-16 | **zcp names the tool call that holds the browser.** `/run/zcp-browser/default.call` holds `{"callId","client","since","targetId"}` while a call holds the browser: the calling client's own tool-call id from the `tools/call` request's `_meta`, verbatim (Claude Code's `claudecode/toolUseId`), the client's `initialize` name, when the call took the browser (ms since the epoch) and the CDP target of its own tab. zcp writes it in one rename once the call holds the browser lock and has its tab, and removes it when the call lets go. No file is nobody driving; zcp never writes a guessed or generated id. A server without a reader ignores the file, and a zcp without a writer leaves none, so this fact adds no bump | zcp; the fork |
| C-17 | **The server names the message and who asked for the turn.** The server gives the thread's zcp MCP server `ZCP_SERVING_FILE`. It replaces the file in one rename before each turn and when somebody else writes into the running turn. Line 1 holds the HQ message id or stays empty if no message started the turn. Line 2 holds `ask` only when the turn answers another Mate's ask. Line 3 holds the Zerops user id of the person who asked for the turn themselves. An empty or absent third line means nobody is known; it is also absent while work begun for somebody else, or for nobody, still runs in the thread. At each `zerops_message_mate` send, zcp reads lines 1 and 3 for `serving` and `askedBy` (see `docs/spec-mate.md` §6.10). On `ask`, zcp shows no start card at acquire. The server writes lines 2 and 3 only when zcp lists `serving-ask` in `state.json`. Without that capability, zcp can read the whole file as the id. Earlier readers with the capability ignore line 3, so the contract needs no version bump. Beside it stands `<ZCP_SERVING_FILE>.unread`, for an agent whose running turn takes a person's message in: the id of the newest message it has not read yet, never its words, and empty when none waits. The server replaces it whole in one rename: with the id once the message is in the agent's queue, empty when the agent takes it, at the turn's end and at the session's start. zcp watches it while a call holds and hands the call back while it names an id, once for the same processes (`docs/spec-workflows.md` §3.6). A server without the file cuts nothing, and a zcp without the reader ignores it: no bump | the fork (writer), zcp (reader) |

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

## The handover

A Mate release at or above `HandoverMateVersion` (zcp's constant beside `MinimumMateVersion`) is
started beside the server it replaces. So a restart that keeps the container (a Mate update, its
rollback, `zcp mate restart`) costs the person only two things: the old server's exit and the new
server's opening of its state. A release below the floor is never started this way: zcp launches it
as [The launch](#the-launch) says and replaces it by the fenced exit and the unit's restart
([The updater seam](#the-updater-seam)). The two keys below are environment keys that an older
release ignores, so adding them is no contract bump. zcp passes them only to a release at or above
the floor, and passes both or neither.

- **`MATE_LISTEN_FD=<n>`**: descriptor n is a listening TCP socket on `127.0.0.1:3773`. zcp's
  supervisor binds it once, before it starts the first server, and holds it through every swap and
  every reload of zcp (C-5). The server serves its API on it and binds no API socket itself. `--host`
  and `--port` are still passed and are not read for the bind. A connection that arrives while no
  server accepts waits in the socket's backlog, so between two servers a request is late but never
  refused.
- **`MATE_HANDOVER_FD=<n>`**: descriptor n is a stream socket to the supervisor. The server loads
  its code and then writes the line `prepared\n`. Before that line and until the answer, the
  server must not touch any of these:
  - anything under `--base-dir`, the boot file, the state file or the live env store;
  - a store, a lock or HQ.

  Then it reads. On the line `go\n` it closes the descriptor and starts as any server starts. On
  end of file, or on any other line, it exits at once with status 0, having touched nothing. The
  server bounds neither wait: the supervisor's end closing, its exit included, is the bound. The
  server removes both keys from the environment its own processes inherit.
- **The swap.** zcp's supervisor runs one swap at a time, in this order:
  1. It starts the new server with both keys and waits up to 60 s for `prepared`. If the new server
     ends first, or the 60 s pass, the supervisor kills it. The old server runs on untouched, and the
     swap answers `unprepared`.
  2. It sends the old server the fenced exit (`POST exit {protocol: 2, bootId}`, with the boot id
     whose drain said yes, as the swap's caller names it).
     - On a refusal it closes the handover socket, so the new server ends having touched nothing,
       and the old server runs on. The swap answers `refused` with the server's `why`.
  3. After an accepted exit it waits up to 10 s for the old server's process to end. Past that, it
     ends the old server with SIGKILL: its stores must survive a kill, as after any crash.
  4. It ends every process the old server left behind. Only then does it write `go`, and the new
     server becomes the unit's server.
  5. A new server that ends after `prepared` but before `go` leaves no server. The supervisor then
     ends as it ends after a server's crash, and systemd's start runs the exec rule cold.

  So no two servers ever hold one `--base-dir`. The supervisor is the one place that lets a server
  open it, and it lets the new one open it only after the old one has ended.

## The state file

The server keeps its link's standing and HQ's deliveries for zcp at the path `ZCP_MATE_STATE_FILE`
names, replaced whole in one rename, never holding a credential:

```
{ "link": "linked"|"not-linked", "reason"?: string, "builds": [string], "merged"?: [string],
  "ended"?: [string], "closed"?: [string], "wake"?: [{ "delivery": string, "number": number }],
  "deliveries"?: [{ "delivery": string, "type": string, ...value }],
  "turn"?: { "running": boolean, "at": string }, "chief"?: { "projectId": string } | null }
```

- `link` and `reason` are its link's standing; a link's opening or end changes only these two.
- `builds` names the Preview builds HQ assigned or withdrew. A withdrawal has a fresh delivery ID for the same build.
  `merged` names the delivery IDs of HQ's `merged` deliveries (`main` of a repository of the Mate's
  application moved); `ended` those of `change-ended` (a change of the Mate's merged or closed);
  `closed` those of `preview-closed` (a change of the Mate's has newer work than its latest Accepted
  version); `wake` HQ's `wake` deliveries, each with the change it names. Each list holds the
  latest 32 heard, the latest last, a delivery once.
- `deliveries` carries every one of those five deliveries, and `stage`, with the value HQ delivered it with, in
  the order they arrived, the latest 64, a delivery told again kept in its first place:
  `build {id}`, `merged {repo, sha, stageHead?}` (no `stageHead`: the moved `main`), `stage {repo, stageHead}` (the commit the Mate's
  main's preview of the repository runs, null for none pinned while held; `docs/spec-mate.md` §2.8e Main's preview), `change-ended {number, state}`, `preview-closed {number,
  version}` and `wake {number, previews?, branch?}` (the change's previews word and branch HQ read
  with the wake). zcp reads HQ's whole state for the Mate once at its start and patches that read
  with each delivery it has not applied, in this order, reading only a build, alone
  (`GET /api/mate/preview-builds/:id`). Both HQ reads supply the same taken parts, including each caller's
  selected `main` and each part’s kept `appVersionId` when recorded. The server delivers only the build ID.
  zcp reads whole again only when the list is full and its
  oldest delivery was never applied, when a merge, a stage or a build names a repository the read does
  not list, on every `wake` (a press asks the change's previews word and branch as HQ holds them
  when it answers, which the value may lack or a patched read hold stale), at the first delivery
  after the link opened and at one written while HQ answers that read (the Mate may have moved to another application meanwhile, and no delivery
  names its application), on a delivery of a type zcp does not know, on every `preview-closed` (the read zcp
  holds may still list a build of the change that has ended, which would keep its preview), or on every
  `change-ended`: an end also moves HQ's answer for the change's branch
  (which settles its dev copies and refs, DP-34) and the changes work can start from, which the
  delivery does not carry, so a patched read must never stand for the end. HQ alone holds a repository's facts (its origin, its first-version verdict) and no
  delivery carries them, so a repository made after zcp's start is learnt by that one whole read,
  which lists it; its later deliveries patch again. Patched past it, a build of the new repository
  would never find its `main` and stay queued. A file without `deliveries` is a server's that names ids alone,
  and zcp reads HQ whole on each new id there.
- A `stage` delivery can signal permission to create missing services even when the commit stays the same.
  zcp reports the services that main needs through `PUT /api/mate/services` (HQ's `spec/mate-link.md`, Service asks).
  HQ owns permission. While a service waits, main's preview keeps its last version and Preview builds can proceed.
- The server replaces the file whenever its link opens or closes and whenever HQ delivers one of
  those six, and acknowledges that delivery to HQ only once the file names it. It always
  writes `ended`, `closed` and `wake` (`docs/spec-mate.md` §2.8e).
- A wake is a standing fact: `wake` names it until 32 later wakes push it out, and every read zcp
  takes carries the list as the file stood before HQ was asked. Which wakes it worked zcp keeps in
  its own state directory, not here, so a reload or restart of zcp neither works a wake twice nor
  misses one the server acknowledged meanwhile. Each entry is `{delivery, number}`: a wake wakes
  what the change's `open` is, its previews or its Draft's dev copies, never both
  (`docs/spec-mate.md` §2.8e).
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

## The origin tell

zcp asks nothing outside GitHub: it records the address as kept in Mate itself. The tell stays for a
card an older zcp opened. Outside GitHub HQ records no origin, so the person's answer on an origin ask's card (Keep in Mate)
is the only record of it, and the server owns it. Once the person answered such a card, the server
runs `zcp origin answered --repo <repo> --url <address> --json`, once zcp lists `origin-answered`,
with the repository and address the ask named. zcp ends its open ask of that address and lets the
address go, so the parts' birth the ask held goes on. The tell is safe to repeat. A GitHub address's
ask is never ended by it: HQ's record of the person's pick ends that one.

- Exit 0 answers `{"repo":"…","url":"…","ended":true}`; `ended` is false when no ask of the
  repository was open (the tell repeated, or the agent withdrew it first). Either way zcp keeps the
  answer, so a later plan whose task names the address is not held by it. `--repo` is HQ's
  repository name as the ask named it (or a wired pair's hostname).
- Exit 3 answers `{"refused":{"code":"…","message":"…"}}`: `on_github` for a GitHub address,
  `ask_differs` when the open ask of the repository names another address (it stays open).
- Exit 1 answers `{"error":"…","code":"…"}` for bad usage, an address with credentials, a query or
  a fragment, or an ask record that did not read.

## The value asks

The server owns the cards that ask a person for a value: `zerops_env action=request` for the Mate's own
vaults, `zerops_propose_env secret=true` for its stage or production. Once zcp lists `value-asks`, it
asks and tells zcp two things about them. No value is in either.

Two fields of `zerops_env`'s own answers settle a card too; an older zcp sends neither. `stored[].empty: true` says
that the key was stored with no value, so its ask stays open. `withdrawnAsks: [{"key":"…","scope":"shared"}]` on a
delete names each open ask the delete closed (`serviceHostname` beside `"scope":"service"`).

`zcp ask held --key <KEY> [--service <hostname>] [--environment <projectId>] [--replace] --json` answers
whether an open ask's value is there now, whoever set it: the service's own with `--service`, else the
project's; in the stage or production `--environment` names, as HQ answers it, a Shared value a service reads
among them, else in the Mate's own project. An empty plain variable a person can write is no value: it is not held, while an empty line of a service's `zerops.yaml` is. `--replace` marks an ask for a new value over a held one of the Mate's own: held is then a value
written since the ask. It writes nothing.

- Exit 0 answers `{"held":true}` or `{"held":false}`. In a stage or production `"leftEmpty":true` beside
  `"held":true` says the variable stays empty there on purpose, by a person (a release or a Stage's "Leave empty") or main's recipe: the ask is
  over, and the agent hears that no value comes. `"recipe":true` beside `"held":false` says it is not there yet and main's recipe gives it: Mate writes it with
  the next release or that Stage's next Update, so nobody is asked, the ask is over, and neither the card nor the agent hears that it is set.
- Exit 1 answers `{"error":"…","code":"…"}` for bad usage, a place that could not be read or a service that does not run there yet, which is
  never "not held".

`zcp ask declined --key <KEY> [--service <hostname>] [--environment <projectId>] --at <RFC 3339> --json` tells zcp
that the person declined a request. Send the time the card opened so an old card cannot end a newer ask.
The tell is safe to repeat. A repeat request asks nobody until the agent asks again on purpose.

- For the Mate's own vault, omit `--environment`. No later hand-over brings a declined value and no required
  step asks for it. The server reports *Leave empty* as a decline too.
- For a stage or production, pass its project id in `--environment`. The id must match `[A-Za-z0-9_-]+`.
  zcp keeps the decline even if it has no record of the ask. HQ keeps *Leave empty* as an answer.
  Send no decline for it. If zcp lacks this flag, it reports bad usage.

- Exit 0 answers `{"key":"…","declined":true}`; `declined` is false when that ask is not
  open (the tell repeated, or the agent asked anew since the card opened).
- Exit 1 answers `{"error":"…","code":"…"}` for bad usage or a record that could not be written.

## Touchpoints

The Mate and zcp meet at these points and no others; anything else is a violation and needs this
list changed first.

- the envelope carried in tool results (`docs/spec-mate.md` §1);
- the Mate's lifecycle: zcp starts the server as The launch says and stops it; asks it "may I
  restart you now?" on its loopback updater (The updater seam); and observes its process, its boot
  file (`ZCP_MATE_BOOT_FILE`) and its version on the local port (`docs/spec-mate.md` §2.1a). The
  server refuses to start on state a newer version wrote; zcp never reads or touches its state;
- the `zcp` commands the server runs (below);
- the agent sign-in flag the server writes through the Zerops API (`docs/spec-mate.md` §8.1);
- the agent-browser daemon's published stream port, `~/.agent-browser/default.stream`, on
  localhost: read by the Mate server, never written by it, unknown to zcp;
- two conventions the Mate reads: the `ZCP_AGENT_OAUTH_*` / `ZCP_AGENT_TOKEN_*` flags and
  `ZCP_API_KEY` values, and the presence of `MATE_SETUP`, in the platform env store
  (`docs/spec-mate.md` §8.1, §3.5, C-7; the marker checks variable names only), and the
  `/var/www/<host>` sshfs layout (`docs/spec-mate.md` §6.1);
- files the Mate writes and zcp reads: the Observe credential and the state file (above), and
  `~/.zcp/hq/state.lock`, which `zcp service start mate` holds while it supervises the server.

## The commands the server runs

The Mate server spawns `zcp` with no argv outside this list. A command a later zcp release added is
used behind the gate its row names. Section numbers are `docs/spec-mate.md`'s, DP numbers
`docs/spec-workflows.md` §8's.

| argv | For | Gate |
|---|---|---|
| `mate status` | what is installed and available, for the screen (§2.1a) | |
| `mate update` | a person's "update now" (§2.9 MU-2); never `--force`, an operator's verb | |
| `mate update --request <id> [--targets mate[=<v>],zcp[=<v>]] --json` | a person's Update under the loader ([The release loader](#the-release-loader)) | `state.json` exists |
| `mate restart --request <id> --json` | a restart on the committed Mate under the loader | `state.json` exists |
| `mate configure` | the steps that need the Mate's key (§2.1), once the key arrives in a Mate started without it | the zcp release that has it |
| `studio console serve` | the loopback data console the server hosts and brokers (§5.7) | |
| `version` | which zcp runs, read for the gates | |
| `lease acquire --pool <pool> --branch <branch> [--repo <repo URL>] --json` | a crew writer's copy at Apply, with optional `recovery` text on success (DP-39) | the zcp release that has it |
| `lease release --branch <branch> [--repo <repo URL>] --json` | a branch's release, with optional `recovery` text per released copy (DP-35) | |
| `lease release --lease-id <id> --json` | a crew writer's copy at removal (DP-40), or one bound lease on archive (DP-35) | §6.3 |
| `lease release --pool <pool> --branch <branch> [--repo <repo URL>] --if-held --json` | a crew writer's copy at removal when the Mate recorded no id for it (DP-40) | the zcp release that has it |
| `lease holds (--lease <alias> \| --service <hostname>) --path <linked checkout> --json` | the files only a crew copy's folder holds, before it is deleted (DP-35) | the zcp release that has it; a failed call is not known, and the folder stays |
| `lease task --lease-id <id> --task <taskId> --json` | a task's lease at binding (The lease tell) | the zcp release that has it |
| `origin answered --repo <repo> --url <address> --json` | the person's answer to an origin ask outside GitHub (The origin tell) | `origin-answered` |
| `ask held --key <KEY> [--service <hostname>] [--environment <projectId>] [--replace] --json` | whether an open card's value was set meanwhile (The value asks) | `value-asks` |
| `ask declined --key <KEY> [--service <hostname>] [--environment <projectId>] --at <RFC 3339> --json` | the person's decline of an asked value (The value asks) | `value-asks` |
| `where [--lease <alias>]... --json` | a run's start (§2.8c) | W-5 |
| `inventory --json` | §2.8d | `inventory` |
| `node-heap <host>` | Node's heap for a crewmate's setup and check (§6.9); any other end than exit 0 is an unread one | the zcp release that has it |
| `git <host> ls-remote` | a checkout's remote health (§6.8) | |
| `git <alias> fetch origin refs/heads/<branch>` | brings the copy to the Draft's head before the run's first task there, and the Mate's own copy to each head handed to the Draft during the run | |
| `git <alias> fetch origin --stdin` | the object ids, one per line on stdin, of the file contents the copy's blobless clone lacks for that head, in one call before its tree moves there; at most §6.8's 1 MiB of stdin | |
| `git <alias> push origin <commit>:refs/heads/<branch>` | a crew writer's copy only: hands a landing's head, and the run's verified head at finish, into the Draft's branch (DP-33); a crew run on main pushes the dev service's verified head at finish to a new branch of its own | |
| `git <host> fetch origin +refs/heads/*:refs/remotes/origin/*` | a crew run on main, before its first task: every branch of the origin into the dev service's remote-tracking refs, so its checked-out main moves to the origin's main only where a branch holds each commit beyond it | |

Every `git` command runs in the Mate's container, never by git in the dev service (§6.8). The three on
`<alias>` serve a crew run: in an open Draft, `<alias>` is a lease alias a crew writer's copy holds
(DP-39) or the Mate's own lease of that Draft's branch (the copy whose dev server serves the Draft's
address); on main, it is the dev service the crew lands on, as `<host>` is. The push is never forced:
no `--force`, `--force-with-lease`, `-f` or `+` refspec, and a push Git refuses as non-fast-forward is
the answer. The `+` of the fetch of every branch forces only the dev service's own remote-tracking
refs, never a branch of the origin.

## The release manifest

The fork's release workflow publishes, next to the tarball, a release asset `stable.json`:

```json
{ "version": "0.16.0", "asset": "zerops-mate-0.16.0.tgz",
  "url": "https://github.com/zeropsio/mate/releases/download/v0.16.0/zerops-mate-0.16.0.tgz",
  "sha256": "<64 hex>", "size": 21690443, "contract": 2, "publishedAt": "2026-10-26T18:08:45Z" }
```

zcp reads it at `https://github.com/zeropsio/mate/releases/latest/download/stable.json`, GitHub's own
"latest release" redirect, as is: GitHub caches that redirect by its URL and names the previous release
for about two minutes after a publish, which a read accepts (a query of its own on every read spent the
Mates' shared anonymous GitHub limit: HTTP 429). A release marked *pre-release* is never "latest": an
operator marking a faulty release so ends its offer to the Mates that have not taken it, and a Mate that
already runs it is fixed forward by the next release, never moved back. An older zcp ignores additive
manifest metadata.

| Check | Rule |
|---|---|
| `contract` | must equal `mate.SupportedContract` (Version rule). A manifest declaring a contract zcp does not know is refused with a message naming both numbers: the one case where an old zcp deliberately stays on the Mate it has. |
| `version` | must be ≥ `mate.MinimumMateVersion`, the oldest release zcp still drives; it moves only when a contract fact changes. A manifest below it is refused. |
| `sha256` | the downloaded tarball must match it: damage detection, nothing more. |

**There is no trust chain, by decision.** The container installs zcp from a GitHub release over TLS
with no signature; a manifest digest compiled into zcp would guard the Mate alone against an attacker
who could replace assets in `zeropsio/mate` but not in `zeropsio/zcp`, which is not a boundary anyone
defends. The boundary is the GitHub organisation: 2FA, protected `v*` tags, who may push them. If
the product ever needs build provenance it is done for both repositories at once (Sigstore keyless
with GitHub OIDC), never with a key held in a repository secret: whoever can edit the workflow can
sign with that key.

**The flags are tested where they change.** The fork's CI asserts that `mate serve --help`
advertises every flag of C-2; a flag added on either side goes through a contract bump.

**Release order is Mate first.** Publish the stable Mate artifact and `stable.json` before releasing a
zcp that raises `MinimumMateVersion` or changes `SupportedContract`. Both zcp's local release target
and its release workflow fetch the published stable manifest and refuse to publish unless its version
reaches the floor and its contract equals `SupportedContract`. The release check uses the canonical
stable channel, never a container's manifest override or recorded read; a prerelease of the floor
sorts below it and cannot authorize publication.

## The release loader

In a container the release loader owns (`/var/lib/mate-loader/state.json` exists; its files, requests
and units are the loader's contract, `zeropsio/mate-loader:docs/contract.md`), zcp writes no binary,
starts no Mate and asks nobody for versions:

- `zcp mate update [--request <id>] [--targets mate[=<v>],zcp[=<v>]] [--json]` writes an `update`
  request (targets an object of bare versions, "" the newest offered when the update starts, a leading v
  dropped) under the caller's id and returns once the request is durable in the inbox (that rename is acceptance);
  `--wait` then waits for its receipt (0 committed, 1 failed, 3 undecided). No `--targets` moves both;
  `newest` is the newest offered when the update starts, so a release while it waits on a busy Mate moves it. `--automatic` only wakes the loader.
- `zcp update [vX.Y.Z | <dev zcp>]`, `zcp mate update <dev tarball>` (a `dev` request with
  `artifacts: {<comp>: {path, version}}`, the version the binary reports or the tarball's package.json
  names; keep the file until the receipt is done), `zcp mate restart`,
  `zcp mate pin [--end]` and `zcp mate hold-local` are the loader's `update`, `dev`, `restart`,
  `pin`, `pin-end`, `hold-local` and `release-local` requests, accepted and waited the same way.
- `zcp update run`, `zcp service start mate` and `zcp mate fuse` only wake the loader.
- `zcp init` with `ZCP_MATE_ENABLED` false writes an `off` request; with it true it writes the Mate's
  environment and an `on` request. It asks whatever `state.json` says, because an opposite request can
  still wait in the inbox. An init that has just installed the loader asks for no `on`.
- `zcp selfcheck --mate` is the loader's smoke of a staged zcp: `state.json` readable at schema 1
  and the live environment store readable; no floor or contract (the planner owns pairs). Exit 0, or 1 with the reason on stderr; it
  writes nothing.
- `zcp capabilities --json` prints `{"contract":N,"capabilities":[…]}`, the same list `mate status`
  reports; the release workflow writes it into zcp's `release.json` and the loader publishes the committed
  zcp's list in `state.json`.
- `zcp work` is `zcp-work.service`: the side work `service start mate` ran beside the server (status
  file, the Mate's state watch, previews, pools, dev git, stand-up), without a server. It says
  `READY=1` once constructed (the Mate's state lock taken, the side work set up). A panic in any of it ends the
  process by SIGABRT, never with exit 2, which the unit does not restart. Once the loader
  has committed its zcp it writes the agents' `zerops` server entries (OpenCode's, Codex's, Claude's; nothing else of
  theirs) and zcp's rules file.
- `zcp mate status` reads the committed pair from `state.json` and prints the file whole under
  `loader` (no `updater` key), and its stage is up only while `serving` names a version; an unreadable `state.json` is its `error`, never an empty install.

Without `state.json` (a container not crossed yet) the zcp that container committed before the cut runs
the updater seam below until the container crosses.

**The crossing.** A linux/amd64 zcp built with the loader's files (`tools/fetch-loader-assets.sh`
fetches `mate-boot`, `mate-loader` and the loader release's `release.json` at
`internal/crossing/loader-version`, that `release.json` by the sha256 in
`internal/crossing/loader-release.sha256`) crosses only through `zcp cross-loader`, which runs `zcp cross-loader run` in the transient unit
`mate-cross`: it checks `mate-boot`'s and `mate-loader`'s size and sha256 against the carried
`release.json` (integrity; nothing is signed), stages the three files for `mate-boot install --from`,
stops `zcp-update.timer` and `zcp-mate-fuse.timer`, writes `import.json` once (last-good zcp and
Mate, rollback marks, dev pin, pending requests) and refuses, starting those timers again, when today's
updater has a transaction in flight, when the committed Mate's package.json declares no
`mate.contract` or when the last-good zcp is not the crossing zcp. It then runs `mate-boot install
--from <dir>` (which enables and wakes the loader; on failure the import is deleted and today's timers
start again) and waits until the loader's first run has folded `import.json` (`state.json` there, the
import gone). Only then it stops, disables, removes and masks `zcp-update.*` and `zcp-mate-fuse.*`,
masks `zerops@mate` without stopping it (the loader drains it), points `~/.local/bin/zcp` (when present)
at `/usr/local/bin/zcp`, leaving `~/.zcp/zcp/last-good` as it is, and wakes the loader. Until the import
is folded today's server stays enabled, so a reboot still starts a Mate; running `zcp cross-loader`
again resumes from what is on disk. A forced update pending in today's updater imports as an ordinary
update; the operator forces it again with `zcp mate force` once the loader's handover waits on a busy Mate.

A Mate container also crosses itself from the cut zcp (Self-crossing, below). An operator may still cross a Mate at once with `sudo zcp cross-loader`.
`sudo zcp cross-loader --reinstall` on a crossed container re-runs
`mate-boot install --from` the carried files in the same transient unit (checked, idempotent, units
rewritten, the serving slot untouched) and wakes the loader; on an uncrossed one it refuses.

**Crossing, group by group.** What brings each container to the loader, what its person sees and how a
failure retries. The cut is the zcp release without today's updater; `hq operator
crossing` (mate-hq docs/operations/releases.md, Crossing) lists every Mate and counts `not_crossed`.

| group | what crosses it, and when | what the person sees | failure and retry |
|---|---|---|---|
| running linked Mate, born before this zcp | the operator, after this zcp is released: `hq operator mate-command --org <orgId> --project <projectId> --operator <name> --timeout-ms 600000 -- sudo zcp cross-loader` for each Mate the crossing list names, the test organisation first | nothing during the import; the loader then drains the Mate like an update (a running turn is waited for), the same versions come back | refused before install (a transaction in flight, no `mate.contract`, last-good not this zcp, files that do not verify): today's server and timers keep running; the operator runs it again. Failed install: the import is deleted, today's timers start again. The loader's server failing its first start (a failed slot unit, at once) or hanging past 90 s: the crossing reports "crossing failed" with the loader's journal lines and exits non-zero; nothing is rolled back and the Mate is fixed forward; today's units are retired only once the loader's server serves |
| stopped Mate (Zerops-stopped, or its container off) | none while stopped (mate-command reaches only a linked running Mate). At its start before the cut: today's updater takes the newest zcp, then the operator crosses it. After the cut: today's updater's first tick of the cut zcp crosses it (below) | its Mate starts on today's server; with the cut, the self-crossing follows within minutes | as for a running Mate; the self-crossing retries at the next tick |
| unlinked Mate (no HQ link) | the operator over SSH: `sudo zcp cross-loader`; after the cut the self-crossing | as above | as above. The crossing list counts it crossed only once its loader asks with a key HQ admits; a keyless one stays `not crossed` there |
| pool stock born before this zcp | is a today's Mate: once claimed and running it is a running Mate above; unclaimed stock is not in the crossing list. After the cut the self-crossing crosses it on the first tick after its start | nothing | as above |
| pool stock and births after this zcp | `zcp init` at its first start installs the loader from this zcp's carried files (birth, `state.json` there); never crossed | nothing | a failed birth leaves today's install path and retries at the next start |
| standalone zcp (no Mate) | nothing: no Mate, no loader, no crossing | nothing | — |

**Packed assets.** A zcp, Mate-loader release lists each binary twice in `release.json`: the plain one and
`<name>.zst` (`zstd -19 --long=27`, about a quarter of the bytes) with `"encoding": "zstd", "of": "<name>"`,
after the plain ones. A loader from 1.4.0 stages the packed asset (decoded with a window up to 128 MiB, then
checked against the plain asset's size and sha256) and falls back to the plain one on any failure; an older
loader picks the first platform match, the plain binary. zcp's `zcp update` (internal/update take) and
`install.sh` (where `zstd` is) take the packed asset the same way; today's in-place updater
(`StageBinary`) takes `zcp-linux-amd64` and its `.sha256` by name, unchanged. HQ copies every asset and
counts plain and packed apart (eight each). The plain assets stay until every Mate runs loader 1.4.0 or newer
and none is uncrossed (HQ's fleet versions, mate-hq docs/operations/releases.md), and install.sh
requires zstd (TODO(raw-end) in .github/workflows/release.yml).

**Self-crossing (legacy, with the cut only).** The cut zcp has no in-place updater. In an uncrossed Mate
container with today's last-good, the first verb it runs starts the operator's crossing (`zcp cross-loader
run` in `mate-cross`, not awaited) from one verb only: the old timer's own `zcp update run`, which runs
inside `zcp-update.service` and so beside no run of today's updater (systemd runs one at a time). Every other
verb that would cross (`zcp init` at a container start, a person's `zcp update`, `zcp mate update` or `zcp mate
pin --end`, the old `zcp mate fuse` timer) starts no crossing: it starts that service's tick now
(`systemctl start --no-block`, a no-op while a run is under way), says the container crosses on it
(<=60 s) and, for a person's verb, to run it again once it crossed; its command line is not read for it.
Same refusals and retry as the operator's crossing, with one difference: once the cut zcp is last-good no
updater is left, so a transaction, round or request today's updater left open carries on into the import
instead of refusing (a request made after that run took its requests is dropped; the person presses again).
The cut zcp's `zcp mate status --local` fails in an uncrossed container it cannot cross (no loader files that
verify, or a committed Mate without `mate.contract`): that is today's updater's judge of a committed zcp, so it
rolls such a zcp back and stays the update owner. A
Mate at work (its readiness not ready, or no readiness answer) is busy at once: nothing drained, nothing changed; a zcp whose loader files do not verify, or a container with
no last-good, names the operator's crossing instead. It ships with the cut, after the manual crossing has
proven itself on running Mates, and is removed about a month later (TODO 2027-01-14 in
`cmd/zcp/update_cross.go`) when the crossing list shows no Mate not crossed and none `org absent`.

## The updater seam

In a container not crossed yet, the zcp it committed before the cut updates zcp and the Mate in place
with one unit, `zcp-update.service` (`docs/spec-mate.md` §2.1e); this zcp carries no such updater.
This is the seam that updater and the Mate server agree on, kept until the crossing list names no
container not crossed.

The question "may I restart you now?" is the server's loopback updater
(`http://127.0.0.1:3773/api/mate/update/`). **Protocol 1:** `GET readiness` answers `{protocol: 1, version, bootId, ready, blockers}` once the
server reached command readiness, `blockers` being the Mate's own words on what keeps it from idle;
`POST drain` with `{version, deadlineMs: 600000, automatic}` answers `{protocol: 1, drained, bootId,
why?}`, `drained` once it stopped taking work; `why`, sent with `drained: false`, is the Mate's one
line on what it waits on or why it refuses, optional (zcp never requires it), at most 300 bytes on
the wire: zcp decodes at most 4096 bytes of either answer; a drain answer it cannot decode is no
answer and records nothing, a readiness answer it cannot decode leaves `why` empty. The Mate lets an
operator's force pass one kind of blocker: one whose text, after an optional leading `<id>: `, starts with `native resume `
or is exactly `unresponsive run`. The first is the Mate's words for "a restart would
not resume this conversation's native session", the second for a turn that stopped answering with no
call open, which the restart cuts and continues (since Mate 0.16.900); the Mate keeps both for such
blockers only. Every other blocker, an unknown
one included, is live work. Only an operator's forced update (`docs/spec-mate.md` §2.1d) sends the force; zcp reads
neither answer's words, so both stay opaque to it.
An automatic question leaves the server open and waits up to 10 minutes for it to be idle and quiet,
under the organization's policy; a person's question stops intake at once. Not now (a refusal, the
deadline, no answer) is followed by `POST cancel`, which reopens what the question closed and makes
the server re-read `zcp mate status --local`; a yes whose restart never comes is reopened the same
way, and the server reopens by itself after its own bound. A keep run is not started again while one
is waiting, so a busy Mate is never closed by being asked.

**Protocol 2** adds the fenced exit, the forced drain, the candidate and its status.

**Only `exit` is protocol 2.** `GET readiness`, `POST drain` and `POST cancel` keep answering protocol 1;
zcp accepts 1 or 2 in each. Every Mate zcp starts is at least
`MinimumMateVersion`, which has `exit`, `force` and the candidate's closed
admission, so zcp never probes for them.

- **`POST drain` gains `force: true`** (optional, absent means false). With it the server passes the
  overridable blockers (one that starts with `native resume ` or is `unresponsive run`, or whose text
  after the first `: ` does or is, protocol 1) and only those: `drained: true` once the
  other blockers are clear, otherwise `drained: false` naming the rest in `why`. A running turn is
  never overridable, and the Mate seals its engine on that same forced view. This replaces zcp's readiness-then-attended-drain sequence of the forced update.
- **`POST exit` `{protocol: 2, bootId}`** is the fenced exit. In one synchronous step of its event
  loop the server checks that `bootId` is its own boot id and that the drain it answered `drained:
  true` still holds (not cancelled, not past its deadline, not reopened); if both hold it latches
  `exiting` (admission closed for good in this process, no cancel or drain reopens it), answers
  `200 {protocol: 2, exiting: true}` and then shuts down gracefully (The launch's stop: stores closed),
  exiting with status 0. Otherwise it answers `409 {protocol: 2, exiting: false, why}` and changes
  nothing. A second `exit` while exiting answers the same 200. The updater watches the unit until the
  process has ended and systemd holds off its next start (`auto-restart`), then restarts it at once:
  a manual restart skips `RestartSec=3`, which stays the brake of a crash loop. A unit that started
  again or stopped meanwhile is left as it is, and after 15 s systemd's own start (`Restart=always`)
  stands; nothing else restarts a Mate that answers.
- **A Mate update swaps when both sides allow it.** The updater asks the supervisor for
  [the swap](#the-handover) in place of `exit` when two things hold: the supervisor holds the
  listening socket (its server was started at or above the floor), and the version the exec rule
  names is at or above `HandoverMateVersion`. This covers a Mate candidate and its rollback alike.
  The swap's answers map to the updater's moves:
  - `refused`: the same as a refused `exit`, so the updater drains again.
  - `unprepared`: the candidate could not even load its code, so the updater sends the fenced
    `exit` as above, and the unit's restart judges it cold.
  - Otherwise the updater waits for the next boot as after `exit`.

  `zcp mate restart` is the same swap to the version that runs, asked after a drain
  (`docs/spec-mate.md` §2.1e).
- **A zcp update reloads zcp and never ends the server.** For a zcp candidate, and for its
  rollback, the updater sends no `exit`. Once a drain it asked in the same run answered `drained:
  true` (the drain's hold, 10 minutes, outlasts the run, so it is the reload's fence) it sends SIGHUP
  to the unit's main process (`systemctl kill --kill-whom=main --signal=HUP`). The supervisor ends
  the work it runs beside the server, as a restart of the unit would, and execs the zcp the exec rule
  names for this boot, else last-good, with the server's pid in `ZCP_ADOPT`. Exec keeps the pid, so
  the server stays its child: the new zcp adopts it, takes the state lock and its side work again, and
  supervises it as before. The server, its boot id, its HQ link and every turn run on; its admission
  stays closed by the drain's hold until the commit's `cancel` (or the clear's cue after a
  rollback). The judge reads the zcp the unit's main process runs, as before. A candidate that crashes
  ends the unit instead: systemd's start runs the exec rule, and a loop rolls back as before.
- **`ZCP_UPDATE_CANDIDATE=1`** in the server's environment marks a boot under judgement: zcp's
  supervisor sets it only while it runs a candidate (zcp, Mate or both). Such a server starts and
  answers readiness as usual (with a blocker `candidate: awaiting the updater's verdict`, so `ready` is
  false even after a drain) but admits no work from boot, until zcp's `POST cancel` after its commit,
  which drops the database snapshot and only then opens admission for the rest of this boot. A drop
  that fails answers `{protocol: 1, reopened: false}`: the server stays a candidate, and zcp counts the
  commit's open as not done and posts it again on its next run. The bound is zcp's judge deadline (5 minutes): a candidate never opened is exited
  and rolled back by zcp. A server without the variable admits work from boot. The only `cancel` a
  candidate receives is its commit: zcp posts no phase cue while it judges, and a rollback drains the
  candidate and exits it with no cancel.
- **The server's database under a candidate.** Before a migration the server writes a snapshot of its
  database (`VACUUM INTO` a temporary file, renamed), named by the tuple of every migration chain's
  highest applied id, and migrates in one transaction. A server that meets a database newer than
  itself restores the snapshot its own tuple names, or refuses to start when none exists. Only a
  candidate takes a snapshot; the commit's `cancel` drops it, so a committed migration is never undone
  by a later restore, and a boot without the variable that restores nothing drops every snapshot. zcp
  depends on none of this. zcp still
  never reads, copies, moves or restores the server's state; the snapshot is the server's own.
- **The version the server runs is the updater's choice:** `zcp service start mate` starts the Mate
  version `~/.zcp/zcp/update.json` names in flight for this boot, else the Mate's `last-good` (in a
  container the loader owns, the loader's, The release loader). The server writes no version link.
- **Status protocol 2.** `zcp mate status --json`'s `updater` becomes `{protocol: 2, phase,
  runningVersion, failedVersion?, zcpVersion, to?, postponed*}`, with `phase` one of `idle`,
  `postponed`, `updating` (`to`: `zcp <v>`, `mate <v>` or both, comma-joined), `rolled-back`
  (`failedVersion`) and `broken`. The server passes the updater object through to HQ as it is
  (`operator.update.automaticPhase` carries `phase`); an unknown phase is shown as it is, never refused.
  zcp posts `cancel` after every phase change outside judging, the server's cue to re-read `zcp mate
  status --local`. `exit` ends the server through
  its graceful shutdown: sockets close with 1012 (restart), as on SIGTERM.
