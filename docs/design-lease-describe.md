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
| Bearer of a pool's orchestrator | The pool's own `API_TOKEN` (platform), read by zcp as the reference `<pool>_LEASE_TOKEN=${<pool>_API_TOKEN}` on its own service; a Mate reads the live env alone (`internal/ops/lease.go` readPoolBearer, liveBearer) | Written by the import that creates the pool and by zcp's start in a Mate (`internal/ops/lease_bearer.go` WritePoolBearerReference); resolves by its write's process end; spec-workflows.md DP-3 | None: no reader waits | A pool never deployed: "has no image yet"; a pool made another way has its reference after zcp's next start |
| Reservation and ownership | The orchestrator (DP-2): a renew with the record's lease decides whose a container is | The orchestrator's answer, within the read budget | Records under per-alias and per-group flocks; a lost lease is dropped only while it is still the record's own; restart re-renders aliases and remounts what the orchestrator vouches for | `held`, `unverified`, `lost` with why |
| Group and HQ placement | Stored on the lease record as `hq` (app, repo), derived at acquire from the HQ address read then (`internal/ops/lease_group.go` leaseAcquireGroup); spec-workflows.md DP-3a | None: a Mate with no HQ address refuses the acquire; older records were placed once by the release (`ops.MigrateLeasePlacement`) | None | "This Mate is not linked to HQ yet, so no lease is taken"; a lease of another repository is "outside this Mate's HQ" |
| End of a copy | HQ's terminal state; the `change-ended` event wakes the preview pass, and every acquire settles first (DP-34) | The event | Unsaved work keeps the copy until the next state change | The copy goes with the change |
| Describe: target and change | HQ's Mate state, read once per call (`internal/tools/hq_change_description.go` describeChange) | HQ's answer within its call bound | A pass learning landings holds the change for milliseconds; describe waits for the pass's release, and answers at once when another describe or close holds it (`internal/workflow/hq_change_hold.go` HoldHQChange) | The holder named at once, or the describe's own answer after the pass |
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

## Size

The lease path is about 19,000 lines in `internal/ops` and the describe path about 18,000 in
`internal/tools`. Design 1 deletes parts rather than add guards; it lands as one refactoring with its plan
(engineering rules §3).