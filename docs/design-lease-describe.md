# Lease and describe-change: foundations and proposed designs

Design note: proposals for a maintainer's decision, not contracts. Each section is deleted when its
design lands in its owning spec, or is turned down. It judges the path from a pool lease to a described Draft against the engineering rules
(`zeropsio/mate:docs/engineering-rules.md`): one owner per fact, events over loops, end-to-end, one way.
It names each defect by mechanism and code, and proposes one design per defect class, ranked. Each
design changes its owning spec first (`docs/spec-workflows.md` DP rows,
`docs/spec-mate.md`, HQ's `spec/changes.md`).

## The path as it is

| Step | Who owns the fact | What ends a wait | Failure, crash, restart, main moving | What the person sees |
|---|---|---|---|---|
| Bearer of a pool's orchestrator | The pool's own `API_TOKEN` (platform). zcp reads it three ways: the live env file as `<pool>_API_TOKEN` or `<pool>_LEASE_TOKEN`, then the pool's env over the API, which a Mate's token reads masked (`internal/ops/lease.go` readPoolBearer, liveBearer) | Acquire and stand-up write the reference `<pool>_LEASE_TOKEN=${<pool>_API_TOKEN}` on zcp's service and poll the live env each second for up to 60 s (`internal/ops/lease_bearer.go` EnsureBearer, awaitBearer) | Every other reader (status, limits, warm, sleep, ownership: `orchestratorFor`) only refuses; an undeployed pool cannot resolve the reference until its first deploy | "Cannot reach pool …: API_TOKEN is masked for this zcp's API token" |
| Reservation and ownership | The orchestrator (DP-2): a renew with the record's lease decides whose a container is | The orchestrator's answer, within the read budget | Records under per-alias and per-group flocks; a lost lease is dropped only while it is still the record's own; restart re-renders aliases and remounts what the orchestrator vouches for | `held`, `unverified`, `lost` with why |
| Group and HQ placement | Stored on the lease record as `hq` (app, repo), derived at acquire from the HQ address read then (`internal/ops/lease_group.go` leaseAcquireGroup, `rec.HQ = placement`) | None: placement happens once, or later by backfill | An acquire while zcp names no HQ address records no placement; the record is placed at the next zcp start (2 s bound) or wiring pass (`internal/tools/hq_wiring.go` PlaceOlderLeasesAtStart, reconcileHQPairs) | "The lease … has no recorded HQ repository, so it has no change to describe here" (`internal/tools/hq_change_target.go`) |
| End of a copy | HQ's terminal state; the `change-ended` event wakes the preview pass, and every acquire settles first (DP-34) | The event | Unsaved work keeps the copy until the next state change | The copy goes with the change |
| Describe: target and change | HQ's Mate state, read once per call (`internal/tools/hq_change_description.go` describeChange) | HQ's answer within its call bound | A pass learning landings holds the change; describe waits for it up to 2 min, then refuses (`internal/tools/hq_change_hold.go` hqChangeHoldWait) | Nothing during the hold; then "another step held it" |
| Describe: hand-over check | zcp. A revision that changes a stage definition is built by the Preview build's run into the change's own previews before HQ hears anything (`internal/tools/review_build_check.go` checkDraftStages). HQ is not told: "the run reports to nobody" | The call polls an answer file each second for 3 min (`internal/tools/stage_check_owner.go` awaitCheckAnswer, joinCheck); the check runs on in a detached `zcp describe-check` for up to 45 min | Main and heads are read once at the start (`previewMain`, `describedHeads`); a main move or a restack during the check is not followed; a moved head is refused `head_moved` only when the description is written after the build | The Mate's card shows the check's part and step from zcp's status file (Mate's check relay); Accept stays inert until the description lands |

What holds well: lease ownership (DP-2) has one owner and every write is conditioned on it; a group is
derived, never stored (DP-17); copies end on HQ's event (DP-34). The defects sit where a fact is
copied or a verdict is computed outside its owner.

## Defects, ranked

### 1. The hand-over check is a second, hidden owner of "does this revision build on its stage"

Mechanism. HQ owns Preview builds: their queue, rows, verdict and the readiness Accept reads. The
hand-over check runs the same build in zcp before the description is written
(`internal/tools/review_build_check.go:61` checkDraftStages, built from `previewRunOf`), keeps its
verdict only in zcp's status file, and pins it to the main and heads it read at the start
(`review_build_check.go:85`, `hq_change_description.go:567` describedHeads). So:

- main moving during the 3-45 min check leaves a pass that holds for the old main; Accept on the new main
  builds again (adoption needs the same head and main), and a conflict with the new main shows only at
  Accept;
- a head that moves meanwhile (a restack of a stacked Draft, a push) is refused `head_moved` after the
  whole build, and the describe starts over;
- the result travels to the person over a chain of its own: request file, detached process
  (`stage_check_owner.go:120` startStageCheck), answer file polled each second
  (`stage_check_owner.go:248` awaitCheckAnswer, `:327` joinCheck), the status file's checks section, and
  the Mate's relay that turns it into card progress and a wake. Each link is a place to fail: the
  in-call goroutine died with the agent's turn before the check got its own process; a preview Zerops did
  not list yet ended a check as unfinished in about 1 s, which a test Mate's status file still shows.

