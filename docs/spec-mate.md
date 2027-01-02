# Spec: Zerops Mate (`mate`)

Zerops Mate — `mate` in code, paths and unit names — is a fork of the open-source T3 Code that rides inside the `zcp` container. Its server runs
next to nginx and spawns the coding agent (Claude Code, Codex) with ZCP's MCP
tools attached; its client — web, desktop, mobile — is the product surface a Zerops user signs
into. Because the agent operates the project through the same `zerops_*` tools an agent in a
terminal uses, mate's UI is not a second control plane: it is a **reader** of what those tools
report. That reading contract is what this spec owns.

The zcp-facing seam is described here without requiring private documents. The companion HQ
architecture lives at `docs/architecture/README.md` in the private `zeropsio/mate-hq` repository
when that document is available.

- Boundaries — the three rules every later section obeys, who owns which fact, and where the
  closed list of mate↔zcp touchpoints lives — §0.
- Delivery — how the mate bundle gets into the container, the supervised process, nginx, the
  `/mate/` base path, readiness — §2.
- Trust and credentials — the credentials the `zcp` container holds, what zcp and the Mate's server
  present and never forward; the model is HQ's — §3.
- What zcp gives a Mate's surfaces — the browser and the call that holds it, the data console,
  vault asks and the Mate's own vault, pages, the origin and mirror asks — §5.
- Git — each mounted dev service is its own repository, reached over a multiplexed SSH
  connection rather than the sshfs mount — §6.
- Agent sign-in — the platform flag zcp and the Mate server share, and the agent configs zcp
  writes — §8.
- Related: `docs/spec-workflows.md` (the envelope/plan/atom pipeline that produces the
  state), `docs/spec-work-session.md` (per-PID session, compaction survival).

---

## 0. Boundaries

Four rules bound every later section. A section that describes another mechanism is superseded
by the ownership table below.

1. **Identity is the client's.** The user's Zerops token exists only in the client. The client
   reads and writes the platform with it: organizations, projects, services, processes, subdomains,
   user-data, and the platform's push channel. HQ sees the access token at sign-in and renewal, for one
   identity read, and in the body of a verb that decides on a role, for that verb's one fresh read,
   and keeps nothing (§3); a Mate's server never sees it. The container's project
   key is the project's: zcp operates the project with it, and the mate server uses it for its own
   flag write (§8.1) and presents it only to HQ, in its link's first frame (§3.5).
2. **Mate's clients reach the container only through the mate server.** Threads, the agent, git,
   the browser viewport. The platform provides SSH separately.
3. **zcp does not distinguish its caller.** Two entry points, stdio MCP and CLI. No layer exists for
   mate; mate adds no dependency to zcp. zcp knows mate as a unit it installs and supervises (§2),
   as a reader of the envelope it already emits (§1), and as CLI subcommands mate spawns. `zcp
   studio watch` is the Zerops Studio extension's transport; mate does not consume it.
4. **Recover automatically; never let a clock or a hidden fix stand in for an owner's answer**
   (the owner: "problém mám s automatickými opakováními jako třeba to, že se na FE
   nastavilo a čekalo, že něco proběhne do 30 min, nebo že se magicky dělo něco v Gitee — ne to, že
   se něco automaticky opakuje a vyrovnává se stavem, který vzniká, a je to jeho legitimní řešení,
   jako že se automaticky obnoví session"). Wanted, in the client, the server and zcp alike:
   recovery with clear logic — renewing a session, reconnecting, re-subscribing, re-reading, running
   an idempotent step again after a transient failure (the network, a timeout, a 5xx, the network
   back, a tab woken) — bounded in rate, not in count (a backoff up to a steady cap), paused while
   nothing needs it, visible while it runs ("Reconnecting…", with a way to try now), and ended
   only by a definitive refusal, visibly, with a manual _Try again_. Forbidden: a clock
   standing in for an owner's answer ("after 30 min assume it ended"); a side effect nobody asked
   for — a timer that silently compares and fixes, the Gitea era's magic; retrying a definitive
   refusal; and repeating a non-idempotent side effect without first reading its own handle.
   One clock may act, by the owner's word: a change's
   previews, and each dev pool of a Mate, sleep when nobody used them for an hour, found by a sweep
   at every :00 and :30 UTC, the first of them at least five minutes after zcp's service starts
   (§2.8e *Sleep and wake*, §2.8f). Sleeping only stops them, keeping
   their build, address, leases and files, and only a press wakes them. Idleness alone acts on
   nothing else: an acquire that needs a place in a full pool may take the copies nobody used
   for a day, and says so (docs/spec-workflows.md §8 DP-9).

Every fact has one owner and one path to the client:

| Fact                                                   | Owner                                                                                      | Path to the client                                                                                                  |
| ------------------------------------------------------ | ------------------------------------------------------------------------------------------ | ------------------------------------------------------------------------------------------------------------------- |
| identity                                               | Zerops API, user token                                                                     | client; HQ at sign-in and renewal (§3)                                                                            |
| membership, roles                                      | Zerops API: the person's token for the client and HQ's verbs, the project key for the Mate | client over the Zerops websocket (§3); HQ per verb, one fresh read (§3), and per ticket (§3) |
| what exists in the project, its status, its subdomains | Zerops API, user token                                                                     | client projection                                                                                                   |
| live platform observations                             | native platform websocket plus direct bootstrap/repair, user token                         | shared client read model                                                                                            |
| what the platform is doing now                         | Zerops API, user token                                                                     | client overlay                                                                                                      |
| where the agent is in the workflow                     | the envelope in a tool result                                                              | mate server reducer → lifecycle feed (§1)                                                                           |
| where the work stands, for an agent starting a turn | zcp, one read (`zcp where`, §2.8c) | mate server → in front of the run's message, for the agent only |
| what runs for the Mate's application: dev copies, previews, main's previews | zcp, the runs value (§2.8e) | mate server → HQ's `runs` → the client |
| which services are mounted                             | the container's mount table                                                                | mate server (§6.1)                                                                                                  |
| agent sign-in                                          | the agent CLI's own status + the platform flag                                             | mate server (§8)                                                                                                    |
| thread state                                           | mate server, `~/.t3`                                                                       | mate server                                                                                                         |
| the agent's browser                                    | zcp, in the container                                                                      | the agent via `zerops_browser`; the user via the viewport stream relayed by the mate server (§5.6)                  |

The seam names each fact by its scope:

| Scope | Facts | Key and owner |
|---|---|---|
| Container (the Mate) | project, services, pairs, stages, pools, lease set, HQ link and zcp state | the Mate's container; zcp and the platform |
| Copy (a lease or a classic dev half) | branch, working tree, head, dev servers and dev address | lease alias and acquisition time, or dev hostname; Git and the supervisor |
| Change | branch's draft, description, accepted version, standing and whether its previews run | application, repository and branch or change number; HQ |
| Preview (a change's preview service, or a part's main's preview) | what it runs, its address and state | the service's mark or the part's stage hostname (§2.8e); zcp and the platform |
| Conversation | copy binding, turns, notices and open session | conversation id in the Mate, session id in zcp |
| Process | no fact | none; a zcp process is a transport |

No fact is keyed by a process or by the thread that carried it.

The touchpoints between mate and zcp are a closed list in `docs/mate-contract.md` (Touchpoints), and
the `zcp` commands the server runs another (The commands the server runs). Anything else is a
violation and needs that file changed first.

### Invariants

| ID | Invariant |
|---|---|
| MA-6 | The Mate server spawns `zcp` with no argv outside the closed list of `docs/mate-contract.md` (The commands the server runs). mate lint rule `t3code/zcp-verb-list`. |
| MA-7 | The Mate server sends `ZCP_API_KEY` only to HQ, in the first frame of its link, and to Zerops for project and organisation reads and flag writes (§3.13, §8.1); it never forwards it anywhere else. |

## 1. Envelope on the wire

The mate client rebuilds a thread's lifecycle state by reducing over the provider's tool-result
stream. It never reads `.zcp/state` and never calls the Zerops API for lifecycle: the
`workflow.StateEnvelope` a workflow-aware tool already computes **is** the state. For that to
work the envelope has to survive the trip from the MCP handler, through the provider CLI, to
the mate server's reducer.

### 1.0a Mate copy state and the runs value

The file named by `ZCP_STATUS_FILE` carries a `copies` section independent of tool results. zcp
replaces the whole file under its lock, preserving other sections; replacement is the event to the
Mate. Only an absent file or one that fails to parse starts empty. If a read fails for any
other reason, zcp leaves the file in place. The section contains `leases` and `devServices`.
Null means unread and an empty array means read and none. A lease entry carries `alias`, `pool`, `containerHostname`, `branch`, `repo` and
`acquiredAt` from the lease record, and `caller: true` on a copy zcp holds for a Draft's caller
(`docs/spec-workflows.md` §8 DP-44), which a reader that does not know it passes by. A classic dev-half entry carries `hostname`, its checked-out
`branch` and `branchReadAt` when read. Lease credentials never enter the file.

Each entry may carry `checkout`: its checkout as last read, `{commit, dirty?, links?, linksUnread?,
readAt}`: the head commit (empty while unborn), whether the working tree differs from it, and the
text of `.zcp/links.jsonl` (§2.8g) as the checkout holds it, saved or not; `links` absent means no
page file, and a file over 64 KiB or a read cut short sets `linksUnread`, never an empty text. A
lease's checkout is kept only while the lease record names the acquisition the read began under,
and an older read never replaces a newer one. zcp reads it after each `zcp git` call that may move
the checkout (a save's commit and push among them), a dev-server call, a classic dev service's look, a
lease's transition wait and, once per acquisition, a held lease with none read.
Each change of the copies makes zcp say the runs' dev portion again from the copies alone, with no
Zerops read (MR-DEVPORTION).

Each held copy carries `state` and `stateAt`, the time zcp emitted that state. State is of the
copy's declared preview server (§2.8a.1): `parked`, `starting`, `running`, `stopped`, `failed` or
`unknown`. A copy declaring no preview server and no server with a port is its declared processes
together: `starting` while any starts, `failed` while any crashed, `running` while any runs,
`stopped` when none is wanted running. A copy with a ported server but no preview server stays
`stopped`, so moving the preview flag still moves its state and the copy's address follows. A supervisor without the `copy-processes` capability answers
it `stopped` whatever runs, and zcp reports that answer as it comes. `unknown` means the link to its writer
was lost. An older supervisor can remain on a held lease or a classic dev service. One without the
`copy-state` capability is reported from its `status` answer: the status of the preview server it runs, `stopped` where it
declares none; it holds no transition wait, so its copy keeps the state its last read gave until
zcp reads it again (an acquire, a dev-server call, an unpark, boot). A classic dev
service whose dev setup runs no supervisor has no writer: each look at it reports it from the
listeners read with its dev servers (`ss -ltn`), `running` while a listener at an address beyond
loopback holds one of the service's HTTP ports and `unknown` otherwise; its `devServers` are those
listeners, one `running` entry per such port named after the service (`<hostname>:<port>` when
several) with the port's address, and `[]` when none listens. A look whose platform read fails is a
lost link and stores no servers. It holds no wait: zcp looks at it again five minutes after a look
found it running, so its app's stop shows within about five minutes, and reads it `unknown` as below;
`zerops_dev_server` still answers it `no_supervisor`. If a status or service metadata watch fails
to open or ends, zcp retries after one second and doubles the delay up to one minute. A watch that delivered an event
resets the delay. At boot and after reopening the watches, zcp marks held copies `unknown`
and reads their state again. zcp reads a held copy that is `unknown` at once,
then after 10 s, 30 s and 90 s, then every five minutes until a read answers. `gone` is terminal: release or replacement removes the entry, with no stored
tombstone. The lease owner records, parks, wakes and releases the lease; the supervisor reports
starts, listening, stops and exits. An identity-checked park is authoritative even from `starting`
or `unknown`, and release is authoritative from every state. A report restores the copy state
after a lost link. zcp applies these events through one transition function and
drops an answer for an earlier lease or older report. The latest status file supersedes earlier
replacements.

Each entry may also carry `devServers` and `devServersReadAt`: the envelope's per-server details
and their read time; an absent array means unread and an empty one means read and none. A server's
`url` that a read could not learn, because a platform read it needs failed, keeps the one stored for
that server; a read that found none removes it. A supervisor
transition refreshes this observation independently of tool results. With `copy-servers`, a server's
status change can refresh the observation while the copy's state stays the same. A supervisor
supporting only `copy-state` wakes the wait for the preview server's transitions. `running` means
the process listened at its last transition. A listener that goes away while its leader lives
emits no event and is not chased here. A reader replaces each set when its array is present, keeps
its prior set for null, and ignores an absent section. The additive fields do not change the
envelope or require a version gate.

The top-level `runs` array sits beside `copies`: the runs value, what runs for the Mate's
application in its project (§2.8e *The runs value*). zcp replaces it whole, when it differs from the
stored one, on each of its own transitions of a run, at the Mate's launch beside the server's start
(the server relays each change of the file), and, while the Mate's zcp service runs, on each change Zerops pushes of the project's services or
processes, whoever made it. A push connection that ends is reconnected after a backoff of 1 s
doubling up to 30 s, which starts again at 1 s after a connection that delivered a push or a pong past its connect; zcp's
journal names each end's cause. Each connection reads the org that owns the project at that moment and logs in with the key as it reads then, so the pushes of a pool item its owner claimed come from the owner's org; the keeper's own reads use the same live key and that org. A connection Zerops refuses (a 4xx to its login or a subscribe) is retried from scratch after 10 s, then 1 min, then every 5 min, and the journal carries Zerops' answer. A wait reads by its own clock whether the streams are subscribed or not; the keeper reads at pushes alone, since its value heals at the next connect and a fleet's keepers reading every few seconds would load Zerops for as long as the Mates live. A serve also writes these lines to `~/.zcp/serve.log`. The reader replaces its set with the array as given, including an empty
array, and keeps its set when the key is absent. If several replacements occur before a read, the
latest file is authoritative.

### 1.0 Two carriers, one reducer

The envelope always travels **inside the result text**, as verbatim JSON. Which of two
carriers a tool uses follows from the shape of its answer:

| The result text is | Carrier |
|---|---|
| prose (rendered markdown) | a trailing fenced ```` ```json zcp-envelope ```` block (§1.1) |
| one JSON document | a top-level `envelope` key beside the tool's own fields (§1.2) |

A JSON document cannot take the fence — appending one would stop it parsing as JSON — and prose
has no top-level key to hang the envelope from. Hence two carriers, one reducer (§1.3).

A repository address in a result text carries no credential: a service's `remoteUrl` on the
envelope's `services[]`, and every address a tool's own fields or words carry (a deploy's
`remoteUrl` and message, a drift warning, a refusal). A pair's record, a dev's live origin as zcp
reads it, and a `remoteUrl` an agent passes to a push all become the address without its
credential: an ssh address keeps its login and loses a password, any other address loses its whole
userinfo, an scp-form address is as it is (`topology.RepoURLWithoutCredential`). An address a
refusal echoes back has its credential masked. zcp never rewrites a dev's own git setup to that
end: a push or a remote read goes through the dev's origin as it is, a credential in it included,
whenever the origin names the repository meant, and sets origin, credential-free, only to the pair's
own repository, which git then reaches through the credential helper. A push or a release tag for
another repository than the origin's goes to that repository's address. The Mate server forwards the
text to every reader of the conversation and redacts nothing.

### 1.1 The fenced block (prose results)

A prose tool result's text ends with exactly one fenced code block whose info string is
`json zcp-envelope`:

````
## Status

Phase: develop-active
… rendered markdown guidance …

```json zcp-envelope
{"phase":"develop-active","environment":"container",…}
```
````

- The body is the `workflow.StateEnvelope` as **compact single-line JSON** (`json.Marshal`).
  Serialization is deterministic — the type sorts its slices at construction and
  `encoding/json` sorts map keys — so identical state produces identical bytes and a reducer
  can dedupe by content.
- Nothing but whitespace follows the closing fence.
- The producer is `workflow.AppendEnvelope`; the reference reducer is
  `workflow.ExtractEnvelope`. A mate client implements the same rule in TypeScript.

A Mate's envelope carries `"mate": true` (`runtime.Info.MateEnabled`); only zcp's atom selection
reads it, and the Mate server's decoder ignores it, so the key is additive and needs no Mate change.

Appending over a text that already **ends** with an envelope block replaces that block rather
than adding a second, so a producer chain cannot emit two trailing envelopes. A block embedded
earlier in the text is content, not structure, and is left alone.

### 1.2 The `envelope` key (JSON-document results)

A tool whose result text is one JSON document carries the envelope as a top-level `envelope`
key, a sibling of the fields it already returned:

```json
{"status":"ACTIVE","targetService":"apidev","workSessionState":{"status":"open"},"envelope":{"phase":"develop-active",…}}
```

Every pre-existing field keeps its name, shape and position — the envelope is an **added key,
never a reshape**. A result whose envelope computation failed omits the key entirely
(`omitempty`), leaving the document byte-identical to what the tool produced before it carried
an envelope at all. Producers are the `*Response` wrapper types in `internal/tools`, each
embedding its underlying `ops.*` result so the existing fields stay flat;
`TestJSONCarriers_WireContract` pins both halves for every one of them.

### 1.3 The reducer rule

One reducer reads both carriers, in this order:

1. **JSON carrier first.** If the whole text parses as a JSON object, take its top-level
   `envelope`. Trying this first means a fence that appears inside one of the document's string
   values — a captured log tail, say — cannot outrank the real envelope.
2. **Otherwise the fence.** Scan for lines that consist solely of the opening fence. The match
   is **line-anchored**: a fence mentioned mid-line (prose describing this format) is text.
   The **last** complete block wins — a transcript may concatenate several tool results, and
   the newest state is the last envelope in it.
3. A malformed envelope is **ignored** — the reducer keeps its previous state rather than
   adopting it. That covers a JSON document with no `envelope` key, an unterminated block, and
   a block whose body does not parse.

### 1.4 Which tools carry it

| Tool | Result | Carrier |
|---|---|---|
| `zerops_workflow action="status"` | prose | fence — the canonical lifecycle carrier (P4 recovery primitive) |
| `zerops_workflow workflow="develop" action="start"` | prose | fence — seeds a new thread's strip without a second call |
| `zerops_workflow action="close"` | prose (terse) | fence — so the strip sees the transition |
| `zerops_deploy` (local, ssh, and both git-push routes) | JSON | `envelope` key |
| `zerops_verify` (single and all-services) | JSON | `envelope` key |
| `zerops_import` | JSON | `envelope` key |
| `zerops_mount` (mount, unmount, status) | JSON | `envelope` key |
| `zerops_lease` (acquire, status, release) | JSON | `envelope` key — built after the operation, so the reducer sees the new lease set at once |
| `zerops_workflow` bootstrap `start`/`complete`/`skip`/`status` | JSON | `envelope` key |
| `zerops_standup` | JSON | `envelope` key |

The three prose carriers route through `tools.statusResult` / `tools.briefingResult` /
`tools.withFreshEnvelope`; the first two render and append from the *same* envelope, so the
markdown and the machine-readable state can never describe different moments. The JSON carriers
each call `tools.freshEnvelope` **after** their mutation has succeeded, so the envelope describes
the state that mutation produced.

Only `action="status"` carries the work session's whole deploy and verify history. Every other
carrier keeps each host's last deploy and last verify attempt, and every host that has one
(`tools.replyEnvelope`): Mate reads only the last attempt and which hosts have any, and the
recovery primitive still has the rest. `TestEnvelope_AttemptHistory_OnlyStatusCarriesItWhole`.

Error results carry **no** envelope, under either carrier. An error is a leaf payload
(`spec-workflows.md` P4); attaching state to one would let a reducer read a failed call as
fresh truth.

Envelope computation is an addendum and is **total**: a failure attaches nothing, leaves the
tool's own result untouched, and reports to stderr (JSON-only stdout). The lifecycle strip
degrading to slightly stale state is always preferable to a tool call failing over its
telemetry.

### 1.5 Size

The envelope is small next to what it rides on: **140 B** fenced for an idle envelope, **~1.7 KB**
for four services plus a work session with deploy/verify attempts. On a JSON result the same
state costs ~1.2 KB (no fence, no markdown) — a deploy response measured 119 B before and
1287 B after.

The synthesized guidance a prose result carries is held under `workflow.ComposeBodyBudget`
(24 KB), which sits below the 28 KB soft cap and the **32 KB MCP tool-response cap** precisely
to leave room for the scaffold `RenderStatus` adds — so the envelope fits inside existing
headroom and needs no budget of its own — for a small project. What a project's services cost the
rest of the answer counts against that budget (`workflow.GuidanceBudget`), on `action="status"` and
develop's start alike: the per-service and lease lines rendered above the guidance, and the envelope
block's bytes beyond a small project's 2 KB; the base-prefix rule those lines refer to is said once
beneath them. On 2026-10-27 develop's start, which applied no budget, answered 38–55 KB in three
Mate sessions, one read back from a file past the client's display limit; a six-part pool project's
start now renders 28.7 KB (a 30.7 KB frame) with its dev-pool loop whole, where it rendered 51.6 KB
(`TestDevelopBriefing_MultiPartPoolProject_UnderTheCap`,
`TestHandleDevelopBriefing_ManyPairs_StaysUnderTheMCPCap`). `TestAppendEnvelope_BlockSizeBudget` pins it, with eight
leases (§2.8a.3) on top of the four-service fixture (~3.1 KB fenced). JSON
results are far smaller than the prose ones and are nowhere near the cap.

### 1.6 Why not `structuredContent`

The Go MCP SDK marshals a non-nil typed handler output (a handler's second return value) into
the JSON-RPC result's `structuredContent` field, *alongside* the text content. zcp keeps the
envelope and all model-facing guidance together in the text content, so a provider's treatment
of `structuredContent` cannot separate the envelope from that guidance.

So the typed-output slot stays empty at every handler, guarded by
`TestNoStructuredContentOnToolResults` (which checks named handlers *and* the closures handed
to `mcp.AddTool`).

A second `mcp.Content` block was the other way to reach a JSON result, and was rejected: it
would make the envelope's delivery depend on every provider forwarding multi-block tool results
intact, which is unproven, where a sibling key inside the one block they already forward is
not.

### 1.7 The version a stage runs

On a Mate's envelope (`"mate": true`) the services[] entry of each pair's stage carries `"version": {"id": …, "commit": …, "at": …}`, the stage's ACTIVE Zerops app version only, never a building, waiting or failed one: `id` the app version id, `at` its created time as Zerops gives it (RFC 3339), `commit` only ever a real git commit, the whole commit a zcp commit deploy built it from (§2.8b B-1): absent on every version zcp did not commit-deploy; the key is omitted when the stage has no ACTIVE version holding code, when Zerops does not answer or refuses the read, and on every envelope that is not a Mate's; it is additive and needs no version gate.

Each envelope reads the stage's ACTIVE version and its name from the project's service list it is
computed on, so the version costs no read of its own and no search. The list names the version of the
service's last deploy; after a failed one that is not the ACTIVE version, and the key is omitted. The status file's `runs` (§1.0a) is the
Mate-wide statement of what each stage runs; the envelope's key is the per-conversation one.

---

## 2. Delivery

mate rides inside the `zcp` container rather than the platform's `zcp@1` recipe: installed and
supervised by `zcp init` (a `run.init` command), reached through the container's existing nginx on
port 8080. The recipe puts zcp in place at the container's first start; from then on the release
loader decides which zcp runs and a restart keeps it (§2.9 step 7). Everything zcp
knows about mate lives in `internal/mate`: stdlib, the Go-maintained
`golang.org/x/mod/semver` comparator, and the existing `runtime`, `schema` and `hq` seams.

### 2.0 The gate — nothing mate-shaped happens unasked

**`ZCP_MATE_ENABLED` is the single input mate is keyed off**, read once into `runtime.Info.MateEnabled`
beside the `ZCP_AUTHORING` gate. It accepts `1` or `true`, case-insensitive, surrounding space
tolerated — deliberately more forgiving than `ZCP_AUTHORING`'s exact `1`, because this one is typed
into a service's env in the Zerops GUI, where a silently ignored value is indistinguishable from a
broken feature. `zcp serve` reads it, with the container's identity, from the container's live env
store before its own environment, so the zcp an agent's MCP client starts is the Mate's whatever
environment that client passes on (some pass only the variables their config names): it never
recovers a conversation's interrupted bootstrap as a standalone zcp would.

**A Mate has no editor.** Before the platform runs the start commands, init installs a drop-in
that makes `zerops@vscode.service` run `/bin/true`. Init then stops any running editor.
If the unit is masked, the platform fails to start it and the entire service fails.
Init skips editor settings, extensions and trusted domains.
Each release applies the same rule to a running Mate and reloads nginx if its root still serves the editor.

| | with the flag off |
|---|---|
| bundle | nothing downloaded, nothing installed, no network request made |
| unit | no `zerops@mate` registered — and a leftover one is stopped and removed (§2.1b) |
| nginx | serves the editor at `/` and publishes no Mate routes |
| root `/healthz` | belongs to code-server |
| `zcp init` | removes the editor drop-in and any unit link to `/dev/null` |
| readiness marker | not written |
| git | untouched; zcp writes no `.gitignore` in any configuration (§6) |
| code-server settings | Init uses the template for a missing or empty file. It removes zcp's `"git.enabled": false` once and preserves the person's choices. |

`zcp init` is the reconciler for all of it, and it converges **both** directions: turning the flag
off and restarting is a supported operation, not a state zcp only knows how to enter.

### 2.0a The context a Mate's agent is sent

A Mate's container (`InContainer` and `MateEnabled`) sends its agent a shorter tool surface than a standalone
zcp.

- `tools/list` leaves out the zerops_workflow fields that only launch-production's start, git-push-setup, build-integration, the
  recipe route and the release and pool-env outside a Mate read (`UnofferedFields` in `workflow_input_trim.go`, UF-1). The registered schema keeps them, because the SDK refuses
  an unknown field before the handler that explains the refusal. The clauses of the kept fields that offer those
  actions go too (WD-TRIM).
- A tool stays listed even if agents never use it: an agent does not look for a tool it cannot see. Only what a
  Mate refuses anyway is left out.
- zerops_deploy and zerops_deploy_batch say what a Mate's stage and git-push rules allow, not how to deploy a stage.
- A knowledge page about a Mate says `search: mate` in its frontmatter and is found by a search only there
  (KS-SCOPE).

### 2.1 The jobs — zcp's prepare and configure, the loader's versions

zcp has two small jobs for the Mate; which zcp and Mate run is the release loader's, and each decision
has one owner.
This section covers zcp's part in a Mate's birth, while
`zeropsio/mate-hq:docs/architecture/lifecycle-and-runtime.md` traces the birth across the web,
HQ, the platform and zcp and names its three ends (deployment active, HQ admission and first
usable screen). The deployment is active once `zcp init` returns, before the start job has
installed or launched anything.

| Job | Runs | Does |
|---|---|---|
| prepare | `zcp init`, once per container boot | in a container with no Mate yet installs the release loader from the files this zcp carries (`state.json` written); in a container the loader owns writes the Mate's environment and an `on` or `off` request; in a container not crossed yet starts today's updater's tick, on which it crosses (`docs/mate-contract.md`, Self-crossing); repairs nothing |
| configure | `zcp mate configure`: by `zcp init` when the container starts with its key, else once the key is written | the container's steps that need the Mate's key; each idempotent |
| versions, start, update | the release loader (`zeropsio/mate-loader`), its own units | decides which zcp and Mate run, installs and starts them, and answers zcp's requests (`zcp mate update`, `zcp update`, `zcp mate restart`, `zcp mate pin`) with receipts; zcp writes no binary and starts no Mate there (`docs/mate-contract.md`, The release loader) |

**Prepare** is init's last step, **Zerops Mate (mate)**, after Agent adapters. It is registered only
when there is something to reconcile — `MateEnabled`, or a leftover unit file a now-off flag has to
remove — so a container that never had mate prints not one extra line (§2.0). Enabled
(`reconcileMate` → `enableMate`):

1. **Refuse without a project.** `runtime.Info.ProjectID` empty ⇒ degrade — a non-empty project id
   is the sole signal the server binds to a Zerops project.
2. **Environment.** `~/.zcp/mate.env` rewritten (mode 0600) every boot — `docs/mate-contract.md`. The server reads it
   at its next start.
3. **Unit.** `mate.UnitFilePath` absent ⇒ `sudo -E zsc unit create --enable=false --start=false mate
   "zcp service start mate"`; every enabled init then runs `sudo systemctl disable
   zerops@mate.service` (a failed disable is a named line, not a stop) and, in a container not crossed
   yet, writes the keep job's units (§2.1d); in a crossed one the release loader owns the units and init
   asks it for on or off. When systemd says the unit's file changed on disk since it loaded it (`systemctl show
   --property=NeedDaemonReload --value zerops@mate.service` answers `yes`), `sudo systemctl
   daemon-reload` before the start; an unchanged unit is never reloaded
   (`TestRun_Mate_UnitFileChangedOnDisk_ReloadsSystemd`).
4. **Start.** `sudo systemctl start --no-block zerops@mate.service`, requested even when the step
   failed, provided a unit is registered: starting an active unit is a no-op, so a running Mate is
   never restarted by init.

The step is **best-effort** (`step.degraded`): `zcp init` is a `run.init` command, and mate must
never take a container start down with it. The unit file's presence, not a `zsc unit` upsert (there
is none), is the idempotency check.

Nothing in prepare or start needs the Mate's key: a container imported with `ZCP_MATE_ENABLED` on and
no `ZCP_API_KEY` installs and starts its Mate, and the server waits for its owner's key without
dialling HQ. **Configure** (`zcp mate configure`) holds the container's steps that need the key: the
project variable sharing (C-14): it reads the project's `envIsolation` once and, when it does not
admit the container (`service@<container>` or `none`), updates the entry with the Mate's own key,
adding `service@<container>` and keeping every other rule, and prints the one change; a
`-service@<container>` rule is someone's choice and stays, as does every service's own value; and
the Git credential helper for HQ. The Mate's `~/.gitconfig` scopes the helper to HQ's host
just as a dev copy's checkout does, so git in the Mate's shell reaches an HQ repository in any
directory (INIT-HQ-GIT); it asks `zcp hq git-credential` at each call and stores no key. A
refusal is printed once, the start completes and nothing retries; the data console then answers
`no_credentials`. A container that is no Mate never asks. Each step is idempotent, so a second run changes nothing. It reads the key
from the live env store as it is at the run; without one it does nothing and exits 1. `zcp init` runs
it, best-effort, as its step **Mate configuration (zcp mate configure)** before prepare, and a
container started without its key says so in that step. In a Mate started without its key, the
server, which hears the key arrive (its link's reason `no_key`, `docs/mate-contract.md`), may run `zcp mate configure` once it holds the
key (MA-6). Container-only, with `ZCP_MATE_ENABLED` on.

### 2.1a The start job — the version to run

> In a container the release loader owns, the loader picks and starts the version (`docs/mate-contract.md`,
> The release loader). This section is the start job of a container not crossed yet.

Each version is its own complete npm prefix, and links name the live one and the last one that came up:

```
~/.zcp/mate/versions/0.2.0/node_modules/.bin/mate
~/.zcp/mate/versions/0.3.0/node_modules/.bin/mate
~/.zcp/mate/current   -> versions/0.3.0        # relative target, what the unit starts
~/.zcp/mate/last-good -> versions/0.2.0        # the newest version that came up under this zcp
~/.zcp/mate/failed-version                     # text: the newest version that did not come up
~/.zcp/mate/manifest.json                      # the release list as last read, for status --local (§2.1c)
BinPath() = ~/.zcp/mate/current/node_modules/.bin/mate
```

`InstalledVersion()` reads `current/node_modules/zerops-mate/package.json` — npm's own record. These
are the only durable facts: two links, one failed version, the downloaded versions, the release
list. There are no phases and no "update in progress" record: whatever a crash or a container
restart interrupts, the next start does what every start does.

**The version to run** (`mate.VersionToRun`) is one function, read by the start job and by the keep
job: the release the release list names when `update.Due` offers it over `last-good` (newer than
`last-good`, or any release while `last-good` is a dev build and no pin is active) and it is neither the failed version nor older than `current`; otherwise `current`, or `last-good` when `current` is missing or
older. It never moves `current` back: a release list that is missing or goes backwards changes
nothing, and a `current` newer than `last-good` (a start that was cut short, or an update the previous
zcp left) runs and is judged; only that verdict returns it to `last-good`, never below `MinimumMateVersion` (step 4). A dev build in `current` (`<base>-dev.g<sha>.<build time>`)
at or above `MinimumMateVersion` is kept while a dev pin is active; without one it is not run, and
the newest release replaces it (`update.Due`, below).

**Which build runs is one rule with one owner** (the release loader's plan in a container it owns, `docs/mate-contract.md`; `update.Due` in one not crossed yet),
the same for zcp and for the Mate: a dev build placed on a Mate stays for the whole test or work, so an
active dev pin keeps exactly the dev build it finds and nothing replaces it under the tester's hands;
the newest release replaces a dev build only on the way back, once no pin is active (`zcp mate pin
--end`, the one command that returns a Mate to the newest release, or the pin's own end), and replaces
a release that is older as always. A pin keeps no
release (a release part is offered its update under a pin as without one), and a dev build becomes
`last-good` only through the updater under an active pin: `zcp update <binary>` and `zcp mate update
<tarball>` refuse without one, place the build in the store under the version it reads (a dev build
never carries a release's name: `eval/scripts/mate-dev-push.sh` builds zcp with
`VERSION=<describe>-dev.g<sha>.<build time>`, the Mate as `<base>-dev.g<sha>.<build time>` (each build a name of its own), and a release name is refused; another
build under a held name is refused too) and request it, and the updater drains, judges and commits it like any candidate.
With `--wait` (`zcp update --wait [<version> | <binary>]`, `zcp mate update --wait <tarball>`) the request starts the
updater's oneshot unit and blocks until that run ends (a start of an active run merges into it), then prints the run's
verdict on this request and exits with it: `committed <part> <version>` 0 (last-good names it and, for zcp, the
installed binary is last-good's), `rolled back …` 1 (the part's failed mark), or 3 for `postponed …` (the drain's not
now and its reason), `in flight …` and `not taken …`; 15 minutes bound it (the drain deadline and the boot window). A
caller waits on that end, not on a poll of last-good, which the updater links before it installs and reopens admission.
Nothing else on a Mate writes `/usr/local/bin/zcp`, either last-good or the Mate's `current`.

**The dev pin** (`~/.zcp/mate/dev-pin.json`, `{since, until, reason}` in RFC 3339 UTC) is the one
permission for a hand-placed build to stay. There is one per container, covering every dev build in
it: a dev Mate in `current` and a zcp binary no release names (a dev or git-describe build).
`zcp mate pin --for <duration> --reason <text>` places it (`--for` defaults to 24 h and is at most
7 days, longer is refused; the reason is required; placing it again replaces the record, `since`
now), `zcp mate pin --end` removes it and starts the updater at once, which installs the newest release over
every dev build (the way back: one command), and `zcp mate pin` shows it; nothing else writes it. It is
active while the file reads and `until` is in the future; an ended, missing or unreadable pin is no
pin. It holds back a part's release only while that part runs a dev build: a release Mate beside a dev zcp is still offered its update. Only its time or `--end` ends it: an update press, `zcp mate update` and a restart of the Mate
do not. Once it ends, the updater's next run (within about a minute) offers the newest release over
every dev build, with no hand step, and the status reads a dev zcp `behind` while a release is
known. The floor outranks the pin. Its readers are `update.Due` (through the updater's offer,
`mate.VersionToRun` and the status's `zcp` key).

**The start job** (`mate.BeginStart`, `Start.Judge`), at every start of the unit, takes the install
lock without waiting and:

1. **Picks.** One bounded read of the release list from its source (§2.1c), and a download of the
   version to run unless the keep job already has; on any error it starts `current` as it is. The
   read, the download and its smoke (step 2) share one deadline
   (`mate.StartStageTimeout`, one minute, against about 8 s for a normal download and npm install on a
   Mate container) when `current` exists; what does not finish in it is left to the keep
   job (`mate.InstallTimeout`, three minutes, the same three for its download and smoke). A first install has the three minutes. The network never stops a start; only a first install without network
   fails, and systemd retries. A lock the keep job holds starts `current` as it is.
2. **Installs** (`mate.StageRelease`) into `versions/<v>`: one `GET` to the manifest's `url`, streamed
   to a temporary file while its SHA-256 is compared with the manifest's `sha256` — a mismatch reports
   both digests and never invokes npm; this is an integrity check against a damaged download, not a
   trust boundary (§2.1c). Then `npm install --prefix versions/<v> …` (npm still resolves the
   package's dependencies from its registry), and the smoke: `mate --version`, then the native-addon
   probe run from the installed package's directory, where the server resolves its runtime imports.
   The smoke has no clock of its own, only the caller's deadline: a container over its cgroup's
   `memory.high` (the granted RAM less the minimum free RAM, which the autoscaler raises in steps)
   stalls every process, so its duration says nothing about the install. An existing directory of that version that passes the smoke is kept; one that fails it is
   downloaded afresh by the keep job and by a first install, while the start job with a `current`
   leaves it as it is and starts `current`.
   Only a smoke that ran to its end and failed counts: one the deadline cut downloads nothing and
   its error names the deadline. An install just downloaded stays, because its smoke had only what
   the download left of the deadline. An existing directory, whose smoke had the whole deadline,
   stays under the start job with a `current`, for the keep job to smoke again; the keep job and a
   first install, which have `InstallTimeout`, remove it unless `current` or `last-good` names it,
   so the next run downloads it afresh: an install whose smoke hangs on every run is replaced on
   the second run, and a slow download never becomes a download on every run (a first install
   whose smoke is cut still fails, and systemd retries). A failure
   removes the half-built directory; `current` and `last-good` directories are never replaced.
3. **Switches** `current` atomically: the symlink is built under a temporary name and renamed onto
   `current`. A version below `MinimumMateVersion` is never started (`mate.BelowFloorError`; `zcp
   mate status --json` reports it as `belowFloor` beside `minimum`).
4. **Launches and judges.** "Up" is the process this start launched answering the loopback updater
   readiness (§2.1d) with its version; whether it is idle plays no part. The boot file
   (`ZCP_MATE_BOOT_FILE`) contains `{protocol, pid, progress, error}` and the server's own record
   of its boot steps (`startedAt`, `steps`, `readyAt`); zcp reads only `readyAt`, for the stage
   `zcp mate status` answers. Only an advance
   of `progress` restarts the boot window (`mate.BootWindow`, 2 minutes), so a boot that keeps
   advancing is never judged by elapsed time.
   - Up → `last-good` names the version (a dev build only under an active dev pin, never one below the floor), a failed
     version it reached is forgotten, and old version directories are pruned to `current` and
     `last-good` (the newest other release is kept when these name one version). A dev build lives in
     its own version directory like a release, and is pruned like one once nothing names it.
   - A version newer than `last-good` that is not up → it is ended, remembered as the failed
     version, `current` returns to `last-good`, and the job exits non-zero; systemd starts the unit
     again and the same job starts `last-good`. The switch back never targets a `last-good` below
     `MinimumMateVersion`, which zcp would refuse to start; every release from 0.16.178 refuses to
     start on state written by a newer version, so one at or above the floor is safe to return to.
     Below it the newer version stays, and systemd retries it.
   - `last-good` itself, a dev build or a first install not up → nothing is written or switched; the
     job exits non-zero and systemd keeps retrying. A newer release in the list is picked by the next
     start.
   - A stop the launcher was asked for is no verdict.

The server's rule that makes this safe: it refuses to start on state written by a newer version
(mate 0f1db9f6cf). A change of stored shape is the server's own migration. zcp never reads, copies,
moves or restores the server's state.

**`zcp mate status --json`** answers `{stage, linkReason, installed, minimum, belowFloor, latest,
contract, updateAvailable, loader?, zcp}` — the one reader of "is there a newer
mate" in the whole product. **`stage`** is where the container stands on its way to being a Mate,
derived at each status by `mate.StageOf` from `ZCP_MATE_ENABLED` in the live env store, the boot
file's `readyAt` and the state file's `link` and `reason` (`docs/mate-contract.md`), and never stored: `plain` (the
flag is off), `installing` (the server has not accepted commands in this start, or its state file
says `stopped`), `mate` (`linked`), `unclaimed` (`no_key`: installed, waiting for its owner's key),
`refused` (`key_refused`), else `linking` (a key, no open link: `starting`, `closed`, any other
reason). **`linkReason`** is the state file's `reason`, present when it names one. The text status
opens with `stage: <stage>`, the reason in parentheses. `installed` is `current`; `updateAvailable` is `current` older than the version to
run. In a crossed container, `loader` holds the release loader's `state.json` (docs/mate-contract.md).
Otherwise status reads both releases from their sources.
`--local` answers without a network call, from the releases as zcp last read them (the release list
in `~/.zcp/mate/manifest.json`, §2.1c; zcp's latest in `~/.cache/zcp/update.json`, which reads as
unknown when it is older than the installed zcp), for the Mate server's own read at its boot, which
must not wait on the network.

The same status says whether a container restart would change anything. **`zcp: {installed, latest,
behind}`**, always present, is this binary against the newest zcp release (GitHub's
`releases/latest` for `zeropsio/zcp`), read from that redirect on every status: one `HEAD` of
`https://github.com/zeropsio/zcp/releases/latest`, bounded by 5 s, not the REST API and its
per-address quota. The self-update (`zcp update`, and `zcp serve` at its start outside a Mate
container) reads it the same way; in a Mate container the release loader is zcp's only update
(MU-4).
`latest` is `""` while that release is unknown, never guessed; a build no release names (a dev or
git-describe build) reads it the same way. `behind: true` is `update.Due` for a known `latest`: a
release older than it, or a dev build with no active dev pin (§2.1a).
**`devPin: {since, until, reason}`** is present only while a dev pin is active. The text status adds
one line when zcp is behind, saying the updater installs it once the Mate is idle.
It names a dev zcp that is not behind with its latest release, and with any dev build
installed it ends with the active pin, or with the rule that replaces the build when there is none.

### 2.1b Disabling — the reverse direction

`MateEnabled` false with a unit file present: stop the unit (best-effort — it may already be stopped),
`sudo -E zsc unit remove mate` (a real failure here is the one error this branch returns), and delete
`~/.zcp/mate.env`. **`mate.Prefix()` is deliberately left alone**: the downloaded bundle stays on disk,
so re-enabling costs a `zcp init` and no network. With no unit file there is nothing to do and the
step does not even register.

### 2.1c The release manifest — no pin

zcp does not pin a mate version. It tracks the fork's **stable release** by its newest
release, and refuses only what it cannot drive. Releases
are never pinned; the dev pin (§2.1a) concerns hand-placed builds only. The manifest, what zcp checks
in it and the release order are in `docs/mate-contract.md` (The release manifest).

`DesiredRelease()` reads the manifest from `ManifestURL()`. Every decision reads it when it decides: each start job, each keep run and each
`zcp mate status` makes one plain download of that file, bounded by 5 s; no copy answers in its
place. A read that fails says so and decides on no release list: the start job starts `current`
and logs the miss (with nothing installed the start fails and systemd retries), the keep job logs
the error and knows no newer release, and `zcp mate status` reports the error. So a restart the keep
job made for a release returns on the running version when the start job's own read fails; the
keep job asks again on its next run. Each successful read is
recorded in `~/.zcp/mate/manifest.json`, which only `zcp mate status --local` reads (§2.1a).

- A release list never moves the Mate back: the version to run is never older than `last-good` (§2.1a); only a dev push goes back.
- Private manifests selected by `ZCP_MATE_MANIFEST_URL` may name a full, unprefixed semantic
  prerelease version. Version checks preserve SemVer precedence: a prerelease of the minimum
  release is below that release, numeric prerelease identifiers compare numerically, and build
  metadata does not change precedence. The contract, version floor and tarball digest gates apply
  before installation exactly as for stable releases; the default latest-stable source is unchanged.
- A recorded manifest below `mate.MinimumMateVersion` is refused under `status --local` too: the
  record holds what an earlier zcp checked against its own floor.

### 2.1d The keep job — `zcp mate fuse`

> Replaced from zcp R1 by the in-place updater (§2.1e): the crossing deletes the keep job's units and
> `fuse.json`, and `zcp mate fuse` only crosses. The loopback readiness, drain and cancel below stay
> as protocol 1 of the seam §2.1e extends; the keep job's restart and its container restart are gone.

The keep job decides when the Mate restarts, nothing else. It runs outside the Mate server as the
systemd template service `zcp-mate-fuse@<way>.service` (`cmd/zcp/mate_fuse.go`): its timer
`zcp-mate-fuse.timer` runs `zcp-mate-fuse@automatic` 60 seconds after boot and after each run,
with up to 30 seconds of jitter and one second of systemd timer coalescing. `zcp mate update`
starts `zcp-mate-fuse@attended` (or `@automatic` with `--automatic`, `@forced` with `--force`)
at once. Prepare writes both under `/etc/systemd/system`, reloads
systemd when either changed, and enables and starts the timer, so it runs while the Mate's unit is
down or crash-looping and starts at boot even when `zcp init` fails before its Mate step. Disabling
Mate (§2.1b) removes them. The names stay "fuse": a renamed timer would leave the old one enabled on
every running container.

Each run takes the install lock without waiting: while a start job installs or judges a boot, or
another keep run asks, it does nothing. Then the first that applies:

1. **Server not there** → the unit is restarted; its start job reads the release list and starts
   the version to run. "Not there" = the unit is not running (`systemctl is-active` says `inactive`
   or `failed`), or the server neither answers the loopback readiness nor advances its boot file
   within the boot window. A booting, installing or busy server is never "not there".
2. **The version to run differs from the running one** → it is downloaded (idempotent), and the
   server is asked "may I restart you now?". Yes → the unit restarts; its start job starts the
   version to run. Not now → recorded (below), and the next run asks again. A failed release is never the version to run, so it causes
   no restarts. Every run reads the release list from its source for this; a run whose read fails
   knows no newer release. A version that cannot be staged
   fails the run without skipping step 3: a newer zcp is what repairs a staging defect, and in a
   container nobody can reach the keep job is the only automatic way it arrives.
3. **A newer zcp** (`zcp.behind`, `update.Due` of §2.1a) the keep job
   has not restarted for from the installed zcp build → the same question. Yes → it records the
   release and the installed build, its version and build time (`zcpRestartedFor`,
   `zcpRestartedFrom`, `zcpRestartedFromBuilt` in `~/.zcp/mate/fuse.json`) and `zcp self
   restart` asks the platform for the container restart that is a boot: the start job starts the
   newest Mate. In a container the release loader owns no restart brings a newer zcp (§2.9 step 7).
   Every run reads zcp's latest release from its source (bounded as a status read). A restart refused for any other reason, or unconfirmed,
   forgets the record, and the next run asks again; an accepted one that does not end the process
   within 5 minutes (the Mate server's own grace) cancels the question and keeps the record: one
   attempt per installed build and release. A restart refused because Zerops marked the service
   FAILED (`serviceStackIsFailed`) keeps the record the same way, without the grace: the service
   comes back only by a stop and then a start from outside the container (the Mate's Restart in the
   web, or Zerops), since the stop ends the container that would send the start, so zcp never stops
   its own service and its answer says so. A run that finds another build
   installed (another version or build time) forgets the record: the attempt took effect, and a
   build pushed again, even under the same version, is a new placement, so a dev zcp placed after an
   attempt is still replaced once its pin ends. A record without the build is forgotten the same
   way. With any dev build installed, the run's last line names the pin, or says for each unpinned
   dev build why this run left it: zcp's latest release is unknown, the restart for it was already
   asked from this build, the Mate release list was not read, the Mate release is not staged, or no
   release is known.
4. Otherwise nothing: no question, no restart.

Every restart a run causes (steps 1 to 3, by any way of asking) is recorded before it is asked for
as `lastRestart: {at, step, for, from, way, overridden}` in `~/.zcp/mate/fuse.json`, which only the
next restart replaces: `at` the run's time (RFC 3339, UTC); `step` `not_there`, `mate` or `zcp`;
`for` what the question asked for (as the deferral's `for` below), absent for `not_there`; `from`
the Mate version running (for `not_there` the one installed), for `zcp` followed by
`, zcp <installed version>`; `way` `automatic`, `attended` or `forced`; `overridden` the blockers a
forced update went past, absent otherwise; a `lastRestart` that cannot be written never holds up
the restart.

**The deferral.** Every not now the Mate answers (a drain answered `drained: false`, at once or at its
deadline, whatever the reason: not idle, not quiet, or the organization's automatic updates off), by
either way of asking, is recorded as `deferred: {since, from, for, why}` in `~/.zcp/mate/fuse.json`:
`since` is the first not now of an unbroken row, kept by every later one while `from`, the running
Mate version, stays; `for` is what was asked for (the Mate version to run, or `zcp <version>` in step
3); `why` is the drain answer's `why`, else the `blockers` of one `GET readiness` right after it
(bounded to 5 s) joined with `; `, else empty, cut to 300 bytes. A drain without an answer
(nothing listened, the connection broke, the request's own deadline) or with an answer that is not
protocol 1 records nothing. The deferral is cleared when the Mate says yes, on a run that finds
another version running than `from`, and on a run that asked nothing because it knew there was
nothing to ask: the release list was read, no Mate version was left unstaged and, for a `zcp
<version>` deferral, zcp's latest release was read. A run that failed to look knows nothing and
leaves the deferral and its `since` as they are, and posts nothing. A yes whose restart never
comes records nothing. `zcp mate status` reads it (§2.1a). The record is written before the
`POST cancel` that follows the not now, and a run that clears a deferral without a restart posts
`cancel` as well: the cancel is the Mate's cue to re-read its status. A record that cannot be
written never holds up a question or a restart: the run says so and goes on, and only a not now it
could not record ends the run with 1. No timer, retry or forced
restart rides on it: a Mate that never says yes keeps its version until it, its person or an
operator says yes, an operator's yes being an operator's forced update (below).

**An operator's forced update** (`zcp mate update --force`, which runs `zcp mate fuse --forced`; on a
container the release loader owns it is `zcp mate force`, docs/mate-contract.md) asks in place of the Mate's own drain wherever a run asks (steps 2 and 3), so a Mate whose outgoing
version's drain refuses on a blocker that is no live work can still be replaced without
interrupting live work. It runs, in order:

1. One `GET readiness` (bounded to 5 s). No answer → not now: nothing is closed and nothing
   recorded.
2. `ready`, or no `blockers` → the attended question (without the policy), unchanged.
3. Any blocker that is not overridable → not now, naming those blockers. Nothing is closed and the
   deferral on record stays as it is: the Mate answered no drain.
4. Only overridable blockers → zcp closes intake by posting the attended drain and, once that
   request is written, reads readiness once more. A blocker that is not overridable, or no answer →
   `POST cancel`, not now, nothing restarts. Only overridable blockers, or ready → yes, and a
   deferral on record is cleared as on any yes; the run's journal line names the blockers it forced
   past. For a Mate restart the run keeps the drain request open after the unit restart until the
   stopping Mate drops it (at most the request's own 10 minutes and 1 s): the Mate reopens intake
   when its drain is interrupted, so a run that ended first would reopen it before systemd stops
   it. For a zcp release the container restart's existing grace holds the request open.

Its cost: a conversation whose native session cannot resume starts a fresh provider session on its
next turn, and a turn that stopped answering is cut and continued after the restart. Its known residue: the Mate gives no receipt that intake closed, so a turn accepted
between the second readiness read and the drain's close is interrupted, as `systemctl restart`
interrupts it. The forced update is an operator's verb only: the Mate server never passes `--force`
(MA-6). Steps 1 and "not there" of the keep job are unchanged.

**The question** is the server's loopback updater, protocol 1 of `docs/mate-contract.md` (The
updater seam).

**Without HQ.** The organization's policy holds whether or not the Mate has a link to HQ; a start of
the Mate starts the version to run (§2.1a).

**`zcp mate update [--automatic] [--targets <c[=v],…>] [--wait] [--json]`** in a container the
release loader owns writes an `update` request to it for the components `--targets` names (`mate`,
`zcp`, each optionally `=<version>`; both, at the newest offered when the update starts, when none is named) and
answers at once, outside the Mate server that may be calling it: the drain can take 10 minutes.
`--automatic` takes nothing else and only wakes the loader, whose own run asks HQ and drains on the
policy. `--force` is no update's: `zcp mate force` drains the Mate a waiting update is busy on. In a
container not crossed yet the verb starts nothing and answers with the crossing hint (one whose
updater tick is due crosses within 60 s; update again then). `--force` with `--automatic` is a usage error (exit 1) before any
other check.

### 2.1e The in-place updater

`zcp-update.service` updates zcp and the Mate in place (the `update` unit of §2.1). Its seam with the
Mate server, protocols 1 and 2, is in `docs/mate-contract.md` (The updater seam).

> This zcp carries no in-place updater: it births new containers into the release loader, and each
> existing Mate container crosses to it (by an operator, or itself from this zcp); each group, its
> trigger, what its person sees and its retry are in `docs/mate-contract.md` (The release loader,
> Crossing group by group). This section is the updater a container not crossed yet runs from the zcp it
> committed before, until the crossing list names no such container.

A Mate release that updater staged was then prefolded under what the staging left of its install
deadline: the staged bundle's `mate prefold --base-dir ~/.t3`,
at nice 19 with a 256 MiB heap, folds the engine's records into snapshots of its own state shape
beside the serving build's, so its boot after the restart folds only what came since, not each
record's history (18 s of engine start on the largest Mates at a shape change). It only saves time:
a failure, a bundle without the command or a database whose engine migrations are not the staged
build's own (`skipped`) leaves the fold to the boot, and the offer stands.

### 2.2 The supervised process

`zcp service start mate` runs the launch `docs/mate-contract.md` states (`mate.ServeArgv`), with the
environment it names (`mate.LaunchEnvLines`), never `npx`: the argv always runs the local bundle.
`zcp init` writes `~/.zcp/mate.env` while the container's full environment is present, rewritten
every boot so a unit's frozen ExecStart never has to change; `service.Start("mate")` merges it over
the unit's own environment, which the unit is not guaranteed to inherit. A missing or unreadable env
file is reported and the Mate starts anyway: diagnosable, unlike a unit that refuses to launch.

`zcp service start` (`service.runCommand`, the launcher of every `zerops@<name>` unit) stops the
server as the contract states; it kills only a server whose launch did not come up (§2.1a), which
admitted no work. Exit 130 before a relayed stop, any other nonzero exit and termination by a signal
are errors. An update's `systemctl restart` (§2.1d) thus stops a drained Mate cleanly.

### 2.4 nginx on a Mate

A Mate publishes only its own routes. It ignores `VSCODE_PASSWORD`.

| Location | Behaviour |
|---|---|
| `{BasePath}/` (`/mate/`) | Proxies through `mate_backend` to `127.0.0.1:3773` — **trailing slash strips the prefix**, so mate's routes stay at the loopback root and only URLs it *emits* (`T3CODE_BASE_PATH`) carry it. The upstream keeps 16 idle connections per worker; HTTP/1.1 and an empty Connection header allow reuse. Only the server's HTTP API and WebSocket answer here; the container serves no client bundle and no sign-in page (§3.13). Mate authenticates its clients (§3). |
| `= {BasePath}/ws` | Proxies through the same upstream to `/ws`, retaining query parameters, websocket upgrade headers and `proxy_read_timeout 86400s`. |
| `/` | All other paths return `404`. |
| `= {BasePath}/healthz` | Serves `mate.InitMarkerPath` verbatim, `application/json`, `no-store`; falls back to `{"initComplete":false,"initAt":null}` with no marker yet. No proxy, no process — answers even when nginx is all that's up. |

The exact match for `/mate/healthz` takes precedence over the `/mate/` proxy.

Both readiness branches (marker-present and the uninitialized fallback) also send
`Access-Control-Allow-Origin: *` — a hosted mate web client reads its own container's origin
before it holds any credential, so the response has to survive a cross-origin `fetch` even though
its body is only two non-secret fields. Only the readiness branches send this header.
The Mate server applies its own origin rule to `/mate/` (§3.13).

Nginx sends both access and error logs to the container's system journal through the
`/dev/log` Unix syslog socket (`local1`, tag `nginx`, access severity `info` and error severity
`error`). The supervised launch also passes `-e stderr`: nginx opens its compiled-in
error-log destination before parsing this configuration, so its bootstrap diagnostics must
use the inherited journal stream too. `TestStart_KnownService_ArgsCorrect` pins that launch.
Journal retention is bounded by the platform's journald configuration. Nginx does
not open `/var/log/nginx` files, so rotating a legacy log into a different owner cannot stop
it from starting, reopening logs or serving Mate. This logging contract also applies with
Mate disabled.

After successfully rendering the configuration, `zcp init nginx` removes the obsolete
`/etc/logrotate.d/nginx` policy. A missing policy is already converged; any other removal
failure is reported. A failed configuration render leaves the policy in place. Init owns
nginx's cache and temporary directories, and leaves legacy log contents and permissions
and unrelated rotation policies untouched. `TestRunNginx_LogsUseSystemJournal`,
`TestRunNginx_FileRotationRetired`, `TestRunNginx_LegacyLogFilesPreserved`.

Live edits do not survive — every boot re-renders `internal/content/templates/nginx.conf.tmpl`.

### 2.5 Readiness — two probes, no process

**`GET {BasePath}/healthz`** → always `200 application/json` *while mate is enabled*: the marker
`zcp init` writes at
`/var/www/.zcp/state/init-complete` when its step list ends —
`{"initComplete":true,"initAt":"<RFC3339>"}`. Records the list **finished**, not that every step
succeeded (a degraded mate step still leaves the marker); `initAt` moving is how a client sees a
restart re-initialized the container.

**`GET {BasePath}/.well-known/t3/environment`** is the Mate descriptor and the client's primary
readiness evidence. A JSON response must contain an `environmentId`; if it names a `basePath`, that
path must be `/mate`. Status alone cannot prove the right service answered. The client returns
`ready` when the descriptor is valid and reads `/healthz` only as a fallback when it is not. The
fallback distinguishes an initializing Mate, a container that predates or does not serve Mate, and
an unreachable container; a 5xx is not evidence that Mate is absent. There is no `mateUp` field in
the shipped protocol. See the [readiness probe](#45-the-readiness-probe).

### 2.6 What survives what

| | restart | redeploy | disable (§2.1b) |
|---|---|---|---|
| `~/.zcp/mate/versions/*` (the bundles) | kept | lost | **kept — deliberately** |
| `~/.zcp/mate/current`, `last-good`, `failed-version` | kept | lost | kept (`current` points at a version nothing runs) |
| `~/.zcp/mate/dev-pin.json` (§2.1a) | kept | lost | kept |
| `~/.t3` (threads, sessions, auth) | kept | **lost — recreated empty** | kept |
| `~/.zcp/mate.env` | kept (rewritten anyway) | rewritten by the new container's init | removed |
| `~/.agent-browser/sessions/zcp-default.json` (the browser's kept sign-in, §2.6c) | kept | lost | kept |
| `zerops@mate` unit | kept | lost, re-created by init | **stopped and removed** |
| `/var/www/.zcp/state/init-complete` | rewritten each boot | rewritten each boot | not rewritten |
| live nginx edits | erased (template re-rendered) | erased | erased |
| container id | unchanged | changes | unchanged |

A restart is no upgrade: it keeps the zcp and the Mate the release loader committed, and only the
loader brings newer ones (§2.9 step 7).
Thread history is one redeploy away from gone; a client surfaces that first. A **redeploy** losing
the bundle is not a regression under the versioned layout — it loses the whole container — and a
**disable** keeping it is what makes re-enabling free.

### 2.6a What a broken mate costs — measured

The unit `zsc unit create` writes is `Restart=always`, `RestartSec=3`, under systemd's default
`StartLimitBurst=5` / `StartLimitIntervalSec=10`. One restart every 3 s is ~3.3 per 10 s, **below**
the burst threshold — so a unit whose `ExecStart` fails immediately **never trips the start limit
and never gives up**. With the bundle path broken: the restart counter climbs
linearly (4–5 per 15 s) and the unit stays `activating` indefinitely; it never reaches `failed`.

While the Mate server cannot start, nginx still serves the readiness marker.

| | |
|---|---|
| Zerops service status | `ACTIVE` |
| `zerops@nginx` | `active` |
| `zerops@vscode` | active (exited), a no-op |
| `/`, `/healthz` | `404` |
| `{BasePath}/healthz` | **`200`** — a static file nginx serves with no process behind it, which is exactly why readiness is not a proxied route (§2.5) |
| `{BasePath}/` | `502` |

If the flag turns off, `zcp init` removes the Mate unit (§2.1).

### 2.6b Managed browser batches

`zerops_browser` and `zerops_verify`'s render check share one warm browser per
container: the transient systemd service `zcp-browser.service` holds agent-browser's
daemon and its Chrome between calls. It is `Type=forking`, started through
`agent-browser open about:blank`, with the daemon's pid file as `PIDFile`. Its
`RuntimeDirectory` holds the daemon socket, so once the service is gone no client
can respawn a daemon outside it. systemd bounds it: `TasksMax=1000`, `CPUQuota` at
75% of the container's CPUs, `RuntimeMaxSec=3600`, and `KillMode=control-group`
with `SIGKILL`; `UMask=0077` makes every file it writes private to its user.
Chrome's profile lives in `/tmp/zcp-browser`, which `ExecStopPost`
removes on every stop; the sign-in outlives it apart (§2.6c). The daemon exits after
20 idle minutes, and the service ends with it. The service and every step get one
environment built by one function, the same for every isolation, because agent-browser
restarts a daemon whose settings differ from its client's; it names no agent-browser
session, so agent-browser itself never restores or saves a sign-in
(`TestBrowserEnv_IdenticalForTheBrowserAndEveryStep`). In that environment Chrome draws a page's
3D content with Mesa, which the image carries with a library Chrome needs, and the rest of a page
without it, where Mesa is slower; without Mesa's driver Chrome falls back to its own SwiftShader.
A page is offered textures of at most 8192 pixels, as SwiftShader offered it: with Mesa's own
16384 a page that sizes its shadow map by the offer ran Chrome out of memory in a 2 GB container.
Measured in a container on 26 December 2026, one visit to a real 3D game: 32–34 s with
SwiftShader, 25–30 s with Mesa the first time in a browser and 11–17 s after that
(`TestBrowserPage_BPMesa_OnlyThreeDContentIsDrawnWithMesa`).

A call waits on one container-wide `flock` until its own deadline, then fails as
busy. It reuses the warm browser only if the browser is running, the last call in
it ended cleanly (a marker in the runtime directory says `idle`; a caller that died
mid-call leaves it `busy`), neither the idle exit nor the max age can cut the
call, and the service used at most a tenth of a CPU since that call ended (systemd's
`CPUUsageNSec`, recorded in the marker): agent-browser's tab list can miss popups of a
storm and Chrome can keep a hung renderer, so a browser that stays busy while idle is
recycled. One that used more is first waited out, up to 4 s in windows of 250 ms: closing
a heavy page keeps Chrome busy for seconds after a call (4.7 s of CPU in the 6 s after a
three.js example on a Mate, 2026-11-22, then nothing), and without the wait every call
that followed within that time relaunched Chrome and restored the sign-in; a browser
whose use in one window falls to a tenth of a CPU is kept, one still above it at 4 s is
recycled. Otherwise it starts a fresh one. Every call that asks for the browser writes one line to the container's
system log as `zcp-browser`: its wait for the browser, the browser reused or started fresh
and why, the free memory and ceiling before the RAM grant and the grant, its walk with the
milliseconds of each kind of step in it (opening the page, waits, questions, pictures, the
rest), whether it opened its page or went on in a kept one, and how it left the browser, never an address or a command's argument, so a
slow call or a relaunch is readable from outside the agent's session. Each step is its own `agent-browser --json`
process, so a deadline or cancel keeps the finished steps. A call clears the
daemon-wide logs, opens its own tab, and closes every tab but the base one when it
ends; a caller's `window`, `tab new`, `tab close` and their aliases are stripped, so the
base tab is always the first, and a caller's tab list or switch reaches only the call's
tabs (**A call's popups** below). A deadline, cancel, fork exhaustion, unanswered step, CDP wedge or failed
cleanup stops the service instead; the stop has its own bound, so a cleanup that hung
on a spinning tab cannot spend it. A waiting call's own limit starts with its turn: it waits
at most 300 s (a verify's look at the page 30 s), then answers busy, with how long it stood
in the queue and which call holds the browser, without touching it. The unit caps memory at 75% of the container's ceiling at its start and
sets `OOMScoreAdjust=1000`, so Chrome, not the agent, is the first to die of memory.

Each step answers agent-browser's own `error` text verbatim with an `errorKind` beside it:
`wedge` (a CDP wedge signal, which also recycles the service), `invalid-command` (a command,
subcommand or `find` action agent-browser does not know — the call was wrong, not the page),
`stale-ref` (an `@eN` ref no snapshot in the call's tab made; refs die with the tab),
`script-timeout` (an `eval` that ran into the CDP timeout while the page still answered a
trivial evaluate probed under a 5 s bound: the script's promise never settled, the page is
alive — the walk goes on and the service is kept; a probe that fails leaves the step `wedge`),
`slow-page` (an `open` agent-browser's client gave up on — "no response came back" — while one
plain request to the page, sent after it and bounded at 30 s, got an answer: the step notes that
request's time to first byte and status, the walk goes on, a later unanswered step on that page
is `slow-page` too, and the service is kept; a request that gets no answer leaves the open
`wedge`), `server-error`
(the page answered 5xx — the document's status read once after the first-paint wait, never a
step, or that plain request's — so a caller command after it that waits or acts comes back as a
`server-error` step that did not run. The screenshot and the canned tail run, and so do `get`,
`is` and `snapshot` on the error page itself, each noting the status. The service is kept),
`page-not-loaded` (a caller's polling `wait` that zcp ended because the page's own document
threw "Failed to fetch dynamically imported module" at least 2 s before and the page has drawn
nothing: nothing asks for that module again until the page is opened again. The call opens it
again once itself, at the first-paint wait or at that wait, and says so on the `open` step; the
wait ends when the second opening loses a module too, or when an earlier caller command may have
acted, which another opening would undo. The daemon runs one
command at a time and does not drop a wait whose client went away, so while the call's own page is
blank such a wait is asked in turns of 2 s, each `--timeout 2000`, with that tab made active again
between them; once the page has drawn, the rest is asked whole, as `wait --url`, `--load`,
`--download` and a wait for a time always are),
`selector-not-found`, `not-editable`, `timeout` or `other`. A server error anywhere in the walk
puts its message on the result: the status and where to read the server's logs. Otherwise an
open that is `slow-page`, or `timeout` (agent-browser answered that its own wait for the page's
load ran out), says only what the walk measured: the open got no answer (or that answer), the
plain request's time to first byte and status when there was one, that the page had not finished
loading when agent-browser stopped waiting for it (a dev server's bundle still compiling, a
request that never ends), that the steps after the open ran on the page as it was, and that a
long first byte itself means a slow server a later call will find warmed up. `timeoutSeconds`
does not reach agent-browser's load wait, so the message never advises raising it, and it names
none of agent-browser's own bounds, which change with it. Measured: a
Vite dev server's first request took 30 s and its open recycled Chrome as wedged twice, and a
wait for text on a 502 page waited out its 60 s (`TestRunBrowserSteps_OpenWithNoAnswer_ServerAnswers_IsASlowPage`,
`TestRunBrowserSteps_ServerErrorPage_SkipsTheCallersCommands`,
`TestBrowserBatch_SlowPageAndServerError_SaySoAndKeepTheBrowser`). The first-paint wait after the
open is zcp's own step: a page that did not paint within its 5 s comes back as a step that
succeeded, its result saying so, and the walk goes on; any other failure of it stays as it is.
`failedSteps` counts the steps that answered `success:false`, the refused ones included, and a
result nothing else put a message on says "N of M steps failed; the first: COMMAND (ERRORKIND)",
the command cut to 80 characters; a failed step never makes the call an error. A call whose own
5xx document carries the supervisor holding page's mark fails with its words and the appropriate
dev-server status call; no app page opened. `zerops_verify`'s render check reads that error as no
rendered text and reads no rendered text from a walk that recycled the browser, and reads it whatever
the message says otherwise: the failed steps themselves are skipped. `errorsOutput` and
`consoleOutput` are read from the canned tail's `errors` and `console` steps, whose own results
are then dropped, so each appears once; the `network requests` step stays whole, since
`networkOutput` keeps only each failed request's URL, method, resource type and status.
`consoleOutput` keeps agent-browser's `{"messages":[...]}` with only its `warning`, `error` and
`assert` messages, each as its `type` and `text`, and `belowWarning` counting the others it left
out; a caller's own `["console"]` step keeps every level. Only `wait` polls (agent-browser's
25 s default, at most 120 s when asked); `click`, `fill`, `check`, `find`, `get` and `is` look
once. A caller's `wait` whose own `--timeout` asks more than 120000 runs with 120000 and its step
names that; one that times out there adds to its error that zcp ends a wait at 120 s and, on a dev
server, to read `zerops_dev_server action=logs` and call again to wait on. In November 6 of 161
timed-out agent waits asked more and lost at least 570 s, no clean walk with a longer wait ran
past 98 s, and waits that succeeded after 60 s were measured, so the bound is not lower.

`isolation` is one parameter: `tab` (default) is a tab in the warm default context,
so cookies, storage, HTTP cache and service workers carry over between calls, and the
sign-in also across browser restarts (§2.6c); `fresh-context` is `window new`, a new
browser context, which starts signed out; agent-browser cannot dispose one, so the
service stops when that call ends; `new-browser` recycles the service before the call
(`TestWarmBrowser_ReusableOnlyInsideItsBounds`). The Mate's stream endpoint
`~/.agent-browser/default.stream` is a symlink
into the runtime directory, and dangles (no stream) while no browser runs; beside the
stream zcp names the tool call that holds the browser (§5.6, C-16). No
process-name sweep or PID has kill authority. Raw browser tools and provider
lifetimes are outside this service.

**A kept page.** A call with `keep` leaves its page open for one later call: its result's
`page` names it, and a call with that `page` and the same `url` goes on in it, with nothing
opened, reloaded or resized. The url must be the one it was opened at, since a client that
limits who may look at an address (a crewmate) judges the url a call names. Between the two
calls the page is frozen (agent-browser's `tab keep frozen`): its scripts, timers and drawing
stand still, so the idle-CPU check above holds for it too. A container keeps one: any other call
that opens a page closes it first, and one that is gone, or that Chrome discarded and loaded
again, is refused before any of the call's commands runs, never quietly opened anew; the browser
is then handed back as after any clean call. The site the page stands on counts as opened for
the sign-in's save (§2.6c), so a sign-out there sticks. A page is not kept, and
`notKept` says why, after a call that typed an `{{env:KEY}}` value (a later call that does not
name the key would read it), one that ended unclean or did not open its page, and one that left
less than 256 MB below the container's brake. A call that goes on in a page keeps it again only
with `keep`. It is recorded in the browser's runtime folder, so it ends with the browser, at the
latest after 20 idle minutes. Measured in a test container on a real 3D game: 32 s for the visit
that opened it, 4 s for the question after it, the page holding about 400 MB meanwhile
(`browser_keep_SENTENCES.md`).

**A call's popups.** A call's tabs are its own tab, which the setup opened, and every
tab its pages open during the call — a sign-in provider's popup, a `target=_blank` link;
the walk follows them as a person's eyes do. agent-browser 0.39.1 launches Chrome with
`--disable-popup-blocking`, so a page may open one at any time, its load included. While
the call's own page loads — the viewport, the `open` and the first-paint wait the walk
puts first — a tab it opens is recorded and the call's own tab is made active again, so
the paint wait and the document's status are the page's own; that tab is followed once
they ran, before the first caller step. After each caller step it reads agent-browser's
tab list: a tab opened since becomes the active one (the last, when several opened); when
the active tab closed, the tab that was active when it was seen is active again while it
is open, and the call's own tab otherwise (the list names no opener); else the walk's
active tab stays active, whatever agent-browser made active (it activates a discovered
page only when its next command drains the event, so a `wait` that started before the
popup existed polls the opener throughout, and after a close it falls back to a
neighbour, the base tab among them). A list that fails while a tab the call opened is
active is asked once more; one that fails again runs no caller step more — each comes
back "not run", the screenshot too, while the canned tail runs — since the next step
could run in the base tab. Each tab the walk or the caller makes active is brought to
front and holds focus — `window.focus()`, then a wait until `document.hasFocus()` has
held for 900 ms, at most 3 s — and a newly opened one first gets the first-paint wait; a
hold cut by the page moving on by itself (its script redirected it) is held once more
after the next page's first paint. A provider that arms its Approve only after its page
has had focus for about 600 ms is so armed before the next step, and agent-browser's
`click` does not wait for an enabled button (measured: it answered success on a
just-opened popup's disabled Approve, which did nothing). This time is the call's own:
every step the walk takes for a tab is bounded by the call's deadline, and with under
10 s of it left the walk only switches, without the paint wait or the hold, and says so
in the `note` of the step after which it did. A popup that closes itself once done can
close under the step after the one that finished it ("Session with given id not found",
measured), and the step that finished it can fail the same way when its own effect
closed it. A failed step in a tab the call opened that is gone after it runs once more in
the tab the call is back in only when it cannot act — agent-browser 0.39.1's `wait` for a
time, a selector, text, a URL or a load state (not `--fn`, which runs the page's script,
nor `--download`), `get` text, html, value, attr, url, title, count, box or styles, `is`
visible, enabled or checked, and `snapshot` — and the result holds that run; any other
step keeps its one answer, which adds that the popup closed under it and the step was not
run again: a key, click, fill or script run twice would act on the opener's site. Such a
step's "Target closed" is no CDP wedge, since the tab list after it answered. The
caller may also list and switch: `["tab"]` or `["tab","list"]` answers the call's tabs
only, and `["tab","t<N>"]` with an id from that list switches; a switch to a tab open
before the call — the base tab, another call's leftover — does not run and comes back as
an `invalid-command` step, as do a label or target id, `tab new` and `tab close`. Every
name agent-browser 0.39.1 takes for a refused command is refused (it matches names
exactly, case included): `open`, `goto`, `navigate`, `close`, `quit`, `exit`, `window`,
and `batch`, whose commands of its own could be any of them; a command's name is read
past agent-browser's global flags, so a flag before it lets none through. The walk's own
steps are none of the result's, so each step's echo stays the command as written, and
`{{env:KEY}}` substitution and redaction (§5.8a) apply to a popup's commands and answers
as to any other step. The save of the kept sign-in (§2.6c) reads the call's own tab —
the one the setup opened — from the tab list, whatever is active, so a popup that opened
after the walk's last look never puts its site in the kept file; the cleanup closes the
popups with every other tab, and a `fresh-context` call's popups open in its own context
and end with it. Each caller step costs one tab list more
(about 10 ms) and each switch 0.9 s. Measured with agent-browser 0.39.1 and Chrome against
an opener whose "Sign in" opens a provider popup that arms "Approve" after 600 ms of focus
and posts back and closes on approve: one call clicked Sign in, filled `{{env:KEY}}` into
the popup (the result carried the placeholder only), clicked Approve, and the opener said
signed in; a page that opened the provider while it loaded kept its own paint wait and
status and its first caller step ran in the popup; a popup a timer opened as the call
ended was not saved from; a switch to the base tab or to a tab opened before
the call was refused; the cleanup left the base tab only; the next `tab` and
`new-browser` calls were signed in to the provider and a `fresh-context` call was not
(`TestRunCallSteps_APopupThePageOpensIsWhereTheNextStepRuns`,
`TestRunCallSteps_APopupOpenedDuringLoadLeavesThePagesOwnLoad`,
`TestRunCallSteps_AClosedPopupReturnsToTheTabItWasOpenedFrom`,
`TestRunCallSteps_APopupWhoseOpenerClosedReturnsToTheCallsOwnTab`,
`TestRunCallSteps_ATabListLostAfterAPopupRunsNoStepBlind`,
`TestRunCallSteps_AFocusHoldCutByARedirectIsHeldOnTheNextPage`,
`TestRunCallSteps_AFollowWithLittleTimeLeftOnlySwitchesAndSaysSo`,
`TestRunCallSteps_AStepAClosingPopupRanInRunsAgainInTheTabBeforeIt`,
`TestRunCallSteps_AStepThatMayActRunsOnceWhenItsPopupClosesUnderIt`,
`TestRunCallSteps_APopupClosingUnderAStepIsNoWedge`,
`TestBrowserReadOnly_OnlyCommandsThatCannotAct`,
`TestRunCallSteps_ATabOpenBeforeTheCallIsNeverReached`,
`TestRunCallSteps_TheTabListNamesOnlyTheCallsTabs`,
`TestBuildCanonicalBatch_ACommandIsReadPastItsGlobalFlags`,
`TestBuildCanonicalBatch_EveryNameOfARefusedCommandIsRefused`,
`TestSaveBrowserSignIn_ReadsTheCallsOwnPageNotAPopups`).

### 2.6c The kept sign-in

The warm browser is replaced often — after 20 idle minutes, after any call that did not
end cleanly, at its max age, after a `fresh-context` or `new-browser` call, on a
container restart — and its profile goes with it. What a sign-in leaves, the cookies and
local storage of the default context, is kept apart in one file zcp owns, so the next
browser starts signed in. zcp restores and saves it through Chrome's DevTools protocol
itself, on the browser target of the Chrome agent-browser drives — whose websocket URL
agent-browser's `get cdp-url` names, since only its daemon knows the Chrome it runs now
(a relaunched Chrome has a new port and profile folder) — and never loads a site for
either: cookies are read and set browser-wide (`Storage.getCookies`,
`Storage.setCookies`), and local storage, which Chrome hands out only to a page of its
origin, on the base tab, borrowed through a DevTools session of zcp's own: while zcp holds
it, it answers every request of the tab itself with an empty page (`Fetch`), with service
workers bypassed, so the tab never reaches the network. Why: with
agent-browser's own `state save` and `state load` (0.39.1), both of which open each origin
for real, a real Mate's end-of-call save added more than 5 s to 23 of 73 measured calls
(at most 20 s), and on a Mac 7–9 of 32 saves stalled about 35 s inside agent-browser's
read of an origin through a temporary tab (measured); the restore opened each
saved site under a 4 s bound, a cold Chrome's first navigation missed it, and the site's
storage was dropped and Chrome relaunched. The browser's start restores nothing. The file
keeps agent-browser 0.39.1's state format (`cookies`, `origins` with `localStorage`, and
zcp's `zcpLastUsed`), so every kept sign-in carries over.

- **Which calls keep it.** A `tab` or `new-browser` call restores it into a browser
  started for that call, and every call of either isolation that hands the browser back
  warm saves it. `new-browser` recovers from a browser that misbehaves — Chrome's process
  state, not who is signed in — so it keeps the sign-in; a clean identity is
  `fresh-context`, which neither restores nor saves: its new context starts and stays
  signed out, and the browser it ran in is stopped, never handed back, so nothing of it
  is saved (`TestBrowserKeepsSignIn_TabAndNewBrowserKeepFreshContextNever`).
- **The restore.** Before the call's own tab opens, under one bound of 5 s for the whole
  restore. The kept origins are pruned first (see **Use and expiry**). A kept file zcp
  cannot read, or that is no kept state, is set aside — renamed to
  `zcp-default.json.aside`, one copy at most, never restored again — and the call runs
  signed out; the next clean save writes a new kept file. Otherwise, into the Chrome
  whose base tab agent-browser lists — the connection must find that tab — every kept
  cookie is set, all in one command; when Chrome refuses that, one by one, so a cookie
  Chrome refuses costs only itself: it is named, and the next save no longer keeps it.
  Then each kept origin's local storage, most recently used first, is written on the
  borrowed base tab, given back after the last one. The write checks the page's origin
  before it writes: a stub that landed elsewhere — Chrome's HTTPS upgrade of a kept
  `http://` site — writes nothing, and the site stays kept, named as not restored. Only
  a site whose page refuses the write (its script throws: a quota) is dropped from the
  kept file and named. Any other failure — the bound out, the connection closed, the tab
  or Chrome dead — stops the restore there: that site and every one after it stay kept
  and are named as not restored, and an empty read of them in this browser cannot erase
  them. Cookies that do not get in — Chrome not reached, or the bound out before they
  are set — and a base tab that is another one after the restore — Chrome died and
  agent-browser relaunched it empty — leave the browser without the kept cookies: its
  saves are refused (see **The save**), so they stay kept, and no later call reuses it.
  A restore never restarts the browser.
  Measured on a Mac with agent-browser 0.39.1 and Chrome 157: a fresh browser got back an
  httpOnly cookie and the local storage of four sites — among them a dead `.invalid`
  origin, a site whose service worker hangs every navigation and a page that never
  finishes loading — in 85 ms, with no request to any of their servers; 20 origins take
  about 0.2 s (`TestRestoreBrowserSignIn_AFileThatIsNoKeptStateIsSetAside`,
  `TestRestoreBrowserSignIn_EveryKeptCookieAndSiteComesBackWithNoSiteLoaded`,
  `TestRestoreBrowserSignIn_ASiteChromeRefusesLosesOnlyItsOwnStorage`,
  `TestRestoreBrowserSignIn_ARestoreThatRunsOutDropsNothing`,
  `TestRestoreBrowserSignIn_AChromeThatDiesMidRestoreKeepsEverything`,
  `TestRestoreBrowserSignIn_ASiteChromeUpgradesToHTTPSIsKeptNotWrittenElsewhere`,
  `TestRestoreBrowserSignIn_CookiesThatDoNotGetInStopTheSaves`,
  `TestRestoreBrowserSignIn_ACookieChromeRefusesCostsOnlyItself`).
- **The borrowed base tab.** zcp opens no tab of its own: agent-browser adopts every tab
  it discovers (its daemon drains Chrome's target events every 100 ms), and a stub tab
  opened and closed behind its back left it a stale entry — on a Mate with agent-browser
  0.39.4 every hand-back then failed closing a tab agent-browser no longer had, which
  stopped the warm browser after every call, and a new browser's next command waited
  out agent-browser's 30 s read limit. So zcp borrows the base tab, which agent-browser
  keeps on `about:blank` and never runs a call in, for one restore or save, and gives it
  back whatever happened, its bound run out included (2 s of its own): back on
  `about:blank` and its DevTools session detached, which takes the request answering and
  the service-worker bypass with it. The warm browser runs Chrome with its back/forward
  cache off (`--disable-back-forward-cache` in `AGENT_BROWSER_ARGS`, the same on every command
  so agent-browser never relaunches for it), so no stub page sits there, a renderer apiece,
  while the browser idles: with the cache on, a Mate's idle browser held 15 renderers
  against 11, and Chrome 157 refused clearing the base tab's history there ("Not attached
  to an active page"). A call's tabs close when it ends, so the cache held nothing else. The same
  variable tells pages that a mouse is there (`--blink-settings`), since Chrome in a container
  finds none and would answer `hover: hover` as a phone. agent-browser's tab list is the same before and after
  (`TestSaveBrowserSignIn_OpensNoTabAndGivesTheBaseTabBack`,
  `TestBrowserEnv_TheWarmBrowserKeepsNoPageInItsBackForwardCache`). Measured on a Mac with
  agent-browser 0.39.4 and Chrome 157 through zcp's own steps: a fresh browser's restore
  10 ms, each hand-back (save, tabs closed) 72–79 ms with no error, the next `tab` call
  reused the warm browser, and a `new-browser` call took the browser's start (1.1 s) +
  restore (42 ms) + setup and walk (0.1 s).
- **What the call says.** A call whose new browser could not restore all of the kept
  sign-in says so in its result's `keptSignIn` field, never in `message`, and it never
  marks the call failed; a later call on the same browser does not repeat it.
  `zerops_verify` passes it on in its HTTP check's `keptSignIn` and keeps the rendered
  body text. The words, joined as they apply: a file set aside — "The kept sign-in could
  not be restored: its file could not be read, so it was set aside. This call ran signed
  out; signing in again keeps the new sign-in."; dropped sites — "The saved local storage
  of <sites> was dropped: the page refused to take it back while this call restored the
  kept sign-in. Sign in there again if it needs it."; refused cookies — "Chrome refused
  the kept cookies <name (domain), …>, so they are no longer kept. Sign in there again if
  it needs it."; sites not restored — "The saved local storage of <sites> was not
  restored in this call; it is still kept."; a browser whose base tab cannot be read after
  the restore — "The kept sign-in was restored, but this browser could not be confirmed as
  the one it went into, so a sign-in made in this browser is not kept; the kept sign-in is
  still kept for the next new browser."; cookies not restored — "The kept sign-in's cookies were not
  restored in this call. They are still kept for the next new browser; a sign-in made in
  this browser is not kept."; and "The rest of the kept sign-in was restored." only after
  dropped sites or refused cookies when it is true. Up to three sites or cookies are
  named; no value is
  (`TestRestoreBrowserSignIn_ABrowserItCannotConfirmSaysSoAndHoldsNothing`,
  `TestBrowserBatch_ASignInThatCouldNotBeRestored_IsItsOwnField`,
  `TestRenderHTTPRoot_AKeptSignInNote_KeepsTheRenderAndIsPassedOn`).
- **What the browser holds.** zcp keeps, in the browser's runtime folder — so it dies with
  the browser — a presence file (`zcp-signin.json`, written inside the call's lock, 0600,
  never through a symlink): whether the browser holds the kept cookies (their restore
  succeeded, or none were kept), and the origins an `open` step's page ended on in this
  browser, read from each step's answer: those, and the call's own page, are the origins
  a save reads. It also keeps the kept origins with storage this browser did not get
  restored, and the base tab's CDP target when the kept sign-in was restored:
  agent-browser relaunches a Chrome whose process exited or whose connection died — an
  OOM kill, which `OOMScoreAdjust=1000` makes likely — on the next command, inside the
  same service, with a new, empty profile and a new base tab (`cdp/chrome.rs`,
  `actions.rs`), so another base tab means the kept sign-in is no longer in the browser.
  A call that keeps the sign-in reuses the warm browser only while it holds the kept
  cookies in the Chrome they were restored into; any other — Chrome relaunched, or
  cookies not held — is stopped and the call restores into a fresh one
  (`TestRecordBrowserOpened_TheOriginAnOpenEndedOnIsRead`,
  `TestKeptSignInLetsReuse_OnlyTheChromeTheSignInWasRestoredInto`).
- **The save.** At the end of every call that hands the browser back warm, inside the
  call's lock, before its tabs close and the marker says `idle`, under one bound of 5 s.
  A browser that does not hold the kept cookies saves nothing — logged — so a call that
  restored them only in part never writes its own over them; nor does one whose base tab
  is no longer the one they were restored into — Chrome relaunched empty during the
  call: that save is refused and logged, the browser is left holding nothing so no later
  call reuses it, and the call's `keptSignIn` says "Chrome restarted empty during this
  call, so the kept sign-in was not in it: it is still kept for the next call, and a
  sign-in made in this call was not kept." Otherwise zcp reads every cookie of the
  default context and, on the borrowed base tab, the local storage of each origin it reads: every
  origin an `open` step ended on in this browser, and the origin of the call's own tab's
  page — the one the setup opened, found in the tab list whatever is active, so a popup
  still open on an identity provider never puts its site in the kept file. An origin this
  browser did not get restored is not read, so opening it cannot erase storage it never
  got; one whose read fails — the stub landed elsewhere, an HTTPS upgrade among them — is
  logged and keeps its kept entry. The connection must find the base tab agent-browser
  listed: a Chrome relaunched between the tab list and the read saves nothing, is left
  holding nothing, and the call's `keptSignIn` says Chrome restarted empty, as above. Session storage is never
  read. zcp merges the result with the kept file: the saved cookies replace the kept
  ones, since the browser holds every kept cookie; each origin read is what the save
  holds for it, nothing when its storage is empty, so a clear sticks even after the page
  left the site; a kept origin the save did not read keeps its kept entry. The result is
  written into the directory's `.tmp` and renamed over `zcp-default.json` only once it is
  a kept state, so a save that fails or runs out leaves the kept file as it was. It is
  logged and neither fails the call nor recycles the browser. So a sign-in survives a
  recycle that follows within seconds. Measured on a Mac with agent-browser 0.39.1 and
  Chrome 157: a save reading three sites — one whose service worker hangs every
  navigation, and the call's own page still loading an image that never answers — took
  53–70 ms, with no request to any of their servers. agent-browser saves nothing itself:
  no periodic save and no save as its daemon exits idle. Nothing is lost by that: a page
  runs only inside a call, a kept page (§2.6b) is frozen before the call's save, and every
  clean call ends with a save. A browser zcp stops — a
  recycle after an unclean call or a wedge, `new-browser`, the max age, a `fresh-context`
  call's end — saves nothing: the last good save stands
  (`TestHandBackBrowser_SavesTheSignInBeforeTheBrowserGoesIdle`,
  `TestHandBackBrowser_AFailedSaveStillHandsTheBrowserBack`,
  `TestSaveBrowserSignIn_ABrowserWithoutTheKeptCookiesSavesNothing`,
  `TestSaveBrowserSignIn_KeepsTheSitesTheBrowserDidNotRead`,
  `TestSaveBrowserSignIn_TheWayOutEmptiesWhatItClears`,
  `TestSaveBrowserSignIn_AClearSticksWhereverThePageWent`,
  `TestSaveBrowserSignIn_ASiteNotRestoredIsNotErasedByOpeningIt`,
  `TestSaveBrowserSignIn_ASiteWhoseReadFailsKeepsItsStorage`,
  `TestSaveBrowserSignIn_ReadsTheCallsOwnPageNotAPopups`,
  `TestSaveBrowserSignIn_ASaveThatRunsOutKeepsTheLastSave`,
  `TestSaveBrowserSignIn_AnotherChromeThanTheListedOneSavesNothing`,
  `TestHandBackBrowser_AnotherChromeThanTheListedOneSaysTheSignInWasNotKept`,
  `TestHandBackBrowser_AChromeRelaunchedDuringTheCallSavesNothing`,
  `TestBrowserBatch_WhatTheHandBackFoundReachesKeptSignIn`,
  `TestReleaseBrowser_ARecycledBrowserIsNeverHandedBack`).
- **Use and expiry.** Each kept origin carries its last use, `zcpLastUsed`, set when a
  save reads it — an `open` step ended on it, or it was the call's own page; a restore
  alone is not use. agent-browser 0.39.1, which once read the file, ignores the field:
  its `OriginStorage` (`cli/src/native/state.rs`) derives `Deserialize` without
  `deny_unknown_fields`. An origin no call used for 7 days — a site gone or renamed — is
  dropped at the next restore or save, and only the 20 most recently used are kept, the
  latest first, so a restore stays bounded; an entry without a last use counts as used at
  that moment. The whole file's own 7-day expiry stays
  (`TestRestoreBrowserSignIn_ASiteUnusedForAWeekIsDropped`,
  `TestRestoreBrowserSignIn_KeepsTheTwentyMostRecentlyUsedSites`,
  `TestSaveBrowserSignIn_OnlyUseRenewsAKeptSite`).
- **Logged.** Every restore or save that fails, and every save refused, is logged on
  zcp's stderr with the kept file's path or the origin and Chrome's own message, never a
  value.
- **What is kept.** Every cookie of the default context (with its partition, for a
  partitioned cookie), and the local storage of every origin a save read in the last 7
  days, the 20 most recently used, until a restore drops it or a page of its site clears
  it. Session storage, the HTTP cache and service workers are not kept.
- **Where, and how private.** `$HOME/.agent-browser/sessions/zcp-default.json`, `$HOME`
  being `/home/zerops` on a Zerops container: outside the workspace `/var/www`, which
  holds git checkouts and is mounted into dev services, and no checkout itself. zcp
  resolves `$HOME`'s symlinks first; a `$HOME` that is relative, `/`, or `/var/www` or
  inside it keeps nothing, and every call runs signed out after a browser replacement.
  Before a keeping browser starts, zcp creates `~/.agent-browser`, `sessions` and its
  `.tmp` one by one with mode 0700 and refuses any of them that is a symlink, which
  fails the call naming the path; it tightens a looser one of them to 0700 and its own
  files (the kept file and the set-aside copy) to 0600; a symlink where one of its files
  belongs is removed, never followed; and it reads and writes its files without following
  a symlink. The unit's `UMask=0077` makes every file agent-browser writes 0600. The file
  survives a browser stop and a container restart (`$HOME` survives it); a redeploy may
  lose it (`TestReadyBrowserState_LeavesTheSignInPrivate`,
  `TestReadyBrowserState_RefusesASymlinkedDirectory`,
  `TestReadyBrowserState_ASymlinkedKeptFileIsRemovedNotFollowed`,
  `TestBrowserUnitArgs_FilesTheBrowserWritesArePrivate`).
- **Expiry.** As a keeping browser starts, zcp removes its kept file and its set-aside
  copy when they are older than 7 days — long enough to span a weekend and a paused task,
  short enough that a sign-in nobody uses does not sit in the container for weeks — and
  touches no other file in the folder, which other programs' saved sessions share
  (`TestReadyBrowserState_ExpiresOnlyItsOwnFiles`).
- **No encryption.** The file is not encrypted: a key would live in the same container,
  readable by the same user as the file, so it would protect against nothing the modes
  do not, and a lost or changed key would leave the file unloadable.
- **The way out.** A Mate forgets a sign-in by passing the signed-in page as `url` in a
  `tab` call and running `["cookies","clear"]` and `["storage","local","clear"]` before the
  call leaves it: that page's origin is one an `open` step ended on, so the save reads
  it even after the page then leaves the site (an app's sign-out redirecting to an
  identity provider, a popup), keeps no cookie and nothing for that site, and the next
  browser, even after a `SIGKILL`, starts signed out there. A site reached only by a click
  is read only while the call's own tab is still on it as the call ends; another site's
  saved storage is that site's to clear. The tool's `isolation` words say so: "To forget
  a sign-in, pass the signed-in page as url in a tab call and run ["cookies","clear"] and
  ["storage","local","clear"] before the call leaves it; the next browser starts signed
  out there."

### 2.7 Base path on the mate side

nginx strips the prefix (§2.4); the server learns its **public** prefix from `T3CODE_BASE_PATH`
(zcp passes no `--base-path`, `docs/mate-contract.md`) and joins it onto every absolute URL it emits (`/ws`,
well-known). The container serves no web client: only the hosted client is released (§3.13), and
it addresses a Mate at `<container origin>/mate/`. The descriptor's `basePath` is
**optional**: an older server stating none is still accepted, so a client pointed at a server
published under another prefix reaches a descriptor that disagrees — a mismatch a status code alone
cannot see.

A request still carrying the configured prefix past nginx (a `proxy_pass` missing its trailing
slash) gets a **loud `404 application/json`** naming the mistake. A tolerant ingress-side strip was
dropped — any middleware passed to Effect's `HttpRouter.serve` leaves its `R` type parameter
unsolvable, a structural dead end. `/mate/` is the only supported origin.

### 2.8 zcp's side of the contract

The zcp↔Mate contract is `docs/mate-contract.md`: the release, the launch, the environment, the
state file, the Observe credential and the lease tell. This section holds what zcp does at that seam
and what it reads from HQ about the Mate.

- **Registration and access.** HQ resolves a presented project key and checks whether that same key
  can read its own value in clear among the project's and non-system services' variables, refusing
  it if visible; no organisation key is needed for registration. The Mate keeps no member list and
  reads no member of its organisation: HQ's ticket names the role a person enters at (§3). A stale
  known key is checked on a later non-Git admission,
  not by an hourly idle-link sweep.
- **Link.** The Mate dials HQ over native IPv6 only, then reconnects with backoff after the link
  ends. HQ sends JSON `{"type":"ping"}` and the Mate answers JSON `{"type":"pong"}`; HQ closes a
  silent link `4408`, counting any received application frame as liveness. When the `welcome` frame first
  advertises `pingIntervalMs`, the Mate also closes the link after no inbound frame for three of
  those intervals (mate HL5).
- **Stand-up.** Once the server sends stand-up, zcp asks HQ for the Mate's state and, if applicable, the
  recipe once; a refused key is returned at once, without a link-wait loop. The shared HQ client may
  retry a `503` within its bounded budget (zcp `internal/tools/standup.go`, `internal/hq/client.go`).
- **Git.** Every git credential zcp answers for HQ's own host — `zcp hq git-credential` in the
  `zcp` container and a relayed `zcp git` call (§6.8) — is Basic `mate:<ZCP_API_KEY>`: the project
  key the container already has, read from the live env store at each call, which HQ asks Zerops
  about on the push. No new stored secret and no `serve` flag; a container without the key declines,
  so git never sends an empty password. The key reaches a dev service only over a relayed call's
  ssh session and is never written there: zcp's own git in a dev service — the wiring's fetch,
  the `main` check — runs as a relayed script too (`ops.RelayedSSH`), so a dev service stores no
  Git credential, and neither does a pool: zcp's git in a lease runs relayed too and the
  agent's through `zcp git <alias>` — a lease's checkout resets the helper list before its hint, so
  the Mate's own HQ helper (Configure, §2.1) never answers on its mount (LP-HQ-HINT) — (`spec-workflows.md` §8 DP-12, DP-16) (zcp
  `internal/hq/gitcredential.go`, `internal/ops/git_relayed_script.go`;
  `TestGitCredential_AnswersOnlyTheLinkedHQ`, `TestRunHQGitCredential`,
  `TestBrokeredGit_Relay_HQFrame_AnsweredWithTheProjectKeyAnyPath`,
  `TestRelayedSSH_ZcpsScriptReachesHQWithTheProjectKey`,
  `TestRelayOnly_HWRelayOnly_ADevServicesPushToHQLandsWithTheProjectKeyAlone`).

The Observe child credential belongs to the normal ZCP authorization context: Mate writes it and zcp
reads it (`docs/mate-contract.md`; zcp `internal/hq/observation.go`, `internal/hq/observe_credential.go`).
HQ binds ordinary ZCP credential establishment to the verified person and exact native parent;
child issue, renewal and acknowledged delivery belong to HQ/Mate. No separate Observe consent
is required. The owner opening their own unauthorized Mate's conversation counts as the explicit
reconnect: on a current, non-stale unauthorized read the client submits `authorize-observe` once
per organisation and project in the session. A colleague's Mate or a stale read does not trigger it;
starting a turn and provider login do not establish the context (§3.3, §3.6).

The Mate's state is HQ's, and zcp asks HQ for it at the moment a tool or the Mate's service needs
it, never keeping a copy. Each read names the parts its caller uses in `parts`:
`GET /api/mate/state?parts=<comma-separated parts>` under the project key answers `{ "mate": object }`,
the Mate's state as HQ's protocol defines it, or HQ's refusal, `404 mate_not_found` for a project
HQ holds no Mate on (HQ's protocol). A read HQ does not answer is
"HQ unavailable" (`UnavailableError`), and the reader says so; it never answers from an older state.
HQ's refusal or an answer zcp cannot decode is the read's cause. The state carries a required non-negative `rev`, its project identity and its
Chief standing. zcp ignores keys it does not know and decodes each remaining section and change
independently. An unread entry gives its cause. Other parts remain available, including changes
whose identity and standing the read can establish; a caller that reports facts says when a part
was unread.
zcp reads the state file the Mate's server keeps (`docs/mate-contract.md`); one without `chief` makes
zcp ask HQ for its Chief (§2.11).
zcp's trigger is a move the file names: on a replacement the Mate's service asks HQ (the Preview
build watch, §2.8a.6; the preview pass, §2.8e, which also releases settled copies,
`docs/spec-workflows.md` §8 DP-34) when
`builds`, `merged`, `ended`, `closed` or `wake` names an ID that the file of its last read HQ
answered with the Mate's state did not, and asks once for all
of them; at its start it asks once, on the file as it then stands, and until HQ answers a read it
asks at each replacement. Any other replacement reads nothing once HQ answered a read on every ID
the file names, a link's opening or end included: HQ keeps a delivery HQ could not hand over while the
link was down and sends it again on every later link until the Mate acknowledges it (HQ's protocol,
*Deliveries and link values*), so it arrives named. A link's opening is only told to the Preview build watch, which reads HQ again while it
holds a build (§2.8a.6). If HQ does not answer a whole read or sends empty or incomplete JSON, zcp asks
again after 10 s, 20 s and 40 s, then every minute until HQ answers. The server already
acknowledged the delivery, so no further file replacement need name it. A refusal, a missing
identity or a complete answer of the wrong shape waits for the next replacement. A file without `merged` is a server's that names no merge:
zcp asks HQ at each replacement of it. A zcp that reads nothing in the file and asks HQ at each
replacement keeps working.
A replacement that changes only `turn` or `chief` asks HQ nothing; zcp's Mate service reads it for its dev
pools (§2.8f). The file names no other move. HQ sends no `state` frame and delivers neither a move of the Mate to
another application nor a repository's origin moving, a following or an unfollowing (HQ's
protocol, *Mate link*), so no server can name them; zcp needs neither as a wake. Each bootstrap,
adopt and develop start reads the Mate's state from HQ, wires each pair to the application HQ holds
the Mate in now and keeps the origin its repository has there (§10.10, *A Mate's git*); the
service's start keeps the origins too. An ended change's copies are released, and its previews
deleted, by the preview pass its `change-ended` wakes (§2.8e).
`mergeLimited: true` is present while the application limits who merges and changes only
what zcp says (§10.10 *An application that limits who merges*). HQ also says
what the application has: `production: "zerops" | "git" | "outside"` (how its production is
run; absent while it has none), `stage: {name, source,
afterMerge}` for a Mate that lives in its application's Stage (a Stage born with its own Mate,
whose project is the Mate's: its name, the branch HQ deploys onto it, and its After merge rule
`every-push` or `manual`; absent for a Mate in a project of its own) and `mates`, how many Mates
the application holds, this one included — present for every Mate in an application, absent for
one in none. An absent `production` alone does not tell an application without one from a Mate in
no application, so zcp reads "no production" only beside a `mates`; a kind
zcp does not know says nothing about production. They too change only what zcp says (§10.10
*What the application has*). No authorization is decided from the state. What zcp does with
it: §6.3,
_Release on archive_; the preview pass, §2.8e (zcp `internal/hq/mate_state.go`,
`internal/tools/hq_dev_git.go`, `internal/hq/file_watch.go`).

The agent names the task a Draft does. The Mate server gives the agent a taken task's id with
each turn of that task's chapter: the turn of the task's brief and each later turn until another
task's brief reaches the agent. `zerops_workflow action="open-change"` takes it as `task=<task
UUID>`, which the agent passes only when the Draft does that task's work. zcp sends it as `task` in
`POST /api/mate/changes` (HQ `spec/protocol.md`, Opening), including when reusing an open change.
Without it, zcp sends the task of the addressed lease, if any. If both name different tasks, zcp
refuses `task_differs` before the opening write. HQ refuses `409 conflict` with `not_taken_here` if
the task is no longer this Mate's and `task_differs` if the branch's change carries another task.
The open answer carries `task` only after HQ confirms the link. If zcp already knows of the Mate's
open change on the branch when the lease first takes a task, it opens the same branch with the task
so HQ can link the change in the opening write (`docs/mate-contract.md`, *The lease tell*). A later
open still carries the saved task. Neither side links a change to a task outside an opening write.

`task` is the agent's argument, not a contract fact. A zcp without it refuses the call as an unknown
argument, and a Draft the agent then opens without it links no task; zcp releases it before a Mate
release names it, and a container restart installs zcp before the Mate (§2.9). zcp reads no task from
the provider session's environment: an older Mate's launch value is ignored, and its Drafts link
only a lease's task.

An agent's acquire for a branch new to origin takes `base: "main" | {change, version}`,
`ask: {likely: "main" | <change number>, reason: "same-files" | "nothing-in-common", work}`,
or `combine: [<change number>, …]` (§10.10). `work` names the new work in a few words, as its
change will likely be titled; zcp trims it and refuses one that is empty, longer than 80
characters or more than one line. The recommendation pairs `main` with `nothing-in-common`
or a listed change with `same-files`. Where the person's default is to be asked, an `ask` with
`nothing-in-common` starts the branch from main and asks nobody: only work that touches a waiting
change's files is the person's call. `candidates.start` carries `{repo, candidates}` when the agent
needs to resolve a base. An `ask` answers `requested.start` with
`{id, repo, work, candidates, likely, reason, branch}` (`branch`, the new branch, is optional). In both replies an entry is
`{number, version, title, authorUserId, acceptedAt}`. Main is always a choice. Both replies
reserve nothing. On `requested.start` the agent says one sentence and ends its turn. Mate
opens the `start` ask with that payload. Its answer is `main` or `change:<number>@<version>`,
where the change is an offered candidate and the version its Accepted version when the person
answered, which can be newer than the one offered. The agent calls acquire with the answered
`base`; a version that no longer holds is refused with `base_moved`. `work` is additive: a
Mate server that does not read it shows the question without it.

The agent places new work with `place: {grouping, needs, work}` instead: `grouping` is
`same-draft:<N>` (work the person judges with this Mate's open Draft #N), `separate` or
`unrelated`, `needs` is `none` or `change:<N>` (work that needs #N's code). A new branch with no
place beside an open Draft of this Mate refuses before anything is reserved. #N is any open Draft
of this Mate in the application: in a repository where it holds no commit yet, an acquire of #N's
branch starts it from main. A Draft whose `base` HQ names stays in one code repository (HQ refuses the join
with `base_one_repo`), so work placed into it elsewhere is refused. `same-draft` otherwise answers
`placed: {into, branch}` and reserves nothing new, its words naming the `needs` change that
neither main nor #N's start holds: the work goes on #N's branch and is
handed over with `handoverScope: "added"`, which ends the Accept the Draft holds (its build
open, or one HQ keeps for the repair and says as `acceptKept`); a repair of that Draft's own work is `"repair"`. HQ refuses added work with `409 build_open` while
a build of the change is queued or running, and zcp tells the agent to wait for its end. `unrelated` starts from main.
`needs: change:<N>` starts on #N's Accepted version only while HQ's `startPlace` is `accepted` and
the candidate is not `newerThanAccepted`; otherwise it answers `placed: {waitsFor, branch}`,
acquires nothing and the agent tells the person to accept #N first. `separate` beside an open
Draft asks the person: `requested.start` also carries `why: "same-files"` and `places`
(`{place: into|on|main, change, version, without}`), and an `into:<N>` answer is acquired with
`grouping: same-draft:<N>`, which asks again when #N was accepted since the card, unless the card
said so already. On a card asked for on an offered Draft's own branch, `requested.start` names no `branch`
and every other answer takes a new one: a branch that exists keeps its start. HQ's `newDraft` speaks of work outside a task, and the
task is bound only after the acquire, so a new branch starts whatever it says: while it is not
`admitted`, `nextActions` tell the agent that work outside a task waits on its branch. Each start answers its one sentence as `placed`. A `combine` is sent to HQ at the open
as `combine`, and a placement kept past the branch's leases is read back at its open (zcp
`internal/ops/lease_place.go`).

A turn that answers another Mate's ask (`ZCP_SERVING_FILE`'s second line is `ask`, §6.10, C-17; zcp advertises `serving-ask`)
draws no card: no person watches it. zcp acquires the likely start in its place: a new Draft
from main where the card offers one, else the Draft the work names (`into`), else the asked
likely Accepted version, and its `nextActions` tell the agent to say in its answer which start it
took and to ask the asker there when another start would change the work. A card with no such
start (work into a Draft that holds a person's Accept, which added work ends) acquires
nothing and the question goes back in the answer; an acquire without an ask still answers its
candidates' list (zcp `internal/tools/lease.go` mateServedStart).

A project without a Mate uses the plain-project door (§6.7); it does not change this Mate
contract. Once the project has a Mate, zcp uses the
existing Mate routes and credential flow at the same repository addresses.

The Mate's `hello` includes the project key, `serviceId` and its public `origin` (HQ's protocol, *Mate link*).
The origin must use HTTPS and have no path. HQ requires no particular host suffix. HQ validates it,
keeps it with the link and returns it in the ticket answer; an invalid origin closes the link as
bad hello. No Zerops read discovers it: the server takes it from the platform's `zeropsSubdomain`,
which reaches its environment through the live env store (`docs/mate-contract.md`, MD-8), so nothing is set by hand
(mate ZC2).
Without a public origin the Mate does not link and reports `not-linked` / `no_public_origin` (mate HL3).

### Invariants

| ID | Invariant |
|---|---|
| MD-1 | The init step never fails the container start, degrading instead — for a missing project or a unit-removal failure; it installs nothing. `TestRun_Mate_NoProjectID_Degrades`, `TestRun_MateDisabled_UnitRemoveFails_Degrades`. |
| MD-2 | `ServeArgv` carries no flag whose support depends on the installed bundle, and no launch runs `serve --help`; the public prefix rides `T3CODE_BASE_PATH` on every launch. `TestServeArgv`, `TestStart_Mate_Argv`, `TestStart_Mate_BasePathRidesTheEnv`. |
| MD-4 | A Mate has no editor. nginx serves the Mate routes and returns `404` elsewhere. |
| MD-5 | `{BasePath}/healthz` answers before AND after the first `zcp init` completes, as parseable JSON, whether or not a step degraded. `TestRunNginx_HealthzServesTheInitMarker`, `TestRunNginx_HealthzFallbackIsValidJSON`, `TestRun_WritesInitCompleteMarker`, `TestRun_Mate_DegradedStepStillMarksInitComplete`. |
| MD-6 | A local (non-container) `zcp init` writes no env file and leaves no marker. `TestRun_NoMate_OutsideContainer`. |
| MD-7 | A request still carrying the base path past the proxy gets a named `404`, never the SPA shell; client-side helpers preserve a URL's prefix. |
| MD-8 | mate's process environment merges `~/.zcp/mate.env` over the container's live env store, read once at unit start; a changed environment reaches a running Mate at its next start. `TestLoadLiveEnv`, `TestMergeMateEnv_OrderAndPrecedence`, `TestMergeMateEnv_StoreNamesTheSubdomain_ServerGetsItsPublicOrigin`. |
| MD-9 | `{BasePath}/healthz` carries `Access-Control-Allow-Origin: *` on both branches; `/mate/` and `location /` carry none. `TestRunNginx_HealthzHasCORSForCrossOriginProbe`. |
| MD-10 | The release list comes from `stable.json` and nowhere else: a manifest whose `contract` is not `SupportedContract` or whose `version` is below `MinimumMateVersion` is refused before any download; the tarball must match the manifest's `sha256` before npm runs; there is no registry-package fallback. An unreachable manifest starts `current`; a version below the floor is never started. `TestDesiredRelease_*`, `TestInstallRelease_ChecksumMismatch_RefusesInstall`, `TestInstallRelease_DownloadFailure_RefusesInstall`, `TestRunMateStatus_JSON_ReportsTheFloor`. |
| MD-11 | With the flag off, nginx serves the editor and publishes no Mate routes. Init writes no readiness marker and removes the editor drop-in and any unit link to `/dev/null`. |
| MD-12 | Disabling is a real reverse direction, not an absence of the forward one: a leftover unit is stopped and removed and `~/.zcp/mate.env` deleted, while `mate.Prefix()` is left on disk so re-enabling costs no network. `zcp service start mate` refuses under the off flag, so a unit surviving a failed removal cannot resurrect the server — reading the flag from the **live env store**, never from its own environment, because a systemd unit inherits neither (live-verified: a guard reading `os.Environ` crash-looped the unit on an enabled container). An unreadable store fails OPEN, since the unit exists only because an enabling `zcp init` created it. `TestRun_MateDisabled_UnitFilePresent_StopsAndRemoves`, `TestStart_Mate_GuardReadsLiveEnvStore_NotOnlyProcessEnv`, `TestStart_Mate_GuardRefusesWhenStoreSaysDisabled`, `TestStart_Mate_GuardFailsOpenOnUnreadableStore`, `TestStart_OtherServices_UnaffectedByMateGuard`. |
| MD-13 | In a container not crossed yet (in a crossed one the release loader installs and commits, `docs/mate-contract.md`): a version is installed into its own directory, smoke-tested, and only then made `current` by an atomic symlink rename; any failure leaves `current` as it was. The start job is the only installer and the only writer of `current`, `last-good` and the failed version; the start job and the keep job read one version to run (`mate.VersionToRun`), never older than `last-good`; an installed dev build at or above `MinimumMateVersion` is kept under an active dev pin, and without one the newest release replaces it (`update.Due`, §2.1a). |
| MD-15 | Prepare installs nothing and never restarts a running Mate; in a container not crossed yet the start job holds the install lock from its download until its verdict, and a keep run that finds the lock held does nothing (§2.1, §2.1a, §2.1d). `TestLockInstall`. |
| MD-16 | Every flag in `ServeArgv` belongs to contract 2's flag list (C-2), asserted on the zcp side against a literal list and on the fork side by CI against `mate serve --help`; the env contract's key set is exactly `T3CODE_ZEROPS_{PROJECT_ID,API_HOST}`, both always written and nothing else. `TestServeArgv_FlagsAreContract1`, `TestEnvContract_KeysAreTheSpecList`, `TestEnvLines`, `TestRun_Mate_WritesEnvContract`; fork: `serve-contract.test.ts`. |
| MD-17 | `zcp mate status --json` reads `DesiredRelease()` and the versions the container holds and never installs; `zcp mate update` writes an `update` request to the release loader and answers at once (a container not crossed yet answers with the crossing hint); both answer JSON a caller can act on without parsing prose; every status but `--local` reads the release source (§2.1a). `TestMateStatus_*`, `TestMateUpdate_*`. |

### 2.8a Monorepo: dev servers, stage halves and Preview builds (C-8…C-12)

An application is made of **parts**; a part is the `zeropsSetup` its stage/production
service names. This section is the cross-seam shape every monorepo lane builds against. Each fact
has one source; a reader never recomputes it. **A single-part app means exactly what it means
today**: every new key below is additive, and an app with one part shows no part name, no part
count.

Its facts, C-8…C-12, are in `docs/mate-contract.md`.

New envelope keys follow the field order in §2.8a.3.

#### 2.8a.1 The declaration — `.zcp/dev-servers.json`

The file sits beside `zerops.yml` in the repo root (variant A: `/var/www`; variant B: the shared
volume, e.g. `/var/www/ws`). It changes only when the **declared set** or one of its specs changes.
A start or stop of an entry as it is declared never writes it; on a classic dev service a start with
another command, port or folder does. A lease's start writes it in one case, to add its pool's first
Preview server. Any other server a lease starts is a container-local runtime entry, and another
command for a declared one is that copy's own run (*`run`* below), so trying a command dirties no
tracked file (`TestDevServer_DSLeaseRun_ACommandStaysInItsCopy`).

```json
{
  "version": 1,
  "servers": [
    { "name": "web", "port": 3000, "command": "bun --watch index.ts", "cwd": "apps/web" },
    { "name": "api", "port": 8080, "command": "go build -o app . && exec ./app", "cwd": "apps/api",
      "watch": { "paths": ["apps/api"], "ignore": ["apps/api/app*"] } },
    { "name": "worker", "command": "bun --watch src/worker.ts", "cwd": "apps/worker" },
    { "name": "admin", "port": 4200, "command": "npx ng serve --host 0.0.0.0 --port 4200", "cwd": "apps/admin",
      "autostart": false }
  ]
}
```

| Key | Rule |
|---|---|
| `version` | required integer, format version; today `1`. A supervisor that does not know it runs nothing new and reports it (§2.8a.2 *Versions*) |
| `servers[].name` | required, `^[a-z][a-z0-9-]{0,39}$`, unique in the file. It is the key everywhere: state, logs, `ctl`, envelope |
| `servers[].port` | optional integer 1–65535, unique in the file; absent for a server without a listener (a worker) |
| `servers[].command` | required, non-empty; run as `/bin/sh -c <command>` in `cwd`, as the leader of its own process group, with the environment `run.start` gave the supervisor, the service's env vars as the live env store (`/etc/zerops-zembed/env.json`) holds them at that start replacing its values (so a variable set after the lease was taken reaches the next start; LV-LIVE), plus the overlay set with `ctl env` (§2.8a.2), an overlay entry replacing the service's value of the same name |
| `servers[].cwd` | optional, default `"."`; relative to the repo root; after cleaning and resolving symlinks it stays inside the repo root, otherwise the file is invalid |
| `servers[].watch` | optional; the supervisor restarts the server's group on a change under `paths` (relative to the repo root), never for paths under `.git`, `node_modules` or matching `ignore`. An `ignore` entry is matched against a repo-relative path one segment at a time with `path.Match`, a `**` segment matching any number of directories, and ignores the path it names and everything under it; a build output in a watched directory needs its glob — `go build -o app` also writes `app-go-tmp-umask` beside it, hence `apps/api/app*`, and `uv run` rewrites `src/<pkg>.egg-info` at any depth, hence `**/*.egg-info` (`TestWatch_AnIgnoreGlobMatchesAtAnyDepthWithDoubleStar`). Absent: the command's own watcher (`--watch`, vite) does it — so zcp never names a declared server as keeping the old code after a sync's fast-forward (docs/spec-workflows.md §8 DP-24) |
| `servers[].healthPath` | optional, default `/`; must start with `/`. The HTTP path a health probe of the server's `port` reads — an API part that answers 404 on `/` names the path it answers on (`TestParseDeclaration_Shapes`). The supervisor counts the server `running` only once a `GET` of it first answered (§2.8a.2 `status`) |
| `servers[].service` | optional; the hostname of the dev service whose supervisor runs it — in variant B every entry carries it; in a repository whose parts are each a Swarm dev pool it is the part's pool, whose containers' `hostname` is the pool's, and a lease's first declared server names its pool (`TestDevServer_LeaseDeclaresItsPoolAsService`); moving a dev service serving several parts onto one pool per part requires every part's declared servers to name its pool (docs/spec-workflows.md §13 PM-11, PM-12) — from then on the dev service's own supervisor runs none of them. Absent: run by every supervisor reading the file (variant A: the one). Once a pool has a declared Preview server, another undeclared server a lease starts is a runtime entry scoped to that container, not an entry in this file (`TestDevServer_LeaseReadsItsPoolsEntries`) |
| `previewPortBase` | optional integer, top level; read in a Swarm pool container only (docs/spec-workflows.md §8 DP). The supervisor forwards `previewPortBase + ZEROPS_StableNumber` to the preview server's port, so each lease answers on its own per-port subdomain; while the server is not `running` the port answers the holding page instead (§2.8a.2 *Preview port*). `ZEROPS_StableNumber` starts at 1, so the pool's `run.ports` declares `previewPortBase + 1` through `previewPortBase + maxContainers` with `httpSupport: true`. The seed writes it (§2.8b B-10); otherwise zcp reads it. To a running server the forward passes an HTTP client one request at a time — the client's `Host` and `X-Forwarded-*` headers kept, a reply passed on as the server writes it, a websocket upgraded and then copied as bytes — and is a byte copy for any other protocol, which passes a half-close on: a client that shuts its write side after its request still reads the whole reply, and a connection ends once both directions have, 30 s after the first did, or with the forward. A forward that ends stops listening and cuts its connections — and a dial to the server still under way — at once, and the next forward never waits for it |
| `prepare` | optional string, top level; read in a Swarm pool container only (docs/spec-workflows.md §8 DP-14). After a lease's checkout zcp runs it with `/bin/sh -c` in the repo root, before it starts or reloads the supervisor: what a branch needs on top of the dependencies the pool's image baked into `/var/www`, where the install zcp makes from the lock file by itself is not enough, e.g. `uv sync --frozen`; a declared one runs alone. Its failure leaves the lease held and is reported in the acquire result. The supervisor never runs it; zcp keeps it when it rewrites the file and never writes one (`TestDeclaration_Prepare_ParsesAndRoundTrips`, `TestDeclareDevServer_KeepsTheRepositorysPrepare`) |
| `servers[].preview` | optional bool; the server the preview forward reaches when more than one server listens (with one listening server, that one) — of the entries a supervisor runs (`service`, above). At most one per supervisor: two entries marked preview make the file invalid when one supervisor would run both — the same `service`, or either naming none — so in a repository whose parts are each a pool, each pool marks its own. The seed marks static parts (§2.8b B-10); otherwise zcp reads it |
| `servers[].autostart` | optional bool, default `true`; the server's **first** desired state: `autostart ? running : stopped` (§2.8a.2 *Events*). `false` keeps a declared server down until `ctl start` — a repo with many heavy dev servers (five Angular apps) starts only the ones it marks |

**Unknown keys.** The supervisor ignores a key it does not know, at the top level and in an entry, so
an optional key never needs a new `version`. zcp writes only the keys above.

HTTP support is **not** declared here: it is the dev setup's `run.ports[].httpSupport` in
`zerops.yml`, read by zcp (verify, URL). A port not in `run.ports` is internal only.

**A missing file** is an empty declaration: the supervisor starts nothing and stays up.
In a pool, `previewPortBase + 1` through `previewPortBase + 10` belong to the forwards for copy addresses.
The supervisor skips each server declared on a reserved listener port, logs its name and port,
and selects the preview server from the remaining entries. Every reader of a pool copy, including
the Mate's Draft opening and state report, makes the same selection. The same reservation applies
to runtime entries.
On a classic dev service, `zerops_dev_server action=start` without `name` behaves as today (one
server per dev service) and writes the file once with one entry named after the **dev service
hostname**, so a single-part app reports one dev server under its hostname. On a lease whose pool
already declares a Preview server, an undeclared start writes no file: it creates a runtime entry
in that container's supervisor. Without one, the start declares the server under the pool so the
Preview forward and later leases can find it. **An invalid file** (parse error or a broken rule) is
never overwritten by zcp; the supervisor keeps what it runs, starts nothing new and records the
error in its state.

#### 2.8a.2 The supervisor — `zcp-devsup`

A `zerops_dev_server` start that moved the host onto the supervisor and redeployed it carries `migratedToSupervisor: true` in its result (omitted otherwise); the Mate acts on that field, never on the message sentence.

**Binary and delivery.** `zcp-devsup` is built from the zcp repository (`cmd/zcp-devsup`) and
published on every zcp release as the asset `zcp-devsup-linux-amd64`, same version as zcp. Zerops
puts the newest release's file on its hosts and mounts it read-only into every container it creates,
as `/opt/zerops/bin/zcp-devsup`, on every base; that directory comes after `/usr/local/bin` on the
container's `PATH`. So `zcp-devsup` names Zerops' file wherever the image carries none of its own, a dev setup
installs nothing, and a container starts its supervisor without a request outside. zcp downloads no
supervisor.

**What vouches for the file.** The container checks no signature or checksum of it: it trusts the
Zerops host, as it does for the platform's own agent beside it. A download line in a dev setup
checks none either; it trusts the TLS of the address it names.

**The file moves under a running container.** Zerops replaces the file on a release by a rename. A
supervisor already running keeps the build it started from until its container restarts, while the
same path starts the newer one. So `zcp-devsup ctl version` describes the file and, under `running`, the supervisor that
answers; zcp decides by the running one.

**Supervisor currency.** Every container that runs work runs the newest zcp-devsup it has, or zcp's
answer about that container names the version it runs. The rule binds every place one runs:
- A fresh acquire, an unpark and a warm container's creation renew an idle supervisor: an older
  download in the image (`/usr/local/bin/zcp-devsup`) is removed, so `PATH` answers Zerops' file,
  and the older supervisor is ended (LP-SUP-ACQUIRE, LP-SUP-UNPARK, LP-SUP-WARM). An unpark or a
  pool's wake that started the container renews it even when servers run: the supervisor that
  answers then was booted by the container's `run.start` and started the declared servers before zcp
  could read it, so zcp ends it, its servers with it (each within its grace, up to 60 s), and the
  one that follows starts them again (LP-SUP-WOKEN). A build that is no release is a developer's own
  and stays, and a development build of zcp renews nothing (LP-SUP-SAME, LP-SUP-DEV).
- A failed renewal, or one refused because servers run, leaves the older supervisor serving, and
  the answer names its version (LP-SUP-FALLBACK, LP-SUP-ACTIVE, LP-SUP-CURRENT). For a warm
  container that answer is the pool's warm status, kept until the next renewal
  (LP-SUP-WARM-RECORD).
- A held lease keeps its supervisor, because a swap would stop the person's running servers: its
  acquire, and an unpark that finds its container running, reads the version and says so when it
  is older (LP-SUP-HELD).

**A download line already in a dev setup stays.** Its release address stays served, and it is no
reason to change a person's file in the middle of their change
(`TestDeploy_ADevSetupThatAlreadyRunsTheSupervisor_KeepsTheReleaseItPins`). Only a supervisor that
cannot run the declaration format zcp writes, or the one the repository's declaration carries
(missing from its `ctl version` formats), moves it: before a self-deploy of a dev service deployed
before, zcp takes the download line out, changing nothing else, and the deploy reply says so and
why. That deploy then runs Zerops' file. A deploy that fails after the edit names it too and says
that the next successful deploy applies it.

**zcp's own edit lands as a commit of its own.** What zcp edits in the repository unasked — the dev
setup's `run.start` on a first deploy, a download line it takes out, and with a first start's move onto the supervisor
also `.zcp/dev-servers.json` — the reply names once, file by file, with why,
and zcp commits it before the push or redeploy, so that deploy ships it from git: a commit of its
own on the checked-out branch holding only those files, whatever else is staged, signed `Zerops
Agent <agent@zerops.io>`. The repository's commit checks run: a person's hooks are their policy, and
zcp never bypasses one (no `--no-verify`); the commit is
rare — a first deploy, a supervisor that cannot run what zcp writes — so their cost is acceptable.
The container bounds the commit at the build-poll horizon (`ops.OwnEditCommitBudget`, 15 minutes),
and a client that asked for progress hears that zcp is committing and that the checks run, then
every 30 seconds that they still run. A check that refuses, or runs past the bound, commits nothing:
the files stay staged, and the reply gives the check's reason (the tail of its output) beside the
exact command to commit them once it is fixed. Where each branch is one change the person merges
(HQ, §10.10), the commit rides with the branch's change apart from the person's own commits, and
once merged `main` carries it, so no branch cut from `main` needs the edit again. zcp commits
nothing, and says what to commit with the command, when the checkout is on `main` or `master` —
only a merged change moves it, and a commit there could not be pushed — when one of the files held
uncommitted lines before zcp's edit, on a detached HEAD, or when git or a commit check refuses
(`TestDeploy_ZcpsOwnEditToADevSetup_LandsAsACommitOfItsOwn`,
`TestDevServer_TheMoveOntoTheSupervisor_CommitsBothFilesOnTheWorkBranch`,
`TestCommitOwnEdit_CommitsOnlyZcpsFilesOnTheWorkBranchAsZcp`,
`TestCommitOwnEdit_CommitChecksPastTheBudgetCommitNothing`). Left uncommitted, such a file blocks a
checkout of every branch that changes it and ships with every deploy from outside git.

**Crew save.** Before every push from a service, zcp runs `<git-common-dir>/t3-crew-save` when it is executable; absent → the push runs as before; non-zero → the deploy is refused with the save's error.

```yaml
run:
  start: zcp-devsup run
```

`run --root <dir>` overrides the repo root (variant B); in variant B the supervisor runs only the
entries whose `service` is its own `hostname` (`--service` overrides it). For a variant-B dev
service zcp writes `start: zcp-devsup run --root <mountPath>` — the code volume's mount
(`ServiceMeta.WorkingDirFor`), where the shared declaration lives — and edits that dev setup in the
folder its deploy runs from; variant A keeps `zcp-devsup run`
(`TestDevServer_FirstStartOnAVariantBDevService_RunsTheSupervisorOnTheCodeVolume`,
`TestDeploy_NewVariantBDevSetup_RunsTheSupervisorOnTheCodeVolume`).

**Dev override.** With `ZCP_DEVSUP_URL`, an env var on the zcp service, zcp also writes a
`run.prepareCommands` line that downloads that address to `/usr/local/bin/zcp-devsup`, which `PATH`
finds before Zerops' file, so a dev build of the supervisor can be tried before any release. Dev
loop only; production never sets it.

**Variant B stand-up.** zcp sets up no new code volume; a stand-up called again on a recorded
variant-B pair (§2.8a.4a) still fills the volume when it is empty. The dev services start before
the repo is cloned onto the shared volume, so each supervisor first reads a missing file (an empty
declaration). After the clone, stand-up runs `zcp-devsup ctl reload` on every dev service's
supervisor; each starts only the entries of its own service
(`TestSupervisor_EachDevServicesSupervisorStartsOnlyTheServersAssignedToIt`).

**Runtime state.** `$HOME/.zcp/devsup/state.json`, written only by the supervisor (atomic rename),
beside `logs/<name>.log` and the control socket `sock`. `$HOME` survives a container restart and is
lost on a redeploy — which is exactly the start-up rule below.

```json
{
  "format": 1,
  "supervisor": { "version": "vX.Y.Z", "pid": 412, "startedAt": "2026-10-14T21:00:00Z" },
  "declaration": { "version": 1, "error": "" },
  "env": { "HQ_HOST": "node-id-7.runtime.hqpool.zerops" },
  "servers": {
    "web":    { "source": "declared", "desired": "running", "status": "running", "pid": 731, "pgid": 731, "leaderStart": 88213,
                "startedAt": "2026-10-14T21:00:01Z", "restarts": 0, "exit": null, "logPath": "/home/zerops/.zcp/devsup/logs/web.log" },
    "worker": { "source": "declared", "desired": "running", "status": "crashed", "pid": 0, "pgid": 0, "leaderStart": 0,
                "startedAt": "2026-10-14T21:00:01Z", "restarts": 0, "exit": { "code": 1, "signal": "", "at": "2026-10-14T21:03:10Z" },
                "logPath": "/home/zerops/.zcp/devsup/logs/worker.log" },
    "crew-ada": { "source": "runtime", "desired": "running", "status": "running", "command": "bun run dev", "cwd": ".crew/ada", "port": 4100,
                "pid": 902, "pgid": 902, "leaderStart": 90544, "startedAt": "2026-10-14T21:05:00Z", "restarts": 0, "exit": null,
                "logPath": "/home/zerops/.zcp/devsup/logs/crew-ada.log" }
  }
}
```

- `replaces`, on a declared server, is the entry this copy runs its own `command`, `cwd` and
  `healthPath` instead of (`run` below). It is gone once the copy runs the declaration again.
- `desired` (`running|stopped`) is the agent's last word; `restarts` counts starts after the first
  in this state file's life; `exit` is the last end the agent did not ask for `{code, signal, at}`
  or `null`: the server ending on its own (`code` -1 and `signal` such as `SIGKILL` when a signal
  ended it) or a failed start (`port_busy`; `start_failed` with the reason in the server's log). A
  stop or restart never overwrites it, so a crash stays visible after the server runs again;
  `leaderStart` is the leader's start time from `/proc/<pid>/stat`, the identity check below;
  `rssKb` is the resident memory of the server's whole process group in KiB at read time
  (omitted when there is no live group). zcp's `start` of a server that is not running reads it
  with the container's cgroup memory (used = `memory.current` less the page cache, `active_file` and
  `inactive_file`; ceiling = the `maxRam` the service's autoscaling can grow to, from the service's own
  `currentAutoscaling`, else `customAutoscaling`, else `memory.max`) and refuses the start only when
  a server runs and the headroom is below the largest running server's `rssKb` (floor 1 GiB, at most
  a quarter of the ceiling), naming the numbers (`TestDevServer_StartThatWouldLeaveLessHeadroom…`).
  With no server running nothing is refused, the migration's final start included
  (`TestDevServer_AFirstDevServerStartWithNoServerRunning…`, `TestDevServer_ADefaultAutoscaledService…`,
  `TestDevServer_PageCache…`).
- `status` is derived **once, by the supervisor**: `stopped` = desired stopped; `crashed` = desired
  running, no live group, `exit` set; `starting` = live group with a `port` whose `healthPath` has
  not yet answered, or whose port does not accept TCP now, or no live group and no `exit` (a start
  about to begin, a stop under way); `running` = everything else, so only a live group runs; a start
  still waiting for its port is `starting`. The `healthPath` answered when the server replied to a
  `GET` of it on its port within 30 s of the request with any reply, its own `503` included
  (`TestPreview_PVReply_OnlyARealReplyAnswersTheHealthPath`); a connection it ends without a byte,
  as a dev server that drops its first requests while it compiles does, is no answer, nor is a
  framework's own `200` page that says it is still bundling, which nothing generic tells from the
  app's; a dev server that accepts at once and holds its first page while it compiles (Vite
  for over a minute) has not, and is asked again. Every server with a `port` is asked so: one that
  reads a `GET` and neither answers nor closes the connection stays `starting` — and holds back its
  siblings' one more starts — until, past the listen wait (10 min after the start) without an
  answer, the status follows the port alone (`TestPreview_PVAnswered_AcceptingIsNotRunningUntilTheHealthPathAnswered`).
  zcp and Mate read it, never recompute it.
  Beside `starting` only, `startPhase` (capability `start-phase`) says where the server is, from the
  supervisor's own start and clock: `launching` (a start under way — a restart's stop grace, the
  port wait, a boot's stagger — or no live group and no `exit`, even while the previous run had
  answered), `awaiting_port` (its process lives and its `healthPath` has not answered since this
  start — its port accepts nothing, or holds the `GET` — within the listen wait), `stalled` (that
  wait ran out without an answer and its port does not accept now), `listened` (its `healthPath`
  answered since this start and its port refuses now) (`TestStartPhase_STPhase_TheSupervisorsAlone`).
- `retryPending: true` (omitted otherwise) marks a `crashed` server whose one more start after a
  start crash, or after the preview server's exit (*Events* below), is still to come. A deploy or `zerops_dev_server` reply names such a
  server as coming back, and one still `starting` when its wait ends as still starting, each with
  when to read its status again — never as one to fix
  (`TestSupervisor_AServerThatCrashedWhileStartingSaysItsOneMoreStartIsPendingUntilItStarts`,
  `TestDeployNextActions_AServerThatCrashedWhileStartingWithItsOneMoreStartPendingIsNamedAsComingBack`,
  `TestDeployNextActions_AServerStillStartingWhenTheWaitEndsIsNamedWithWhenToCheckItAgain`).
- `taskLimit: {max, current}` (omitted otherwise) marks a `crashed` server whose start was refused
  with `EAGAIN` or during whose run the kernel refused a fork (the `max` count of the supervisor's
  cgroup `pids.events` grew): `max` is `pids.max`, `current` the `pids.current` when the state is
  read. A deploy or `zerops_dev_server` reply names the limit and the tasks running now — as coming
  back while `retryPending`, else with what frees tasks
  (`TestSupervisor_AServerThatCrashedWhenTheServicesTaskLimitWasReachedIsStartedAgainWithBackoffWithoutSpendingItsOneMoreStart`,
  `TestDevServer_AServerThatCrashedOnTheServicesTaskLimitNamesTheLimitAndTheTasksRunningNow`,
  `TestDeployNextActions_AServerThatCrashedOnTheServicesTaskLimitIsNamedWithTheLimit`).
- `outOfMemory: true` (omitted otherwise) marks a server whose last start is the boot start after
  systemd restarted the service because it ran out of memory (*Events* below); its
  `lastRestartReason` says so. A `zerops_dev_server` status names that reason and points to the
  service's max RAM (`zerops_scale`) or stopping a server; a deploy reply says it once for all
  servers (`TestDevServer_StatusOfAServerSystemdRestartedWhenTheServiceRanOutOfMemoryPointsToItsRAM`,
  `TestDeployNextActions_DevServersSystemdRestartedWhenTheServiceRanOutOfMemorySayWhyOnce`).
- `env` is the overlay `ctl env` last set, `{}` when none is: container hostnames, preview URLs and
  the variables a lease's branch sets (`docs/spec-workflows.md` §8 DP-46), which may hold a credential,
  so `ctl status`'s text and the log print names only. It lives in `$HOME` with the rest of the state, so a container restart starts every server under it
  again, while a redeploy or a pool container's reset (a fresh `$HOME`) starts without it until it is
  set again (`TestSupervisor_EnvOverlay_SurvivesRestart`).
- `source: runtime` entries are not in the declaration: crew apps. They carry their
  own `command`, `cwd`, `port`, are added and removed only through `ctl`, and are not restored after
  a redeploy — their owner, Mate's engine, adds them again.
- `previewLastConnAt` and `previewOpenConns` ride on the preview server only, beside its
  `previewPort` (§2.8a.1), and only in `ctl status`: when its preview forward last forwarded a
  request or relayed a connection to the server in this supervisor's life (absent until one did) and how many
  it forwards now (`0` included) — an HTTP request while it is forwarded, an upgraded websocket while it is open, a
  byte copy while its connection is; a connection a balancer keeps between requests does not count. They are counted at the forward without delaying or
  changing a byte: the clients, never the forward's own dial to the server, nor the holding page and
  its held request (*Preview port* below), which no one's work is behind — an abandoned tab on it
  would keep the lease watched. A stop or restart of the server cuts the connections relayed to it; the forward stays, and
  so does the time. Only its shut ends a forward: an `Accept` that fails
  while it is open (every file descriptor in use, a connection aborted before it was taken) waits
  5 ms, doubling up to 1 s, and takes the next — a forward that ended there held its port bound,
  serving nothing, while the count read as observed (`TestForward_AnAcceptErrorNeverEndsTheForward`).
  The two fields live in the supervisor's memory: `state.json`
  never holds them, and a new supervisor starts without them. `ctl version` lists `activity` for
  them (`TestForward_RecordsLastConnectionAndOpenCount`,
  `TestSupervisor_PreviewActivity_KeptAcrossServerRestartsNeverInStateFile`,
  `TestCtlStatus_PreviewActivity`).

**Preview port.** The preview forward lives with the supervisor: it listens from boot and from each
`reload` whenever the declaration names a preview server with a port and the container has a
`ZEROPS_StableNumber`, whatever that server's status, and only the supervisor's shutdown or a
declaration without it ends it — a dev server that has not started, starts, crashed or is stopped
never leaves the port to the platform's error page (`TestPreview_PVForward_EveryStatusOfThePreviewServerIsForwarded`).
Each request is decided when it comes, without a probe: to a `running` server it is
forwarded as §2.8a.1 says, except the page's held request below, which the port always answers itself;
otherwise, when the dial to a running server fails, and when a running server
ends its connection before the first byte of the reply to any request of the client's connection,
the first or a later one a balancer sent on the connection it kept (the server died, drops
requests while it compiles, or a stop or restart ended the server's end — a stop ends
only that end), the port answers, with what holds once the request came, `503` and the holding page — a running server's
page says it is starting — and `Cache-Control:
no-store`; no request ever gets an empty end the
balancer shows as its `502`, and a client of another protocol gets the bare end
(`TestPreview_PVDropped_AnHTTPRequestTheServerDroppedGetsTheHoldingPage`,
`TestPreview_PVDropped_ALaterRequestOnAKeptConnectionGetsTheHoldingPage`,
`TestForward_HTTPKeepsTheRequestStreamsAndUpgrades`). The page names the
server and says why: starting; starting again, with `lastRestartReason`; stopped with its `exit`
and one more start to come; or, with nothing to start it, stopped with its `exit`, stopped by a
`stop`, or started without an answer when its listen wait ran out (`stalled`), until it answers
(`TestPreview_PVPage_SaysWhetherSomethingWillStartTheServer`,
`TestPreview_PVStalled_AServerPastItsListenWaitIsNotSaidToBeStarting`). A page that says the server is starting — a start under way, or a running server that does not reply yet — also says how long its current start has taken, `40 s so far`, and counts on in the page; it gives no estimate, and the time is no part of the page's id (`TestPreview_PVElapsed_AStartingPageSaysHowLongTheStartHasTaken`). A `meta` named `zcp-devsup`
carries `hold` when the server is coming and `final` when nothing starts it
(`TestPreview_PVMark_SaysWhetherTheServerIsComing`). It renders in Mate's
sandboxed frame, which allows scripts and, for a page on another origin, its own origin: inline
style and script only, nothing fetched but its one held request, a `GET` of the reserved path
`/.zcp-devsup/hold?page=<id>`, the id naming the page. The port answers that path itself while
the server is not `running`, with `Access-Control-Allow-Origin: *` so the page's opaque origin
reads it: `204` as soon as it would answer anything but that page — the server runs and its port
takes the dial, or the page now says something else, a page that says the server stopped
included, so it opens the server once someone starts it — and it holds while the page would be the
same, so no page reloads into itself (`TestPreview_PVHold_TheHeldRequestReturnsOnceThePortWouldAnswerAnotherPage`).
After 25 s with nothing changed it answers `204` with `X-Zcp-Devsup: again`, on which the page asks
again; it reloads on every other answer, and 2 s after the request failed. The held request also
names the page's own address (`&path=`, its path and query). Under a running server the port
probes that address — the `healthPath` when it names none — and holds the request while the probe
is refused, dropped or unanswered, probing again each second, and answers `204` once the server
replies, a `503` of its own included: a page never reloads into a dropped connection, a page one
route of which fails waits rather than reloading in a loop on another address's reply, and an app
that answers `503` is shown (`TestPreview_PVProbed_AHeldPageOpensAServerOnceItReplies`,
`TestPreview_PVPath_AHeldRequestWaitsForItsOwnPageNotAnother`). The held request is the page's
only channel to the supervisor: it starts when the page is served and ends when what the port
would answer changes, the bound passes or the tab closes. A `stop` and an exit reach it at once,
before the group's grace; a shutdown lets the port go before it stops the servers. `ctl version` lists `hold` for the port, the page, the reserved
path and the `healthPath` rule of `status`: a client that reads `hold` shows the frame and leaves
starting, stopped and restarting to the page.

**Control.** zcp (and Mate's engine) run `zcp-devsup ctl <verb> --json` over SSH; `ctl` talks to the
supervisor over the unix socket and prints one JSON answer. Every process is a child of the
supervisor, never of the SSH session, so an SSH session killed by OOM loses only the answer; every
verb is idempotent, so the caller asks `status` again.

| Verb | Effect |
|---|---|
| `status [name]` | the `servers` map above (all or one) plus `supervisor` and `declaration` |
| `copy-state [--after <state> [--after-servers <json>]]` | read the copy's transition state (the declared preview server's, or for a copy whose declared servers have no port its declared processes' together, `copy-processes`), or wait without a deadline until it differs from `--after`; a snapshot and its change receipt are compared without a gap. With `--after-servers`, a JSON object mapping server names to their last read statuses, a change to any server status or to the set of names also answers the wait. The answer is read-only. Send the verb with capability `copy-state` and the additional flag only with `copy-servers`. An ended link is not retried by the observer (§1.0a) |
| `wait <name> --timeout <seconds>` | the same answer as `status <name>`, when the supervisor is no longer bringing the server up or the required timeout (1–600 s) passes, whichever comes first. A start in progress, an awaited port or a crashed server with a retry pending is awaited; a running, stopped, stalled, listened or finally crashed server answers at once. It changes nothing (capability `wait`; `TestStartPhase_STAwaited_OnlyWhileTheSupervisorBringsItUp`) |
| `start <name>` / `stop <name>` / `restart <name>` | sets `desired` and acts; never writes the declaration. `start` and `restart` first re-read it as `reload` does, so an edited entry runs as edited; a server that re-read already restarted is not restarted again (`TestSupervisor_StartAndRestartRunTheDeclarationAsEditedWithoutAReload`) |
| `reload` | same as `SIGHUP` |
| `logs <name> [--lines N] [--since <cursor>]` | the tail of `logs/<name>.log`. With `--since` (capability `logs-since`): `{name, lines, cursor, dropped}`, the complete lines the log gained after an earlier `--since` answer's `cursor`, the newest `N` of them, `dropped` counting the others among its last 256 KiB; the next read starts at `cursor`, past the last complete line, so a line still being written comes whole later. A cursor of another file — empty, a log rotated away, a new `$HOME` behind the same alias — reads the log from its start (`TestLogSince_LGSince_OnlyCompleteLinesAfterTheCursor`, `TestLogSince_LGOtherFile_ReadFromItsStart`) |
| `run --name <n> --cwd <d> [--port <p>] [--health-path <path>] -- <command>` / `rm <name>` | add / remove a `runtime` entry. Its command, cwd, port and health path live in `$HOME/.zcp/devsup/state.json`, survive a container restart and disappear with that container. A caller sends `run` or `--health-path` only when capability `run` is listed. With capability `run-declared`, `run` of a declared name keeps the entry and gives this copy its own command, cwd and health path for it (`replaces`), on the entry's port alone; an edit of the entry, or a `run` equal to it, ends that (`TestOwnRun_ORCopy_ADeclaredServersRunStaysInTheCopy`, `TestOwnRun_ORNewer_TheDeclarationComesBack`, `TestOwnRun_ORPort_AnotherPortIsRefused`) |
| `env (--set NAME=VALUE)…` / `env --clear` | replaces the env overlay with exactly the `--set` pairs (`--clear` alone: none) — it never merges, so a full set also drops whatever a previous holder left; neither flag is refused (`status` shows the overlay). A name that does not match `^[A-Za-z_][A-Za-z0-9_]*$`, or is `ZEROPS_*`, `hostname`, `serviceId`, `projectId`, `PATH` or `HOME`, is refused and changes nothing. The answer — the state, `env` included — comes as soon as the overlay is stored in `state.json`; every server started from then on (boot, `start`, `restart`, `reload`, `run`, a watched change, a retry) gets the service's environment plus the overlay. The live servers whose group started under another overlay are then restarted by the supervisor itself, one at a time a stagger apart, each with `lastRestartReason: "env changed"` — a stop's grace of up to 10 s per server could outlast `ctl`'s 60 s wait. A server that crashed under another overlay and waits for its one more start takes that start at once (`TestSupervisorEnvOverlay_EORetry_ACrashedServersOneMoreStartIsNow`). A stopped server, or one that crashed for good, is not started by it, and an identical overlay restarts nothing (`TestCtl_Env_AnswersBeforeTheRestarts`, `TestCtl_Env_ReplacesTheOverlay`, `TestCtl_Env_RejectsReservedAndMalformedKeys`, `TestSupervisor_EnvOverlay_AppliedAtEveryStart`, `TestSupervisor_EnvOverlay_ChangeRestartsRunningServersOnce`, `TestSupervisor_EnvOverlay_SameOverlay_NoRestart`) |
| `version` | `{"version":"vX.Y.Z","formats":[1],"capabilities":["env","activity","hold","logs-since","start-phase","wait","copy-state","copy-servers","run","copy-processes","run-declared"],"running":{…}}`; `running` holds the same three of the supervisor that answers, absent when none does or it is too old to say; `capabilities` names the verbs, flags and answer fields an older supervisor lacks, and the behaviours a client reads off it: `env` the verb, `activity` the preview server's `previewLastConnAt`/`previewOpenConns` in `status`, `hold` the preview port of *Preview port* above, `logs-since` the `logs --since` flag, `start-phase` a starting server's `startPhase` in `status`, `wait` the bounded start wait, `copy-state` the copy state snapshot and transition wait, `copy-servers` the `copy-state --after-servers` flag, `run` the runtime entry plus its health-path flag, `copy-processes` the copy state of a copy whose declared servers have no port read from its declared processes, and `run-declared` a `run` of a declared name. An older `ctl` fails on a verb or flag it does not know, so a caller sends one only when `version` lists it, and reads such a field only then (`TestCtl_VersionNamesCapabilities`, `TestCapabilities_IncludeActivity`) |

Exit codes: `0` done, `2` no supervisor (socket absent or refused), `3` unknown name, `4` invalid
declaration, `5` supervisor not answering (the dial timed out or found the backlog full, or no answer
came in time). On `5` every `zerops_dev_server` action changes nothing and answers reason
`supervisor_unresponsive` — the container may be out of memory or CPU, check its load and memory and
retry — and a start never takes the move onto the supervisor below; a deploy's reply says the same
(`TestDevServer_ASupervisorThatDoesNotAnswerInTimeIsReportedUnresponsiveNotMissing`). A container
that does not answer the SSH call itself in time answers the same reason, naming the host, ssh's own
error and its class, with the container's load (`zerops_logs`, `zerops_scale`) as what to check and
never a restart: for a lease that would restart its pool
(`TestDevServer_AContainerThatDoesNotAnswerSSHInTimeIsReportedNotAnsweringWithItsRecovery`).
A start that fails still answers `0`; the failure is the server's `exit` in the answer.
When the supervisor still runs a declared server whose entry the file no longer holds (removed by
hand), every `zerops_dev_server` action first sends `reload`, which stops and drops it, and its reply
says that server was stopped (`TestDevServer_AServerRemovedFromTheDeclarationIsStoppedAndTheReplySaysSo`).
A file missing from the checkout removed nothing by hand: no `reload` is sent and status and logs leave
every server running (`TestDevServer_StatusAndLogsWithoutADeclarationFileLeaveTheRunningServersAlone`).
On a lease whose pool already declares a Preview server, `zerops_dev_server` starts another
undeclared server with `ctl run`, leaving the repository unchanged; later calls reuse its runtime
command, cwd, port and health path. A declared server started there with another command, cwd or
health path runs so in that copy alone, through the same `ctl run`, and the reply names what the file
declares; another port is refused, because the branch's other copies and its Preview call the declared
one. A supervisor that does not list capability `run`, or `run-declared` for a declared server, is
refused before anything changes (`TestDevServer_DSLeaseRunRefused_NothingChanges`), with
the release and reacquire that renews it. Without a declared Preview server, the first start
adds the server to the file under its pool (then `reload`, then `start`), as an undeclared start on a
classic dev service does. On a
dev service where `zcp-devsup` is absent (a container created before Zerops provided the file) or exits `2`, stop/status/logs change nothing and say so,
and the first `start` moves the dev setup onto the supervisor without asking: it writes the
`run.start` above into the dev setup (the meta's setup, else the only one, else the one named after the
hostname, else `dev`), declares the server being started, redeploys the dev service once from
inside (uncommitted work stays), starts the server under the supervisor and prefixes its answer
with one sentence saying what changed. A failed redeploy answers `supervisor_redeploy_failed`; the
files stay written, so the next deploy finishes the move. Nothing stays on the old SSH start.
The edit is spliced into the bytes the user wrote — blank lines, comments, list indentation
and flow maps stay as written, and a file zcp cannot splice without changing anything else is
refused with the lines to add by hand. While that redeploy would lose files, the move changes nothing: it answers
`redeploy_would_lose_files` with their names and how to keep each. A self-deploy carries the new and
edited files of `/var/www`, its commits and stashes; it leaves behind what git ignores there, what
`.deployignore` names or `.gitattributes` marks `export-ignore`, a folder that is another repository, and
every other checkout's files, a crew copy's (`.crew/<name>`) among them; a repository on a code volume
stays, its checkouts outside the volume do not, nor does the repository in `/var/www` itself, its commits and stashes included. Of those, what nothing makes again (DP-35's `lease holds` read)
holds the move, and a checkout zcp cannot read, or a service with no repository, stops it with the error, which for the latter says what stands there and the one `git init` to go on with; the `.crew/<crew>-<handle>.run.log` and `.run.pid` files the Mate writes hold nothing (`ops.RedeployLoses`,
`TestRedeployLoses_LPRedeploy_NamesWhatNoDeployCarries`). A call with `workDir` never rewrites a declared server's `cwd`: a copy of the repo
runs as a `runtime` entry beside it (decision D).
`TestDevServer_FirstStartWithoutSupervisor_MigratesIt`, `TestAdoptSupervisorYAML`,
`TestAdoptSupervisorYAML_ChangesNothingButTheSupervisorLines`,
`TestDevServer_DSMoveWaits_WhatOnlyTheContainerHoldsKeepsIt`,
`TestDevServer_WorkDirOfACrewCopy_NeverRewritesTheDeclaredCwd`.

**A new dev setup** gets the `run.start` before it ever runs: the first deploy of a dev-mode
dynamic dev service (a self-deploy when the direct service list shows no code on that target) — through `zerops_deploy`,
`zerops_deploy_batch` or `zerops_standup`'s dev-half deploy, one path for all three — writes it
into the dev setup it deploys, and the deploy's `message` says so and asks for the edit to be committed (the stand-up report
carries each deploy's `message` and `warnings`); an edit that fails is one of its `warnings`. The
first `start` then finds the supervisor and redeploys nothing.
`TestDeploy_DSHostDeploy_ANewDevSetupRunsUnderTheSupervisor`, `TestStandup_FirstDeployPutsTheDevSetupUnderTheSupervisor`,
`TestStandup_ReportSaysWhatTheSupervisorStepDid`.

**A move's waits** are never silent: a client that asked for progress hears from zcp at least
every 15 s of every `zerops_dev_server` call (the server's keep-alive), and a move onto the
supervisor says when its redeploy begins and when the dev server's start begins after the build.
The keep-alive owns each call's progress stream: it numbers every notification on the call's token
(its own, a build poll's, a tool's) so the values rise, and the answer trails the last one by at
least 1 s, so a step that fails at once never shares a stdin chunk with a notification.
Its answer carries `migrationTimes` — the push, the build's wait with the checks after it
(`buildDuration` is the platform's own), and the dev server's start — in milliseconds.
`TestDevServer_MigrationSaysEachPhaseAndItsTime`,
`TestKeepAlive_DevServerStartAfterTheBuild_SendsProgressEachInterval`,
`TestKeepAlive_DevServerMoveFailingAtOnce_AnswersAfterTheGap`, `TestKeepAlive_ProgressRisesAcrossEverySource`.

**Stop** signals the **group**: `SIGTERM` to `-pgid`, up to 10 s, then `SIGKILL` to `-pgid` — only
after confirming the group is still the one it started (the leader's `/proc` start time equals
`leaderStart`; a reused pid is left alone, and so is a group whose leader is gone, since nothing
identifies it). A leader that ends on its own takes its group with it: the supervisor kills what is
left of the group at once, while the pgid still cannot be reused. **Start** waits up to 10 s for its `port` to be free;
still busy → the start fails with `exit: {code: -1, signal: "port_busy"}`; a deploy or `zerops_dev_server` reply names it as a server whose port stayed busy (`TestDeployNextActions_AServerWhosePortStayedBusyIsNamedAsZeropsDevServerNamesIt`). No `pkill`, `pgrep` or
command-pattern match anywhere.

**First desired state.** A declared name the state file does not hold yet — every name on an empty
`$HOME`, a name `reload` adds — gets `desired: running` when its `autostart` is `true` (the
default), else `desired: stopped`. From then on only `ctl start`/`stop`/`restart` change `desired`.

| Event | Behaviour |
|---|---|
| A server exits on its own | left down and visible: `status: crashed`, `exit` recorded, **no restart** in this container life except by a watched change (below), seen at the agent's next call. Two exceptions, one more start each: a server that exits within its **start window** (10 s after a start) or before its `healthPath` first answers, and the preview server (the one the preview port reaches, §2.8a.1) exiting after it answered, whom a person watches through that port, are started once more, one window later and only once no sibling is still starting (bounded by the listen wait), unless something started, stopped or removed it meanwhile — siblings started beside it (four Maven wrappers unpacking one distribution) come back one at a time; a crash of that second start, or of any other server after it answered, stays down (`TestPreview_PVOnceMore_ThePreviewServerIsStartedOnceMoreAfterAnExit`, `TestSupervisor_AServerThatCrashesInItsStartWindowIsStartedOnceMoreThenStaysDown`, `TestSupervisor_AServerThatCrashesBeforeItFirstListensIsStartedOnceMoreOneAtATime`, `TestSupervisor_AServerThatExitsStaysDownAndVisible`) |
| A server meets the task limit | every server shares the cgroup of the platform's `zerops@zerops.service` unit, which sets no `TasksMax`: systemd's default, 15 % of the container's `pids.max` 2000, is 300 tasks (processes and threads) for the supervisor and all its servers. The supervisor never raises it. A start refused with `EAGAIN`, or an exit during whose run a fork was refused (`pids.events` `max` grew since the start), is started again after a backoff of 2 s doubling up to 1 min, one server at a time as a retry is, at most 6 times in a row; such a start is not the one more start above, and a start for any other reason resets the count. The server's `lastRestartReason` names the limit; after the sixth it stays down with `taskLimit` set (`TestSupervisor_AServerThatMeetsTheTaskLimitOnEveryStartStopsBeingStartedAndNamesTheLimit`, `TestMetTaskLimit_AnEAGAINStartOrARefusedForkDuringTheRunMetTheLimit`). Servers started together (boot, reload) start 1 s apart (`TestSupervisor_ServersStartedTogetherStartAGapApart`) |
| A watched path changes | a change is a write, create, delete or move; reading a file or moving only its access time is not (`TestSupervisor_ReadingAWatchedFileNeverRestartsItsServerAndWritingOneDoes`). For a server with `desired: running`: a live group restarts, and no live group (`crashed` — the agent fixed the code) starts; `restarts` + 1 either way. A `stopped` server stays stopped. After 10 starts in a row that each saw a watched change within their own start window, a change within the window is the server's own output and restarts nothing (the supervisor log names the path to add to `ignore`); a change after the window restarts, and one there after a start that saw none resets the count — except, once that guard tripped, a burst after the window holding only paths the server's own output changed within its windows: a server writing them without a pause keeps each burst open until its 5 s bound, so every other burst ends past the window, and restarting on those restarted it every window, forever; a path its output never changed still restarts it (`TestSupervisor_AServerWritingItsWatchedFilesWithoutPauseStopsBeingRestartedOnceTheGuardTrips`). Within or after is decided by when the burst's last change was made, never by when its settle ended: a write 9.7 s into a 10 s window settles after it, and decided by the restart's time it reset the count and restarted the server every start, forever (`TestSupervisor_AServerThatChangesItsWatchedFilesOnEveryStartIsNotRestartedByThemForever`, `TestSupervisor_AChangeMadeInTheStartWindowCountsThoughItsBurstSettlesAfterIt`). A burst of changes restarts the server once: the supervisor restarts it when no change has come for 500 ms (at most 5 s after the burst's first change), with the reason of the path that opened the burst; a burst whose last change came before the server's latest start began restarts nothing, since that start already runs it. A reload, or a start, stop or restart of any server, keeps each watcher whose `watch` reads the same, with the burst still settling in it — a sync's fast-forward that changes the declaration reloads a few hundred ms after it changed the watched files, and a replaced watcher dropped that burst, leaving the server on the old code (`TestSupervisor_AReloadOrAStartOfAnotherServerKeepsAWatchedChangeStillSettling`). Measured: one write over sshfs (`cat > file`: truncate, bytes, close) restarted a watched server 2–3 times in the same second, ~10 s after the write — the old server's stop grace (up to 10 s for one that does not end on `SIGTERM`), during which each later change queued another restart of the new one; the watch itself is inotify, no poll (`TestSupervisor_ABurstOfWatchedChangesRestartsTheServerOnce`, `TestSupervisor_AChangeMadeWhileARestartStopsTheServerRestartsNothingMore`) |
| The kernel's OOM killer kills a process of the service | the platform's `zerops@zerops.service` has `OOMPolicy=stop` and `Restart=always` (`RestartSec=3`): once systemd notices the kill — at once, or only when it next reaps a process of the unit, minutes later — it stops the whole unit, every server with it, logs `Failed with result 'oom-kill'` and starts it again. The supervisor never changes the unit. On boot it reads systemd's result for the previous run of its unit from the journal (`journalctl UNIT=<its cgroup's unit> -o json`, through `sudo -n` for the `zerops` user, as only root and `systemd-journal` read it; the end line before the current start, with no start between); after `oom-kill` every server it starts gets `lastRestartReason` "the service ran out of memory: the kernel killed one of its processes and systemd restarted every dev server" and `outOfMemory` until it starts again for another reason. The container's journal names neither the killed process (the kernel log is not readable there) nor a usable amount: the unit's logged memory peak was measured far below what its processes used (`TestSupervisor_AfterSystemdRestartedTheServiceBecauseItRanOutOfMemoryEachServerSaysSo`, `TestSupervisor_AfterAnyOtherEndOfThePreviousRunTheSupervisorStartedAgain`, `TestPreviousRunResult_ReadsHowSystemdEndedTheRunBeforeTheCurrentOne`) |
| The supervisor stops (`SIGTERM`: its unit stops, or the lease supervisor zcp started under `setsid` ends, DP-13) | every server is stopped and keeps its `desired`; from then on nothing starts and no watch is set up — a `ctl` call or a watched burst still waiting for its turn starts nothing, so no process group outlives the supervisor, which a supervisor started under `setsid` has no unit to clean up (`TestSupervisor_NothingStartsAfterShutdown`) |
| The supervisor is killed (zenv starts `run.start` again) | the new supervisor stops the groups the old one left (identity-checked), then starts every entry with `desired: running` |
| Container restart (`$HOME` kept) | every entry with `desired: running` starts, `crashed` ones included; `stopped` stays stopped |
| Redeploy (new container, `$HOME` empty) | every declared server for this service gets its first desired state: `autostart` ones start, the rest stay `stopped` |
| `SIGHUP` / `ctl reload` | re-reads the declaration: an added name gets its first desired state (starts only with `autostart`), a removed one stops and is dropped, a changed `command`/`cwd`/`port`/`watch` restarts that one only if it is `desired: running`, the rest is untouched; an invalid file changes nothing and sets `declaration.error` |

**Versions.** A declaration whose `version` is not in the supervisor's `formats` is not run (the
supervisor keeps what runs and sets `declaration.error`); zcp compares `ctl version` with the file
and answers that the supervisor is older than the declaration, naming both.

#### 2.8a.3 The envelope — `stages[]` and `devServers[]`

The Mate's `zerops_dev_server` result calls a running dev copy's browser address `draftUrl`.
A preview's address belongs to its own service (§2.8e). Outside a Mate a lease's address remains
`previewUrl` (docs/spec-workflows.md §8 DP-19).

Both ride the dev service's `ServiceSnapshot` (the snapshot whose `hostname` keys the pair).

A pair whose dev half is a dev pool (`spec-workflows.md` §13 PM-10) is keyed by the pool, so `stages`
rides the pool's snapshot — `runtimeClass: "pool"`, no `mode` — and `devServers` never does: a pool's
dev servers run in its leases and ride `leases[]`. A migrated part's tier on `main` still names its
retired dev service, so this snapshot is where the part's pool shows beside its stages (fixture
`envelope.pool-pair.json`, §2.8a.7). Additive like `leases[]`: no key is new, no version gate.

```json
"stages": [ { "hostname": "webstage", "setup": "web" }, { "hostname": "apistage", "setup": "api" } ]
```

- `stages` projects `ServiceMeta.Stages` (§2.8a.4) in its order; `setup` is omitted while zcp has
  not resolved it. Absent when the pair has no stage.
- Each stage names its `part`, the same name a lease of its part carries (`leases[].part`): for a
  pair keyed by its dev pool, the dev server's name a lease of the pool runs, else the stage's
  setup; for a dev service, the stage's setup (the part's dev server is declared under it), else the
  stage hostname without its `stage` suffix (`TestWithParts_LeasesAndStagesNameTheirPart`).
  Additive like the rest: `{"hostname": "webstage", "setup": "web", "part": "web"}`.
- It is the one place the envelope names a pair's stages; each snapshot's own `setupName` names
  that service's setup, not a pair.
- zcp's synthesis and render read it (the envelope is their input, §1). Mate pairs from the tier on
  `main`, then an open recipe change, then the hostname stem — **with one
  exception: a pool-keyed pair** (a part migrated to a dev pool, `docs/spec-workflows.md` §13). A
  `runtimeClass: "pool"` snapshot carrying `stages[]` pairs those stages with the pool: a tier or recipe naming a dev that still stands
  wins, then the envelope, then the stem — so a tier naming the retired dev yields to the envelope.
  Such a stage is never a checkout row, and the pool (no checkout of its own) is not one either; the
  pairing comes from the thread's own last envelope. A preview's address is its Zerops subdomain;
  the Preview build result belongs to HQ (§2.8a.6).

```json
"devServers": [
  { "name": "web", "port": 3000, "url": "https://appdev-a001-3000.prg1.zerops.app", "status": "running",
    "readAt": "2026-10-14T21:04:00Z", "verify": { "ok": true, "httpStatus": 200, "at": "2026-10-14T21:04:00Z" } },
  { "name": "worker", "status": "crashed", "readAt": "2026-10-14T21:04:00Z",
    "lastExit": { "code": 1, "at": "2026-10-14T21:03:10Z" } }
]
```

| Key | Meaning |
|---|---|
| `name`, `port` | from the declaration (§2.8a.1); `port` absent for a portless server |
| `url` | the port's public subdomain URL as Zerops reports it — only when the dev setup's port has `httpSupport` and the subdomain is enabled |
| `status` | the supervisor's `status`, verbatim: `running\|stopped\|crashed\|starting` |
| `readAt` | when zcp read the supervisor for this envelope |
| `verify` | `{ok, httpStatus?, at}` — zcp's HTTP probe of this port, only when this call probed it |
| `lastExit` | `{code?, signal?, at}` — the supervisor's `exit`, when set |

zcp reads the supervisor on `zerops_workflow action="status"`, `zerops_verify`, `zerops_deploy` and
`zerops_dev_server`, which gains the `envelope` key (§1.2 — an added key, never a reshape; its own
fields stay, `name` added only when it differs from `hostname`). **Absent `devServers` means "not
read in this call"**, never "none running": Mate keeps the last read with its `readAt`.
A read that found none is `devServers: []`, which replaces it.
A dev service with one dev server shows today's card, without a server name.

**`standIn` — the dev service pool-migrate holds as the repository's stand-in.** Inside a Mate the dev
service's snapshot carries, after `stages` and `devServers`, `"standIn": {"for": "pool-migrate"}` while
pool-migrate holds it as its repository's stand-in (`docs/spec-workflows.md` §13 PM-14): the dev half
of a pair serving several parts — a dev service with a stage per part made before a Mate's plan created pools
(§10.10 "One repository per monorepo") — from the plan that made the pair until the retire re-keys it
onto its pools, and every dev service of a variant-B pair. Absent otherwise: a pair of one stage, a pair
keyed by its dev pool, every stage, and every snapshot outside a Mate. `zerops_dev_server` names the
same object at its result's top level for that host. Additive to contract 2 like `leases[]`: no key
changes, no `SupportedContract` bump (fixtures `envelope.three-parts.json`,
`dev-server.three-servers-one-crashed.json`, `dev-server.running-http-404.json`).

| Key | Meaning |
|---|---|
| `standIn.for` | the flow that holds the dev service as its repository's stand-in: `pool-migrate` |

**A part with no dev server.** `zerops_verify` of a container dev service whose pair has more than one
stage names, in its `note`, each stage's part that runs a process (its setup, or one it extends, has a
`run.start`) and has no server declared under its name, with the `zerops_dev_server action=start
hostname=… name=<part>` call that starts it. The pair's first part is also served by the server named
after the dev hostname; while servers named after no part are as many as the unnamed parts, none is
named. It never fails the verify; a pair with one stage and local mode read nothing more
(`TestVerifyTool_APartWithoutADevServer_NamesTheStartCall`, `TestPartsWithoutDevServer`).

**One source in the `zerops_dev_server` result.** Its top-level `running` is exactly
`status == "running"` of the `devServers[]` entry it reports (the entry named `name`, else the one
named `hostname`) — never a second probe. The HTTP probe is a health fact beside it — `healthStatus`,
`reason` and that entry's `verify` (2xx/3xx passes) — and never decides `running`: an api with no
root route runs and answers 404 (`TestDevServer_Running_IsTheSupervisorsStatus`). Mate's card reads that entry's
`status` and `url`; zcp stops emitting the top-level `running` and `url` at step (4) of the field order below.

**Starting is no failure.** zcp answers a server the supervisor reports `starting` by its
`startPhase` (§2.8a.2) alone, never by its own clock. `launching` or `awaiting_port` is answered
`reason: "starting"` with when to read it again. A start or restart waits 15 s by default; a status
waits only when asked. A supervisor listing `wait` owns that wait (at most 300 s); on an older
supervisor zcp probes for at most 45 s on a start or restart and a status never waits. A still-awaited
server is not probed: a dev server that compiles its first page for 90 s is never told to restart.
If the wait ends with a crash whose retry is pending, the answer is also `starting`, with the exit
and log; a status without a wait reports the crash as before. `stalled` is `reason: "start_stalled"`,
with the run's log, to fix and restart. While its port is awaited or stalled and its process group listens on other ports
only (`ss -ltnp`), the answer is `reason: "port_elsewhere"`, naming those ports. `listened`, or a
supervisor without `start-phase`, is probed as a running server and answered by the probe
(`TestDevServer_DSStarting_AnsweredStartingWithARecheck`, `TestDevServer_DSStalled_ToFixNotToWaitFor`,
`TestDevServer_DSPortElsewhere_NamesThePortsItListensOn`, `TestDevServer_DSListened_ProbedNotWaitedFor`).
Mate shows `starting` as a start in progress, never as a failed step.
After the initial supervisor read succeeds, a waited status whose wait and fallback status both
find no supervisor answers `no_supervisor`. A later missing-supervisor error from start, restart,
stop or logs stays with that action's caller (`TestDevServer_DSActionNoSup_SupervisorLossKeepsTheActionError`).

**What the log gained.** A status that reports one server, of a supervisor listing `logs-since`,
carries `newLog: {errors?, tail, omitted?}`: the lines the server's current run (from its last
start marker) wrote since this zcp process's previous status of it, whoever called that status
(`ctl logs --since`; the first status: the current run), plain text, at most 40 — the lines in an
error's shape first (at most 30, the newest), then the newest of the rest, each in the log's order —
and `omitted`, how many it leaves out, an earlier run's lines included. The cursor moves when the
supervisor answers, so a status whose result never reaches its caller still moves it. A zcp that
restarts reads from the current run again. Absent when the supervisor lacks `logs-since` or its
answer could not be read (`TestDevServer_DSNewLog_ErrorLinesFirstThenTheNewest`,
`TestDevServer_DSErrorShape_OnlyAnErrorsShape`, `TestDevServer_DSNewLogRun_OnlyTheCurrentRun`).

**Field order** (how an envelope key moves): (1) a Mate release accepts the new key beside the
old; (2) zcp raises `MinimumMateVersion` to it; (3) zcp emits the new key and stops emitting the old;
(4) Mate drops the old key. `stages` and `devServers` are past (3): zcp emits no
`stageHostname`/`stageSetupName`.

Single-part:

```json
{"hostname":"appdev",…,"setupName":"dev","stages":[{"hostname":"appstage","setup":"prod"}],"devServers":[{"name":"appdev","port":3000,…}]}
```

The full 1- and 3-part envelopes are the fixtures (§2.8a.7).

**`leases[]` — the leases this container's zcp holds, not a service's.** It is a top-level key of the
envelope, beside `services`, not a field of a `ServiceSnapshot`. It lists every lease zcp holds for the
container, whichever conversation acquired it; which conversation a lease is bound to is Mate's own
record (§6.3), never a field here:

```json
"leases": [ { "alias": "webpool-3", "pool": "webpool", "branch": "feat-x",
              "containerHostname": "node-id-3.runtime.webpool.zerops", "state": "held", "unverified": false,
              "acquiredAt": "2026-10-23T12:00:01Z", "repo": "https://hq.example.zerops.app/acme/web" } ]
```

| Key | Meaning |
|---|---|
| `alias` | `<pool>-<number>`, the name the lease is addressed by (`zerops_lease`, `zerops_verify`, `zerops_dev_server`, the SSH alias, the mount `/var/www/<pool>-<number>`) |
| `pool`, `branch` | the pool service's hostname; the branch checked out in the leased container |
| `containerHostname` | the container's own hostname (`node-id-<n>.runtime.<pool>.zerops`) |
| `task` | the task told by the Mate server (the lease tell, `docs/mate-contract.md`), omitted until the lease has one. The key is additive under C-10 and is also present in the lease view. |
| `start` | `{base?: {number, version}, without: [<change number>, …]}`, the acquire's starting change and the other Accepted changes it left out. An absent `base` means main. The snapshot carries `start` until the branch has a change. The key is additive under C-10. A lease without `start` and without a change reads as starting from main. |
| `devServers`, `devServersReadAt` | the lease's dev servers — the same `DevServerState` entries a dev service's `devServers[]` carries, the preview server's `url` being the pool's per-port subdomain — **only on a call that read the lease's supervisor, with `devServersReadAt`** (RFC 3339, UTC, the time of that read): an acquire (it starts each lease's supervisor and reads it, `spec-workflows.md` §8 DP-30) and `zerops_dev_server` on the alias. the lease record holds nothing that changes after the acquire; the separate status section holds the last observation (§1.0a), while every other envelope leaves both out, and absent means "not read in this call", never "none": the client keeps the last read it was told while the lease is held (Mate keeps a lease's last read when the field is absent, and replaces it when present). `devServers: []` is a read that found none, stamped with the envelope's time since it carries no read time of its own, so it replaces a stamped last read (`TestWithParts_LeaseDevServers`) |
| `part`, `stage` | the part the lease's pool serves — its dev server's name (the one named after the pair's stage setup when it runs several), else the pool-keyed pair's stage setup — and the stage hostname that pool's pair pairs with (`spec-workflows.md` §13 PM-10); each absent where zcp knows neither, e.g. a pool no pair keys and none of whose dev servers it has read. A client names a workspace by its part ("Web → preview / stage") rather than its pool, alias or branch (`TestWithParts_LeasesAndStagesNameTheirPart`, fixture `envelope.pool-pair.json`) |
| `state` | the reconciled state, verbatim (`held`, `lost`, `unknown-holder`, `unmounted`, `parked`, …) — the one `zerops_lease action=status` reports (`spec-workflows.md` §8 DP-2), never enumerated by a reader. `parked` is a lease that is still held whose container is stopped and kept (`spec-workflows.md` §8 DP-28): a client keeps it bound, as it keeps a `held` one (`TestLeaseTool_ParkThenUnpark_StateRidesResultAndEnvelope`). Whose a container is comes from the orchestrator's renew of the record's own lease (`spec-workflows.md` §8 DP-2): a lease whose container is no longer its reservation — gone, being deleted, free, or reserved by another holder since the lease ended outside zcp — is `lost`; one another holder took read `held` before zcp asked the orchestrator and reads `lost` now, and a lease stopped or started outside zcp stays `parked`/`held`. No state was added (`TestLeaseTool_Ownership_LeaseAnotherHolderTook_LostThenDropped`, `TestLeaseTool_Ownership_StoppedOutsideZcp_StaysParked`) |
| `unverified` | `true` when the state is zcp's own last-known record because the pool's orchestrator did not answer — per pool: a stopped pool marks only its own leases, the others stay confirmed (`TestLeaseTool_Status_OneStoppedPool_OthersStillListed`) — or when the pool's listing answered but the renew of that lease did not (`spec-workflows.md` §8 DP-2): the state is then the listing's (`held`, `parked`, `unmounted`), never `lost`, so a client keeps the lease bound as that state says, and nothing is read from it (`TestLeaseTool_Ownership_RenewFails_UnverifiedNeverRead`) |
| `acquiredAt` | when zcp acquired the lease (RFC 3339, UTC), from its record — also when the record stands in, unverified; absent for a lease zcp has no record of (`unknown-holder`). It is the key a client can rebind by when the bound lease ends while others of its repository and branch stay held (the earliest acquired). Additive (`TestEnvelopeJSON_LeaseAcquiredAt`, `TestComputeEnvelope_OrchestratorUnreachable_LeasesUnverified`) |
| `repo` | the lease's repository, beside `branch`: the record's identity, canonical (no `.git`, no trailing slash) and credential-free — no userinfo, query or fragment ever rides it (`topology.RepoIdentity`) — after `acquiredAt`; absent for a lease zcp has no record of (`unknown-holder`) and for a record older than keeping it. Two repositories of one Mate both on `main` hold leases of the same branch: a client binds and rebinds by `repo` and `branch` together, never by branch alone (§6.3). Additive (`TestLeaseViews_CarryTheRepository`, `TestComputeEnvelope_LeaseRecords_CarryTheRepository`, `TestMateContractFixtures_LeaseStatus_RenderedByTheHandler`) |
| `activity` | present only on a call that read the lease's checkout — `zerops_lease action=status`, for each lease zcp holds (`spec-workflows.md` §8 DP-21), and `zerops_dev_server action=status` on the lease's alias, for that lease, a read beside its supervisor's — exactly as that read found it: `lastChangeAt` (the checkout's last change), `previewLastConnAt` and `previewOpenConns` (the preview forward's last connection and open connections, when the lease's supervisor reports them; one that reports them and runs no dev server on a preview port reads `previewOpenConns: 0`, since no preview connection can be open), `acquiredAt`, `readAt` (when zcp read it), all times RFC 3339 UTC, and `note` (what could not be read, and why). Inside it too a fact not read is absent, never zero: a lease status did not read (`unverified`, its ssh alias missing) carries `activity` with only `acquiredAt` and `note`; a read that failed (the container unreachable, the read cut at its budget) carries its `readAt`, keeps what it did read and says what failed in `note`. zcp's own `idle` label (`spec-workflows.md` §8 DP-25) rides the result only, never the envelope: a client draws idleness from these facts (`TestEnvelopeJSON_LeaseActivity`, `TestLeaseTool_EnvelopeCarriesActivityOnStatus`, `TestLeaseTool_Status_IdleLease_NamesWhatFreesIt`) |
| `unsaved` | on the same calls, what releasing the lease would lose, read with the release guard's own reads (`spec-workflows.md` §8 DP-4): `files` (the first 20 `git status --porcelain` lines, then the first 20 ignored files nothing writes again as `!! <path>`), `fileCount` (all of them), `ignored` (how many of them git ignores), `unpushedCommits` (stashes included) and `stashes`; `ignored` and `stashes` are absent at 0. A clean checkout is `{"fileCount":0,"unpushedCommits":0}`; absent when either read did not answer. The per-ask `zerops_dev_server` status carries it, so a client can say that the dev copy holds work no change has; that result names the same object at its top level (`TestEnvelopeJSON_LeaseActivity`, `TestLeaseTool_EnvelopeCarriesActivityOnStatus`, `TestDevServer_DSUnsaved_AStatusOfALeaseCarriesItsUnsavedWork`) |
| `notAnswering` | why a `zerops_lease` status call's read of the lease's container found it not answering, on that call's envelope only: one of zcp's own fixed reasons — the container at its process limit (fork answered `resource temporarily unavailable`), or ssh not reaching it — never ssh's or the container's output, so it is credential-free (`spec-workflows.md` §8 DP-21). zcp records none of it; every other call that runs in the lease says it in its own result or refusal. Absent when the read reached the container, or none ran. Additive |

- **Absent means "not read"; `[]` means "read, none held".** The key is emitted whenever zcp read
  the leases for this envelope — `zerops_workflow action="status"`, the develop briefing
  (`action="start" workflow="develop"`), every JSON carrier (§1.4, through `tools.freshEnvelope`) and
  `zerops_lease`, all from `tools.leaseEnvelopeOptions` — and left out when it did not (no reader, or
  a project where zcp holds no lease record and keys no pair by a dev pool: a pool an app calls as its
  own infrastructure costs no orchestrator call, and its reserved containers are `zerops_lease
  action=status`'s to list). `zerops_lease`'s own envelope reads always, so a release of the last
  lease carries the emptied list. Never `null`. A client keeps the last list it read until a
  newer envelope carries the key (`TestComputeEnvelope_LeasesFromReader`, `TestEnvelopeJSON_LeasesNotRead_NoKey`,
  `TestEnvelopeJSON_LeasesReadNone_EmptyArray`, `TestDevelopBriefing_PoolPairStage_LeaseNoOrchestratorVouchesFor_NeverTheSource`).
- **Additive: no version gate.** Mate decodes the envelope forward-compatibly, so the key needs no
  `SupportedContract` bump and no `MinimumMateVersion` raise; a Mate that does not know it ignores it.
  The same holds for `activity` and `unsaved`.
- **Absent `activity` / `unsaved` means "not read in this call"**, never "no activity" or "nothing
  unsaved", as with `devServers`; a client keeps the last one it read, with its `readAt`. Only a
  status call that read a lease's checkout — `zerops_lease`'s, or `zerops_dev_server`'s on the alias —
  lays them on (`workflow.WithLeaseActivity`, keyed by alias); the lease reader every envelope is
  filled by asks the pool orchestrators only and runs no ssh, so every other call's envelope —
  `zerops_dev_server`'s other actions on the alias included — carries neither and pays no ssh read,
  and no envelope reader derives them (`TestLeaseReader_NeverReadsActivity`,
  `TestComputeEnvelope_LeaseActivity_NeverFromTheReader`, `TestEnvelope_OtherToolsCarryNoLeaseActivity`,
  `TestJSONCarriers_LeaseActivity_ReadBackVerbatim`; fixture `envelope.lease-status.json`, §2.8a.7).
- **The lease string never appears** (`spec-workflows.md` §8 DP-3): a lease has no field that could
  carry it (`TestEnvelopeJSON_NoLeaseString`).

#### 2.8a.4 `ServiceMeta.Stages[]` (zcp-internal)

```go
type StageRef struct {
	Hostname  string `json:"hostname"`
	SetupName string `json:"setupName,omitempty"`
}
// on ServiceMeta:
Stages []StageRef `json:"stages,omitempty"`
```

- A pair is one dev service (`Hostname`, `PrimarySetupName`) and N previews. `Stages[0]` is the
  pair's first stage. Local-stage mode holds exactly one.
- Readers: `SetupNameFor(host)` and the pair-keyed lookups (`FindServiceMeta`,
  `ManagedRuntimeIndex`) match any `Stages[i].Hostname`; deploy takes the setup from here, never from
  a hostname suffix (`SetupCandidatesFor` goes); develop scope takes every stage under today's rule
  (a recipe-born pair's stages wait until asked); the recipe plan adds a second stage of the same repo
  to the pair; the composer emits one stage/production runtime per entry; develop's promote-to-stage
  commands cross-deploy every stage with its own setup, `prod` only while none is recorded
  (`TestSynthesize_PromoteStage_NamesTheRepoOwnSetup`).
- Validation, before import: stage hostnames are unique in the pair, differ from `Hostname`, and no
  other meta names them.
- Plan, before it is accepted: a classic or adopt plan that pairs an existing dev service with
  stages has that service's repo read first (with the dev's setup when the plan names it). When its
  root `zerops.yml` declares more than one part, the plan is refused only for a stage that matches no
  part — one naming a setup the file declares that is no part of the repo (the dev setup, a base
  only extended), or one naming no setup when the repo is a monorepo (a workspace marker or two or
  more packages) — with the plan made from the repo: a stage the plan already gave a part keeps its
  hostname, the others are proposed as `<part>stage` for the agent to submit. Such a pair attaches
  existing services only, so the refusal names the import of every proposed stage the project does
  not hold yet. A stage whose setup the file does not declare yet is a part the agent adds (develop
  writes its setup); it is accepted and kept in the proposed plan, as is one naming a part's setup
  for another environment. A part without a stage is
  accepted, and without monorepo evidence a stage naming no setup is too, so an app whose further
  setups are environments (`dev`/`stage`/`prod`) or a recipe pair keeps its one stage
  (`TestBootstrapPlan_MountedRepoParts_ReadBeforeThePlanIsAccepted`,
  `TestBootstrapPlan_RepoSetups_RefusesOnlyAStageMatchingNoPart`,
  `TestBootstrapPlan_AddingAPartToAMultiPartRepo_KeepsItsStage`,
  `TestBootstrapPlan_RefusedPlan_ImportsEveryProposedStageNotLive`). The meta of a pair planned
  with several stages records each stage's setup from the plan; a one-stage pair's setup is resolved
  at its first deploy (`TestBootstrapComplete_MultiPartPair_RecordsEachStagesSetup`).
- Migration at start: a meta written before `stages` carried one `stageHostname`/`stageSetupName`,
  and later releases wrote those keys beside `stages`. Every start of a zcp that reads metas runs
  `MigrateServiceMetas` — `zcp serve`, and inside a Mate the unit's start (`zcp service start mate`), so
  the release moves the Mate's records itself before anything reads them: a meta with no `stages` gets
  `Stages = [{stageHostname, stageSetupName}]`, one with `stages` keeps them, and each is written again
  without the old keys. A meta carrying neither is not touched. No reader or writer knows the old keys
  (`TestMigrateServiceMetas_METASTAGEKEYS_OldKeysBecomeStagesAndGo`); every release since `stages` reads
  them, so the last-good a start falls back to still sees the pair. The same start writes a meta
  stored with the retired `git-push` close-mode again as `auto`, or `manual` for a `local-only`
  service (`TestMigrateServiceMetas_METACLOSEFOLD_RetiredGitPushCloseModeIsWrittenAgain`).
- While an old zcp runs, dev servers are degraded: the old
  zcp's keeper and its SSH start do not know the supervisor and may collide with it on a declared
  port. This ends when the new zcp is back: `zcp init` at every container start, and each `zcp
  serve`, removes the old keeper's `zerops@devservers-*` units (`TestRetireDevServerKeeper`,
  `TestRetireDevServerKeeperAtBoot_RemovesKeeperUnits_NeverFailsInit`). A dev service the keeper kept a
  server on and that was not deployed since comes back at the agent's next `start`, which moves it.

#### 2.8a.4a Variant B: `ServiceMeta.CodeVolume` (zcp-internal)

```go
type CodeVolume struct {
	Hostname    string          `json:"hostname"`    // the local-storage service
	MountPath   string          `json:"mountPath"`   // e.g. /var/www/ws
	DevServices []DevServiceRef `json:"devServices"` // {hostname, setupName}
}
// on ServiceMeta, and derive-only on the plan's runtime target (never published):
CodeVolume *CodeVolume `json:"codeVolume,omitempty"`
```

**zcp sets up no new code volume.** Dev pools replace variant B: every part gets a Swarm dev pool
of its own (docs/spec-workflows.md §8 DP; §10.10 "One repository per monorepo"). A variant-B pair
recorded before keeps working exactly as below, and pool migration moves it onto one dev pool per
part (docs/spec-workflows.md §13 PM-13). The record stays, and so does every reader of it: each
meta write writes the whole struct, pool migration reads it, and zcp cannot know when every
installation has migrated. A pair without `codeVolume` is variant A and reads, deploys and stands
up exactly as before.

- No path sets one up:
  - Plan: the plan runtime publishes no `codeVolume`, so a call still carrying one is refused by
    the input schema before any handler runs — the agent reads `validating "arguments": … validating
    /properties/plan/items/properties/runtime: unexpected additional properties ["codeVolume"]` —
    and a plan reaching the engine with one is refused naming the field, a dev pool per part and
    pool-migrate, with nothing planned (`TestWorkflowToolSchema_PlanRuntimeCarriesNoCodeVolume`,
    `TestBootstrapCompletePlan_PlanCarryingCodeVolume_RefusedNamingPools`).
  - Adopt records a code volume only on a volume already holding the repository (below) — a
    variant-B project whose record was lost, recorded again so pool migration can move it. Dev
    services whose volume holds nothing yet or an empty folder adopt as separate services, as a
    data volume's do: adopting them as a pair would make the volume a code volume, its first deploy
    filling it. Only a scope records such a pair, never a plan: its setups are read through the
    runtimes the adopt scope names, each from its own `zerops.yaml` (`/var/www` over SSH, else its
    mount) — never from whichever runtime of the project sorts first — and the mount is probed only
    on the runtimes whose own file declares the setup, so the project's other runtimes are neither
    read nor reached, wherever they sort
    (`TestAdoptVolumeSetups_ReadsTheScopedRuntimesNotTheProjectsFirstRuntime`). A setup mounting
    the volume runs on an adoptable runtime of its `run.base` that finds the checkout at the mount:
    the one named after the setup (a service's default setup is its hostname), else the only one no
    other setup takes — stages and other runtimes of the same base hold no checkout there, so they
    never make the choice ambiguous. The pair's stages are the scoped stage hostnames (ending in
    `stage`) named like one of its dev services (`apistage` → `apidev` or `api`, as the stand-up
    pairs them) or whose setup the repository's `zerops.yaml` declares, each recorded with the
    setup named after it when declared, the one named like the dev half first; with stages the
    pair is standard. The adopt answer names the code volume, further dev services and stages
    (`TestBootstrapCompleteAdoptPlan_VariantBBesideItsStages_IsOneStandardPair`,
    `TestBootstrapCompleteAdoptPlan_VariantBPair_TheAnswerNamesWhatItRecorded`,
    `TestHandleBootstrapComplete_AdoptVariantBBesideAnotherRepository_OnePairWithItsStages`).
    Runtimes scoped beside the pair still face the adopt pairing question (docs/spec-workflows.md
    §3.2), whose refusal names the scope that adopts the pair alone
    (`TestBootstrapCompleteAdoptPlan_VariantBBesideAPairingQuestion_NamesThePairScopeOnly`).
  - Stand-up reads a tier's local-storage service as a managed service it leaves as it is: per
    repository, one runtime that is no stage is the dev half of every stage the repository builds
    (variant A, a stage per part), and otherwise each stage pairs with the runtime named like it,
    each dev service holding its own checkout, else with its part's dev pool named like it
    (`apistage` → `apipool`); a stage whose pool the tier holds, with no dev service named like
    it, is that pool's before any of this (`TestParseMateTier_MTPoolStage_AToolBesideAPooledPartTakesNoStage`). The pair's stages put the one named like the dev half
    first, then the tier's order (`TestParseMateTier_OneDevHalfTakesEveryStageOfItsRepository`,
    `TestParseMateTier_SeveralDevServicesBesideALocalStorageService_PairByName`,
    `TestStandup_FreshTierWithALocalStorageService_SetsUpNoCodeVolume`).
  - The monorepo playbook gives every part its own dev pool and stage on one repository — in a
    Mate the plan creates them (§2.8b B-9), and a dev service with a stage per part made before a
    Mate's plan created pools reaches them through pool-migrate — and names pool-migrate
    for a repository already on a code volume (`TestPlaybookMonorepo_ContentPins_PartRules`).
  - A plan still carrying `codeVolume` is refused naming the way instead: one dev service holding
    the repository with a stage per part, then pool-migrate giving each part a dev pool of its own
    (`TestBootstrapCompletePlan_PlanCarryingCodeVolume_RefusedNamingPools`).
- Steering: every `zerops_deploy` whose target a variant-B pair names, every `zerops_dev_server`
  answer for one of its dev services (`warnings`), and lifecycle status (a `### Shared code volume`
  guidance block) carry one line — `zcp no longer sets up a shared code volume. <dev>'s pair keeps
  working on the code volume <volume>; zerops_workflow workflow="pool-migrate" service="<dev>" moves
  it onto one dev pool per part.` — a warning, never a refusal; a pair already keyed by its dev pool
  carries none (`TestDeployTool_VariantBPair_WarnsThatPoolMigrateMovesIt`,
  `TestDevServer_VariantBDevService_WarnsThatPoolMigrateMovesItsPair`,
  `TestHandleLifecycleStatus_VariantBPair_NamesPoolMigrate`).
- The pair stays one meta, keyed on the dev service the agent edits (`Hostname`). Every
  `DevServices[i]` is a further dev service of the pair with its own dev setup; the pair-keyed
  lookups resolve it to the pair, `RoleFor` names it a dev half and `SetupNameFor` its setup. A pair
  adopted again names the volume and each dev service once, every one of them live
  (`TestValidateBootstrapTargets_AdoptedCodeVolume_NamesEveryServiceOnce`).
- Deploy: a deploy from any dev service of the pair runs with `workingDir` = `mountPath` unless the
  caller names one (`ServiceMeta.WorkingDirFor`), and pre-flight reads `zerops.yml` from the same
  folder below the source's mount. In a project holding a local-storage service a `workingDir`
  under `/var/www` is a container path unless its first folder is a service's hostname, which stays
  refused as a local mount path (`TestDeployTool_FromVariantBDevService_RunsWithWorkingDirOnTheVolume`).
  The deploy of the dev half fills a volume the record names that is still empty and reloads every
  dev service's supervisor (`TestDeployTool_OfAVariantBDevHalf_FillsTheCodeVolumeOnceAndReloadsTheSupervisors`).
- Stand-up called again on a project holding a recorded variant-B pair reads the tier beside the
  records: a repository with several runtimes that are no stage, one of them the recorded pair's
  dev half, beside the tier's only local-storage service the record names, is that pair — the
  recorded dev half wherever the tier lists it, the others further dev services, every stage of the
  repository its stage; a record naming another volume, or a pair already keyed by its dev pool,
  keeps nothing (`TestParseMateTier_ARecordedVariantBPair_IsReadAsThatPair`). The adopt it runs
  refuses a target naming a service another meta records — a further dev service or stage of
  another pair — so no second meta is ever written for one runtime (docs/spec-workflows.md §8 E8;
  `TestAdoptPair_AServiceAnotherPairAlreadyNames_Refused`). The pair is adopted again with
  `codeVolume`, and once the repository is checked out its `mountPath` is read from `run.volume` of
  every dev setup of the pair in `zerops.yml` — one that does not mount the volume, mounts it
  elsewhere than the others or outside `/var/www` stops the pair. The dev half deploys from the
  checkout in `/var/www`, then every further dev service deploys its own dev setup from the same
  checkout; then the volume is filled once from that checkout (left as it is when it already holds
  this repository) and `zcp-devsup ctl reload` runs on every dev service; the pair's stages build
  from the volume after the fill
  (`TestStandup_VariantB_FillsTheVolumeOnceAndEveryDevServiceDeploysItsOwnDevSetup`).
- zcp never writes code into a volume it did not prove is a code volume. Adopt takes a local-storage
  volume that several dev setups mount for a pair's code volume only when every dev setup works in
  the mount — each `run.initCommands`/`run.start` command is a `zsc noop` or names the mount, and a
  built-in web server serves a `documentRoot` inside it (`ops.ZeropsYmlEntry.WorksIn`) — and every
  matched runtime finds a git checkout there sharing a root commit with its `/var/www`; anything
  else — nothing at the mount yet, an empty folder, or a Laravel app and worker sharing
  `/var/www/storage` — adopts as separate services. The fill writes only into an empty volume and
  refuses any other content, naming the volume
  (`TestBootstrapCompleteAdoptPlan_ASharedVolume_IsACodeVolumeOnlyWhenTheDevSetupsWorkInItAndItHoldsThisRepository`,
  `TestCodeVolume_OnlyAnEmptyVolumeIsFilledAndOnlyThisRepositoryCountsAsItsCheckout`).
- Stand-up builds every stage of a pair, variant A or B, each cross-deployed from the dev half with
  its own setup (`TestStandup_DeploysEveryStageOfAPair`).
- A pool migration clears `codeVolume` (docs/spec-workflows.md §13 PM-13). A variant-B pair moves
  one pool per part; its census and bundle read the volume's checkout. Its retire deletes every dev
  service — each delete keeps the volume and its files — then the volume last, the only step that
  loses the checkout; the platform refuses that delete while any service still mounts the volume.
  `codeVolume` rides the pool-keyed pair until the volume reads gone, then leaves it, so no migrated
  pair names a code volume
  (`TestPoolMigrateRetire_VariantB_DeletesEveryDevServiceThenTheVolumeLast`,
  `TestPoolMigrateRetire_VariantB_VolumeStillMounted_KeepsTheCodeVolume`).

#### 2.8a.5 Tier: hostname → `zeropsSetup`

Today: a tier's `services[]` entry carries `hostname`, `buildFromGit` and `zeropsSetup`; zcp's
composer writes `zeropsSetup` (the pair's stage setup) beside a credential-free `buildFromGit`
(`internal/ops/bundle/group.go` `groupRuntimeEntry`); HQ's `tierRuntimes` takes the runtimes built
from the app's HQ repo that name a `zeropsSetup` and deploys each with it
(`zeropsSetup` or hostname);
Mate's client strips both keys before it
imports empty services.

Added — no new key, only meaning: (1) a **part is its `zeropsSetup`**: the same part has the same
`zeropsSetup` in the Mate tier (preview), the stage tier and the production tier; (2) the composer
emits one runtime per `Stages[]` entry with that entry's setup; (3) a hostname is chosen once, when
the service first enters a tier, and the composer reads it back from the tier, never recomputes it;
(4) a change of the set of parts is a targeted "add/remove service X"
proposal to the existing tiers, the mechanism of today's `scaling=<hostname>`, merged by a person.

How zcp does it:

- Naming. The reconcile reads the Stage and Small Production tiers on `main` (`bundle.HeldRuntimes`:
  each runtime with a `buildFromGit` and a `zeropsSetup`) and the composer gives a part the hostname
  a tier holds for its repository and setup — the Stage tier's when people renamed it in one; a tier
  zcp owns (§10.10) holds no name, since it is zcp's own composition. A part no tier holds is
  named once, after itself: its stage's stem (`apistage` → `api`, `webstage` → `web`), the dev
  half's for a pair with no stage — every part alike, never the repository's name for one of them.
  A new name that a managed
  service, a Box a runtime reads (docs/spec-workflows.md §8 PS-3) or another part already has is
  never changed on a guess: the part is left out of the group tiers and the composer warns.
- What each runtime is. Every runtime entry of every tier is typed, scaled and reached from
  the service it stands for: a dev service from itself; a part from its stage as the live project
  runs it (`GroupStage.ServiceType` and its scale), else — its stage not running — from
  its setup's `run.base`, a dev service's scale standing in (a pool's never does); a part
  nothing types is left out of every tier and said. Never from a dev half that serves another
  part. A pair keyed by
  its dev pool is written on the AI Agent tier as that pool beside its stage, as zcp imports a
  part's pool (knowledge theme pools-and-box, "A part's dev pool"): `swarm@1`, `minContainers: 0`,
  the pool's live `maxContainers` and vertical scale, its service variables with `sshIsolation`
  as written and its orchestrator's tokens left out, no `buildFromGit` and no `zeropsSetup` (its
  image is deployed from a lease, never by an import — the comment above it names the setup) and
  no credential: a lease of a repository in HQ reaches it through zcp's relay
  (docs/spec-workflows.md §8 DP-16) and the pool's `GIT_TOKEN` stays the person's.
  A dev-service pair is written the same way, a pool per stage, where `main` of its repository in
  HQ holds the pool setup of every one of its parts: how a part is
  developed is a fact of its repository, never of the composing Mate's project, and the composing
  Mate's own dev service stays as it runs. The pair is written as pools whole or not at all, and
  only when all of these hold. Its record is not keyed by a dev pool and keeps no code volume. It
  has a stage, every stage's hostname ends in `stage` and every stage has a recorded setup: a
  stage's setup is never guessed. Every stage exists in the project, running or stopped: a pool's
  part is typed and scaled from its stage alone, and a stopped stage still holds
  both, where a dev service stands in for a stage that does not exist, so a pair with a stage gone
  is written as it runs. The project runs no service named like any part's pool
  (`webstage` → `webpool`): one running is a pool-migrate in flight, and that pair is written as it
  runs until the retire re-keys it. `main`'s zerops.yaml and `.zcp/dev-servers.json` were read at
  its head in HQ, never from the dev checkout (it may stand on a branch), and only for a pair that
  passes the conditions before. Only a `main` HQ answered proves it holds no pool setup: an empty
  repository, or one without `main`, holds none and the pair is written as it runs; a `main` that
  could not be read (HQ or Git failing, the pass cut short) fails the pass — nothing is composed,
  proposed or kept for that head, and the pass says it retries on the next. And the one setup check
  (`ops.CheckPoolSetups`, the check the stand-up runs) names nothing `main` lacks for any part: the
  pool setup named after its pool, the stage setup the stage records, the pool setup's
  `zcp-devsup run` and a first preview port with `httpSupport`, and `previewPortBase`.
  Each part's pool then takes from the dev service what pool-migrate gives a pool made from it: its
  vertical scale (never its container counts, so the pool's maximum is the template's default, `devsup.PoolContainerCeiling`, 10),
  its subdomain, its service variables and `sshIsolation` admitting the composing zcp service; its
  comment names `main`'s setup named after the pool. The composer warns once per pair so written,
  naming the pair, its pools and the repository. Otherwise the pair is written as it runs.
  A utility's entry names the setup of its public repository that built it. The platform returns none
  and builds the one named after the hostname where an entry names none, so the composer reads that
  repository's zerops.yaml on its default branch, which a tier builds (`ops.ReadPublicBuildSetup`): the setup named after the hostname, else the
  only one, else the only one whose `run.base` is the service's type. Where none of these tells it, or
  the repository serves no zerops.yaml, the entry names no setup, with a warning; a git host that does
  not answer stops the pass. A utility is no part of the app, setup or not (`bundle.HeldRuntimes`):
  only a Draft that names it brings it.
  A utility that is a Mate's own dev tooling — a mail catcher, a database admin UI, by its
  hostname or its repository's name (`recipe-<tool>` and `<tool>-app` too) — stays on the AI Agent tier; Stage and Small Production
  leave it out and say so, and a variable naming it is there for a person to set (*A value naming a
  service the tier leaves out*, below).
  So does what serves the Mate itself, read from what the project shows rather than a name: a
  runtime — a utility, or a stage of a pair — wired to the address of a service of the Mate's own
  project no group environment runs (a pair's dev service or dev pool, the Mate's own
  infrastructure such as zcp, a utility already so wired; never an address of the app's own parts),
  and a volume only such a runtime can be using (§10.10, *What serves the Mate*). Those rules are
  zcp's fallback: what serves only this Mate is the person's to say, and their choice wins both ways
  (*Choice*, below). A service of the Mate's that a tier leaves out by any of zcp's own rules — a
  part nothing types (every tier, the AI Agent tier too), whose name is taken or no hostname, or
  whose stage the address rule reads as the Mate's (Stage and Small Production), or a utility whose
  setup `main` of the app's repository does not declare yet (below) — is never only a warning: every
  pass that composes makes it a required step (status, the bootstrap response, a develop start)
  naming the service, those tiers and why, until a pass carries it or the person says it serves only
  this Mate. A utility built from a repository outside the application stays out of Small Production
  for good, since nothing the Mate does lets a release create it: the pass says so once, as a
  warning with why, never a required step. A Zerops Box goes on each tier where an entry the tier carries reads it, so one
  only such a runtime reads stays on the AI Agent tier with it (docs/spec-workflows.md §8 PS-3).
  Small Production is what HQ's release review creates production from, and a release creates a
  service only managed, without code, or built from one of the application's repositories at the
  commit the release pins, with the setup it names (`zeropsio/mate-hq:spec/delivery.md`, release
  review). So a utility built from one of the application's repositories — every repository HQ lists
  for it, by the address HQ serves it at or the origin HQ follows or mirrors — goes on Small
  Production built from HQ's address with its setup (the one named after its hostname where its
  build named none), once that repository's `main` declares the setup; one whose setup that `main`
  does not declare yet stays out of it whatever the person chose, a required step naming the setup
  to commit, and one built from any other repository stays out of it whatever the person chose, a
  warning naming why (production uses the real service in its place). What Small Production on `main` carries already stays as
  written: a release judges a service's code only where it creates it. A tier that carries a runtime
  whose setup reads a utility it leaves out is not proposed — `main` keeps its own — and the pass
  makes that a required step naming each read and why; every other tier is proposed. A plan's new
  parts and a hand-over go on beside such a read and name it (docs/spec-workflows.md §8 PS-3a). The composer
  refuses, naming it, a Small Production body that would still carry a service a release cannot
  create.
- Choice. `zerops_workflow action="group-recipe" mateOnly={"<host>": true}` records, at the
  person's word, that a utility or a stage of a pair (by the Mate's hostname) serves only this Mate:
  the AI Agent tier carries it, Stage and Small Production leave it out with a volume only it uses,
  whatever zcp's rules read; `{"<host>": false}` carries it in every tier a release does not
  create, whatever the address rule or the dev-tooling rule read. The agent asks the person when a runtime looks like it serves them
  rather than the app — their cloud agent, their own tooling — and never guesses (the
  mate-application playbook says so, which a Mate's AGENTS.md points at). zcp keeps the choices, merged over earlier ones, in
  `<stateDir>/hq/group-recipe-choices.json`, which every zcp of the Mate shares, written under the
  recipe pass lock, and every pass composes with them — zcp's start, the pass a service change asks
  for, the agent's own; a record that cannot be read fails the pass rather than compose without it.
  The call then runs the pass and answers with the choices and its outcome. A dev half (only the AI
  Agent tier carries it already), a managed service (it goes with the runtimes that use it), a Box,
  what the recipe carries on no tier, and a hostname the project does not run are refused, naming
  each, and nothing is recorded. Where the person said nothing and the address rule alone kept a
  runtime on the AI Agent tier, the pass says so in one line naming the runtimes, the rule and both
  calls (`bundle.mateRuleLine`), so the person learns the choice is theirs; the owner decided that the person says what serves only a Mate. `TestBuildGroupRecipe_PersonsMateOnlyChoice_WinsOverZcpsRules`,
  `TestGroupRecipe_TheMateOnlyChoice_IsKeptAndEveryPassHonoursIt`,
  `TestGroupRecipe_TheMateOnlyChoice_RefusesADevHalf`.
- Front door. `zerops_workflow action="group-recipe" frontDoor=<host>` records the part people open — the
  storefront of an app with an API beside it — as `front-door.yaml` at the root of the recipe repository's `main`
  (`hostname: <name>`, the name the Stage and Small Production tiers give the part), which HQ carries to every surface
  that names the application's address (mate-hq `spec/structure.md`, front door). The agent names it: it knows which
  part people open, or a person asks it to from the application's Places and tells it which; zcp never infers it
  from a name or a port, and writes none unasked. `<host>` is
  a runtime of the Mate's project (a stage, `appstage`) or the name a group tier gives one (`app`), read as the name the
  group tiers on `main` give it (`tierHostname`); a host neither tier on `main` carries as a runtime is refused naming
  the ones they carry, as is the call while `main` carries neither. A front door is a part people open: a runtime the
  tiers open to nobody (no `enableSubdomainAccess: true`) is refused naming the ones they open. A part is composed open as its recorded public access says (docs/spec-workflows.md §8 O3), whether or not its stage runs or its subdomain is on yet, and so is its dev copy in the AI Agent tier, a part with no stage included. A running stage that differs from its record is read for why, as a deploy reads it, and nothing is recorded; a reason that cannot be read composes no recipe in that pass. A part kept closed is written `enableSubdomainAccess: false`: with the field left out, HQ opens a part with an HTTP port at the first release. A part whose setup on `main` serves no HTTP leaves the field out; one `main` still builds as the template's page is composed as recorded. zcp's key reaches the
  Mate's own project alone, never a Stage or a Production, so a part an environment opens by hand is one zcp cannot
  see; a person names that one in the file. What `main` names is HQ's reading of the file, the
  Mate state's `frontDoor` (mate-hq `spec/mate-link.md`); zcp never reads the file itself. A front door HQ already
  reads as that part answers so and proposes nothing; otherwise the call writes the file over `main` as the Mate's
  change titled `Mate: <name> as the front door`, its one recipe proposal, which changes no environment, so Core lands
  it: the file HQ read with the hostname on its `hostname` line naming the part and every other line, and the comment
  after it, kept, or a new one. It is refused over a file writing its hostname over several lines, while another recipe
  change of the Mate is open, and once someone else wrote on its branch. A person moves or removes the front door by
  editing the file in a recipe change. Every recipe pass whose group tiers on `main` open more than one runtime to the
  internet (`enableSubdomainAccess`) while HQ reads none of those as the front door tells the agent alone in its line,
  with the call: name it if it knows which part people open, otherwise leave it, never asking the person unprompted —
  when the person asks from Places, the agent asks them which part people open and names it; one public
  part, a storefront beside a worker, needs none and is told nothing, and no pass says it while the Mate's own front
  door proposal is open, nor once a person turned it down — closed the Mate's latest front door proposal unmerged, or
  took the front door it merged off `main` — while every runtime the group tiers open to the internet was public when
  it was turned down; a runtime opened since says it again.
- Proposal. `zerops_workflow action="group-recipe" service=<host>` (the host a stage, a part's dev
  pool, or a runtime a tier names) proposes that part to the tier files on `main`, every other line
  as `main` has it. A part of a repository a tier on `main` carries is added to each tier file that
  carries a service of its repository and lacks the part — after the repository's last service, its
  dev pool beside its stage on the AI Agent tier — or its entry, its comment lines and its blank
  separator are removed from each tier still carrying it, for a part or a service this Mate does not run; a dev half is never removed, and a tier
  carrying no service of the repository is one people wrote without it and is left alone. A **new
  part** — one this Mate runs that neither Stage nor Small Production on `main` holds, whether the
  AI Agent tier holds it or not, in a repository the tiers carry (a part a Draft added after the tiers
  landed: after the repository's last service in each tier carrying it, its dev pool beside its
  stage) or in one no tier carries — goes into every
  tier file on `main` where the composer places it: on the AI Agent tier each of its entries (its dev
  pool or dev service, and its stage), on Stage and Small Production the runtime the composer writes
  for it there (none for a part the person marked Mate-only), each after the tier's last runtime,
  managed services keeping their place. Each runtime the tier already holds gains with it the vault
  values its composed entry reaches the part by and its entry on `main` lacks, wired for that tier,
  so an environment made from the tier starts the part's callers pointing at it; a value the entry
  has, or the tier's project vault on `main` sets, stays as `main` has it; a value the text edit cannot write never keeps the part out, and the
  answer and the proposal's commit message name it, tier by tier, for a person to add (`TestPlanRecipeService_NPCallers_ANewPartsCallersGainTheValuesThatReachIt`).
  A tier the text edit cannot read is refused and named. A tier's service names its part by its repository and the
  setup a group environment builds for it (`bundle.GroupEnvironmentSetup`, the composer's own rule):
  a stage deploying Mate's preview variant of a setup — which the AI Agent tier keeps, while Stage and
  Small Production build the setup it extends — is that setup's part, so a part gained with a variant
  is one proposal over every tier, and a stage that only switched to its variant changes no part; a
  dev half keeps its own setup (`TestGroupRecipeService_PreviewVariant_IsThePartOfTheSetupItExtends`). The change is
  titled by what it does when it opens: `Add <host> to the app's environments` when every tier edit
  adds, `Remove <host> from the app's environments` when every one removes, `Update <host> in the
  app's environments` otherwise, and it keeps that title while it is open, whatever it later
  proposes; the Mate keeps one recipe proposal open at a time —
  its one change there opened naming no branch, zcp's choice, since proposals touch the same tier
  files — as for scaling. A service leaves the tiers only by this call, or with a Draft that takes it out. What a Mate's project does not run says what it has,
  never that the app gave it up, so nothing else drops it: a tier proposed anew keeps it, with the
  values other services read it by, and no pass asks to take it out. The answer of `zerops_delete`
  says that the service stays there and names the call, as does the answer to what serves only this
  Mate; zcp keeps nothing of what was deleted. What becomes of each service `main`'s tiers list, kept, written by this
  Mate or gone with the one the call names, is HQ's answer alone (`POST /api/mate/recipe/services`, which
  changes nothing; the whole table is mate-hq's): zcp sends the tiers it would write, what its project
  runs and the previews it builds, and writes what comes back. Without that answer, or while HQ cannot
  read a tier, nothing of the setup is written and the pass or the call says so; an open removal is then
  left as it is. The change a removal opens, and the call's answer, name every service and tier that goes
  and every one that stays with its why; a call that takes nothing out says what to delete first. What
  goes leaves every tier or none. An open removal of
  a service whose name runs in the project again, whatever its type, is brought to `main`'s tree before
  the pass proposes anything else, and closes; one of which only a part stays by now is written again with
  what still goes. The answer says that the service goes;
  HQ lands no change that takes a service out of any tier by itself, save a dev service alone out of the
  AI Agent tier, and status names the person it waits for
  (`TestGroupRecipe_KSStays_AServiceThisProjectDoesNotRunStaysInEveryTier`,
  `TestGroupRecipe_KSMeant_AServiceLeavesOnlyByTheCallThatNamesIt`,
  `TestGroupRecipe_KSSilent_WithoutHQsWordNothingIsWritten`,
  `TestGroupRecipeService_KSSays_WhatGoesAndWhatStaysWithItsWhy`,
  `TestRecipeRemoval_KSWhole_EveryTierOrNone`,
  `TestGroupRecipe_KSBack_ARemovalEndsWhenTheServiceRunsAgain`,
  `TestGroupRecipe_KSPartBack_ARemovalKeepsWhatStaysByNow`,
  `TestDeleteTool_KSAnswer_SaysTheSetupKeepsTheServiceAndNamesTheCall`). A required step names the call for each part of a carried repository
  one tier on `main` holds and another lacks, and none while another of the Mate's
  recipe proposals is open. New parts are the
  pass's own: every recipe pass — each zcp start, service change, bootstrap close, adopt, develop
  start and the agent's `group-recipe` — proposes every new part `main` lacks as one change titled
  `Add <host>, <host> and <host> to the app's environments` (each part by its stage), the Mate's one recipe
  proposal; while another recipe change of the Mate is open they wait for a later pass, and a
  proposal a person closed unmerged is not proposed again until a later recipe change of the Mate
  merges. `service=` for one of them moves that change forward whole. Status says, while no change
  proposes them, a required step naming the call, and while their change is open one line naming
  it and its address; nothing once `main` carries them. HQ decides who lands the change: merging it
  creates the part in the environments made from the tiers. A one-part app's tiers carry its part,
  so nothing is said or proposed.
- Links. A part's link to another, set as a service variable of its stage (the wiring of the
  stage's environment; never in the stage setup, which production builds too), reaches the tiers
  with the Draft whose code names it (§2.8b B-11): a tier on `main` holds a runtime's values as they
  were when it was written, and a Mate gets only the values the tier holds, so every other Mate would
  run its stage without a link set after the tier landed. What no Draft carried, since `main`'s code
  named it before anyone set it, comes by the pass. Every recipe pass gives each runtime a tier
  on `main` holds built from a repository the vault values its composed entry reaches another such
  runtime of that tier by (as a host, a `${host_…}` reference or its subdomain address, read as for
  a new part's callers) and that runtime's entry on `main` lacks, where `main`'s code names the key and no
  open Draft of the Mate newly does, each wired for that tier:
  `http://apistage:8080` on the AI Agent tier, `http://api:8080` on Stage and Small Production. A
  value the entry has, or the tier's project vault on `main` sets, stays as `main` has it, so a
  link changed after it reached `main` is changed there by a person; a dev pool's own variable, a
  value reaching a managed service and a secret the tier carries no value of are no link. The
  edits go as one change titled `Link the app's parts in its environments`, the Mate's one recipe
  proposal: while another recipe change of the Mate is open, or the pass proposes new parts, they
  wait for a later pass, and a proposal a person closed unmerged is not proposed again until a
  later recipe change of the Mate merges. A value the text edit cannot write is named, tier by
  tier, in the pass's line and the commit message, for a person to add. A Shared (project) variable
  has the same way: one that a `zerops.yaml` on a repository's `main` reads as `${KEY}` and a
  tier's project on `main` does not
  declare joins that project's vault as the composer writes it, a secret as a generator or empty,
  never with the Mate's value; one nothing reads is no reason to propose. A Mate whose project lacks
  a Shared secret the AI Agent tier writes empty is told so by its own pass, a required step naming
  the call that asks the person
  (`TestGroupRecipeFollow_NPUnsetHere_AMateLackingAHandSetSecretAsksForIt`). A tier
  proposed anew for its shape leaves out the same: what `main` lacks and only a Draft, or nothing,
  names, a managed service among it (`TestGroupRecipe_DVAnew_ATierProposedAnewLeavesADraftsVariablesToIt`,
  `TestGroupRecipeFollow_DVPass_TheItselfPassLeavesADraftsVariablesToIt`). A change carrying one is titled by their
  names, `Add DIGEST_TOKEN to the app's environments` (`Add DIGEST_TOKEN and 3 more …` where all
  would make it long, `Add the variables the app reads to its environments` where every name could
  be a hostname), and retitled when it brings another; with the links' it is one proposal
  (`TestRecipeSharedTitle_NPSharedTitle_NamesTheVariablesAndNeverAService`)
  (`TestRecipeTiersLinks_NPShared_AReadSharedVariableReachesTheTiersProject`,
  `TestGroupRecipeFollow_NPSharedFollow_ASharedVariableMainReadsIsProposed`). Its merge changes only
  declarations, which HQ reports and Core lands (`zeropsio/mate-hq:spec/structure.md`, Core
  landing): every Mate gets it as the merge lands (§2.8e), an environment made from
  the tiers starts with it, and Stage and production get it with their next deploy, a production
  runtime's missing value named as a gap in its release's review (`zeropsio/mate-hq:spec/delivery.md`, own values)
  (`TestRecipeTiersLinks_NPLinks_AStagesLinkReachesEveryTierWiredForIt`,
  `TestGroupRecipeFollow_NPLinksFollow_ALinkSetAfterTheTiersLandedIsProposed`).
- Removal. `zerops_delete` deletes a service only with the person's explicit consent: a call
  whose `consent` does not name the service is refused (`CONSENT_REQUIRED`) and deletes nothing,
  so the agent asks first. With it, a stage of a pair with several leaves `Stages[]`; a pair's
  only stage stays in it. Whether a person closed its address is read before the delete, and without
  that read nothing is deleted (docs/spec-workflows.md §8 O3). The record keeps neither the deleted stage's HTTP answer nor the pair's
  verified build integration, which were true of that service alone. In a Mate
  the answer says that the app's setup keeps the service and names the call that takes it out
  (Proposal); nothing of the delete is kept.
- Managed service. One a Draft's code reads travels with that Draft (§2.8b B-11) and is no change of
  its own: the pass is silent about it, and the call below for it is refused naming the Draft
  (`TestGroupRecipeService_DVOneWay_AServiceADraftReadsIsNoChangeOfItsOwn`). One no code reads yet
  the pass names as waiting for the Draft that will, and the call is for a person who wants the
  service in the app's environments by itself
  (`TestGroupRecipeService_DVAlone_AServiceNoCodeReadsIsProposedOnlyWhenAsked`). A managed service the
  Mate's project runs, `main`'s code or tiers read and a tier on `main` lacks takes the same
  call, for any app, one part or several: `service=<host>` adds the composer's entry, that tier's
  policy applied (Small Production's HA variant where the type has one), to each tier file on
  `main` lacking it, among the services of its priority ahead of every runtime, every other line as
  `main` has it. Whether a tier lists the service is what the tier reads as YAML, and an edit that
  would read back as anything but `main` plus that service is refused. A managed
  service a tier carries and the project does not stays, until the call takes it out (Proposal). The reconcile's line names the call for
  each one, names a tier no edit can take as one to add the service to by hand, and says, as the
  proposal's answer does, that merging the change imports the service into every stage or
  production environment made from those tiers, which is why it waits for a person to merge it
  unless none is made from them. A proposal a person closed unmerged is not named again until a later recipe change of the Mate's
  merges. The change is titled `Add <host> to the app's environments`. The call for a service the
  project no longer runs, while its proposal is the open change, withdraws it under its title: the
  change is brought to `main`'s tree. A Draft carries a service tier by tier, and so takes it out of the
  service's own open proposal: a hand-over withdraws the proposal in each tier the merge of the Draft's branch
  adds the service to, whoever wrote it there (a branch HQ does not count as the Draft's adds nothing, nor
  does one that lists the service only since `main` did when it left), and keeps it, over `main` as it is now, in every other tier it still
  adds it to; only with no tier left does the proposal equal `main` and close. The answer names both. A
  tier given up does not come back by itself when the Draft closes or reads the service no more: the call for
  the service proposes it again, and leaves out each tier an open Draft still carries it in, unless `main`'s
  code reads it. A service `main`'s code or tiers read waits for no Draft, so a hand-over withdraws its proposal in
  no tier. A tier zcp cannot write anew over `main` leaves the proposal whole, the answer naming it; so
  does a proposal another hand-over moved meanwhile. Named limit: a `service=` call planned before a hand-over's
  withdrawal and pushed after it writes the withdrawn tier back; repeating the call corrects it
  (`TestDraftValues_DVProposalTier_ADraftTakesTheProposalOutOfItsOwnTiersAlone`,
  `TestDraftValues_DVProposalMain_AServiceMainReadsStaysProposedInEveryTier`,
  `TestDraftValues_DVProposalKept_ATierZcpCannotWriteAgainKeepsTheProposalWhole`,
  `TestDraftValues_DVProposalMoved_AWriteFromAnOlderHeadIsRefused`,
  `TestGroupRecipeService_DVProposalAsked_ATierADraftCarriesIsNotProposedBesideIt`,
  `TestGroupRecipeService_DVProposalAllCarried_TheRefusalNamesTheTierLeftToAPerson`).
- Tier header. Every tier says it also takes a managed service the Mate's project gained; an app
  with more than one part — parts counted per repository, so a monorepo of pool-keyed pairs is one
  app of several parts — says it also takes a part's service added or removed and a link between
  its parts a runtime lacks. A tier zcp composes
  for a Mate says zcp proposes the whole file anew while it stays exactly as written, and ends its
  header with zcp's mark. A header names no landing rule — who lands zcp's proposals is HQ's,
  and a file on main outlives it (§10.10, `TestGroupTierHeader_SaysWhatZcpProposesIntoAMarkedTier`).

zcp `TestBuildGroupRecipe_OnePart_ComposesAsBeforeStages`, `TestBuildGroupRecipe_ThreeParts_OneRuntimePerStage`,
`TestBuildGroupRecipe_PartHostnames_HeldByTheTier`, `TestBuildGroupRecipe_PoolKeyedMonorepo_PoolAndStagePerPart`,
`TestBuildGroupRecipe_Polyglot_EachRuntimeFromItsOwnPart`, `TestBuildGroupRecipe_DevOnlyUtilities_OnlyInTheAIAgentTier`, `TestTierService_AddOrRemove_OnlyThatService`,
`TestGroupRecipeService_OnePart_ProposesNoTierEdit`, `TestGroupRecipeService_AddThenRemovePart_OnlyThatService`,
`TestDeleteTool_NPStageGone_DeletingAStageOfSeveralNamesNoRecipeCall`, `TestTierService_AddInRank_ManagedFirst`,
`TestGroupRecipeService_ManagedAdded_ProposedIntoEveryTierLackingIt`,
`TestGroupRecipeService_ManagedAlreadyInATier_LeavesThatTier`,
`TestGroupRecipeService_DatabaseAndCache_EachProposedInTurn`,
`TestTierService_AddInRank_ReadsTheTierAsYAML`,
`TestGroupRecipeService_ManagedDeclined_ReminderStopsUntilALaterMerge`,
`TestGroupRecipeService_ManagedNoTierCanTakeIt_SaysToAddByHand`,
`TestGroupRecipeService_ManagedDeleted_WithdrawsItsOpenChange`.

#### 2.8a.6 Preview builds

HQ queues a Preview build for Accept or Rebuild, and only for a Mate that builds previews (§2.8e
*Who builds previews*). Accept's build is the change's one check that its previews build and serve:
nothing builds a change's previews before it, and the build runs on the change's own preview
services, never on a lease. HQ holds the build's ID, origin, pinned head, progress and per-part result.
The Mate's state HQ answers (§2.8) carries the actionable builds, each repository's `mainHead`,
`firstVersion` and `first` (who lands its first main: `coming` HQ is bringing the code in, `asked` another Mate asked
where it is kept, `unborn` a person writes it at the origin, `draft` a Draft carries it, `free` the seed may,
`there` main stands; any but `free` closes the seed, `firstCodeHold`), and each change's repositories with its head and accepted head in each, its latest
build and `previews`. A build covers one or more repositories of its change, each with its queued
head (HQ's build `repos`). zcp takes a queued build by ID, supplies, for each of the build's
repositories, its head and the current `main` the state names (the take's `repos`), and the build's
complete part set, and builds each part into the change's own preview service of it (§2.8e): a
changed part from its repository's taken head merged onto that repository's `main` (a
head with a history of its own onto `main`'s unwritten root is its own tree, as HQ lands it), a
caller from the `main` that zcp selects for it at Take. Its finish reports each of
the build's repositories with its head and, on a pass of an Accept or Rebuild, its built tree.
If a part awaits its pool or stage, zcp leaves it out before choosing callers.
If every changed part waits, zcp names the services to allow under Needs you.
A missing stage record for any other changed part still stops the build.
HQ settles an otherwise empty part set in the Take. The recipe repository `group`, which a change that adds parts
touches (§2.8b B-10), is one of the build's repositories but builds no part: the take names its head
and `main` as any repository's, and the finish reports it with its head and no built tree, so the
Accepted version freezes `group`'s head beside the code repositories' and Merge lands exactly it
(`TestPreviewFinish_RBGroup_TheRecipeRepositoryHasAHeadAndNoBuiltTree`). A code repository with no
`zerops.yaml`, on its `main` or with the change, builds no part either, and its built tree is that
merge's; a change that removes the one its `main` has does not pass
(`TestPreviewFinish_RBNoYaml_ARepositoryWithNoZeropsYamlHasABuiltTree`).
`TestPreviewTake_RBTakeRepos_EachRepositoryWithItsHeadAndMain`,
`TestPreviewRun_RBRepoSource_EachPartBuildsFromItsOwnRepositorysHeadOnItsMain`,
`TestPreviewFinish_RBFinishRepos_EachRepositoryWithItsHeadAndBuiltTree`.

The part set is `[{repo, part, setup, role, calls?, main?}]`, one entry per affected part (§2.8e *What a
change affects*): `role` `changed` for a changed part, `caller` for a caller; `repo` the part's
repository, `part` the hostname of its main's preview, `setup` the setup that stage deploys (its
recorded setup, else the one its repository's stand-up tier names; Mate's preview variant where the
stage deploys one, §10.10), and `calls` the other parts of the set it calls, absent when none: those
its values point at (§2.8e *What a change affects*;
`TestPreviewTake_RBCalls_EachPartCallsThePartsItsValuesPointAt`). For every caller, zcp sends
the selected commit in `main`, even when the build covers its repository. HQ keeps it with the part.
A Take names the mains its part set was read at: once any repository's `main` moved before the Take, the
set is read anew (B3), since main's new code can call a changed part
(`TestPreviewTake_RBNewMain_ThePartSetIsTheOneOfTheMainTheTakeNames`). HQ orders the
change's repositories by these calls, and merges them in that order
(`zeropsio/mate-hq:spec/protocol.md`, Merge). Each part is deployed with that setup from a copy of its source's
zerops.yaml that carries the change's wiring (§2.8e *Wiring*). A run creates every missing service
of its part set before it submits any part, then runs the parts side by side; no build waits for
another, and HQ holds one open build per change. HQ's rechecks after a move of `main` (an origin
`rebuild` it starts by itself, `zeropsio/mate-hq:spec/protocol.md`, Preview builds) reach the Mate as
any `build` delivery and are taken like any build. Where the application's
`afterAccept` follows `main` (`zeropsio/mate-hq:spec/follow.md`), a move of `main` rebuilds every
open accepted change built on the older `main`, on today's `main`, and Merge waits until that
Rebuild passes; by default the Preview built at Accept counts and nothing rebuilds by itself. Only a recheck a person stopped, or one
that could not start, leaves the change `main-moved` for a person to update. Each Mate takes its
rebuilds in turn.

Preview failure reasons sent to HQ redact credentials and known values of the part's and the
project's secrets from log diagnostics. When either environment read fails, the report carries the
failed phase and version status alone.

After `build_ended`, only the recorded result for that build identifies how it ended. A candidate
is the app version a run submits to a part's service, named for its build ID, `main` and head (a
caller's for its build ID and its repository's `main`). A public dynamic part's setup declares the
HTTP port its readiness check uses in its own `run.ports`; static, nginx, php-nginx and php-apache
keep the platform HTTP port their runtime provides implicitly, whether or not the setup declares a
port. Whether a candidate serves HTTP is its own prepared setup's answer, by one function
(`ops.ReviewStageSetup`), never its main's preview's: a dynamic setup serves on the port its
readiness names, else its preferred `run.ports` port with `httpSupport` (several ports included),
also where it replaces a placeholder that served nothing; a static or implicit-web setup serves on
port 80; a setup with no HTTP port (a worker, an
`exec` readiness, an `httpGet` readiness on a port no `httpSupport` declares) serves none and is
judged by its active version and running service, with no HTTP probe and no subdomain, also where
its main's preview served HTTP; a dynamic setup with no HTTP port whose pool's dev server listens
on one fails in build, naming both. zcp's own static server is no such dev server: it stays
declared after a change turns a static site into a worker. A run reads the setup before it imports
the part's preview, so its subdomain and its row in the previews' table follow the same kind. A
candidate that serves HTTP is probed on its private hostname and port (custom domains and a disabled
subdomain do not change the probe), passes on 2xx and 3xx and fails in health on 4xx and
5xx, and gets its subdomain after it passes the readiness check
(`TestReviewSetup_RBOwnSetup_EachVariantServesWhatItsOwnSetupDeclares`,
`TestPreviewStage_RBFirstSetup_FirstRealSetupIsProbedOverAPlaceholder`). Only a passing Accept records an Accepted version, keeps its refs and queues GitHub delivery.

HQ keeps one Take per build. Only an acknowledgement lets zcp use the part set it prepared.
If HQ's state shows the build taken after a lost answer, zcp resumes HQ's record with fresh bindings.
Each caller keeps its selected commit for the candidate, setup, vault inputs, probe and result.
If the part lacks a pin, the covered repository's taken `main` applies.
For an external caller without a pin, zcp looks for the candidate named for today's `main`.
If a known version cannot confirm that source, the part waits and can end unavailable.
Without a recorded Take acknowledgement, a resumed Accept leaves the dev copies in place (§8 DP-34 of docs/spec-workflows.md).

A wake is a new read of the Mate's state, or the opening of the Mate's link while zcp holds a build. The tables below are the whole model of a run. A build is one of:

| Row | Build state | Event | Next |
| --- | --- | --- | --- |
| B1 | queued in HQ's state | no other build is being taken, `main` is known, and main's previews settled for a read naming the same stage commit of every repository (§2.8e Main's preview) | taking |
| B2 | taking | HQ recorded the Take or refused it for good, or the Take's answer is lost | taken; a lost answer waits (W4) |
| B3 | taking; taken with the answer lost | the attempt ended and HQ recorded no Take of it; a `main` moved since the part set was read, HQ answered the repeated Take `main_moved`, or its state shows a Take whose answer zcp lacks | to take, on the next wake, after one minute if preparation exhausted its tries, or at once when HQ shows it taken; at once |
| B4 | building in HQ's state, no run here | zcp started, or HQ answers again | taken |
| B5 | taken | a part failed, every part passed, or a wait gave up, the read of the taken part set included | ended, with its Finish |
| B6 | taking, taken | HQ stopped, voided or expired the build | withdrawn without a Finish. The preview pass takes over after bounded cleanup (§2.8e) |

Only the scoped HQ read of the same take can authorize cancellation, including expiry with reason `no_report`.
A missing entry, a refusal or shutdown alone gives no authority. Before releasing the hold, zcp closes owned waiting uploads.
All parts share one minute for cleanup, including retries of unanswered reads of the take, service marks and versions.
Each part needs a verified service mark and can proceed while another waits.
If a build wins the race or deletion goes unanswered, direct reads decide what still runs.
zcp requests cancellation by process for pending work and by version for a running build.
Zerops can accept cancellation before the build container starts and still run the build.
Every five seconds zcp checks the same process and repeats cancellation while it remains eligible.
The active version stays. Cancellation during deploy is unverified.
The journal records each distinct observation once and reports an unknown outcome when the minute expires.
A dead worker leaves no cancellation queue. The next Accept still waits for earlier processes.

Each part of a taken build has one state. Its first is unread, also after a restart of zcp: a
resumed take uses the recorded parts, calls, mains and progress.
A take whose end is kept (W3) reads no part.
A part's service is the change's preview service of that part, found by its mark (§2.8e).

| Row | Part state | Observation | Next |
| --- | --- | --- | --- |
| P1 | unread, submitted | Zerops did not answer, the candidate neither serves nor builds, or a version or its owner is unknown | unchanged, W2 |
| P2 | unread | the change has no service of the part | to create |
| P3 | unread, submitted | direct reads prove absence or the kept upload still waits | to submit |
| P4 | unread, submitted | the candidate's build is live | building |
| P5 | unread, submitted | the candidate is the active version (an unread part's service started first where it was stopped) | probing |
| P6 | unread, submitted | the candidate failed or was cancelled | failed in that phase, the reason from the phase's owner |
| P6a | unread, submitted, building | Zerops itself failed the candidate's build: its process ended with Zerops' internal error or a 5xx code before its readiness check's time ran out (`ops.ZeropsFailed`), which P6 excludes | to submit; submitted and building through unread and W2 |
| P7 | to submit | the service's live processes ended, the service, read again and started first where it was stopped, accepted the submit; one of those processes, or the start, is past its limit | building; failed in build |
| P8 | to submit | the build request lost its answer, or Zerops answered it with an error of its own (a 5xx) | follow the kept ID, W2 while its upload waits; the same error to six requests in a row: failed, with Zerops' words; a 5xx where the setup holds more redirects than Zerops builds (`ops.TooManyRedirects`): failed at once, with that reason |
| P8a | unread, submitted, to submit | HQ definitively refuses a version instruction | unavailable for this part |
| P9 | to submit | the source cannot be built (conflict, a history that shares no commit with a `main` holding files, setup, HQ refused its fetch) | failed in build, the history's own reason (`ops.UnrelatedHistoryError`) never a wait |
| P10 | to create, to submit | the call was not asked, the source's fetch unanswered included | unread, W2, with the call's own reason: the pass's read of the previews after it does not replace it with "no preview yet" |
| P11 | building | the process ended and the service was read again; the process is past its bound | as P5 or P6, else submitted, W2; failed in its phase |
| P12 | probing | healthy through the service's private hostname, its subdomain enabled where it has an HTTP port; unhealthy, its service settled and not running, or HQ refused the source's fetch; could not be verified, the enable included and a service still settling (`CREATING`, `READY_TO_DEPLOY`, `STARTING` and the like) five minutes after its deploy ended, awaited on the project's service-stack pushes | passed; failed in health; submitted, W2 |
| P13 | to create | the import was answered, or asked with its answer lost, and a read finds the marked service | to submit |
| P14 | to create | no hostname is free (§2.8e *The name*) or Zerops refused the import | failed in deploy |

zcp submits all ready parts before following their candidate processes together. It reports each
part's progress as observed. A run imports each part at most once.
HQ keeps each part's version ID on the take. Before creating a version, zcp confirms the current map with progress.
Only direct service history and processes can establish absence. Search supplies missing names only.
Without an ID, zcp adopts a matching live or active candidate through progress.
Before creation or replacement, zcp closes a matching waiting upload that HQ has not kept.
If the build wins the deletion race, zcp names the winner with any predecessor and follows the ID that HQ keeps.
Another check's waiting upload does not prevent creation: Zerops deletes it when the new version is created.
An upload zcp did not name or unresolved ownership prevents creation.
Only proven disappearance or the newest matching process's internal failure permits replacement.
After upload, zcp names the version and its predecessor once on the outgoing step and follows HQ's winner.
An upload that HQ keeps can receive the same build request again with the pinned setup and YAML.
After each wait, zcp checks that ID again. Only the verified active ID can pass.
The probe uses the full readiness URL. Finish reports its URL without the query or fragment.
A part with no HTTP port passes on its active candidate and a running service, with no probe. A run waits for
three causes and for nothing else:

| Row | Wait | Tries | Ends |
| --- | --- | --- | --- |
| W2 | After Take, Zerops or a required preview does not answer, including during preparation | 10 s, 20 s and 40 s, then every minute up to one hour from the first wait | unavailable |
| W3 | HQ does not answer, sends incomplete JSON or requires a Mate update | 10 s, 20 s and 40 s, then every minute for five minutes, continuing every minute for required progress, the queue, built trees and Finish | An ordinary progress report stops after eight retries. Required confirmations and naming reports continue every minute until HQ answers or the run ends. A queue read or a Finish waits until HQ answers or the run ends. A tree read also ends 45 minutes after HQ last took a report of this run, or after zcp saw the result if HQ took none: unavailable, with the last cause. |
| W4 | HQ did not answer a sent Take | 10 s, 20 s and 40 s, then every minute while HQ lists the build queued on the same mains | HQ records or refuses the Take, or the run ends. A request to update the Mate permits another attempt on both the first and repeated Take. |

Each progress report carries all visible steps. A resumed worker advances above HQ's sequence even if the steps repeat.
Before naming a version, zcp confirms the preceding sequence. It repeats the same naming report until HQ answers.
An absent or invalid `kept` map grants no permission. A definitive naming refusal leaves the part unavailable.
If HQ refuses an ordinary report, returns a different sequence or gives
no answer through W3's tries, zcp logs it and continues. Until HQ records a report from this run,
zcp can continue above a higher sequence or, on a resumed take, an equal one.
If HQ denies access or says that the build, take or revision has ended or moved, the run stops without a Finish.

When the last part settles, zcp saves the result before reporting that part, reading missing trees
or sending Finish. It keeps the time and the organisation ID that HQ's Git addresses require locally.
After a restart, zcp sends the saved result for the same take even if Zerops does not answer.
A pass needs every code repository's tree first. A conflict, a refusal to serve the tree or removal
of the main's zerops.yaml makes the check unavailable. If HQ refuses the Finish itself, zcp sends
it once without the evidence. A refused pass becomes unavailable so the Mate receives no repair request.
A failed or unavailable check keeps its outcome.

The shared read (§2.8), the observer's own reads and the queue read before Take follow W3.
A build that needs a platform client waits on its own schedule at the same intervals.
Before Take, preparation keeps the eight retries of ordinary progress.
Each W2 retry reports its time and all steps, including an empty list. The last delay fits the remaining time.
Zerops' own failures allow eight separate replacement rounds at the same intervals. A round covers all parts ready for replacement.
Progress and resubmission reset neither budget. A restarted worker begins with fresh budgets.

A wait spends no try of another. Every part a run did not see failed is read again when its wait
ends.

A Zerops process a part waits on (the candidate's build, the service's start, a stop or build already
live on the service) is read by its id: at once, after a second, then after a fiftieth of the time
waited, 10 s at most; the project's pushes from Zerops only make the next read sooner. One wait
lasts at most twenty minutes, then the part waits (W2) with the process's id and age named, so HQ
hears of a long build instead of nothing. A process's limit is Zerops's own: it ends a build
pipeline an hour after it started, and zcp allows five minutes more, counted from the process's
start (its creation while queued) as Zerops records it, a fact that survives a restart of zcp: a
resumed or retried run never waits a process past it. A wait that ends reads the process once more,
so an end whose push came late is not taken for a running process. A process past its limit fails
the part in its phase with the process's id, action and age, and zcp asks Zerops to cancel it so the
service's later processes are not queued behind it.

Zerops runs a service's processes one after another, so a submit first waits the service's live
processes out, oldest first, and reads the service again (P7): a build asked while a stop ran would
start on the stopped service and never deploy. A run holds its change's previews from the preview
pass and the sweep (§2.8e) from its take to its finish, at most two hours; both decide and ask each
stop or delete under the same lock, so no stop begins after a run's read.

The finish reports each taken part and, on a pass, the built tree of each code repository.
Each part names its preview service, commit and repository's `main` once submitted, and its
public address once it serves one. The probe records the private request.
A passing Accept or Rebuild deletes the change's previews of parts it did not take.
Any outcome deletes previews that another application's change of the same number left.
After a restart, zcp does this for a kept pass before it sends the pass to HQ.
More than 6 min 10 s after zcp saw the result, or without a platform client, zcp deletes neither.
The next passing build, Merge or Drop removes untaken parts. The preview pass removes the other application's previews.
Zerops owns the active app versions. HQ owns the Preview build wire and its refusals in
`zeropsio/mate-hq:spec/changes.md` (Preview builds).

**A failed Accept.** An Accept build that fails reports each failed part's phase and reason, and
HQ tells the Mate holding the change of it once (`zeropsio/mate-hq:spec/changes.md`, Preview
builds). The change's dev copies outlast a build that did not pass (`docs/spec-workflows.md` §8 DP-34), so
the agent repairs it in its dev copy of the branch (acquiring the branch again where none is held), pushes the repair (an empty commit where the
cause lay outside the repository) and hands it over. The failure keeps the Accept, so the repair's
handover builds again without a person's press, for the same person and wish, and its pass is the
version Merge lands; the same holds for a failed Rebuild (`zeropsio/mate-hq:spec/changes.md`,
_A failed build keeps the Accept_), until the third consecutive failed build under it, after which
the change is the person's again and a repair waits for their Accept. zcp's answer to that handover
says which holds
(`TestDescribeChange_RPRepair_TheRepairsHandoverSaysItBuildsAgain`). A working
note and describe-change answer at once: zcp keeps no check of its own and waits for none.
`TestPreviewImport_RBImport_ThePreviewIsReadOnceItsImportEnded`,
`TestPreviewBuild_RBAcceptOnly_ABuildOfAnotherOriginIsNeverTaken`.

#### 2.8a.7 Shared fixtures

**One source, in zcp** (zcp produces every value): `internal/tools/testdata/mate-contract/`.

| File | Shows |
|---|---|
| `envelope.single-pair.json` | one pair: `stages[1]`, one dev server named `appdev` |
| `envelope.three-parts.json` | `appdev` + `webstage`/`apistage`/`workerstage`, three dev servers, one crashed |
| `envelope.pool-pair.json` | a pair keyed by its dev pool (`spec-workflows.md` §13 PM-10): `apppool` (a pool, no `mode`) carrying `stages[1]`, the stage `appstage`, the pool's lease in `leases[]`; the bytes zcp computes from the re-keyed pair |
| `envelope.lease-status.json` | the envelope a `zerops_lease action=status` result carries, each lease naming its group's `repo` (two repositories); `devpool-3`, read, with `activity` and `unsaved`; `stoppool-2` of a stopped pool, unverified, its `activity` only `acquiredAt` and why it was not read, no `unsaved`; the bytes the real handler renders, its read times the call's own (`TestMateContractFixtures_LeaseStatus_RenderedByTheHandler`) |
| `dev-server.one-server.json` | a Mate's `zerops_dev_server` result for one server, with its `draftUrl` and its `envelope` key; top-level `running` ≡ the reported entry's `status == "running"` (§2.8a.3) |
| `dev-server.three-servers-one-crashed.json` | the same for three servers |
| `dev-server.running-http-404.json` | a running api with no root route: `running` true from the supervisor, its probe's 404 only in `healthStatus`, `reason` and the entry's `verify` |
| `dev-server.status-starting.json` | a status of a server whose port is still awaited (`startPhase: awaiting_port`): `running` false, `reason: "starting"` with when to read it again, its `newLog` with an error line first, the entry's `status: "starting"` |
| `dev-servers.declaration.json` | the §2.8a.1 example, `admin` with `autostart: false` |
| `hq-change.receipt.json` | an HQ change record carrying the legacy receipt kept for existing readers |
| `status.runs.json` | the §1.0a status file's runs value (§2.8e): a lease's dev copy, a caller's dev copy of the same change (`change`, `role: "caller"`), a change's two preview services (one `changed`, one `caller`), a running main's preview and one zcp could not read |
| `inventory.json` | §2.8d with a lease, a worktree, a branch without a checkout and an unanswered host |

- zcp checks the fixtures against the contract and exercises the writer once a surface emits its
  shape (`docs/spec-testing-architecture.md`).
- Mate: a byte copy with `SOURCE.json`
  `{zcpCommit, files: {name: sha256}}`, refreshed only by its sync script (copies from
  `../zcp`, rewrites `SOURCE.json`). Its case recomputes every hash — a hand edit of the
  copy fails — and decodes every file through Mate's consumers (the envelope schema, the card
  payload decoder), asserting values.
- Direction: a wire change lands in zcp first with its fixtures; the Mate lane runs the sync and
  lands its decoder (field order above).


### 2.8b The birth of a pooled part (B-1…B-11)

A **pooled part** is a part whose development runs in a dev pool: the tier or the plan names its pool and its stage, paired by
name (`<part>pool`, `<part>stage`; only `workflow.ParseMateTier` reads the pairing). Its birth is zcp's (the owner's
decision: birth by commit deploy from zcp). These rows add to contract 2 without a bump: the status
file's version stays 1, and the verdict is a field an older reader ignores.

| # | The fact | Owned by |
|---|---|---|
| B-1 | **Birth by commit deploy.** zcp commit-deploys `main`'s head, as the Mate's HQ holds it when the run reads it — or, for a part a Draft adds while `main` lacks its setups, the head of that Draft's branch, as HQ answers for it, to the part's pool alone (B-10) — to every pool and stage of a pooled part that has no build, all at once: a new app version named `zcp <full commit>`, the commit's deploy source uploaded to it — the commit fetched from HQ by zcp, what its root `.deployignore` leaves out left out, as HQ's rule for a deploy source says — then build and deploy with the commit's zerops.yaml and the part's setup. A version of the same commit waiting, building, deploying or active is never built twice; one left `UPLOADING` by a cut upload is deleted by the next run and the deploy submitted again. A Zerops call answering 5xx or 429, or not at all, is tried three times, then fails with its last answer and its class. A build Zerops itself failed (`ops.ZeropsFailed`: its internal error or a 5xx code, unless the new version ran out of its readiness check's time, `ops.Unready`, which fails the row at once) is made again after 10 s, 1 min and 5 min; then its row fails saying Zerops failed it, not the code, with the process; a repeat Zerops does not answer is made again after the same three waits, counted apart. A version that went live after the stand-up read the service is kept, in the first build as in a repeated one, unless its commit is an ancestor of the stand-up's; the stand-up asks once no other build is live and again after the upload, and its summary names, for each part, the commit it read or built and the version kept (`TestStandupBuild_ZFOvertaken_TheSummaryNamesTheVersionThatStands`). No container holds a checkout for it, no lease is taken and no stage is a checkout host. A pool or stage that has a build is never written by the stand-up; its row is read from the version it runs. If the latest deploy of the stage target failed, only an explicit `zerops_standup` can repeat it. Automatic stand-ups report that failure even when older code still runs. A pool is built again from `main` by the acquire that finds its active version runs other variables than `main`'s pool setup sets (`spec-workflows.md` DP-45). After birth the stage is the part's main's preview, which the preview pass keeps on `main` (§2.8e) | zcp `ops.CommitDeploy`, the stand-up |
| B-2 | **Who runs it.** At launch and when the recipe, a code main or a stage target moves, zcp stands up pooled parts that need a build. Permission for an absent part also starts a run, even in a project without a pool. The agent's `zerops_standup` also handles classic pairs. At boot, zcp checks the tier and live services within 15 seconds. After a failed setup, zcp checks the pooled parts again, including their bearers; one that names no service stays when the tier has a classic pair. The check keeps `startedAt` and preserves failures of classic pairs, stopped services and Draft pools outside the tier. A pool zcp put to sleep is usable. The run writes rows after any imports that can change which parts wait. Only one run holds the project at a time. Both paths check what main needs (§2.8e) before the first row. If a pool or stage waits for permission, its whole pair has no row. Other pools can build and keep records of all their stages. Every stage waits. Each allowed service has its own import. A pool or stage keeps the tier's settings except `buildFromGit`, `zeropsSetup` and `startWithoutCode`. The project keeps its values, matching keys regardless of case. For a missing key the first entry in `envVariables`, `envSecrets`, then `vault` wins. A person sets an empty secret. | zcp |
| B-3 | **The application is HQ's answer.** The stand-up takes the application from HQ, never from the Mate server's state file | zcp, HQ |
| B-4 | **Bearer.** Each pool's bearer reference is written at adoption, before any deploy, by its one writer (`spec-workflows.md` DP-3), and resolves with the pool's first successful build. A pool's row is done only once it resolves; one still unresolved after the run's bounded asks is failed, naming `<pool>_LEASE_TOKEN` | zcp `ops.WritePoolBearerReference` (import, and zcp's start) |
| B-5 | **The verdict.** zcp writes it to the status file's `standup` section as `verdict`: `rows`, one per pool and stage of a pooled part — `hostname`, `kind` (`pool`, `stage`), `commit`, `state` (`building`, `done`, `failed`), `appVersionId`, `processId`, `class` (`unreachable`, `refused`, `failed`), `cause` (a sentence for the person, with version and process identifiers in their own fields) and, on a failed row, `next` (its one next step) — and the `headline`, derived from the rows alone: `failed` when any row failed, `done` when every row is done, `ready` (ready to work: every pool is done, so its leases work) when every pool is, else `building`. A row still building when the run's wait ends is failed as `unreachable`, naming the wait, and when zcp starts after the process of a run is gone, every row of it that is not final ends `failed`, `unreachable`, "zcp restarted during the stand-up": a run never ends with a row in flight. The section's `state` follows the headline: `running` while the run lives, then `done` only when the headline is `done` and no classic half failed, else `failed`, its `error` naming every row that is not done. A Zerops refusal includes each field it named and its reason. The zcp verdict can carry diagnostic evidence in `detail`. A failed build reads the version's build log. A failed deploy reads errors from the stage's runtime log during that version's pipeline. The Mate server reads the verdict as written and never derives a row or the headline itself | zcp `ops.StandupRowOf`, `mate.StandupHeadlineOf`; the Mate server reads |
| B-6 | **Where the verdict shows.** The Mate server reads the verdict from zcp's status file as written and never derives a row or the headline itself. The public `/setup.json` carries only the headline, as the stand-up step's state; the rows go only over the signed-in feed and, the failed ones, in the Mate's overview to HQ (the overview's `standUp` section, `zeropsio/mate-hq:spec/protocol.md`), which HQ gives to the people who may operate the Mate and to its operator | the Mate server |
| B-7 | **One starter.** While a verdict exists, the Mate server starts no stand-up of its own and does not hold the composer; without one, today's path applies (§10.10) | the Mate server |
| B-8 | **The action on a failed verdict.** When the headline is `failed` and no row is `building`, members who may operate the Mate get one action that starts an agent turn carrying the verdict, on the conversation's own agent; it starts at most one turn per verdict | the Mate server |
| B-9 | **Born by the plan, in one call.** `zerops_workflow action="start" workflow="bootstrap"` carries the plan, its repository and `code`, where the code comes from (`new`, or its address), and that call births the parts, completes the steps after them and ends the bootstrap (MS-ONECALL); a new app's call answers before the containers are up, with a checkout to write in (WB-EARLY, docs/spec-workflows.md §3.6). A plan names only what is open: the mode, each stage's name and whether a dependency is made or shared are filled in (MS-SHORT). A start without a plan opens nothing and answers with the call that carries it (MS-GUIDE). The same call sent again goes on where it stopped, answers the finished bootstrap without a second birth (MS-REPLAY), and takes over what an interrupted bootstrap left of the same parts (MS-TAKEOVER). `code` outside GitHub is recorded as kept in Mate, asking nobody, in place of what an earlier call said (MS-CODE), and one address comes into one repository (MS-ONEREPO); a git bundle or a zip with its .git, by its path, is that call's first history (MS-FILE); on GitHub the birth waits for the person's pick (§5.10). A part planned in a Mate is born pooled by the same run as B-1…B-8: the plan ensures the repository (one for all parts of the plan), the seed (B-10), the import and the pool pair's record, then runs the stand-up's pooled build from the plan's parts instead of the tier's. The pool is `swarm@1`, imported at the vertical scale of the project's part pool (never a Box) with the most memory, then CPU, as read by id, or at the pool template's floor where the project has none; the plan's `type` selects its dev toolchain. The plan's `stageType` selects the stage type when supplied and defaults to `type`. Each of several parts, and one beside a part the project runs, says in the plan who calls it (`publicAccess`: `subdomain` for a browser or anything outside, `none` for the other parts' servers alone and for a worker); a plan that leaves it open is refused before anything is touched (PP-WHOCALLS), because a part with an HTTP port opens by default. A part already recorded keeps its access whatever a later plan says. The message to the person names the parts nobody outside can open and offers to open them. Seed, import, stand-up and provision use that same stage type. One run per project (B-2's lock), the same verdict (B-5). While the plan's stand-up waits for builds, the call's progress and the bootstrap status name each building row's process, app version, phase and elapsed time, and its answer carries the milliseconds of each phase (repository, seed, import, the wait for new managed services, stand-up, the whole call) and each built row's queue and run as its process timed them. The bootstrap's closing answer tells the agent what the birth built where: each pool from `main` and each stage as its part's main's preview running `main`, or each pool from the head of the Draft's branch the parts ride on, the stage coming with its merge; the plan's parts are never reported as adopted services awaiting a first deploy. It words the message to the person from what the birth read of `main`: code `main` runs as it is, with each part's address, that it is on `main` and that nothing waits for approval; no address and no word that it runs where `main` holds only the template's placeholder or a stage does not run, its cause named; for code born on a Draft, that Draft's handover words it, whether or not its server read as running in that moment. The plan answer's stage row carries `serves` (`main` or `placeholder`), from which Mate's web shows the stage's address under that answer. A plan outside a Mate is unchanged | zcp, the plan route |
| B-10 | **The seed.** Only an application's first parts are seeded: where `group`'s `main` holds a tier, a new repository's parts ride on the Draft, its branch cut from HQ's empty first commit, so no other Mate, Stage or Production gets them before the merge (`TestPlanNewPart_NPEmptyApp_ANewRepositoryOfAStandingAppRidesOnTheDraft`). Else, on a `main` that is HQ's empty first commit, zcp opens the seed as the repository's first change (a commit with no parent, from the one pool template, holding exactly two files) and asks HQ to land it (`POST /api/mate/changes/:n/land`); HQ's Core lands it with no person, recorded as merged by Core with the Mate its author. zcp never pushes `main`. A repository kept on GitHub gets no seed, since HQ's Core lands no first change into a repository GitHub mirrors (`repo_mirrored`): on its empty first commit the parts ride on the Draft as on a `main` holding code without them, the Draft's branch cut from that commit, and its pull request is the setups' way to GitHub; a first push from outside that lands on `main` meanwhile leaves that Draft carrying them (`TestPlanNewPart_NPEmptyKept_AnEmptyRepositoryKeptOnGitHubCarriesThePartsOnTheDraft`); a seed change an earlier release opened there, which HQ refused, is closed first, so the Draft is a change of its own cut from that commit, never the seed's branch, which shares no history with GitHub's (`TestPlanNewPart_NPEmptyLeft_ASeedAnEarlierReleaseLeftOpenIsClosedBeforeTheDraft`). A repository with no `main` (a person made it empty) is never seeded: HQ lands a first change only onto its own empty first commit, so the plan is refused before any change is opened, naming a person as the one who writes `main`. The seed is written only onto a change opened for it: when HQ answers the open with another open change of the Mate (its default change of code), or with a seed change whose head holds other files, the plan is refused naming that change and writes nothing onto it. A plan sent again finds its own open seed change and asks on it, its head kept when it is the seed already; whatever HQ answers to the ask, zcp reads `main` again and judges it as below, closes the seed change when `main` was written by another (the seed's head not in its whole history), and a `main` still without the setups refuses the plan with HQ's reason, nothing imported. A plan sent onto a `main` holding code closes, the same way, each open seed change of the Mate in the repository that an earlier run left there (the Mate's open changes titled the seed's, as HQ's state lists them); HQ answering a close `change_not_open` (the seed landed beneath a later change, or was closed meanwhile) settles it and fails nothing. `zerops.yaml` gives each part a pool setup named after its pool (`<part>pool`: `run.ports` `previewPortBase + 1` … `previewPortBase + maxContainers` each with `httpSupport: true`, no `run.prepareCommands`, `start: zcp-devsup run`; nothing baked, each copy installs its branch's dependencies, `spec-workflows.md` DP-14) and a stage setup named after the part (`<part>`: a build command writing one page that says the part is not built yet into `.zcp/stage-placeholder`, `build.deployFiles: .zcp/stage-placeholder/~`, and `run.start: zsc noop --silent` for a runtime class that takes a start command; never the checkout, which a static or PHP stage would serve, source and all, on its public address — the part's own build is the agent's to write there). For a static or nginx dev type, both builds and the pool run use the newest concrete `nodejs` build base the catalog lists. For a php-nginx or php-apache dev type, both builds use `php@<the type's PHP version>` (the version after `@`, up to `+` if present) and the pool runs the dev type. All other dev types are used for both builds and the pool run. The stage runs the stage type from B-9. A mapped base carries the type's OS prefix. A base absent from the catalog's build or run lists refuses the plan before any change is opened or service imported, naming the part, type, field and base; a person may write main with the two setups and send the plan again. `.zcp/dev-servers.json` has `version: 1`, `previewPortBase: 4000` and a preview server for each part with a static or nginx dev type, scoped to its pool, serving the checkout with a distinct local port. Other parts start with no declared server; a lease's first `zerops_dev_server action=start` declares that server under its pool, making it the Preview server that later leases start (`spec-workflows.md` DP-22). Nothing else: no README, no `.gitignore`, no application file. A `main` holding the parts' setups is written nothing. A `main` holding code without them gets no change of its own: **the Draft that adds the parts carries them**, and zcp writes both halves, from its scratch repository (`hq.Scratch`), in the step that seeds or checks `main`; the agent never edits `group` for a new part: the calls its dev pool's setup declares reach its new stage from there (§2.8e). The Draft is the agent's current one: the branch the calling conversation's lease holds (§2.8). A conversation holding no lease (the first parts of a repository holding code have no pool to lease yet) gets a Draft of its own, never an open one of other work (`TestPlanNewPart_NPOwnDraft_ANewConversationsPartNeverJoinsAnUnrelatedDraft`): with no Draft open in the repository zcp opens naming no branch and HQ answers the Mate's default change on its `mate/<projectId>/<number>` branch (`zeropsio/mate-hq:spec/changes.md`, Opening), else zcp names a new branch, `add-<part>-<the last six of the Mate's project id>`, since on GitHub a person may keep a branch `add-<part>`, passing each name an open change of the application holds, in any repository and of any Mate (`TestPlanNewPart_NPOwnDraftName_ANameHeldElsewhereIsPassed`); the same plan sent again finds the Draft it opened, and the plan's answer names the branch for the agent's acquire. One commit on the head of that branch in the repository (cut from `main` where the repository has no such branch yet), which only moves the branch forward, appends each absent pool and stage setup, as the template composes them, to the zerops file the branch holds after every byte a person wrote, and sets `previewPortBase` in the declaration where unset, keeping its keys and servers; a branch whose head holds the setups is written nothing. Where `group`'s `main` holds a tier, the parts' tier entries, each stage typed and opened to the internet as the plan records it, go on the same branch name in the recipe repository `group`, which joins the Draft (`zeropsio/mate-hq:spec/changes.md`, Opening) before anything is pushed, never as a recipe proposal of their own (§10.10): one change spans both repositories, with one Accept and one Merge. A plan zcp refuses after it opened the change closes that change again when it holds nothing — its branch absent, or at `main`'s head; a change whose branch holds pushed work, and any change after a read or an answer that failed, stays open. A `group` with no tier on `main`, tiers that carry the parts already, or a tier the edit is refused on leaves that tier as `main` has it, and the plan's answer says why: with no tier, the Draft carries the setups alone and the recipe's first proposal composes the parts from `main` once it merges, which the Mate's own service proposes without asking each time a code repository's `main` moves while `group` has no `main` or a pool-keyed pair's stage is not in the project, and again every ten minutes while `group` has none, on a quiet Mate too, until a pass finds the proposal declined, after which only a move of a code repository's `main` asks again (`TestKeepRecipeOnCodeMain_RCCodeMain_AMoveOfACodeMainProposesTheRecipeItsPartAwaits`, `TestKeepRecipeOnCodeMain_RCDeclined_ADeclinedProposalIsNotAskedAgainOnEachWake`), a stage the project does not run yet typed as an import creates it, its bare `run.base` given the OS the platform's import names it with (`alpine/static@1.0`, `TestBuildGroupRecipe_GSUnbornType_AStageNotRunYetIsTypedAsAnImportCreatesIt`), its `run.base` and `run.os` each the nearest of its `extends` chain's (`TestSetupRunBase_GSUnbornInherit_BaseAndOSAreEachTheNearestSetupsThatNamesThem`), and opened to the internet unless the part's recorded access is none (`TestGroupRecipeStages_RCStageOpen_AStageNotRunYetOpensAsItsPartsRecordedAccess`); once `group` has a `main`, each move of a code repository's `main` also runs the stand-up (B-2), which builds a stage still without code — one whose first build failed — and says its verdict anew (`TestStandup_NPCodeTrigger_AMoveOfACodeMainRunsTheStandupOnceTheRecipeHasMain`); a move of the commit HQ names for a code repository's stage — an Update, a held stage let follow `main` again — runs it too, and the stand-up builds every stage still without code at that commit (`hq.MateRepo.Stage`): `main`'s head while it follows, the pinned commit while a person holds it, and none while it is held with nothing pinned, whose row says Update builds it; its pool builds `main` either way (`TestStandup_NPStageMove_APushAnUpdateAndFollowingAgainEachRunTheStandup`, `TestStageTarget_NPStageHeld_AStageIsBuiltAtTheCommitHQNamesForIt`); a refused tier gains them only by a recipe change of its own. The AI Agent tier, which every Mate imports a merged part's stage from (B-2), is the exception: its edit refused refuses the plan before anything is written, naming the stages a person adds there, as a part it lacks would never get a stage (`TestPlanNewPart_NPAgentRefused_AnAgentTierThatRefusesThePartsRefusesThePlan`). A Draft that adds a part is Accepted and merged either way. **A Draft that includes another open change of the Mate (`combine`, §10.10) carries its entries too**, so the change that puts a part's setups on `main` puts its tier entries there: at each hand-over zcp merges the branch in `group` of each included open change, whose code the Draft's branches hold in every repository, into the Draft's own, which joins the Draft. Both heads are the merge's parents, so HQ finds the included change landed whole; the services are merged one by one, as in the repair of a clash below, and an entry both changes wrote keeps the Draft's and is named in the answer. An included change whose code the Draft lacks somewhere keeps its entries, and the answer names those repositories. A branch that holds the entries already is written nothing, and a read, a join or a push HQ does not answer refuses the hand-over, which sent again writes the half it lacked (`TestHandoverTiers_HCIncludes_OneMergeLandsAnIncludedPartsEntries`, `TestHandoverIncludes_HCIncludeApart_EntriesStayWithAChangeTheDraftDoesNotBring`, `TestHandoverIncludes_HCIncludeOwn_TheDraftsOwnEntryStaysAndIsNamed`, `TestHandoverIncludes_HCIncludeRefused_ARefusedJoinHandsOverNothing`). **A Draft that takes a part out carries that too**: a release refuses a tier naming a setup the code it releases no longer declares (`release_setup_missing`, `zeropsio/mate-hq:spec/delivery.md`), so at each hand-over zcp compares each code repository's zerops file on the Draft's branch with `main`'s, and every service a tier on `group`'s `main` builds with a setup `main` declares and the branch drops — on the AI Agent tier with the dev pool the Mate's pool-keyed pair develops a removed stage in, or, once the agent deleted that pool, the one the tier names after the stage (`TestCarryDroppedParts_NPPoolGone_APartWhosePoolWasDeletedFirstLeavesWithItsPool`) — is removed on the Draft's branch in `group`, which joins the Draft as for new parts; a tier the edit cannot read is left and named for a person; a read HQ does not answer leaves the hand-over to go on, its answer asking for it again before the merge, and a join HQ refuses refuses it. An entry only the Draft's branch holds, its own or an included change's, goes the same way once the Draft's code does not declare its setup (`TestCarryDroppedParts_NPUndone_APartTheDraftAddedAndRemovedLeavesItsTiers`, `TestHandoverTiers_HCIncludeOut_AnIncludedPartTheDraftTakesOutIsInNoTier`). A setup `main` gained since the Draft left it is another Draft's, never taken for one this Draft drops (`TestCarryDroppedParts_NPLandedSince_APartAnotherDraftLandedMeanwhileStays`), and what an earlier hand-over took out comes back at the next once the Draft's code declares its setup again, unless a person or the agent took it out since (`TestCarryDroppedParts_NPGivenBack_APartWhoseSetupsComeBackIsInTheTiersAgain`). A Draft that drops no setup has `group` join nothing (`TestCarryDroppedParts_NPTakeOut_ADraftThatDropsAPartsSetupRemovesItsTierEntries`, `TestCarryDroppedParts_NPKeepsParts_ADraftDroppingNoSetupWritesNothing`). Each step reads what the Draft's branches hold, so the same plan sent again after a half write writes the half it lacked onto the same Draft; a part whose pool setup, which `main` lacks, another open change of the Mate in the repository carries is refused naming that change, and a join HQ answers with any change other than the Draft (closed meanwhile) is refused, the recipe change it opened closed again. A change's branch in `group` that HQ reads in conflict with `main` is zcp's to repair, never the agent's, and only when HQ tells this Mate to (HQ tells it at once when it finds the clash, nobody pressing anything): a handed-over Draft in conflict, or an Accepted version in conflict, one still on its way to GitHub or one whose Merge stopped while it clashes, with `group` its one clash, is repaired only while its side carries HQ's conflict notice (`standing.draft.notice`, `standing.change.notice`, `zeropsio/mate-hq:spec/changes.md`, Change standing; a failed Preview's notice tells no clash) and never while HQ's `next` is `wait-base` or `wait-build`, since the push would part a Draft from the change that combines it, or end a hand-over HQ refuses to take again while a build is open; and the agent's words say what the pass does from the same verdict. HQ's conflict notice is the event and the repair zcp's own: the where a turn reads, which first sees the notice, starts `zcp tier-repair` beside the turn when it holds such a change, so the notice turn's agent only ends its turn; that run reads the Mate's state afresh and repairs under the one lock the develop start's pass takes too, so a change is merged and handed over once (`TestTierRepairDue_NPAskedDue_OnlyAnAskedRecipeOnlyClashIsDue`, `TestWhere_NPAskedWhere_TheWhereSaysAnAskedRecipeRepairIsDue`, `TestTierRepair_NPRepairLock_ARepairUnderWayIsLeftToItsHolder`); a Draft or an Accepted version HQ did not tell this Mate of, and one a code repository clashes in as well, are shown clashing and left as they stand. A repair that fails reaches the person through the agent, since no HQ write lets zcp set a change's problem: zcp keeps its cause beside its state for the recipe head it failed at, and while the branch stands there the where of each later turn names that cause from the same read of the Mate's state that makes the change due, with or without a working copy on the branch, and tells the agent to tell the person in plain words; the run tries again each turn, and the repair that succeeds forgets it (`TestTierRepair_NPRepairFailed_AFailedRepairReachesTheNextWhere`, `TestWhere_NPAskedWhere_TheWhereSaysAnAskedRecipeRepairIsDue`). The Mate's pass merges `main` into the branch — `main`'s tiers with every service the change added there and without every one it removed, a person's edits kept — and pushes the merge (`TestDraftTierRepair_NPTakeOutClash_TheRepairKeepsWhatTheDraftTookOut`); every other edit of a tier the branch holds, the agent's (`group-recipe branch=`, §10.10) or the values zcp gave a part's callers, is kept too, and an entry `main` and the branch each changed or added in their own way, or one removed and the other changed, a whole tier or another file of the recipe among them, stops the repair, named with what each side holds, for a person to choose (`TestDraftTierRepair_NPOwnEdit_TheAgentsTierEditIsKept`, `TestDraftTierRepair_NPBothEdit_AnEntryBothChangedIsAPersonsChoice`, `TestDraftTierRepair_NPTierGone_ATierMainRemovedAndTheBranchEditedIsAPersonsChoice`); vault values alone that one side added to a part the other removed go with the part, whichever side removed it, since an entry does not say whether zcp or a person wrote them. The line that names the choice carries the one call that carries it out, `zerops_workflow action="group-recipe" branch= keep={"<tier>: <entry>": "<main or branch> <code>"}`, which runs the same merge with the chosen sides and hands the change over again; the code names the two versions the person was asked about, so an answer given before either side moved writes nothing and the call shows what stands now (`TestDraftTierChoice_NPChosen_ThePersonsChoiceIsMergedAndHandedOver`). A part the branch removed because its code drops the setup is asked with what keeping it costs, every release refused until the code declares the setup again (`TestDraftTierRepair_NPDropAsked_KeepingAPartWhoseSetupTheCodeDropsSaysWhatItCosts`); a tier `main` gained after the Draft began, which the plan never composed the parts for, comes over as `main` holds it, and the pass's line names it: its environments get the parts only by a recipe change of their own once the change merges. Any push ends a hand-over (`zeropsio/mate-hq:spec/changes.md`, A push ends a handover), so zcp reads the description HQ holds before it pushes and hands the change over again right after, at its heads with the repaired one and that description, stating no parts; HQ presses the kept Accept again in that write (A failed build keeps the Accept), so the change builds again, while a Draft waits for its Accept again. A newer working Draft on the branch is left for its Mate to hand over; a newer handed-over Draft whose own clash HQ has not told holds the repair back, and the agent tells the person to send it back or accept it. Where HQ refuses the hand-over, the pass's line asks the agent to hand it over again. A change with an open Acceptance or a blocked one keeps its branch (`TestDraftTierRepair_NPClash_ZcpMergesTheRecipesMainIntoTheDraft`, `TestDraftTierRepair_NPGained_ATierMainGainedIsNamed`, `TestDraftTierRepair_NPClashFrozen_AHandedOverDraftIsLeftAsHandedOver`, `TestDraftTierRepair_NPClashHandBack_AGroupOnlyClashIsRepairedAndHandedOverAgain`). A Draft closed without merging takes its new parts with it: the Mate's pass deletes, with its record, each pool whose stage does not run and whose pool setup a closed change of the Mate carries and neither `main` nor an open change does — the open changes read first, again just before deleting, and a closed change's branch only for a pool no open change carries — unless a lease holds it or the service of the pool's name is not the one its record names, or stood before the plan and is no making of zcp's, which stays and is said (docs/spec-workflows.md §8 DR-10) (`TestDroppedDraftPools_NPDropped_AClosedDraftsNewPoolIsDeleted`, `TestDroppedDraftPools_NPForeign_OnlyAPoolZcpImportedGoes`). While it is a Draft, each new part has its pool alone, imported and born from the Draft's head (B-1); no stage is imported for it. An Accept builds a part it changes whose main's preview does not run yet from the stage setup the preview's own copy runs, never from `group`'s tiers, whichever change brought the setups to `main`: the Draft that adds the pair, one that adds the pool's setup alone beside a stage setup `main` holds, as in a repository whose code came in from elsewhere (`TestPreviewTake_NPHeldStage_AStageSetupMainHoldsStandsInWhileTheDraftAddsItsPool`), and a change of a part whose setups landed before its tier entries (`TestPreviewTake_NPUnbornStage_ThePartIsBuiltFromTheSetupItsCopyRuns`), so no Accept waits for a main's preview that only its own merge brings. The part is named by the stage its plan recorded, typed by that setup's `run.base`, serving on its `run.ports` (a static, nginx, php-nginx or php-apache runtime on the platform's HTTP port 80 first, whether or not the setup declares a port), opened to the internet as its pool is; it brings its callers (§2.8e, *What a change affects*), and the build of another Draft of the repository, whose copy holds no setup of it, holds no part of it. HQ merges the code repositories first and `group` last. After the merge, HQ allows the missing pool and stage at once to the Mate whose change brought the part; every other Mate asks its person first (B-2). The next release takes the part to production (`TestPlanNewPart_NPDraft_TheSetupsGoOnTheDraftsBranch`, `TestPlanNewPart_NPNoLease_APlanWithNoLeaseGoesOnTheMatesDefaultChange`, `TestPlanNewPart_NPOldMate_BelowHQsVersionFloorIsRefusedNamingTheUpdate`, `TestPlanNewPart_NPPoolOnly_ADraftsNewPartHasItsPoolAndNoStage`, `TestPlanNewPart_NPTier_TheTierEntriesJoinTheDraftInGroup`, `TestPlanNewPart_NPUntiered_ARecipeWithNoTierLeavesTheSetupsAloneAndSaysSo`, `TestPlanNewPart_NPElsewhere_APartAnotherDraftCarriesIsRefused`, `TestPlanNewPart_NPHealed_APlanSentAgainWritesTheHalfItLacked`, `TestPlanNewPart_NPJoined_AJoinHQAnswersWithAnotherChangeIsRefused`, `TestPlanNewPart_NPAccess_AStageOpensAsThePlanOpensThePart`, `TestStandup_NPMerged_AMergeOfGroupImportsAndBuildsTheNewPartsStage`, `TestPreviewTake_NPNewPart_AcceptBuildsTheNewPartsPreviewAndItsCallers`, `TestPreviewTake_NPUnbuilt_ANewPartPointsAtNothingOutsideItsDraft`). A pool setup or `previewPortBase` a person wrote that a pool cannot run, or a file that does not parse, is refused naming each gap: zcp never rewrites it, and a repository whose state does not read is refused before anything is opened. Wherever the code is kept (in Mate: no origin, or one only followed; or on GitHub), the refusal comes once the Draft that carries the parts is open, which stays open with nothing of zcp's on it: it names that Draft's branch (the lease's, else the parts' own Draft's) for the agent's own fix of exactly what it names, which the person accepts with the Draft, never asking them to fix it on GitHub by hand or push it anywhere, and the same plan sent after the fix adds the parts on that Draft; kept on GitHub, the refusal says the Draft reaches GitHub as its pull request once accepted, whose merge is the fix there, since a person who asked Mate to build from their repository is never left to edit it by hand for what Mate can carry (owner, 2026-12-21) (`TestFixedOnDraft_PPSetupDoor_TheFixIsTheMatesDraftWhereverTheCodeIsKept`, `TestPlanNewPart_NPKeptRepair_TheFixGoesOnTheDraftWhereverTheCodeIsKept`). A pair main holds broken that such a Draft repairs is the Draft's: its Accept builds the part's preview from the Draft's head, a main whose zerops file does not parse holding no setup and a pool setup the head rewrites no pair of main's, and the Draft closed without merging takes the pool it gave birth to with it (`TestPreviewTake_NPRepairedPair_ADraftRepairingMainsPairStandsInFromItsHead`, `TestDroppedDraftPools_NPDroppedRepair_AClosedRepairDraftsPoolIsDeleted`). A repository with no `main` whose origin HQ is still bringing in is refused naming that origin, never as one a person made empty | zcp, the pool template |
| B-11 | **A Draft's variables and services.** Nothing of a Draft reaches another Mate, Stage or Production before it merges, and what its code needs travels with it. The Mate's own project holds a variable from the moment it is set, which is what the Draft's servers and its Preview run with. At each hand-over zcp composes the app's tiers from that project and writes on the Draft's own branch in `group` each value `main`'s tier lacks and the Draft newly names, on any line of a repository it touches that the same file holds neither on `main` nor where the Draft left `main` (one `main` changed since is not the Draft's, `TestDraftValues_DVBehind_ALineMainChangedSinceIsNotTheDrafts`; a constant `main` calls by that name is no reading of it, `TestDraftValues_DVLine_AConstantOfTheSameNameOnMainIsNoReadingOfIt`; one whose value the Draft takes out of a setup's `run.envVariables` while its code still names it counts as newly named, `TestDraftValues_DVMoved_AVariableTakenOutOfTheCodesSettingsTravels`): a Shared variable in the tier's project, a service's own in that service where the repository the service is built from names it (`TestDraftValues_DVRepo_AServicesVariableFollowsTheCodeOfItsOwnRepository`), a variable set on a part's dev half alone in its stage's too (an agent sets it where its code runs; the stage's own, the project's and what the Draft's zerops.yaml gives stand, and one naming a service only this Mate runs, or one `main`'s code already names, is said in the answer instead; `TestDraftValues_DVDev_AValueSetOnTheDevHalfAloneReachesEachStage`, `TestDraftValues_DVDevMain_AValueMainNamesAndTheDevHalfAloneHoldsIsSaid`), wired for each tier as *Links* says, a value naming a part another open Draft adds with the name that part gets there (`TestBuildGroupRecipe_GSDraftPart_AValueNamingAPartOfAnotherDraftReadsRightInEveryTier`), a secret as a generator or empty, never with its value; one a person was asked for and has not saved yet travels empty too (`TestDraftValues_DVAsked_AValueAPersonHasNotSavedYetTravelsUnset`), until the person declines it, which the Mate's server tells zcp (docs/mate-contract.md, The value asks; `TestDraftValues_DVDeclinedTold_ATellAloneTakesTheValueFromTheDraft`), or the agent takes the ask back (`TestDraftValues_DVDeclined_AValueAPersonDeclinedLeavesTheDraftOnceDeleted`); a declined value the Draft's code still names is named in the answer; a pass by itself proposes no asked value. A managed service travels the same way: each tier lacking one that the Draft's zerops.yaml newly reads (`${<service>_…}`, or its address in a variable, as in `cache:6379`; a package or an image of that name in a command is none), or that a value it brings reads either way, gets the composer's entry for it, that tier's policy applied (§2.8a.5, *Managed service*). A service this Mate builds from a public repository joins each tier alike when a value the Draft brings there names it, by its hostname alone too, so an environment gets it with its address or neither (`TestDraftValues_DVUtilityStage_AnImageProxyTravelsWithItsAddressAsADatabase`). Small Production is built from this app's own code only, so it gets neither and its header asks for the value, and a mail catcher joins the AI Agent tier alone, which the description says: ``Gives every other Mate of the app `mailpit` to run when it merges; Stage and Production do not get it.`` (`TestDraftValues_DVUtility_AMailCatcherTravelsWithItsAddressToANewMate`, `TestDraftValues_DVUtilityTheirs_AMailCatcherAddedToStageByHandStays`) `group` then joins the Draft as for new parts, the commit's `Zcp-Carries:` trailer lists what zcp wrote (`-` for nothing; every commit zcp writes to a Draft's tiers bears it, since its author is the agent's too), and the Draft's description says ``Brings `KEY` to the app's environments when it merges.``, for a service ``Brings the service `cache`, with `KEY`, to …`` Each hand-over writes them anew from `main`: one the Draft no longer names leaves the branch and the description, a person's own edits of the tiers there stay: in each tier an entry the Draft brings belongs to whoever changed it last on the branch, so a value a person or the agent wrote there, before or after zcp brought its key, stays as written while the Draft names it, whether the Mate still holds the variable or not, and a value or a service they took out stays out, which the answer names (`TestDraftValues_DVKept_AValueAPersonChangedOnTheBranchStays`, `TestDraftValues_DVTheirs_ATierAPersonWroteOrTookOutOfStaysTheirs`), a key or a service `main` came to hold meanwhile is `main`'s, so of two Drafts that bring the same service the first to merge brings it and the other then brings none, and a Draft that names none has `group` join nothing. A Draft on another open Draft's Accepted version brings the same way from `main`, on a branch cut from `group`'s own `main`, only what its own code adds: nothing the Draft under it names or already brings (`TestDraftValues_DVStacked_ADraftOnAnotherBringsItsOwnVariablesAlone`, `TestDraftValues_DVStackedService_AServiceTheOtherBringsIsNotBroughtTwice`); a variable of a part only that Draft adds waits for its merge, which the answer says (`TestDraftValues_DVStackedPart_AVariableOfAPartTheOtherAddsIsSaidToWait`). A Draft closed unmerged leaves none of these, its branch being all there was; what it did to the Mate's one development database stays, where an acquire tells the agent to delete only the rows its tests wrote, by their ids, once the project runs a PostgreSQL or MariaDB (LA-OWNROWS). A read or a push that failed leaves the hand-over to go on, its answer asking for it again before the merge; a join HQ refuses refuses it. A key set or asked for here that neither the Draft nor `main` names is named in the answer and stays in the Mate; one a framework reads by its name alone is named in a comment of the zerops.yaml to travel. What nothing brings is said in the answer too: a Shared value the tiers lack that `main` names in its code alone, and a value set by hand on one service, which no tier carries, with the ask that gets it into Stage and Production after the merge, where neither holds it yet (`TestDraftValues_DVLeft_WhatNoTierBringsIsSaidAtTheHandOver`). The merge gives them out, in HQ's order: the code repositories, `group` last, then Stage's services and variables before its deploy and a release's before production's; every other Mate adds them before it deploys the merged `main` (§2.8e). A Merge whose `group` did not land is not finished: HQ holds every deploy of it until Merge again lands the rest. No card asks a person for a value of Stage or Production that an open Draft's merge brings, and no required step names it: both come with that merge. A Draft brings a value when it adds a line naming it, or takes its value out of the `run.envVariables` of the setup a service is built from while its code still names it (that service's alone, and the project's), and `main`'s tier does not hold it; a constant of that name on `main` changes nothing, while a key `main` itself reads from its environment, or names in a way zcp cannot tell, is `main`'s and is asked for (`TestAppPropose_DVSecret_ADraftsSecretIsAskedForAfterTheMerge`, `TestGroupRecipe_DVToSet_APersonIsAskedForMainsValuesAlone`) (`TestDraftValues_DVCarry_ADraftsVariablesTravelWithItAndNowhereElse`, `TestDraftValues_DVService_AManagedServiceTravelsWithTheDraftThatReadsIt`, `TestDraftValues_DVServiceAddress_AServiceReadByItsAddressTravelsAlike`). A `RUNTIME_KEY` in the build section of a zerops.yaml, as a build reads its service's own `KEY`, names `KEY`; elsewhere it is a variable of its own (`TestDraftValues_DVLifted_AVariableOnlyTheBuildReadsTravelsWithTheDraft`) | zcp `draftValues`, HQ's merge |

Before any commit deploy the stand-up checks that `main` holds each pooled part's pool setup with the one setup check
(`ops.CheckPoolSetups` over `main`'s zerops.yaml and `.zcp/dev-servers.json`, read from HQ); a miss fails the part's
unbuilt rows `refused` with the check's words, and a pool or stage that has a build is never checked.

### 2.8c Where the work stands — `zcp where`

| ID | Contract |
|---|---|
| W-1 | `zcp where` accepts repeatable `--lease <alias>` and `--json` and runs inside the project's zcp container, with or without a Mate. With `--json`, success exits 0 with the last stdout line `{"where":"<text>","readAt":"<RFC 3339 UTC>","tookMs":<n>}`; a failure before any fact is read exits 1 with `{"error":"<words>"}`. Without it, success prints the text alone; failure exits 1 with the error on stderr. Unknown aliases mark no copy. Repeating an alias has the effect of naming it once. |
| W-2 | The first line is `Where the work stands, read by zcp at <readAt>. A tool result you received after that is newer.` A project with no working copy, stage or change, no part yet, follows it with one line: there is no dev copy, what the person asks for is built on Zerops, and one start with its plan makes its part and dev copy (B-9). Working copies follow. Named leases come first by alias, each marked `(this conversation's)` and naming its task if the Mate bound one (§2.8), followed by other leases by alias and non-pool dev halves by hostname. Each line names its part, branch, unsaved work (of the files only that copy holds and git ignores the first three by name and, once the change is accepted or merged, how to free the copy of them), change, the edit's next step and change labels, and each dev server with its status and URL. Stages follow by hostname with their part and active version name verbatim, or `runs no deployed version`; then open changes whose branch no copy holds, with the step to acquire a lease or use the classic dev half; then branches waiting to open past HQ's open limit (§10.10), each with its title and the calls that open it or let it go. A classic copy is `occupied by <branch>: ask the person` if dirty, if main has unpushed commits, or if another branch with commits origin's main lacks is known not handed over; checkout is offered only when the copy is clean and either handed over, on main with nothing unpushed, or on another branch whose head origin's main holds. Unread facts say `not read` with why. The answer is at most 1024 UTF-8 bytes. The header stays. Unnamed lines drop from the end first, then named lines are shortened to keep each alias, marker and task when they fit. Server lists keep the servers that fit in order followed by `+N more (zcp status)` when there is room. If even the named headings exceed the bound, the last of those lines drop. The last line counts any omitted lines as `<n> more lines: zerops_workflow action="status" lists them.` |
| W-3 | Reads are read-only: no container is started, nothing is acquired, released or deployed, and zcp state is not written, except the seen marks of W-7 and the one exception of B-10: a where that sees HQ's conflict notice about a recipe-only clash starts `zcp tier-repair` beside it, which merges, pushes and hands over under its own lock and appends to `tier-repair.log`. |
| W-4 | Reads share a 3 s deadline and are not retried, except the project's services when Zerops did not answer (WG-UNREAD). A failed or unanswered fact says `not read` and why; other facts remain in the answer. In a Mate, a branch's pushed head in a repository HQ holds is asked of HQ itself with the project key, never through the copy. A copy whose pool is stopped or starting is not asked: its line says `asleep` or `starting`, in a Mate with what reads it again, and its open change is still read from HQ by the lease's branch. A copy with another branch checked out than its lease's names both and each way on. |
| W-5 | At the start of each run that sends a message, never for a maintenance run or slash command, the Mate server asks once and waits at most 5 s. It passes one `--lease <alias>` per bound lease, or no lease flags for an unbound conversation. `where` with zero or one lease is available from zcp 9.275.0. Multiple flags require the first release with repeatable `--lease`. It places `where` verbatim between `<zerops-where>` and `</zerops-where>` in front of the run's message and never parses it. Empty text, an error, exit 2, a missing zcp or no answer in time adds nothing and the run starts. |
| W-6 | Nothing in zcp calls `where`; tool answers, envelopes, AGENTS.md blocks, atoms and status text are unchanged. |
| W-7 | An event of a dev server of this run's leases or of a dev service no lease stands for, which the agent did not cause and would not otherwise see, follows the answer as one line, said once: a server that ended unexpectedly (its exit code or signal, or that the out-of-memory killer killed it: a SIGKILL while the oom_kill count of the nearest `memory.events` up from the supervisor's cgroup rose; whether the supervisor started it again, the logs call), the service's out-of-memory restart of its servers, and a preview page whose X-Frame-Options or CSP frame-ancestors leaves one of Mate's frame origins out (what it sends, that page's path quoted as the request sent it, escaped and cut to 120 characters, never the whole server, and the preview-pane playbook). At most three lines an answer; events older than 24 h are not said; the said events' keys are kept in `dev-server-notices.json` in zcp's state dir, and a file that cannot be written says nothing. |

### 2.8d Copies and branches — `zcp inventory`

Contract 2 adds the `inventory` capability to the JSON from `zcp mate status`, including `--local`.
The Mate server calls `zcp inventory --json` only when that capability is listed.

The last stdout line on exit 0 is `{readAt, hosts: [{host, answered}], lines: [line]}`.
`readAt` is the start of the read in RFC 3339 UTC. A Mate with no repository has empty `hosts`
and `lines`. A host that did not answer has `answered: false` and contributes no lines. The
reader can retain its previous lines for those hosts. A place that is parked, or whose pool is
stopped, is such a host. If no host could be observed, zcp exits 1 with `{"error":"<words>"}`,
which name each host and why it gave nothing.

A line is `{repo, host, branch, head, kind, alias?, path?, unsaved, unpushed, address?}`.
`repo` is the repository's name in the application, and `host` is the service hostname or
lease alias. `head` is the checkout or branch tip, empty for an unborn checkout. A detached
checkout names `HEAD` as its branch.

- `lease` is the working checkout of a pool place and carries `alias`.
- `worktree` is any other checkout and carries its Git-side `path`.
- `branch` is a local branch without a checkout whose tip reaches a commit outside the
  repository's main history. Main itself has no branch-only line.

The inventory uses Git content proof to omit clean work already on main, including by squash.
A held lease keeps its line, with `unpushed: 0`: HQ answers only for the branches the lines name,
and a lease on a finished branch is released on that answer. HQ's projection leaves the line out
at the settled head, and the web shows none without an unsaved file or an unpushed commit.
An open Draft that provably contains a piece's work replaces its independent line. A checkout
with later work keeps its line. A crew worktree represents its clean backing copy when it
contains that copy's head. HQ's work projection filters the lines the inventory reports at
the exact head of a merged or closed change. A line at that head with unsaved files stays in
the projection with `unpushed: 0`.
zcp asks HQ for `inventoryBranches` (the Mate's state, §2.8) to decide whether to delete an
unused ref or release a lease. A merged or closed answer applies only to the exact head it
names. Lease release also checks the checkout and its unsaved work. An explicit `unknown`
allows ref cleanup when Git proves every patch landed. An open answer or a missing entry
keeps the branch and its leases. The recent changes provide merge commits for the patch
proof. See [HQ's inventory protocol](https://github.com/zeropsio/mate-hq/blob/main/spec/protocol.md#inventory).

`unsaved` counts files with uncommitted changes. `unpushed` counts commits absent from every
cached HQ Git branch, whatever the checkout's own branch is called: work pushed under another name
is in Git. A copy whose commits are covered by Git content proof reports `unpushed: 0`. `address`
is present only for a copy with a running dev server at that address. zcp reports Git and dev
server facts. The Mate server owns any association with its work.

The read shares the 3 s deadline of W-4 across all hosts and makes no retries. It neither fetches
nor starts a container, acquires or releases a place, writes state or takes a lease lock.

### 2.8e Previews — main's and each accepted change's

In a Mate every part has a **main's preview**, its stage half, which runs only its repository's
`main`, and every accepted change has **its previews**: a runtime service of the change's own for
each part it affects, running the change's accepted version (a caller: `main`) and reaching every
other part at its main's preview. Both are built by Zerops's pipeline with the setup the stage
deploys, as Stage and Production build the same code; only the values that point at parts differ
(*Wiring*). No preview ever reaches another change's preview. HQ's state says what
should exist (each open change's `previews`, `zeropsio/mate-hq:spec/protocol.md`, Preview builds);
zcp alone creates, deploys, stops, starts and deletes these services and reports what runs (*The
runs value*); the Mate's clients draw what HQ keeps of that report. A person opens a change's dev
copy before Accept and its preview after, never both (HQ's `open`).

**Main's preview.** zcp commit-deploys each stage half with the commit HQ's state names for it
(`repos[].stageHead`): the repository's `main` while the Mate's main's preview follows main, the
Mate's default; the commit a person last brought it to (Update) while the Mate holds it; null while
it holds it with no commit pinned, or while a change has landed in some of its repositories and not in all (`repos[].landing`, which is how zcp tells the two apart: the person
merges that change again first, since HQ refuses an Update until then), when zcp leaves the
born stage as it runs. A repository named without
`stageHead` follows `repos[].mainHead`. A `merged` delivery carries the Mate's
`stageHead` with the moved `main` (one naming none follows: the moved `main`), and a `stage` delivery `{repo, stageHead}` moves it alone
(a person held, followed or updated it); zcp patches its read with both (`docs/mate-contract.md`).
zcp lists `stage-hold`, as it leaves a held stage as it runs (*Who builds previews*). It deploys at the part's birth (§2.8b B-1) with
`main` and, beside the preview passes, for the newest read whose stage commit the stage runs no version of. Each move of a main calls for the AI Agent tier from HQ because a Merge can deliver the code before the recipe.
Before applying any tier values or deploying main, each pass and each recipe stand-up compares the tier with the whole live project.
A missing pool or stage of a pooled pair counts even while the Mate holds its stage.
Otherwise a missing managed service or public utility counts only when a stage lacks code or runs another commit
than its repository's stage target. A partial list or an unknown running commit leaves the question open.

HQ owns permission for each missing hostname at the tier's recipe commit (`docs/mate-contract.md`).
While any answer waits, main's preview keeps its last version, no stage restarts and Preview builds can proceed.
The gate and the stand-up record in `hq/awaited-services.json` which hostnames wait for permission (`waiting`) and which are
being created (`creating`). Only the preview pass removes the file, once HQ took the report that nothing is missing.
A change of service names during the wait calls for a fresh comparison. A service made by hand counts like any other.
An allowed creation takes the project's missing variables first, then managed services and public utilities, then parts.
A definite failure goes to HQ with the ask id and Zerops' words. A lost answer calls for a fresh list.
During birth, the birth supplies managed services and utilities. Without an answer from HQ, main waits.
Once clear, the pass adds missing project and service variables before deploying main.
It clears the asks at HQ after the deploys end. A running stage that gained one and has no deploy coming is restarted once, also
when zcp ended before that (`preview-gained/` in its state directory, a file per service); one gained while a pass
looks at the stage or restarts it is restarted for by the same pass
(`TestPreviewPass_MRValuesDuring_AStageThatGainsOneDuringThePassKeepsItsRestart`); a
pool never is (`TestPreviewPass_MRValues_MainsVariablesAreThereBeforeMainsCode`). A key the service still holds from the version it runs,
as `main` moved it from `zerops.yaml` to the tier, is written once `main`'s deploy took it away, with one restart
(`TestPreviewPass_MRValuesMoved_AVariableMainMovedToTheRecipeIsThereOnceMainRuns`), or once `main` failed there, as it does where it
needs the variable to become ready, with `main` built once more over it
(`TestPreviewPass_MRValuesFailed_MainThatFailedWithoutTheMovedVariableIsBuiltOnceMoreWithIt`),
by the next try when a write's answer was lost (`TestPreviewPass_MRValuesAgain_AMovedVariableWhoseWriteWasLostIsTriedAgain`), and nowhere once
`main` holds the tier no more (`TestPreviewPass_MRValuesGone_AVariableOfATierTakenAwayIsWrittenNowhere`). The deploy is B-1's: a version named `zcp <full
commit>`, built again only after a failure, once the stage gained a variable since, or once `main` moved back to it from a commit zcp
deployed after it (a force-push on GitHub); a version a person put in its place stays (MR-MAINS). Each such deploy that goes active runs PA-1's deploy hook on the
stage (`docs/spec-workflows.md` §8 O3), so its subdomain is switched on once where its public-access
intent allows and a person opens `main` at its address; so does a pass that finds a stage already
running `main` with no address, so a stage the stand-up made without one gets it without waiting
for `main` to move. Once is zcp's own record (the stage's `subdomainEnabledByZcpAt`): Zerops keeps
about a day of a subdomain's switches, so one zcp switched on that is off while its version has an
HTTP port, with no switch in that history, is never switched on again: a person closed it. Zerops itself switches
the subdomain off when a version with no HTTP port goes live. The record is of the service that ran
then: a stage deleted and made again under its name is switched on like a new one, unless a person
closed the one before (MR-MADEAGAIN). After a version with no port zcp drops the record and keeps the
intent, so the next `main` with a port gets its address (MR-FIRSTPORT). A person's switch-off runs a
`stack.disableSubdomainAccess` process and Zerops's own does not, so the newest request to
switch the subdomain, however it ended, says whether a person closed it. A person who switches a closed or planned-private subdomain on
opens it again: zcp reads it on, with no newer request to switch it off. A request alone never opens
it, since closing a subdomain that is already off starts no process. zcp also records what it
observes before each deploy, since that history is short: a person's close stays closed through a `main` without a port, and an address a person
opened again comes back after one. A person's close made while zcp switches the subdomain on wins: zcp
switches it off again (MR-CLOSEWINS), also when the zcp that switched it on ended before that (MR-CLOSEKEPT). A commit whose deploy failed on the stage is left failed until `main`
moves or the agent's `zerops_standup` builds it again (B-1), and a part whose setups `main` does not hold yet stays as its birth left it. Nothing else
deploys a stage half in a Mate: a Preview build writes only its change's own services, and the
agent's tools refuse a stage half as a deploy target (`docs/spec-workflows.md` §8 DP-8).
A stage with no code yet is a run of the runs value only while its first version builds
(`building`) or after it failed (`failed`), with no address and no commit (MR-UNBORN). After a
merge, what the change ran on keeps answering until main's preview runs it: the change's dev copies
(`docs/spec-workflows.md` §8 DP-34) and its previews (MR-MERGEDKEEP), all together, stay while
HQ's state names it merged less than 30 minutes ago and some repository of the change whose stage
HQ names a commit has no main's preview running, or asleep, at that commit, or that cannot be read (MR-MERGEDUNREAD). No read of HQ's marks
that moment, so each publish of the runs value, by any writer, that moves a main's preview hands
the dev git observer and the preview pass their last read again (MR-MAINMOVED, MR-AGAIN), and so does one wake
just past the earliest bound (MR-MERGEDBOUND), so a main that failed or never came frees them then.

**The containers note.** One comment line above a setup in zerops.yaml says in how many containers
its part may run: `# containers: several`, or `# containers: one, because <what people would
notice with two>`. It is a claim about the code, so it lives with the code, and the agent keeps it true.
The note nearest above `- setup:` in its comment block holds, blank lines aside. A reason goes on over the
comment lines below it until its sentence ends. A setup without a note takes the one of the setup it
extends, of several the last that has one. Every reader reads the cases of
`internal/ops/testdata/setup_containers.json` the same way (SC-READ); HQ's reader takes a copy of that table.
Before each build zcp sets the containers from the file of the commit it builds (SC-HOLD):

| Note | A change's preview | A part's main's preview |
|---|---|---|
| `several` | two | left as it is scaled |
| `one` | one | held at one |
| none | one | left as it is scaled |

Two containers is where an app that keeps something in memory shows it while the person tries the
change. A main's preview held at one stays at one after its note turns to `several`, until somebody
scales it. A scaling that fails is logged and the build goes on. The seed gives every part `several` (SC-SEED);
code that a person brought gets no note at its birth, since nobody has read it for this. The note is written with the code
and never costs a change of its own. It is spoken of before the code is written: by an acquire (SC-ASK), and by the early answer of a new app's start (WB-EARLY), whose checkout is written in before any acquire:

| The part's note on main | What they say |
|---|---|
| none | write it in the same commit if this change writes the first build or changes the program; leave it out of a change of texts or styles, of a clash with main, and where the code does not tell |
| `several` | what no copy may keep to itself; code a person brought that does is not reworked, the line becomes `one` |
| `one` | the line becomes `several` with the change that removes its reason |
| any, on a part that serves static files | nothing |

What an app shares through its database has one list, `topology.SharedRows`, that the acquire and the plan of a new app both say;
an app that needs no database takes a Valkey for it. In a Mate the plan of a new app says what two containers need (BG-CONTAINERS), and outside a Mate nothing asks for the note, as nothing reads it there.
A hand-over does not ask for a missing note, since that would cost a second hand-over. It refuses a change that loses the note of a part that runs a program, or that puts a setup in one container without a
reason. A setup the change turns to one is said in the agent's reply and by one line of the change's
description (SC-HANDOVER, SC-DESCRIPTION). The hand-over whose build takes the seed's placeholder's place is refused where its parts leave that part out (SC-FIRSTBUILD). A base that does not read compares nothing (SC-HANDOVERUNREAD). The reason is a Mate's text, so every surface shows it as text.

**No build before Accept.** A Draft ends with a commit and a handover; the build runs once, at
Accept (§2.8a.6), and the repository's tests in its CI on the pull request (§2.8a *Tests*).
`zerops_deploy` takes no `check`: its schema refuses the parameter as one that does
not exist (MD-CHECKGONE). A service an earlier zcp left for a check of its own carries
`ZCP_STAGE_CHECK=<lease alias>` on a hostname ending in `chk`; each preview pass starts deleting
every one, whichever lease it names, waits for none and passes by one already being deleted
(MR-CHECKLEFT). The Mate's AGENTS.md bounds the agent's own check to one run of about 30 s and never
the repository's gate, a suite, a build or a deploy (TP-DRAFTCOPY, TP-HANDOVER).

**What a change affects.** A change touches every part of each of its repositories (HQ's change
`repos`; a build's `repos` while a repository of the change has merged): each stage the Mate's pairs
of those repositories record — a part the change adds among them, by the stage its plan recorded
beside its pool (§2.8b B-10) — and none another open Draft adds. Its **changed parts** are the parts its Mate stated at its latest
handover (HQ's selection, `zeropsio/mate-hq:spec/changes.md`, Preview builds), or every part it
touches if the selection is absent or names only merged repositories. An empty selection names no parts. The build always includes each part the change adds; a part whose pool runs and whose stage
does not (another Draft's new part, or one merged and waiting for its stand-up) points at nothing
outside its own Draft: a build leaves it out and names it in one line, unless the change changes it,
which builds it from the setup its copy runs (§2.8b B-10), while a build HQ already took keeps every
part it recorded; a Draft not yet handed over reads them as the parts whose pools the branch's group
leases for the agent (`docs/spec-workflows.md` §8 DP-17).

A part's **values** are the `run.envVariables` and `build.envVariables` of each setup its services
deploy (its pool setup and its stage setup, in the zerops.yaml of the commit its copy runs: the
change's head in a repository the change touches, its repository's `main` otherwise) and its own
vault values: the service variables of its main's preview and of its pool as the vault holds them
(§5.8) — of a main's preview that comes with the merge, the ones its entry in the change's Mate tier
gives it, never Stage's or Production's, where the recipe repository has one
(`TestPreviewTake_NPBornValues_AStandInHasTheVariablesItsMergeGivesIt`) — never a project variable or a system variable. A value **points at** a part when, whole or
as one item of a comma-separated list, it is the hostname of the part's main's preview; holds that
hostname as the host of a URL's authority, after `://` and after any user-info (`user:pw@`) — a
URL's user name, an e-mail address and a package scope (`@appstage/ui`) are no host; is `<host>:<port>` with no scheme; is a reference
`${<host>_hostname}` or `${<host>_zeropsSubdomain}` to that service (a reference to any other key, a
secret or a port, points at nothing and makes no part affected); or is the part's public address, written out (`https://<host>-<subdomain host>-<port>.` and the
project's domain, the label the project's `zeropsSubdomainHost`) or in the
`https://<host>-${zeropsSubdomainHost}-<port>.` form, no `-<port>` for port 80, a path or query
after it kept — `<host>` throughout the hostname of the part's main's preview. A value that names a
part only inside code is not read, so a link written only there links nothing.

A change's **affected parts** are its changed parts and every part of the application one of whose
values points at a part already affected, repeated until no part joins: in any repository, touched
or not, and a link back (an origin or CORS list naming a part) counts like any other, since it is a
value pointing at that part. An affected part the change does not change is a **caller**: it runs
its repository's `main` in the change's previews and `main`'s files in the Draft's dev copies
(*Callers' dev copies*). One function (`ops.AffectedParts`) answers the set for a Draft and for its
builds alike, from the same values; a Draft's set is computed at each acquire, relayed push and
handover of its branch (`docs/spec-workflows.md` §8 DP-44), a build's at its take. A named limit: an
edit of a vault value does not recompute a live Draft's set; its next acquire, push or handover does,
and no machinery watches the vault for it; its `calls` are, for each affected part, the parts of the set its
values point at, which order the change's runs (*The runs value*) and its repositories at Merge.
Every part outside the set is shared: the change reaches it at its main's preview.
`TestPreviewParts_RBTouches_EveryPartOfEachRepositoryOfTheBuild`,
`TestPointsAt_AFForms_EachFormOfAValueNamesItsPart`,
`TestPointsAt_AFHostPort_AHostAndPortWithNoSchemeNamesItsPart`,
`TestPointsAt_AFReference_OnlyAHostnameOrSubdomainReferencePoints`,
`TestAffectedParts_AFClosure_APartPointingAtTheSetJoinsUntilNoneDoes`,
`TestAffectedParts_AFAnyRepository_ACallerOfATouchedRepositoryJoinsAsACaller`,
`TestAffectedParts_AFBackLink_AnOriginListNamingAPartLinksTheListsPart`,
`TestAffectedParts_AFStated_OnlyTheStatedPartsAreChanged`.

**Callers' dev copies.** A Draft runs whole, as its previews will: zcp leases each of its callers
on the Draft's branch beside the parts the agent leased, running `main`'s files and wired to the
Draft's copies, so a person opening the Draft through a caller (an api change through its app)
reaches the Draft's code (`docs/spec-workflows.md` §8 DP-44). These copies end with the
change's others once its Accept passes (DP-34).

**The name.** A change's preview service of a part is named `<part>c<number>`: `<part>` the hostname
of the part's main's preview without a trailing `stage` (`apistage` → `api`), `<number>` the
change's number (`apic15`): a number names one change in its application, whatever repository it
touches, and part hostnames are unique in the Mate's project, so the name names one change once. A Zerops hostname is 1 to 25 characters of `a-z0-9`, so `<part>` is cut
from its end until the name fits. A name a service of the project already holds is taken: zcp tries
`<part>c<number>x2` through `<part>c<number>x9` in turn, cutting `<part>` until each fits, and
imports under the first free one; with all nine taken the part fails in `deploy`, naming the
hostname. zcp chooses and imports names one at a time. The name is chosen once, at creation; zcp
finds a preview service by its mark, never by its name.

**The mark.** Every preview service carries `ZCP_PREVIEW`, a service variable set in the import that
creates it: compact JSON `{"number":…,"part":…,"role":…,"app":…}` naming the
change (its number, which names it in its application, HQ's protocol, Changes), the part (the hostname of its main's preview) and the role
(`changed` or `caller`), and the change's application, which a mark an earlier zcp wrote lacks: that one is
taken as the Mate's present application's, and the build whose candidate becomes the preview's active version writes the
application into it in place, the mark's one change (`TestPreviewBuild_RBNAMED_TheBuildNamesItsApplicationInAnUnmarkedPreview`). A `ZCP_*` name is hidden from every vault (C-15). A service whose
`ZCP_PREVIEW` does not decode is no preview: zcp neither reports nor touches it.

**The service.** zcp imports it with the type of the part's main's preview, as many containers as its setup's note says (*The containers note*), its mark,
its part's own vault values, those the change's merge brings it by the AI Agent tier on the change's branch and the part, the project and the setup lack, a secret drawn anew as a reference to the pool's
(`TestPreviewVault_RBPool_AValueTheMergeBringsReachesThePreview`), and, for a setup with an HTTP port, `enableSubdomainAccess`, unless the part is closed to the internet (its main's preview has intent `none` and does not read on): its preview has no address either, and `zerops_subdomain` on the part switches its standing previews with it, also while its stage waits for its Draft's merge (`TestPreviewProbe_RBClosedBuild_AClosedPartsPreviewHasNoAddress`, `TestSubdomainTool_RBClosedFollows_ASwitchReachesTheChangesPreviews`, `TestSubdomainTool_RBClosedUnborn_AStageThatComesWithTheMergeIsSwitched`, `TestPartClosed_RBClosedReopened_AMainsPreviewSwitchedOnInZeropsIsOpen`); nothing
else is set on it. The vault values are the service variables of the part's main's preview as the
vault holds them, each wired (*Wiring*) — a value the platform withholds from zcp's key (a project-scoped key
reads every sensitive value masked, `docs/spec-zerops-env-lifecycle.md` §7) goes in as a sensitive reference
`${<part>_<KEY>}` to main's preview's, which the preview shares — except a `ZCP_*` name, a system variable and a key the
deployed setup's `run.envVariables` also names, which the setup's value beats and Zerops refuses
beside it. Every build of the preview, not only the one that imports it, applies them again through
the one wiring function before its deploy, so a vault edit reaches the change's previews at their
next build (`TestPreviewImport_RBVault_ThePartsOwnValuesReachItsPreviewWired`,
`TestPreviewBuild_RBVaultAgain_EachBuildAppliesTheVaultsValuesAgain`). A variable Zerops refuses to delete there is a failed
first build's `run.envVariables`: it stays and the next build brings its own
(`TestApplyPreviewVault_PWFailedRow_KeepsWhatZeropsRefusesToDelete`). Shared
storage is mounted by the part's own `run.initCommands` (`zsc shared-storage mount`): an import's
`mount:` is refused. The import's `enableSubdomainAccess` only creates the subdomain's variable;
zcp enables the subdomain after the service's first deploy, before which Zerops refuses it
(`serviceStackIsReadyToDeploy`). zcp probes the service through its private hostname, never its
public address. Its address is its zerops.app subdomain on the port its readiness check uses,
written as §10.10 writes a tier's address (`https://<hostname>-${zeropsSubdomainHost}-<port>.`
and the project's domain, no `-<port>` for port 80), so it is known before the service exists. A
part with no HTTP port has no subdomain and no address. (Read live:
`zcli push --setup <name>` deploys a named setup into a differently named service; a stopped
service answers 502, and after a start the subdomain answers on its first request.)

**Wiring.** Each place a part runs in has one **table**: for each part it holds there, its hostname
there, its public address there (none for a part with no HTTP port) and its ports there: for each HTTP
port of the part's stage setup, the port that answers it in that place. A Draft's lease answers it on
its declared Preview server's port (DP-22), which may differ from the stage's, and its table takes the
stage's ports from the setup in the branch's checkout beside those main's preview serves: before a
part's first merge main's preview is a placeholder without one (WR-FIRSTDRAFT); a preview and a group
environment run the stage setup, so their ports are the stage's. A Draft's holds each part the
branch's group leases: the lease's container hostname and its preview URL (`docs/spec-workflows.md`
§8 DP-31). A change's previews' holds each affected part: its preview service (*The name*) and that
service's address (*The service*). Main's previews hold every part as itself, so nothing moves
there. A group environment's holds each part under the tier's name for it, with its address there
(§10.10, *What a tier carries*). One function (`wiring.Names.Wire`, package `internal/ops/wiring`, since `ops/bundle` cannot import `ops`) applies a place's table to every value a
copy of a part gets there and rewrites each value that points at a part the table holds, in the form
it was written: a hostname, the host of a URL's authority (after `://` and any user-info: never a
user name, an e-mail address or a package scope), or the host of `<host>:<port>`, to the table's
hostname; a public address
to the table's address, its path or query kept; an item of a list alone. A port written beside the
host (`http://apistage:8080`, `apistage:8080`) that is one of the part's stage HTTP ports becomes the
table's port for it; any other port is kept. A value pointing at a part
the table does not hold keeps its value and reaches that part's main's preview. In a copy beside main's
previews (a Draft, a change's previews) only addresses move: a reference `${<host>_hostname}` is written as the table's hostname
itself (the copy's service may start after its caller's, and a reference whose service appears after a
container started stays literal in what already runs, *spec-zerops-env-lifecycle.md*), a reference `${<host>_zeropsSubdomain}` is written as the table's address itself
(the copy's own subdomain variable exists only after its first deploy, while a sibling's build may
bake the value in before), and one to any other key
(`${apistage_API_TOKEN}`, a port) moves nothing and keeps reading main's preview's value, whose
secret the copy shares. A group environment is a project of its own, so there every reference to a
part moves. In a Draft, where a
container has no service of its own to reference, a moved reference is written as the value it
resolves to. A Draft's wired values reach its dev servers as its leases' overlays (DP-22); its
pool's image is rebuilt only to `main`'s setup (DP-45), never to the Draft's. A part's preview is deployed from a copy of its source's zerops.yaml
whose deployed setup carries its `run.envVariables` and `build.envVariables` wired, and Zerops's
pipeline builds it, so an address a build bakes in is the preview's; its vault values are wired at
each of its builds (*The service*). The copy lives for the deploy alone; zcp writes nothing into any
repository. A stage has its own variables, not its pool's. While the project does not run it yet (a part a
change adds, or every part of a first import, whose recipe repository is still empty), no service holds
them, so the calls its pool's setup declares are its calls: zcp gives them to its Preview, writes
them into the entries it composes, each wired to its place, and imports a stage with them where `main`
already holds the parts' setups and runs at once, with no Draft and no recipe before it
(`TestPooledPlan_PPMainCalls_AStageBuiltFromMainIsBornWithItsCalls`,
`TestStageCalls_SCCalls_AStageIsBornWithTheCallsItsPoolDeclares`,
`TestPreviewVault_NPBornCalls_AStandInHasTheCallsItsPoolDeclares`,
`TestGroupRecipeInputs_RCStageCalls_AStageNotRunYetIsBornWithItsCalls`). Once it runs, a hand-over whose pool
calls a part nothing on its stage names is refused with the variable to set there (HC-CALLER,
EP-UNBORN), and so is one whose
stage has the variable and builds without it (HC-BUILDREADS). A stage that is not there yet and comes with
the Draft this one starts on, or with `main` before the recipe's `main` has its entry, is created without a call this
Draft adds, so that hand-over waits until the stage runs. A stage that ran before the part it
calls was planned gets the call with that plan: once the new part stands, zcp stores the variables the
caller's pool setup points at it with on the caller's stage and builds the commit it runs again, and the
plan's answer says so (PP-LATER-CALLS). A project's variable that points at a part
is main's in every service of the project, so a Preview gets it as a variable of its own, wired
(NP-BORN-CALLS). A build container has a project's variable by its plain name and a service's own only as
`RUNTIME_<name>`, so a Preview whose build does not declare that name has the wired value written into its
`build.envVariables` (WR-BUILDSHARED). No table reaches an
address written in the code, so a hand-over whose code holds one of this project's is refused too
(HC-CODEADDRESS). A value in a setup's `run.envVariables` beats a service variable of the same key, and
Zerops refuses the same key on the service, so the setup's values ride the copy, never the service.
`TestWire_WRForms_EachFormMovesToTheTablesPlace`, `TestWire_WROtherKey_AReferenceToAnyOtherKeyMovesNothing`,
`TestWire_WREnvironment_AGroupTierMovesEveryReference`, `TestWire_WRBuildList_APreviewBuildsWithItsWiredBuildValues`,
`TestWire_WRUnheld_APartTheTableLacksKeepsItsValue`,
`TestWire_WRPort_AStagePortBesideTheHostBecomesTheCopysPort`.

**Lifecycle.** Each preview service has one state, keyed by its mark. A run of a Preview build
(§2.8a.6), the preview pass and the sweep (*Sleep and wake*) are its only writers; a read of Zerops
observes it.

| Row | State | Event | Next | Writer |
| --- | --- | --- | --- | --- |
| L1 | none | a taken build's part has no service of its change | `building`: imported with its mark | the build run (P2, P13) |
| L2 | `running`, `waking`, `asleep`, `failed` | a taken build of its change takes its part | `building`: started where stopped, then deployed | the build run (P3, P7) |
| L3 | `building` | its candidate is active, its subdomain enabled where it has an HTTP port, and the private probe healthy | `running` | the build run (P12) |
| L4 | `building` | its candidate or its probe failed | `failed` | the build run (P6, P12) |
| L5 | `building` | HQ withdrew the build, or the run ended unavailable | as a read of Zerops shows it, handed to the preview pass | the build run (B6, W2, W3) |
| L6 | `running`, `failed` | the preview pass reads `previews: "stop"` for its change | `asleep`: stopped | the preview pass |
| L7 | any but `building` | the preview pass reads its change merged or closed, or not among the Mate's changes, or reads the Mate in another application than its mark names | gone: deleted | the preview pass |
| L8 | `running`, `waking`, `asleep`, `failed` | a build of its change passed without taking its part, or a build of its number ended in another application than its mark names | gone: deleted | the build run |
| L9 | any but `building` | a read of Zerops shows it stopped, being started (a start process runs on it), active, its newest version failed or cancelled, or missing, or cannot read it | `asleep`, `waking`, `running`, `failed`, gone, or `unknown` | the read |
| L10 | `running`, `failed` | the sweep finds its change unused for an hour (*Sleep and wake*) | `asleep`: stopped, with every service of its change | the sweep |
| L11 | `asleep` | the preview pass works a `wake` of its change while HQ's state lists the change open with `previews: "run"` | `waking`: started, with every service of its change | the preview pass |

**The preview pass.** On every read of the Mate's state its zcp service makes and HQ answers (§2.8:
at the service's start, on each delivery the state file names), zcp makes the
project match it in one pass: each main's preview runs its repository's `main` (*Main's preview*);
each marked service whose change the state lists merged or closed, or does not list at all though it
read every repository's changes whole (the state lists every open change of the Mate's), is deleted;
one whose mark names another application than the state does is deleted, whatever change here has its number, unless a build at work holds that number, whose end deletes it;
one whose change is open with `previews: "stop"` is stopped where it runs; one whose change is open
with `previews: "run"` is left as it is, and woken where the state file names a `wake` of it the
pass has not worked (*Sleep and wake*); and the dev copies of an ended change are released through
the unforced branch guard (`docs/spec-workflows.md` §8 DP-34). The pass passes by a service a build
run holds; a run that ends without a pass hands its services to the pass that follows its end. A
pass deletes, stops and wakes nothing on a read HQ did not answer, and deletes nothing while a
repository's changes could not be read whole. Its stops, deletes and wakes come first, then what runs is written.
Main's previews are brought to `main` beside the passes, for the newest read not yet brought, so no
read's stops, deletes and wakes wait for a stage's deploy: a merged change's previews go at its
`change-ended` while the stage still builds the merge. It runs on no clock but one: only the service's start
and a delivery trigger it (§0 rule 4), and what Zerops or HQ did not answer about main's previews is
asked again after 10 s, 20 s and 40 s, then every minute for five minutes
(`TestPreviewPass_MRAskAgain_AnUnansweredPassIsAskedAgainAndThenEnds`). A main
Zerops itself fails is built again for at most 30 minutes in one read and nine times in all; one whose
build did not pass its readiness check is ended at once. Either then waits for main's next commit or
`zerops_standup`, and Preview builds go on (`TestPreviewPass_ZFMainEnds_AFailedMainHoldsNoPreviewForHours`). A preview
HQ's state wants and Zerops no longer holds has no run; the next build of its change makes it again.

**Whose a preview is.** zcp opens to the internet, publishes and wakes only a preview proven the
application's that HQ places the Mate in: its mark names that application, or names none (a zcp before
the mark carried one wrote it) and zcp's ledger kept that application's change of its number before the
preview's active version was made. An unmarked one not proven so stays as it is until its change's next
build that succeeds marks it. While HQ does not say which application that is, zcp opens no preview, publishes none the
stored value lacks and adds no address to one it holds
(`TestPreviewOwn_MROWN_APreviewIsOpenedShownAndWokenForItsOwnApplicationAlone`).

A zcp restart never builds `main` twice: a pass that finds a build of `main` running on a main's
preview (one a stopped zcp started) starts no deploy and waits for that build as for its own, and an
upload a stop cut before its build request is deleted and sent again.
A read's main's previews are settled once the deploys started or found running for it ended, however long Zerops
says they run (`TestPreviewPass_MRFollow_ABuildOfMainIsFollowedToItsEndHoweverLong`), and nothing about them is
unanswered, or the last ask was not answered either, which zcp says in its log. A
Preview build is taken only after main's previews settled for a read naming the same stage commit of every
repository (§2.8a.6 B1): after a `merged`, main's previews run the moved `main` before any build,
rechecks included, reaches them, and the build waits queued at HQ until then.

**Sleep and wake.** The unit is the change: every preview service of a change, its callers and parts
with no HTTP port included, sleeps and wakes with the others. Sleeping is a stop, which keeps each
service's build, subdomain and address; a request to an asleep preview gets Zerops's 502 page and
wakes nothing.

- **The sweep.** While the Mate's zcp service runs and the state file carries `wake` (the key, empty
  or not: the Mate's server can then relay a wake, §2.8), it sweeps at every :00 and :30 UTC, the
  one clock §0 rule 4 admits: the first sweep is the first of them at least five minutes after the
  service starts, past its boot's lease mounts (`zcp init`'s dev-pool leases step, which takes no
  pool lock), so a restart skips at most one of them; the same sweep judges dev pools while the
  file carries `turn` (§2.8f). A sweep judges each change from facts that outlive zcp's service,
  never from its own memory, so a restart of zcp neither delays nor hastens a sleep. It reads the Mate's state from HQ, the project's
  processes and the project's own L7 balancer access log through the Zerops API: the log backend the
  project's log access opens, with `tags=zl7nginx_access`, `from=` an hour before the sweep, newest
  first, at most 1000 lines. A line reads `… "<request>" <status> <bytes> "<referer>" "<user
  agent>" "<host>" …`; a preview service `<hostname>` is requested when a line names in quotes a
  host whose first label is `<hostname>-`, the project's `zeropsSubdomainHost` and an optional
  `-<port>`. A line counts only as someone's use: something was served (its status is below 500; a
  502 is a stopped or broken service) and its user agent names no crawler or link-preview fetcher
  (a bot, crawler or spider, Meta's and Facebook's fetchers), compared case-insensitively. A change is *quiet since* the latest
  of: the newest line naming any of its running preview services; the end of the newest Zerops
  process on any of them (a build's deploy, a wake's start); and, when the log read returns its 1000
  lines, its oldest line, before which any host may have been requested. It is *held* while a build
  of the change is queued or building (HQ's `previewBuilds`), a build's run holds its previews
  (§2.8a.6) or a Zerops process runs on any of its preview services. The sweep stops, in parallel, every running preview service of each change not
  held and quiet since an hour or more before the sweep, and writes what runs. If zcp cannot identify previews
  or read their builds from HQ, all previews stay up. Pools still get their own verdicts.
  If the project service, process or access log read fails, everything stays up. (Read live: `from` is honoured and `since`
  ignored; lines arrive within seconds; a request to a stopped service is logged with its host and
  502; the project's process list, `GET /project/{id}/process`, names
  finished processes too, newest first, each with its `finished` time; a line carries the status
  and user agent where the format above puts them.)
- **Waking.** Only a press wakes previews: the next build of the change (L2 starts a stopped
  service before it deploys), and a person opening an asleep preview through Mate, which HQ delivers
  to the change's Mate as `wake` (HQ's protocol, *Deliveries and link values*). The server names it
  in the state file (§2.8) and the preview pass works it once (L11): it starts every stopped preview
  service of the change, all at once, writes what runs as soon as the starts are asked (each
  `waking`), and writes it again when they end. A wake wakes what the change's `open` is: its
  previews while the read lists the change open with `previews: "run"`, its Draft's dev pools
  (§2.8f) and standalone dev services while it lists it with `previews: "stop"`; a wake of a change the read does not list open
  is worked as nothing. A wake never wakes both: the change's dev copies end once its Accept's Preview answers
  (`docs/spec-workflows.md` §8 DP-34). A wake is a standing fact in the state file:
  every read carries the file's `wake` list as it stood before HQ was asked, and every `wake`
  delivery asks one whole read (the deliveries of one moment share it), so a read older than the
  wake, or one patched with a stale or absent previews word, never works it; an unreadable file
  asks nothing. The pass is the one owner: it keeps the wakes it worked in
  `.zcp/state/preview-wakes.json` (the latest 64), works each wake of a read not recorded worked,
  and writes one journal line per wake naming the change: started, or not started with its reason
  (the change unread, a start refused or its Zerops process failed, by id, a Draft's leases unread
  or its pool not woken). A preview still stopping is started once its stop ended, waited out for at
  most two minutes; past them the wake is not started. A wake that started or found nothing to start is worked; one not started
  stays unworked and the next read's pass tries it again, at most three passes in all. A reload or
  restart of zcp neither works a worked wake again nor misses a press the server acknowledged
  meanwhile: the start's read carries it. A state directory with no record takes its first read's
  wakes as worked. A Draft's wake on a pool already running restores each of the Draft's leases on
  it that is not mounted or whose supervisor is down. On each of the Draft's leases on a pool
  that woke, a supervisor listing `copy-processes` has the servers its copy state is read from
  started when a stop left them all stopped (its preview server; with none and no ported server, its
  declared processes that start by themselves, else all), so the press leaves no copy asleep; a
  start that fails leaves the wake not started. A standalone dev service whose checkout holds the
  Draft has the same servers of its own started; one whose dev servers cannot be read leaves the wake
  not started (`TestPreviewPass_MRWakeDev_ADraftsWakeStartsItsStandaloneDevServer`). A pool's wake for any other use starts no server a
  stop left stopped, and an older supervisor's copy is left as it is. HQ has no channel to show a wake's outcome
  to the person yet.

**Only zcp writes them.** A marked service and a stage half belong to the preview machinery alone.
Every other reader of the project's services in zcp passes a marked service by — the envelope,
bootstrap and adopt discovery, the stand-up, `zcp where`, the recipe pass (MB-44, MB-45) and every
tier it composes — so it is never a pair, a part or a tier's service. Every agent tool that writes a
service (deploy, start, stop, restart, scale, delete, its variables, its subdomain) refuses a marked
service, naming it a change's preview that zcp keeps; in a Mate `zerops_deploy` also refuses a stage
half as its target (DP-8). Reading one (its logs, its build log, `zerops_check_log`) stays open to
the agent.

**Which Mate HQ serves.** HQ serves changes, builds, wakes and stage holds to a Mate whose server
reports a version at HQ's floor or a newer one, and decides nothing on the previews and changes
protocols below (`zeropsio/mate-hq:spec/mate-link.md`, The version floor). A Mate below it is refused
each change route, reading and opening included, `409 conflict/mate_needs_update`; zcp answers its
opens with that reason and the update that ends it, and writes nothing
(`TestPlanNewPart_NPOldMate_BelowHQsVersionFloorIsRefusedNamingTheUpdate`). zcp's own floor
(`MinimumMateVersion`, MD-10) is no older than HQ's.

**Who builds previews.** zcp lists `previews` in the `capabilities` of `zcp mate status --json`
(`--local` included) when it builds previews as this section says; it then keeps no stage lock and
builds nothing onto a stage half, and no other Preview build path exists. Beside it zcp lists
`previews-wake`, as it sweeps and wakes previews as *Sleep and wake* says; `pools-sleep`, as it
puts its dev pools to sleep and wakes them as §2.8f says; `previews-handover`, as it ends a Draft by
a handover alone (*Handover*); and `stage-hold`, as it deploys to each main's preview the commit HQ
names for it (*Main's preview*). The Mate server reports what its zcp lists as
`identity.previews.protocol` in its overview, the step of the ladder these five make, and sends its
overview's identity again when that changes; the Mate's clients offer a wake by it, and HQ decides
nothing on it. zcp lists every capability the ladder of a server at its own Mate floor counts
(`TestMateStatus_GLLadder_ListsEveryCapabilityTheFloorsLadderCounts`). The server always writes
`wake` and `turn` into its state file; one that writes no `wake` key leaves its previews unswept,
so no preview sleeps that nobody could wake, and one that writes no `turn` leaves the pools unswept.

**Who reads a change across repositories.** zcp names a change by its application's number alone (HQ's
change routes, the mark, the runs value and the state file's `wake`). It lists `change-repos` in the
same `capabilities`, as it reads a change as touching several repositories: the change's `repos` with
a head and an accepted head in each, a revision's `heads`, a build's `repos` in its take and finish,
the part set's `calls`, and an opening that joins its branch's change
(`zeropsio/mate-hq:spec/protocol.md`, Changes); `change-next`, as it reads HQ's next move on a change
(`next`) and plans and words a recipe change by it; and `change-new-parts`, as it carries a Draft's
new parts, and the removal of the parts a Draft takes out, into `group` on the Draft's branch (§2.8b
B-10). The Mate server reports them as `identity.changes.protocol`, on which HQ decides nothing
(`TestMateStatus_GLChangeRepos_AdvertisesChangeRepos`,
`TestMateStatus_GLNewParts_ListsChangeNewPartsBesideChangeNext`).

**The runs value.** zcp composes the status file's `runs` (§1.0a): what runs for the Mate's
application in its project, whole, one entry per run; the Mate server sends it to HQ unchanged as
its `runs` up value (HQ's protocol, *Runs*). A run is `{slot, repo, part, setup?, host, branch?, change?,
role?, commit, failedCommit?, awaits?, address?, state, serviceId?, appVersionId?, acquiredAt?, listeners?,
pages?, pagesAt?}`:

| Field | Value |
| --- | --- |
| `slot` | `dev` (a copy of §1.0a holding a branch other than `main`), `preview` (a change's preview service) or `main` (a part's main's preview) |
| `repo` | the part's repository, by its name in HQ |
| `part` | the hostname of the part's main's preview |
| `setup` | the part's `zeropsSetup` (its stage's, for a `dev` run): what a Try item names beside `repo` (§2.8g); absent when the pair records none |
| `host` | the lease alias or dev service hostname (`dev`), the preview service's hostname (`preview`), the stage's hostname (`main`) |
| `awaits` | Every `main` run lists the sorted hostnames, at most 50, that await the person's permission because one missing service holds the whole Mate's main. A change to this list alone publishes the runs again. Other runs and a main that waits for nothing omit it. |
| `branch` | `dev` only: the copy's branch |
| `change` | `preview`: the change's number from its mark; `dev`: on a caller's copy (`docs/spec-workflows.md` §8 DP-44), the number of the change its branch's group serves (zcp's change ledger, DP-33), absent while the branch has none |
| `role` | `preview`: `changed` or `caller` from its mark; `dev`: `caller` on a caller's copy, absent on any other |
| `commit` | the full commit it runs: a copy's checkout head; for a preview or a stage, the commit its active version was deployed from (a changed part: the build's head; a caller: its repository's `main`; a stage: `main`); a stage deployed from a checkout, whose version is named `main <7 hex>`, the commit HQ names of its repository's `main` that begins so; `null` when zcp cannot tell |
| `failedCommit` | `main` only, while its `state` is `failed`: the full commit its newest version, which failed or was cancelled, was built from (a `zcp <full commit>` version, §2.8b B-1, or `main <7 hex>` as in `commit`); absent when zcp cannot tell. `commit` stays the active version's, which still serves |
| `address` | its public HTTPS address: a copy's dev address (`draftUrl`) while its dev server runs, and the one it last served while its pool is stopped or starting (§2.8f); a preview's or stage's zerops.app subdomain on its HTTP port while that subdomain is enabled, whatever the service's state, except a preview never deployed |
| `state` | `building`, `waking`, `running`, `asleep`, `failed` or `unknown` |
| `serviceId` | the Zerops service it runs on: the pool's or dev service's (`dev`), the preview's, the stage's; absent while unread |
| `appVersionId` | `preview` and `main`: the service's active version |
| `acquiredAt` | `dev` on a lease: the acquisition the run belongs to |
| `listeners` | where it listens, `[{server?, port, state}]`: a copy's dev servers with a port, each by its own status (`running`, `starting` as `building`, `stopped` as `asleep`, `crashed` as `failed`) and never more awake than the run; a preview's or stage's HTTP ports in the run's state. Absent while unread |
| `pages` | the service's pages (§2.8g `Project`): `dev` from its copy's checkout, `undescribed` when it has no page file and `unknown` when the file is unread; `preview` and `main` as the deploy source of its active version states them, which zcp records at each deploy it makes (`version-pages.json`); a version it holds none of or whose commit it cannot tell is `unknown` on `main` and absent on a `preview` (MR-VERSIONPAGES) |
| `pagesAt` | with described pages: `{commit, dirty?}`: the checkout they were read at, or the run's `commit` for a `preview` and `main` |

No new field carries an address. The value is bounded to 48 KiB encoded, so the Mate server's
64 KiB frame holds it with its envelope: past the bound, pages are given up largest first, each to
`unknown` with no `pagesAt`; identities, states and listeners are never dropped (MR-BOUND).

A copy's `state` follows its copy state (§1.0a): `starting` is `building`, `parked` and `stopped`
are `asleep`, the others keep their name; a lease whose pool is stopped is `asleep`, one whose
pool starts `waking` and one whose pool stops `unknown`, whatever its copy state and each with the
address its preview server last served (§2.8f), until the copy itself is heard again (MR-REPLAY). A preview's follows its lifecycle;
gone and none leave the value. A main's preview is `building` while a deploy of it runs, `waking`
while it starts, `asleep` while it is stopped, `failed` while its newest deploy failed or was cancelled,
`running` while Zerops says its service runs, scaling included, and a version of it went live, and
`unknown` otherwise (MR-PROVED): what Zerops' words say is one table, `internal/platform/service_runs.go`,
which HQ and the Mate's web hold too, the three compared by the same recorded cases (SS-RUNS). A
preview never deployed has no address. A read that fails takes back no
fact the value holds: when Zerops does not answer (asked again once after 10 s when its answer is
transient), each preview and main's preview keeps its run as the value holds it (of the same service
and acquisition, MR-SAMERUN), and a copy it holds
`asleep`, `waking` or `unknown` its state and address; a service whose versions are unread keeps the value's
`failed`; an enabled subdomain whose address is unread keeps the value's address. A
launch's first value holds nothing of the previous launch's value: what that read cannot tell is
`unknown`, with no address, no commit and no `failedCommit`. Runs are grouped by `slot` and then by the change they
serve (a preview by its `change`; a copy by the change its branch's group serves in zcp's change
ledger, `docs/spec-workflows.md` §8 DP-33, else by `repo` and `branch`; a main's preview by `repo`).
In a change's group its **entry parts** come first: each run that serves HTTP (its stage setup's
answer, `ops.ReviewStageSetup`, §2.8a.6) and that no other run of the change calls (*What a change
affects*: a preview by its build's set, a Draft's copy by the set its Draft last computed); then the rest, a part before every part it calls, else by `host`. So a change's first run
with an address is the app an api change is reached through, never the api behind it; a change none
of whose affected parts serves HTTP (a worker alone) has none. zcp reads no front door: HQ puts the
application's front door first in the change's `open`, so a two-way pair (a storefront and its api
naming each other), which has no entry part, opens there (`zeropsio/mate-hq:spec/mate-link.md`,
Runs). Main's previews are the Mate's, never a change's
(`TestRunsValue_ENEntry_AChangesEntryPartsComeFirst`,
`TestRunsValue_ENNoEntry_PartsAllPointedAtKeepTheCallsThenHostOrder`,
`TestRunsValue_ENGroup_ACallersCopyGroupsWithItsChangeAcrossRepositories`,
`TestRunsValue_ENDraft_ADraftsCopiesOrderByTheCallsItsLeasesKeep`). The key is additive to the status file
and needs no version gate; a Mate server that does not know a state (`waking`, before previews
protocol 2) keeps the value it holds until zcp writes one without it.

### 2.8f Dev pools — sleep and wake

A dev pool's containers hold the Mate's Drafts and its warm spare, and live until their branch is
released, so a pool sleeps like a change's previews: stopped when nobody used it for an hour, woken
by a press.

- **The unit.** The whole pool service sleeps and wakes, by a service stop and start (`PUT
  /service-stack/{id}/stop` and `/start`), never one container: a container the orchestrator starts
  again stays off the pool's public routes until the pool's containers change, and every orchestrator
  stop or removal stalls all the pool's routes for seconds (`docs/spec-workflows.md` §8 DP-28). A
  service stop and start keeps each container's id, number, hostname, lease, `/var/www` and `$HOME`
  (DP-10) and routes every slot again at once. Read live: a stop takes 8.4–8.6 s and
  its service reads `STOPPING` for up to half a minute after, a start 6.4–8.5 s; while stopped the
  orchestrator does not answer, ssh finds no host and every slot answers 502; a lease's uncommitted
  files and `$HOME` survive; a container never reset runs `run.start` again, so its supervisor and
  dev servers answer at the start's end, and a reset one runs no supervisor (DP-13) until zcp starts
  it, whose dev servers then answer within 4 s.
- **The sweep.** The preview sweep (§2.8e *Sleep and wake*), at every :00 and :30 UTC, also judges
  each pool of the Mate's parts (the pools its pairs record) while the state file carries `turn`, from facts that outlive zcp's
  service. A running pool is *quiet since* the latest of: the newest line naming it (a host whose
  first label is `<pool>-`, the project's `zeropsSubdomainHost` and an optional `-<port>`, read as a
  preview's and counted only when it is someone's use), or the oldest line of a log read cut at its 1000 lines; its use mark (*Use*); the
  turn's `at`; and the end of the newest Zerops process on it (a wake's start). It is *held* while
  `turn.running` is true or a Zerops process runs on it. A pool not held and quiet since an hour or
  more before the sweep sleeps: under its pool lock zcp reads its use mark again (a use within the
  hour keeps it up), unmounts each of its leases (a stopped container's mount hangs whatever reads
  it; one that will not unmount keeps the pool up), stops the service and records each of its copies
  `parked` (§1.0a) once the pool reads stopped, else `unknown`; a refused stop, or one that ends failed or canceled, mounts them again; a stop
  not seen to end mounts them again only when the process, read once more, reads failed or canceled. If the state file lacks
  `turn` or zcp cannot read the pairs, all pools stay up. An unreadable use mark holds only its pool.
  A pool just woken is quiet since its wake: the wake marks it used and its start is a process. A running pool of the project that no pair records
  as a part's dev pool is never judged. Each sweep logs one line per running pool: that it sleeps,
  or why it stays up (what holds it, or its latest use and which fact that is), or that it is not
  judged; a sweep that judges nothing (no platform client, a file with neither `wake` nor `turn`,
  a failed read) says so once.
- **Cut.** zcp's exit (an update replaces its process) may cut a sleep at any step, and nothing
  waits for it: each step is picked up after the next start. A lease unmounted on a pool still
  running is mounted again by the lease restore (`zcp init`'s step, which a committed zcp update
  also runs) or by its next use, and until then its directory refuses the agent's writes:
  `/var/www/<alias>` belongs to root and the group `zcpmount` (`0575`), which only the mount's own unit runs in, so it
  stays closed while sshfs connects or restarts, and that unit clears the dead mount a killed sshfs leaves; a pool whose stop went out reads stopped, and the copy observer's read at the
  service's start records each of its copies `parked`; the next sweep judges every pool the cut one
  did not reach.
- **At boot.** A lease whose pool's service is stopped is not mounted and is said to sleep with its
  pool, never as a failure: the next call that reaches it wakes the pool and mounts it. The
  service's status, read by id in the lease check the boot already asks, is the one source; zcp
  keeps no record of its own that a pool sleeps.
- **Use.** In a Mate every zcp call that reaches a pool's leases marks the pool used, then wakes it
  where it is stopped or starting and waits for it. On a pool that runs, a call that works in a
  lease's container first mounts that lease back where it is not mounted, and a turn starting every
  lease of the Mate's pools; neither starts a container or a dev server, and a mount that fails
  refuses the call. A release or a park mounts nothing back. The calls are every `zerops_lease` action that names a pool, a
  lease or a branch (status only reads, DP-25), the same verbs run as `zcp lease`, `zerops_dev_server`,
  `zerops_deploy`, `zerops_verify` and `zerops_mount` on a lease and `zcp git <alias>`.
  The mark is the modification time of `<state dir>/pools/<pool>.used`, which outlives zcp's
  service. The release zcp makes itself once HQ settles a branch (`docs/spec-workflows.md` §8
  DP-34) is nobody's use: it neither marks nor wakes, and while one of the group's pools sleeps it
  waits for that pool's next acquire, which wakes it and settles before it reserves.
- **Waking.** Only a press wakes a pool: a use; a turn starting (a replacement of the state file whose
  `turn.running` is true where the one before was not, or whose `at` moved while true), which wakes
  every stopped pool of the Mate's parts; and a person opening a Draft whose `open` is its dev copy,
  which HQ delivers as `wake` (HQ's protocol, *Preview builds*): the preview pass works a wake of a
  change the read lists open with `previews: "stop"` by waking each stopped pool holding a lease of
  the Draft's lease group — every lease of the application on the change's branch
  (`docs/spec-workflows.md` §8 DP-17) — once, as it works a preview's (L11). Waking starts the service once it reads
  `STOPPED` (none while a start already runs on it), waits until it is `ACTIVE`, and then, for each of its leases, waits for
  its ssh, mounts it and makes sure its supervisor runs with the branch's sibling overlay, as an
  unpark does (DP-28) without its reroute; the supervisor starts each server its kept state wants
  running (§2.8a.2). Each lease's copy is reported again once it answers. One waker holds a pool's
  lock at a time: a second waits for it and finds the pool awake; the sweep passes a pool whose lock
  is held.
- **Reported.** A stopped pool's leases run `asleep` and a starting one's `waking` (§2.8e *The runs
  value*), each with the address it last served, so HQ's `open` and the client say so. zcp writes the
  runs value on each change Zerops pushes of the pool, as of every service.

---

### 2.8g Pages — `.zcp/links.jsonl`

A repository says which pages a person opens on each service it sets up in one optional file,
`.zcp/links.jsonl` at its root. The file is the contract: zcp reads it in a checkout, HQ reads it at
a commit with its own copy of these rules, and both answer the same thing for the same bytes. It
holds no address: an origin is composed by the reader from live routing, and a page carries only
its path.

**Lines.** UTF-8 JSON Lines, LF, one fact per line, each a JSON object with exactly one of `name`,
`page` or `usual`; an unknown field makes the line unreadable.

| Line | Fields |
|---|---|
| name | `service`, `name`, `stated?` |
| page | `service`, `page` (key), `label?`, `purpose`, `path`, `port?`, `server?`, `stated?` |
| usual | `service`, `usual` (a page key of the service, or `null`: it opens nowhere), `stated?` |

- `service` is the `zeropsSetup` the page belongs to (`^[A-Za-z0-9][A-Za-z0-9._-]*$`). A service's pages are stated only in the
  repository that owns its setup.
- `name` is a short human name for an application's own service, in the language of the
  people who use it ("Obchod"). A known tool or product keeps its own name (Mailpit, Adminer,
  Grafana), never a translation.
- A page key matches `^[a-z][a-z0-9-]{0,39}$` and never changes when the label, path, port or host
  does: (repository, service, key) names a page everywhere.
- `purpose` is `app`, `admin`, `tool` or `api`, for presentation only; it never ranks pages.
- `path` starts with exactly one `/` (absent: `/`) and stays on the service's own origin: no
  scheme, host, backslash, whitespace or control character, no `.` or `..` segment and no decoded
  leading `//`; query and fragment are kept as written, and no query or fragment parameter is named
  `token`, `access_token`, `id_token`, `refresh_token`, `api_key`, `apikey`, `secret`,
  `client_secret`, `password`, `passwd`, `pwd`, `auth`, `jwt`, `session`, `sessionid`,
  `signature`, `sig` or `x_amz_signature` (lower case, `-` read as `_`).
- `port` (1–65535) is given only where the service has several HTTP listeners; `server` names the
  dev server of that port where the dev port differs from the deployed one, matches the page key
  pattern, and needs `port`.
- `name`, `label` and `stated.say` are 1–255 characters on one line, with no leading or trailing
  space, no control character and no `://`.
- An optional field is absent or has its value; `null` is a value only of `usual`.
- `stated` is `{"on": "YYYY-MM-DD", "say": "<instruction>"}`: a person made this choice, and
  `say` is the instruction in words anyone may read ("Admin first"), never a person's name or the
  chat's words. Absent: an agent's finding. An agent never changes or drops a stated line on its
  own judgement.

**Order.** Lines are sorted by service, then kind (`name`, `page`, `usual`), then key, with the
fields in the order of the table. Sorting puts each choice on its own line, so Git's text merge
conflicts where two edits chose differently for one slot and unites edits of different slots.

**Answers.** For one service the file answers one of:

| State | When | Pages |
|---|---|---|
| `undescribed` | no line names the service | none claimed; readers keep its plain address |
| `described` | its lines | its pages; `usual` absent: the pages stand equal; `null`: it opens nowhere |
| `conflict` | two lines share one (service, kind, key) | neither line is chosen, no usual choice; its other pages stand equal |
| `unknown` | the file was not read, or the pages were left out for size | never drawn as undescribed or empty |

A line that cannot be read is skipped and named as a problem; its siblings stand. A usual choice
naming no page of its service counts as no choice. An empty file, like a missing one, describes no
service. Reading the file never fails other work.

**`zcp links`.** The agent edits the file only through this command, which writes
`<checkout>/.zcp/links.jsonl` and nothing else (the checkout is `--repo` or the Git checkout
around the current folder) and commits nothing:

| Verb | Effect |
|---|---|
| `show [<service>] [--json]` | the answer per service; `--json` prints `{service: answer}` |
| `check` | the file's problems; exit 1 when it has any |
| `set page\|usual\|name …`, `drop page\|usual\|name …` | one slot written or removed (every line it held), the file rewritten sorted; a page keeps the fields not given; `set usual <service> --nowhere` writes `null`; `--stated "<say>"` marks the choice a person's, dated today in UTC. Refused: a usual page the service lacks, dropping the page a usual choice names, and any edit of a file with an unreadable line, which stays as it is. Dropping the last line leaves the file empty |
| `merge` | resolves Git's conflict in the file from its diff3 hunks (`git checkout --conflict=diff3` writes them): edits of different slots and of different fields of one page unite (a field two agents changed keeps ours). A newly stated line (it carries a statement and its stated values differ from the base) stays exactly as the person stated it, and the other side's change to it is a question, never applied or dropped silently; two stated choices that differ are a question while ours stays; a page the usual choice opens stays and is a question when the other side removed it. Every merge result, Git's own included, then goes through the same check: a usual choice naming no page, or a slot held twice, is a question for the person (exit 1) |

Each write prints the changes slot by slot and marks with `STATED` every change that touched a
person's choice. Writes in one checkout run one at a time (a lock on its `.zcp` folder from read to
rename); another waits up to 5 s, then refuses and asks to be run again. Writes need that lock, so on
Windows only `show` and `check` run; writes run in a Mate's Linux container. A `set` without
`--stated` on a stated line removes the statement: it belongs to the values the person confirmed.

A merge Git makes on its own can leave a usual choice whose page the other side removed. Readers
take it as no choice, never as an error; `zcp links check` (and `merge`) names it for the person.

**Pages line.** Inside a Mate, the results of `zerops_dev_server`, `zerops_deploy` (its source copy)
and `zerops_lease` acquire and sync read the copy's checkout into the Mate's copies (§1.0a) and say,
as `pages`, one line per part the copy is the dev of, from that checkout's file:
`pages <service> ["<name>"]: <summary>`, the summary that of `zcp links show` with its first three
pages and `· +N` for the rest, at most 160 characters (MR-PAGESLINE, LK-LINE). A copy of no part, a
checkout not read and a service the file does not name say nothing. The atom `develop-mate-pages`, a page a Mate's answers name in one line, tells the agent when to record a page:
when its browser check shows one; a page a recipe usually has is a candidate to confirm.

**A name asked for.** A name needs no browser check. An `open-change` that opens a Draft, or adds a
repository to one, asks for a name for each setup of the branch's copy that has no `name` line and
that the copy's zerops.yaml serves over HTTP (a `run.ports` entry with `httpSupport`, or a web
server's port 80): once for all of them, with `zcp links set name <setup> "<name>" --repo
<checkout>`, to be committed and pushed with the work before the handover. It is asked there and
not in the handover's answer, since a name written after a handover is unsaved work on a Draft the
person already judges. It is never a refusal. A setup with a name, one whose lines conflict, one
that serves no HTTP, an open that describes in the same call, and a checkout, page file or
zerops.yaml not read ask nothing (HC-NAMEAPP).

**The result's Try.** `describe-change` takes an optional ordered `try`: the pages the change's
card opens for this result, first the one a person checks first (`try` on any other action, open-change
included, is refused: open, then describe). An item is `{setup, page}`, a page the service's file
declares, or `{setup, path, port?}`, a path for this result only, each with an optional `caption` and
`repo` (the described repository when left out). zcp checks only the shape it owns: a setup, a page or
a path, a port only with a path, and two items that would read alike on one service need captions of
their own (a declared page reads apart by its key) (HC-TRY-SHAPE); an item of the described repository
names a setup its zerops.yaml declares, else the refusal names those (HC-TRY-SETUP). An item naming a
declared page goes to HQ as that page's path at the described head, captioned with its words or the page's label, since a
Preview whose run carries no pages must open it too, and with the page's port where a dev server of the
copy has that port, since a card leaves out an item whose port its run does not listen on (HC-TRY-OPENABLE). HQ is the one owner
of what a valid Try is (a path's rule, an identity, a length): its refusal of the edit is relayed with
its reason, never as "the same input again" (HC-TRY-REFUSED). zcp sends it as the edit's `try` beside `body`, `{repo, setup, page?, path?, port?,
caption?}` with `repo` always named, and `[]` when the describe gives none, since a Try ends with the
description it was given with; a describe without a description keeps the Try HQ holds (HC-TRY). In HQ it is part of
the description's revision (a Try change changes `revision.text`), and a head not yet described opens
each service's usual page. When the described copy serves the Draft, the result also carries its pages line.
The result names the pages HQ keeps in `revision.try` or, when there is no Draft, in
`acceptedVersion.try` (HC-TRY-ANSWER, HC-WORDSHELD). An empty list means no pages.
The agent checks each page in the browser. zcp never requests the page itself.
A page that every Draft of the service has belongs in the file.

### 2.9 Updates in the product — one reader, one verb

The web client knows **nothing about versions** except the floor it needs to sign in
(the "Update required" refusal; _The sign-in floor_ below). Everything
else about "is there a newer Mate" is answered by zcp and merely displayed:

1. **zcp reads.** `zcp mate status --json` is the only reader: in a container the release loader
   owns it prints the loader's `state.json` under `loader`, the committed pair and the newest
   version still eligible (`docs/mate-contract.md`, The release loader).
2. **The server relays.** The mate server runs it through a narrow spawner with its own
   timeout and error types at start (`--local`), on the keep job's `cancel` in a container not crossed
   yet (`--local`, §2.1d) and
   on demand; the answer becomes the descriptor field `update: {installed, latest, available}` on
   `/.well-known/t3/environment` and rides the existing `serverConfig` the client already holds. A
   missing `zcp` (a standalone server) leaves the field absent, and the client shows nothing.
3. **The client shows, quietly.** `available: true` renders as one muted line on the Mate card in
   the projects overview ("0.8.0 · 0.8.1 available") and the same line in the thread header's
   environment menu — a status, never a banner, never dismissable, never stored. The upstream
   "Server versions differ" banner and its localStorage dismissals are deleted:
   they encode "client and server ship in one box", which this product does not.
4. **One verb: Update.** Next to that line. It calls `zerops.mate.update` — a Zerops-zone RPC
   gated by `exec:operate`, shaped like upstream's server self-update RPC — whose handler runs
   `zcp mate update --json` through that spawner, returns its JSON, and then the client waits for the
   socket to come back exactly as "Restart to install" does today. What
   the update came to is the server it comes back as: the descriptor's version and its `bootId`
   against those the update was pressed with. Another version is updated; the version it left on
   another boot is an update that did not take, said, with _Update_ offered again; the same boot is
   a server not restarted yet, still updating. A server that names no boot is no answer on the
   version it left. `bootId` is a value of the server process, new at every start and never
   persisted, optional on the wire — older servers send none — and not part of the zcp↔mate
   contract (C-1…C-12): zcp neither writes nor reads it. Running threads stop; the client says so before
   the click. `zcp mate update` writes an `update` request to the release loader, which drains the
   Mate, installs the newer Mate or zcp, starts it and records its receipt; zcp being behind is the
   same verb (step 7).
5. **One check: Check for updates, outside the loader.** The status behind the line is the
   server's last read of it — at start, on the keep job's `cancel` (a container not crossed yet), or
   on demand — so a release just published is invisible until one of those. Under the release
   loader (step 7) the loader asks on its own timer, and the Mate menu offers no check. Outside it the menu offers "Check for updates"
   wherever `capabilities.mateUpdate` is true; it calls `zerops.mate.checkUpdate` (read scope,
   never operate), whose handler runs `zcp mate status --json` — the same reader, which
   reads the release source on every call — stores the answer as the descriptor's `update` and returns it, so
   the line and the verb repaint at once. The client still compares nothing (MU-1).
6. **Capabilities gate every Zerops RPC.** A surface that needs a server-side feature reads it
   from the descriptor's `capabilities` and never sends the RPC when the flag is absent — the
   version-skew rule the thread commands already follow. The data console is `capabilities.dataConsole`;
   without it the Data surface shows one line ("This Mate doesn't include the data console yet")
   with the update line and verb from step 3–4 beside it, instead of a defect from an older server.
7. **The loader is the update.** In a Mate container the release loader is the one writer of the zcp
   and the Mate that run, never a container restart, and a container restart keeps the committed pair.
   `zcp mate status --json` prints the loader's `state.json` under `loader`, which the server relays;
   `zcp mate update` and `zcp update` are requests to the loader (`docs/mate-contract.md`, The release
   loader).

**The sign-in floor.** The GUI's minimum supported Mate server version is explicit and independent of its own package version.
**Release rule:** the hosted client's floor never exceeds the Mate version the fork's published
release manifest serves (`stable.json`, §2.1c), the version a pre-connection restart installs; a
floor is raised only after the release carrying that version is published as the latest one. Every
floor verdict — below the floor, and whether a restart helps because the descriptor's
`update.latest` reaches the floor — comes from the client's one version
comparison (MU-1); below the floor with no restart that reaches it, the Mate is shown as needing a
newer zcp and no verb is offered (the restart verdict from slice 0.9a). Version mismatches show both
the actual server version and the required minimum. Restart uses the platform service restart API
with the user's current account, sends one confirmed request, and then checks the server version; it
never repeatedly restarts on an uncertain response. No manually paired fallback exists.

### Invariants

| ID | Invariant |
|---|---|
| MU-1 | The client compares versions in exactly one place, the sign-in floor; the update line and verb render only from the descriptor's `update` field, and an update's outcome reads only the descriptor's version and `bootId` for equality with those it was pressed with. |
| MU-2 | `zerops.mate.update` is offered only inside a Zerops project with `zcp` on PATH and requires `exec:operate`; a failing `zcp mate update` is a successful RPC carrying its JSON, never a transport error. |
| MU-3 | The descriptor's `update` field is absent, never fabricated, when `zcp` cannot be run; the card then shows the installed version alone. |
| MU-4 | The loader is the update (step 7). In a container the release loader owns, `zcp mate status --json` prints `state.json` whole under `loader` (an unreadable one is its `error`, never an empty install) and `latest` from what the loader names available; `zcp mate update` writes an `update` request to the loader and `zcp self restart` does not exist. `TestLoaderMateStatus_LcmdLatest_FromAvailable`, `TestLoaderMateUpdate_LcmdArgv_WhatZ3Sends`, `TestRunMateUpdate_LcmdCrossedTarball_ReachesLoader`, `TestCLIDispatch_SelfIsAVerb`. |

### 2.10 A person's computers — Mate's mechanism, zcp's guidance

A Mate can run commands on the person's own computers, each a Mac, a Windows PC or a Linux machine,
for work that needs their hardware or their system. **Mate owns the mechanism**: the `computer` command
on the agents' PATH, the one line a computer runs to connect, the program that line starts there (it
dials out to the Mate over a VPN of the project), and what `computer status --json` prints. **zcp owns the
guidance**: `zerops_workflow action="connect-computer"` runs `computer status --json` on every call
(bounded, 30 s) and answers with the next step for the person, keeping no state.

`computer status --json` exits 0 with one object:

```json
{
  "connect": {"mac": "<line>", "windows": "<line>", "linux": "<line>"},
  "computers": [{"id": "<id>", "name": "<name>", "system": "mac | windows | linux", "version": "<version>",
                 "here": true | false, "confined": true | false,
                 "level": "before | files | programs", "stopped": <number>,
                 "loan": {"over": <number>},
                 "apps": "none | off | asking | blocked | on", "settingUp": true | false,
                 "missing": ["Accessibility", "Screen Recording"],
                 "allow": "<what to ask the person for>"}]
}
```

- `computers` holds every computer that is this Mate's, and is empty when none is. To connect one, the
  first or another, the person chooses in Your computers what the Mate may do there and pastes the line shown
  there. That line carries a code that lets one computer in, and the choice; the person then confirms that computer
  on the page. zcp sends them to that page, since a line in `connect` carries neither.
- `here` false: the computer does not answer now: it is asleep, off, signed out or offline. It comes back by
  itself; if it does not, the person connects it again in Your computers, by the line shown there.
- `level` is what the person allows there, kept and checked on that computer. With `files` the Mate only exchanges
  files, in one folder, and `computer` refuses the rest with exit 77. With `programs` it uses their programs, files
  and accounts as them. `before`, or no `level`, is a computer connected before the person could choose. For a
  value zcp does not know, it points to `computer status` and guesses nothing.
- `stopped` is there while the person has the Mate stopped on that computer: nothing works until they let it go
  on. Its number only names that Stop. Resuming does not renew an expired loan.
- `loan.over` is there once the time the person lent the computer for is over: whatever its `level`, nothing goes in,
  comes out or starts there until they lend it again at that computer. What runs there goes on. Its number is when
  that was, 0 where nobody knows, so only its presence counts. `computer status --json` still exits 0.
- `here` true: the computer answers. What the Mate runs there works in the Mate's folder; on no system
  is that a lock on the person's other files, so zcp says it so and leaves `confined` out of its answer
  (with false, always on Windows, the system does not even try). `apps` says whether
  the Mate may see and click apps there: `none` when the system has no such thing, `off` when the
  person has not allowed it, `asking` during setup or a permission prompt, `blocked` when they allowed it and
  the system withholds the permissions in `missing`, and `on` when it works. `apps` other than `on`
  never stops running commands there.
- With `asking`, `settingUp: true` means the computer is preparing app control. Otherwise the person has a prompt to answer.
- `allow` comes with `blocked`: what the person does about it, in one sentence that zcp puts after
  "Ask them to". Only the Mate knows what their system calls its program and its lists. A Mate that
  does not send it is older, and its program is listed as `node` under each list in `missing`.
- With more than one computer, every `computer` command names the one it is for right after its first
  word, `--on "<name>"`, or `--on "<id>"` where another has the same name; without it the command is
  refused, never sent to one of them.

zcp repeats `allow` verbatim and leaves the `connect` lines out of its answer, so an agent hands nobody a line that
lets no computer in. Exit 77 refuses a caller that may not use the person's computer: a shell over ssh, work its person did not ask for, or
a computer nobody is named for. Its stderr says why and what to do, and zcp repeats it: no other try before it allows one. Any other non-zero exit, output that is not
this object, an unknown system or `apps` value, a missing `connect` line, or `blocked` without `missing` is `computer` failing, reported with its stderr and never
guessed into an answer.

Presence of `computer` on PATH is the capability: a Mate that ships it answers `--json`, and a Mate
without it predates it (zcp says it arrives with a Mate update). It is a capability probe, not a fact
of the contract (`docs/mate-contract.md`), so it needs no contract bump. The action is a Mate's: with
`ZCP_MATE_ENABLED` off it refuses and never runs `computer` (§2.0).

| ID | Invariant |
|---|---|
| MC-1 | connect-computer's answer is derived from `computer status --json` alone, per computer, with none of the Mate's `connect` lines in it; exit 77 is the Mate's own reason, and no other try before it allows one; any other failing, unreadable or hanging `computer` is an error naming it, a missing `computer` is "arrives with a Mate update", and outside a Mate `computer` never runs. `TestConnectComputer_WAComputer_GuidesEachComputerFromMateStatus`. |

### 2.11 Org mode — the Chief

A **Chief** is a person's Mate across the organization: at most one per person, and an organization
holds as many as it has people who registered one. It lives in its own otherwise empty project, which
that person registers as their Chief in HQ; how it links, what the registration is and what it may
read are §3.11's. zcp serves it in **org mode**.

**Switching it on.** `zcp serve` reads the state file's `chief` at start (`docs/mate-contract.md`), and asks HQ for the
Mate's state only when the file carries none; a `chief` naming this Mate's own project turns org mode on
(`runtime.Info.Chief`); while neither answers there is no Chief. A registration made or lost later restarts zcp:
the Mate's server restarts it when its link's `chief` value starts or stops naming the Mate's own project (§3.11), so org mode follows the registration
both ways. No service variable switches it and no credential of its own exists.

**No write, ever; HQ is the only door.** Org mode's only door to the organization is HQ's Chief read,
`POST /api/mate/chief/read` (§3.11), presented the Chief's project key, the key every Mate presents
to HQ. Org mode builds no Zerops client, and the Chief read only reads. HQ asks Zerops' private API
(`GetMemberProjects`) under its own identity for the registered person's projects and services, so
the Chief sees exactly what its person sees. No person token exists anywhere on this path: HQ keeps
none for it and none enters the container. HQ's refusal is shown once, in HQ's words: never retried
with another credential, and never answered by reading Zerops another way. The Chief reads the
allowlist of §3.11 — the organization's projects and their services with their state and ports,
each list whole — and nothing else: never a variable, a log, a token list, a cost or any other read
a Zerops credential could make. The organisation's people are not read: Zerops' private API has no
members method; the list returns when Zerops delivers one. Every change is the person's: their
client makes it with their own Zerops token after their click.

**Tool surface.** Look: `zerops_org_overview` (the projects its person reaches, grouped as `mate`,
`production`, `stage`, `other`, `chief`; no members). Its
`projectsVisibleToPerson` count is the number of projects the Chief's person reaches, not the
organization's total. `zerops_org_services` reads a project's services, their type, their state
and their ports. A project outside the person's reach is absent: a tool
naming it answers that no such project is among the projects the person reaches, never whether
it exists. The Chief asks nobody on the person's behalf and uses no other credential; the person
asks an Admin themselves, in Mate or in Zerops. Act:
`zerops_org_propose_service` (`restart` |
`start` | `stop`), `zerops_org_propose_env`, `zerops_org_propose_domain`, `zerops_org_propose_access`,
and `zerops_org_propose_message` where `zerops_message_mate` is not offered, else `zerops_board_propose` for another person's Mate (§6.11). Also `zerops_knowledge`, and in a Mate's
container `zerops_publish_page` (§5.9) and `zerops_list_mates` / `zerops_message_mate` (§6.10), which
reach its person's own Mates and the colleagues' Mates HQ lets it ask. The single-project surface acts on the empty own project and
is not registered. A project's kind: the Chief registration; a Mate is tagged `mate` and runs a `zcp@*`
service, its name the part of the project name after the last `" - "`; production and stage are
named `"<application> - production"` / `"- stage"`. HQ is the configured shared origin (§3.5),
not a project kind; a service named `hq` does not classify its project as HQ. Org results
carry no envelope (§1.4): they describe the organization, not this project's lifecycle.

**The proposal contract.** An act tool runs nothing. Its result is one JSON document; the client
draws it as a card the person approves or declines, and executes an approved one itself:

```json
{
  "proposal": {
    "id": "<uuid>",
    "kind": "service.restart | service.start | service.stop | env.set | env.reveal | release.offer | mate.message | domain.add | access.set | mcp.add",
    "summary": "Restart medusa in Contoso - production",
    "reason": "<the agent's why>",
    "projectId": "…", "projectName": "…",
    "serviceId": "…", "serviceName": "…",
    "params": {}
  },
  "note": "Nothing has run. The person approves or declines it on the card, which carries your reason and how it ends: never restate it or ask them to approve, and don't propose it again unless they ask. You are not told the outcome: read the state again before saying it ran."
}
```

`serviceId`/`serviceName` are present for the service kinds, a service-scoped `env.set` and
`domain.add`. For `access.set` naming an application, `projectName` is the application's name and
`projectId` its first project.
`params` per kind: `{}` for the service kinds; `env.set` →
`{"scope": "project" | "service", "key", "value", "secret": bool}`; `mate.message` →
`{"to": {"projectId", "mateName"}, "words", "attachment"?: {"title", "text"}}`, where the top-level
project is the addressed Mate's; `domain.add` → `{"domains": ["contoso.com", "www.contoso.com"],
"port": 9000}`, the domains put on one routing to the service's port, summarised "Put <project> on
<domains>". Every field is validated against what the organization holds (the project, its own
non-system service, a state the action fits, a valid key, a real Mate other than the Chief; for a
domain, a port of the service that serves the web — routed HTTP or an `http`/`https` scheme, never
a Mate's own `zcp@` container, the ports Mate's addresses sheet offers — and names that are
lowercase fully qualified domain names, a leading `*.` allowed for every subdomain of one, each
once, without scheme, port or path) and refused with a
plain error otherwise. An approved `domain.add` is the client's own add-domain as the person; its
card then prints the DNS records the domains need, as their addresses do (a wildcard's beside its
`_acme-challenge` CNAME), for the person to add at their DNS provider. `access.set` →
`{"projects": [{"id", "name"}], "people": [{"person", "level"}]}`: the project named, or every
production, stage and Mate of the application named (an application's People in Mate change them
at once; never the Chief's own project), and each person once, at `full` (`ADMIN`), `read` (`READ_ONLY`), `none`
(`NO_ACCESS`, hidden) or `remove` (their own grant dropped, their organization role decides),
summarised "Access to <place>: <person> <level>, …". An approved `access.set` is the client's
own `set-project-access` as the approving person, written on each member's own list
(`PUT /client-user/{id}/roles`), the Mates a member owns left theirs; Zerops refuses it, in its own
words, to a person who may not change access. There is
no delete, no token, no invitation and no scaling kind.

**The reverse direction — a Mate asks its owner's Chief** by message, as it asks any of its
person's Mates (§6.10): `zerops_list_mates` names the Chief among them, `zerops_message_mate` sends
the ask with no card, and the Chief's answer comes back as a new message. No proposal kind asks the
Chief.

**A Mate proposes in its application's environments.** In project mode, in a Mate's container
(`ZCP_MATE_ENABLED`), `zerops_propose_service {action, project, service, reason}` (`restart` |
`start` | `stop`), `zerops_propose_env {project, scope, service?, key, value, reason, restart?}` and
`zerops_propose_domain {project, service, domains, port?, reason}` propose the Chief's `service.*`,
`env.set` and `domain.add` kinds for the Mate's application's stage or production, which
its token does not reach. Each checks the target against HQ's observation (§10.8) under the
Mate's observe credential, one request at a time: `environments` names the stage and production
(an exact project id, else the one environment whose name, kind or title it is; several are refused
with their list, none is "no stage listed", and a ref missing from a full list of 100 that
`coverage.truncated` marks is refused as beyond it, never as missing), then `status` of that one environment its services. The
proposal is the shape above, its `projectName` the environment's title as Mate's menu shows it
("Production"; a stage by its own name, or "Stage" where HQ made the name). `env.set` carries a
plain value only, `secret: false`. A running process reads a changed value only after a restart,
so its params carry `restart`: the running services the card restarts once the value
is set — a service's own value's service, then the hostnames the Mate names in `restart` (the
readers of a project value), checked against that environment's `status` as the secret ask's are —
and `notRunning`, the named ones that run nothing now, which read it when they next start; a name
the environment lacks is refused, and so is a running service with no deployed version (a
database, cache or storage), which reads no value. The card says before the press what it restarts, adds the
running readers the vault's references name, restarts one at a time with the person's own access,
and settles "KEY is in the vault · app restarted"; a failed restart offers Try again and Finish
without restart. Both fields are optional both ways: a card older than them sets the value and
restarts nothing. The note names what the card restarts.
`domain.add` is checked as the Chief's against the service's `type` and `ports` in that `status`; without
`port` it takes the service's only web port, and a service with several is refused naming them.

**A Mate asks for a secret in stage or production**. `zerops_propose_env {project, scope,
service?, key, reason, secret: true, restart?, again?}` takes no value: one given is refused ("a secret is
never in the call"), as are a key that is not a variable name, a name Mate's vault never lists and a
reason holding a value (§5.8's rules), each before anything is observed and never repeated. zcp
checks the environment as above and, when a service is named or `restart` names hostnames, that
environment's `status` (a service's own secret restarts that service). Only a running service is
restarted: one that runs nothing (stopped, or waiting for its first deploy) is named in
`notRunning`, and its next start or release reads the value. zcp answers with the env request's
`requested` shape, so Mate's engine opens a `secret` ask on the call (§5.8), its own kind so a
client that cannot write that project offers nothing:
`{"requested": {"key", "label", "why", "scope": "shared" | "service", "serviceHostname"?,
"sensitive": true, "environment": {"kind": "stage" | "production", "projectId", "name"},
"restart"?: [{"serviceId", "hostname"}], "notRunning"?: ["…"], "generate"?}, "nextActions"}`. `generate`, for a random secret, is
one preprocessor directive the card expands in the person's browser at their press, exactly as zParser
does: `<@generateRandomString(<N>)>` (N 16…1024: N random bytes, each mapped onto zParser's 65-character
alphabet) or `<@generateRandomInt(<min>, <max>)>` (uniform in [min, max]); anything else — a modifier, a
literal beside it, `generateRandomBytes` — is refused. With it the card shows no field, only what it will
make; the value is written sensitive, never shown and never sent to the engine. The card takes the value typed or
generated, writes it hidden into that environment's vault with the person's own access, restarts the
`restart` services through their own restart, and tells the engine saved — naming the project it
wrote to, which must be the one asked for — or declined; the agent hears `saved to <environment> ·
<vault>/<KEY>`, with `; <service> didn't restart: <reason>` when a restart failed and the person
finished without it, or `declined`. Nothing is minted at HQ and nothing is
recorded there. The agent asks this way whenever stage or production needs a secret — before a
release whose `zerops.yml` reads one that environment lacks, after a crash naming a missing value —
never in the chat: the card takes it. HQ says whether the value needs a person
(`values`, §10.8). For those values alone, zcp checks for a decline. Beside `nextActions` exactly one member carries the ask's
fields: `requested` opens a card, since a person gives the value; `alreadySet` is held there, and an answer would
replace a value in use (with `"leftEmpty": true` where it stays empty on purpose); `brought` comes from main's recipe
with the next Update or release; `unread` says that the vault could not be read, and why. The last three ask nobody.
If the person declined on the card or in the chat, `declined` gives the time in RFC 3339.
The decline holds for this Mate, environment, vault and key across conversations and Drafts.
zcp keeps it in `<stateDir>/vault-asks/<projectId>/`, apart from the Mate's own asks.
A decline ends when the environment reports the value held or the agent asks with `again=true`. A repeat of an open ask keeps the original card's time.
If zcp cannot record a chat withdrawal, the card closes and the agent hears that a later request may ask again.
An environments list HQ refuses or cannot give answers in
`zerops_observe`'s words; nothing is minted at HQ, and the decision is HQ's as for any card.
A standalone zcp that observes through a configured HQ never registers them: no client draws its
cards.

**A Mate proposes an MCP server for its agents.** In project mode, in a Mate's container
(`ZCP_MATE_ENABLED`), `zerops_propose_mcp {name, title?, why, transport, url? | command + args?, auth,
fields?, scopes?, docsUrl?, scope?}` proposes `mcp.add`: connecting a server for every agent the
Mate runs. The agent never handles a key: a field is named and labelled, and the person types its
value on the card. It reads nothing and runs nothing; the result is the shape above from this
project, its definition apart from its credential fields, since they may later live at different
scopes (a server the organization defines, each Mate signing in itself):

```json
{
  "proposal": {
    "id": "<uuid>", "kind": "mcp.add", "summary": "Set up Linear", "reason": "<the agent's why>",
    "projectId": "<this project's id>", "projectName": "<this project's name>",
    "params": {
      "scope": "mate | project | org",
      "server": {
        "name": "linear", "title": "Linear",
        "transport": {"type": "http | sse", "url": "…"} | {"type": "stdio", "command": "npx", "args": ["…"]},
        "auth": {"kind": "none | header | oauth | oauth-app", "scopes": ["…"]},
        "docsUrl": "…"
      },
      "credentials": [{"key": "LINEAR_API_KEY", "label": "Linear API key", "placement": "env | header", "headerName": "Authorization", "prefix": "Bearer "}]
    }
  },
  "note": "Nothing is set up yet. The person adds it on the card and types any key there: …"
}
```
Finishing the card wakes the proposing conversation. The note tells the agent to end its turn
without asking the person to message it.

`name` is a key every agent's config takes (letters, digits, `-`, `_`, at most 64), never `zerops`;
`title` defaults to it. `scope` defaults to `mate`; only `mate` is set up so far, and for `project`
or `org` the note and the card say only this Mate is set up for now. `oauth`, `oauth-app` and
`header` are a remote server's; `header` needs a header field; scopes are OAuth's. An `env` field is
a command's environment variable named `key`; a `header` field is a remote server's header
(`headerName`, else `key`), its value after `prefix`. Anything that looks like a secret value — a
provider's token prefix, a long run of letters and digits that is not a UUID, a password or a
key-named query value in an address, a key-named flag with a literal value — is refused with a
plain error saying to declare a field instead. The client adds an approved server for all the
Mate's agents as the person (`mcp.servers.add`), signs in where it needs to, draws the card's state
from the server list, and tells the agent which agents have it when the conversation wakes.

**A Mate proposes a reveal.** Agents never read a secret's value: zcp answers names, and masks a
secret even on an explicit read. In a Mate's container (`ZCP_MATE_ENABLED`, project mode),
`zerops_propose_reveal {environment, project?, service?, key, label, reason}` proposes `env.reveal`: the
person sees the value on the card, on their own screen, read with their own access. `environment`
is `stage` or `production` (checked against HQ's observation as above: `environments`, then that
environment's `status` only when a `service` is named; `project` picks one by id or name) or `mate`,
this Mate's own project, read nowhere (`projectName` "This Mate", `serviceName` the hostname, no
`serviceId`: the card finds the service in its own vault). `params` → `{"scope": "project" |
"service", "key"}`, summarised "Show <label>": `label` is the tool's input only, what the value is in
people's words ("the shop admin's password"), as a vault request's label; the summary is the one place
it travels, the card's place chip names where the value lives and the key stays in `params`. It never carries
a value: a key that is not a variable name (`KEY=value`) is refused without repeating it, as are a
name Mate's vault never lists, a missing label, one over one line or 60 characters, one with no
letter words are written in (a lowercase one, or one of a script without case), one holding `_`,
`=` or `$`, one writing a key with capitals longer than four characters as one of its words, or a
token-like run, a reason over one line or 280 characters, and a reason holding the
key followed by `=` or `:` and something, or a token-like run (twenty or more token characters with
letters and digits); each before anything is read. In `stage` or `production` it then reads the
names of the variables its place holds (the project's, or the named service's) through HQ's observation
`variables`, never a value: a key
the place does not hold, compared exactly as written, is refused naming the place and the
key, with where the value is added (production's by the release sheet, Stage's from this Mate's
vault); names HQ refused, cut short or did not list refuse nothing, and its note says whether the
place holds the key could not be read. Its note says nothing is shown to the agent,
now or later, and that it is not told the person revealed it; the client tells the agent nothing
of a reveal. The person's client reveals through Zerops' own reveal (sudo step-up included), shows
the value only in the card for 30 seconds or until the person leaves, never stores it, and records
the reveal at HQ (who, which key, when) before showing it.

**A Mate proposes a release.** Only a person can release. In a Mate's container
(`ZCP_MATE_ENABLED`, project mode), the release proposal has no `serviceId`. Its `reason` is one
line of at most 280 characters. If the client does not recognize a proposal kind, it shows a plain tool row.
The client therefore ships before a zcp that sends a new kind.

- `zerops_propose_release {reason}` proposes `release.offer`: that the person release what waits.
  The agent calls it only when the person asks to release or to put what is merged live; after a
  merge it says the change is merged and waits for a release, and raises no card by itself.
  What waits is HQ's to say: `GET /api/mate/release-offer` (the project key; no observation), read at the ask. While HQ names none, the tool answers "Nothing waits for release" and proposes nothing. `params` →
  `{"head", "suggestion"}` as HQ gave them: `head` pins the ask, so the card of an ask made at one
  head is replaced once HQ offers another, and `suggestion` is the version HQ would release it as.
  `projectId` is the Mate's own project and `projectName` its application's name (this project's
  while HQ names none), summarised "Release <suggestion> to production".

The release proposal and the workflow handoff (§10.10) direct the agent to read the outcome
with `zerops_observe action=deployments`. A failed job carries `reason` and
`evidence.processes[].error`. If service creation fails, the agent names the service and explains
what failed in plain words. If production's setup still lists the service and production still lacks it, the next release tries to create it again.
The agent never tells the person to run the deploy again.

**Agent context.** In org mode the managed `AGENTS.md` section is the Chief's
(`agents_chief.md`) in place of the single-project doctrine: who it is, the organization, its
tools, that acting is proposing and the person decides, that project work goes to that project's
Mate, and to answer short. In a Mate's container the Chief messages its person's own Mates with
`zerops_message_mate` (§6.10), no card: one message per Mate, several in the same turn, never waiting
or polling; each answer wakes it as a new message, and once every asked Mate has answered it gives the
person one summary of what each did, what is left and what waits for review. A colleague's Mate,
listed with its owner's name, may be asked a question the same way, but gets its work as a Board task the
Chief proposes with `zerops_board_propose` and the person puts for that Mate, whose person takes it (§6.11). A Mate's message to the Chief is
its own run, and the answer it ends with goes back to that Mate automatically. Outside a Mate's
container, where no message tools register, project work goes as a `mate.message` proposal. A Mate's own section (`agents_application.md`)
says stage and production are read with `zerops_observe` and changed only through the
`zerops_propose_*` tools the person approves, a value typed on the card and never in the chat; each
tool's description says how it works (a secret asked with `zerops_propose_env secret=true`, shown
with `zerops_propose_reveal`, never printed or pasted, and
`zerops_propose_release` with where a release's outcome is read), and the mate-application playbook
the section points at says the rest, asking the person's Chief with `zerops_message_mate` for what
neither its project nor `zerops_observe` shows included. The shared section tells a Mate to connect a tool with
`zerops_propose_mcp` and never to ask the person to paste a key in chat.

| ID | Invariant |
|---|---|
| OM-1 | Org mode makes no write call to the Zerops API: it builds no Zerops client, and its one door, HQ's Chief read, only reads. |
| OM-2 | An act tool returns a proposal of the shape above, validated against the organization, and changes nothing. `TestProposeOrgAction_Shape`, `TestProposeOrgAction_ValidatesAgainstTheOrg`. |
| OM-3 | Org mode registers the org surface only, and its `AGENTS.md` section is the Chief's. `TestNewOrg_RegistersTheOrgSurfaceOnly`, `TestBuildAgentsMD_Chief`. |
| OM-4 | zcp org mode reads the allowlist of §3.11 through HQ's `POST /api/mate/chief/read` with the Chief's project key; HQ reads Zerops' private API under its own identity, not a kept token of the registered person, and no person token enters the container; an HQ refusal is shown once, in HQ's words. `TestChiefAccess_TheChiefHQNamesDecidesWhetherThisProjectServesOrgMode`. |
| OM-5 | A Mate asks its person's Chief only by message: `zerops_list_mates` names the peer the Mate's state names as its person's Chief, and no tool proposes asking it. `TestListMates_PersonsChiefAmongThem_IsNamedTheChief`. |
| OM-6 | `zerops_org_propose_domain` returns a `domain.add` proposal of the shape above for the organization's project, onto one of its service's web ports, and changes nothing. `TestProposeOrgAction_DomainAdd_Shape`, `TestProposeOrgAction_DomainAdd_RefusesWhatCannotGoLive`. |
| OM-7 | `zerops_org_propose_access` returns an `access.set` proposal of the shape above for the organization's project or application, each person once, at a level Mate gives, and changes nothing. `TestProposeOrgAction_AccessSet_Shape`, `TestProposeOrgAction_AccessSet_RefusesWhatCannotBeGiven`. |
| OM-8 | A Mate's `zerops_propose_service`, `zerops_propose_env` and `zerops_propose_domain` return a `service.*`, `env.set` or `domain.add` proposal of the shape above for its application's stage or production, checked against HQ's observation of that one environment — an `env.set` carrying the running services its card restarts and the named ones that run nothing, a `domain.add` a web port of its service — and change nothing; only a Mate's project mode registers them. `TestProposeAppAction_Shape`, `TestProposeAppAction_ReadsOnlyTheTarget_OneEnvironment`, `TestProposeAppAction_Refuses`, `TestAppPropose_OverMCP_ProposesFromObservationAndRunsNothing`, `TestServer_AppProposeToolGating`. |
| OM-8a | A Mate's `zerops_propose_env secret=true` answers env request's `requested` shape with the environment and the running services its card restarts, always sensitive, never a value: a value, a key holding one or a reason holding one is refused before anything is observed and never repeated; `generate` passes only the directives the card makes as zParser does. |
| OM-9 | A Mate's `zerops_propose_mcp` returns an `mcp.add` proposal of the shape above from its own project, never carrying a secret value, and runs nothing; only a Mate's project mode registers it. Its note says finishing the card wakes the agent. |
| OM-10 | A Mate's `zerops_propose_reveal` returns an `env.reveal` proposal of the shape above naming a key in its application's stage or production or its own project, never a value, titled by the agent's plain-words label: a key, label or reason holding one is refused before anything is read, and a key its stage or production place does not hold is refused; only a Mate's project mode registers it. |
| OM-12 | A Mate's `zerops_propose_release` returns a `release.offer` proposal of the shape above carrying the `head` and `suggestion` of HQ's `releaseOffer`, and answers "Nothing waits for release" while HQ names none, or "No production yet", saying how the first release goes (it takes what is merged to `main` and merges nothing; who makes it, where and what it costs), while HQ's facts name no production, or "Production runs outside Mate" where it does. It releases nothing; only a Mate's project mode registers it. `TestClient_ReleaseOffer_DecodesWhatWaitsAndNone`, `TestProposeRelease_WhatWaits_ShapeAndNothing`, `TestAppPropose_Release_OverMCP_ProposesWhatWaitsOrSaysNothingDoes`, `TestServer_AppProposeToolGating`. |

## 3. Trust and credentials

This section states the credentials the `zcp` container holds: what zcp and the Mate's server
present, to whom, and what they never forward. The trust and credential model between a person, a
Mate, HQ and Zerops is HQ's: `zeropsio/mate-hq:docs/architecture/identity-and-access.md`.

### 3.1 The environment rule

One explicit signal: `T3CODE_ZEROPS_PROJECT_ID` set and non-empty ⇒ Zerops mode; nothing else
votes. Every Zerops-specific behaviour keys off the server config's Zerops section, never a
re-derivation of the rule. `zcp init`
sets it from `runtime.Info.ProjectID` (`docs/mate-contract.md`); a laptop, a desktop build or a plain `mate serve` never
has it and keeps every upstream behaviour untouched.

### 3.3 Credentials

Each credential below is the only one of its kind. None is written to a log, a URL, an error body or
a span attribute.

| Credential                | Bound to                                                         | Who holds it                                | Lives           | Used for                                                                                   |
| ------------------------- | ---------------------------------------------------------------- | ------------------------------------------- | --------------- | ------------------------------------------------------------------------------------------ |
| Project key `ZCP_API_KEY` | one project at `BASIC_USER` or `ADMIN`, organisation `NO_ACCESS` | the `zcp` container (sensitive variable)    | until re-minted | everything Zerops-side inside the container; the HQ link and Git access (§2.8); the container's own project read |
| Provider (AI) logins      | the Mate's current owner                                         | the container                               | the provider's  | agent runs; signed out on hand-over                                                        |

- **The project key, `ZCP_API_KEY`** — Zerops' own integration token on the project's `zcp` service,
  a sensitive service variable (`envIsolation: service`, C-14). Held by Zerops and the `zcp`
  container; zcp and the Mate's server read it there, zcp at each call. Lives as the platform keeps it; a regenerate
  changes its value. Opens the Zerops API for its project (zcp's work, §8.1's flag write, the
  Mate's own project read, §3.13) and, presented to HQ, proves "the Mate of project P in organisation
  O". HQ links only a key scoped to exactly one project: its Zerops record names exactly one
  organisation, organisation role `NO_ACCESS`, and exactly one project grant at `BASIC_USER` or
  `ADMIN`; nothing else in the record is judged. Any other key names no single project and is
  refused `key_too_wide` ("narrow the key"). HQ also refuses a key it can read in clear: it reads
  the project's and its non-system services' variables with the presented key itself, and a key
  found there in clear is refused `key_not_sensitive` ("make it a
  sensitive service variable"). The key passes HQ in memory at each first use — the
  link's first frame, a zcp call's header. When Zerops refuses the key with `401` to the Mate's
  server, the server re-reads `ZCP_API_KEY` from its env store; an unchanged value is reported to HQ
  in one link frame (`key-refused`). HQ rechecks the key and closes the link with `key_refused`
  if Zerops confirms the refusal. A changed value is a reconnect with the new key (newest wins, §3.5). zcp
  passes on a `401` it meets by asking HQ to recheck: `POST /api/mate/key-recheck` with the key in
  its usual header. HQ does not trust the caller; it runs one `/user/info` with that key at once (at most one
  recheck per key per minute) and on a definite refusal acts as for `key-refused`. A `403` does not
  trigger that recheck. An unclaimed Mate pool item carries the pool organisation's integration token as its key
  until its claim, while its env store's `ZEROPS_ClientId` names the Mate pool's organisation: neither zcp nor
  the Mate's server presents that key to HQ, which would refuse it `not_a_mate`. Its release loader asks HQ for
  versions without a key, so an unclaimed item updates like any other (`docs/mate-contract.md`, The release
  loader). The claim moves the project into its owner's organisation and writes the owner's key.
- **The profile's observe credential** — a narrow personal authorization issued by HQ,
  delivered by Mate into `~/.zcp/hq/observe-credential`, and read by zcp at every use.
  Only the Observe route accepts it, presented with the current own-project native key (§3.6).
  Same-profile processes share this authority; mode `0600` does not isolate processes of the same
  Unix user.

### 3.5 A Mate starts and links

- The Mate's server dials out; HQ never dials in. HQ's origin is the server's production default,
  overridden by `T3CODE_ZEROPS_HQ_ORIGIN`; nothing discovers HQ. The override may name an HQ at any
  address — a test environment's, one in a development project, one on a laptop, one installed
  on-premise — and the Mate and zcp work with it as with production's. zcp follows the HQ production
  runs and keeps no second path for an older one. The server re-reads
  `ZCP_API_KEY` from the live env store before every connect, so a regenerated key is presented on
  the next one.
- Every zcp process resolves HQ's origin one way (`mate.HQIdentity`): `T3CODE_ZEROPS_HQ_ORIGIN` from
  the live env store or its own environment; else production (`hq.ProductionOrigin`, the same default
  the server holds) when the live env store reads; else nobody. An unreadable store never means
  production, so a key meant for another HQ is never presented there, and a machine outside Zerops
  addresses HQ only when its environment names one. zcp sets that variable nowhere (§6.7).
- The key travels in the link's first frame after the TLS upgrade and in zcp's header (§3.6), never
  in a URL.
- HQ links every project that runs a Mate — one it holds as a Mate or as a devstage; a plain
  project (S27) runs no Mate server and only calls. Otherwise HQ closes the link with the reason
  (`not_a_mate`, `key_refused`, `key_without_project`, `key_too_wide`, `key_not_sensitive`). The service id
  the Mate names is a label: the key carries no service, and two Mates in one project would be one
  trust zone anyway.
- **One link per project, newest wins.** A new link for the project closes the older one with a
  distinct close code (`superseded`). The Mate treats `superseded` as expected, resetting its
  reconnect backoff.
- Liveness is the connection: native IPv6, JSON ping/pong and the optional advertised silence
  deadline as in §2.8. A Mate reconnects with random backoff and gets a fresh state.
  A link HQ closed refusing the key (`4401`, `4403` with HQ's code) is not redialled on that
  backoff: the same hello hears the same answer. The Mate dials again once its env store changed
  (where a new `ZCP_API_KEY` lands), when it restarts, or after 15 minutes for what the container
  cannot see (HQ holding the project as a Mate again, the token edited in Zerops).
- HQ sends the Mate's state on every link.

### 3.6 zcp's calls and git

- zcp's HTTP calls to HQ's Mate API — its state, repositories, changes, the recipe,
  the AI key, GitHub read tokens per call — present `ZCP_API_KEY` in a header on
  every call. A refusal carries the link's code: a key Zerops refuses is `key_refused` on both transports (`401` here, close `4401` on the link); a
  missing header is `project_key_required`.
- `zerops_observe` uses the fixed profile credential with `Authorization: Observe` on
  `POST /api/mate/observe`, alongside `X-Api-Key` from the current runtime
  `Identity.Key` (`ZCP_API_KEY`): the existing own-project native key proves the
  parent, never independent observation authority. Both are hidden from model inputs,
  errors and header tracing. Identity is resolved again at each tool invocation and
  the child file is read at each request. Missing, malformed, expired, revoked or
  refused authorization fails visibly without a child-only or project-only fallback.
  Setup guidance points to normal ZCP authorization and the Mate connection; no
  extra Observe consent, credential mint or runtime flag is introduced. The configured
  HQ/source identifies where to call; HQ owns the token's source/application/organisation binding and
  rejects changed placement or mismatched objects for direct HTTP and standalone zcp
  alike. Tool availability and the Mate flag confer no authority.
- git from the `zcp` container (zcp's scratch repository for a recipe proposal) presents the key the
  same way, as a header scoped to HQ's host, never stored in a git config or a URL.
- git from a Mate's dev service reaches HQ only through a relayed call — `zcp git` (§6.8) or zcp's
  own wiring (`ops.RelayedSSH`) — answered from the `zcp` container with the project key under
  `mate`, over its ssh session only, never written into the dev service (§2.8).
  A project without a Mate uses the temporary project-key exception in §6.7.
- `zcli push` of a self-deploy on the dev service runs over SSH with the key only in that command's
  environment, never `zcli login` (§10.10). The key is sent over SSH's standard input
  (`IFS= read -r ZEROPS_TOKEN && export ZEROPS_TOKEN && exec zcli push …`), so it is on no command
  line; it sits in zcli's environment, readable by the same user, for the push's duration.
- A Zerops process is read as one outcome, once (`ops.ProcessOutcomeOf`): pending, running,
  rolling back or canceling is running; `FINISHED` is finished; `FAILED` failed; `CANCELED`
  canceled; any other status is unknown. Only finished is success: a step that waited on a
  process (a pool's sleep, a preview's wake, start, stop or delete, a review build, a stage
  check, an import) treats failed, canceled and unknown as not done (a pool's sleep: §2.8f). Unknown is never read as ended, so a wait on it ends at its
  bound. The platform adapter writes the API's `DONE` as `FINISHED` and `CANCELLED` as
  `CANCELED`, and the process push is subscribed with `CANCELED`, the status a canceled
  process is pushed with (`TestProcessOutcome_BWOutcome_EveryStatusReadsAsOneOutcome`,
  `TestPoolSleep_LPSleepUnfinished_AStopThatDoesNotFinishPutsTheLeasesBack`,
  `TestPreviewPass_MRWakeStart_AStartThatDidNotFinishIsSaidWithItsProcess`).

### 3.11 The Chief

- A Chief is an ordinary Mate, linked by its own `ZCP_API_KEY` like any other; it has no credential
  of its own. The registration carries no key and no person travels in the Mate's header: HQ finds
  the live registration by the Mate's project key, and its person is the person the Chief belongs to.
- zcp reads its Chief from the state file at start (`docs/mate-contract.md`), else asks HQ, and serves org mode (§2.11). HQ
  sends the Mate its `chief` value when the registration changes, and the Mate's server restarts zcp
  when it starts or stops naming the Mate's own project (a move between other projects restarts
  nothing), so a Chief that loses its registration or its person's access leaves org mode and
  a newly registered one enters it. Rotation does not wait for background work; work running at
  rotation is lost.
- zcp's org-mode reads go to HQ: `POST /api/mate/chief/read` with the Chief's project key, body
  exactly `{"read":"projects"|"services"}`. HQ asks Zerops' private API (`GetMemberProjects`) under
  its own identity for the registered person's projects and services; no person token exists on this
  path (§2.11), so the Chief sees exactly what its person sees; a project outside that reach is
  absent. Each answer is the whole list, complete or refused, never paged: `projects` is
  `{projects:[{id,name,status,tags}]}`, the organisation's projects the person reaches; `services` is
  `{services:[{id,projectId,name,status,type,category,ports:[{port,protocol,scheme,portRouting,httpRouting}]}]}`,
  every service of those projects, the platform's own among them, `ports` always present and as
  Zerops holds them. zcp ignores unknown fields in the envelope and in each project, service or port.
  The allowlist is the organisation overview — projects, services with their
  state and ports. The organisation's people are not read (§2.11). Never environment variables,
  token lists or anything else a Zerops read could carry (non-sensitive variables read in clear, other Mates' keys among them). A
  read joins the allowlist only by the owner's decision written here. HQ's refusal `{code,reason?}`
  is shown once, in HQ's words (the route's states: mate-hq `spec/protocol.md`, Chief):

  | HQ answers                                                                                        | What the Chief's tool says                                                 |
  | ------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------- |
  | `403 forbidden` `not_chief`                                                                       | this project is no person's Chief now                                      |
  | `403 forbidden` with the person's permission reason (`not_mate_operator`, `not_active_member`, `org_not_found` — the organisation Zerops does not have, …) | the Chief's person may not operate this Chief now, with the reason |
  | `503 …`, `502 zerops_unexpected_answer`, `403 zerops_refused`, `404`, any other                   | as every HQ call: HQ unavailable, or HQ's refusal with its code and reason |

### 3.13 The Mate server in Zerops mode

- **No door of its own.** `bootstrapMethods` is the ticket only; no pairing, no Zerops token, no
  throwaway, no startup credential: nothing is minted at boot and the boot output names HQ as the
  way in. Outside a Zerops project every upstream seam stays as it was (§3.1).
- **No cookie.** No browser-session cookie is ever issued; `POST /api/auth/browser-session` refuses
  (`403 operation_forbidden` `browser_session_unsupported`).
- **Any origin, one ticket.** The WebSocket upgrade accepts any `Origin`: the socket carries no
  ambient credential (no cookie, above), and HQ's ticket is single-use, lives 60 s and is bound to no
  browser origin, so an origin check guards nothing while it would refuse a Mate opened from a
  preview or a development origin. The first frame's ticket is the only admission; no ticket or a
  refused one closes `4401`. The container no longer serves a client bundle or a sign-in page at
  `/mate/`.
- **Scopes.** A connection opened by HQ's ticket gets the standard client scopes
  plus `exec:operate` (`exec.run`: one command, `args` handed to the spawner, no shell, a non-zero
  exit a successful RPC; default timeout 60 s, cap 600 s, each stream truncated past 1 MiB).
- **No list in the Mate.** A Mate keeps no member list of its organisation, makes no member search
  and holds no member subscription at Zerops. With its project key the Mate reads only its own
  project (`GET /project/{own}`, at each Zerops websocket connect) and the organisation's `process`
  frames (one subscription, `clientId eq <organisation>`), for its own work. A failed own-project read (a timeout, a `5xx`, a
  `401`, a `400 projectNotFound`) keeps the project last read and is retried before the next
  websocket connect; a closed websocket reconnects with backoff.
- **What the server holds.** No session store, no HMAC key, no Zerops person token, no member list:
  its own project as last read with the project key, the open connections with their role and
  grant (each ticket a browser presents is redeemed at HQ in one call and kept nowhere), and the project
  key read from the env store at each connect and each read.

### Invariants

| ID    | Invariant |
| ----- | --------- |
| MS1-1 | `T3CODE_ZEROPS_PROJECT_ID` set and non-empty is the only signal for Zerops mode; nothing else votes. mate EV3. |
| MS1-5 | The WS upgrade admits any `Origin` that presents a valid ticket in its first frame; no ticket or a refused one closes `4401`, whatever the origin. |
| MS1-6 | In Zerops mode no browser-session cookie is ever issued. |
| MS1-7 | `exec:operate` is granted only to a connection HQ's ticket opened, and a failing command is a successful RPC. |
| MS1-8 | Outside a Zerops project every seam above is inert. |
| TC-3  | The key travels only in the link's first frame or zcp's header, never in a URL, and no log line carries it. Test to be written (HQ link, zcp client). |
| TC-10 | The dev service stores no git credential; its git reaches HQ only through the relay, which carries the project key over its ssh session only and is never written into the dev service (§2.8). `TestRelayOnly_HWRelayOnly_ADevServicesPushToHQLandsWithTheProjectKeyAlone`. |
| TC-11 | zcp's Chief reads its organisation through HQ with its project key, and HQ reads Zerops' private API for it under its own identity, not the registered person's kept token; the client reads Zerops with the person's token (§2.11, §3.11). mate-hq `spec/protocol.md`, Chief (S19c). |
| TC-18 | When the `chief` of the link's `state` frame starts or stops naming the Mate's own project, the Mate's server restarts zcp with the background-work loss of §3.11; any other change of it restarts nothing. z3 test RH-CHIEFSAME. |
| TC-21 | When the Mate sends `key-refused`, HQ drops the key and closes the link. When zcp asks `POST /api/mate/key-recheck`, HQ verifies the key itself, at most once per key per minute, and cuts it off on a definite refusal. zcp `internal/hq/keyrecheck.go`. Test to be written (Mate server, zcp client, HQ link). |

---

## 5. What zcp gives a Mate's surfaces

### 5.6 Browser surface

One browser, in the container, owned by zcp. The agent drives it through `zerops_browser` (a
bounded batch; §0 rule 3); the user sees the same browser two ways, both through the mate server
(§0 rule 2), and zcp knows nothing about either viewer.

- **The card.** A `zerops_browser` call with `screenshot: true` returns the PNG as a second MCP
  content block; Claude Code forwards it (measured: ~300 KB base64 at the default viewport).
- **Whose call it is.** The daemon's frames carry no call (`{type, seq, data, metadata}`) and
  `default.target` is agent-browser's own, so zcp names the tool call that holds the browser in
  `/run/zcp-browser/default.call`, beside the stream's port, and Mate puts the live frames on that
  call's card only. The file is `{"callId","client","since","targetId"}`: `callId` is the calling
  client's own tool-call id from the `tools/call` request's `_meta`, verbatim — Claude Code sends
  its `tool_use` id (`toolu_…`) as `claudecode/toolUseId` (recorded from Claude Code 2.1.326);
  `client` is the `clientInfo.name` of the client's `initialize` (`claude-code`); `since` is when
  the call took the browser, in ms since the epoch; `targetId` is the CDP target of the call's own
  tab, the one its setup opened, absent when agent-browser's answer names none (0.39.1's `window
  new`, a `fresh-context` call). A call holds the browser from the moment it holds the
  container-wide browser lock and has its tab until its tabs are closed or, on a recycle, the
  browser stopped. zcp writes the file once the call has its tab, as a private file (`0600`)
  beside it renamed over it, so a reader sees one whole file, and removes it as the call's release
  ends, however the call ended — clean, a deadline, a cancel, a wedge or a recycle — before the
  next call can take the lock: two calls never share it. A call that takes the lock first removes
  whatever is there, so a file left by a zcp that died mid-call lasts until the next call takes
  the lock or the service ends (`/run/zcp-browser` is its `RuntimeDirectory`; the daemon's idle
  exit, the hour's age). No file means nobody is driving or the client sent no id: zcp never
  publishes a guessed or generated id, a client whose `_meta` names its call under no key zcp
  knows publishes none (zcp logs the keys it sent), and `zerops_verify`'s render check publishes
  none. Only Claude Code is known to send one; every other agent's card keeps its
  placeholder until its key is recorded. `targetId` stays on the call's own tab while the walk
  follows the call's popups (§2.6b): every tab active in the call's turn is the call's, so every
  frame streamed while the file names the call is that call's, whichever of its tabs it shows.

### 5.7 Data surface

One data console, in the container, owned by zcp.

- **The process.** The mate server spawns `zcp studio console serve` on the first request that
  needs it, one child per server, with stdin and stdout as pipes; the process contract — ready
  line, loopback bind, bearer, stdin-EOF shutdown — is `spec-dataconsole.md` §4, not restated here.
- **Read-only.** `--allow-writes` is not passed, no write token is minted, and every
  mutating route is refused by the console itself.
- **Credentials.** A service's plain values come from the Zerops API; a value the API withholds
  from the Mate's project-scoped key (a password, a secret key) is read from the container's live
  env store as `<hostname>_<key>`, each time a connection to the service is built, so a database
  added later works without a restart of anything; a withheld key the connection never reads
  refuses nothing. A service whose `envIsolation` does not admit the container answers
  `no_credentials` (`spec-dataconsole.md` §7.2), naming the service, never a value.
- **Studio.** The Mate runs its own console. The editor extension runs only outside a Mate.

This stays inside §0 rule 3. zcp learns nothing about mate here: the console is a CLI subcommand
mate spawns, not a layer zcp grows for it, and it is not configured through `zcp init` or the unit
contract (`docs/mate-contract.md`). Every zcp the fleet runs has the `console` command; one without it fails to start
the console like any other cause, and reads `unavailable`.

### 5.8 The vault — a project's variables

A Zerops project's variables, in the client: one **Shared** vault per project (the project's env,
named so because "project" is HQ's word) and one per service (its own variables), each value plain
or sensitive. A service's zerops.yml `run.envVariables` is what its container reads; the vault holds
the values those entries reference.

- **The Mate asks for a value only the person has.** `zerops_env action=request`
  takes the key, a `label` (what the value is, in people's words) and a one-line `why` (both
  required), the vault (`project=true` for Shared, else `serviceHostname`) and `sensitive`. It
  writes nothing and answers at once: `requested` (key, label, why, scope, sensitive) or
  `alreadySet`, telling the agent to say only why, in one sentence. Mate's engine records a `vault` request on that call,
  open after the turn ends, and the conversation reads as waiting on the person until it is
  answered. The person's client writes the value to the vault as them; the engine is told only
  saved or declined, records who and when, and the agent hears `saved to <vault>/<KEY>` or
  `declined` in a run of its own, a wake joining the run that asked. The value never enters the
  engine's records, a log, the agent's context or HQ. A `set` answer names the vault its `stored`
  keys went to in the request's own fields (`scope`, `serviceHostname`), so an open ask for a key
  the agent stored itself matches it by key and vault; a `set` that zcp answers as an error, its
  write process FAILED or CANCELED or a write refused, closes no ask, and neither does a `stored` key
  with `empty: true`, which still has no value (`TestEnvWrite_EWEmpty_AnEmptyValueIsMarkedEmpty`). zcp `TestEnvSet_AStoredKeysAnswerNamesTheVaultItsRequestNamed`.
  The why is at most 280 characters, the engine's own cap, so the person reads all zcp takes — what the value
  is for and where they find it — and `zerops_origin`'s why takes the same.
- **Replacing a wrong saved value, asking once, restarting after the save.** A key the vault holds answers `alreadySet`, and that answer
  names the way to replace it: `replace=true` with `replaceWhy`, one line on what is wrong with the
  saved value. Then `requested` carries `replace: true` and a why of `<why> — replacing the saved
  value: <replaceWhy>`; the person's card already writes over a held value (`open` with `held`), and the saved value stays until they save. The engine's `request-opened`
  opens no second card for a vault ask whose key and vault match a card still open.
  A Mate's zcp records each ask it opens (`<stateDir>/vault-asks/`, never
  a value) and, while it is open, answers a request for that key and vault as any request,
  `requested: {…}`, plus `alreadyAsked` (when the open ask was made, RFC 3339), its next step
  telling the agent the person's prompt is already open and not to ask again. No version gate: a
  client older than the dedupe draws a second card for a repeat (it draws one from any
  finished answer without `alreadySet`) until it updates, accepted as mild. An ask counts as
  answered once the vault holds the key written since it was asked (another row, or the held row's
  `lastUpdate` later); a decline the server tells zcp stays on the record, so a
  repeat answers `declined` (when, RFC 3339) and asks nobody
  (`TestAskDeclined_AskDeclined_ADeclinedValueIsAskedForAgainOnlyOnPurpose`); zcp compares a record and
  rewrites or removes it under one lock of the directory, so an ask another process made meanwhile stays
  (`TestVaultAsk_ASKDECLINED_AnAskMadeWhileAnOlderOneIsSettledStays`); `again=true` asks after a message said declined, and `action=delete` of a Shared key only asked for forgets the ask, one already declined staying declined, so no Draft brings it (B-11).
  Such a delete answers `withdrawnAsks`, one `{key, scope}` for each open request it closed, on which the engine closes
  those cards; a delete Zerops refuses closes none (`TestEnvWrite_ETWithdrawn_ADeleteNamesTheRequestsItClosed`). A person who says no in
  the chat instead of on the card is a decline too: `action=withdraw` with the key and vault of the request keeps it on
  the record the same way and answers `withdrawn` (`key`, `scope`, `serviceHostname`), on which the engine closes the
  open card and wakes nobody; `zerops_propose_env withdraw=true` does it for a secret, naming its `environment` too
  (`TestEnvWithdraw_AskWithdrawn_ANoInTheChatClosesTheRequest`). The save writes the vault
  from the person's client and the engine words the `saved` message, so zcp never sees it.
  The person's client restarts the running readers. The `saved` answer lists successful restarts
  (`restarted`) and any failure with its reason (`notRestarted`). A failed restart offers Try again
  and Finish without restart.
  `requested` names the `readers` and the live runtimes the card restarts on save
  (`restartAfterSave`). The agent is told to restart none of them itself. The service running
  the session is never among them, nor a service that has the key only by its name, which is named instead. Detail: spec-zerops-env-lifecycle §7. Additive both ways: an
  older mate ignores `replace`, `alreadyAsked` and the other new fields.
- **A secret for stage or production.** `zerops_propose_env secret=true` (§2.11)
  answers the same `requested` shape with an `environment` (`kind`, `projectId`, `name`) and the
  `restart` services, so the engine opens a `secret` ask, the vault ask's sibling: its card writes into that
  environment's vault with the person's own access to its project, restarts the named services,
  and answers saved or declined. A card open for a key and vault matches only an ask for the same
  environment, a `set` answer, which names this Mate's vault, never settles one, and neither does a
  saved answer naming another project. Whether an open ask's value was set meanwhile, by whomever, the server
  asks `zcp ask held` (docs/mate-contract.md, The value asks).
- **The organization's AI key, for an app.** In a Mate, `zerops_env action=ai-key`
  asks HQ for the organization's key as the Mate (`POST /api/mate/ai-key`, one bounded try) and
  sets it in the Shared vault: the key sensitive under the variable HQ names (`NEBIUS_API_KEY`),
  its base URL plain beside it (`NEBIUS_BASE_URL`), restarting their readers unless `skipRestart`.
  It answers the provider and the names only; the key never enters the answer, an error, a log or
  the agent's context. HQ's `404 no_key` answers that an Owner or Admin sets it in Mate's settings
  as the organization's Model key; HQ not answering or refusing the key sets nothing and says so.
  When the person names another AI provider, the agent builds with that one and asks for its key with
  `action=request` (a secret card); it never proposes a provider itself.
  Outside a Mate the action does not exist. The answer has an AI feature read the two as
  `OPENAI_API_KEY: ${NEBIUS_API_KEY}` and `OPENAI_BASE_URL: ${NEBIUS_BASE_URL}`.

### 5.8a The Mate's own vault

A Mate has a vault of its own: values only the Mate reads — a test sign-in, a key for its own
tools. No app reads them, they never travel to a stage or production, and they survive a rebuild of
the Mate's container. An agent that must sign in somewhere to check its work, with an identity it
cannot make itself (Google, GitHub, Zerops), needs a credential that belongs to the agent, not to
the app: the app's vault is the wrong home (apps read it, and it is listed as the app's value), and
a file in the container's home is lost on a rebuild. The person gives a value on the same ask card
as any other vault value, sees it listed in the Vault, and can change or remove it there.

- **Where it is stored.** No new storage: the user variables of the Mate's own container service —
  the `zcp` service of its project, the service zcp runs in — minus the hidden names below. The
  platform holds a service's variables through a restart and a redeploy (the project key lives
  there), and writes a changed one into the container's live env store
  (`mate.LiveEnvStorePath`) a few seconds after the write (5–10 s measured,
  `spec-zerops-env-lifecycle.md` §5), with no restart; a process started earlier keeps the env it
  started with, the Mate's server and every agent it runs among them (MD-8). The project isolates
  its services' variables (C-14): the container reads theirs, and no service is handed the
  container's — an app reads one only where its own zerops.yaml names it as
  `${<container>_KEY}`, which nothing writes.
- **The hidden names.** Two rules keep a name out of the Mate's own vault (C-15). The first holds
  in every vault: the names Mate and zcp keep for themselves, `ZCP_*`, `MATE_*`, `GITEA_*` and
  `GIT_TOKEN` (§5.8, `ops.IsVaultHidden`). The second holds in the Mate's own vault only: the
  container's own machinery, which Mate and zcp wrote on the container for themselves under other
  names — prefix `T3CODE_` (the Mate server's launch environment), the exact name
  `VSCODE_PASSWORD`, and suffix `_LEASE_TOKEN` (zcp's pool bearer references, `<pool>_LEASE_TOKEN`)
  (`ops.IsOwnVaultHidden`). In the Shared vault and in an app's vault the names of the second rule
  are ordinary. A hidden name is never listed, never asked for, never written or removed through
  `mate=true`, and never handed out by `zcp with` or `{{env:KEY}}`. What does list is what a
  person or the Mate put there for the Mate's tools.
- **The wire does not change.** `zerops_env action=request mate=true` answers the service ask of
  §5.8, `requested: {key, label, why, scope: "service", serviceHostname: <the container's
  hostname>, sensitive}`, which the Mate's engine already passes on as the ask `{kind: "vault",
  scope: {kind: "service", hostname}}`: no new ask kind, no new scope, no new field, no version
  guard. The client tells the Mate's own vault by the service (`isZcpService`), never by a hostname
  literal and never by a flag from zcp. zcp's record of the open ask is the service ask's
  (`service.<hostname>.<KEY>.json`).
- **The target.** `mate=true` is `zerops_env`'s third target, beside `serviceHostname` and
  `project=true`, and the one way zcp names the Mate's own vault: for `get`, `set`, `delete` and
  `request` it resolves to the service zcp runs in. It is offered only where asks are (a Mate's
  zcp, §5.8): elsewhere the schema does not list it and a call with it is refused. With
  `project=true`, or with a `serviceHostname` that is another service, it is refused as invalid
  usage, and so it is on `ai-key` and `generate-dotenv`, which take no vault to name. `get`
  answers keys only, the hidden names left out; `set`, `delete` and `request` refuse a hidden
  name before anything is written or asked, and `set` and `delete` refuse, by its place and
  never by its text, an entry whose key is not a key's name (a leading space would carry a
  hidden name past the rule; a `delete` entry is the name alone). A call that names the
  container's hostname by hand, without `mate=true`, is a call on that service's variables as it
  was before this section: every name listed, written and removed, the readers looked for, the
  words of §5.8.
- **Nothing restarts, and the words say how the value is used.** No service is restarted for a
  `mate=true` key and none is named to restart: `set`, `delete` and `request` plan no restart, read
  no service's deployed entries for it, and `requested` carries no `readers` and no
  `restartAfterSave`. No answer says that nothing reads the key or that it belongs in
  `run.envVariables`: the next step of a `set`, of `requested` and of `alreadySet` says the value
  is the Mate's alone and no app reads it, that a process started earlier keeps its env, and how
  it is used — `{{env:<KEY>}}` in a `zerops_browser` command for a page, `zcp with <KEY> --
  <command>` for a command — and a `set` and `requested` say that it is in this container a few
  seconds after the write with no restart. They say how a command gets the value: `zcp with` puts
  it in the command's environment, so the command is a script or program that reads it there, or
  `sh -c '…"$KEY"…'` in single quotes; a `$KEY` on the same line as `zcp with` is expanded by the
  calling shell, which is the one that does not have it, and arrives empty.
- **One reader of the live store.** `zcp with` and `zerops_browser` take a value from the
  container's live env store through one function (`ops.LiveEnvValues`), read at the call, with
  one set of refusals, each made before anything runs and none carrying a value: what stands
  where a key's name belongs is not one (letters, digits and `_`, no leading digit; never
  echoed, since it may be a `KEY=value`); a hidden name of either rule; a key the store does not
  hold; a store that cannot be read (only the system's error on the file is quoted, never one
  from its content). It serves any other key the store holds, so a project's value is used the
  same way. Both run in every zcp container, and their words follow where zcp runs: in a Mate a
  key the store does not hold is not saved yet (an open ask waits for the person), was saved
  moments ago, or was never asked (`zerops_env action="request" mate=true`); in a container that
  is no Mate, which has neither that ask nor `mate=true`, it is a variable this service does not
  have, set with `zerops_env action="set" serviceHostname=<this service>` or by the person
  where the project's values are set.
- **`zcp with <KEY>[,<KEY>...] [--] <command> [<args>...]`** runs one command with the named
  values (`cmd/zcp/with.go`). It sets the named keys in the command's environment on top of the
  caller's and replaces itself with the command (`execve` on unix; elsewhere it runs the command
  as a child and exits with its code): stdin, stdout, stderr, signals and the exit code are the
  command's. zcp writes nothing to stdout itself and runs before CLI telemetry, as `zcp run` and
  `zcp git` do (§6.8, §6.9). A refusal, and a call with no command, is one line on stderr with
  exit 2. Its other codes are a shell's: 127 for a command that is not found, 126 for one that is
  there and cannot be run — a file that is not executable, by its path or the first of its name
  on `PATH`, a directory, or one the system refuses to start. An executable script with no `#!`
  line, which the system refuses as a program, is run with `/bin/sh` as a shell runs it.
- **`{{env:KEY}}` in a `zerops_browser` command** (`internal/ops/browser_env.go`,
  `browser_script.go`, `browser_redact.go`, `browser_match.go`) is how a value reaches a page,
  where sign-ins happen. In any argument of a `commands` element, every `{{env:KEY}}` — a whole
  argument or inside one — is replaced with the value the store holds under KEY, once: a value
  that itself holds placeholder text is not read again, and the call's `url` is not searched.
  A command is read as agent-browser reads it (agent-browser 0.38, `clean_args`): its global
  flags, and the argument after one that takes a value, are taken out wherever they stand, so a
  flag is never taken for the command's name nor a flag's value for one of its arguments. Where
  an argument is JavaScript the page runs — an `eval` step's source, all its arguments joined
  with a space as agent-browser joins them; the argument after a `wait`'s `--fn` or `-f`, unless
  `--url` or `--load` makes it another wait; the value of `--restore-check-fn` — the placeholder
  stands inside a quoted string, single, double or backtick, and the value is escaped so that
  the string is exactly the value (the backslash, the three quotes, `$`, line ends and control
  characters); anywhere else it stands as it is. The whole call is refused before the browser
  is asked for: by the store's reader (above); for a placeholder in JavaScript that is not plain
  content of a string literal — in code, after a backslash, inside a template's `${…}`, in a
  comment, which is read as a page reads a classic script (`//` and `/* */`; `<!--` anywhere in
  code; `-->` that begins a line, after nothing but white space and comments; `#!` at the very
  start; a line ending at LF, CR, U+2028 or U+2029) — or where zcp cannot tell (after a `/` in
  code that opens no comment and may open a regular expression; in a `'` or `"` string that
  runs into a line end; in an `eval -b` source, which is base64), since the page's own syntax
  error would quote a piece of the value; and for a value longer than 4096 bytes
  (`browserValueMaxLen`), which is more than the search below is bounded for. The result never holds a substituted value where zcp can tell:
  - **The echo is the input.** A step names its command as it was written, byte for byte: zcp
    puts the caller's own command back by its place in the batch and never searches it. Every
    text zcp itself composes about a step — one that got no answer, one it did not run — names
    the command as written too, so neither the length of a value nor a way of escaping it
    matters there.
  - **Text from the browser side is searched.** What agent-browser and the page gave back —
    each step's result (every string and every number, and every key below the names
    agent-browser itself wraps a result in: an eval's value, a storage's keys) and error, and
    agent-browser's stderr — has each substituted value of at least six bytes replaced by its
    placeholder before zcp reads or composes anything from it: `steps`, `errorsOutput`,
    `consoleOutput`, `networkOutput`, `message` and the `fullResult` file are made from that.
    Values that overlap in a text are replaced together.
  - **The value as a browser hands it back.** A value is searched for as it is stored and as a
    page returns it once it was typed in: trimmed of the whitespace around it (an e-mail field
    trims), with its line breaks removed (a one-line field strips them), with every line break
    as LF (a textarea) and as CRLF (a submitted form), and each of its lines on its own (a
    snapshot gives one text per line) — each of these where it is at least six bytes.
  - **The forms found.** The characters of any of those in order, each one as itself; as a JSON
    or JavaScript string escapes it — `\"`, `\\`, `\/`, `\n` and the other short escapes, `\'`,
    `` \` `` and `\$` as an eval was given them, `\uXXXX` for any character with each hex digit
    in either case (a surrogate pair where it takes one), `\xHH` for one up to U+00FF — and so
    again inside JSON, up to three levels in all (JSON inside a JSON string inside a JSON
    string), a quote, a slash, an apostrophe, a backtick and a dollar escaped again or not at
    each level. Each byte of any of these stands as itself; as its `%HH` escape in either hex
    case, a space also as `+` — every percent-encoding of the value, whichever characters the
    encoder chose to escape; or as the HTML entity of its character: named for `&`, `<`, `>`,
    `"`, `'` and the no-break space (`&amp;`, `&lt;`, `&gt;`, `&quot;`, `&apos;`, `&nbsp;`), or
    numeric, decimal or hexadecimal with any number of leading zeros (`&#39;`, `&#039;`,
    `&#x27;`), for any character. A hex digit of an escape (`\uXXXX`, `\xHH`) is a byte of it
    that is not itself searched as an entity, since no encoder writes one so.
  - **Not redacted.** A form under six bytes in text from the browser side (it would be a
    common fragment of ordinary output — a short word, a number — and redacting it would shred
    the result while protecting nothing a guess does not find); any transformation not listed —
    base64, a hash, a change of letter case, another normal form of Unicode, another encoding,
    one of the listed ones applied where the list has it once (a percent-encoded entity, a byte
    percent-encoded twice, a fourth level of JSON), the value reordered or cut inside a line;
    a value the page kept — in storage or a cookie of the warm context — that a later call
    reads without naming its key, since a call knows only the values it substituted, also
    after a browser restart, as the kept sign-in carries it into the next browser (§2.6c)
    and onto the container's disk; and a
    screenshot, which is pixels — a password field shows dots, and a secret typed into a
    visible field is in the picture.
  - **The search is bounded, and what was not searched is not returned.** The text is read
    once: every reading of it that is still the beginning of a value is followed, and readings
    that have come to the same place are one. Its work is counted — a step per character read,
    per reading a character moves and per reading it makes — and one call has a hundred
    million steps (`browserRedactBudget`), a second or two of work; an ordinary megabyte of
    output takes a few million, and only a value that repeats one character against a text of
    that character comes near the bound. When the search does not finish, the result withholds: every step
    keeps its command as written and whether it succeeded, a failed one says its error is
    withheld, there is no step result, no `errorsOutput`, `consoleOutput` or `networkOutput`,
    and `message` says that text from the browser side was withheld and how to read it (fewer
    or shorter values, less output); whether the browser goes back warm is still read from the
    answer as it came (a CDP wedge, a spent fork budget). A capture that was cut at its cap —
    agent-browser's stderr at a megabyte — loses its end from where a form of a value may have
    begun: a reading of one still under way, or an escape the cut left unfinished that may have
    spelled a value's first character (a `%`, a `%` and one hex digit, a `&` and the beginning
    of an entity without its `;`), so no part of a value the cut went through remains.

  The tool says the screenshot rule where a screenshot is asked for (its `screenshot`
  parameter) and the rest where commands are written (its `commands` parameter): that the
  value comes back as the placeholder, what is not hidden (a value under six characters, one
  the page changed beyond trimming and escaping, one the page kept that a later call reads
  without naming it, even after a browser restart), what is refused before the browser opens,
  and that in JavaScript the placeholder goes inside a quoted string. Its description, at
  Claude Code's 4096-unit cap, only points there.
- **Checking behind a sign-in.** A Mate's AGENTS.md has one short block for it
  (`templates/agents_own_vault.md`, Mate-gated like the other blocks of §2.0): work behind a
  sign-in is checked signed in with an account made for testing; when the person said they check
  sign-ins themselves the agent asks for no account; it never asks for the person's own sign-in,
  never in the chat, and never prints a value; and it reads the playbook
  `zerops://playbooks/sign-in-check` before asking for a test account. The playbook
  (`internal/knowledge/playbooks/sign-in-check.md`) carries the procedure: where the app owns its
  users the agent makes a test user itself; where the identity comes from elsewhere it asks for an
  account made for testing — one with access to nothing that matters — with `zerops_env
  action="request" mate=true`, each thing the sign-in takes as a value of its own (an e-mail as
  `TEST_EMAIL`, not sensitive; a password as `TEST_PASSWORD`), says so in the why, uses a value in
  a page with `{{env:KEY}}` and in a command with `zcp with` — a program that reads its
  environment, or `sh -c` in single quotes, never a `$KEY` on `zcp with`'s own line — and never
  prints, logs or commits it.

### 5.9 Pages — the agent shows a page in the conversation

A Mate's agent shows a chart, a comparison, a plan or a gallery as a self-contained HTML page the
person sees inline, above its final reply. The page crosses the seam as a file, never as tool text:
a page with its pictures inlined runs to megabytes, and a tool result reaches the model.

- **zcp.** `zerops_publish_page` (Mate-gated, §2.0) takes a `title` and the page as `html` or as a
  `path` in the project. Every local picture an `<img src>` in the markup or a CSS `url()` in a
  `<style>` element or `style` attribute names is inlined as a `data:` URI, and every local font an
  `@font-face` names (WOFF2, WOFF, TTF, OTF, by its magic bytes); a script's, a comment's or a CSS
  comment's text is never read, since a bundle's `url(` or a template's `<img src="${x}">` is code.
  A file must be a regular file in the project — its directories' links resolved, never a link
  itself, a FIFO or a file outside it. A picture must be at most 40 million pixels
  (`ops.PageMaxPixels`, checked before it is decoded; a GIF's frames counted together) and decode whole as PNG, JPEG, GIF, WebP or
  BMP — inlined re-encoded from its pixels (WebP and BMP as PNG), so nothing but the picture rides
  along — or parse whole as SVG, entities a DOCTYPE declares passed over, never expanded; a file
  that is no picture is refused, so a secret renamed `.png` never rides along, and a path that is
  not there is named. A picture in a format nothing in zcp decodes (AVIF, ICO), a reference that
  names no file (`{{ logo }}`) and every remote resource are listed back as ones that will not load
  (`page.wontLoad`). The page, inlined, is at most 8 MiB (`ops.PageMaxBytes`), every file read
  counted against it as it is read. It is kept as `<stateDir>/pages/page-<digest>.html`, the
  digest of its title and content, for a week (`ops.PageKeepFor`); the result names the file (`page.file`, with `id`, `title`, `bytes`) and how
  to look at the page first.
- **mate.** Recording the call on its engine, the server reads `page.file` once into its own asset
  store — opened without following links, only a regular file named `page-*.html` in the session's
  own `.zcp/state/pages`, at most 8 MiB — so the page outlives zcp's copy.

Additive both ways: an older mate shows the call as any zcp call, and an older zcp has no tool.

**A link for somebody outside.** `zerops_artifact` (Mate-gated, §2.0, and only with an HQ) publishes a file or a
folder of the project as an artifact, at a link anyone who holds it can open, and updates or withdraws one this Mate
published (`zeropsio/mate-hq:spec/artifacts.md`). HQ alone holds the artifact service's credential; zcp uploads to HQ
with the project key. A folder's hidden files and links are left out and named (`leftOut`), since anyone with
the link reads what is published. The result carries the artifact as HQ answers it (`artifact`: `id`, `url`,
`title`, `expiresAt`).

### 5.10 The origin — the agent asks where a repository's code is kept

When the person gives a repository to develop, the Mate's agent asks where its code is kept, the
sibling of §5.8's ask for a value. Two answers: **kept on GitHub** — HQ mounts the repository
through its GitHub App and mirrors it both ways, alone pushing there — or **kept in Mate** — the
repository is only followed, a fetch-only `upstream`. Either way the checkout's `origin` is the
repository in HQ (*HQ alone pushes to GitHub*, below). A repository outside GitHub, or one HQ
reaches with a person's token, is only ever followed. The person picks in HQ themselves; no token
crosses the conversation.

- **zcp.** `zerops_origin action=request` (Mate-gated, §2.0) takes `url`, the repository's https
  address (canonical, `topology.CanonicalRepoURL`), `repo`, the repository in HQ where the code will
  live, and a one-line `why`. Use the plan's repository (for one part, its name, such as `app`), or
  the dev service's hostname in a project without a pool. zcp resolves the hostname of either half
  of a wired pair to the repository in its record. A URL carrying a credential,
  a query or a fragment is refused, and no refusal echoes the URL; an address past `owner/name`,
  a page inside the repository, is refused asking for the repository's address. No input takes a
  token. It writes nothing and reads the Mate's state (§2.8) once: `connected` (`origin`; `repo`, the
  HQ repository holding it), nothing asked, when `url` already is the origin of `repo` in HQ's
  `repos`, or else of another repository of the application, which the answer names as where the
  code comes from: in that repository's own working copy when this project has one, else fetched
  into `repo`'s from HQ's `/git/<orgId>/<appId>/<name>.git` — also when the person keeps that
  repository's code on GitHub:
  HQ's `main` is GitHub's default branch while the two follow each other — since an application's
  repository can be a sibling Mate's and name no host here — compared by
  `topology.SameRepoURL` (canonical form, any case). While HQ cannot reach that origin on GitHub
  (`repos[].origin.main` is `stopped`), the answer is never `connected`: for `repo` itself, unless another repository has an open ask for the address, it is
  `requested`, so the card that reconnects GitHub stays, and says why and that a person restores
  it, a suspended, replaced or unsealed app in HQ's own sentence. A stopped address can belong to a different repository now. It cannot select the old
  repository for a plan or release, or prove which history runs. Only an open ask for that
  address gives another repository the answer `asked`. Otherwise
  `requested` (`origin`: `url`, `repo`, `why`), telling the agent to say only why, in one sentence,
  and end its turn. Both answers say how the code comes in, through `zcp git <alias>` in a lease
  of the repository's dev pool or `zcp git <host>` in the dev service (§6.8), including a
  code-volume pair's checkout. First comes `main` from the checkout's origin, a
  checkout holding only HQ's seed moving onto it, one sharing history merging it, one with work
  sharing none keeping that work on its branch `own-history-<commit>` and moving onto it — each read
  the decision rests on an assignment chained with `&&` (`n=$(zcp git <host> rev-list --count HEAD)
  && …`), so a failed call stops the take before anything is decided. Then per pick — kept on
  GitHub, the checkout's origin stays its repository in HQ (below), never GitHub and never a second
  remote, and work goes on a branch of the agent's own, pushed to that origin, its change opened
  after the push (`open-change`): HQ puts the branch on GitHub and opens its pull request, and the
  person merges it in Mate, so neither the agent's own `gh pr create` nor a push of its own to
  GitHub, which `zcp git` refuses (§6.8), is where the work ends; kept in Mate, the same shell adds
  the repository as `upstream` with its push URL `no_push`. A `connected` answer gives the way HQ's
  `repos[].origin.mode` says the code is kept (`github` or `follow`). No answer has the agent
  point `origin` itself. A `requested` answer also names how the agent takes the ask back. A
  `requested` answer for a GitHub address says that, connected, HQ takes the repository's `main`
  from GitHub, so the agent never clones it in and merges it, nor merges HQ's initial commit into
  its history, and that its own setup goes in after it as an ordinary change — on GitHub a pull
  request, merged by squash; kept in Mate, HQ brings the code in as `main` itself (the branch the
  person named, else the default branch), so the agent takes it from HQ, cuts its own branch from
  `main`, and never pushes that code as a branch of its own or copies it in. Kept in Mate is the
  person's answer, never a withdrawal. A repository followed outside GitHub, whose `main`
  HQ does not take, comes in that way too while `main` holds only HQ's initial commit
  (`git fetch upstream HEAD`, its branch cut from `FETCH_HEAD`), and `git fetch upstream HEAD` with `git merge FETCH_HEAD`
  takes its new work in only after that: the origin's default branch is fetched by `HEAD`, never
  named `main`, since it may be `master` or `trunk`. An ask whose address another open ask names
  for another repository asks nothing: its `asked` answer names that repository, the one the
  address's code comes into (and the branch that ask brings, when the request names
  another). If its connection stopped, the agent can withdraw the ask and request the address again.
  Otherwise the agent can also plan parts there. An ask that HQ shows answered ends. An address outside GitHub has one possible answer, so it asks nothing: zcp records it
  as kept in Mate for the repository, with its branch or tag, answers `answered` (`origin`: `url`,
  `repo`, `why`) and says how the work goes on. One already kept in Mate for another repository is
  answered `asked`, naming that repository; an open ask of another address, which holds the plan, is
  named. A withdraw takes zcp's own record back, with `repo` or without, never an answer the person
  gave on a card (OR-ONCE). The tool's description says the ask comes before a repository's code does.
- **A branch is asked with its address.** `ref` names the branch or tag the person named (a url of a branch page, `…/tree/<branch>` or GitLab's `…/-/tree/<branch>`, gives it too, and a `ref` beside it must be the same); `requested.origin.ref` carries it to the card, which names it, and kept on GitHub the answer starts the agent's own branch from it, never from `main`: the ref is fetched by its name (git resolves a branch or a tag) from GitHub's address, since HQ's mirror holds its default branch alone, and the branch cut from `FETCH_HEAD`; kept in Mate, HQ's follow brings that ref in as `main` itself, so the agent's branch starts from `main` and the ref's new work is merged from `upstream` by its name (`fetch upstream <ref>`, `merge FETCH_HEAD`); an address outside GitHub, which HQ does not take, comes in from the ref as a branch of its own. A ref git would not take as a branch name is refused; a withdraw takes the branch page the request took.
- **A raw git build is refused.** Inside a Mate, `zerops_import` refuses a document with a runtime
  service carrying `buildFromGit`, any host and any address, before anything of it applies (its
  project block included), naming the services alone (a build address can carry a credential), the
  ask (`zerops_origin action=request`) and the plan: such a service builds outside every repository
  of the application, so it is neither answer and Mate's Code, Drafts and Stage know nothing of it.
  A part in a Mate is born by the plan (§3) from a repository in HQ. A Mate's own dev tool built
  from its public recipe (a mail catcher or a database UI, such as the bundled mailpit) is no part
  and imports. The document is read once, as the import applies it. zcp
  `TestImportTool_IMGitBuild_RefusesAGitBuildIntoAMate`.
- **Withdraw.** `zerops_origin action=withdraw` takes `url` (required: the address as it was asked,
  checked and canonicalised as a request's) and `repo` (optional: the HQ repository the ask named,
  resolved as for a request). The agent withdraws an ask it no longer needs — it re-planned, the
  repository was retired, it asked by mistake — instead of telling the person in chat that a card is outdated (the
  tool description and every `requested` answer say so). It ends zcp's record of the ask (below),
  writes nothing else and asks HQ nothing; it
  answers `{"withdrawn":{"origin":{"url":"<url>","repo":"<repo>"}},"nextActions":"…"}` —
  `withdrawn.origin.repo` is the repository the withdrawn ask named (never `connected.repo`, the one
  already holding an address), absent without `repo` — and Mate closes the card of that ask, or of
  every ask naming the address when `repo` is absent. A later `connected` answer for the same address
  closes an open ask too (`connected.origin.url`). zcp `TestOriginWithdraw_AnswersWhatItWithdrew`,
  `TestOriginAsk_ORAskHeld_HeldUntilAnsweredOrWithdrawn`,
  `TestOriginWithdraw_BadInput_Refused`, `TestOriginRequest_NamesTheWithdraw`,
  `TestAnnotations_OriginTool`.
- **Connected, the realignment comes with the answer.** The `requested` answer for a GitHub address
  tells the agent, once the person's pick says kept on GitHub, to send the same request again before
  working on it. That `connected` answer (the address already the asked repository's origin, kept on
  GitHub) reads the application's repositories with their remotes then (`GET /api/apps/:appId/repos`)
  and, while the repository's remote reads `divergedSince`, carries the realignment below in the same
  words the pass gives; in step it carries none, and an unread list says develop's start tells it. The
  engine's wake on the person's pick is the agent's only news of the connect, and no pass runs with
  it. zcp `TestOriginAnswer_ORRealign_ConnectedCarriesTheRealignment`.
- **Nothing lands while the ask is open.** zcp issues the ask, so zcp holds that it is open: a
  `requested` answer records it per repository (`<stateDir>/hq/origin-asks/<repo>.json`, 0600; an
  ask that cannot be recorded is not made). One address has at most one open ask.
  A `connected` answer ends it. Withdrawal ends only asks for the named address, optionally limited to one repository. A repository HQ
  cannot reach on GitHub (`origin.main` is `stopped`) answers no ask. While it is open, the pooled birth
  neither asks Core to land the seed nor writes a Draft's setups in that repository: Mate's own first
  commit landed before the person's code comes in leaves `main` a history the code's never shares,
  which no mirror follows. At that decision it reads the Mate's state then (no cache): only HQ's record ends
  the ask — a state naming the asked address as the repository's origin, kept on GitHub or kept in
  Mate and followed, ends it and the birth goes on, as does a repository mirrored to GitHub, whose
  state names the mirror's address and whose `main` HQ guards itself; any other state (another
  address only followed, none), or one that did not read, refuses the plan with nothing opened,
  written or imported, telling the agent to wait for the person's answer or remind them of the card,
  never to land around it, and to withdraw the ask only when the code no longer comes in at all.
  Kept in Mate is never a withdrawal for GitHub: the card answers it only after HQ's follow did, and
  a follow only an Owner or Admin may record holds nothing until one of them records it, whatever a
  member picked; the agent tells the person that an Owner or Admin records it, never that the code
  is kept in Mate. Outside GitHub HQ records no origin, so
  zcp's own record is the only one, written by the request itself; for a card an older zcp opened, the
  Mate server tells zcp the person's answer (`zcp origin answered`,
  `docs/mate-contract.md` The origin tell), which ends the ask and lets the address go, the one record that brings its history in (zcp
  `TestOrigin_ORAnswered_TheMatesAnswerEndsTheAskOutsideGitHub`). Once the ask ended, a repository kept in Mate whose `main`
  is still HQ's empty first commit gets no seed: the birth is refused naming the origin, since HQ
  brings the followed code in as `main` itself and a seed would give `main` a history that code
  never shares (zcp `TestPooledPlan_PPFollowedEmpty_NoSeedUnderAFollowedOrigin`). A repository
  an address outside GitHub was kept in Mate for (recorded by the request, or by the person's answer
  the Mate told, with the branch or tag named; a withdrawal alone brings nothing in, since the agent also lets go of an
  address that was only a reference) whose `main` is still HQ's empty first commit gets no
  seed either: the birth reads that address's history, with no credential, pushes it as a change of
  its own and asks HQ to land it, which makes it `main`, before anything of Mate's own; the parts'
  setups then ride on a Draft cut from that `main`. So no order in which a person merges can leave
  `main` holding a file the history shares nothing with, which HQ would refuse it onto for good. An
  address that answers holding no commit has no history and takes the seed; one that does not read
  (asked also at its path with `.git`) refuses the plan before anything is opened, naming the way
  that still works: new code gets a new repository name, the address let go of for it. The plan's answer says
  that `main` already holds that history, so the agent never brings it in a second time
  (zcp `TestKeptOutsideGitHub_PPOutsideKept_ThePersonsAnswerNamesTheHistory`,
  `TestPlanNewPart_PPOutsideHistory_TheKeptAddressesHistoryLandsAsMainBeforeTheDraft`). The ask's
  words name kept in Mate as its one final answer, with nothing for an Owner or Admin to record and
  nothing `zcp repo` reads; with no part wired they send the agent to plan first into the
  repository, reading the stack from the address, and never to push that history itself
  (zcp `TestOriginRequest_OROutside_KeptInMatePlansFirstIntoTheRepository`). From connect on, HQ itself refuses a land into a repository whose GitHub app remote it
  holds (`409 repo_mirrored`), and one into a repository whose first commit is another's: `coming` (the person's code is on its way in), `asked` (a Mate waits for the person's answer), `unborn` (it has no `main`), `draft` (an open change brings the first code). The seed's reread of `main` settles each like any refusal. A
  repository that already diverged this way is brought in step by the realignment below. zcp
  `TestPooledPlan_PPOriginAsk_NothingLandsWhileTheAskIsOpen`, `TestHQOriginAsk_OAHeld_HeldUntilEnded`.
- **HQ alone pushes to GitHub.** Every checkout's `origin` is its repository in HQ,
  however the person keeps the code; the container asks HQ for GitHub tokens that read, never for
  one that can write; and HQ's mirror is the only thing that pushes to GitHub — `main` to its
  default branch while the two follow each other, each open change's branch, each described
  change's pull request and its squash-merge. `origin.mode` `github` identifies where the person keeps the code.
  While the connection is stopped, merging waits for someone to restore it in Mate.
  - **zcp asks `read` alone.** `GET /api/mate/git-credential?host=github.com&path=…&access=read`
    is the one form zcp sends (`hq.Client.GitHubCredential`), from a relayed `zcp git` call and
    from `zcp hq git-credential` alike (§6.8, *The helper* below). HQ refuses a Mate `write` and
    `workflows` (`409 git_credential_refused`, reason `read_only_remote`) and answers a request
    carrying no `access` with a read-only token.
  - **A push to GitHub is refused in the container.** `zcp git <host> push …` whose git asks for a
    GitHub repository is answered nothing and told why, with no token asked of HQ (§6.8, *Tokens
    and access*).
  - **An older zcp, until it updates** (§2.1d, §2.9: the keep job restarts an idle container onto
    a newer zcp under the organization's policy; with automatic updates off, a person's update or
    restart does). Its pair kept on GitHub still has GitHub as its checkout's
    origin and its guidance still says to push there. Its relayed push asks `write` or
    `workflows`, HQ refuses, and it says `zcp git: github.com/<owner>/<name> is read-only for this
    Mate: HQ keeps it connected with a person's token and alone pushes there, so this push cannot
    be answered`, then git's `fatal: could not read Username for 'https://github.com/…': terminal
    prompts disabled`, exit 128 — words written for a token-connected remote, true in what they
    refuse and wrong in why. Nothing is lost: the work is still in the checkout, and pushed to
    its repository in HQ by address under its branch name (`zcp git <host>
    push https://<HQ>/git/<org>/<app>/<repo>.git <branch>`, which that zcp answers with the
    Mate's credential) and opened as a change, it reaches GitHub through HQ's mirror (*Continue in
    the person's branch*, below). Its `zcp hq git-credential`, which sends no `access`, receives a read-only token:
    fetches go on, and a push with it is refused by GitHub itself (403). Fetch, clone, ls-remote
    and lazy fetches are unchanged in both.
  - **The move.** The first pass of an updated zcp — the Mate's start for every wired pair, then
    develop's start — points such a checkout's `origin` back at HQ (below). The remote-tracking
    refs under `origin/` are GitHub's until the next `git fetch origin`; HQ's `main` is GitHub's
    default branch while they follow each other. A branch GitHub
    holds that HQ did not put there — one this container pushed to GitHub itself, as every change
    opened from such a checkout was — is continued under its name (*Continue in the person's
    branch*, below): the agent takes GitHub's tip of it, pushes it to `origin` and opens its change,
    and HQ moves GitHub's branch onto each accepted version by fast-forward. The agent reads it in the hq-git playbook, which
    AGENTS.md's git host paragraph points at, and, once, at the first develop start after the move (*The move is told once*, below).
- **The wiring is the one writer of `origin`.** Every pass that reads the Mate's state records on
  the pair how its repository's code is kept (`HQRepoRef.origin {mode, url}`; `mode` `none` for a
  repository HQ alone keeps), and the wiring and every pass point the checkout's `origin` at
  its repository in HQ whichever of `github`, `follow` or `none` the record says
  (`hqPairOrigin`, `hqPairOriginTarget`, over ssh, config only), as `git-push-setup` set it; a
  record that does not say leaves it. A checkout whose `origin` an older zcp pointed at GitHub is
  moved. **The move is told once.** A zcp update restarts the container, and the Mate's own
  start, whose lines reach only its log, usually moves the checkout before any develop start
  runs; a develop start that then found `origin` on HQ would say nothing. So the pass that moves
  it — the Mate's start, develop's start, or a rewire whose `git-push-setup` replaced a GitHub
  origin — records the move on the pair (`HQRepoRef.originMoved {from, to}`, in the pair's own
  record file, so it outlives the restart) and says nothing itself, and the next develop start
  says it and clears it in one hold of the record (`takeHQOriginMoved`): once, whichever pass
  moved it, by one of two starts running at once; a move that cannot be recorded is said by the
  pass rather than never, and a pair no longer kept on GitHub, or keyed by its dev pool since,
  is cleared unsaid. The checkout fetches from and pushes to `origin`. Only a current mirror
  at the same address lets the agent continue a branch from GitHub’s tip (*The move*, above). The hq-git
  playbook, which AGENTS.md's git host paragraph points at, says the same of such a branch, and develop's start tells
  per repository kept on GitHub how it is worked on every time (below). The
  `credential.https://github.com.helper` lines that zcp wrote into such a checkout
  (`hq.GitHubHelperConfig`) are left where they are — unsetting them cannot tell zcp's emptied
  helper list from a person's own — and are harmless there: the helper they name answers a read
  token and nothing more, and a relayed call clears every persisted helper for itself. Never a
  second remote: what zcp needs of HQ it reaches at HQ's own address
  (`ops.BuildMainSyncCommand`), and what it needs of GitHub — its default branch for a
  realignment — by GitHub's address in a fetch's argv. A rewire's `git-push-setup` points `origin`
  at HQ, keeping the origin it replaces as `zerops-original-origin`, and the wiring removes that
  remote when it names where `origin` points or, kept on GitHub, the GitHub repository HQ mirrors.
  zcp `TestHQPairOriginTarget_EveryWayTheCodeIsKept_IsItsRepositoryInHQ`,
  `TestRepositoryPass_ACheckoutPointedAtGitHubMovesToHQ`,
  `TestMateStart_MovesACheckoutOffGitHub_DevelopStartTellsItOnce`,
  `TestRepositoryPass_ARewiredPairKeptOnGitHubHasNoSecondRemote`.
- **Where the agent reads the way.** Status names it on the dev half — `hqRepo=`, `origin.mode=`,
  `origin=` — from the record; the origin is read from the Mate's state (§2.8); with no state heard, `origin.mode=unknown`. Beside it, `checkoutOrigin=` is the checkout's origin
  as status reads it over ssh now, bounded at 5 s and beside the read of the repository's state;
  while it differs from where the wiring points it
  (a checkout an older zcp pointed at GitHub), it adds `(pending: develop's start points it at <url>)`,
  the URL its repository in HQ. `origin=` is the origin HQ connects to the repository — the GitHub
  repository it mirrors or follows — never the checkout's remote, which `checkoutOrigin=` names.
  With `origin.mode=stopped`, only `historicalOrigin=` names the former address. Never fetch a branch from it.
  Status names every remote without the credentials a URL may carry (`***@`).
  Develop's start, which runs the pass, tells per repository kept on GitHub that HQ mirrors it, that
  its checkout's origin is its repository in HQ, and how the work goes. How a repository stands with
  GitHub is one answer, `hq.AppRepo.GitHub`: it works; it has stopped, with HQ's sentence and who
  restores it; or it is not known. Develop's start, the repository pass, the origin and mirror asks and
  a plan's address only say that answer, and a fetch from GitHub is offered only while
  GitHub answers one: while it works, or while refused files alone hold merging
  (HM-STARTFETCH, HM-OLDACTS, OR-REFWORKS).
  If the remotes do not read, the mirror status is unknown. The hq-git playbook,
  which AGENTS.md's git host paragraph points at for a repository kept on GitHub or a pending
  origin move, says the same for `origin.mode=github`, and that `checkoutOrigin` names a move still
  pending. zcp
  `TestRenderStatus_ADevHalfSaysHowItsRepositorysCodeIsKept`,
  `TestDevelopStart_SaysHowEachRepositorysCodeIsKept`,
  `TestStatus_AWiredPairNotReadYetAsksHQHowItsCodeIsKept`,
  `TestStatus_SaysWhatTheCheckoutsOriginIsNow`, `TestStatus_NamesNoCredentialOfTheCheckoutsOrigin`,
  `TestStatus_TheCheckoutsOriginIsReadBoundedBesideTheRepository`,
  `TestStatus_AnHQOlderThanRepositoriesIsAskedOnce`.
- **A repository HQ mirrors to GitHub.** Once the organisation's
  GitHub app connects a repository — its remote `via: "app"`, which the Mate's state names origin
  `github` — HQ mirrors it itself (mate-hq protocol, GitHub *Main* and *Change branches*): `main` to
  GitHub's default branch, each open change's head to its branch there, each described change's
  pull request, squash-merged on GitHub when the person merges it in Mate. A sync by hand leaves GitHub's default branch holding commits `main` lacks, and HQ then moves
  neither side (`divergedSince`). AGENTS.md's git host paragraph says HQ alone pushes to GitHub, and
  the hq-git playbook it points at that such a repository is never synced by hand — no push of its default branch, no merged change
  copied onto it, a note saying to being out of date — since a merged change reaches GitHub as its
  pull request. The repository pass, in its changes' turn, says once per repository it turns to
  (`hqMirrorPass`): that HQ mirrors it to GitHub now (owner/name) and alone pushes there, the
  checkout's origin staying its repository in HQ, and to drop any note that says to push to GitHub
  or to sync it, when the remote is mirrored — the app's and not `invalidSince` — and the agent was
  not told so of that GitHub repository. When a mirror the agent was told of stops — the remote
  reads `invalidSince` (`githubState` `archived` or `gone`, or refused), goes through a token, or is
  gone — the pass says once that HQ no longer mirrors it, why, and that a person unarchives it on
  GitHub or reconnects it in Mate; mirrored again, it is said again. HQ's own answer on the
  connection (`connection`: `stands.word`, its `line`, whose `turn`) comes before the remote: a word
  merging waits for (`hq.GitHubStopped`) is said once for each reason, in HQ's sentence, also to an
  agent never told of the mirror (HM-FIRSTSTOP), and while it stands nothing is said mirrored. An
  answer that settles nothing — an unclear one, a word this zcp does not know — changes nothing told;
  an origin the Mate's state reports `stopped` is said once all the same. The realignment is offered for
  a `divergedSince` only while the connection works (HM-OLDACTS). Every repository with a told mirror or stop is read so, and one told alone brings the pass, also for a repository no change,
  pair or lease names any more (`workflow.HQToldRepos`, `workflow.HasHQToldMirror`).
  `zerops_mirror` also checks the outcome for main (§5.11). While the remote reads
  `divergedSince`, the pass offers the realignment command once per divergence, and develop's start offers it again while the divergence stands, since an agent the
  first offer never reached — it started develop before the connect — has no other way to it. A
  notice that withholds the command repeats on subsequent passes until the command can be given. The realignment is one change (protocol *Realignment*) on a branch
  `realign-github-<divergedSince's digits to the second>` from GitHub's tip (one name per divergence, so a
  branch of the stem's name a closed change left on GitHub is never the one it pushes: HQ never pushes over a branch it did not make, DG-BRANCH) — the checkout's origin being HQ, fetched by GitHub's address
  to `refs/remotes/github/default` (`zcp git <host> fetch <GitHub address>
  +HEAD:refs/remotes/github/default`, which answers the address in the fetch's argv with a read
  token) — with HQ's `main`, fetched
  from HQ's address to `refs/remotes/hq/main`, merged in with `--allow-unrelated-histories` — a
  `main` HQ began and a GitHub repository's own share no history, and this branch is the one place
  two histories are ever joined (AGENTS.md and the hq-git playbook say so beside their rule against
  merging onto `main`'s initial commit); pushed to HQ by its address and never to
  GitHub, every command of it through `zcp git`, in a lease by its alias, whose own git over ssh
  holds no credential for GitHub or for HQ's address — HQ
  realigns only onto the squash of a change whose head it pushed to the change's branch on GitHub
  itself, and never pushes a branch there it did not make — then opened and described; merged in
  Mate, HQ squash-merges its pull request on GitHub and moves `main` onto that squash. Never a
  force, never a rebase. The pass records the mirror notice and the offer of the realignment command
  per repository (`<stateDir>/hq/repos/<appId>/<repo>.json`, 0600), in the same `workflow.TellHQRepo`
  hold that decides what to say. It clears the divergence when the remote is in step again. A reconnected mirror gets a new notice and a later
  divergence is eligible for its own command. The application's repositories with their remotes
  (`GET /api/apps/:appId/repos`, which a Mate reads with its project key via `hq.Client.AppRepos`)
  are read only while the state names a repository the pass turns to `github` or the agent was told
  it is mirrored or stopped. If the read goes
  unanswered, or HQ's list does not end (HM-CUTLIST), the pass says nothing and reads again on the next pass.
  zcp `TestHQPass_GitHubMirror_SaidOnceWhenHQMirrorsTheRepository`,
  `TestHQPass_GitHubMirror_DivergenceSaidOnceWithTheRealignment`,
  `TestTellMirror_DGRealign_OffersTheCommandWhenTheCopyFrees`,
  `TestTellMirror_DGResay_DevelopStartSaysAStandingDivergenceAgain`,
  `TestClient_AppRepos_ReadsEachRepositorysRemote`, `TestClient_AppRepos_ReadsEveryPage`.
- **A person's push through HQ's Git onto a change's branch** — work Mate did not push, which HQ
  marks on the change as `draftReason` `pushed_by_person` with `draftBy` until the Mate's next push or
  describe — is said to the agent once: fetch `origin` and merge the branch in where it works on it
  (a fast-forward when its branch has nothing of its own), resolve, check, push `origin`, and describe
  it again — never rebase, never force. Before that the change reads working and the card waits on
  the Mate, so an untold Mate leaves it stuck. zcp `TestHQChangeStanding_SaysOnlyWhatChanged`,
  `TestAgentGitTexts_RenderedCommandsRunInTheService`.
- **Continue in the person's branch.** Asked to continue in a branch X GitHub already holds — the
  person's own, or one the container pushed there before *The move* — the agent continues it and
  never copies its files into a new branch: it fetches GitHub's X by its address, which zcp answers
  in the fetch's argv with a read token, works on its tip (a local X of its own merges it in),
  pushes it to `origin` as X and opens its change with `open-change branch=X`. HQ adopts the branch
  as the change's (mate-hq, GitHub *Change branches*): it attaches the person's open pull request
  from X instead of opening a second, and moves GitHub's X onto each accepted version by a
  fast-forward leased on GitHub's tip, so the person's commits stay in the change's history; a later
  push of theirs to X comes in as below. GitHub's default branch and a branch GitHub's rules keep for pull
  requests are no change's branch: HQ reads GitHub at the open and refuses it (`protected_ref`,
  `branch_protected`), and zcp says why and offers a new change cut from its tip. The hq-git playbook says it
  (§4); develop's start says it once to a checkout moved off GitHub (`originMovedWords`), and
  open-change's answer in a repository kept on GitHub that GitHub's branch of that name is
  continued. zcp `TestMateStart_MovesACheckoutOffGitHub_DevelopStartTellsItOnce`,
  `TestOpenChange_InARepositoryKeptOnGitHubThePullRequestIsHQs`,
  `TestOpenChange_RefusesABranchThatIsNotTheAgentsOwn`.
- **Work pushed on GitHub onto a change's branch** comes in only as a new revision the Mate
  pushes to HQ. HQ keeps a GitHub head its accepted head lacks as delivery evidence and never
  imports it (the change's standing `sending`, reason `diverged`; mate-hq protocol, GitHub
  *Change branches*), and HQ's `origin` never holds it, so the pass's standing (MB-42) names
  where it is: the change's branch on GitHub as the Mate's state names it (`repos[].githubBranch` of the
  change, in the repository that reads `mirrorDivergedSince`, at the GitHub address of that
  repository's origin). It is the agent's to bring in while HQ's `next` names the Mate for it; where HQ
  names people, the pass says nothing is the agent's. The agent fetches that branch
  by GitHub's address, which zcp answers in the fetch's argv with a read token, merges it into the
  change's branch, pushes to `origin` and describes again; the person accepts that revision, and
  HQ moves GitHub's branch onto it because it holds GitHub's head. Never a push to GitHub, never a
  force, never a rebase. With no branch named, the standing says so and that the person can drop
  the change. zcp `TestHQChangeStanding_SaysOnlyWhatChanged`,
  `TestAgentGitTexts_RenderedCommandsRunInTheService`.
- **The helper.** `zcp hq git-credential get` answers HQ's own host with the project key under the
  user `mate` (§2.8), and `https://github.com` with what `GET
  /api/mate/git-credential?host=github.com&path=<owner>/<repo>[.git]&access=read` (as the Mate)
  answers at that call — a read token, for a repository HQ mounts or a followed one HQ holds a
  token for, never one that can push — written to git's pipe only: never cached, never logged,
  never on disk.
  HQ's refusals (`not_mounted`, `no_access`, `app_not_installed`) and an HQ that does not answer
  within the helper's bound are said on stderr and answered with nothing, so git never sends an
  empty password; a request without `path` (no `useHttpPath`) names the two config lines. The
  helper stays for sessions on the older guidance and for the checkouts an older zcp wrote it
  into; guidance runs git that talks to GitHub in the dev service through `zcp git <host>` (§6.8),
  which answers github.com for the record's origin and the URLs its own argv names — a fetch from a
  GitHub address writes no helper. zcp `TestAnswerGit_GitHubRepository_AsksHQForAReadToken`.
- **The order.** Ask, pick, then the code. HQ takes the origin's history onto a repository whose
  `main` is still its untouched seed — no other ref holds it, no record of HQ's names it — as
  `main`'s new tip, so the origin's history gains no commit of HQ's. A pair's checkout holding only
  the seed, as the wiring cut it, moves onto `main` (`git reset --keep`); a checkout with work of
  its own merges `main` in, and git refuses by name a `main` it shares no history with: two
  unrelated histories are never joined. The existing-repository guidance asks first when the
  person gives an address, naming the call (`zerops_origin action="request" url=… repo=… why=…`).
- **An existing repository brought in.** HQ seeds every repository it gives a Mate with one initial
  commit of the empty tree on `main`; merging an existing history onto it leaves `main` holding
  commits GitHub never had, which a later GitHub link reads as diverged. An existing history
  becomes `main` as it is:
  - **Code on GitHub** is connected first — `zerops_origin action="request"` naming its GitHub
    address — and HQ, following GitHub, takes the repository's `main` from it in place of an
    unwritten root, so `main` starts as GitHub's `main`; the agent
    takes it into the checkout as the answer says and never clones it in and merges it.
  - **Code from anywhere else** — a bundle, another host, a GitHub repository HQ cannot connect
    (no GitHub App) — is fetched onto a branch of its own, pushed exactly as it is, and its change
    opened from that branch; merged onto the unwritten root, HQ makes that history `main` with no
    merge commit (mate-hq, a change of unrelated history onto an unwritten `main`). It is never
    merged or rebased onto `main`'s initial commit, nor copied in as files in a new commit, which
    drops its history (`TestOriginRequest_ORNoCopy_HistoryNeverCopiedAsFiles`). The checkout's `main`, holding only that
    commit, then moves onto it (`git checkout -B main origin/main`).
  - **A pair wired holding it.** A checkout that already holds an existing history when zcp wires
    it keeps that history as its `main` exactly as it is — the wiring joins nothing onto HQ's
    unwritten root (§10.10, `ops.BuildBaseBranchCommand`) — and the agent pushes it on a branch
    and opens its change, as for code from anywhere else.
  - **Named in the task, the code comes first.** A pooled plan (§2.8) whose bootstrap task names a
    repository's address builds nothing until that code came into the plan's repository: with no
    open ask for it, HQ naming none of the addresses as an origin it can reach and the address not let go of in
    this bootstrap (`zerops_origin action="withdraw"`), the birth is refused before HQ is asked to
    make or write anything,
    naming the `zerops_origin action="request"` to make. The start's `code` says which address the
    code comes from: `new` leaves every address of the task out, and one outside GitHub, which has
    one answer, is recorded as kept in Mate with no ask (§2.8b B-9); while the ask is open the birth waits on
    the person's pick, and once HQ brought the code in as `main` the same plan builds the parts
    onto it, so Mate's seed never becomes `main`'s first commit and the person's pick of keeping
    the code in Mate is never refused as unrelated. zcp `TestPooledPlan_PPNamedFirst_TheNamedCodeComesInBeforeAnyPart`.
  - **After Mate's seed landed.** Code kept in Mate that comes in after the plan's seed (§2.8, the
    pooled birth) wrote `main` — the origin ask withdrawn as declined — shares no commit with it, and
    HQ judges such a change `unrelated` and never merges it, and lands any change onto a `main`
    that held files by squash, so no join on the branch carries that history into `main`. A change
    handed over in that state is told so in describe-change's answer (HQ's mergeability
    `unrelated`): the agent says in one sentence that it cannot merge as it is, and resets,
    force-pushes or copies nothing; its Preview fails in build with that reason (P9), never as a
    preview that did not answer. How such code comes in — its history first, the setups on top in
    the first Draft — is the bring-in flow's (z3's GitHub-repo-into-app design). zcp
    `TestDescribe_HCDescribe_HandoverReportsStanding`, `TestReviewStage_RBUnrelated_AHistoryOfItsOwnFailsWithTheReason`,
    `TestMergeTree_PWJoined_AHeadOfItsOwnHistoryOntoAnEmptyMainIsItsOwnTree`, `TestPreviewPass_RBUnasked_AnUnaskedImportKeepsItsReason`.
  - **Either way** the Mate's own setup — the dev setups in `zerops.yaml`, `.zcp/dev-servers.json`
    — goes in afterwards as an ordinary change on a branch cut from that `main`; on a repository
    kept on GitHub that change is a pull request, merged by squash. HQ's initial commit is never
    merged into imported history.
  Where the agent reads it: the hq-git playbook, which AGENTS.md's git host paragraph (a Mate's,
  always in context) points at when an existing history or a bundle comes in, and
  `zerops_origin`'s answers and description; the existing-repository develop guidance
  (`develop-first-deploy-existing-repo`, step 1) names the ask in its call form and nothing more,
  since it renders outside a Mate too and the first-deploy guidance sits at the response size cap.
  The atom lint names `zerops_origin` only in its call form — its action first, one the tool takes
  (`content.AcceptedOriginActions`) — and refuses `--allow-unrelated-histories` in any atom (the realignment's words, outside the atoms, are the flag's one use). zcp
  `TestDevelopExistingRepo_RunsTheReposOwnDevFlow`,
  `TestOriginRequest_WritesNothing_NamesTheRepositoryThePairWillWire`,
  `TestOriginRequest_RepositoryOutsideGitHub_IsOnlyFollowed`, `TestAnnotations_OriginTool`,
  `TestAtomAuthoringLint_FiresOnKnownViolations`, `TestAtomLintAcceptedOriginActionsMatchTheTool`.

The Mate draws the origin request and tells the agent how it ended. This behavior is included
since contract 2; the current `MinimumMateVersion` also requires Observe credential delivery
(§2.1c).
zcp `TestOriginRequest_WritesNothing_NamesTheRepositoryThePairWillWire`,
`TestOriginRequest_URLWithCredentials_Refused`, `TestOriginRequest_RefusalNeverEchoesTheURL`,
`TestOriginRequest_AddressPastTheRepository_RefusedAskingForTheRepositoryAddress`, `TestOriginRequest_OriginAlreadyConnected_AnswersConnected`,
`TestOriginRequest_OriginConnectedToTheRepository_AnswersConnected`,
`TestOriginRequest_OriginConnectedUnderAnotherRepository_NamesThatRepository`,
`TestOriginRequest_OriginConnectedUnderAnotherProjectsRepository_FetchesItFromHQ`,
`TestOriginRequest_RepositoryOutsideGitHub_IsOnlyFollowed`,
`TestSameRepoURL`, `TestServer_ObserveToolGating`,
`TestAnnotations_OriginTool`, `TestDesiredRelease_RefusesInvalidManifest`, `TestDevelopExistingRepo_RunsTheReposOwnDevFlow`,
`TestOriginFromHQ_CheckoutHoldingOnlyTheSeedMovesOntoHQMain`,
`TestAnswerGit_AGitHubRepositoryGetsTheTokenHQMintsForIt`, `TestAnswerGit_AnHQThatNeverAnswersIsGivenUp`,
`TestGitCredential_AnswersOnlyTheLinkedHQ`, `TestRunHQGitCredential`.

### 5.11 The mirror ask — the agent asks the person to connect a repository to GitHub

The reverse of §5.10: the code already lives in a repository of the Mate's application in HQ, and
the person wants it on GitHub — a GitHub copy, GitHub pull requests from Mate's repository,
"connect to GitHub". The agent asks; the person picks the GitHub account and a repository there in
Mate, or has HQ make a new empty private one on that account in the same press (where the account
granted the organisation's GitHub app repository creation), and connects it through HQ, which then
mirrors it (§5.10, *A repository HQ mirrors to GitHub*). No
token or address crosses the conversation.

- **Request.** `zerops_mirror action=request` (Mate-gated, §2.0) takes `repo`, the repository in
  HQ by its name in the application (`hqRepo` in status), and an optional one-line `why` the card
  shows. It writes nothing. It reads the Mate's state (§2.8) once for the application, then the
  application's repositories with their remotes (`GET /api/apps/:appId/repos`, the project key;
  `hq.Client.AppRepos`). A `repo` the application does not have, or the recipe repository (`group`), is refused naming the ones it has;
  a Mate in no application, or an HQ that does not answer, is a failure that asks nothing. A
  valid GitHub app remote answers as connected when the matching GitHub origin reports `main=copied` or `main=paused`.
  If HQ omits the outcome, the valid remote alone suffices. The answer is
  `{"connected":{"mirror":{"repo":"<repo>","url":"<remote>"}},"nextActions":"…"}`: nothing is
  asked, and the agent tells the person so if they asked. Any other (no remote, an invalid one, or one
  through a person's token, which HQ only follows and never mirrors) answers
  `{"requested":{"mirror":{"repo":"<repo>","why":"<why>"}},"nextActions":"…"}` (`why` absent when
  none was given), telling the agent to say one sentence — that it asked the person to connect
  `repo` to GitHub, in the card above — never to push to GitHub itself, how to take the ask back,
  and to end its turn. A connected remote whose origin reports `main=copying` or `main=refused` keeps the
  same `requested` answer and says how that connection stands instead: the first copy runs, or the
  last push of main was held back, in HQ's own sentence of the connection where it gives one; the card says
  why and what follows, and nobody is asked to pick a repository again.
  One whose origin reports `main=stopped` says the same way why HQ cannot reach it (`gitHubOf`: HQ's
  sentence, else zcp's words of the remote).
- **Withdraw.** `zerops_mirror action=withdraw` takes `repo` (required). The agent withdraws an
  ask it no longer needs instead of telling the person in chat that a card is outdated. It writes
  nothing and asks HQ nothing; it answers
  `{"withdrawn":{"mirror":{"repo":"<repo>"}},"nextActions":"…"}`.
- **mate.** The engine opens a mirror ask on a `requested` answer and draws a card holding the
  GitHub account and repository picker for `repo`, which also offers a new private repository named
  like `repo` where HQ may make one (HQ `POST …/remote/app/new`); the person connects through HQ, and the card
  settles once HQ shows the repository's remote. A `withdrawn` answer closes the card of the ask
  naming `repo`; a `connected` answer draws none.
- **Where the agent reads it.** AGENTS.md's git host paragraph names the call for a repository
  whose status says `origin.mode=none`. The atom lint names `zerops_mirror` only in its call form
  (`content.AcceptedMirrorActions`).

The first Mate that draws the mirror card is 0.16.114; `MinimumMateVersion` is at or above it.

### 5.12 The send ask — the agent asks the person to send one change to GitHub once

The person wants one change as one pull request in a GitHub repository, without keeping the
repository in step with it: "one pull request", "just once", "without connecting". The agent asks;
the person picks the GitHub account and repository in Mate and presses once. HQ then pushes one new
commit, with the files of the change's head at the press and the title as its message, to a branch there
and opens a pull request from it into the repository's default branch. The change's own commits and
their messages stay in HQ, because the GitHub repository may be public. Nothing stays connected: HQ's `main`, the change, Accept and Merge are untouched,
and a later version of the change reaches GitHub only through another send. No token or address
crosses the conversation. Connecting (§5.11) is for code the person wants kept in step.

- **Request.** `zerops_mirror action=send` (Mate-gated, §2.0) takes `repo`, `change` (its number),
  `branch` (the branch on GitHub), `title`, `description` (the pull request's body, at most 20000
  characters, may be empty), an optional `repository` (`owner/name`, a suggestion the card
  preselects) and an optional one-line `why`. It writes nothing. It reads the Mate's state (§2.8)
  once, then the application's repositories (`hq.Client.AppRepos`). The commit whose files
  are sent is the change's head in `repo` as that state names it, never the dev copy's. An unknown `repo`, the recipe
  repository, a change that is not the Mate's or not open, a `repo` the change does not touch, a
  change with no head there, a branch git would not take, a `repository` not of the form
  `owner/name`, a title that is empty, not one line or longer than 256 characters: each is refused
  and asks nothing. A `repo` with a remote through the organisation's GitHub app answers
  `{"connected":{"mirror":{"repo":"<repo>","url":"<remote>"}},"nextActions":"…"}` as §5.11 does,
  saying that accepting the change opens its pull request there. Any other answers
  `{"requested":{"send":{"repo":"<repo>","change":<n>,"head":"<commit>","branch":"<branch>","title":"<title>","body":"<description>","repository":"<owner/name>","why":"<why>"}},"nextActions":"…"}`
  (`repository` and `why` absent when not given), telling the agent which commit is sent, to say one
  sentence (that the card asks the person to open the pull request), to hand them no git command,
  never to push to GitHub itself, that a later version needs another send, that merging in Mate
  does not touch GitHub nor merging on GitHub Mate, how to take the ask back, and to end its turn.
- **Withdraw.** `zerops_mirror action=withdraw` with `repo` and `change` takes back a send ask. It
  writes nothing and asks HQ nothing; it answers
  `{"withdrawn":{"send":{"repo":"<repo>","change":<n>}},"nextActions":"…"}`. Without `change` it is
  §5.11's withdrawal.
- **mate.** The engine opens a send ask on a `requested` answer, replacing an open one for the same
  `repo` and `change`, and draws its card: the GitHub account and repository picker with
  `repository` preselected, the branch, the title and the description. The person's press has HQ
  send the change's head as the card shows it then (HQ
  `POST /api/apps/:appId/changes/:number/github-sends`, `seen` that head), so work pushed after the
  ask needs no new one; the ask settles once the Mate's state names a `done` send of that change and
  `repo` started after the ask (`githubSends` on the change's row), whatever its head, and the Mate
  is woken once with the pull request's address. A
  failed send leaves the ask open. A `withdrawn` answer closes the card of the ask naming `repo`
  and `change`; a `connected` answer draws none.
- **The Mate's version.** The first Mate that draws the send card is `mate.GitHubSendVersion`.
  Until `MinimumMateVersion` is at or above it, zcp reads the version this container runs
  (`mate.RunningVersion`; a dev build by the release it was cut from): an older Mate, or one whose
  version cannot be read, gets a refusal that asks nothing and says the send is not available in
  this Mate.
- **Status.** A change whose row names a `done` send labels its line with that pull request's
  address.
- **Where the agent reads it.** The HQ git playbook (§4) says when to send and when to connect;
  AGENTS.md's git host paragraph names the call in one clause. The atom lint names `zerops_mirror`
  only in its call form (`content.AcceptedMirrorActions`).

### Invariants

| ID | Invariant |
|---|---|
| MF-18 | A page the agent publishes is self-contained or refused: its local pictures and fonts are inlined only when they are regular files in the project that are what they are named as — a picture of at most 40 million pixels that decodes whole, re-encoded from its pixels; a font by its magic bytes; script, comment and CSS comment text is never read; a format zcp cannot decode, a reference that names no file and a remote resource are named as ones that will not load; a missing file is named; the page inlined stays within 8 MiB; the result names the kept file the Mate server takes. `TestPublishPage_RealImages_InlinedAsDataURIs`, `TestPublishPage_BytesBehindAPicture_NeverRideAlong`, `TestPublishPage_Refusals`, `TestPublishPage_AFifo_RefusedWithoutWaiting`, `TestPublishPage_ScriptsAndTemplates_Publish`, `TestPublishPage_PicturesAndFonts_ByFormat`, `TestPublishPage_FontsAndHugePictures_Refused`, `TestPublishPage_AnimatedGIF_PixelsCountedAcrossFrames`, `TestPublishPage_LinkedDirectories_ResolvedBeforeTheProjectCheck`, `TestPublishPage_RemoteAndDataReferences_LeftAndNamed`, `TestPublishPageResult_NamesTheFileTheMateTakes`, `TestServer_PublishPageToolGating`. |
| MF-19 | A value of the Mate's own vault is the Mate's alone (§5.8a): `mate=true` names the service zcp runs in and nothing else, only in a Mate; its ask is the service ask on the container's hostname, with no new wire; no service is restarted or named to restart for its key, and the answers say how the value is used; a hidden name of either rule (C-15) is neither listed, asked for, written nor removed there, while the second rule's names stay ordinary in every other vault; `zcp with` hands the named values to one command and `{{env:KEY}}` in a `zerops_browser` command to one page, both through one reader of the live store that refuses a missing key and a hidden name before anything runs and prints no value; a browser result names each command as it was written, byte for byte, as does every text zcp composes about a step, and carries the placeholder where a substituted value came back from the browser side in a listed form; a placeholder in JavaScript outside a quoted string and a value over 4096 bytes refuse the call before the browser opens, and text the bounded search did not finish is withheld, never returned. zcp `TestEnvTool_MateTrue_NamesTheServiceZcpRunsIn`, `TestEnvTool_MateTrue_RefusedWithAnotherTargetOrOutsideAMate`, `TestEnvTool_Request_OwnVault_IsTheServiceAskAndSaysHowToUseTheValue`, `TestEnvTool_Get_OwnVault_LeavesTheHiddenNamesOut`, `TestEnvChange_OwnVault_RestartsNothing`, `TestEnvChange_OwnVault_RefusesAHiddenName`, `TestEnvTool_OwnVault_HidesTheContainersOwnMachinery`, `TestEnvTool_TheContainersMachineryNames_StayOrdinaryInSharedAndAnAppsVault`, `TestWith_RunsTheCommandWithTheNamedValues`, `TestWith_AMissingKey_RunsNothingAndSaysWhatToDo`, `TestWith_AHiddenName_IsHandedToNoCommand`, `TestWith_NoRefusal_PrintsAValue`, `TestBrowserBatch_EnvPlaceholder_ReachesThePageAsTheValue`, `TestBrowserBatch_EnvPlaceholder_RefusedBeforeTheBrowserOpens`, `TestBrowserBatch_EnvPlaceholder_TheResultKeepsThePlaceholder`, `TestBrowserBatch_EnvPlaceholder_APercentEncodedValueIsFoundWhicheverCharactersWereEscaped`, `TestBrowserBatch_EnvPlaceholder_AValueInNestedJSONOrHTMLIsFound`, `TestBrowserBatch_EnvPlaceholder_AStepWithNoAnswerIsNamedAsWritten`, `TestBrowserBatch_EnvPlaceholder_TheEchoIsTheCommandAsWritten`, `TestBrowserBatch_EnvPlaceholder_InAnEvalTheQuotedStringIsExactlyTheValue`, `TestBrowserBatch_EnvPlaceholder_OverlappingValuesAreReplacedTogether`, `TestBrowserBatch_EnvPlaceholder_AnEvalsValueIsSearchedKeysAndNumbersToo`, `TestBrowserBatch_EnvPlaceholder_AMissingKeyIsWordedByWhereZcpRuns`, `TestBrowserBatch_EnvPlaceholder_AValueTheBrowserNormalizedIsFound`, `TestBrowserBatch_EnvPlaceholder_InJavaScriptOutsideAQuotedStringIsRefused`, `TestBrowserBatch_EnvPlaceholder_PageOwnedKeysOfAnyStepAreSearched`, `TestBrowserBatch_EnvPlaceholder_AnyCharacterAsAUnicodeEscapeOrANumericEntityIsFound`, `TestBrowserBatch_EnvPlaceholder_AValueOverTheLengthLimitIsRefused`, `TestBrowserBatch_EnvPlaceholder_ASearchThatCannotFinishWithholdsTheText`, `TestBrowserBatch_EnvPlaceholder_ACaptureCutAtItsCapKeepsNoPartOfAValue`, `TestBrowserBatch_EnvPlaceholder_ACaptureCutByTheStepsOwnCapKeepsNoPartOfAValue`, `TestBrowserBatch_EnvPlaceholder_JavaScriptIsReadPastAgentBrowsersGlobalFlags`, `TestBrowserBatch_EnvPlaceholder_AfterAComment_APageReadsIsRefusedInCode`, `TestBrowserBatch_EnvPlaceholder_ACutKeepsNoUnfinishedEscapeOfAValuesFirstCharacter`, `TestBrowserBatch_EnvPlaceholder_AFirstCharacterWithAnyLeadingZerosIsFound`, `TestWith_AScriptWithNoInterpreterLine_RunsWithSh`, `TestEnvTool_MateTrue_RefusedOnAnActionThatNamesNoVault`, `TestWith_WordsFollowWhereZcpRuns`, `TestWith_ACommandThatCannotBeRun_ExitsAsAShellDoes`, `TestBuildAgentsMD_Container_ASignInIsCheckedWithAnAccountFromTheMatesOwnVault`. |

---

## 6. Git

On Zerops the thread's cwd (`/var/www`) is not itself a repository: each repository is a mounted
**dev service**, with its own `.git` living on that service's own disk, reachable only over SSH. The
absolute invariant is that **no git process ever runs against the sshfs mount** (measured: a full
turn costs 12.7 s over the mount against 1.37 s over a multiplexed SSH connection).

### 6.1 The repository set

A repository is a `fuse.sshfs` mount whose mountpoint is a direct child of
`/var/www` (`<host>:/var/www /var/www/<host> fuse.sshfs …`, one line per mounted dev service,
measured) and whose bounded probe succeeds: `stat` with a 2 s timeout, the same check
zcp runs before it reports a service mounted. The `/var/www/<host>` layout is one of the two
conventions mate reads from the container (§0 touchpoints).

A repository may also be a **lease mount**: `/var/www/<pool>-<number>` (mount source `<alias>:/var/www`,
`<alias>` the lease alias of §2.8a.3 `leases[]`) is a direct child of `/var/www` like any dev mount, so it
is a repository by the same rule and the same bounded probe; it drops out of the set when its lease is
released and the mount goes. **The name alone says it is a lease's**: a Zerops service
hostname is lowercase alphanumeric with no dash, and zcp names a lease `<pool>-<number>`
(`^[a-z][a-z0-9]{0,39}-[0-9]+$`).

zcp guarantees every mounted dev service's `/var/www/<host>` is already a git repository by the
time mate would look — bootstrap runs the HEAD guarantee (GLC-1), adopt preserves existing history or creates a snapshot (GLC-7)
(`docs/spec-workflows.md`'s Git Lifecycle section).

### 6.2 The SSH master connection

zcp's managed `~/.ssh/config` block sets the connection options for `Host *` and the `ControlPath`
template. The Mate server pins the same options and the same `ControlPath`, so its git and the agents'
ssh share one master connection per host, and a change to zcp's template changes that. `zcp work` and
the zcp commands it starts hold masters of their own (`/tmp/ssh-mux-work-%C`): a master ends with the
unit that opened it, so on a shared one the end of `zcp-work.service` would cut the command an agent is
running.

### 6.3 The isolation unit and leases

**The isolation unit is a service or a leased container.** A part's dev pool (`docs/spec-workflows.md`
§8 "Dev pools (DP)") gives each branch a pool container of its own, leased through `zerops_lease`: one
`/var/www`, one checkout, its own processes and preview port — the same unit a dev service is, so
the Mate allows no worktree. Which conversation a lease is bound to is the Mate's own record, never a
field of zcp's.

zcp holds one set of leases for every conversation in the container, and gives the Mate these inputs.
Each `zerops_lease` result and each envelope's `leases[]` (§2.8a.3) name a lease's alias, pool, branch,
`repo` and `acquiredAt`. A lease's workspace is its repository and its branch, never the branch
alone: two repositories of one Mate both on `main` hold leases of one branch name. zcp's group of a
lease — the leases its sibling wiring reaches — is every lease of its application on its branch,
across the application's repositories (`docs/spec-workflows.md` §8 DP-17); a client binds and
rebinds by `repo` and `branch` together, since a conversation's workspace is one repository's
checkout.
One `zerops_lease action=acquire pools=[…]` leases a container per pool for the same branch
(`docs/spec-workflows.md` §8 DP-17, DP-23) and lists them in `pools` order, and `action=release
branch=…` releases them together. A lease that comes back `reused: true` — the conversation's branch
already held on that pool — is a lease held already, which binds nothing. Mate's server
reads every acquire's `leases[].repo` and `branch`, a reused one's included, and its `placed.into`,
as the run working on that branch's open Draft, so the agent acquires a Draft's branch before it goes
on with it, also while it holds the lease. A pool hands a released
container out again under the same alias, with a new `acquiredAt`.

**One state directory per container.** Every zcp in a container keeps the project's records in the
workspace's `/var/www/.zcp/state` (service records, bootstrap sessions, work sessions, lease records
and the ssh aliases it rewrites from them), whatever directory its agent was started in: the Mate's own
agent, a crewmate working in its copy (`<mount>/.crew/<handle>`) and a session opened in a lease mount
read one set of records, so each answers the same status about the project. A session keeps what it
owns — a bootstrap its conversation, a work session its process — and a zcp that owns neither reads
the services a finished bootstrap set up as set up. A lease never decides where a conversation's
sessions run: the agent reaches the lease the way it reaches a dev service, files under
`/var/www/<alias>` and commands over `ssh <alias>`. A conversation's session opens in the workspace,
so the workspace `CLAUDE.md` zcp writes, which imports each pair's repository `CLAUDE.md`
(`@<host>/CLAUDE.md`), loads a repository's own instructions at session start; a lease's load once
the agent reads a file in its lease (`docs/spec-workflows.md` §5.1).

**Release on archive.** A conversation can bind several leases. When the person archives it,
Mate may ask one release per binding with `zcp lease release --lease-id <alias>/<acquiredAt> --json`
(MA-6, `docs/spec-workflows.md` §8 DP-35), using the identity sent in the lease view (§2.8).
This form is gated on the first zcp release that accepts agent lease IDs. The opaque ID from a crew
writer's acquire is supported from the first DP-40 release. Each archive answer is DP-35's for the
addressed holding. Exit 0 names the released lease, or returns an empty list if that holding ended
already. Exit 3 keeps it if it holds unsaved work or another live zcp session shares it. Exit 1
reports a failure. Branch release remains available under DP-35.

### 6.5 What stays on the mount, and why

The sshfs mount is still where the agent and every non-git tool read and write files —
writes through it are write-through (a create/edit/delete made on zcp is visible to a host-side
`git status`/`git diff` immediately, measured) and a host-side change reaches the
mount's file **content** and **path lookups** just as fast. Every mount zcp makes, a lease's and a
service's, carries `attr_timeout=0`: with the kernel's own 1 s, a program that stats or maps a file
right after it grew on the service reads it cut to its old length. What lags is **directory listings and
stale entries** specifically — a fixed 20 s `dcache_timeout` sshfs default the product mount does not
override, because weakening it costs 3–27× on `git status`. No watcher works over the mount either:
`inotify` never fires for a host-side change (only for a write made *through* the mount itself), so
anything that needs to know about host-side change must poll over SSH rather than watch.

**Identity, remotes and push stay zcp's.** mate never runs `git init`, never touches a remote, never
commits or pushes — those are zcp's workflow, reached from mate only through the agent's
zcp tools and `zcp git` (§6.8), the same as any other zcp mutation.

### Invariants

| ID | Invariant |
|---|---|
| MG-7 | Every script zcp runs over ssh for the repository's own work — `zcp run`, `zcp git` plain and relayed, a lease's `prepare`, the supervisor zcp starts in a lease — first moves its own shell into a transient scope of its own (`zcp-run-`, `zcp-git-`, `zcp-prepare-`, `zcp-devsup-` and its pid), with `TasksMax=infinity` and `CollectMode=inactive-or-failed`, out of the platform agent's service and its task limit of 300 (§6.9 *Its own scope*); where none can be had the script runs as before, its output, exit code and environment unchanged and nothing of the attempt shown. zcp `TestBuildServiceRunCommand_MovesItsShellIntoAScopeOfItsOwn`, `TestBuildServiceRunCommand_NoScopeToBeHad_RunsAsBefore`, `TestOwnScope_EveryScriptForTheRepositorysWork_StartsInItsOwnScope`. |

### 6.6 A Mate's HQ access is its project key

A Mate reaches its HQ with the project's `ZCP_API_KEY` and nothing else (§3.3, §3.5, §3.6): the
server's link presents it in its first frame, and zcp presents it in a header on every call — a pair
wired to its repository (§10.10, *A Mate's git*), a change described, a GitHub read token minted
for git (§5.10), the recipe proposed and its AI Agent tier read for the stand-up, a repository the tier
names checked before HQ is asked for it, whether this project is the Chief (§2.11). zcp reads the key from the
live env store at each call, its Zerops calls included, so a regenerated key is the one it presents,
without a restart of zcp or of the agent that started it. A refusal is HQ's word on
the key (`key_refused`, `key_without_project`, `key_too_wide`, `key_not_sensitive`, `not_a_mate`), said once; what
keeps the dev services' git on HQ then asks no more on a clock, only at the next read of the Mate's state,
which its link's opening brings, or at the service's next start. A call HQ or Zerops does not answer is
retried on the bounded backoff of §0 rule 4.
A dev service stores no Git credential: a relayed call — `zcp git` or zcp's own wiring — presents
the key over its ssh session only (§2.8, §3.3, §10.10).

**One Mate per project.** A Mate is a `zcp@1` service, and HQ keys a Mate
by its project — its record, its link, its key entry, its overview — so a project holds one. The
service a link names is a label (§3.5): a project key carries no service, and a second `zcp`
service of the project would only supersede the first's link, visibly. So the client refuses *Set up
Mate* and *Finish setup* on a project holding several zcp services, naming them, and a Mate's tier
that declares one; inside a Mate's container `zerops_import` refuses a document that declares a
`zcp@` service, naming it, and imports nothing.

`GITEA_TOKEN`, a variable older containers may still carry, stays masked on every value dump and out
of every recipe tier; zcp reads no Gitea variable.

### 6.7 Projects without a Mate: HQ plain Git

Decision (the owner): the project key passes through HQ as a temporary exception until the Zerops business API arrives; zcp never stores or logs it beyond the existing ZCP_API_KEY handling.

Decision: zcp of a project without a Mate sends the header `Authorization: Project <ZCP_API_KEY>` on every project route and Git HTTP request (git http.extraHeader), enrolls via GET /api/project/self and POST /api/project/repos, names the repo after the dev service hostname — never for a dev whose checkout holds the repository of a pair already wired (§10.10 "One repository per monorepo") — and leaves an existing external origin unchanged. A project that has a Mate keeps the existing Mate mode.

Decision: on 401 key_refused zcp calls POST /api/project/key-recheck once and reports the refusal plainly; no retry loop.

**Which key passes.** HQ admits at this door a key scoped to exactly one
project, the rule §3.3 states for a Mate's key: its Zerops record names exactly one organisation,
organisation role `NO_ACCESS`, and exactly one project grant at `BASIC_USER` or `ADMIN`; nothing
else in the record is judged. The key Zerops issues to a `zcp` service made through its
development-container setup (the integration token `zcp-<project>`) is admitted as issued:
`GET /api/project/self` and `POST /api/project/repos` answer 200, `git push` through HQ succeeds
and `POST /api/project/key-recheck` answers 204. A key with grants on more than one project, or
with an organisation role, is refused `403 key_too_wide`: nothing is enrolled; bootstrap
completes; the pass reports the refusal once per pair in HQ's words (`HQ project repository:
project self: hq refused: 403 key_too_wide`); the checkout keeps its own commit and gets no
remote. HQ checks that a key is not readable in clear (`key_not_sensitive`) only for a
Mate's key, not at this door (HQ's protocol, Plain project calls).

The repository pass selects this mode when `runtime.Info.MateEnabled` is false and the
container has HQ's launch origin, project ID and key. Before enrollment it reads the
checkout's actual origin as well as its recorded remote; an external origin is left alone
without creating an HQ repository. `GET /api/project/self?projectId=...` returns
`{orgId,projectId,appId}`; `POST /api/project/repos` carries `{name,projectId}` and returns
`{appId,name}`. The project ID is an assertion, never a selector for another identity.
The remote is `<HQ-origin>/git/<encoded-orgId>/<encoded-appId>/<encoded-name>.git`,
with each segment encoded as `encodeURIComponent`.

The plain door keeps the seeded-main join, which establishes shared history without losing
checkout files: a plain project pushes `main` itself, with no change for HQ to land, so its `main`
must descend from HQ's seed. A Mate's wiring never joins (§10.10); `ops.BuildProjectRepositoryCommand`
alone asks for the join, `TestBuildProjectRepositoryCommand_JoinsTheSeed`.
The pass itself pushes nothing. After the join, a checkout that held
only zcp's own initial commit has HQ's seed commit as its history; zcp's commit is no longer in
it. `main` moves on HQ only when someone runs `zcp hq git push` from the mounted checkout (seen:
two pushes of `main` landed while the project was alone in its application).
The remote is recorded without a Mate `ServiceMeta.HQ` record: plain Git storage does
not create a Mate change, recipe or release. HQ owns ref permissions, including the
difference between isolated and shared applications; zcp neither invents a branch policy
nor retries a refused publication.
`GitPushState` is not written and reads `unconfigured`, so for such a pair:
`git-push-setup` still asks for a remote and a personal access token and answers
`INVALID_PARAMETER` without one, and HQ issues no such token; `zerops_deploy
strategy="git-push"` answers `PREREQUISITE_MISSING`; launch-production stops at
`source-control-required` with blocker `git-push-unconfigured`; pool-migrate refuses `no-origin`
(`spec-workflows.md` §13 PM-9); export answers `compose-ready` with a `buildFromGit` naming HQ's
address and no warning, a bundle the platform's import refuses (`spec-workflows.md` §12.5).

Plain passes share Mate wiring's pair lock and 30-second-to-10-minute backoff.
A refused key stops further HQ calls for that pass, including further key rechecks.
A seeded-main refusal names its state and remedy; the remedy uses `zcp hq git fetch`
for authenticated reads. Subsequent passes inspect a digest of the checkout's HEAD,
branch refs, origin and Git status and do not repeat enrollment or setup until that
input or the HQ identity changes. Mate wiring currently retains only its timed
backoff for these refusals.

On the mounted checkout, `zcp hq git <git-arguments>` runs native Git with the live
project key in an origin-scoped `http.extraHeader` environment entry. Setup supplies
that header to its remote Git process through SSH stdin. Neither path writes the header
into `.git/config`, copies the key into `GIT_TOKEN`, or creates a credential file.
Inherited Git tracing is removed before the key reaches a Git subprocess. External
remotes receive no HQ header. The wrapper redacts the exact key from stdout and
stderr, including configuration listings. The key and origin are read again on each invocation.

HTTP refusals preserve HQ's status, code and reason: missing/refused keys (`401`),
wide keys, non-plain placement or Zerops refusal (`403`), project removal
(`404`), invalid repository names (`400`), and unavailable/unanswered HQ or Zerops
(`503`). A key recheck is one request with no recursive recheck; even a successful
recheck does not replay the original operation. Project HTTP calls do not follow
redirects or retry `503` responses. Native Git cannot expose HQ's JSON refusal;
after an authentication failure naming this exact HQ origin, `zcp hq git` reads
project self once to obtain that verdict and apply the same recheck rule. It
preserves Git's exit code and never repeats the Git command. That verdict read and
its recheck share a 15-second deadline. The wrapper refuses in Mate mode, whose
git reaches HQ through `zcp git` with the project key (§6.8, §2.8), and forwards cancellation as SIGTERM with a
five-second cleanup window. Output retains only a suffix that could begin the
key; ordinary lines pass through immediately, while an ambiguous partial key
waits for more output or exit.

Witnesses: `TestProjectClient_*`, `TestReconcileHQRepositories_PlainProject_*`,
`TestRunGit_*`, and `TestGitEnv_DoesNotExposeAuthorizationThroughInheritedTracing`.

### 6.8 A dev repository's git runs in its dev service

`zcp git <host> [-c <key>=<value>]... [-C <dir>] <subcommand> [<args>...]` runs one
git command in the dev service `host`, over ssh, in its checkout (the directory zcp's record says
its deploys run in, else `/var/www`; a lease's `/var/www`) or a cleaned `-C` path strictly below
`/tmp/` (a dev-side worktree) or `/var/www/` (a repository inside it, or below `/var/www/.crew/` a
builder's copy, where only reading subcommands run, with no `-c`, no `--output` and no optional lock) — never in the zcp container, never on its sshfs mount
(`cmd/zcp/git.go`, `internal/ops/git_brokered.go`). The remote command is `/bin/sh -c '<script>'`
whatever the login shell; the script unsets git's tracing, TLS, askpass and redirecting variables
and runs git with `GIT_TERMINAL_PROMPT=0`, every argument ShellQuoted; before git, its shell moves
into a scope of its own, `zcp-git-<pid>.scope`, as `zcp run`'s does (§6.9 *Its own scope*), since a
hook runs the repository's checks. stdout, stderr and the exit
code are git's (255 is ssh's own failure); `zcp git` prints nothing to stdout itself and runs before
CLI telemetry. stdin is git's only when the argv makes git read it — a standalone `-`, `--stdin…`,
`-F -`, a file option or operand naming `/dev/stdin`, `/dev/fd/0` or `/proc/self/fd/0`, or a
subcommand that reads it by its nature (`BrokeredGitReadsStdin`, one rule for plain and relayed
calls) — so any other call's remote reads nothing and a caller reading its stdin on, such as a
loop over hosts, keeps it. Ctrl-C or SIGTERM stops the ssh client with exit 130, saying the remote
git may still be running and its lock clears when it finishes. Refused with exit 2 before any ssh
call: a loopback or the container's own name, a name that is no hostname or lease alias, a call
outside a container to any host but `.`, a stage (naming its dev), a pool-keyed pair (naming the lease route), a lease
alias the lease check refuses (below), and any leading option but `-c` and one `-C`. Exit 1 is a
record zcp could not read.

**A merge or pull keeps the person's files.** Before git's own `merge` or `pull` runs, its arguments as
given, a check reads what the other side tracks and stops, naming the files, when git would write
over an untracked secret or an ignored file without a word. A merge leaves a file the other side did
not change since the two parted; a rebase, asked by the call or by `pull.rebase`, first writes them
all, then what each of this side's commits changed (GB-IGNORED, GB-DIVERGED). A pull fetches twice, the
check's without tags or pruning (GB-FETCH), so a push that lands between the two is not read; one with
`--append` merges what was fetched before it too (GB-APPEND). `rebase`, `checkout` and `switch` are git's own. Outside a container `zcp git . <args>` runs
the same in the current folder of a person's own machine (GL-OWNMACHINE).

**Leases.** A lease alias `<pool>-<n>` is asked about before any ssh call (docs/spec-workflows.md
§8 DP-2): `ops.LeaseTargetChecked` over the API client and orchestrators `zcp init`'s lease restore
builds, one renew of the record's lease. Only zcp's own lease records make an alias reachable, so
one it holds no record of is refused without asking anyone. A lost lease is refused naming the
release that drops its record; an unverified one — the orchestrator did not answer, or this zcp has
no orchestrator or API client to ask with — naming why and the status that asks again; a parked one
(DP-28) naming the unpark. Each is a refusal, exit 2, in the check's own words: nothing reached the
container. A lease the orchestrator gives zcp runs git in its checkout, `/var/www` of its
container, reached by the alias; in a Mate container a lease of a pool pair wired to HQ is relayed,
answered from that pool pair's record.

**Relayed or plain.** In a Mate container every subcommand of a pair wired to an HQ repository, or
of a lease of such a pool pair, is relayed, wired through or not (`isRelayedGit`): its checkout is a `blob:none` partial clone
(§10.10, *A Mate's git*), so `checkout`, `show`, `log -p`, `worktree add` or a hook may fetch
contents lazily and ask for a credential again and again. Every other call is the plain
passthrough, with no helper. A relayed call also refuses, with exit 2, git's `credential`
subcommands, a stdin over 1 MiB, and a user `-c` (named, never its value) under `credential.`,
`http.`, `url.`, `protocol.`, `remote.`, `include.`, `includeif.`, `uploadpack.` or `alias.`, or
`core.sshCommand`, `core.askPass`, `core.gitProxy`, `core.fsmonitor`, `fetch.parallel` or
`submodule.fetchJobs`, matched in any letter case.

**The relay** (`internal/ops/git_brokered_relay.go`). The script keeps the session's stdin as
descriptor 3 (answers) and a dup of its stderr as 4 (frames, so a hook's `2>/dev/null` swallows
none), with copies of both at 8 and 9. A helper whose 3 or 4 is not the same file as its copy
(`test -ef` on `/dev/fd`, where the system has it) answers nothing at once and writes no frame: a
hook pointed it elsewhere, or closed it and git reused the number — on Linux git-remote-http's
sockets take it without close-on-exec, and a frame written there would go onto the wire while the
helper waited for an answer that never comes. A stdin the argv asks git to read is sent first and staged whole into
`/tmp/zcp-stdin.XXXXXX` before git starts; any other call's git reads `/dev/null`, so 3 carries
answers only. git runs with `-c credential.helper=`, clearing every persisted helper, then zcp's
one-line get-only POSIX helper and `credential.useHttpPath=true` under `GIT_ALLOW_PROTOCOL`
(https, HQ's scheme, `file` only for an absolute `.bundle` path in
argv), which overrides every `protocol.*` key in the checkout's config. The helper takes the call's
lock, `mkdir /tmp/zcp-relay-<nonce>.lock`, giving up 90 s by the clock (`date +%s`) after it began,
and writes `ZCPCRED-<nonce> <pid> <protocol> <host> <path>` on 4. zcp takes a frame out of ssh's
stderr only at a line's start with this call's nonce, never relays it, and writes exactly one
answer line per frame with a readable id: `<pid> <host> <user> <password>`, `<pid> <host> - -`
(declined), or `<pid> - - -` (malformed); a line over 64 KiB is relayed as git's output, never
parsed, and a frame grown past it is answered as malformed. The helper takes only an answer
echoing its pid and host, hands git nothing for a decline, so git never sends an empty password,
and frees the lock when it ends or is signalled. A call says at most 32 distinct lines.

When git exits the script writes `ZCPEND-<nonce>` on stdout, then `ZCPDONE-<nonce> <exit>` on 4,
and the call ends there: zcp answers no further frame, closes 3 so a waiting helper frees the lock,
revokes the call's tokens at once, and returns the marker's exit code. git's stdout passes through
a pipe of zcp's own, copied to the caller at the caller's pace with ssh waiting behind it and the
end mark taken out, so no byte git wrote is lost however slowly the caller reads. A session still
open a second after both the marker arrived and every byte before the end mark reached the caller
is ended: a process a hook or alias left running may hold descriptors 3 and 4, or stdout too, and
what it writes to stdout after the end mark is dropped. Once ssh ended, zcp reads the stdout pipe
while it gives more or the caller is still being written to, and closes one silent for 2 s; a call
the caller stopped waits at most 2 s for it. A caller whose reader went away ends the copy, which
closes the pipe: ssh dies of SIGPIPE writing to it, as it did writing there itself, and the remote
git with its session. `zcp git` catches SIGPIPE and never ignores it — an ignored disposition
survives exec, a caught one is reset in every child — so its own write fails with EPIPE while ssh
keeps the default; the call still revokes its tokens, and returns git's exit code when the marker
came first, else ssh's failure (`TestHandleSIGPIPE_*`).

**A relay frame is answered only from zcp-side records and the call's own argv — never from the
dev checkout's config, which the dev service writes, nor from `ServiceMeta.RemoteURL`, written from
the checkout's live origin: HQ mints for any repository the application mounts.** HQ's own origin,
from the Mate's identity, is answered for any path with the Mate's project key under `mate` (§2.8).
`https://github.com` is answered, for reads alone, for the record's HQ origin, which zcp writes
from HQ's state (while it names none, HQ's live origin of the record's repository, read once), and
for a URL a fetch, pull, push, ls-remote or clone names as a positional argument. A remote name, a
`url.insteadOf` rewrite and a URL anywhere else in argv count for nothing; everything else is
declined and said once.

**Tokens and access.** For a GitHub repository zcp asks HQ, as the Mate (§6.6), `GET
/api/mate/git-credential?host=github.com&path=<owner>/<name>&access=read` with the path in
HQ's canonical form (lower-cased, no `.git`; a path that is no `owner/name` is declined unasked),
once per repository per call, and answers git with that token as often as git asks. `read` is the
only access zcp asks, for a fetch, clone, ls-remote, a lazy fetch and zcp's own relayed scripts:
HQ alone pushes to GitHub (§5.10, *HQ alone pushes to GitHub*). A call whose subcommand is `push`
is answered for HQ only. When git asks, inside it, for a GitHub repository the call would answer a
read for, zcp answers nothing, asks HQ for no token, and says once why, in words chosen by the
repository. For the one HQ mirrors the pair's code to (`BrokeredGitRelay.Mirror`: the record's HQ
origin while its mode is `github`, or the live origin read in its place) it says what to do
instead — push the branch to `origin`, its repository in HQ (`zcp git <host> push origin
<branch>`), and open its change; HQ puts the change's branch on GitHub and opens its pull request,
and a branch of that name GitHub already holds is continued by fast-forward (§5.10 *Continue in
the person's branch*); GitHub's default branch moves only by a merge; a checkout whose `origin` still
names GitHub is moved by develop's start. For any other repository — a URL in the push's argv, an
origin only followed — it says that zcp gives no token that pushes to GitHub and that HQ pushes
only to the repository it mirrors, and names no push to `origin`: nothing HQ does would carry it
there (`TestBrokeredGit_Relay_PushToAGitHubRepositoryHQDoesNotMirror_ToldNoPushToOrigin`,
`TestBrokeredGitRelayFor_OnlyAnOriginKeptOnGitHub_IsTheMirror`). git ends on the declined
credential (`could not read Username`, exit 128). The push runs as the one ssh call it is: nothing reads the checkout's config or commits
first (`TestBrokeredGit_Relay_PushToGitHub_RefusedWithoutAskingHQ`). zcp cannot tell a push's own
request from a read git starts inside it, so such a read is refused with it; a checkout whose
origin is HQ fetches its lazy contents from HQ. A push a hook starts inside a call that is no push
gets the call's read token, and GitHub refuses it. Each token is revoked when the call ends, also
when it was cancelled — `DELETE
/installation/token` at GitHub's API on a detached context, best effort, a failure one stderr line
naming the repository, never the token. The relay never revokes the project key. No credential
reaches ssh's argv, the caller's stdout or stderr, or a file the call leaves in the dev service.

**Residual risk.** Code the call starts in the dev service — a hook, an alias, what a hook runs —
inherits descriptors 3 and 4 and can ask, while the call lasts, for what the call is answered with:
a read token for the pair's GitHub repository and the project key. The key grants access to every HQ
repository of the application and to the project's Zerops API (§3.3). zcp asks HQ only for
GitHub tokens that read; what HQ answers a request for any other access is HQ's to state.

**What stays.** `zcp hq git-credential` and the helpers persisted in a checkout's `.git/config`
keep working, for HQ and for reads from GitHub (§5.10, *The helper*); a relayed call clears them
for itself, so there they are inert. Agent guidance names `zcp git <host> …` for every git command of a Mate's dev repository —
the develop, delivery and pool-migrate atoms, the AGENTS.md git host, and the words zcp gives
about changes, origins, branch refusals and their remedies — found by the record's repository
(`repoDevHost`; a recipe may name it otherwise), the agent's worktrees below `/tmp/wt-<branch>` in
the dev service, and a lease by its alias; a project without a Mate
keeps `zcp hq git` on its mounted checkout (§6.7), where `zcp git` has no Mate identity to answer
with: a text it reads too keeps the commands it gave before `zcp git` — the git-push refusal and
pool-migrate's work branch byte for byte, gated on `runtime.Info.MateEnabled`; an atom, which has
no axis for a Mate, with its Mate's form in an "In a Mate" paragraph of its own
(`TestGitPushToHQ_PlainProject_KeepsTheCheckoutPushWords`,
`TestPoolMigrate_WorkBranch_FromChangeCurrentOrUpstream`,
`TestAgentGitContent_OutsideAMateKeepsItsCommands`). A Mate's branch refusal of a history of its own
carries the commit zcp's command read in the service (`ZCP_BASE_NOT_SEED <commit>`), so its remedy
names `zcp git <host> branch -f own-history-<commit> <commit>` literally
(`TestBaseBranchRefusalRemedy_Mate_NamesTheCommitLiterally`); a plain project's remedy is unchanged
(`TestBaseBranchRefusalRemedy_PlainProject_Unchanged`). No agent-facing text runs git on the mount,
in the agent's own shell, in a zcp-side worktree, in a `$(git …)` substitution or a `$(zcp git …)`
that fails open, nor tells it to delete `index.lock` or force or prune a worktree
(`TestRepoLint_RLMountGit_NoAgentTextRunsGitOnTheMount`, `TestAgentGitTexts_RenderedCommandsRunInTheService`). A binary
older than `zcp git` given one starts an MCP server and hangs: only a downgrade, or a revert of the
release that shipped `zcp git` after the guidance that names it, brings that back. A remote side
killed before its traps run can leave an empty `/tmp/zcp-relay-<nonce>.lock` or a
`/tmp/zcp-stdin.XXXXXX` holding the caller's own stdin, never a credential; a stopped call's
`index.lock` clears when its git ends, and nothing tells an agent to delete it. After a `zcp git`
that changes files, the mount's directory listings can show the old state for up to the 20 s of
§6.5.

Witnesses: `TestBrokeredGit_Relay_RemoteAddedInCheckoutConfig_Declined`,
`TestBrokeredGit_Relay_RemoteURLRecordIgnored`, `TestBrokeredGit_Relay_NoSecretInArgvStdoutStderr`,
`TestBrokeredGit_Relay_PartialClone_LazyShowCheckoutWorktreeAnswered`,
`TestBrokeredGit_Relay_PersistedHelperNeverRuns`,
`TestBrokeredGit_Relay_HelperDescriptorsNotTheSessions_AnswersNothingAtOnce`,
`TestBrokeredGit_Relay_DoneMarker_DetachedHolderDoesNotHoldTheCall`,
`TestBrokeredGit_Relay_DoneMarker_SlowReaderGetsEveryByte`,
`TestBrokeredGit_Relay_DoneMarker_StdoutHolderBoundedByTheGrace`,
`TestBrokeredGit_Relay_CallerStdoutGone_EndsWithGitsExitCode`,
`TestRelayStdout_EndMark_TakenOutWhereverReadsSplitIt`,
`TestBrokeredGit_Relay_CancelledCall_StillRevokesOnDetachedContext`,
`TestBrokeredGitFrames_EveryFrameWithReadableId_GetsExactlyOneAnswer`,
`TestBrokeredGit_StdinReaders_PlumbingStdinPathsAndSeparatedValues`,
`TestBrokeredGit_Relay_PushToGitHub_RefusedWithoutAskingHQ`,
`TestBrokeredGit_Relay_Realignment_GitHubsTipReadByAddress_PushedToHQ`,
`TestBrokeredGit_Access_NonPushCallAsksRead`,
`TestBrokeredGit_Access_PushInsideNonPushCall_GetsReadAndFails`, `TestRunGitCmd_*` (leases:
`TestRunGitCmd_LeaseAlias_NoRecord_Refused`, `TestRunGitCmd_LeaseAlias_NotVouched_RefusedBeforeSSH`,
`TestRunGitCmd_LeaseAlias_Parked_RefusedNamingTheUnpark`,
`TestRunGitCmd_LeaseAlias_Owned_RunsInTheLeaseCheckout`; plain stdin:
`TestRunGitCmd_PlainCall_StdinOnlyWhenGitReadsIt`).
The relay tests run
the real script against real git under `/bin/sh` and, where installed, dash and busybox `sh`.

### 6.9 A command runs in its service

`zcp run <host> [--] <command> [<args>...]` runs one command in the service `host`, over ssh
(`cmd/zcp/run.go`, `internal/ops/service_run.go`) — where the code's runtime and dependencies are.
The same command started in the zcp container on the sshfs mount runs on zcp, reads every file over
the network and takes the cores and memory the Mate itself runs on; where the mount holds
`node_modules` it works, slowly, and nothing says it ran in the wrong place.

- **Where.** In the folder of the service the caller stands in: zcp mounts `host`'s `/var/www` at
  `/var/www/<host>`, so a call from `/var/www/<host>/<rel>` runs in the service's `/var/www/<rel>`
  (`ops.ServiceRunDir`). From anywhere else it runs in the service's checkout, as §6.8 finds it.
- **Which host.** The host is resolved once, for both commands (`gitTargetOf`): `zcp run` refuses,
  with exit 2 and before any ssh call, what `zcp git` refuses — a loopback or the container's own
  name, a name that is no hostname or lease alias, a call outside a container, a stage, a
  pool-keyed pair, and a lease alias the lease check refuses (§6.8 *Leases*) — in its own words,
  and a call with no command.
- **The command.** The remote command is `/bin/sh -c '<script>'` whatever the login shell: the
  script changes into the folder and runs the argv, every argument ShellQuoted, so a shell builtin
  is a command too and a shell line goes in as `sh -c '<line>'`. stdin, stdout and stderr are the
  command's, byte for byte, and the exit code is its own (255 is ssh's own failure, 1 a record zcp
  could not read); the script's shell stays to report it, so a command a signal ended is its
  128+n — 137 for one the kernel killed for memory — never ssh's 255; `zcp run` prints nothing to stdout itself and runs before CLI telemetry. stdin
  always reaches the command, as ssh's does, so a heredoc or a pipe feeds it and a caller reading
  its own stdin on — a loop over hosts — gives the call `</dev/null`. A reader of the output that
  goes away (`zcp run <host> … | head -1`) ends the call with 141 and no line of zcp's, as it ends
  any command writing into a pipe.
- **Stopping.** Ctrl-C or SIGTERM stops the ssh client with exit 130, saying the command may still
  be running: a time limit belongs on the command, under the caller's own limit (`zcp run <host>
  timeout 540 …` under a 600 s one). A long-running
  dev server is `zerops_dev_server`'s, never a `zcp run`.
- **Node's heap.** Node sizes its heap from the RAM Zerops grants the container at that moment, some
  256 MB on an idle service, so a build the service has RAM for died there. The script gives every
  Node a heap of 75 % of the RAM the service may grow to (a lease: its pool), through
  `NODE_OPTIONS`; a heap size already in it stands, and so does one the command sets itself. It is one
  process's ceiling, not a share kept free: beside a running dev server a command sets a smaller one. The
  maximum is read from Zerops at each call, within 4 s; unread, Node's own default holds. zcp owns the
  measure (`ops.ServiceNodeHeap`): `zcp node-heap <host>` answers it on one line,
  `{"maxRamGb":2,"heapMb":1536}`, or `{"error":…}` with exit 1, for the Mate, which gives a crewmate's
  setup and check the same heap. A lease's dev servers get it in their overlay (DP-22 of
  `docs/spec-workflows.md`), beside the `NODE_OPTIONS` of the service or of the project
  (`TestLeaseOverlay_NhDevServer_AServerGetsThePoolsHeap`).
- **No credential.** The call is the plain passthrough in every container, relaying nothing: git
  against the Mate's HQ is `zcp git`'s (§6.8).
- **Its own scope.** An ssh session into a Zerops container is served by the platform's agent, so
  everything it runs lands in the agent's systemd service, `zerops-zembed.service`, whose task limit
  is systemd's default, 15 % of the container's `pids.max`: 300 of 2000, while the service's own
  processes run under the container's 2000 alone. A repository's checks run their stages at once,
  each with thread pools sized to the cores, and pass 300: the kernel refuses their threads and
  processes (EAGAIN), and stages fail at random and pass on a rerun. So the script's shell first
  moves itself into a transient systemd scope of its own, `zcp-run-<pid>.scope`
  (`ops.ownScopeStep`): `sudo -n busctl call` of systemd's `StartTransientUnit` with the shell's
  own pid — the call `systemd-run --scope` makes for itself — `TasksMax=infinity`, since a scope
  gets the default 300 too and the container's 2000 stays the only bound, and
  `CollectMode=inactive-or-failed`, so the unit is gone once its last process ends. The shell itself
  moves, so the command is the process it was: its user, environment, folder, descriptors, session
  and signals (`sudo` resets the environment, so nothing of the command runs under it; only `sudo`
  and `busctl` run as root, reading `/dev/null` and writing nothing). systemd moves the pid when it
  runs the job, after it answered, so the shell waits until its own cgroup names the scope, at most
  a second. Where `sudo -n` needs a password, `sudo`, `busctl` or the system bus is missing, or
  systemd refuses, the command runs where it is, as before, with no word of it. The same step, each
  with its own name, starts every script zcp runs over ssh for the repository's own work: `zcp
  git`'s, plain and relayed (`zcp-git-`; a hook runs the checks), a lease's `prepare`
  (`zcp-prepare-`) and the supervisor zcp starts in a lease with the dev servers under it
  (`zcp-devsup-`; docs/spec-workflows.md §8 DP-13, DP-14). zcp's own reads and writes over ssh, a
  deploy's `zcli push` and the relayed git zcp runs for itself stay where they are: a process or two
  each.

### 6.9a Where an agent learns where code runs

An agent's context in a Mate is composed from these layers; the Mate server owns the first three, zcp the rest.

| Layer | Owner | Chat and Draft | Crew |
|---|---|---|---|
| Harness system prompt and the Mate's runtime instructions | Mate server | yes | yes |
| Crew rules, brief, job | Mate server | — | yes |
| `<zerops-where>` in front of each person's message (§2.8c) | zcp `where`, placed verbatim | yes | — |
| `CLAUDE.md` → `AGENTS.md`, re-read after every compaction | zcp | yes | yes |
| MCP tool descriptions and results | zcp | yes | yes |
| Workflow briefings (atoms) and knowledge | zcp, when the agent asks | yes | yes |

**The release owns zcp's rules; people own AGENTS.md.** In a Mate zcp's instructions are its own
file, `.zcp/AGENTS.zcp.md`, which zcp alone writes, whole and atomically, with the running zcp's text and
one include per workspace repository. It writes it at each serve's start, after a tool call that changes
the pairs, and at `zcp work`'s start once the release loader has committed that zcp, so an update reaches
the rules before the next session loads them. `AGENTS.md` carries one line that imports the file (Claude
Code follows it through `CLAUDE.md`'s `@AGENTS.md`; OpenCode's config lists the file; Codex gets it whole in every
conversation, a crewmate's too, through the link `~/.codex/AGENTS.md`; the Mate server links a second
account's Codex home to it at its next start), and `CLAUDE.md` the include
of `AGENTS.md`. zcp writes those two files only to create a missing one or, once, to put that line in place
of the old ZCP managed block or of the include of itself in a `CLAUDE.md` that `AGENTS.md` links to, keeping every other line and leaving a file saved meanwhile as saved
(`internal/content/mate_rules_SENTENCES.md`, `cmd/zcp/work_agents_SENTENCES.md`). Outside a Mate the
managed block stays, and turning Mate off or on leaves only the instructions of the present mode (MR-REUSE,
OF-SWITCH). The rules file belongs to the container's user and is read-only, so an agent that saves its own
instructions to `~/.codex/AGENTS.md` is refused instead of changing every agent's rules; an agent that changes the
mode first can still write it, and zcp's next refresh writes the text back. A `~/.codex/AGENTS.md` with other text
stays as it is, and zcp logs that Codex does not get the rules. MCP server instructions cannot carry the rules: Claude Code cuts them at about 4 KB.

**One rule, one home.** "App code lives where it runs, on Zerops — a runtime service zcp mounts or a
lease — is edited on its mount and runs there with `zcp run <host>`; with neither, one is made
first" is stated once, in `AGENTS.md`'s container block, for every container zcp, in a Mate or not. Briefings, tool texts and the crew rules
name the copy and use `zcp run`; none restates the rule or shows another way to run a command (plain
`ssh`, a command on the mount).

**The state the decision needs is reported by its owner.** Whether a dev copy exists is the fact the
agent decides on. `zcp where` reports it on every turn, including the turn of a project with no part
yet (W-2), so a first request on an empty project meets "no dev copy, bootstrap" before any code is
written.

**Crew.** The crew rules run a writer's commands in its copy with `zcp run <host>`, never plain
`ssh`, which shares the container's SSH task limit (§6.9 *Its own scope*).

### 6.10 A Mate messages its person's other Mates

A Mate lists the other Mates it may ask and asks one of them for something in its project, with no
click per message: its owner's, and a colleague's in the same organisation whose owner lets people
with access ask it (its setting `asks: "people"`; `"owner"` keeps it to its owner's own Mates). The
ask goes at once when everyone who can use the asking Mate can open the asked Mate's project; where
some of them cannot, it waits for one Send by a person who can, as a `mate.message` proposal in the
asking conversation (zeropsio/mate-hq:spec/mate-link.md, "Who may ask a Mate"). A Mate is never its
own peer, and automated Mates are neither listed nor reachable. zcp lists and sends; HQ decides who may be reached, stores and
delivers each message, and makes the answer. zcp keeps no record of a message. The Chief is one of
its person's Mates: a Mate asks it this way, and it hands project work to its person's other Mates
this way, one message per Mate, several in one turn.

**The tools.** Both register in a Mate's container that can address its HQ (a project key, a
project and HQ's origin), the Chief's included, and neither registers anywhere else
(`internal/tools/mate_messages.go`).

- `zerops_list_mates`, no input, lists the peers: each one's name and project, a plain state and
  its `projectId`, a colleague's named by its owner when the Mate state's `ownerUserId` was read;
  after them the unreached Mates HQ answers, apart: those whose ask waits for a person's Send
  (`reason: "send"`), then those not askable from here (`"owner_only"`), each with HQ's words on why and the way on.
  The list and a detailed send use the same receiver state. Deletion, setup and stopping come first.
  A complete empty listing can prove absence before hand-over, start or restart.
  HQ reads the computer only of a Mate it has no connection to, so a stopped, stopping, starting or failed
  computer takes precedence over a refused key, update or restart. A running computer alone
  cannot prove that the Mate answers. A live Mate can need an update, lack its owner's sign-in
  or have a usage limit with an optional UTC reset time. During reconnect grace the link can still
  say `up` while `delivery` says `on-wake`. The send uses `delivery` to explain the wait.
  HQ's peers do not mark the person's
  Chief, so zcp names the peer whose project the `chief` of the Mate's state (§2.8) names as "your
  person's Chief"; no state heard marks none.
- `zerops_message_mate` takes `{ to, words, attachmentTitle?, attachmentText?, id? }`. `to` is a
  Mate's name, matched case-insensitively, or its `projectId`, over the peers and the unreached
  Mates both. It sends only when `to` matches exactly one Mate HQ lists, a peer or an unreached Mate
  whose ask waits for a Send; one not askable from here sends nothing and answers HQ's words; several
  matches, in either list, or none send nothing and list the candidates, so a name never sends to
  another Mate HQ lists than the one the agent meant. HQ's refusal `403 forbidden/project_not_reached`
  is the ask that waits: the result is the proposal document of §2.11, kind `mate.message`, to that
  Mate, its `reason` HQ's words and its words the ask's with an attachment folded in under its title
  (an approval carries words only; over 8000 characters together refuse it), and its `note` tells
  the agent nothing was sent yet, the answer comes back to this conversation once a person sends it
  and none comes once someone closes it with Not now, that it is not told which (so it never says
  later the ask still waits), and to go on with its work, never asking again on its own or reaching
  that project another way; when the person asks for it again, it asks again, a new card. Otherwise it sends
  and answers one JSON document, as the proposal tools do, in the one text block:
  `{ "message": { "id", "chainId", "hop", "to": { "projectId", "projectName", "mateName" },
  "delivery" }, "note" }`. A detailed send includes both names even when either is empty.
  The Mate's client reads `message` to draw the ask and, until an answer
  whose `inReplyTo` is its `id` arrives, the wait for it. `note` gives the delivery condition alongside the receiver's state.
  A restart alone cannot satisfy `on-update`. During deletion, delivery remains uncertain.
  Answers arrive as new messages after the agent's turn, without waiting or polling. A refusal is an error result in words that say what to do.

  Each ask has an `id`, a UUID the tool makes. If HQ does not answer, the tool sends the same ask
  once more after 2 s under that `id`. If the outcome is still unknown, it answers
  `{ "message": { "id" }, "note" }`, and `note` tells the agent to send again with that `id`, the
  same words and the same attachment. zcp keeps no id itself: a call without `id` is a new ask. With
  an `id`, a `to` that matches no Mate the agent can ask goes to HQ as given, because HQ may hold the
  message already.

**The routes,** under `Authorization: Project <ZCP_API_KEY>`; the key names the sending Mate.

- `GET /api/mate/peers` → `200 { "mates": [{ "projectId", "projectName", "mateName", "awake",
  "receives", "signedIn", "ownerUserId", "ownerName", "act", "link", "computer"?, "computerSeen"?, "computerServiceId"?, "limit"? }], "unreached": [{ "projectId", "projectName",
  "mateName", "ownerUserId", "ownerName", "reason", "lacking", "words" }] }`, each by Mate name, then project name. A caller with no owner gets empty lists.
- `POST /api/mate/messages` with `{ "id"?: <uuid>, "to": <projectId>, "words": <1–8000 characters>,
  "attachment"?: { "title": <1–200 characters>, "text": <1–40000 bytes> }, "serving"?: { "message"?: <id> },
  "askedBy"?: <Zerops user id> }` → `201 { "id",
  "chainId", "hop", "to", "delivery", "act", "link", "computer"?, "computerSeen"?, "computerServiceId"?, "limit"? }`.
  Both answers carry HQ's current `act` (null when none) and `link`. Without them, zcp uses the peer flags or the send's delivery.
  `computerSeen` dates the reading of `computer`, which holds `{ "id", "project", "containers": [{ "id", "status" }] }`.
  The container with `computerServiceId` decides. Without a match, only a single container can decide.
  An empty array proves absence. A missing reading proves nothing. `delivery` is, first that holds: `on-update` when the
  receiver is below HQ's version floor, `on-wake` when its link is closed, `on-sign-in`
  when no login of it has the owner as its present signer, else `now`. Refusals are `{ code,
  reason }`: `400 invalid/to|words|attachment|serving|askedBy` (serving: a message HQ does not hold for the sender's project), `413 too_large` (a body over 64 KiB),
  `403 forbidden/automated` (the caller is an automated Mate, whose peers list is empty too),
  `404 not_found/mate_not_found` (no Mate there, another person's Chief, automated, ownerless, or in a
  project none of the asking Mate's people can open, alike so nothing leaks),
  `403 forbidden/project_not_reached` (some of them cannot open it: `lacking` names them and
  `words`, which zcp passes to the agent unchanged, say so and the way on: the ask waits for a
  Send), `403 forbidden/owner_only` (its owner keeps it to their own Mates; `words`), `409 conflict/self`, `409 conflict/cannot_receive` (the caller is
  below HQ's version floor, so it could not take the answer),
  `409 conflict/too_many_hops`, `409 conflict/request_reused` (HQ holds another message under `id`), and
  `429 too_many_requests/messages_per_hour`. HQ answers a repeat of the same `id`, `to`, `words`,
  `attachment` and `serving` with the message it holds; where the sender can no longer ask that Mate, the
  receipt carries only `id`, `chainId`, `hop` and `to.projectId`, its names and `delivery` empty. `serving` names the
  message the sending run answers, as the Mate server's serving file holds it at the send (C-17 of
  `docs/mate-contract.md`): with `message`, the ask joins that message's chain one hop on; `{}` (a
  turn no message started, a person's) starts a chain of its own at hop 1; without `serving` (a
  server that writes no serving file) HQ chains it to the sender project's highest open message.
  If line 3 names the person who asked for the turn themselves, zcp sends their id as `askedBy`.
  The agent can neither supply nor see it. If the id belongs to the asking Mate's owner,
  HQ sends it to the asked Mate and back with the answer. Otherwise HQ silently drops it.

**What HQ and the Mate server do with it.** Only a Mate at HQ's version floor or above
gets `message` frames; one below keeps them waiting until it is updated. HQ re-checks
the owner and sends `{ "type": "message", "message": { id, chainId, hop, kind: "ask" | "answer",
inReplyTo?, from, words, attachment?, askedBy?, end?, pictures?, sentAt } }` when the link is open, and again after each
later link opening for every message not yet taken, oldest first; an asleep receiver is never
started for one. The receiving Mate records the message durably and reports `message-taken`, works
it as the next run of its one conversation (never steered into a run already going), attributed to
the sending Mate and never to the person, spending its own agent login only when that login's
signer is the owner, and reports `message-ended` with `answered`, `failed`, `stopped` or
`declined`, and for an ask the run's last answer (at most 8000 characters), with every picture its
words show that the answer kept uploaded and named in `pictures`, at most 8: zcp's (`shot-N`,
*A change's pictures*) as they are, any other as a re-encoded copy; the receiving
Mate reads each once, before `message-taken`, and its agent gets them as a person's attached
pictures (zeropsio/mate-hq:spec/mate-link.md, _Mate messages_, Pictures). HQ answers
`message-ack`, and the Mate repeats every unacknowledged `message-ended` on each new link. From an
ask's end HQ makes the answer automatically, `kind: "answer"`, to the asker, which wakes it as its
next run; an answer is always delivered. A message is a colleague's request, never the person's
approval. A chain is an ask, its answer and every ask sent from a run a message started: HQ alone
attributes hops, from the open-message window it records between `message-taken` and
`message-ended` (at most 24 hours), so the container cannot forge them. An ask past
`HQ_MATE_MESSAGE_HOPS` (default 4) is refused, and asks are limited per owner to
`HQ_MATE_MESSAGES_PER_HOUR` (default 60), counted across all their Mates; answers count toward
neither.

**An ask from outside.** An AI app a person connected to HQ (ChatGPT, Claude, Codex…) asks that person's own
Mates the same way (zeropsio/mate-hq:spec/assistants.md). Its message names the app in `assistant` and has no
`from`; HQ keeps the answer for the app. zcp has no part in it: such an app is no peer, so `zerops_list_mates`
never lists it, and an ask the serving run sends on joins its chain through `serving` as any other.

### 6.11 A Mate proposes a task for its application's board

An application's **Board** is HQ's task record for it: every task, who put it there, who has it.
A person puts work on it from a conversation, and the application's Mates take it — the automated
pool by itself, a person's own Mate only when that person takes it. An agent never puts a task on
the board: it proposes one, Mate draws a card in that conversation, and the person's own client
writes the task when they press Put on board. Work the person asked for, and anything it needs, is
done now in its own change (*What one change holds*, §10.10) and never proposed instead, unless they
ask to put it on the board (their words, or Mate's Put on board and `/board`): then that work is
proposed, never started. Work the agent finds unasked outside every open change — another part,
another repository, an unrelated bug — is proposed, after a read of the board, and never started.

**The tools.** Both register in a Mate's container (§2.0) and nowhere else (`internal/tools/board.go`);
the Chief has its own `zerops_board_propose`, below. Both answer, without asking HQ, that a Mate whose state (§2.8)
names no application has no board.

- `zerops_board_propose` takes `{ title, brief, mate? }`: `title` one line of 1–120 characters, `brief`
  1–8,000, both trimmed and counted in UTF-16 code units as Mate's card cuts them (an emoji is two), within the bounds HQ takes for a task put on the board; outside them
  nothing is proposed and the refusal names the bound. It writes nothing and, without `mate`, asks HQ nothing. It
  answers `{"proposed":{"board":{"title":"<title>","brief":"<brief>"}},"nextActions":"…"}`,
  telling the agent that nothing was written, to say one sentence — that it proposed the task for
  the board, in its card, naming no place for it — never to start that work itself on any branch, and to go on with
  what the person asked for. Its annotations are those of a proposal: read-only, since it writes
  nothing, and not idempotent, since each call draws a new card.
- `mate` names another Mate that takes the one task, by its Mate name or project id. zcp resolves it with one
  `GET /api/mate/peers` over every Mate HQ lists, also one this Mate cannot message, and answers
  `proposed.board.for` (`{"projectId","mateName"}`): the card's Put on board puts the task on that Mate's
  application's board for it, as the Chief's below. No such Mate, several of the name (each listed with its
  project id), the owner's Chief, an HQ that does not answer, and `mate` beside a plan propose nothing.
- `zerops_board_propose` takes, instead of `title` and `brief`, a **plan**:
  `{ tasks: [{ key, title, brief, needs? }] }`, 2–20 tasks in the order they land, for work whose
  steps build on each other's changes; a call with both proposes nothing. `key` names the task
  within the plan: one line of 1–40 characters of `a-z0-9-`, each its own. `title` and `brief` take
  one task's bounds. `needs` names the keys of this plan's tasks it builds on, repeats dropped; HQ
  holds the task until each of them is met. A plan outside these bounds, a need naming a key no task
  of the plan has, and needs that go in a circle (a task needing itself included) are refused,
  nothing proposed, with words naming that task, key or circle. It writes nothing and asks HQ
  nothing. It answers
  `{"proposed":{"board":{"plan":[{"key","title","brief","needs":["<key>"]}]}},"nextActions":"…"}`,
  the tasks in the agent's order, `needs` always a list, telling the agent the same as for one task
  of the plan as a whole, and to start none of its tasks.
- `zerops_board_list` takes `{}` and reads `GET /api/mate/tasks` under the project key, once, within
  3 s to connect and 10 s to answer. It answers
  `{"tasks":[{"id","title","state","with"?,"from"?,"needs"?}],"more"?,"nextActions":"…"}`, the open
  tasks in HQ's order, at most 100, `more` counting the rest. `state` is HQ's, `held` among them for a
  task on the board that waits on the tasks it needs; when one is listed, `nextActions` adds that a
  held task covers its work like any other.
  `with` is who has the task: "your person, in this Mate" for a task this Mate's person took into
  it, "a person, in <Mate>" for another Mate's person, "<Mate>, an automated Mate" for the pool's,
  absent for nobody. `from` is where the task came
  from: "a conversation in this Mate" or "in another Mate" for a conversation's, "a person, on the
  Board" for one a person put on the Board directly, else HQ's label of its source, absent when HQ
  has none. `needs` is what the task waits on, when HQ's answer carries
  it: `[{"id","title"?,"state"}]`, `title` HQ's or else that of the open task of that id, `state`
  HQ's (`waiting`, `met` or `broken`). `nextActions` tells the agent to propose only work no open
  task covers, and, when one does, to say so in one sentence and propose nothing. Its annotations
  are read-only and idempotent. HQ not answering, HQ refusing this Mate's access (its key, Zerops, or
  its project gone: the one derivation describe-change uses) and any other refusal are each said in plain words that tell the agent whether asking
  again helps; where only the read failed, the agent may still propose, since the person sees the
  board before they put a task there.

**The Chief's task for another person's Mate.** Only a Mate's person gives it work, so the
Chief (§2.11) hands work to a Mate its person does not own as a task on that Mate's application's
board; a question goes as a message (§6.10). In a Mate's container where `zerops_message_mate` registers, the Chief's `zerops_board_propose`
takes `{ mate, title, brief }`: `mate` resolved among the projects the person reaches to a Mate,
never the Chief, `title` and `brief` one task's bounds; no plan. It writes nothing and asks HQ
nothing beyond the organization read every org proposal makes, and answers
`{"proposed":{"board":{"title","brief","for":{"projectId","mateName"}}},"nextActions":"…"}`. The
card's Put on board is the person's direct put on that Mate's application (`POST
/api/apps/{appId}/tasks` with `forMate`, no `from`, since the Chief is placed in no application);
a person's Mate starts it when its person takes it, an automated Mate by itself.

**The route,** under `Authorization: Project <ZCP_API_KEY>`: `GET /api/mate/tasks` →
`200 {"tasks":[task]}`, the open tasks (`queued`, `held`, `assigned`, `working`, `waiting`,
`taken`) of the application HQ holds the Mate in, each with its `needs`
(`[{taskId, state: "waiting" | "met" | "broken", title}]`, empty for a task that needs none). zcp
reads of each task `id`, `title`, `state`, `label`, `mate` (`{projectId, name}`, nullable), `taker`
(`null`, `{kind: "pool", mateProjectId}` or `{kind: "person", userId, mateProjectId}`), `source.kind`
(`conversation` with its `mateProjectId`, or `board`, `{kind, title, putBy}`, a task a person put on
the Board directly) and `needs`. It reads them leniently: a missing `needs` or need `title` is
none, a state it does not know is told as HQ names it, a source kind it does not know is told by
`label`. The task's other fields are HQ's (`zeropsio/mate-hq:spec/protocol.md`).

**mate.** The engine opens a board ask from a `proposed.board` answer and draws its card in that
conversation: the brief, editable, and **Put on board**, which posts the task from the person's own
client (`POST /api/apps/:appId/tasks`, HQ's person door) and settles the card "On the board".
From a `proposed.board.plan` answer it draws one card for the plan — its tasks, their order and what
each needs — whose Put on board posts them in one write (`POST /api/apps/:appId/tasks/plan`), each
key's needs as the plan names them.
When a Draft does the work of a task a person took on this Mate, the agent's open names the task
(§2.8).
The answer to `zerops_workflow action="open-change"` gives `pullRequest` (the change's number)
and `pullRequestUrl` (`…/changes/<appId>/<number>`).

**Where the agent reads it.** AGENTS.md's *What one change holds* names `zerops_board_propose` for
unasked work found outside every open change and points at
`zerops_knowledge uri="zerops://playbooks/board"`, which holds the rest: list first, steps that
build on each other as one plan, never start it, one sentence, never a token asked of the person.

### Invariants

| ID | Invariant |
|---|---|
| MT-1 | A Mate's agent proposes a board task and lists the board's open tasks only in a Mate's container: the proposal writes nothing, answers `proposed.board` with the trimmed title (1–120 characters, one line) and brief (1–8,000), and names in `for` the Mate that takes the task when the agent gave `mate`, the only case that asks HQ (one read of its Mates); the list is one bounded `GET /api/mate/tasks` under the project key, at most 100 tasks with who has each and where it came from, and each failure says whether asking again helps; a Mate in no application has no board for either (§6.11). zcp `internal/tools/board_SENTENCES.md`. |
| MT-2 | A plan proposed for the board is 2–20 tasks, each a plan-local key (1–40 of `a-z0-9-`, its own), a task's title and brief, and needs naming only keys of the same plan, never in a circle; it writes nothing, asks HQ nothing, answers `proposed.board.plan` in the agent's order; the list tells each task's needs and the held state when HQ carries them (§6.11). zcp `internal/ops/board_plan_SENTENCES.md`, `internal/tools/board_SENTENCES.md`. |

## 8. Agent sign-in

A person signs an agent CLI in from inside Mate, and the Mate server owns that sign-in. What zcp
shares with it is the flag of §8.1 and the agent configs zcp writes.

### 8.1 The agent sign-in flag

The flags are `ZCP_AGENT_OAUTH_<S>`, `ZCP_AGENT_TOKEN_<S>` and `ZCP_AGENT_AUTH_TYPE_<S>`, `<S>` one
of `CLAUDE_CODE`, `CODEX`, `ANTIGRAVITY`, `GROK` or `CURSOR` (zcp's mapping `ops.AgentOAuthEnvKey`,
`internal/ops/agent_oauth.go`), read from the platform env store.

The OAuth flag is a row on the zcp service, written non-sensitive `true`, because the GUI's flag
read path redacts sensitive entries (`spec-welcome-mode.md §4.2`). Every writer applies one rule:
absent → create, a non-sensitive `true` → nothing, any other value or a sensitive row → replaced.
The writers are the Mate server, through the Zerops API with the project key, and zcp's `agent
mark-oauth` for the VS Code panel. The flag is written only after the agent CLI's own status says
signed in, so a planted or stale credential file never sets it. Sign-out deletes the OAuth flag and
an `oauth` auth-type row, never a token's.

The flag decides what is signed in, for every surface, as in the Zerops GUI and the VS Code panel,
save that in a Mate a token flag counts only while the environment the agent's own process gets
carries a token that agent reads and it is not blank (MA-1).
The five-value state is the welcome panel's matrix, `spec-welcome-mode.md §3`, verbatim.

What zcp writes for agents: the `zerops` MCP server in OpenCode's `~/.config/opencode/opencode.json`,
with `codemode: false`, so OpenCode 2 has the model call each tool as a tool and a Mate reads the
call by its name, adding `zerops_*` as allowed only where it does not overrule the user's permission
rules, and in `instructions` the project root's `AGENTS.md` and, in a Mate, zcp's rules file (`.zcp/AGENTS.zcp.md`), whose import in `AGENTS.md` OpenCode does not follow (`TestOpenCode_*`); and the `zerops` MCP
server in Grok Build's `~/.grok/config.toml`, with no permission rule, since a rule there would also
hold for a crewmate, whose calls the Mate's crew gate answers. `zcp init` writes them at each container
start and `zcp work` at its start once the release loader has committed that zcp, only the `zerops` server
entries and keys zcp alone owns, each file only when it changes, finding the agents on the container's PATH
(the live env store), so a release that changes an agent's entry reaches a running Mate without a restart; OpenCode reads it when the Mate next starts its
OpenCode server (`internal/init/init_agents_SENTENCES.md`, `cmd/zcp/work_agents_SENTENCES.md` WA-CONFIG).

At the same two moments zcp writes its section of `~/.zshenv`; `zcp init` does so in a container that is no Mate
too. Claude Code and Codex start a
new zsh for each command and mark it (`CLAUDECODE`, `CODEX_THREAD_ID`). There a pattern that matches no file stays
as written, as in bash, where zsh would drop the whole command. A person's interactive shell keeps zsh's rules.
The person's own lines in the file stay (OF-ZSHENV).

At both moments zcp also writes its own shell file, `~/.config/zerops/aliases`, which `.bashrc` and an existing
`.zshrc` source. In a Mate, a person who opens a shell there over SSH or in Zerops's terminal reads one line before the
prompt: whose server it is, and that the owner sees when somebody comes in, and which way. Both ways in are served
by Zerops's daemon `zerops-zembed`, so the shell's parent tells a person's shell from an agent's, a tmux pane's and a
Mate terminal's; a command, scp, sftp and git get no byte (`internal/init/init_visitor_SENTENCES.md` VV-WHO).
`zcp visitor` reads the Mate's name, without its application's, from HQ each time, so a renamed Mate shows its new name in the next shell. It says
nothing while mate-loader's watcher does not run or while the Mate has no owner who would see it
(`cmd/zcp/visitor_SENTENCES.md` VL-TRUE).

### Invariants

| ID | Invariant |
|---|---|
| MA-1 | The feed's `state` equals the welcome panel's matrix for every combination of flag/credential, save that a token flag (`ZCP_AGENT_TOKEN_<S>`) counts only while the environment the agent's own process gets (the Mate server's with the instance's Settings rows laid over it) carries a token that agent reads and it is not blank; only Claude Code reads one. Credential files are probed for presence only. |
| MA-3 | The OAuth flag is written non-sensitive and a legacy sensitive row is replaced (`migrated:true`); sign-out deletes it and an `oauth` auth-type row, never a token's. mate ZS3, ZS4, ZS5. |

## 10. zcp and HQ

### 10.5 A project's tags

A Zerops project carries only the exact `mate` marker; every Mate metadata fact lives in Mate HQ,
keyed by project id. ZCP filters `project.tags` in create-and-import YAML at the API boundary,
retaining only that marker and reporting that dropped facts must be stored in HQ. Platform tag
transport decoding remains native.

### 10.8 What zcp calls in HQ

**A Mate's side** (the project key in a header, §3.6, §6.6): its own state (§2.8); a repository of
its application, made or joined (`POST /api/mate/repos`); its changes in a repository, one open per
branch it names beside its one change opened naming none. HQ lists every open change in the
Mate's state (`POST /api/mate/changes`, `PATCH …/:n`, `POST …/attachments`); its failing
checks (`GET /api/mate/changes/:n/checks`) and a check's log (`GET
/api/mate/changes/:n/checks/:check/log`), shown by `zerops_check_log`. A repair call can name its
full `expectedHead` to refuse a failed Preview build or a selected log of another commit. HQ owns the
recorded failure and its revision. A tier of the recipe
(`GET /api/mate/recipe/:tier`); the organization's AI key (`POST /api/mate/ai-key`, §5.8); a Chief's
reads of its organisation as its registered person (`POST /api/mate/chief/read`, §3.11); its
application's open tasks (`GET /api/mate/tasks`, §6.11); a read
token for a GitHub repository at that call (`GET
/api/mate/git-credential?host=github.com&path=…&access=read`, §5.10 — never one that can write);
Git over HTTPS at `/git/<orgId>/<appId>/<repo>.git` with the project key (§2.8).
The organisation is the project's Zerops `clientId`. Without it the address returns `404`.
For branch and push rules see §10.10, *A Mate's git*.

**Code changes.** HQ owns the change wire and Draft visibility
(`zeropsio/mate-hq:spec/protocol.md`, Changes). A branch read returns the Mate's open record
or `{change:null}`. A description names its expected head and returns the resulting revision and
standing. HQ gives the draft and change standings separately, with the current reader's `may`
and `asks`. The change read carries the latest accepted version as an object and the Mate's
state HQ answers (§2.8) carries its number. Either standing may be null. Unknown standing kinds retain their wire values.

**A profile's application observation.** `zerops_observe` needs no SSH. It is available
in a Mate's enabled container and in standalone zcp with an explicitly configured HQ
and source project. Every action uses `POST /api/mate/observe` with the profile's
Observe child credential and current own-project native parent proof (§3.3, §3.6).
The fixed model inputs are `action`, `projectId`,
`serviceId`, `processId`, `versionId`, `limit` (1–100, default 100), optional
`from`/`till` for log reads and `values` for `variables`; no token,
application/person ID, URL, API path or command is accepted.

| Action | Target inputs | Facts |
|---|---|---|
| `environments` (default) | none required | Permission-filtered stage/production catalog and sibling Mate metadata |
| `status` | projectId | Services and actually active versions |
| `variables` | projectId | The keys of the target's Shared variables, then of each service status lists; never a value, content or reference. With `values` (1 to 100 names, each a key and the service it is asked on) also HQ's answer on each: held, left empty, missing or not known, and who fills it |
| `deployments` | optional projectId | Visible HQ deployment jobs; requests are separate from platform runtime |
| `processes` / `process` | projectId; processId for detail | Platform processes, with direct ownership-checked detail and nullable native versionId |
| `versions` / `version` | projectId; serviceId for list, versionId for detail | Exact service version facts |
| `logs` | projectId, serviceId; optional from/till | Complete native service log records |
| `build_logs` | projectId, versionId; optional from/till | Exact-version pipeline build/preparation records, never a builder's latest unrelated log |

HQ owns the typed facts and raw log record contract in `spec/protocol.md`. zcp
requires the matching `action`, `appId`, nullable `projectId`, and
`coverage:{source,observedAt,freshness,scope,truncated,logWindow?}` envelope with the action's
bounded array; malformed, oversized or mismatched envelopes fail, and a field zcp does not know is
returned with the rest. It returns JSON
as text with nil `structuredContent`. Authorized log records retain every native
field and unchanged content, including sensitive source data; zcp does not scan,
redact or slice it. zcp never adds either credential to output, errors or header traces, and failed
or invalid responses do not expose raw bodies. A refusal keeps only a code this route answers
(`observation_refused`, `too_many_requests`, `observation_unavailable`, `observation_output_too_large`,
`too_large`, `invalid`, `zerops_refused`, `zerops_unexpected_answer`,
`zerops_unanswered`, `zerops_unavailable`, `unavailable`) and its fixed
reason; any other code reads `observation_refused`. Responses are at most 512 KiB and
lists at most 100 records; resource limits fail explicitly rather than edit records.
An HQ `413 observation_output_too_large` asks for a lower `limit` or narrower
`from`/`till` window; a single record over the output budget cannot be returned.
A refusal only a person fixes says who and where, and that calling again answers the same:
in words that name the place and never a button, whose label may change:
`no_target_access` — an Owner or Admin gives the Mate's owner read access, which the owner asks for in
Mate; `no_credential` (a `503` that is HQ's refusal, never an outage) and
`zerops_refused`/`unauthorized` — someone with at least Basic user access to that environment's project,
or an Owner or Admin, gives HQ a deploy key again; no observe credential — the Mate's owner opens the
Mate, or someone who works on it allows it on the Mate's page; a damaged or unreadable observe
credential — HQ delivers a fresh copy when the Mate's link next opens on a fingerprint that differs, so
someone who works on the Mate restarts it (or allows it on the Mate's page where that says it cannot
read). HQ's `401` to a credential the Mate holds may
follow a renewal, so it asks for one more call before the person authorizes again.
A platform read without a `projectId` reads the application's only stage or production, found by one
`environments` read first; with several, none, or a list HQ cut short it is refused, naming each listed
environment's kind, name and projectId.
No redirect forwards either credential. Each observation attempts once, including a
`503`, within 45 seconds; unavailable and denied reads remain visible failures.
HQ validates current native `read_project` for each target and `observe_mate` for
sibling metadata, with object ownership checked before projection. The token cannot
write, release, retry a deployment, approve, or create a review plan. Own-project
native tools retain their existing credentials and behavior.

Log `from`/`till` boundaries are native record IDs or ISO timestamps, each a
nonempty scalar of at most 256 printable ASCII characters, forwarded unchanged.
Other actions reject these inputs. Every page is independently authorized by HQ.
`coverage.logWindow` retains HQ's `rawCount`, `rawLimit`, `rawWindowFull`, and native
boolean `nextPage`; `false` remains false. Complete records retain the IDs used for
continuation. To inspect a failed build, follow its process `versionId` or exact
version-list ID to `version` and `build_logs`; an older active runtime version is a
separate fact and never substitutes for the failed attempt.

After successful `environments` authorization, the result also carries `changes` and
`changesAsLastRead`: the existing own-project known-change projection, refreshed
with that project's own authority when a recorded change or leased branch needs it.
This metadata read neither authorizes observation nor substitutes for its token.
A change merged since the last pass reads merged; if HQ does not answer the metadata
read, its standing is explicitly as last read. The read does not consume the next
notification. Before merge advice, the agent uses current change status or says it
is unknown; absent or last-read changes cannot establish current status
(`TestObserve_Environments_CurrentChanges`). The final text, including metadata,
remains subject to the output bound.

Tests: `TestReadObserveCredential_*`, `TestObserveClient_*`, `TestObserve_*`,
`TestServer_ObserveToolGating`,
`TestServer_ObserveStandalone_ConfiguredProfileStillRequiresCredential`,
`TestAnnotations_ObserveTool`; HQ's strict observation tests own authorization,
projection and native object checks.

### 10.10 zcp inside a Mate

As soon as a dev pair exists, zcp gives it a repository in the application HQ holds the Mate in and
puts the pair's checkout on a `main` that descends from that repository's `main` (a fresh history
cannot merge into a `main` holding code), or, while that `main` is HQ's unwritten root, on its own
history as it is; a pair's work reaches `main` by plain git on a branch of the
agent's own, landed by a merge (*A Mate's git*, below). A pooled part's repository is ensured by the
plan (§2.8b B-9), one repository for all parts of the plan. It proposes the application's recipe — the whole app as the three tiers, composed by
one policy table (`bundle`), every runtime keeping its `buildFromGit` and `zeropsSetup` pair, its
`buildFromGit` the pair's repository in HQ (`https://<HQ>/git/<orgId>/<appId>/<repo>.git`; the stand-up
reads the repository's name from its last segment), no secret's value in any file — to the
application's recipe repository in HQ, `group`, and only what its `main` lacks, a tier directory at
a time: a group's first recipe whole, a tier `main` lacks on any later pass, and nothing once
`main` has every tier — no change opened. A recipe repository HQ made with its application has no
`main` until a recipe lands: the first recipe is then a root commit on the Mate's change, which Core
lands as the first `main`. A part a Draft adds is no proposal: its tier entries ride on that
Draft's branch in `group` (§2.8b B-10), so a pass leaves out of every proposal a part whose setups
`main` does not declare yet (`TestGroupRecipePass_NPDraftPart_NeverProposesADraftsNewPartOnItsOwn`).
A part a merged change took out — a pool-keyed pair whose stage still runs while `main`, holding a
zerops file, declares none of its stages' setups — is left out the same way and never proposed back:
that change carried its tier entries' removal (§2.8b B-10), and the pass tells the agent the pool and
stages are the Mate's own leftovers, deleted with the person's consent
(`TestGroupRecipePass_NPTakenOut_APartMainDroppedIsNeverProposedBack`), with what production runs of
the part, read through HQ's observation (`environments`, then production's `status`) under the name
the group environments give its stage: still running — no release took it out yet, and the next one
stops it; stopped — a release took it out, and the person deletes it from production's page, which no
Mate does; not run — gone; no production listed — none; a production not read is said unread, never
guessed. A `zerops_delete` of the part's pool or stage, while its stage still runs, answers the same
once done (`TestGroupRecipePass_NPTakenOutProd_SaysWhatProductionRunsOfThePart`).
A proposal is the Mate's own change in `group`, titled
exactly "Set up the app's environments" with no description (the client knows that proposal by this
title): HQ shows a setup change by its own title,
so each of zcp's recipe proposals is titled in the person's words, a scale's
`Update <host>'s size in the app's environments`; zcp knows its proposals by these titles — a
part's or a managed service's `Update <host> in the app's environments` both for tier edits that add
and remove and for a proposal that only added or removed, titled before zcp said which, open or
squashed on `main` — and reads the squashes of proposals titled before them (`Mate: …`) on `main` as
its own too, pushed from a scratch repository of zcp's own on the `zcp` container (`hq.Scratch`: the
credential reaches git through its environment only, as an Authorization header scoped to HQ). Its
branch holds `main`'s tree with the missing files written over it, so it only ever adds, and only
moves forward: a changed composition is a commit on its head, with `main` as a second parent once
`main` has moved, so the same change follows the project — while its branch still holds what zcp last
pushed there (*A change zcp no longer holds*, below); a move of `main` only in a tier the change writes
over (a scale landing on it) takes `main` in with the change's tree unchanged, since both sides changed
that file and HQ would judge the change in conflict, once per such move; a change `main` has overtaken — the tiers
it proposed landed from another Mate's — is brought to `main`'s tree, adds nothing, and Core closes
it. Nothing about the proposal is stored but the tree zcp last pushed on each change: each pass composes it anew and finds the change in the
Mate's state (§2.8), so passes run one at a time on the Mate, across every zcp it
runs (an exclusive lock, `<stateDir>/hq/group-recipe.lock`, taken once a pass knows it has something
to do — a Mate linked to its HQ with a pair whose repository is there — and waited for within the call
and at most two minutes; a pass that does not get it changes nothing and says another pass is
running; a bootstrap's, adopt's or develop start's pass that waited takes the result of the one it waited for,
`<stateDir>/hq/group-recipe-pass.json`, while the pairs' records are the same; the start pass is the server's background work, which `Server.Stop` ends and waits for): two at
once both read `main` and the Mate's state from before either change existed, so the second
proposed onto an empty `main` after Core had landed the first, a root commit on a change of its own
that HQ judged `unrelated` and could never land
(`TestGroupRecipePass_TwoAtOnceOntoUnbornMain_OpensOneChange`,
`TestGroupRecipePass_AnotherPassRunning_ChangesNothing`, `TestGroupRecipePass_NothingToDo_WritesNothing`,
`TestServerStop_StartPassRunning_WaitsForIt`); a push from outside a pass — a proposal pushed
again for Core to judge, a targeted proposal — that races it on the branch ends in a refused push and the next pass's work. It runs once at each zcp start in a Mate (which opens no proposal again that a person closed unmerged — a closed duplicate an earlier merge of the Mate's superseded, composed against a `main` from before that merge landed or holding nothing `main` lacks, is no decline: `TestGroupRecipeAtStart_RacedDuplicateClosed_IsNoDecline`), on every bootstrap close, adopt pass and develop start, right after the repository
reconcile, after a tool call that changes what the recipe reads, by the start pass's rules (*The recipe follows a service
change*, below), and when the agent asks (`zerops_workflow action="group-recipe"`), which answers with the change or that
`main` already carries every tier; Core lands a proposal by itself, adds or edits alike, and a person
merges one whose merge would import, stop or start a service in a stage or production environment
made from a tier (SPEC §3.2c). Core judges a proposal on its opening on a pushed branch and on each push
to it, and a recipe change held for a setup again on every move of an application repository's
`main`; HQ's next move on it (`changes[].next`, zeropsio/mate-hq:spec/changes.md, Change
standing) is the one answer to who acts, so a Mate's HQ pass (the repository reconcile's changes'
turn) answers what it judged of the Mate's own open proposal, as the Mate's state names it
(`changes[].mergeability`, `changes[].verdict` — Core's refusal to land it at its head — and
`changes[].next`): in `conflict` with `main` (or `next` the Mate's `merge-main`) — a sibling's
tier landed first — the recipe reconcile runs again, so the branch takes `main` in and Core lands it
or closes it as empty — zcp's own proposal, whose composition the Mate's recipe flow runs by itself, unlike a clash of a person's accepted change, repaired only while HQ's conflict notice tells this Mate to (§2.8b B-10, MB-42) — (bootstrap, adopt and develop start leave it to the reconcile that follows them);
`next` the Mate's `describe` — a refusal HQ names the Mate's to repair, such as `files_past_bound` —
the pass's report names it for the agent to repair on the branch; `next` `wait-setup` — its tier
builds a setup `main` of its repository does not declare yet (`recipe_setup_not_on_main`), and Core
lands it once that `main` declares it (`zeropsio/mate-hq:spec/structure.md`) — the pass says so,
naming each service, repository and setup HQ names (`changes[].unbuilt`) and the open change
carrying them when HQ names one (the standing's `with`), that its only ways out are the setup
reaching `main` — that change merged, or the setup committed there — or a person closing it, both to
be told to the person, and pushes nothing more for it, for any proposal zcp titled (*What a proposal
waits for*, below, says when one still waits here);
`next` `wait-core` (Core still judges its head) is worth no words, except refused
`recipe_validation_unavailable` (HQ could not read or validate its head, and Core reads it again):
it waits for HQ, and the pass says so; refused with no `next`, nobody may merge it, and the pass
says so; refused for
anything else — `recipe_changes_environments`, `not_a_mate` — it waits for a person, who lands or
closes it in HQ: zcp pushes nothing for it, and the pass's report names the change, its address and
the refusal (`hq_recipe_judged.go`; `TestHQPass_RecipeChangeJudged`). The recipe, and the stage and production projects its
tiers create, are named after the application: the slug of its name as HQ gives it
(`MateState.appName`, by the group-slug rule main's client named groups with — lowercase letters,
digits and dashes, starting with a letter, 2 to 30 long), its id while HQ names it nothing. The
recipe's names — the repository `group`, the proposal's title, each tier's path — are
the fork's shared recipe contract's, mirrored in `internal/hq/recipe.go`. `group` is reserved: HQ answers a
repository of that name with the recipe repository whoever asks, so zcp wires no pair to it — a dev
half named `group` is told to rename the service, a recipe naming it to fix the recipe — and the
recipe leaves such a pair out rather than wait on it. zcp's own key is never handed out: no `ZCP_API_KEY` in a
build-integration secret, `GITEA_TOKEN` masked on every value dump, the one `zcli push` of a
self-deploy given the key through its environment, over SSH standard input (§3.6), and never
`zcli login`. `hq_recipe.go`,
`hq_recipe_inputs.go`, `internal/hq/scratch.go`, `internal/hq/recipe.go`;
`TestGroupRecipe_ProposedAsTheMatesChange`, `TestGroupRecipe_ProposedOntoAnUnbornMain`, `TestGroupRecipeAtStart_ReopensNothingAPersonDeclined`, `TestGroupRecipe_ProposesOnlyWhatMainLacks`,
`TestGroupRecipe_FollowsTheProjectOnTheSameChange`, `TestGroupRecipe_MainMovedUnderAnOpenProposal`,
`TestGroupRecipe_AProposalMainOvertookAddsNothing`, `TestGroupRecipe_OpensNothingMainAlreadyHas`,
`TestGroupRecipe_WaitsForAnUnwiredPair`, `TestGroupRecipe_ProposesTheLiveProject`,
`TestHandleGroupRecipe_Table`, `TestGroupRecipe_NamedAfterTheApplication`, `TestRecipeSlug`,
`TestWireHQPair_TheRecipeRepositoryIsNoServicesRepository`, `TestGitEnv_CarriesTheCredentialScopedToHQ`
— against a fake HQ that serves real git with HQ's ref rules. A Mate joining from the recipe has its parts and no live proof: _Add Mate_ imports
the AI Agent tier with the first Mate's hostnames (a pooled part added later reaches every Mate
by its stand-up, §2.8b B-2), every Mate of an application reaches all of its
repositories in HQ (a hostname names one repository there), and the repository reconcile puts the
checkout on `main` — a checkout with no commit of its own takes `main`'s tree. The adopt-time
reconcile runs where the metas are complete.

**What a proposal waits for.** A part whose setup `main` of its repository lacks is left out of the
proposal, so it holds back nobody else, and is named wherever the pass speaks (the record
`group-recipe.json`, `waiting`); one a tier on `main` already carries, by its setup or by its hostname, is never left out. A pair's
stages wait each alone (`hq_recipe_waiting.go`, `recipeMain.leaveOutWaiting`).

| State | What it waits for | Who ends it | What the person hears |
|---|---|---|---|
| Every part waits and `group`'s `main` lacks a tier | the first setup on any code `main`; the proposal is open with every part | a person merges the first change of the app, and the next pass writes the same proposal without the parts still waiting | the agent tells them the setup comes with their first merge |
| Some part has its setup, another waits | nothing: Core lands the proposal without the waiting part, unless another part's setup reads it: then the recipe waits for the setup too, and the required step says to leave the reading | the pass, on the move of a code `main` | the agent names the part and says it needs a change with its setup merged, when they ask for it in Stage or Production |
| The waiting part's setup reaches `main` | nothing: the next pass proposes it as a new part | the pass, on that move | nothing |
| An open "Add" proposal of a part that is none any more (deleted, or a tool zcp knows since) | nothing: the pass brings it to main's tree, and Core closes it | the pass | nothing |
| The waiting part is deleted | nothing: the next pass composes without it and forgets it | the person or the agent, by deleting it | nothing |
| `main` dropped a setup an open proposal builds (`wait-setup`) | the setup on `main` again | a person, by merging a change that brings it or closing the proposal; a later pass composes the part out | the agent tells them both |
| The app's last part is deleted while its proposal is open | nothing waits behind it, since the Mate has no part to propose | a person closes it, or the next part moves it forward | nothing |
| A person closed the proposal | a person's ask | a person | nothing: no pass opens it again at start |

(`TestGroupRecipe_RPWaitCarried_ASetupNamedAgainLeavesNoRunningPartOut`,
`TestGroupRecipe_RPMootAdd_AProposalOfAPartThatIsGoneAddsNothing`,
`TestGroupRecipe_RPWaitPart_ATemporaryPartHoldsNoEnvironmentBack`,
`TestGroupRecipe_RPWaitStage_OneStageOfAPairWaitsAlone`)

**Published-schema validation before proposal.** Every generated tier and the exact final bytes
of a targeted scaling or service proposal are checked against the cached published Zerops import
schema before opening or pushing the recipe change. A failure names the service, tier file,
instance and schema paths, and correction; no failing tier is proposed. A missing or
uncompilable publication says "validation unavailable", never "invalid recipe". The source URL
and schema digest identify the authority; the embedded catalog floor cannot substitute for it.
The existing ownership check still leaves agent- or person-edited proposals untouched. Nested
scaling, object storage size and unversioned types follow the publication, with no zcp field
list. Placement and closure keep their existing composition rules; `zerops_import` keeps its
API-only validation contract (`schema-integration.md` §4;
`TestGroupRecipeScaling_FlatMinCPU_RefusesBeforeProposal`,
`TestGroupRecipe_RPSchema_ProposesAgainstPublishedSchema`,
`TestGroupRecipe_SchemaUnavailable_ReportsUnavailableWithoutProposal`).

**The recipe follows the project.** The tiers describe the Mate's project as it really is —
each part its dev pool (or dev service) and its stage, every runtime typed, scaled and named from
its own part, a Mate's own dev tooling on the AI Agent tier alone (§2.8a.5) — and the reader takes
the project as it runs: every pair keyed by its dev pool as that pool (its type, setup, scale and
service variables, never its orchestrator's `API_TOKEN`/`ADMIN_TOKEN`) beside its stage as it runs,
never the retired dev service standing in for it, every dev-service pair whose repository's `main`
holds the pool setup of every one of its parts as a pool per stage (§2.8a.5), and a pool keying no
pair left out and said. A pair's zerops.yaml — which names a stage's setup nothing records, what
each build reads and a part's type when its stage does not run — is read from the dev checkout on
the mount (`zerops.yaml`, else `zerops.yml`), else from main of the pair's repository in HQ. Main
is read for every pair whose mount holds no zerops.yaml, and for every dev-service pair that passes
§2.8a.5's conditions on its record and the live project, to tell whether main holds its pool
setups: its head asked by `ls-remote`, only the tip fetched (`Scratch.RemoteHead`,
`Scratch.FetchTip`), its zerops.yaml and `.zcp/dev-servers.json` kept per head under
`.zcp/state/hq/main-setup/` once every file read at that head answered, so a large monorepo is read
once per move of main. Only a main HQ answered proves it holds no zerops.yaml; a main that could
not be read fails the pass, where it stands in for a mount without one as where it decides a
dev-service pair's pools: the pass composes and writes nothing and says it retries on the next. Never from a mount of a pool, whose hostname reaches a random
container.

- **What serves the Mate.** A tier made for a group environment carries the app, never
  the Mate's own infrastructure. What serves only this Mate is first the person's to say: a utility
  or a stage they marked (`mateOnly`, §2.8a.5 *Choice*) stays on the AI Agent tier with a volume
  only it uses, and one they cleared is carried in every tier, whatever the rules below read —
  a runtime wired to its pair's own stage is kept out only by the person's mark. Where they said nothing, zcp decides by its rules and says so once
  (`bundle.mateRuleLine`). Beside its dev tooling (§2.8a.5), what serves the Mate itself is
  read from what the project shows, never from a list of names: a runtime whose own variables name
  the public address of a service of the Mate's own project that no group environment runs, written
  out — `<hostname>-<label>[-<port>].<region>.zerops.app` (`zerops.dev` on devel), the label the
  first of the project's subdomain host — is wired to that Mate's project, which no stage or
  production is, whether it is a utility or a stage of a pair, built from the pair's repository by
  a setup of its own (a pair's dev half is never read so: its dev loop is the Mate's by design, and
  a pair with no stage runs its part on it). The addresses that count are those of a pair's dev
  service or dev pool beside its stages; of the Mate's own infrastructure, a service the recipe
  carries on no tier (zcp, core: a hostname the project runs that is no pair's half, managed
  service, utility or Box); and of a utility already wired so, so a stage naming that utility is
  wired too. An address of anything else — another part's stage, a managed service, a Box, a
  utility not wired so, the Mate's dev tooling among them — is the app's own wiring and wires
  nothing: a monorepo's `webstage` naming `apistage`'s public address stays in Stage and Small
  Production, as do a utility naming a stage and a stage naming the Mate's mail catcher. Mate's
  origins in a list of frame sources (below, `bundle.WithoutMateFraming`) wire nothing either: they
  let the preview pane show the runtime, and Stage and Small Production carry the list without them. And a
  volume (local or shared storage) that nothing a group
  environment runs mounts or names — no setup a part builds there, with the setups it extends, no
  carried part's or the project's variable, no utility those environments carry; a dev half's
  setup and variables and a wired stage's are no such thing — while such a runtime runs beside it,
  is that runtime's — or a runtime the person marked. Both stay on the AI Agent tier, Stage and
  Small Production leave them out, and the pass says so. A stage left out so takes no name in the group
  environments, so a runtime they carry whose setup reads it refuses the recipe, naming it
  (docs/spec-workflows.md §8 PS-3a). A runtime
  naming only its own address, another project's or one through the subdomain variables
  (`${zeropsSubdomainHost}` names whichever project reads it) reaches every tier. Named limits: a
  volume beside a part whose zerops.yaml was not read stays everywhere, since
  what that part mounts is unknown; a database, cache or object storage only the Mate's own runtime
  uses still reaches the group tiers, because a runtime may read one through variables the platform
  hands it without a reference, so nothing naming it is no proof nothing uses it; and a secret zcp
  can only generate is no signal, since any app's third-party key reads the same
  (`bundle.mateOwnHosts`, `bundle.wiredUtilities`, `bundle.markMateWiredStages`,
  `bundle.markMateOwnVolumes`, `tools.readRecipeChoices`).
- **zcp's own tiers.** Every tier zcp composes carries its mark, the header's last line,
  `# zcp-recipe: <the Mate's project id> sha256=<digest of the file without that line>`
  (`bundle.StampTier`), announced by the paragraph above it: any edit of any line — a value, a
  comment, a blank line — leaves the file stamped and not intact (`bundle.TierStamp`). A tier on
  main is zcp's own when its mark is this Mate's and intact, or — a tier written before the mark —
  when every commit of main's history that changed the file is Core's squash of one of this Mate's
  recipe proposals: authored `<the Mate's project id>@mate.hq.invalid` (`hq.SquashAuthorEmail`, HQ's
  squash author) with the subject of one of zcp's titles and the change's number
  (`Scratch.History`). Anything else — a person's change landed over it, another Mate's zcp,
  another Mate's mark, a mark the file no longer matches — is the group's alone.
- **Proposed anew.** Once main carries every tier, a tier of zcp's own whose shape differs from
  what this Mate composes now (`bundle.TierShape`: each part by its repository, setup and type, any
  other service by its hostname and type — a pool migration, a part added, a runtime
  retyped; a service main's tier lists and this Mate does not run is kept and is no difference; a scale, a variable, a comment or a part's hostname is no shape) is written over main's on
  the Mate's recipe change, the same title, only that tier's `import.yaml`, marked. Core lands it by
  itself unless its merge would import, stop or start a service in a stage or production environment
  made from a tier, or take a service out of any tier, which waits for a person with production rights to accept it on the project's
  page, whose card lists it as a change row under its title. Core judges a
  change only after its push, so the answer of the call that proposed it names no outcome:
  `zerops_workflow action="status"` names the one Core gave — still judged, waiting for a person,
  waiting for a setup — and says once that a change zcp pushed landed on main by itself; the agent
  tells the person that one outcome in one line with what it does (Stage at once, Production on its
  next release) and names no other place or button (`recipeLanding`, `recipeHeldForPerson`,
  `TestHQPass_RecipeChangeJudged`, `TestRecipeJudgedSteps_RPJudged_StatusNamesTheOneOutcomeCoreGave`,
  `TestRecipeJudgedSteps_RPLanded_ALandingIsSaidOnceThenForgotten`); the AI Agent tier proposed
  anew after a pool migration changes no environment. What main lacks still goes first and alone: a
  tier HQ sees for the first time imports nothing, so that change always lands by itself. A person
  who closes such a proposal unmerged is not asked again until a later recipe change of this Mate's
  merges (`recipeDeclined`). The header zcp writes is no shape, and main's file keeps the mark of its
  own text, so a header zcp words otherwise neither proposes a tier on main anew nor makes it the
  group's. A tier zcp owns holds no names for the composer (its names are zcp's own rule, and holding them would keep a
  name an older rule gave), zcp's own targeted edit of it (a part, a managed service, a scale, a part a Draft takes out) keeps
  its mark, as does zcp's repair of a clash where both sides are this Mate's own and intact
  (`TestDraftTierRepair_NPClashMark_ATierZcpWroteOnBothSidesStaysZcps`), and the part and managed-service steers stay quiet beside a tier proposed anew.
- **A change zcp no longer holds.** The Mate's recipe change is zcp's only while its
  branch holds what zcp last pushed there, which zcp keeps per change
  (`<stateDir>/hq-recipe-pushed/<appId>-<number>.json`), or exactly what zcp composes now, as after a push HQ
  took whose answer zcp lost (RP-LOSTPUSH). A branch whose head holds another tree — a
  commit of the Mate's agent, or of a person in HQ — is theirs. No pass pushes onto it again,
  whether the project changed since or not: the reconcile names the change and says it is theirs on
  every pass while it stays open, and a scaling or service proposal is refused with the change's
  address. While the branch is zcp's, a pass pushes only when what it composes
  differs from that tree, never because the branch differs from the composition. Who authored a
  commit tells nothing — the agent's commits carry zcp's own robot identity — and neither does its
  subject. A change no record names — pushed by a zcp from before the record, or handed over from a
  Mate that is gone — is zcp's while a zcp wrote every file it changes beyond its merge base with main
  (`Scratch.MergeBase`): a tier carries an intact zcp mark (any Mate's), another file reads word for word as zcp composes it,
  and one main already holds as it is counts for either. A file added, a README reworded, by a person
  or the Mate's agent, or a tier taken out, one the change itself added included (`Scratch.CameOrWent`), makes it theirs. So does a
  file zcp itself took out of its proposal, and a README in the words of an older zcp, of the application's former name or of
  another set of tiers
  (`TestDraftValues_DVInherited_AProposalAPersonWroteInIsLeftAsItIs`). It is recorded from then on; a
  record that cannot be written leaves the change read as someone else's, which pushes nothing over
  anything. Their edit lands by HQ's rule as they leave it, and a tier it edited is no tier of
  zcp's own once on main. Named limit: a change an older zcp pushed into a tier its mark does not
  cover — a targeted edit of the group's tier — reads as someone else's; closed in HQ, a new call
  proposes afresh (`hq_recipe_respect.go`).
- **A tier edit of the Mate's own.** Every recipe call of zcp's proposes only what it
  composes from the Mate's project — a tier main lacks, its own tier anew, one host's scale with the
  tier's floors applied, a part, a managed service — so none can make a tier say what the Mate does
  not run: production leaner than its floors, a service's settings, an address of its own. HQ takes
  a Mate's push in `group` as in any repository of its application: on a branch outside `mate/`
  unless another Mate's open change holds it, and under `mate/` only on the branch of an open change
  of its own. HQ's open route sets the recipe repository apart in nothing either
  (`POST /api/mate/changes`), and zcp's fake HQ keeps both rules.
  `zerops_workflow action="group-recipe" branch=<branch> title=<title>` opens the Mate's change in
  `group` for the agent's own edit: the branch is the agent's — never `main`, a tag, a full ref or
  `mate/`, which HQ refuses (`protected_ref`) — and the title is its own, never one zcp gives its
  proposals (the additive one's, a part's, a scale's), since zcp reads such a change, and the squash
  it lands, as its own. Under the recipe pass lock, a recipe change of the Mate's already open is
  answered — the edit goes on its branch, and once the agent's commit is on it the change is the
  agent's (*A change zcp no longer holds*) — and nothing else is opened; otherwise HQ opens the
  change on the branch. The
  answer names the change, its address, the recipe repository's address and how to clone it in the
  agent's own shell (`zcp hq git-credential`), and where to push — after the answer: HQ judges a
  recipe change on each push to its branch, so a branch pushed
  before the change opened waits for one more push. Core lands it by the landing rule whatever its
  title or branch (which tiers a Mate may propose over is
  zcp's rule, not HQ's), and HQ counts a recipe change ready without a description, so it takes no
  hand-over: the answer says so, and a describe or open of it answers that it needs none (*A
  change's description*). On the branch of the Mate's own open code change HQ joins the recipe
  repository to that change instead (zeropsio/mate-hq:spec/changes.md, *Opening*), so the edit is no
  recipe change: the answer names the code change and the repositories it spans, says that the edit is
  handed over, accepted and merged with its code, and names another branch for an edit that lands
  alone, or, where HQ answers another branch than the one asked, that the task keeps the edit on its
  change (`TestGroupRecipeEdit_RPEditJoin_ACodeChangesBranchTakesTheEditIntoThatChange`). zcp writes
  nothing on a recipe change the agent opened: a recipe pass and a targeted
  proposal find it as the Mate's other recipe change and leave it as it is, and a tier it lands is
  the group's — its squash carries the agent's title, and an edit of a marked tier breaks the mark —
  so no pass proposes zcp's composition over it again, a project that changed shape included. Every
  recipe call that finds nothing to propose over the tiers on main names this call
  (`hq_recipe_edit.go`; `TestGroupRecipeEdit_RPMatesTier_ACorrectedTierIsLeftAlone`,
  `TestGroupRecipeEdit_TheMatesRecipeChangeOpen_GoesOnIt`, `TestGroupRecipeEdit_Refusals`,
  `TestGroupRecipe_NothingToPropose_NamesTheTierEdit`). Named limit: a scaling proposal of a host
  the edited tier names still composes the floors, and is made only when the agent asks.
- **The recipe follows a service change.** A second Mate, a stage and a production
  are made from the tiers, so the recipe pass runs again after a tool call that changes what the
  recipe reads, without the agent asking. A call asks for a
  pass once it answers without an error when it is `zerops_import` or `zerops_delete` (the services
  a tier creates), `zerops_env` `set`, `delete` or `ai-key` (what a tier carries, and which services
  a runtime reads), `zerops_subdomain` (whether each tier serves the part publicly), pool-migrate's `retire` (a pair keyed by its pool), or a `zerops_deploy` or
  `zerops_deploy_batch` that reaches a stage (the type the stage runs as). A deploy or a
  `zerops_workflow` call asks for a pass whatever it answers when it moved what zcp's records hold
  of the pairs: a pair added, finished, re-keyed or wired, its repository, its setup or a stage's
  setup. A deploy writes back the setup it resolved before it builds, so a deploy that failed can
  move it. A scale asks for none: it changes no tier's shape and has its own proposal (`group-recipe
  scaling=<host>`); the next pass carries it into a tier main lacks. A part opened or closed changes
  one line of each tier that holds it, `enableSubdomainAccess`, and the pass proposes just that
  (`hq_recipe_access.go`, NP-ACCESSLATER): the record keeps what the tiers are owed until a pass settles
  it, also for a part another zcp session switched. A proposal a person closed is not made again
  (NP-ACCESSDECLINED). HQ switches an environment's address only at the first release of the part
  there, so one that runs already is switched in that environment, and `zerops_subdomain` says so in
  its answer (NP-ACCESSCALL). A change made outside zcp's
  tools — a person in the vault, the Zerops GUI — reaches the recipe on the next pass. The server
  tells the follower of every tool call as it starts and, once the handler returned, whether it
  failed; nothing of the pass reaches a tool's answer. The pass runs as the server's background
  work, under the server's own context, which outlives the call's and which `Server.Stop` ends. It
  waits until the calls have been quiet for 30 s, and at most 3 min after a burst's first call, so a
  burst is one pass. A call that lands while a pass runs is one more pass after it, never a second
  beside it. A pass still waiting when the server stops is dropped; zcp's next start is a pass. It
  is the start pass: nobody asked for it, so a proposal a person closed unmerged is not opened
  again, and it takes the Mate's one lock like every other pass. What it says goes to the log once:
  a pass that says what the last one said — a pair the recipe still waits for, a tier still refused
  (`spec-workflows.md` §8 PS-3a) — says nothing. A pass over an unchanged project pushes nothing,
  and a pass over a main that carries the composition opens and pushes nothing. While the Mate's
  recipe change proposes a tier anew, a pass that composes that tier in the same shape keeps the
  body the change holds: that change may wait for a person (`recipe_changes_environments`), every
  push has Core judge it again and moves it in the person's list, and a scale the agent tried or a
  variable set again is no reason a person can act on. A new shape is composed anew. A tier main
  lacks follows every value, since no environment was made from it. Nothing changes a tier on its
  own: the composer sorts every list it reads, so the order the platform answers in never moves a
  tier; a scale is the configured autoscaling bounds, which move only when someone scales; a secret
  is written as a generator or left out, never its value; zcp's own credentials and a pool's or a Box's tokens
  are never carried. Named limits: the dev checkout's zerops.yaml is read as the pass finds it,
  uncommitted edits included; a pass a server stop dropped waits for the next start
  (`hq_recipe_follow.go`, `hq_recipe_own.go`, `server.followRecipe`;
  `TestRecipeFollower_AfterACall_FollowsWhatTheRecipeReads`, `TestRecipeFollower_ABurst_IsOnePass`,
  `TestRecipeFollower_ACallDuringAPass_IsOneMorePass`, `TestRecipeFollower_ServerStopped_RunsNoPass`,
  `TestRecipeFollower_AnOutcome_SaidOnce`, `TestNewRecipeFollower_OutsideAMate_FollowsNothing`,
  `TestGroupRecipeFollow_ReopensNothingAPersonDeclined`, `TestGroupRecipeFollow_TheMatesOneChange`,
  `TestGroupRecipeFollow_MainCarriesTheRecipe_OpensAndPushesNothing`,
  `TestGroupRecipe_ATierProposedAnew_IsRewrittenOnlyForItsShape`,
  `TestBuildGroupRecipe_AnyInputOrder_SameBytes`,
  `TestFollowRecipe_ToolCall_ToldAsItStartsAndOnceItAnswered`, `TestNew_RecipeFollower_OnlyInAMate`).
- **Required until it composes.** The group recipe is what _Add Mate_, the group's stage and its
  production are built from, so a Mate's setup is not done while a tier main lacks cannot be
  proposed — a part whose stage setup nothing records and no zerops.yaml tells
  (`bundle.GroupRecipeBlockers`). The pass makes it a required step naming, per part, the stage,
  why, and the way out: `zerops_workflow action="set-default-setup" targetService=<stage>
  setup=<dev setup> stageSetup=<…>` with the setups its zerops.yaml declares to choose from, or,
  with none read, the code with its zerops.yaml in the dev checkout (on main of its repository in HQ
  for a pool's part) or one deploy of the stage, which records its setup. It rides the bootstrap
  response (`required`, and its message), a develop start's result, the agent's `group-recipe`
  answer, and the head of status (`→ REQUIRED:`, from zcp's record `.zcp/state/hq/group-recipe.json`,
  no HQ call); every recipe pass tries again — each zcp start, bootstrap close, adopt pass,
  develop start and service change — and the step is gone on the pass that proposes the tiers or finds main carrying
  them. A recipe the composer
  refuses because a tier reads a service it does not carry (`spec-workflows.md` §8 PS-3a) is a
  required step too, whatever main carries: nothing is proposed while the refusal stands, so the
  group's recipe goes stale. Its step is the composer's refusal word for word — per tier the
  runtime, the setup, the variable and the service, and the way out: carry the service in that
  tier, or stop the setup reading it — then the call that tries again
  (`zerops_workflow action="group-recipe"`, or the next develop start). Every step is the verdict
  of the last pass that decided one, never a mark of its own: a pass that composes against main
  writes the record afresh — a recipe that composes, or that the composer refuses for anything
  else, drops the closure step — and a pass that finds no pair left to compose from (none
  bootstrapped, none wired) clears it, since no pass could check a step again; a pass stopped
  before it composes (HQ not answering, a pair still waiting for its repository) leaves the record
  as the last deciding pass wrote it (`TestGroupRecipe_TierClosure_RefusalIsARequiredStep`,
  `TestGroupRecipe_TierClosure_StepGoneOnceItComposes`,
  `TestGroupRecipe_NonClosureComposeError_NoClosureStep`,
  `TestGroupRecipe_TierClosure_NothingLeftToCompose_StepGone`).
- **Named limits.** A tier proposed anew names each part after itself, so a part an older rule named
  after its repository is renamed in it; on a stage or production made from the
  old tier that merge would change the environment, so it waits for a person, who weighs it. Core
  lands a tier proposed anew by itself only when its merge changes no environment made from a tier
  (`land_recipe`), so one that would import, stop or
  start a service there waits for a person even when it touches only zcp's own files
  (`recipe_changes_environments`). Only the Mate whose mark a tier carries proposes it anew: a tier a
  Mate wrote stays as it is when that Mate is gone, until a person changes it.

`hq_recipe_own.go`, `hq_recipe_required.go`, `hq_recipe_main_yaml.go`, `hq_recipe_respect.go`,
`hq_recipe_follow.go`, `internal/ops/bundle/group_shape.go`, `internal/ops/bundle/group_mate_own.go`;
zcp `TestGroupRecipeInputs_PoolDevHalf_CarriedAsThePartsDevPool`,
`TestGroupRecipeInputs_PoolDevHalf_EveryPoolKeyingAPairIsCarried`,
`TestGroupRecipeInputs_SplitPoolPairs_EveryPartItsPoolAndStage`, `TestGroupRecipeInputs_ZeropsYAMLFromHQ`,
`TestTierStamp_NamesTheMateAndHoldsOnlyWhileUntouched`, `TestTierShape_ReadsWhatTheTierCreates`,
`TestScratch_History`, `TestGroupRecipe_ItsOwnTiersFromBeforeAPoolMigration_ProposedAnew`,
`TestGroupRecipe_ATierAPersonOrAnotherMateWrote_IsNeverProposedOver`,
`TestGroupRecipe_ItsOwnTiersWithTheSameShape_StayAsTheyAre`,
`TestGroupRecipe_ItsOwnTiersUnderAnOlderHeader_StayItsOwnAndAsTheyAre`,
`TestGroupRecipeBlockers_NameWhatIsMissingAndTheStageItIsFor`,
`TestGroupRecipe_RPUncomposed_RequiredUntilItComposes`, `TestRecipeRequiredStep_NamesTheWayOut`,
`TestRenderStatus_RequiredStepsHeadTheStatus`, `TestBuildGroupRecipe_MateOwnServices_OnlyInTheAIAgentTier`,
`TestGroupRecipe_TheMatesOwnServices_StayOnTheAIAgentTier`,
`TestGroupRecipe_AChangeSomeoneElseEdited_IsNeverPushedOver`,
`TestGroupRecipeScaling_AChangeSomeoneElseEdited_IsNeverPushedOver`,
`TestGroupRecipe_PushesOnlyWhenItsCompositionChanged`, `TestScratch_MergeBase`.

**What a tier carries.** A tier is the Mate's project as it runs, written for the
person who reads and edits it in the recipe repository: two-space YAML, each service opening on its
`hostname` and `type`, a header naming the tier, the Mate it was written from and that it is the
group's to edit. The project block carries the recipe's name (the AI Agent tier keeps the Mate's
own), the live `corePackage`, and the project's user-set variables in its `vault:` — and each
runtime its own in its `vault:`; a secret-shaped name and a generated secret written
`{value, sensitive: true}`; the platform's own and the control plane's (zcp's key and agents, the git token,
the launch token) are never written. The composer decides each variable
unattended and fails closed: a value of `${name}` references alone is wiring, kept as written, and
any other value is kept only when no signal marks it secret — the platform's flag, a masked read, a
credential's name (a PIN, a seed, a passphrase and a webhook's address included, since no shape
tells those from a word), a secret's shape — and it has a narrow config shape (a number, size or
version, a phrase of words, an email or a mailbox, a URL or path with no credential or fragment and
a query of plain settings, a glob, a cron line, an image, a list of these, flags built from flag
words that name no credential), or when its name is public by design (`NEXT_PUBLIC_*`,
`*_PUBLISHABLE_KEY`) with no SECRET, PASSWORD or PRIVATE beside it, the value is no private or
vendor key, and the platform neither flags nor masks it. Everything else stays out of the file. A
secret the app makes and reads itself — a name ending in SECRET (not a client's or a webhook's, and
in no vendor's format), SALT, PEPPER or KEY_BASE, or `APP_KEY`/`APP_KEYS` — and a service's own
sign-in to its own UI — one basic-auth pair of a plain-word user under a name whose last word is AUTH
with UI before it, mailpit's `MP_UI_AUTH`, whose UI shows every mail the app sends (sign-up links,
password resets) on a public subdomain and, left out, would answer anyone — is written as
`<@generateRandomString(<N>)>`, N its live length (16 to 1024; 32 when masked), a `user:password`
keeping only a plain-word user: any random value serves it, and each environment makes its own
(`bundle.recipeOwnUISignIn`, `TestBuildGroupRecipe_AUIsOwnSignIn_StaysGenerated`); a pair under
any other name may be a third party's, and is set by hand. So is generated, whatever its name, a
value zcp drew whole at random itself: `zerops_env action="set"` records the row it wrote under
zcp's state (`generated-envs`, never the value), and a value written since is judged like any other
(`TestGroupRecipeFollow_NPDrawnAnew_ASecretZcpDrewIsDrawnAnewEverywhere`).
Every other secret a person set by hand — a vendor's key, an OAuth client's ID or secret, a
password (a person signs in with it or another service checks it: `SMTP_PASS` is the mail
provider's, and no name tells the one from the other), an opaque value — no random value serves,
and a made-up one fails where it is used: a Google OAuth client's ID and secret written as random
characters answer Google's sign-in with `invalid_client`. So the tier carries no value of it. A
project secret set by hand is written in the project's vault as `{value: "", sensitive: true}`, and
so is a project secret the Mate holds empty, which had nothing to hide or to make up: what makes an
environment from the tier sees its key to be set, and HQ writes no empty secret into an environment
it makes — a release's review names it as a gap, a Mate's stand-up names it unset
(`zeropsio/mate-hq:spec/delivery.md`, _Tier variables_), and a stage's import leaves it out
(`zeropsio/mate-hq:spec/structure.md`, the stage's `create`) — nor does a stand-up add it to a
Mate's project (§2.8b B-2). A service's own secret set by hand is left out of its vault: an import
writes a service's vault onto the runtime, which would then hold it empty, read as set; a service's
own secret held empty is written empty and sensitive in its vault. An empty value that is no secret
is written plain, whatever its name: nothing asks for it. An environment HQ makes holds no such
variable until a person sets it, and `zerops_env action="request"` asks for it rather than reading
it as already set. The header names each right after what the tier is: `Set before this environment
can work: GOOGLE_CLIENT_ID and GOOGLE_CLIENT_SECRET in the project; OPENAI_API_KEY in runtime "app".
Each is a secret of the Mate "…" that a tier carries no value of and makes none up: written empty in
the project's vault, left out of a service's.` A tier that leaves nothing to set says nothing of it.
The recipe pass names the same values to the agent as a required step, each while HQ
answers that a person gives it in the environment made from the tier (`internal/held`, RP-TOSET); an environment
that could not be read is named as a warning and asks for nothing. A variable left out, or written empty, names no service, so it adds no read and
removes none that the closure check (PS-3a) sees (`bundle.unsetParagraph`,
`TestBuildGroupRecipe_GSToSet_HandSetValueNamedAndNeverCarried`,
`TestBuildGroupRecipe_NothingHandSet_HeaderSaysNothing`).

**A value naming a service the tier leaves out.** A mail catcher runs in a Mate alone, so a variable
naming it reads right there and nowhere else. What each tier does with a variable that names a
service, by its reference, its name or its address:

| the service runs | the tier that has it | the tier that leaves it out |
|---|---|---|
| on every tier | carries the value, wired for that tier | (none) |
| in a Mate only (a mail catcher) | the AI Agent tier carries the value | Stage and Small Production carry no value, and it is a value for a person to set |
| in a Mate and on Stage, production using another | the AI Agent tier and Stage carry it | Small Production carries none, and it is set there by a person |

A mail catcher no tier can build, having no public repository, is one a Mate alone runs all the same, and
so is a runtime the person keeps for this Mate. The AI Agent tier leaves the value of either out as well,
since a Mate made from it would not run the service, unless that tier on `main` creates one another Mate
brought. A tier composed whole says so in its header. The new Mate asks for a Shared one; a service's own
is left out, and the hand-over says that every other Mate runs without it. A part that serves only this Mate is named by its dev half
too. A public address counts in both its forms, with the Mate's own label or `${zeropsSubdomainHost}`.

A value left out is written and asked for as a secret set by hand is, empty in the project's vault
and left out of a service's, and the header says which service it names, that it takes the address of
what the environment uses in its place, and which variables beside it (a port, a user) were set for
the service left out and are carried as they are. A list of addresses keeps the others; any other text
with commas (JSON, a connection string to several hosts) is never cut: the person sets it whole. A variable
holding only the public address of what the Mate alone runs, a link to its UI, is written empty, no secret,
and said, and nobody is asked for it; any other public address is asked for as the table says. At the hand-over the agent hears the same for the values its Draft brings, and tells
the person (`bundle.vaultWriter.without`). The answer speaks environment by environment, each Stage by
its name beside another: which keeps the value it has, for the person to check, which gets the change's
with the merge, which is asked for one, and whose vault could not be read. A variable every environment just takes is not told
(`groupRecipeComposition.valueWords`).

An agent may set the address before it creates the service, when nobody can tell who will run it. Such a
value goes to no tier, from zcp's own setup changes or a Draft, and the answer says so
(`GroupRecipeInputs.UnplacedAddresses`). Once the service runs, the Draft whose code names the variable
brings it by the table above. A variable a tier on `main` already holds stays.

A Mate may hold the address of a service only another Mate of the application runs. Its composition
judges that value by the tier on `main`: each tier keeps it where it lists the service, Stage and Small
Production under the name a part has there, and leaves it out by the same table where it does not. One
function says for every service whether a tier runs it and as what (`groupPlan.serviceIn`).

A tier on `main` that already holds such a value, written before this rule, is corrected by the next
hand-over of any Draft of that application, on that Draft's branch and by the same table
(`bundle.TierMends`), whether or not the Draft touches the variable; the person's Merge brings it.
The answer and the change's description say what is corrected. The correction leaves alone:

- a value a person wrote on the Draft's branch;
- the value a running Stage or Production already holds: the tier is what an environment is made from,
  and the answer says that the environment's own value stays, with nothing asked for it;
- a service the tier lists itself, on `main` or on the Draft's branch, whatever this Mate's
  composition says;
- a part the Draft takes out of the tier;
- a value `main` got after the Draft's branch started: the next Draft corrects that one.

The next hand-over gives a corrected value back as `main` holds it once the tier runs that service.

A lone word equal to the name of a service the tier leaves out reads as its address here too, so a
word a person puts back and merges is left for a person again by the next Draft.

Two open Drafts may both hold the correction. The one that merges second takes main's tier with its
own values added, one vault value at a time (`bundle.KeepTierEdits`), so nobody is asked to choose
between two equal corrections. A Mate that does not run the service itself cannot know the value is
wrong and corrects nothing. An environment created from such a tier before any Draft corrected it is
HQ's to stop: it asks for the value first (zeropsio/mate-hq:spec/delivery.md).

The flag alone is not the rule: older
secrets read back not sensitive, and a project variable's flag never persisted. A recipe's order
is designed when it is written, from what each runtime's build reads: priority is dependency order,
since the platform creates each priority group only after the one before it is created and deployed,
and the broker deploys an environment's runtimes — and a Mate's stand-up its halves — in the same
order: the managed services at 10, a runtime no build reads at 1, and a runtime another's build reads
one above the longest chain of runtimes whose builds read it — a read being a `${host_key}` in any
setup's build variables of its zerops.yaml, directly, through a runtime variable the build lifts
(`${RUNTIME_X}`, from the setup's run variables or its own service variables) or through project
variables (`bundle.BuildReadValues`, `bundle.ReferencedHosts`). What a runtime reads only once it runs
orders nothing, so services with no build-time read between them share a priority — but for another
service's public address, which each tier orders on top (below); runtimes whose builds read each
other share a rank. The import format has no field for the reads themselves, so
the tier carries only the priorities they give, and its header says what they mean; the stand-up reads them
again from the same zerops.yaml. A managed service keeps its live scale (Small Production's
production profile replaces a profile-bearing one's), an object storage its size and its policy when
the platform names it (a custom policy's document can hold a secret, so it stays out, said), a type
with no HA variant stays single-node there; a standalone runtime built from a public repository — no
pair records it, no dev/stage sibling runs beside it — is written as it runs on every tier its
rule allows (a Mate's dev tooling, such as mailpit, on the AI Agent tier alone), its build URL — a runtime's too — bare of any credential and absent when the URL carried one;
a finished pair the repository pass will still wire, or a dev/stage pair zcp has not adopted, holds
the recipe back, while a pair no pass will wire (its own remote, an unfinished bootstrap) is left
out, said; the group environments' values name their own runtimes, rewritten by the one wiring
function with the tier's table (§2.8e *Wiring*): every value pointing at a part, a value that is a
part's bare hostname included (`http://appstage:9000` → `http://app:9000`, `appstage` → `app`)
(`TestBuildGroupRecipe_WRTier_ABareHostnameValueNamesTheTiersPart`). A public address of a service of the Mate's own project written out in a
value (`https://appstage-a012-5173.prg1.zerops.app`, the label the first of the project's
subdomain host) names that Mate's service from every project a tier makes, and renamed with its
part a host that exists nowhere. So every tier — the AI Agent tier too, since a project made
from it gets a label of its own — writes it as the address the service has in the environment the
tier makes: `https://<host>-${zeropsSubdomainHost}-<port>.` and the domain as written, `<host>` the
tier's name for the service after the rename (appstage → app), no `-<port>` where the address
names none (port 80), and a path or query after it kept. `${zeropsSubdomainHost}` is the project's
label, given to its services and variables from the project's creation, before any service is
built: an address written with it resolved on the first boot in a service variable and a project
variable alike, on a project with no subdomain enabled
(`https://app-${zeropsSubdomainHost}-8080.prg1.zerops.app` reads `https://app-a011-8080.prg1.zerops.app`;
the label is not always a number). So the address needs no service created before its reader and is
written the same way in a project variable. Never as `${zeropsSubdomain}` or
`${<host>_zeropsSubdomain}`: `zeropsSubdomain` is the whole `https://` address with no slash after
it, one line for each HTTP port the service serves, and no variable names a single port
(`TestE2E_Import_Box_FinishesSetup`), so a reference written for a
setup of one HTTP port becomes two lines once the setup gains a second. A tier writes the address so only where its service builds a setup
whose HTTP ports — any number of them — include the one the address names, and the value writes it
`https://` with no port after it. Anything else — a setup declaring another HTTP port or none, a
service whose setup the recipe does not read (a utility, a managed service, a Box, a dev pool), a
bare host or another scheme — is kept as written and the pass says so, naming the variable, the
address, the tiers and why, never guessed. A reference a person wrote — `${zeropsSubdomain}` of the
value's own service, `${<host>_zeropsSubdomain}` of another the tier carries — to a service whose
setup declares several HTTP ports is kept as written and said the same way, naming the form to write
for the one meant. A `${…}` in an import's `vault:` under `#zeropsPreprocessor=on` is stored as
written, at project and service level, sensitive or not (a `<@…>` still expands); a service's
zeropsSubdomain exists from its first build, subdomain access on or not; a service's own
`${zeropsSubdomain}` resolves on its first boot; and another service's `${A_zeropsSubdomain}` — in a
service variable, a setup's variables or a project variable, which resolves per service — resolves
in B only when A was deployed before B's container started: else B reads the literal text and keeps
it until it restarts. The order services are written in decides nothing; their priorities do — A at
9, its reader at 1, resolved on the first boot. So every tier creates
the service a runtime reads through a reference a person wrote before the runtime: each runtime of a
tier that another reads through `${<host>_zeropsSubdomain}` — in the runtime's own variables, or in
the build or run variables of the setup the tier builds for it — gets a higher priority than every
runtime reading it, on top of the ranks the build reads give, a runtime lifted lifting what its build
reads above it in turn; a managed service or a Box is created first anyway. The address the tier
writes adds no such read. Two runtimes that read each other, directly or through their builds, cannot both come first:
those reads are ordered and kept whatever comes of them, said when no priority orders them. A
project variable is read by every service, so no priority puts the service it names before all of
them: a person's `${<host>_zeropsSubdomain}` there is said (`bundle.orderSubdomainReads`). An
address of a service the tier leaves out is not carried (*A value naming a service the tier leaves
out*, below the values a person sets); one of a service a step of the Mate's brings back is kept as
it is: an address written out reads nothing (docs/spec-workflows.md §8 PS-3) and a reference the rewrite
writes names only what the tier carries, so the rewrite adds no read the closure check (PS-3a) or
the Box rule would see.
The address is as public as its subdomain, so its label — `a001` as often as `a012` — never makes
a value a secret the tier generates; a value the platform flags sensitive or reads back masked is
generated as before, never rewritten or said (`bundle.tierAddresses`, `bundle.mateAddresses`;
`TestBuildGroupRecipe_GSOwnLabel_NamesTheEnvironmentsOwnStage`,
`TestBuildGroupRecipe_MateAddress_WrittenAsTheEnvironmentsReference`,
`TestBuildGroupRecipe_MateAddress_SensitiveNeverRewrittenOrSaid`,
`TestBuildGroupRecipe_MateAddress_RewriteAndReadsAgree`,
`TestBuildGroupRecipe_SubdomainReference_TheServiceItNamesComesFirst`,
`TestBuildGroupRecipe_SubdomainReference_ACycleKeepsOneSideAsWritten`,
`TestBuildGroupRecipe_SubdomainReference_InAProjectVariable_Said`,
`TestGroupRecipe_AnAddressOfTheMatesProject_IsTheEnvironmentsReference`). A string a YAML 1.1
reader would reinterpret (`yes`, `on`, `1:30`) is quoted.
A read that decides what a tier carries fails the pass rather than propose a tier with a gap `main`
would keep (`TestGroupPriorities_*`, `TestBuildGroupRecipe_PriorityFollowsBuildReads`, `TestBuildReads_OnlyWhatTheBuildReads`, `TestRecipeSecret_Rule`, `TestBuildGroupRecipe_FailsClosed`,
`TestBuildGroupRecipe_MedusaGolden`, `TestComposeGroupRecipeInputs_ReadsTheLiveProject`,
`TestComposeGroupRecipeInputs_WaitsOnlyForWhatALaterPassBrings`).

**Mate's preview pane frames a Mate's dev and stage; production keeps the app's framing.** The
pane draws a service's page in a frame on
Mate's origins — `https://mate.zerops.io`, which the desktop shell loads too, and the container's
own `/mate/` on its subdomain, the zcp service's `zeropsSubdomain` (`runtime.Info.SubdomainOrigin`,
`*.zerops.dev` on devel) — so a page that sends `X-Frame-Options` (no value of it names another
origin) or a `frame-ancestors` leaving them out reads "refused to connect" there. The stage builds the setup production builds,
so an allowance in that setup would reach production. A Mate's AGENTS.md (`agents_preview.md`,
behind the gate, §2.0) says, in a few lines: the pane frames dev and stage from exactly Mate's
origins, rendered from the container — the hosted origin and the container's own subdomain origin,
the hosted one alone where the service has no subdomain; where the app allowed only itself, their
`frame-ancestors` is `'self'` plus those origins, never a wildcard origin; production keeps the
app's strict framing; and the agent reads the playbook `zerops://playbooks/preview-pane` when a
page there reads "refused to connect" or before changing an app's framing headers or the stage's
setup for it. The playbook (`internal/knowledge/playbooks/preview-pane.md`, static, so it names
"Mate's origins, as AGENTS.md names them") says the rest: dev and stage send no `X-Frame-Options`
and widen the app's own `frame-ancestors` by exactly Mate's origins, never by a wildcard such as
`https://*.zerops.app`, which every app on the shared domain matches; a page that forbids framing on purpose (`X-Frame-Options: DENY`, `frame-ancestors 'none'`, or code
or a comment saying it is never framed) stays as it is and the agent tells the person the pane cannot
show it, opening it up only when they ask; the dev setup may carry the allowance where the stage
builds another; the stage deploys **Mate's preview variant** of its setup — a setup that `extends`
it and changes only the framing (a static service's `run.routing.headers`, else a
`run.envVariables` value the app's header code reads) — and the setup it extends stays as the app
wrote it. A setup lets the
pane frame the app when its own `run` holds a `frame-ancestors` naming `https://mate.zerops.io`, or
a bare source list naming Mate's origin set (that origin beside a Mate container's: the container's
exact `https://` origin on a Zerops subdomain, or the `https://*.zerops.app` wildcard setups
name); a setting naming Mate's address alone is the app's own
(`bundle.WithoutMateFraming`). Beside Mate's hosted origin every Zerops subdomain origin leaves
production's framing: a Mate's project is never production's. The AI Agent tier keeps the variant
on the stage half; every group environment builds the setup it extends, named after it
(`groupEnvironmentSetup`). When the zerops.yaml read for a pair parses but does not declare its
stage's recorded setup, every tier carrying that stage is withheld; the tiers on main stay as they are and
the pass composes again once that file declares the setup. For a pool-keyed pair the file is main's,
so a variant on a change's branch arrives with the merge. A variant of a page that forbids framing frames nothing and only points
the app's addresses and cookies at the Mate's stage, so a setup that extends one declared setup is
the variant also when its own values name an address on a Zerops subdomain — written out or with
the project's subdomain variables among its labels, never a bare `${zeropsSubdomain}` — which no
group environment has, while one that carries neither — production over a shared base — is the stage's
own (`TestBuildGroupRecipe_PoolMonorepoPreviewVariants_StageAndProductionBuildTheBases`). A framed stage setup that extends no other is built framed, and the pass
says so (MB-40).

**An app's sign-in works in the pane.** A browser drops, in a frame on another site, every cookie
that is not `SameSite=None; Secure; Partitioned`, and a framework's default is `Lax`. The dev copy's
preview forward (§2.8a.2) sets the three on every cookie an https answer sets, so no app and no
framework carries a setting for it (`TestPreview_PVCookie_AnAppsCookieIsKeptInTheFrame`). No live app
is weakened: the forward runs only in dev containers, and Stage, Previews and Production are served
without it, with the cookies the app wrote. What it gives up is the `SameSite` protection of the dev
copy itself, which holds development data; `Partitioned` still keeps a cookie set in the pane out of
every other site's frame. A cookie the page's own script sets, and a sign-in provider that refuses
frames, still need a new tab. For a stage or a Preview the playbook has Mate's preview variant carry it.

**A Mate's git.** A Mate's code reaches its
repository by plain git, as on a laptop: the agent brings `main` up to date, cuts a branch of its
own, commits and pushes it, and `main` moves only by a merge — a person's in HQ, or GitHub's for a
repository kept there (§5.10). zcp never commits, opens a change or pushes for the agent: the agent
deploys no stage half and no preview (§2.8e), and no deploy response carries a `pullRequest`. Only a
dev/stage pair can be a Mate's: the dev half is the checkout, the stage half the part's main's
preview (§2.8e), the build of `main` a production is promoted from. A part a Mate plans is born pooled (§2.8b B-9): a Mate's start answers no route menu and
zcp refuses `route=recipe` there, naming the classic route (BG-MATE-CLASSIC); zcp's classic route
refuses a plan that gives a Mate a runtime other than a part's dev pool beside its one stage
(`<part>pool`, `<part>stage`, `bootstrapMode` standard), naming that plan to re-submit — and says the
rule before any plan: the start's guide (B-9) states that each part is a dev pool beside its
stage, and both it and the refusal say that a dev service with its stage the project already has
keeps working untouched (`hq_pair.go`).

**A Mate is HQ's by what it is, not by whether HQ answers.** Being a Mate
(`runtime.Info.MateEnabled`) is what makes HQ the authority; the project key is only how zcp reaches
it — and the converse holds: outside a Mate the key gives no pair a Mate's HQ repository and composes
no group recipe — that container's repositories take the plain-project door (§6.7)
(`TestReconcileHQRepositories_OutsideAMate_GivesNoPairANewRepository`). A Mate whose HQ does not
answer yet, or refuses its key, plans the same pairs, refuses
launch-production and hands its release to the person, as one HQ answers does — it never falls back
to classic simple plans, a production project of its own or a pushed tag. Whatever needs HQ to
answer says it cannot reach HQ and why (`hq.ErrNoIdentity`), and launch-production's next step
says whether the work reached `main` is HQ's to say. A pair whose HQ repository is on record keeps
its release and its closing hand-off HQ's outside a Mate too; in a Mate, describing the change hands
it over instead of the stage deploy. A container that is not a Mate keeps
zcp's own route whatever files it holds. And in a Mate the repository, its credential and what
builds from it are HQ's: `zerops_workflow` refuses `git-push-setup` and `build-integration` before
touching anything (`hqRepositoryActions`) and says what zcp does instead; zcp's own wiring confirms
through `confirmGitPushSetupContainer`, and a remote of the user's own stays theirs
(`hqPairNeedsRepository`). `TestHandleLaunchProduction_AMateRefusesBeforeAnyStep`,
`TestHandleRelease_HQHandsOffBeforeLegacyPreflight`, `TestHandleRelease_AKeyOutsideAMateKeepsTheSourceRelease`,
`TestMateRepositoryActions_RefuseAndPointAtHQ`,
`TestMateRepositoryActions_ZcpStillWiresThePair`.

- **The repository** is `<appId>/<name>` in the application HQ holds the Mate in, the name the dev
  hostname (or the one a recipe names). zcp asks for it — `POST /api/mate/repos {name}`, idempotent,
  `main` born with one commit of the empty tree — and wires the pair: its origin points at
  `https://<HQ>/git/<orgId>/<appId>/<repo>.git` with no credential in the dev service (*The credential* below), a shallow checkout
  completed (a dev service that deploys `./` from a recipe holds the build's depth-1 clone, and
  HQ's receive-pack refuses a shallow push, so every repository in HQ stays complete: the
  history is fetched with `--unshallow` from `zerops-original-origin`, the origin the sync kept,
  never from HQ, which holds none of it; a failure is refused by name with that fetch as its
  remedy, the pair not wired —
  `TestReconcileHQRepositories_AShallowCloneIsCompletedFromWhereItCame`), the checkout put on a `main` that
  descends from HQ's (`ops.BuildBaseBranchCommand`: a pair fresh from `zcp init` takes `main`'s
  tree; a pair with history of its own against HQ's unwritten root — `main` one parentless commit
  of the empty tree, as HQ makes it — keeps that history as its `main` exactly as it is, no commit
  made and the root never joined in, and the change the agent pushes from it lands as `main`
  (mate-hq: a change of unrelated history merged onto the unwritten root becomes `main`, with no
  merge commit); anything else is refused
  with its remedy — two unrelated histories of code are never joined, the pair's own is kept on a
  branch named after its commit, which the refusal carries (`ZCP_BASE_NOT_SEED <commit>`, read in
  the service) and the remedy names with its start point, `zcp git <host> branch -f
  own-history-<commit> <commit>`, so the remedy runs again as it is (§6.8)), the pair's record `ServiceMeta.HQ {appId, repo}`, and `origin` where the code is kept (§5.10). There is no Mate
  branch. A remote that is not this HQ's is the user's own and left alone. One repository per pair
  is enforced by that record; a pair the stand-up adopted is wired to the recipe's name, and wired
  again to it.
  Decision: A Mate's first checkout of an HQ repository fetches commits and trees with full
  ancestry and downloads file contents only as they are needed. The wiring's initial fetch uses
  `--filter=blob:none`; checkout and later historical reads use Git's promisor remote through the
  existing HQ credential helper. Recipe clones are still unshallowed, from the origin they came
  from (above). A lease checkout of an HQ repository fetches the same way, `blob:none` with full ancestry,
  and keeps a credential hint for HQ's host that tells a plain git needing old contents to run it
  as `zcp git <alias> …`. A pool's warm clone of an HQ repository fetches the same way (`spec-workflows.md` §8 DP-32);
  missing-`.git` reconstruction keeps its existing fetch policy until separately qualified (`TestBuildBaseBranchCommand_FirstFetch_DefersBlobsWithFullAncestry`).
- **One repository per monorepo.** A monorepo's every part gets its own dev pool and its own stage, nothing sharing a
  container, all on ONE repository in HQ. In a Mate the plan creates each part's pool and stage on
  that one repository (§2.8b B-9); a dev service with a stage per part made earlier keeps working,
  and pool-migrate still moves it onto pools when a person wants; a dev service per part is never
  the end state (`TestPlaybookMonorepo_ContentPins_PartRules`).
  zcp refuses the split itself, by root commit — two checkouts sharing a root commit whose tree is
  not the empty tree are one repository (`ops.ReadRepositoryRoots`, one read-only SSH round trip,
  `GIT_OPTIONAL_LOCKS=0`); a root of the empty tree is no evidence, since HQ seeds every
  repository's `main` with one and `zcp init` makes one in every fresh checkout, the same commit in
  checkouts initialised in the same second:
  - Every door that asks HQ for a repository — a Mate's repository pass, and the plain-project door
    of a container without a Mate (§6.7) — before it asks HQ for a NEW repository for a pair (a pair
    not wired yet: in a Mate one with no HQ record, at the plain door one whose record keeps no
    remote on HQ; a wired one is wired again to its record's), compares the pair's dev checkout with
    the checkouts of the pairs already wired through that door — read when the pair's turn comes, so
    a pair this pass wired counts — and on a shared root asks HQ for no repository: the pair stays
    unwired, and its report line names both dev services, the wired pair's repository and the way
    out — one dev service with a stage per part (the wired pair takes the other's stages, its work
    goes onto a branch of that repository), then, in a Mate, `zerops_workflow
    workflow="pool-migrate" service=<the wired dev>` (a plain-door pair has no origin pool-migrate
    moves work through, `spec-workflows.md` §13 PM-9). The attempt is recorded and backs off as any
    unwired one, and a Mate's group recipe waits for the pair as for any pair the pass will still
    wire. A checkout that cannot be read, or holds no root carrying code, is no evidence (the pair
    is wired as before), and a pair keyed by its dev pool is never compared — a pool holds no
    checkout of its own (`hq_one_repository.go`;
    `TestReconcileHQRepositories_ADevHoldingAWiredPairsRepository_GetsNoRepositoryOfItsOwn`,
    `TestReconcileHQRepositories_HWPlainOneRepo_AMonorepoIsOneRepositoryAtThePlainDoor`).
  - A Mate's explicit bootstrap plan (classic or adopt) pairing two existing dev services whose
    checkouts share such a root is refused before the parts read and before anything is recorded,
    with the plan made from it: the first of them keeps every stage of the pairs holding its
    repository, the others leave the plan, and pool-migrate is named for once bootstrap closes. A
    dev service the plan creates holds no checkout yet and is not read
    (`TestBootstrapPlan_InAMate_DevServicesHoldingOneRepository_PlannedAsOnePair`).
  - All parts of a Mate's plan share the repository the plan names (§2.8b B-9); parts of different
    repositories are planned in separate bootstraps.
- **The agent's work** goes by plain git from the dev half's checkout, guided by AGENTS.md's git
  host paragraph and the hq-git playbook it points at: `git checkout main && git fetch origin && git merge --ff-only origin/main` (a
  `main` that will not fast-forward: `git branch <name>`, then `git reset --keep origin/main`), `git
  checkout -b <branch>`, commit, `git push origin <branch>`; never a push of `main`, never a force.
  HQ takes a Mate's push on any branch but `main`, a tag, or a branch another Mate's open change
  holds; no force, no deletion. The agent pushes a branch started from an Accepted version or
  a combination before opening so HQ can read its commits. It opens its change from that branch:
  `zerops_workflow action="open-change" branch=<branch> title=<…>` — `POST /api/mate/changes`
  `{repo, title, branch}` binds the change to the branch; on a branch whose change of this Mate's
  touches other repositories, it joins that change, which then touches `repo` too (HQ answers
  `joined: true`, and zcp's answer says the change now spans the repository;
  `TestOpenChange_HCOpenJoin_AnOpenFromAnotherRepositorysLeaseJoinsTheBranchsChange`); HQ refuses with
  `{code, reason}` — `409 conflict/branch_taken`, `409 conflict/branch_in_other_repo` (a recipe
  change takes no code repository, while `group` joins a code change, for its new parts, §2.8b B-10, or the agent's tier edit, §10.10;
  zcp answers it alike, except that
  `branch_in_other_repo` on a branch HQ's state names this Mate's open change in `group` on is
  answered without an error as that setup change needing no hand-over, as a describe of it is),
  `409 conflict/base_one_repo` (a change built on another change's version stays in its one code repository, which `group` may join;
  `TestOpenChange_HCBaseOneRepo_NamesTheRefusal`), `409 conflict/protected_ref` (`main`, a full
  ref, `mate/`, GitHub's default branch as GitHub reports it), `409 conflict/branch_protected` (a branch GitHub's
  rules keep for pull requests) — for both zcp says why the branch is no change's and offers a new
  change cut from its tip — `400 invalid/invalid_ref`, and, past five open changes of the Mate in its
  application, `409 conflict/too_many_open`. For `too_many_open`, zcp names the open entries from
  the Mate's state in every repository, each with its title and when HQ last changed it, and the answer's `apiCode` is
  `too_many_open` and its class `refused`, so the Mate's client can say the limit. An open change
  must merge or an open draft must close to free a slot. Unrelated drafts stay separate. zcp keeps
  the refused branch as waiting to open, with the open's title and task
  (`<stateDir>/hq/waiting/<appId>/<repo>/<branch>.json`, `workflow.HQWaitingOpen`); HQ keeps no
  record of a refused open. Status and `zcp where` list it until an open on that branch succeeds.
  A close-change of the Mate's own draft in that repository opens the branch that waited longest
  in the slot it frees, under that task, and its answer carries the open's answer as `opened`; a
  pass that learns a change there merged or closed names each waiting branch and its open-change
  call. close-change on a branch that only waits lets it go. An open change is keyed by
  (application, branch), never a pair's, and holds the repositories it touches. zcp keeps each change
  it knows of in its change ledger, one file per change (`<stateDir>/hq/changes/<appId>/<number>.json`, 0600, a write
  lock per change; `workflow.HQChange`), so the zcp of every conversation and every subagent of one
  writes different files, and nothing is a session's "current" change
  (`TestChangeLedger_HCLedger_AChangeIsKeptByItsNumberAcrossRepositories`). A change file that does not
  decode (a write cut short) is listed by no reader; the next write of that change moves it aside as
  `<number>.json.corrupt` and writes the change afresh, so it never fails a write for good
  (`TestHQChangeLedger_UndecodableFileIsMovedAsideOnTheNextWrite`). A call names its change: by
  `branch`, or by `service=` a lease alias — its recorded HQ application and repository, and its
  branch, never `main` — or a pair, which names the repository; with
  neither, the one repository of the Mate's wired pairs and HQ leases, pairs that share one counting
  once (`resolveChangeTarget`, `TestResolveChange_LeaseAliasNamesRepoAndBranch`,
  `TestResolveChange_PairsSharingARepositoryAreOne`). A lease records its HQ application and
  repository when cut, independent of the address its checkout uses. Each zcp start in a Mate,
  before it serves a tool, and each wiring pass fill in older records from their stored
  repository URL on the current HQ origin. A lease whose URL yields no identity stays unplaced. The `service` an open-change or
  describe-change answer names is the pair or lease alias the call named; else the repository's
  only pair; else the part whose dev pool leases the change's branch — never the repository's first
  pair: a branch leased in several parts names none and lists their pools in `parts`, and a branch
  no lease holds names none, since zcp records no part's directory to judge a change's paths by
  (`changeService`, `TestChangeService_NamesOnePartOrNone`,
  `TestChangeService_MonorepoNamesThePartOfItsBranch`). HQ answers the change already open on the
  branch named, `created: false` — it stays, and its work goes on by a push and a describe — and a
  second branch opens a change of its own (`TestOpenChange_SecondBranchOpensItsOwnChange`,
  `TestOpenChange_SameBranchAnswered`, `TestOpenChange_FromLeaseAlias`,
  `TestOpenChange_TooManyOpen_NamesThem`,
  `TestOpenChange_PairsSharingARepositoryOpenAChangePerBranch`).
  The Mate's state open-change
  reads first also says what became of the changes the ledger keeps in the repository: its answer
  forgets each one merged, closed or no longer listed and says it once (`landed`), so a describe
  naming no branch never refuses on a change merged since the last pass
  (`TestOpenChange_ForgetsTheChangesTheStateItReadNamesSettled`).
  An open, description, close or recipe edit can succeed even when HQ returns 503.
  If the answer is missing or unreadable, zcp retries the write immediately, after 5 s, then every 10 s.
  Each write has two minutes including the last attempt. A refusal ends the wait, except for 429.
  HQ reuses the change while it stays open on the branch. A recipe edit that joins code needs a handover.
  If no attempt connected, nothing opened. Otherwise an unconfirmed open has an unknown outcome.
  zcp uploads pictures before sending a description. Until every upload succeeds it sends no handover.
  A repeated handover ends an Accept a failed build kept, so zcp reads the change on its branch before each retry.
  Described or accepted at the same heads with the same words, HQ took the handover and it is not sent again.
  Otherwise the retry sends the same heads, words and picture references. Without an answer to that read, zcp waits.
  If confirmation never arrives or HQ refuses a retry, the Mate checks standing before offering work again.
  If HQ answers a repeated close with `change_not_open`, zcp reads the Mate's state (§2.8) once.
  Only a closed or merged change in the original application confirms the outcome.
  A pair's record (`ServiceMeta.HQ`) names its
  repository, never a change (`TestUpsertServiceMeta_LegacyPendingDelivery_IsDropped`). In a
  repository whose code is kept on GitHub (`origin.mode` `github`, read from the Mate's state (§2.8)
  at the call and recorded, the pair's record when no state was heard) the branch is pushed to
  origin, HQ, like any other, and the answer adds that HQ alone pushes to GitHub: it puts the
  accepted version there and opens its pull request after Accept passes — a branch of that name
  GitHub already holds is continued (§5.10 *Continue in the person's branch*) — the agent opens none and never pushes there, and the person merges it in Mate
  (`TestOpenChange_InARepositoryKeptOnGitHubThePullRequestIsHQs`). `zerops_deploy strategy="git-push"` from a pair
  wired to HQ, to any remote, refuses before git runs — the pair holds no credential, its git
  reaches HQ through `zcp git` alone — and says that way. The person reviews a change by its description:
  `zerops_workflow action="describe-change"` sets it on the pair's open change (MB-34).
- **Where new work starts.** For a branch new to origin, the agent's acquire uses HQ's
  `startCandidates` and `newWorkStart` for the repository from the Mate's state HQ answers (§2.8).
  An explicit base decides. Otherwise no candidates or `main` starts from main, `newest` takes the
  first candidate, and `ask` takes the sole candidate when it is the author's and merges by itself.
  The other `ask` cases return the choices in §2.8, each with the files it changes where HQ counted
  them (HC-STARTFILES). A hand-over names the accepted changes of other Mates that share a file with
  it (HC-SHAREDFILES). A Mate's state HQ does not answer or a Git read that
  does not answer produces no question or checkout. A branch already on origin keeps its head.
  The new branch starts from the Accepted head at its kept ref. Opening it sends `base: {number,
  version}` with the branch to HQ. If the base moved at acquire, or HQ refuses the open with
  `base_moved` or `base_not_held`, the answer tells the agent to ask again and the branch has no
  registered change against that base. HQ takes a base that merged at that version. A refused open
  releases its branch's leases under the unsaved-work guard (DP-4), and that branch opens no more: the
  answer sends the agent to a new branch name. `combine` takes this Mate's open changes from the same
  repository, starts from main and merges their working heads whole. The open declares no base
  and answers with HQ's `holds`. Its hand-over brings the tier entries of the parts they add
  (§2.8b B-10).
- **What one change holds.** This is the rule's one home: AGENTS.md's git host block words it once
  for the agent, as *What one change holds*, and every other text that sends work to a branch or a
  change refers to it by that name. Opening a change is the default: work no open change of the
  Mate's takes opens its own, work the agent tells the person is done is in a change by then, and
  needing a change of its own never by itself stops, defers or drops work — work asked for together
  that needs two changes gets both, with one sentence saying why there are two. Work on one piece
  that spans parts in several repositories is one change: the same branch in each, leased together
  (DP-17), opened from each repository's lease (the opens after the first join it), so one Accept
  checks the parts together and one Merge lands them in order. A follow-up to an
  open draft, an undo or a revision included, continues that same draft, so its diff is the net
  result. An unrelated ask starts a draft of its own with the base chosen above. The agent merges `origin/main`
  into a draft's branch only when told it no longer merges cleanly, a repair that is its own with no
  person to ask (MB-42); behind `main` alone asks nothing of it, since a person updates an accepted
  change (§10.10).
  The person may choose to keep pieces of work together, separate or on hold.
  The develop start of a plain dev service
  adds that work on the open draft spares a branch switch in the checkout its dev server
  runs (MB-46); the dev-pool atom, that a push to a change's branch moves it, a draft until
  described again, that work added to it goes on in a lease of its branch, leased again if it was
  released, and that subagents on one piece open no change of their own — the lead merges their
  branches into one and opens that one's change — while an independent piece opens its own
  (`docs/spec-workflows.md` DP-33). zcp knows a handed change and when HQ last changed each change
  (`updatedAt`): develop's start labels a handed one "handed to you" and every open one with its
  last update ("updated 2 h ago"), status labels each open change's last update the same way, and
  the refusal past five open changes labels a handed one too (below). zcp's other words point at
  the rule: develop's start (below); open-change's answer and develop's start beside a production
  or other Mates (*What the application has*, below); and the refusal past five open changes, which
  keeps unrelated drafts separate. A branch holds one change; at most five may be open per Mate in its
  application, merged one at a time. An automated Mate has one change per task. A Mate never adds
  to another Mate's change or a handed change; the dev checkout's safety is described in MB-46
  (MB-53).
- **A Mate closes its own abandoned change**: `zerops_workflow
  action="close-change" branch=<branch>` — or `service=` a lease of it; never inferred, not even as
  the only open one — closes the Mate's own open change on that branch without merging,
  `POST /api/mate/changes/:n/close`, its branch and the leases on it kept, the ledger
  forgetting it; HQ shows it closed by its Mate in the change's conversation. A change on the branch
  that is not this Mate's own is not in its state and is never asked for. If HQ refuses the Mate
  permission to close the change, the answer links to its review for a person to close it. A
  refusal of this Mate's access — its key (`401
  key_refused` and the other key codes), Zerops, or its project confirmed gone — read from its state
  or from the close, is a known answer: it names that cause, as describe-change does (one
  derivation), says nothing was closed and that calling again will not help until the access is
  back, and never advises a retry. A change another open change holds (`409 conflict/change_held`)
  or a task holds (`change_on_task`) is a final answer too: the first names the holder from the
  refusal, else the Mate's state, says HQ closes the change as carried when the holder is merged and
  offers a person's drop only while the holder is not accepted; the second links to the review for a person (HC-HELDCLOSE)
  (`TestCloseChange_RefusedKey_SaysSoAndNoRetry`, `TestCloseChange_OwnByBranch`,
  `TestCloseChange_NamesItsBranch`,
  `TestClient_CloseChange_PostsTheCloseOfTheMatesOwnChange`). The refusal past five open changes
  names it beside asking the person to close an abandoned draft or wait.
- **An application that limits who merges.** The Mate's state carries `mergeLimited: true`
  when the application restricts who merges and releases (§2.8). For an accepted change,
  Mate shows Merge or Ask to merge according to HQ's offers for the reader (MB-51).
- **What the application has.** The Mate's state says how the application's production is run
  (`production`) and how many Mates it holds (`mates`, §2.8),
  and, for a Mate that lives in the application's Stage, that Stage (`stage`): each turn's where
  names this project as that Stage, the branch HQ deploys onto it (main of a repository without
  that branch) and when (after each merge, or only on a person's Update), from the same read of the
  Mate's state, so the agent never answers that the application has no Stage; production it leaves
  to the words below (`TestWhere_WGOwnStage_AStageMateKnowsItIsThatStage`). AGENTS.md says the where
  names this project when it is the Stage, so a where that read nothing asserts nothing. zcp words four answers by them, each sentence written once
  (`internal/tools/hq_application_has.go`) — nothing is hardcoded for a prototype or a live
  project, and nothing is refused or decided by them. **No production** (a `mates` and no
  `production`): describe-change's answer and a merged change's note say never to call merged
  work live, deployed or released. **A production**, however it is run: open-change's answer says
  to continue a follow-up in its open draft and start unrelated work as a separate draft from
  current `main` (*What one change holds*, above), and to call out in its description, under a
  plain heading, what could hurt production — data changes, setup or environment changes,
  anything a rollback would not undo; develop's start says the first. **A production HQ releases
  to** (`zerops`, `git`): a release publishes to production. **A production run outside Mate** (`outside`): the
  same two say instead that Mate cannot tell when a change reaches it, so the agent promises
  nothing of its state. **A production of a kind zcp does not know**: nothing is said about
  production, neither of these nor "no production". **More than one Mate**: develop's start says
  other Mates work in the application too — new work starts from an up-to-date `main`, `main`
  moves, a follow-up continues its open draft and unrelated work starts a separate draft from
  current `main`. A Stage changes no words. The words name no one who merges or releases, so they read beside
  the limit's rule. For a Mate in no application no answer says any of it; the clause is said beside a production or other Mates and nowhere else
  (`TestApplicationWords_SayWhatAChangeHoldsBesideAProductionOrOtherMates`) (MB-52).
- **What became of the change** (merged with `mergedSha`, closed, or closed with `landedWith`) is
  read from the Mate's state HQ answers (§2.8) by every `describe-change` and reconcile pass: HQ's
  answer names it once the change settles. A state older than zcp's own write of a change does not settle
  or forget it. One step at a time holds a change, and the hold names its kind: a pass holds it only
  while it writes the ledger and reads at most one checkout (on the laptop's lab, 88 pass holds:
  median under 1 ms, slowest 129 ms; a read of a checkout over ssh adds its own seconds), so a
  `describe-change` or `close-change` that meets a pass waits for the pass to let go, the lock's
  own release with no timer, bounded only by its call; one that meets another describe or close of
  the change answers at once that that call holds it and writes nothing; a pass that meets any hold
  leaves the change to the next pass (HC-HOLD, HH-WAIT). A merged change's note tells the agent to bring
  `main` up to date and cut the next work's branch from it; it carries no CI line (§10.8). A change
  HQ closed because another change's landing on `main` carried every commit of it — a change built
  on it merged first, and that squash holds its work — carries `landedWith`, that change's number
  in the same repository (an integer, present only on such a closed change, whose `mergedSha` and
  `landedHead` stay null; absent on every other change). It is said as
  "change #N was merged as part of #M", all of its work on `main` through #M's merge, nothing lost
  and nothing to do again — never as closed without merging, which tells a Mate none of its work is
  on `main` — and takes the merged change's note, its leases and stages included (MB-49). The
  ledger forgets a change once it is no longer open. If the state has caught up with the recorded
  write and omits the change, it settled beyond the list and the
  review holds its outcome. The pass's change turn runs after its pairs', per
  repository, once a pair's turn read the state (or at develop's start) — and, with no pair to take
  a turn (work only in leases), at every pass while the ledger or an HQ lease names a repository; it
  turns to each repository the ledger, a wired pair or an HQ lease names, so a change handed there
  is taken (`TestHQPass_ChangesTakeTheirTurnWithNoWiredPair`) — and holds each change with
  no wait, leaving one a describe holds to the next pass. A change of another application than the
  one HQ holds the Mate in stays there, said once. A merged change's note names its branch, the
  leases zcp holds on it with the release that frees them (`zerops_lease action=release
  branch=<branch>`) — never released by the pass — and nothing of a stage: a stage keeps the last
  work deployed to it until someone deploys again (DP-8)
  (`TestHQPass_MergedChangeNamesItsLeasesAndStages`). HQ owns the standing of the draft and
  any accepted change, including conflict and a moved main. The develop pass uses that standing
  to describe what changed and keeps its own record of what it last told the agent.
  A change HQ moved itself carries `corePush` (`{ at, from, head, landed, squash }`, optional:
  absent on a change whose branch HQ never moved): right after a
  squash HQ brings `main` into each open change built on the squashed change's branch by one merge
  commit of its own (author `Core <core@hq.invalid>`), a fast-forward of that branch from `from`
  to `head`, which keeps a described change described (mate-hq protocol.md, "A stacked change after
  a squash", "A description across a push"). The agent's branch is still at `from`, so its next
  push is refused as `non_fast_forward`. While `corePush.head` is the change's head, the pass says
  so once, through the same `told` ledger (its `corePushes`, one per code repository, never said again for that commit) and
  before any other standing, since each ends in a push: "HQ brought main into #N after #L merged:
  fetch and fast-forward `<branch>` before your next push", with `zcp git <host> fetch origin &&
  zcp git <host> merge --ff-only origin/<branch>` where the branch is checked out in the
  repository's dev service — its checkout, or its `/tmp/wt-<branch>` worktree there (`-C`) — or,
  for a branch leases hold, `zcp git <alias> fetch origin && zcp git <alias> merge --ff-only
  origin/<branch>` in each lease of it; a push past HQ's commit, or a change without the field, reads as
  before. zcp does not read the agent's checkouts for it (they are other containers, reached only
  over ssh), so the line is said once even where the branch was fast-forwarded already — a
  fast-forward there is a no-op (`TestHQChangeStanding_CorePushAtHead_SaidOnce`,
  `TestHQPass_CorePushAtHead_ToldOnce`).
  Every develop line that puts a branch in a plain pair's dev service — taking an open or a handed
  change, cutting a branch, new work from `main`, a merged change's `main` brought up to date, the
  realignment's branch — gives its git commands only where W-2's answer for the classic copy, read
  in this call, is checkout; otherwise it gives that answer, `occupied by <branch>: ask the person`
  or the unknown words naming the read it lacks, and no command. Occupied is another
  conversation's uncommitted or unhanded work, never the Mate's own: a clean copy on the branch the
  line puts there, on the branch whose work the line carries onto it (open-change's own branch, an
  older zcp's `mate/<mateId>` it renames) or on a merged change's branch at the head HQ landed may
  move. In a dev pool these lines acquire a lease.
  Develop's start lists each repository's open
  changes by number and branch with their standing and last update, a handed one labelled handed, and says new
  work goes onto an open change of the Mate's only where *What one change holds* (above) says so,
  pushed to its branch, and otherwise on a branch of its own opened as its own change. In a dev
  pool the acquire chooses the start. In a classic pair the agent cuts from up-to-date `main`
  (`TestDevelopStart_ListsTheOpenChangesOnAnHQThatKeepsOnePerBranch`,
  `TestOpenChangesOf_MarksAHandedChangeAsHanded`). The list is every open change
  the Mate's state names in the repository, recorded in the ledger or not — one opened by another
  zcp, or naming no branch (HQ's default change) — since each counts toward the open changes HQ
  keeps a Mate there (`TestDevelopStart_ListsEveryOpenChangeOfTheMate_RecordedOrNot`). Status names no change on a
  pair: its Changes section is one line per repository — each change zcp's ledger keeps, by number
  and branch, the leases on its branch, an open one's last update ("updated 2 h ago"), an old one labelled (no lease holds it, untouched in HQ for
  days; a label, never an act), and each branch leases hold with no open change, with what became of its
  last one. A change of the ledger HQ no longer lists has no line. Status reads
  draft and change standing from the Mate's state HQ answers (§2.8), with their details and the latest accepted
  version. If HQ cannot be reached, the section names only the local change and lease records.
  Status writes nothing, so the develop pass can still report a change in standing.

  Decision: Normal status and develop results report the app's unresolved HQ problems even with no open change, without a person pasting an error or a fabricated lifecycle envelope.
  Decision: zcp says HQ's finding in HQ's own words and adds whose turn it is by the actor HQ names; it never derives a second verdict.
  Decision: Each normal status asks HQ for the Mate's state, so a new finding appears without an open change.

  Status carries optional app `problems`, change `problems` and group `recipeValidation.problems`
  from that same self read into its prose. Develop's existing HQ pass reports the same findings,
  including when no repository needs work; an error result keeps its leaf payload and gains no
  lifecycle envelope. The shared renderer writes one line per finding, without JSON: its place, HQ's sentence, who acts
  next and how, then its handles in brackets (code, location, rule, operation, process, version, log). The
  findings that wait for this Mate come first. Identical findings across the wire fields appear once.
  HQ sends application findings to every Mate. A numbered author finding waits for this Mate
  only if HQ lists that change as its own and open in the same answer. For a `deploy:` operation,
  a merged change also qualifies. For each repository, HQ includes at most ten settled changes, highest change numbers first.
  Without a positive change number, a deployment never names this Mate as the author.
  Other unnumbered author findings concern main and wait for any Mate in the application.
  The renderer neither interprets validation state nor creates another verdict, timer, poll, task or cache.
  Omitted findings add no section and preserve today's output
  (`TestHQProblems_NoOpenChange_StatusAndDevelopReportHQFinding`,
  `TestStatus_AnHQOlderThanRepositoriesIsAskedOnce`,
  `TestHQProblems_PresentProblems_EachStatusReadsNewFindings`,
  `TestHQProblems_RepositoriesWithoutProblems_EachStatusReadsNewFindings`,
  `TestHQProblems_NoRepositories_DevelopStillReportsHQFinding`,
  `TestHQProblems_InvalidGroupHead_StatusReportsValidationFinding`,
  `TestHQProblems_OmittedProblems_StatusOutputUnchanged`,
  `TestClient_Self_Problems_DecodesHQFindingsAndOlderHQ`).

  `zerops_lease action=status` names each group's
  change (repository@branch, once however many leases it has) from zcp's ledger and lease records,
  its standing read the same way — once, inside a Mate, only when a lease group of an HQ repository
  is in view; as last read while HQ does not answer (`TestLeaseGroupChanges_NamesEachGroupsChange`).
  A group's change HQ brought `main` into (`corePush` at its head) is named the way the pass says
  it, with the fast-forward over ssh in each of the group's leases — a view, so it stands while
  HQ's commit is the head (`TestLeaseGroupChanges_CorePushAtHead_SaysItInEachLease`). A lease
  sync whose push origin refuses as non-fast-forward names HQ's push as the cause when the open
  change on the lease's branch carries it at its head — the Mate's state read once, for that
  refusal only — and says to merge origin's branch in over ssh in the lease (a fast-forward when
  it has no commits of its own since), never a rebase, then sync again
  (`TestLeaseSyncRefusal_AfterHQsPush_NamesTheCause`). The agent's own pushes on the mounted
  checkout are plain git zcp never sees, so they get no such refusal of zcp's.
  A lease on a branch whose change merged — the pass told it and forgot the change, or no pass ran
  since — is never "no change yet", which invites a new change on merged work: lease status says
  "change #N merged — release this lease (`zerops_lease action=release branch=<b>`), or start new
  work from main", and status names it as a merged change, its leases to release
  (`TestLeaseStatus_MergedBranchSaysSo_NotNoChangeYet`). A lease release's result names each
  released branch's change the same way — its standing read once, inside a Mate; as last read while
  HQ does not answer — a merged one naming the branch's leases still held with the branch release,
  so the agent never calls a change open that merged since the last pass
  (`TestLeaseRelease_ResultNamesTheReleasedBranchsChange`); it names no stage. HQ lists every open change and the last ten
  settled in each repository; past those its answer for the branch says what became of it
  (`inventoryBranches`). A closed one says so, with the release and that open-change opens a new
  one; "no change yet" is only a branch HQ says never had a change (HC-SETTLEDBRANCH). The launch refusal and the
  release handoff name every open change once per repository, however many pairs share it — a
  release takes `main` only (`TestLaunchProduction_ListsEveryOpenChangeOnce`,
  `TestHandleRelease_NamesTheOpenChangesItLeavesOut`). The release handoff asks HQ for the Mate's state
  once (§2.8, inside a Mate, only when the ledger keeps a change) and leaves out a change
  it names merged, closed or no longer listed, so a change merged since the last pass is never
  named as left out; it writes nothing, so the pass still says the merge once. Unread — outside a
  Mate, or while HQ does not answer — it names the ledger's, as last read
  (`TestHandleRelease_LeavesOutTheChangesHQSaysSettled`).
- **A change handed to the Mate.** A person hands an open change whose Mate is gone to another
  Mate of the application; HQ keeps its branch — one its Mate named, or `mate/<old>/<n>` — and
  the Mate's state (§2.8) lists it with `branch` and `handed: true`. The next pass keeps it in the
  ledger with that branch (`hqTakeHanded`, after it learned what became of the changes it kept) and
  says once how to take the branch — fetched when its Mate pushed to it, cut from `main` when
  nothing is there — and to push to it, never force. `open-change` reads the Mate's state first and
  answers a handed change on the branch named, opening none; another branch opens its own change,
  the answer naming the handed one, which stays open on its branch
  (`TestHandedChange_AnotherBranchOpensItsOwnChange`). The group recipe's writer moves a
  handed proposal on the branch HQ names for it (`hq.Change.Branch`). zcp
  `TestHandedChange_IsThePairsAndTheWorkGoesOnItsBranch`,
  `TestGroupRecipe_AHandedProposalMovesOnItsOwnBranch`.
- **The checkout's `main`.** A pass changes the checkout in one case only: a local `main` that is
  only zcp's empty seed — a checkout wired before branches of the agent's own kept it, the work on
  another branch, so `git merge --ff-only origin/main` failed — is put on HQ's `main`, fetched from
  HQ's address over ssh (`ops.BuildMainSyncCommand`): moved by ref while the checkout is elsewhere,
  checked out while it is on `main`, refused by git with nothing moved when an uncommitted file is in
  the way, the next step named. A `main` with commits HQ's lacks is never moved; when no other ref
  holds them, the pass names the step that keeps them on a branch and puts `main` on HQ's — except
  a history of its own against HQ's unwritten root (`ops.MainFirstHistory`), the repository's first
  history, whose step is to push it as it is on a branch of the agent's own and open its change,
  which HQ makes `main`, never to carry it onto that root; the hq-git playbook and the
  git-push start guidance keep such a `main` as it is too, rather than resetting it onto the root.
  A `main` HQ's has or descends from is left to the agent's fast-forward. Develop's start runs the pass for every pair outside the
  backoff (`hqPassNow`); bootstrap and adopt keep it. zcp
  `TestMainSync_ASeedOnlyMainTakesHQsMainAndNothingOfTheAgentsMoves`,
  `TestDevelopStart_AMainThatIsOnlyZcpsSeedTakesHQsMain`,
  `TestDevelopStart_AMainWithCommitsOfItsOwnIsLeftWithItsStepNamed`,
  `TestMainSync_AFirstHistoryOnHQsUnwrittenRootIsPushedAsItIs`,
  `TestDevelopStart_AFirstHistoryOnHQsUnwrittenRootIsPushedAsItIs`.
- **HQ not answering, fast.** A describe's and the git helper's HQ call connects within 5 s,
  TLS included, and is answered within 30 s (`hq.Client.Bounded`; `Once` sends it once, so the
  client's own 20 s wait on a 503 never stacks under the caller's tries). git has no connect setting — curl would wait 300 s — so
  zcp's own git against HQ (the wiring's fetch, the push proof) is bounded by a 10 s stall passed per
  command, with `timeout` 4 min (`ops.HQGitBound`) as a safety net under the SSH runner's own 5 min.
  A description keeps its words until HQ confirms the write. A pair record an earlier zcp left with `hq.pending` reads as
  before and loses the key on its next write.
- **One process at a time on a checkout.** Every step that runs git on a pair's checkout — a
  stand-up's wiring, a describe, a pass — holds the pair's lock (`workflow.LockPair`, a file lock in
  the state directory keyed by the pair's dev hostname) for its whole sequence, and reads the pair's
  record afresh once it holds it. A pass leaves a pair held elsewhere to its next turn, recording no
  attempt; an agent's step waits up to 2 min and then runs no git and says why.
- **A Mate HQ now holds in another application** is wired there on its next pass: the repository of
  the same name in the new application, made if new, `origin` pointed at it and the checkout put on
  its `main`; its change in the old application stays where it is. For a pool-keyed pair, only the
  pair's record follows the repository, and existing leases keep their original checkouts.
- **The credential.** A dev service holds none. The wiring points origin at the repository and
  records the pair as pushing there (`wireHQOrigin`) — no `git-push-setup`, no token, no probe — and
  every git zcp runs there against HQ (the base-branch fetch, the `main` check) is a relayed script
  (`ops.RelayedSSH`), answered with the project key over the session, as an agent's `zcp git` is.
  A dev pool holds no Git credential either: zcp's git in a lease of a repository on HQ — the
  checkout, a sync's push, the release guard's fetch — runs as a relayed script, and the agent's
  runs through `zcp git <alias>` (`spec-workflows.md` §8 DP-12, DP-16). A pool's warm clone of a repository on HQ
  runs as a relayed script that a zcp process of its own holds until the clone ends (DP-32).
- **A remote outside this Mate's HQ** on a pair a refused push marked is the person's: neither the Mate's
  service start nor the repository pass moves it
  (`TestDevService_ARemoteThatIsNotItsHQRepositoryIsNeverMoved`). A pair set to push has its checkout's
  origin put back on its repository in HQ.
- **A start that could not finish** — the dev service stopped, HQ not answering — is taken again on the
  pass's backoff; each command on a dev service is bounded
  to 15 s. A pair a refused push marked keeps the pass's backoff: the pass wires it again. The project key
  is never written into the dev service or a pool: they run the application's code and its dependencies. The
  helper persisted in `.git/config` for HQ's host answers nothing in the dev service and, for
  sessions on the older guidance, a shell in the zcp container from `zcp hq git-credential`,
  which answers HQ's host with the project key — and, for github.com, with
  HQ's per-call read token (§5.10). Guidance runs a dev repository's git through `zcp git <host>`
  (§6.8), whose relayed call clears both helpers for itself.
- A push to HQ is watched for no build and offers no integration, and a wired pair's direct deploys
  are never redirected to a push. The develop session's auto-close note hands the person the open
  change's link and the next step while the pair has one; a stand-up's closes without it.

`hq_pair.go`, `hq_change.go`, `hq_change_description.go`, `hq_describe_retry.go`, `hq_retry.go`,
`hq_wiring.go`, `hq_dev_git.go`, `service/service.go`, `hq_pair_lock.go`, `deploy_git_push.go`, `workflow/pair_lock.go`,
`ops/hq_base_branch.go`, `ops/lease_pool_credential.go`, `ops/pool_credential_record.go`, `internal/hq/changes.go`, `internal/hq/gitcredential.go`;
`TestReconcileHQRepositories_*`, `TestHQPass_LearnsAMergeWithoutChangingTheCheckout`,
`TestAWiredPairDeploysDirectlyAndIsNeverSentToPush`, `TestGitPushToHQ_RefusedForPlainGitOnABranch`,
`TestBuildBaseBranchCommand_*`,
`TestBaseBranchRefusalRemedy_TheNextAttemptWires`, `TestHQGit_*`, `TestHQRetry_TriesOnlyWhileHQCannotServe`,
`TestHQNotServingWords`, `TestUpsertServiceMeta_LegacyPendingDelivery_IsDropped`,
`TestClient_Bounded_EndsATryHQDoesNotAnswer`, `TestAPassSkipsAPairHeldElsewhere`, `TestLockPair`,
`TestDescribeChange_WaitsWhileItsChangeIsHeld`, `TestDescribeChange_ByBranch`, `TestClient_*`, `TestGitCredential_*`,
`TestPersistedCredentialHelper_*`.

**A new Mate stands up from its recipe in one call.** Adding a Mate to an application —
whose recipe is `0 — AI Agent/import.yaml` on `main` of the application's recipe repository in HQ,
`group` — runs like this.

Who holds what:

- **The person's browser, as the person**, reads the recipe and builds the project: it creates the
  project, registers the Mate, imports the whole tier in one import (the `zcp` container at the top
  `priority`, `project: envIsolation: service@zcp`), lowers the container's token (`BASIC_USER` on
  its project, and on nothing else), drops the one-time delegation.
- **HQ** keeps the recipe on `main` of the recipe repository and gives each pair its repository;
  the Mate reaches both with its project key (§6.6).
- **zcp**, with its lowered key, stands the Mate's development up in its own
  project and nowhere else — the group's stage and production are not its, and it reads no tier but
  `0 — AI Agent`.
- **The model** acts only on its signer's message, and is the backup.

The order:

1. The browser reads the recipe as the person.
2. It creates the project and registers the Mate at its HQ.
3. It imports the whole tier in one import: the `zcp` container at the top `priority`, the managed
   services, and the runtimes — dev halves `startWithoutCode: true` (running and empty, the
   checkout target), stage halves with no build (`READY_TO_DEPLOY`), public-build utilities with
   their build, which the platform runs — under `project: envIsolation: service@zcp`. The platform
   creates them in priority order and isolates every service's variables but the container's. The
   container imports nothing, so it verifies nothing.
4. It lowers the container's token, drops the delegation and grants the broker, and the sign-in is
   offered.
5. The Mate's server links to HQ with the project key (§3.5); the key in zcp's header is what the
   stand-up reads the recipe and the recipe's repositories with (§3.6).
6. The person signs the agent in meanwhile; the Mate's server keeps who did (`zeropsio/mate-hq:docs/architecture/agent-runtime.md`).
7. The Mate's server sends "Stand up development of the project." into the main conversation as
   the person its HQ names as the stand-up's asker (`standupRequestedBy`, written in the same write
   as the Mate's record), once that person signed an agent in here. Until the
   link to HQ brings the Mate nobody is known to have asked, and nothing is settled on that; HQ's
   record naming nobody settles it as none at once. No client sends it. While it waits,
   `/setup.json` says why where the server knows: `not_linked`, with the link's reason (§3.5, C-7). The Mate's AGENTS.md sends that message to the standup playbook and `zerops_standup` first.
   Since the person never typed it and Mate shows the preparation, the agent does not narrate it: it
   speaks when the setup is ready or when only the person can fix what stops it
   (`TestBuildAgentsMD_Container_StandUpRoutesToTheTool`).
   The tool:
   - takes the project's one stand-up (§2.8b B-2) and reads the recipe under the Mate's key, the
     application from HQ's answer, never from the Mate's state file (§2.8b B-3); an HQ that does not
     answer is waited on, bounded (2 min, asked every 10 s), and a refusal stops the run at once with
     HQ's words (zcp `internal/tools/standup.go`, `internal/hq/client.go`);
   - imports, from the tier, each pooled part's pool and stage the project lacks (§2.8b B-2), then
     waits, bounded, for the runtimes (5 min: every dev half
     running and answering SSH, every half the import is creating created; a half the project
     does not hold is not waited for, since an import creates every service it makes at its start
     and one missing while zcp runs comes from no import; it reads the project again by a
     wait's clock (after a second, then a fiftieth of the time waited, 10 s at most), sooner at each of
     the project's pushes, a service's or a process's (ZEROPS-079, ZEROPS-078) —
     `TestStandup_SBLook_TheRuntimesAreSeenUpByTheWaitsOwnReads`), and for whatever the import still has in
     flight on them and on the managed services;
   - reads the tier from `main` of the recipe repository of the application HQ holds the Mate in
     (the application as HQ answers it, `GET /api/mate/recipe/mate` for the tier);
   - pairs the runtimes that build from the application's repositories in HQ
     (`<HQ>/git/<orgId>/<appId>/<repo>`), per repository, by zcp's naming —
     the stage half ends in `stage`, its dev half is the repository's other runtime or the one named
     like it — with each half's `zeropsSetup` (else its hostname) and the pair's priority, the
     higher of its halves'. A stage no dev runtime takes pairs with its part's dev pool: the tier's
     Swarm pool named after it (`apistage` → `apipool`, the name pool-migrate gives a part's pool),
     written with no build (or one from the stage's repository) as the group recipe writes a part's
     pool (§10.10); a pool is never a container half, and one no stage takes is skipped as `pool`.
     Managed services and public builds are skipped, and so, by name, is a runtime with no partner
     or another application's repository (`workflow.ParseMateTier`). A tier with no pair of either
     kind is refused, its error naming both kinds and every service with its reason.
     An HTTPS reference whose exact path is `/git/<orgId>/<appId>/<repo>` or the legacy
     `/git/<appId>/<repo>`, and names this Mate's own application, identifies that repository
     regardless of the HQ host or port it names (a tier written before HQ moved); stand-up and
     Preview builds read and wire the repository through the current HQ. Only these
     own-application paths bypass the current-host check. Every reader of a tier's parts — the
     recipe pass, `group-recipe service=`, a Draft's part removal, the composer's naming — compares
     the repository by this same identity at HQ's current address (`hq.Client.TierRepoURL`), so a
     tier written before HQ moved carries the parts it names and no pass proposes removing them.

     Decision: A Mate added after HQ migration stands up the migrated application's existing dev/stage pair.
     Decision: A recipe reference to another application's repository is never treated as this application's repository.

     Pinned through `TestStandup_HQMigrationDecisions` and `TestParseMateTier_HQMigrationDecisions`;
   - adopts each pair exactly as the adopt route records it, plus the tier's setups
     (`workflow.AdoptPair`), mounts the dev half and wires it, through the reconcile's own wiring, to
     the repository of the recipe's name in HQ — refused first when HQ does not have that
     repository (git's own `info/refs` answering not found), since HQ makes what it is asked for.
     A part's dev pool and its stage are recorded as the pair keyed by the pool, the shape the pool
     migration's re-key leaves (docs/spec-workflows.md §13 PM-10; `workflow.AdoptPoolPair`:
     `devPool` with the pool's service id, no `migratedFrom`), and its repository in HQ is recorded
     on it over no ssh — the HQ record, the remote and `main` as the wiring records them, after the
     same existence check — since a pool holds no checkout of its own and each lease checks its
     branch out from the repository (DP-16). A pool is never waited on as running: it has no
     container until a lease asks for one. Each pool's bearer reference is written at adoption
     (§2.8b B-4). The pooled part is then built by commit deploy (§2.8b B-1): the zerops.yaml at
     `main`'s head must name each service's setup, and every pool and stage with no build takes that
     commit at once, beside the classic halves' deploys; a pool or stage with a build is never
     written. Each build's failure carries the process's reason, the version's status and its build
     log's last lines. Once the builds end, `main` is read again, and a head that moved during the
     run is said (`main` is ahead of the head the part read at the start);
   - deploys each classic half as soon as what it needs stands, at most five at once, over two calls. What
     orders the halves is what each build reads of the others, read from each half's own setup in
     its pair's zerops.yaml as the recipe writer reads it: a storefront's stage build pre-rendering
     from its API's stage waits for that stage, and nothing else waits. Every dev half starts at
     once — a dev build installs dependencies — unless its build reads another dev half; the first
     call answers once they stand, its stages queued; on the model's second call, a stage is
     cross-deployed from its dev half — never alongside it, since both read the dev half and one
     source's deploys serialise their git work and upload on its git lock in goroutine order, a
     self-deploy first dropping its SSH session under the cross-deploy — once what its build reads stands. It ships the dev half's
     HEAD commit exactly (deploy-from-commit, named `{branch} {short sha}`), never its working
     tree, which the dev servers started between the calls may have touched. A read counts by every
     route the writer counts: directly, through a setup it extends, through a runtime variable it
     lifts from the setup or from the half's own service variables in the tier, or through the
     tier's project variables. A pair whose zerops.yaml cannot be read keeps its priority's edges;
     a recipe whose builds read nothing of each other, or read each other in a circle, falls back to
     its priority: a stage waits for every stage above it. A half the platform already runs code in
     (an earlier call, or a deploy by hand) is left as it is, whatever it waits for. Through `zerops_deploy_batch`'s gate, pre-flight and
     post-deploy steps (subdomains included), with no delivery: the stage runs `main` as the Mate's
     preview;
   - starts no dev server — no dev command is recorded anywhere zcp reads — and reads, per dev half,
     the dev server its supervisor runs (`running`, `did not come up`), else names the
     `zerops_dev_server` call with the port its dev setup declares (`not started`; `unread` when the
     supervisor did not answer);
   - answers one entry per service: adopted, wired, deployed with its URL, queued, or failed with
     zcp's failure classification, the dev server's state, and the model's next step. A pooled
     part's pool and stage answer their verdict row (§2.8b B-5), its `next` the way on, and the
     answer's next step follows the headline: `done`, every pooled stage runs `main` and is the
     Mate's preview; `ready`, the pools lease and a stage that is not built has no preview yet, so
     nothing tells the person it is up; `building` or `failed`, each row names its state, cause and
     step, and `zerops_standup` again continues and never builds twice. No lease is named: a lease
     never holds `main` (`spec-workflows.md` DP-3), and a part's work goes through develop, each
     branch in a lease of its own.
8. The model starts the dev servers, verifies, and tells the person development is up, with each dev
    half's address.
9. It calls `zerops_standup` again in the same turn, which builds the stages and waits for them. A
    stage never called for stays `READY_TO_DEPLOY`, as the import left it: nothing breaks, and any
    later call, or a deploy by hand, builds it.

If HQ confirms no application or no recipe on `main`, or the tier has no pair, the call leaves the section unchanged.
At launch the same answer clears a failed section with no service or verdict rows to `idle`, even without pools.
An unreadable recipe or a failed HQ read cannot clear a failure.

The stand-up's section of the status file (`ZCP_STATUS_FILE`, `standup`) is one stand-up over its
two calls: `running` from the first call's start until the second has returned, never `done` between
them. The section names the zcp MCP server running it (`process`: its PID and start time, the
handle the work sessions use); a `running` section whose process is provably gone — the PID absent,
or reused by a process with another start time — is a stand-up that died, and the Mate server's
setup step says `failed` (`process_gone`). Nothing ages a section: no heartbeat, no staleness
window. A first call that leaves the stages queued ends with the section still `running`, in the
`stage` phase, its stages `build`/`pending`; a second call of the same MCP server goes on with that
section — the same `startedAt`, the same halves — and ends it `done` or `failed`; a call of another
process starts afresh. Every call that begins setup stamps its own start (`callStartedAt`), so the Mate server's relay
matches the section to the call now running it — the stage call's card shows the stage phase, and a
stage call whose process died is judged as its own. zcp never ends a carried section by itself: it cannot see the agent's turn
end, and the Mate server can. A stand-up whose own turn ended while its section still waits in the
`stage` phase, no half running, ended without the second call: the server's setup step says
`failed` (`stage_not_built`) — development stands, the stages were not built — and a later call
that builds them moves the section on, its own `done` or `failed` again zcp's word.
`TestStandup_WritesItsProgressForTheRunCard`, `TestStandup_TheRecordNeverSaysDoneBetweenItsCalls`,
`TestStandupStatus_CarriedByItsProcess`.
While a batch deploys, each target's step (`build`, `deploy`, then `verify` once its process has
ended and its deploy has not returned) and the process behind it are read from the project's live
processes when the batch starts, again by a wait's clock counted from the newest batch's start, and
sooner at each process push (ZEROPS-078): one
reader per call for every batch, on the call's one push session — the one the wait for the
runtimes opened, or opened by the first batch. `TestStandupTrackDeploys_NamesTheStepAndItsProcess`.

The model is the backup:

- A refusal before anything is touched — HQ refusing the key or not answering it, no application (HQ's state saying
  none, or HQ refusing the tier `mate_not_in_app`), no tier on `main`, a tier past HQ's read bound
  (`413 too_large`), a tier that does not read or holds no pair of either kind (dev/stage or
  pool/stage) — is an error result naming the adopt route.
- A pair that cannot be stood up — a classic half the project does not hold (its next step is the
  `zerops_import` of the tier's entry, shaped as the browser imports it), a pooled part whose import
  the platform refused (its words, and `zerops_standup` again once fixed), a dev half not running, a
  repository not in HQ, a checkout refused — stops alone; a failed build skips its stage; a
  half that does not stand holds only the halves whose builds read it (with no reads, the stages
  below it by priority), which say what they waited for.
- The model carries on in the same turn with zcp's own tools (adopt, `zerops_deploy_batch`,
  `zerops_dev_server`), and `zerops_standup` may be called again: it skips what is adopted, wired or
  deployed and waits for a build still running.

`standup.go`, `standup_deploy.go`, `standup_report.go`; `TestStandup_StandsUpEveryPairFromTheRecipe`, `TestStandupAfter_EveryDevHalfStartsAtOnce`,
`TestStandupReads_FromTheRecipe`, `TestStandupReads_EveryRouteTheWriterCounts`, `TestStandup_TheModelIsTheBackup`, `TestStandup_ReturnsOnceDevelopmentIsUp`,
`TestStandup_WaitsForTheRuntimesTheBrowserIsImporting`, `TestParseMateTier`, `TestParseMateTier_PairsOnlyRepositoriesOfThisApplication`,
`TestClient_RecipeTier_ReadsTheTierFromHQ`, `TestClient_RepoExists_AsksGitWithoutMakingIt`, `TestAdoptPair_RecordsWhatTheAdoptRouteRecords`,
`TestBuildAgentsMD_Container_StandUpRoutesToTheTool`, `TestServer_StandupToolGating`.

**A stand-up stops at dev.** When `zerops_standup` stops short, the agent deploys the dev halves,
starts their dev servers and verifies them. Only the system deploys the stages.
The same division applies to later develop sessions and newly created pairs, except a pair that
pushes to a repository of its own (spec-workflows D2f).

**A change's description.** A change opens with a title of
what it holds and nothing more, while the person reviews it by what it says. So the
Mate writes it: `zerops_workflow action="describe-change" branch=… description=…` — markdown, at
most 20000 characters and no NUL, which no text in HQ keeps — sets the body of the open change on that
branch (`PATCH /api/mate/changes/:n {body}`). Without `handover=true` that write is a working note: pinned by `expectedHeads` to the revision HQ holds, so it never lands on a newer one (`head_moved`), with no event and no build; the Draft stays `working`, or stays offered when the note changed nothing (HC-WORKNOTE, HC-WORKNOTEPIN). A call without a description writes the one the change holds, only at the commits it was written for in every repository of the change (HC-WORDSCOMMIT), and is refused with the words quoted at any others, or when HQ holds them only from before a push or a working note (`revision.heldBody`); one with a description answers, as `replaced`, the lines of the old one it leaves out, an `open-change` with a description over an open change too (HC-WORDSHELD, HC-WORDSHELDOPEN). Words HQ did not confirm are kept with their title, their Try and those commits, and written by the next call that gives none at the same commits. `handover=true` ends the Draft: zcp sends `expectedHeads` naming every repository HQ holds a head of the change in (a joined repository whose branch stands at main has none), read from the copies holding its branch — the recipe repository's as HQ holds it, since zcp writes a Draft's tier entries there and no copy holds them; the answer says how to read that branch in a clone (HC-HANDOVERRECIPE) — and `parts`, the parts the work changes as the agent states them (`parts=<part>,…`, each the hostname of the part's main's preview, sent as `[{repo, part}]` with the repository of the pair or lease group that holds it; a part no pair of the change's repositories records is refused before HQ is asked, naming the parts it may state), an empty array for `parts="[]"`, absent when omitted to select every part of each repository the change touches: they are the change's changed parts (§2.8e *What a change affects*); before HQ hears of it, zcp refuses a preview the Accept build would refuse: the template's placeholder setup, no HTTP port, or a readiness path the running copy answers with 404 (HC-PREVIEWCHECK), a copy whose dev server declaration did not read (HC-DECLUNREAD), and a setup this change makes call a part by its name in the Mate's project, which no Stage or Production answers under: the address goes to a variable of the calling stage (HC-STAGENAME, GS-CLOSURE-RENAMED); it reports a handover only when HQ's answer carries `handover {heads, at}` (HC-HANDOVER, HC-HANDOVERCOPIES, `TestDescribeChange_HCParts_AHandoverSendsTheStatedPartsAndNothingUnstated`). A failed Accept build runs again only after the next handover, of a repair's commit (an empty one when the cause lay outside the repository), since HQ builds a revision once; a failed Accept's repair words ask for a commit and handover or the person's own rerun (KL-DEPLOYLOG). A caller handing over a repair can pass
`expectedHead=` the full pushed commit. zcp refuses a different checkout head before it keeps or
writes the description. A branch the classic dev service does not hold is described at its pushed
head, read from the dev service's origin: one dev service moves between the Mate's Drafts, and
words need no working tree. `service=` a lease alias names its branch. With neither, the describe
addresses a copy — the named dev service's checkout, else the repository's one lease, else its one
classic dev service; two copies that could hold the words are a refusal asking for the lease or dev
service — and describes the change open on the branch that copy holds, never another open change
(`TestDescribeChange_ByBranch`). No copy is a refusal naming the step that makes one, except for a
setup change: the agent pushes its own tier edit from its shell (*A tier edit of the Mate's own*),
so no copy of zcp's holds it. A describe whose target or copy is refused (no repository resolved,
no copy holding the branch, a copy not read, a moved expected head) reads HQ's state. Where the Mate's
newest change on the branch named is its change in `group`, open or merged (HQ may land it on the
push, before the describe), the describe is answered without an error: the setup change needs no
hand-over, since HQ judges it on each push, nothing is written, no change is named, and the answer
asks for code work on that branch to be pushed under another name. So is one aimed at
`service=group` with no branch named while no pair carries that name, naming the setup change open,
or that none is; with a branch named, the branch alone decides.
A closed setup change, or newer work of a code repository on the branch, leaves the refusal
standing. An open-change refused the same way before it asks HQ (its target or the copy its words
describe) is answered so only where HQ's state names the Mate's open change in `group` on the
branch, or at `service=group` as above: a merged or closed one binds no branch, so the refusal
stands. Every other open asks HQ, whose `branch_in_other_repo` alone may say the setup change
holds the branch (*The agent's work*, the open's refusals)
(`TestHandover_HCSetupHandover_ASetupChangeTakesNoHandover`). A copy that
holds no branch, `main` or no commit is a refusal: it must hold the named branch and a commit; and
with no change open on its branch the Mate is told so and nothing is kept. The words replace what
was there; a `title=…` given with it retitles
the change in the same edit. The words are kept with the change in the ledger first, so none are
lost while HQ does not answer: they wait for the change they were written for. A describe holds its
change (`workflow.HoldHQChange`), never its pair, so a pass never forgets the change while a describe
writes onto it (`TestDescribeChange_WaitsWhileItsChangeIsHeld`). Words never reach a change they were not
written for: a change on record that merged or closed before they reached it is named to the Mate
and nothing is kept, and words kept for a change that is gone are dropped rather than inherited by
the next one. Describing never opens a change, and with none open there is nothing to describe yet.
HQ owns change standing and the available actions (`zeropsio/mate-hq:spec/protocol.md`,
“Change standing”). The Mate app presents those actions to the person. The describe result carries
HQ's standing and reports when the addressed Draft is ready. Its optional `draftUrls` gives the running Draft's confirmed temporary dev-server
addresses, which the Mate app shows on the change. Its `revision` is HQ's Draft revision of the
described head as HQ answered it, `{heads,text}`, which the Mate app offers Accept on in the reply's
head; open-change carries the same `revision` for the change it opened. The agent reports the rest by the change's
number, gives a Draft's address only when the person, or a Mate for someone, asks for the link (as work in
progress: a zerops.app address asks nobody to sign in, and it ends with the copy), and leaves change actions to the Mate app. Agent guidance
on Accept lives in the Mate reference atom reached with
`zerops_knowledge uri="zerops://atoms/develop-mate-accept"`.

**Tests.** zcp runs no repository tests: a repository's full tests run in its own CI on the change's mirrored pull request, whose checks HQ reads, tells the Mate and holds Merge on while one fails. The handover of a repository kept on GitHub says those tests have not run yet. zcp advertises `previews-handover` (GL-HANDOVER), which the Mate server reads as previews protocol 5.

A call sends the description once. The Mate reports HQ's typed refusal when it has one.
If the request may have reached HQ and the answer was lost, its outcome is unknown and the
description is kept for the commits it was written for.

**A change's pictures.** A description may show the Mate's kept pictures; none is required.
`describe-change` takes `shoot=[{path, caption, waitFor?}]`, at most 4, so a caller with no browser
(a crew's lead) names the pages and zcp takes the pictures: each `path` a page on the Draft's
address, starting with a single `/` (a query allowed), each `caption` one line of at most 200
characters without `]`. zcp opens each with its own browser (`zerops_browser`'s walk, a minute at
most per page) at the address of the addressed copy's first running dev server, the copy that serves
the Draft, keeps it as one of the Mate's pictures exactly as a screenshot the caller took, and
appends `![<caption>](shot-N)` to the description in the order asked, before HQ is asked anything;
the answer names each page's picture. A page that does not answer (the browser could not open it,
its document answered HTTP 4xx or 5xx, the supervisor's page answered instead of the app, or no
screenshot came) refuses the describe naming that path and why. Before each picture zcp waits for the
page's load and its in-frame images (10 s at most) and, with `waitFor` (one line of at most 200
characters), for that text on the page within 20 s, refusing the describe when it does not appear,
or as the page's own failure when it did not open or answered HTTP 4xx or 5xx;
the answer says per picture what was awaited, "the app's own content unchecked" without `waitFor`;
the document's status is read after the waits, so a page that went to an error page meanwhile refuses.
With no running dev server with an address, the first copy whose server with an address is starting
under a supervisor whose `ctl version` lists `wait` is waited for through `ctl wait` within a
minute (an older supervisor is sent no wait); the copy's lease, branch and head are then checked again
and its servers read again; only the server waited for is pictured, once it runs, and the answer says
how long zcp waited for it. A copy that
moved meanwhile, or a server still starting, refuses saying which. A copy serves the Draft when it
holds the Draft's branch, or when it is a classic dev service whose HEAD is the Draft's pushed head
with no uncommitted changes, whatever branch it is on. Any other copy, or one that runs no dev server
with an address, refuses saying no copy serves the Draft and names the pictures kept for it, those
already on the Draft among them. Either refusal names the copy asked and each other lease of the change, in its other repositories
too, whose dev server runs with an address (HC-SHOOT-ELSEWHERE).
Neither keeps nor writes the words. `shoot` is
for `describe-change` only; an open-change carrying it is refused. The pictures a description shows
are the screenshots `zerops_browser` and `shoot` take, and each is kept as one of the Mate's pictures
(`workflow.KeepPicture`, under the state dir) and named in the tool's result — `screenshot.picture`,
`shot-3`, an id never given twice, with how long it is kept (`screenshot.keptFor`). The bound is
time and bytes, not a count: a picture is kept for a week after it is taken
(`workflow.PictureKeepFor`) — a change's "before" is often taken hours, or a whole step, ahead of
its description —
while the store holds at most 256 MiB (`workflow.PictureStoreBytes`), past which the oldest go
first (counting the files on disk); the newest is always kept, and every one a kept description
names outlives both — a pair record that does not parse is skipped, and nothing is pruned while the
pairs' directory cannot be read. A picture already on a change outlives its file: its entry keeps the
address HQ serves it at while that change is a pair's current one (90 days at most), so a change made
a draft by a push is described again with the same picture; only another change needs the file, and
a refusal lists only the pictures the change being described can show. Reading the store writes
nothing. One store
per state dir, shared under its own lock by every zcp process of the Mate (its conversation,
helpers, subagents). A description shows one as `![what it shows](shot-3)`: `describe-change` sends each picture
it names to HQ as the change's attachment (`POST /api/mate/changes/:n/attachments`, the PNG as
the body, at most 20 MiB, once per change, the address remembered with the picture) and publishes it
as `<img alt width height src>` at `https://<HQ>/api/apps/<appId>/changes/<n>/attachments/<id>`,
which the client reads as the person — the width and height the picture's shape at 720 pixels wide
at most, so a reader reserves its box before the bytes arrive. Never a body with a broken picture: a
picture the Mate does not keep is refused before anything is written — the refusal names the
pictures it does keep and how long one is kept; one pruned while the words went on is refused the
same way and the words are not kept — and one HQ refuses for what it is (over 20 MiB, `413
too_large`, or no raster picture, `400 invalid` reason `not_raster`) writes nothing and drops the
words. Only those refusals are about the picture. HQ's word on the Mate's key (`401 key_refused`,
`403 key_without_project`, `key_too_wide`, `key_not_sensitive`, `not_a_mate`), a Zerops refusal or a project confirmed gone
is about its access, which can come back: nothing is written, the words and their pictures are kept
for the next describe, and the answer names that refusal. Any other refusal, and HQ refusing for
now, keeps them the same way. A picture's file kept only as another change's address is one the change being described
cannot show. `TestDescribeChange_Pictures`, `TestKeepBrowserPicture`,
`TestKeepPicture_*`, `TestDescribeChange_MissingPictureNamesWhatIsKept`, `TestPictureRefs`.

**A picture in the conversation.** The same `![what it shows](shot-3)` in the agent's answer shows the
picture in the conversation, and `zerops_browser` says so in a Mate (§2.0). The Mate server reads the
kept picture as zcp's store keeps it: the PNG file `<stateDir>/pictures/<id>.png`, the session's own
`.zcp/state/pictures` as §5.9's pages, so that path and format are this contract and the store's
layout changes only with it. An id the store no longer keeps has no file, and the server shows the
picture as unavailable. Additive both ways: an older Mate server shows every such picture as
unavailable, and an older zcp's words name only the description. `TestKeepPicture_PICFile_TheMateServerReadsItsFile`.

**A merge may come at any moment.** A change appears in
its Mate's conversation as soon as it opens, and the person may merge it while the agent still
works. A pass reads what became of each change zcp keeps from the Mate's own state and tells the
agent: merged, bring `main` up to date and cut the next work's branch from it, the leases on its
branch named for release; closed, what of it is on `main` by each repository's landing (none, or
the repositories a Merge or an outside merge landed before it closed, whose `main` is brought up to
date as a merged one's, each of them asked by the first pass that learns it and by `close-change`, and
commits a branch gained after its landed head named as not on `main`); and
of the others, once each, those no longer merging cleanly, with a merge of `origin/main`, never a
rebase; one only behind `main` asks nothing of the agent: a person updates an accepted change, and a
merge the agent handed over would undo their Accept. A pass never changes the checkout and never releases a lease. A
closing session outside a Mate hands over a change only while the ledger keeps an open one in a
repository whose stage it deployed into. In a Mate, the describe hands over the change instead.
Production guidance reads the Mate's changes from HQ; an unreadable HQ is
a visible unknown, with a manual ask again. The recipe's additive and scaling paths keep Core's
empty-change rule: nothing beyond `main` opens nothing.
`TestReconcileHQRepositories_TellsTheMateWhatBecameOfItsChange`,
`TestHQPass_LearnsAMergeWithoutChangingTheCheckout`,
`TestProductionKnowsMergedWorkThePairHoldsNoRecordOf`, `TestProductionGuidance_HQUnavailableIsUnknown`,
`TestGroupRecipe_OpensNothingMainAlreadyHas`, `TestGroupRecipeScaling_ProposesFromMainsHeadEveryTierFresh`.

**A Mate's production is its application's.** launch-production creates its own production project on a user-owned remote and stages
its own token; it has no case for a group's production, which the person adds from the projects page
and which runs what a release tag on the group repo lists. So in a Mate
(`runtime.Info.MateEnabled`), HQ answering or not, `handleLaunchProduction` refuses before scope,
state or any mutation, with the blocker `wired_mate_production_is_the_groups` and a next step that says what is
true of this Mate's own pairs — never "nothing open" read as "merged": every recorded change is first
read from the Mate's state HQ answers (§2.8), then one still open is named (even if its local
number was lost) as work excluded from a release. A merge HQ holds, the Mate's own change
merged or landed with another (`landedWith`, MB-49), points at the projects page, and no
change at all or one closed without merging, its work not on `main`, says the work goes to `main`
first, a branch of the agent's own pushed and merged; with HQ not answering or refusing the key, it
says so and that the answer is HQ's, to ask again once HQ answers. A container
that is not a Mate keeps the classic route. The `idle-launch-entry` atom, which offers the workflow, is
not served in a Mate (`mate: [outside]` on the envelope's `mate` key, §1.1). `hq_pair.go`;
`TestHandleLaunchProduction_AMateRefusesBeforeAnyStep`,
`TestLaunchProduction_AMateKeepingItsCodeInHQRefusesAndSaysWhatIsTrue`,
`TestIdleGuidance_IG1_MateBootstrappedDeployed_NoLaunchNoRouteMenu`. No zcp tool tags an HQ release; Core does so for the person.
Outside HQ, `action="release"` keeps tagging the pair's own checkout remote.

**An agent's release request in HQ.** `zerops_workflow action="release"` returns
`status="release-person-required"` when this container is a Mate, or the named pair has a
recorded HQ repository. This happens before service/bootstrap requirements, git-push prerequisites,
freshness checks, tag reads or tag writes; `releaseVersion` does not authorize an agent to tag HQ.
In a Mate, the result tells the agent to propose the release with `zerops_propose_release` (§2.11).
The person reviews and releases from that card, or releases in Mate directly.
Outside a Mate, the agent has neither `zerops_propose_release` nor `zerops_observe`.
It tells the person to release in Mate.
If production runs outside Mate, HQ offers no release. The agent explains that merged work reaches
production through the person's own deployment process.
For production in Mate, Core first creates the missing services that production's setup lists.
The agent checks the outcome as in §2.11. If HQ reports `production_effect_approval_required` or a preparation
problem named `approval`, the person approves the changes by releasing. Mate has no separate
approval for these changes. `ProdLaunches` is not evidence of production setup or
release readiness in HQ. The handoff conditionally points to _Add production_ when missing and _Merge_ for any
still-open changes the person wants included; a blocked review names its unmet requirements in Mate.
It never recommends launch-production or tag-consuming CI for HQ.
`TestHandleRelease_HQExplainsProductionWithoutLegacyPipelineAdvice` covers both missing and stale
legacy launch records. Nothing has been released by this tool.
Outside HQ the source-side release route verifies a clean tree and pushed HEAD. Pass `service`
without `releaseVersion` to receive `status="release-prompt"`, the full `head`, and the next `vX.Y.Z` suggestion.
Local mode considers checkout tags as well as remote tags when suggesting a version.
After the user confirms the version and commit, send both `releaseVersion` and `releaseCommit`.
The pushed HEAD must still match that commit. In local mode the user runs the tag commands.
The input schema keeps the HQ/outside-HQ distinction and call prerequisites concise; the release
results carry the full walkthrough when requested, rather than paying for it on every `tools/list`.
`TestHandleRelease_HQHandsOffBeforeLegacyPreflight`, `TestHandleRelease_AWiredPairHandsOff`, and
`TestHandleRelease_PromptSuggestsNextVersion` cover these routes.

**Variables.** An app has its service's own values by their names, with no entry in its zerops.yml.
zcp has it reference each Shared value it needs, though Zerops hands those to every service too.
The release review finds a missing value only through a reference, so the playbook has the agent ask
for a service's own values in each environment. Because `KEY: ${KEY}` reaches the app as the literal text, an entry is named
what the app reads and the value it references carries another name (`APP_KEY: ${APP_KEY_SECRET}`)
until Zerops resolves same-name references. `zerops_env set` takes `sensitive` (by the key's name
when left out) on both scopes and restarts only the runtime services whose deployed entries read
the key. With none, it says how an app gets the key, and names the runtimes that have it by its name. A deploy's preflight
fails a `${NAME}` nothing resolves. No tool output carries a sensitive value; the person's values
live in the Vault (§5.8).

### 10.11 Release and production in a Mate

HQ Core delivers each approved release to the application's production. Mate shows whether the
application has a production; an agent cannot infer its absence from `zerops_observe`. That tool
lists only environments with a Zerops project and keeps the required `projectId` observation wire.
A stage or production that Mate delivers to a Git repository is not listed there. The release
handoff directs the person to Mate to review and release; the agent never asks for a repository URL
or token. Mate's refusals of standalone `git-push-setup`, `build-integration`, `launch-production`
and source release remain unchanged (`docs/mate-contract.md` keeps the launch and credential contracts).

### Invariants

| ID    | Invariant                                                                                                                                                                                                                                                                                                                                                                                         |
| ----- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| MB-14 | zcp hands its key to no forge and no app container, and writes no workflow into a Mate's repositories in HQ (deploys from HQ are HQ's). zcp `workflow_build_integration_citoken_test.go`, `deploy_ssh_test.go`.                                                                                                                                             |
| MB-26 | A Mate's code reaches HQ by plain git on a branch of the agent's own, never a push of `main` and never a force; a stage deploy of a wired pair deploys and delivers nothing — no commit, change or push — a `strategy="git-push"` deploy from a pair wired to HQ, to any remote, refuses before git runs, and a wired pair's direct deploys are never redirected to a push; a pair's checkout is put on a `main` that descends from HQ's — or, against HQ's unwritten root, holds its own history as it is, that root never joined in — and two unrelated histories of code are never joined (the pair's own is kept on a branch); a group's stage and production build the stage half's setup — the one a deploy of the stage half recorded, else the one setup the pair's zerops.yaml declares beside the dev one, else its only setup — and a tier that would build a stage setup nothing names is withheld until one does, never given the dev setup; zcp writes no workflow file — Core deploys the application's environments from the repository's commits (`zeropsio/mate-hq:docs/architecture/development-and-delivery.md`). zcp `TestAWiredPairDeploysDirectlyAndIsNeverSentToPush`, `TestGitPushToHQ_RefusedForPlainGitOnABranch`, `TestGitPushFromAPairWiredToHQ_RefusedWhateverTheRemote`, `TestBuildBaseBranchCommand_DescendsFromMain`, `TestBaseBranchRefusalRemedy_TheNextAttemptWires`, `TestBuildGroupRecipe_GroupEnvironmentsBuildTheStageHalfsSetup`, `TestBuildGroupRecipe_StageSetup_ResolvedOrWithheld`, `TestComposeGroupRecipeInputs_JoinerWithoutStageSetup_BuildsTheYAMLsOtherSetup`. |
| MB-31 | In a Mate, HQ answering or not, launch-production refuses before it reads a scope or writes anything, and its next step names only a change the Mate's state says is still open; a merged one, or one that landed with another (MB-49), points at the projects page, and none, or one closed without merging, its work not on `main`, says the work goes to `main` first by a branch of the agent's own; with HQ not answering or refusing the key it says the answer is HQ's. A container that is not a Mate keeps its route. zcp `TestHandleLaunchProduction_AMateRefusesBeforeAnyStep` (the handler, Mate and not, linked and not: no SSH read, admin client, staged token or state file before the refusal), `TestLaunchProduction_AMateKeepingItsCodeInHQRefusesAndSaysWhatIsTrue` (the next step). |
| MB-33 | A Mate proposes only the recipe tiers `main` of the application's recipe repository in HQ lacks: a tier directory `main` has any file in is left whole, the group's first recipe lands whole, a top-level file `main` has is never proposed. The proposal is the Mate's own change in `group`, titled exactly "Set up the app's environments" with no description, its branch `main`'s tree with the missing files written over it, so it only adds; it moves forward only — a changed composition on its head, with `main` as a second parent once `main` moved — and one `main` has overtaken is brought to `main`'s tree and adds nothing. A group whose `main` has every tier gets no change opened, and the agent's `group-recipe` answers that `main` already carries every tier. Every `buildFromGit` is the pair's repository in HQ. zcp `TestMissing_ATierTheRepositoryHas_IsLeftWhole`, `TestGroupRecipe_ProposedAsTheMatesChange`, `TestGroupRecipe_ProposedOntoAnUnbornMain`, `TestGroupRecipeAtStart_ReopensNothingAPersonDeclined`, `TestGroupRecipe_ProposesOnlyWhatMainLacks`, `TestGroupRecipe_FollowsTheProjectOnTheSameChange`, `TestGroupRecipe_MainMovedUnderAnOpenProposal`, `TestGroupRecipe_AProposalMainOvertookAddsNothing`, `TestGroupRecipe_OpensNothingMainAlreadyHas`, `TestHandleGroupRecipe_Table`. Narrowed by MB-44: once `main` has every tier, a tier zcp wrote from this Mate and nobody changed since is proposed anew, on the same change title, when the Mate's project changes shape. |
| MB-34 | A Mate’s description of its change is the change’s body in HQ: open-change can take it in the same call; describe-change writes it to the change on the addressed copy’s branch and never opens a change. Words HQ has not confirmed are kept in the ledger with the commit they were written for in each repository of the change and sent only with those as `expectedHeads`; HQ refuses a moved head. Words are never put on a change they were not written for (one that merged or closed first is named to the Mate and nothing is kept; words kept for a change that is gone are dropped). The pictures it names are the Mate's own kept screenshots, attached to the change once each and published as `<img alt width height src>` at HQ's address; a picture not kept for that change is refused before anything is written, and one HQ will never take writes nothing and drops the words (HQ refusing for now keeps them). |
| MB-35 | A new Mate stands up from its application's AI Agent tier, read from HQ, in one call: every pair built from the application's repositories in HQ is read by zcp's naming, not its setups' names, adopted as the adopt route records it with the tier's setups, its checkout put on `main` of the repository the tier names (never one HQ would have to make), and deployed every dev half at once, the first call answering once they stand with the stages queued, and on the second call each stage from its dev half once what its build reads stands (with no reads, every stage above it by priority); a stage never called for stays `READY_TO_DEPLOY` — with nothing committed, pushed or proposed; the runtimes the browser is still importing are waited for, bounded; a refusal before anything is touched names the adopt route, a pair that fails stops alone with the model's next step and holds only the halves whose builds read it, which say what they waited for, and a second call skips what is done. Registered in a Mate only, and a Mate's AGENTS.md sends "Stand up development of the project." to it first, through the standup playbook. zcp `TestStandup_StandsUpEveryPairFromTheRecipe`, `TestStandupAfter_EveryDevHalfStartsAtOnce`, `TestStandupReads_FromTheRecipe`, `TestStandupReads_EveryRouteTheWriterCounts`, `TestStandup_ReturnsOnceDevelopmentIsUp`, `TestStandup_ASecondCallContinuesAndSkipsWhatIsDone`, `TestStandup_TheModelIsTheBackup`, `TestStandup_WaitsForTheRuntimesTheBrowserIsImporting`, `TestParseMateTier`, `TestParseMateTier_PairsOnlyRepositoriesOfThisApplication`, `TestParseRecipeImportShape_RolesFollowTheHostnameConvention`, `TestAdoptPair_RecordsWhatTheAdoptRouteRecords`, `TestServer_StandupToolGating`, `TestBuildAgentsMD_Container_StandUpRoutesToTheTool`. |
| MB-37 | A group recipe writes each search engine at no less than 2 GB `minRam` and 0.5 GB `minFreeRamGB` on every tier, each container dev pool at no less than its own minimum (`docs/spec-workflows.md` §8 DP-42) and each runtime that runs application code at no less than 0.5 GB `minRam`, an unread scale included, and never lowers a value; an unread scale of any other kind writes no block; `profileOverrides` and the free-memory buffer are carried; a scaling proposal is the Mate's change in the recipe repository in HQ, written over `main`, rewriting only that host's block in every tier naming it; it refuses a block it cannot splice safely, moves forward on the same change for the same host, brings a stale one to `main`'s tree when nothing differs, and is refused while the Mate's additive proposal is open there, which in turn leaves an open scaling proposal alone; the steer speaks only after a change that finished. |
| MB-38 | A Mate reads from its first turn, even on an empty project, that its code and changes live in its application's HQ, bootstrap comes first and ZCP wires the pair's repository once the service stands, Core deploys the application's environments, and the person is never asked for a GitHub or other repository, URL or token. The block is Mate-only; a plain container or local install reads none of it. zcp `TestBuildAgentsMD_Container_GitHostSaysWhereTheCodeLives`. |
| MB-39 | A person may merge an open HQ change while the agent works; a pass tells the agent what became of it — merged, bring `main` up to date in each of its repositories and cut the next branch from it; closed, what of it each repository's landing put on `main` — and never changes the checkout; work meant for a change merged or closed meanwhile starts from an up-to-date `main` (MB-53); outside a Mate, a closing session hands over only an open change in the deployed stage's repository; production guidance reads merged history from HQ, and a failed read stays unknown with a manual ask again (§10.10). zcp `TestReconcileHQRepositories_TellsTheMateWhatBecameOfItsChange`, `TestHQPass_LearnsAMergeWithoutChangingTheCheckout`, `TestProductionKnowsMergedWorkThePairHoldsNoRecordOf`, `TestProductionGuidance_HQUnavailableIsUnknown`, `TestHQPass_MergedChangeNamesItsLeasesAndStages`. |
| MB-40 | Mate's preview pane frames a Mate's dev and stage, never the application's production: a Mate's AGENTS.md names Mate's exact origins and the `'self'` list and points at the preview-pane playbook, which has dev and stage drop `X-Frame-Options` and widen the app's own `frame-ancestors` by Mate's origins through Mate's preview variant of the stage's setup, never that setup; the group recipe's AI Agent tier keeps the variant and every group environment builds the setup it extends; a setting naming Mate's address alone is no framing. The allowance names Mate's exact origins — the hosted client and the container's own subdomain — never a zerops.app wildcard, and a page that forbids framing on purpose is the person's to open up (§10.10). `TestBuildAgentsMD_Container_PreviewPaneFramesDevAndStage`, `TestBuildAgentsMD_Container_PreviewPaneNamesMatesExactOrigins`, `TestDetectFrom_SubdomainOrigin`, `TestWithoutMateFraming_ExactContainerOrigin`, `TestBuildGroupRecipe_PreviewVariant_GroupEnvironmentsBuildTheSetupItExtends`, `TestBuildGroupRecipe_PreviewVariant_PartsAreNamedByTheSetupTheyBuild`, `TestBuildGroupRecipe_PreviewVariant_ASettingNamingMateIsNoFraming`, `TestBuildGroupRecipe_PoolMonorepoPreviewVariants_StageAndProductionBuildTheBases`, `TestGroupSetup_GSUndeclared_WithholdsTiersUntilDeclared`, `TestNamesZeropsSubdomainAddress_ReferencesInLabels_Count`. |
| MB-41 | A Mate holds an open change per branch: open-change names its change by branch, or by a lease alias or pair (pairs sharing a repository are one), and accepts its description in the same call; a second branch opens its own change, the same branch is answered, a handed change is answered only for its branch, and past five open the refusal names them and keeps unrelated drafts separate (MB-53). zcp keeps each change in its ledger, one file per change, never on a pair, moving the pairs' older records in once. Open-change forgets, and says once, a kept change the state it read names settled (§10.10); an open whose answer was lost is answered by the Mate's state read again — the change open for the branch, or "unknown", never "Nothing was opened" (§10.10). |
| MB-42 | What zcp says of a Mate's several open changes: a merged one's note names the leases on its branch, for the agent to release; another's standing — conflicting, a draft, its branch on GitHub holding work Mate did not put there (§5.10 *Work pushed on GitHub onto a change's branch*), a person's push through HQ's Git onto its branch (§5.10 *A person's push through HQ's Git onto a change's branch*) — is said once, when it differs from what was told, with a merge of `origin/main`, never a rebase; a clash of an accepted change is repaired while HQ's next move (`next`) is its Mate's `merge-main`, as its conflict notice tells the Mate (kept by HQ when it finds the clash, nobody pressing anything), and commits on GitHub are taken in while HQ's next move is its Mate's `describe`: the agent merges `origin/main` in a new dev copy, pushes and hands it over, which builds again under the kept Accept, a clash in the recipe repository alone being zcp's repair for as long as its side carries that notice (`zeropsio/mate-hq:spec/changes.md`, _A failed build keeps the Accept_; `TestHQChangeStanding_CLAccepted_AClashIsRepairedAndHandedOver`); without that move the agent is told it clashes, to change nothing for it and to tell the person it waits for their review; what comes next on a change is decided once from HQ's standing and next move, so where, status, a pass and describe-change say one sentence (`TestChangeStep_HCOneStep_EveryAnswerSaysTheSame`), and the labels of an open change end in that next move and who makes it, worded in one table (`workflow.NextWords`, `TestNextWords_HCNext_NamesWhomHQNames`); and a step HQ waits on the agent for (a told clash, a failed Preview, commits on GitHub, a person's push), which a person may ask for in a turn that starts with a lease rather than develop, is also said on every read of the changes (status and each turn's where answer) while they stand; develop's start lists every open change the Mate's state names in the repository, recorded or not, a handed one labelled handed and each with its last update, and sends new work onto an open change or a branch of its own by MB-53; status shows one Changes line per repository, each change's standing read from the Mate's state (§2.8) (a merged one naming its leases to release), and no pair names a change; lease status names each group's change, and a lease on a merged change's branch says it merged — release it, or start new work from main — never "no change yet"; a lease release's result names each released branch's change the same way; the launch refusal and release handoff name each open change once, the handoff leaving out one the Mate's state, read once, names settled. AGENTS.md: one change per branch, and new work onto an open change or a new branch by *What one change holds* (MB-53); the dev-pool atom opens and describes a branch's change from a lease and covers parallel work — an independent piece opens its own change, subagents on one piece open none and the lead opens the change of their merged branch (§10.10). zcp `TestHQPass_MergedChangeNamesItsLeasesAndStages`, `TestHQChangeStanding_SaysOnlyWhatChanged`, `TestDevelopStart_ListsTheOpenChangesOnAnHQThatKeepsOnePerBranch`, `TestDevelopStart_ListsEveryOpenChangeOfTheMate_RecordedOrNot`, `TestStatus_OneBlockPerRepository`, `TestStatus_ChangesReadFresh_AsLastReadWhileHQIsDown`, `TestRenderStatus_ChangesBlockPerRepository`, `TestLeaseGroupChanges_NamesEachGroupsChange`, `TestLeaseStatus_MergedBranchSaysSo_NotNoChangeYet`, `TestLeaseRelease_ResultNamesTheReleasedBranchsChange`, `TestLaunchProduction_ListsEveryOpenChangeOnce`, `TestHandleRelease_NamesTheOpenChangesItLeavesOut`, `TestHandleRelease_LeavesOutTheChangesHQSaysSettled`, `TestBuildAgentsMD_Container_GitHostOneChangePerBranch`, `TestDevelopDevPoolAtom_OpensTheBranchsChangeFromALease`. |
| MB-46 | How a Mate keeps its open changes few. AGENTS.md, and for the rest the hq-git playbook it points at: new work starts from an up-to-date `main`, never from another open draft, and `main` is merged into an open draft only when it no longer merges cleanly (its repair is the Mate's, MB-42), a push that leaves it a draft until described again; no change opens only to record another's merge or to update a plan, roadmap or log, which goes into the change doing the work or the next one that has work in it; a file every change appends to makes each open change conflict once another merges, so each change gets an entry of its own. The develop start of a pair wired to HQ: work *What one change holds* (MB-53) adds to the open change also spares a branch switch on the dev service, since its `/var/www` is what its dev server runs and what deploys read, so another branch checked out there changes what runs; another open change's branch — merging `main` in — is updated in a worktree the dev service holds below `/tmp/wt-<branch>` (`zcp git <host> worktree add --detach /tmp/wt-<branch> origin/<branch>`, merged and pushed with `-C /tmp/wt-<branch>`, then `worktree remove`) — it shares the checkout's origin, and every git command runs in the dev service through `zcp git` (§6.8), never on the mount; `/tmp/wt-` is a namespace no older session's zcp-side `/tmp/<branch>` worktree takes — then pushed and removed. That worktree is no second served checkout: no dev server runs it, no deploy reads it, and it outlives no push, so it leaves §6.3's isolation unit as it is: a dev service's work stays on the one checkout it serves. zcp `TestBuildAgentsMD_Container_GitHostOneChangePerBranch`, `TestDevelopGitPushStartFromRemoteAtom_WiredPairRunsGitInItsDevService`. |
| MB-47 | A change HQ moved itself (mate-hq: right after a squash, HQ brings `main` into each open change built on the squashed change's branch by one merge commit authored `Core <core@hq.invalid>`, a fast-forward that keeps a described change described) carries `corePush` `{ at, from, head, landed, squash }` in the Mate's state, optional: absent on a change HQ never moved. While `corePush.head` is the change's head, the pass says once, through the `told` ledger (MB-42) and before any other standing, "HQ brought main into #N after #L merged: fetch and fast-forward `<branch>` before your next push", with `zcp git <host> fetch origin && zcp git <host> merge --ff-only origin/<branch>` where the branch is checked out in the repository's dev service (its checkout or its `/tmp/wt-<branch>` worktree there) or over ssh in each lease of it; lease status names it for the group's change, read now or as last told; a lease sync refused as non-fast-forward names it as the cause, the Mate's state read once for that refusal. zcp never reads the agent's checkouts for it, so it is said once even where the branch was fast-forwarded already (§10.10). zcp `TestHQChangeStanding_CorePushAtHead_SaidOnce`, `TestHQPass_CorePushAtHead_ToldOnce`, `TestLeaseGroupChanges_CorePushAtHead_SaysItInEachLease`, `TestLeaseSyncRefusal_AfterHQsPush_NamesTheCause`. |
| MB-48 | A repository HQ mirrors to GitHub through the organisation's app is never synced by hand. The hq-git playbook says HQ pushes `main` there itself and a merged change reaches GitHub as its pull request. When a repository's remote becomes the app's (`GET /api/apps/:appId/repos`, `via: "app"`), the repository pass uses the told record to announce the GitHub repository once, say that HQ alone pushes there, and ask the agent to drop notes to push to GitHub or sync it. The pass offers the realignment command once per `divergedSince`. A notice that withholds the command repeats on subsequent passes until the command can be given. The realignment change starts at GitHub's tip, fetched by its address with a read token, and merges in HQ's `main`. Its branch is pushed to HQ, and HQ squash-merges the pull request on GitHub when it is merged in Mate (§5.10). zcp `TestHQPass_GitHubMirror_SaidOnceWhenHQMirrorsTheRepository`, `TestHQPass_GitHubMirror_DivergenceSaidOnceWithTheRealignment`, `TestTellMirror_DGRealign_OffersTheCommandWhenTheCopyFrees`, `TestClient_AppRepos_ReadsEachRepositorysRemote`, `TestClient_AppRepos_ReadsEveryPage`. |
| MB-49 | A change HQ closed because another change's landing carried every commit of it is on `main`, never "closed without merging" (mate-hq: a change built on it merged first, so that squash holds its work; HQ closes it and names the carrier). It carries `landedWith`, the carrier's number in the same repository, in the Mate's state (§2.8), optional: absent on every other change, read only on a `closed` change, whose `mergedSha` and `landedHead` are null. Every reader that asks whether a change's work reached `main` takes it as it takes a merged one: the pass says once "change #N was merged as part of #M", all of its work on `main` through #M's merge, nothing lost and nothing to do again, with the merged note's next steps — `main` brought up to date and the next work's branch cut from it, the leases still on its branch — and forgets it; status, lease status and a lease release's result say "merged as part of #M" where they say "merged", with the same release-or-start-from-`main` words, never "no change yet"; the launch refusal points at the projects page (MB-31); a recipe proposal that landed with another change is no decline, and one landing after a closed proposal reopens the question as a merge does (§10.10). Only the check that an earlier merge superseded a closed recipe proposal reads `mergedSha`, so a change that landed with another, having none, is not among those merges. |
| MB-50 | HQ alone pushes to GitHub (§5.10 *HQ alone pushes to GitHub*, §6.8 *Tokens and access*): every wired pair's checkout's `origin` is its repository in HQ whichever way the person keeps the code, and a checkout an older zcp pointed at GitHub is moved back by the pass — the Mate's start or develop's — and the next develop start says once, from the move kept on the pair's record, as the hq-git playbook does, that a branch the container pushed to GitHub itself is continued under its name; asked to continue in a branch X GitHub holds, the agent fetches GitHub's X by its address with the read token, works on its tip, pushes it to `origin` as X and opens its change with `branch=X`, never copying its files into a new branch, and for GitHub's default branch or one its rules keep for pull requests (HQ's `protected_ref`, `branch_protected`) says why and offers a new change cut from its tip (§5.10 *Continue in the person's branch*); zcp asks HQ for a GitHub token with `access=read` alone, from a relayed `zcp git` call and `zcp hq git-credential` alike, never `write` or `workflows` and never with no `access`; a `zcp git` push whose git asks for a GitHub repository is refused in zcp's words, no token asked, naming the push to `origin` only for the repository HQ mirrors the pair's code to; the realignment reads GitHub's default branch by its address with that read token and pushes to HQ. zcp `TestHQPairOriginTarget_EveryWayTheCodeIsKept_IsItsRepositoryInHQ`, `TestRepositoryPass_ACheckoutPointedAtGitHubMovesToHQ`, `TestMateStart_MovesACheckoutOffGitHub_DevelopStartTellsItOnce`, `TestBrokeredGit_Relay_PushToGitHub_RefusedWithoutAskingHQ`, `TestBrokeredGit_Relay_PushToAGitHubRepositoryHQDoesNotMirror_ToldNoPushToOrigin`, `TestBrokeredGit_Relay_Realignment_GitHubsTipReadByAddress_PushedToHQ`, `TestAnswerGit_GitHubRepository_AsksHQForAReadToken`, `TestDivergedWords_InALease_GitHubIsFetchedThroughZcpGit`. |
| MB-51 | For restricted merges and releases, see §10.10 *An application that limits who merges*. |
| MB-52 | The Mate app presents the person's actions from HQ's change standing. The zcp handover reports the Draft's readiness and where it runs. See §10.10. |
| MB-53 | A change holds work as defined in §10.10 *What one change holds*. |
| MB-54 | A Mate names its application's front door only at the agent's word (`group-recipe frontDoor=`): `front-door.yaml` on the recipe repository's `main` naming a runtime its Stage or Small Production tier carries and opens to the internet, proposed over `main` as the Mate's one recipe change, a person's other lines and comments kept and a hostname over several lines never rewritten; what `main` names is HQ's `frontDoor` in the Mate state, never zcp's reading of the file; zcp writes none unasked and infers none, and a pass whose group tiers open several runtimes to the internet while HQ reads none of them as the front door tells the agent alone the call, never to ask the person unprompted (asked from Places, it asks them which part and names it), except while the Mate's own front door proposal is open and once a person turned it down, while every runtime public now was public then. zcp `TestDecideFrontDoor_RPDoorFile_TheFileNamesThePartAsTheTiersDo`, `TestDecideFrontDoor_RPDoorRefuse_AHostNoGroupTierRuns`, `TestDecideFrontDoor_RPDoorPrivate_APartTheTiersOpenToNobody`, `TestFrontDoorFile_RPDoorLines_AHostnameOverSeveralLinesIsNeverRewritten`, `TestRecipeFrontDoorDeclined_RPDoorDecline_ATurnedDownFrontDoorIsNotRaisedAgain`, `TestDecideFrontDoor_RPDoorNamed_AFrontDoorMainNamesProposesNothing`, `TestFrontDoorFile_RPDoorKeep_KeepsThePersonsLines`, `TestFrontDoorSteerLine_RPDoorSteer_SeveralPublicPartsAndNoFrontDoorTellTheAgent`; over real git `TestGroupRecipeFrontDoor_RPDoorPropose_ProposesTheFileOverMain`, `TestGroupRecipeFrontDoor_RPDoorRefused_RefusesAHostNoGroupTierCarries`, `TestGroupRecipeFrontDoor_RPDoorAlready_AlreadyNamedProposesNothing`, `TestGroupRecipePass_RPDoorPass_SeveralPublicPartsNoFrontDoorTellsTheAgent`, `TestGroupRecipePass_RPDoorOpen_NoSteerWhileItsProposalIsOpen`, `TestGroupRecipePass_RPDoorDeclined_NoSteerOnceAPersonTurnedItDown`, `TestGroupRecipePass_RPDoorAgain_ANewPublicPartTellsTheAgentAgain`, `TestGroupRecipePass_RPDoorNarrowed_APartMadePrivateKeepsTheNo`. |
| MB-43 | A Mate closes its own open change by branch, or a lease of it, never inferred: closed without merging in HQ, its branch and leases kept, forgotten by zcp; another Mate's is never asked for; when HQ refuses the close, the answer links to the change's review (§10.10). zcp `TestCloseChange_OwnByBranch`, `TestCloseChange_NamesItsBranch`, `TestClient_CloseChange_PostsTheCloseOfTheMatesOwnChange`, `TestWorkflowTool_CloseChangeReachesItsHandler`. |
| MB-44 | A Mate's recipe describes its project as it is: the AI Agent tier gives each part its dev pool (swarm@1, `minContainers: 0`, its live maximum and scale, `sshIsolation` as written, no build, no setup, no credential) and its stage, and a dev-service pair whose repository's `main` in HQ holds the pool setup of every one of its parts a pool per stage (the dev service's vertical scale, the template's maximum 3, `sshIsolation` admitting the composing zcp service) while the composing Mate keeps its dev service — an application whose `main` holds no pool setup keeps its dev services; every runtime of every tier is typed, scaled and reached from its own part (its stage as it runs, else its setup's `run.base`) and named after it (`apistage` → `api`); a Mate's own dev tooling stays on the AI Agent tier; a pair's zerops.yaml is read from main of its repository in HQ when the mount has none. A tier zcp wrote from this Mate and nobody changed since (its mark intact and this Mate's, or only Core's squashes of this Mate's recipe proposals in its history) is proposed anew when its shape changes, and HQ lands it by itself unless its merge would change an environment made from a tier; one a person or another Mate wrote or changed never is; one of the same shape stays, and so does one whose header an older zcp worded otherwise. A recipe that cannot be proposed is a required step on the bootstrap response, a develop start and status, tried again on every pass. What serves the Mate itself — a runtime, a utility or a stage of a pair, the person marked (`mateOnly`) or, where they said nothing, wired to the address of a service of its own project no group environment runs (a dev half, its own infrastructure, a utility so wired; never another part's stage), a volume only such a runtime can be using — stays on the AI Agent tier, and one the person cleared is carried everywhere; a recipe change whose branch holds a commit zcp did not write is the Mate's or a person's, and zcp pushes nothing onto it (`TestBuildGroupRecipe_MateOwnServices_OnlyInTheAIAgentTier`, `TestBuildGroupRecipe_MateWiredStage_OnlyInTheAIAgentTier`, `TestBuildGroupRecipe_StageWiring_DecidesItsTiers`, `TestBuildGroupRecipe_MateWiring_OnlyAnAddressNoGroupEnvironmentRuns`, `TestBuildGroupRecipe_PersonsMateOnlyChoice_WinsOverZcpsRules`, `TestGroupRecipe_TheMateOnlyChoice_IsKeptAndEveryPassHonoursIt`, `TestGroupRecipe_AChangeSomeoneElseEdited_IsNeverPushedOver`, `TestGroupRecipe_PushesOnlyWhenItsCompositionChanged`). zcp `TestBuildGroupRecipe_PoolKeyedMonorepo_PoolAndStagePerPart`, `TestBuildGroupRecipe_Polyglot_EachRuntimeFromItsOwnPart`, `TestBuildGroupRecipe_DevOnlyUtilities_OnlyInTheAIAgentTier`, `TestGroupRecipe_ItsOwnTiersFromBeforeAPoolMigration_ProposedAnew`, `TestGroupRecipe_ATierAPersonOrAnotherMateWrote_IsNeverProposedOver`, `TestGroupRecipe_ItsOwnTiersWithTheSameShape_StayAsTheyAre`, `TestGroupRecipe_ItsOwnTiersUnderAnOlderHeader_StayItsOwnAndAsTheyAre`, `TestGroupRecipe_RPUncomposed_RequiredUntilItComposes`. |
| MB-45 | A Mate's recipe follows a service change: after an import, a delete, a variable set, deleted or put in the vault as the organization's AI key, a pool migration's retire, or a deploy that reaches a stage — each answered without an error — and after any deploy or workflow call that moved zcp's records of the pairs, the recipe pass runs again off the call's path, once the calls have been quiet for 30 s (3 min at most from a burst's first), one pass per burst and one more for a call during a pass; it reopens no proposal a person closed unmerged, updates the Mate's one open recipe change, pushes nothing over an unchanged project and opens nothing over a main that carries the composition; a tier proposed anew is pushed again only for a new shape; its line goes to the log once and never into a tool's answer; a scale and public access ask for none. zcp `TestRecipeFollower_AfterACall_FollowsWhatTheRecipeReads`, `TestRecipeFollower_ABurst_IsOnePass`, `TestRecipeFollower_ACallDuringAPass_IsOneMorePass`, `TestRecipeFollower_ServerStopped_RunsNoPass`, `TestRecipeFollower_AnOutcome_SaidOnce`, `TestNewRecipeFollower_OutsideAMate_FollowsNothing`, `TestGroupRecipeFollow_ReopensNothingAPersonDeclined`, `TestGroupRecipeFollow_TheMatesOneChange`, `TestGroupRecipeFollow_MainCarriesTheRecipe_OpensAndPushesNothing`, `TestGroupRecipe_ATierProposedAnew_IsRewrittenOnlyForItsShape`, `TestBuildGroupRecipe_AnyInputOrder_SameBytes`, `TestFollowRecipe_ToolCall_ToldAsItStartsAndOnceItAnswered`, `TestNew_RecipeFollower_OnlyInAMate`. |