Observed: the call ran 18-20 min with a tool row as the only sign, and a stage-check failure did not
reach the card. Since the detached owner and the card relay, a test Mate's status file shows each
check's parts, outcome, the log's last lines and `told`.

Design (rank 1). HQ owns the check as it owns every Preview build. describe-change writes the
description at its head at once. HQ answers whether the revision changes a stage definition
(`ops.StageDefinitionChanged` becomes HQ's computation at the head merged onto main, from the tree it
holds) and, when it does, queues a Preview build of origin `describe` for that head; readiness is
"described, and no stage change or that build passed at this head and main". The Mate runs it through
the existing preview pass, which HQ's event already wakes; the card draws the build row from HQ's
snapshot; a main move or restack is HQ's event, so HQ decides there whether the passing build still
holds, by the rule Accept uses. Deleted: the hand-over check, `zcp describe-check`, the request and answer
files and their polls, the checks section of the status file and its relay, `describeCheckWait`, the
describe's preview hold. Cost at 10,000 Mates: one build per stage-changing revision, as now, minus a
process and a second build after every main move.

### 2. HQ placement is a copy kept alive by backfill

Mechanism. The lease's HQ application and repository are derivable from its clone URL and the HQ
address, but they are stored on the record (`internal/ops/lease.go` leaseRecord.HQ) because the address
may change later. An acquire run while zcp names no HQ address stores none
(`lease_group.go:222`, reproduced: same acquire, address empty, record has no placement), and the
record stays unplaced until `BackfillLeaseRepositories` (`internal/ops/lease_lookup.go:62`) runs at the
next start or wiring pass. Until then open, describe and build refuse the copy, and a placed record moves
groups under two locks (`placeLease`). Backfill at start and in every pass is compatibility code: records
written before placement existed needed it once.

Observed: Drafts described fine, then after a zcp update every describe and build of two copies was
refused "no recorded HQ repository", until the next release added backfill at start.

Design (rank 2). Refuse at the door and place once. In a Mate, an acquire of a repository whose HQ
address zcp cannot name is refused ("this Mate is not linked to HQ yet"), so every Mate record is placed
when written; a repository outside HQ is named as such in the refusal instead of "no recorded HQ
repository". Records still unplaced are placed once by the release that carries this (zcp's own store,
migrated by its release), and `BackfillLeaseRepositories`, `PlaceOlderLeasesAtStart` and the pass's
second call are deleted.

### 3. The pool bearer has three sources and its writer runs only on acquire

Mechanism. The reference that makes the bearer readable is written only by acquire and stand-up
(`lease_bearer.go:64` EnsureBearer; `lease_group.go:684` acquireBearers;
`internal/tools/standup_pooled.go`). Status, limits, warm, sleep and ownership reach the orchestrator
through `orchestratorFor` (`lease.go:462`), which only reads; with no reference written yet, they
fall to the env API, which a Mate's token reads masked, and refuse. Reproduced: a pool with a masked
`API_TOKEN` and no live reference refuses the read path with "API_TOKEN is masked for this zcp's API
token". In a Mate the env API fallback cannot succeed, since the Mate's token reads `API_TOKEN` masked; outside a Mate (a local zcp, a zcp container whose token has full access) it is the working path. The writer then polls the
live env file each second for 60 s (`lease_bearer.go:211` awaitBearer).

Observed: an acquire refused with the masked message, before the writer existed; the agent's own
workaround stayed an unresolved reference. The words have not been seen since, but every read path
keeps the gap.

Design (rank 3), for Mates (`runtime.Info.MateEnabled`). The reference is born with the pool. The step
that creates a Mate's pool (stand-up, the pool template, import) writes
`<pool>_LEASE_TOKEN=${<pool>_API_TOKEN}` on zcp's service in the same platform process, and the release
writes it once for the Mates' existing pools. In a Mate every reader reads the live env alone; there the
env API fallback, the masked reason, the bearer lock and EnsureBearer go. Outside a Mate the bearer stays
the pool's own `API_TOKEN`, read as today. Whether the live env file
carries the resolved value once that process ends is a platform fact to verify live before building;
if it does, the 60 s poll goes too, and if it does not, its wait stays with the bound and miss named.

### 4. Describe waits silently on its own hold

Mechanism. A describe waits up to 2 min for the change while a pass learning landings holds it
(`hq_change_hold.go:25`), with no word, then refuses. A main move starts such a pass.

Design (rank 4). The hold is the pass's own, so a describe that meets it answers at once that the
change is being updated and that the Mate is woken when the pass ends (the pass's end is the event),
instead of waiting.

## Size

The lease path is about 19,000 lines in `internal/ops` and the describe path about 18,000 in
`internal/tools`. Designs 1 and 3 delete parts rather than add guards; each lands as one refactoring with
its plan (engineering rules §3).
