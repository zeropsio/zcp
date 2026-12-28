# What zcp remembers of its leases

Each sentence names one test in this package. DP-2 defines what a record's lease allows (docs/spec-workflows.md §8).

## Active leases

- LE-SAME — A record an earlier zcp wrote reads whole, and written again it is the same file, byte for byte. Breaks: after an update the older zcp still running loses a lease it holds, or the new one forgets what the old one took.
- LE-OLDER — A record without the later fields reads as the lease it is, and a field no zcp writes any more is ignored. Breaks: an update strands every container taken before it.
- LE-UNREAD — A record that is no JSON, names another lease than its file, or cannot be read is told as unread with its file, never as missing and never as a lease; who needs every record gets none then. Breaks: the only copy of a lease is dropped as if there were none, or zcp acts on another lease than it was asked about.
- LE-CARD — What a record tells an answer never holds its secret; a start HQ refused is not told, and an unread record tells of no lease. Breaks: a lease's secret reaches a conversation.
- LE-OWN — A hold reads, writes and removes the record of its own alias only, and none once released. Breaks: a write under one lease's lock lands over another's record.
- LE-TWO — Two processes that change one record one after another lose no change. Breaks: two agents' zcp write over each other, and a task or a take-over is gone.

## Lease locks and reservation intents

- KY-NAMES — Pool keys, groups, HQ opens and installs each exclude a second holder of their own lock on Unix. Breaks: two versions reserve or install the same copy at once, or a sweep replays a live reservation.
- KY-ORDER — Acquires take pools in order and release every earlier key on failure. A release takes each lock once across spellings of a repository. Breaks: overlapping calls wait on each other or themselves.
- KY-EMPTY — An acquire needs a state folder even for an empty list. An empty release or a group without a key creates nothing. Breaks: an acquire can proceed without a shared folder or an empty release fails on a read-only folder.
- KY-BYTES — A reservation keeps its secret in a private file that another version can read byte for byte after the writer exits. Breaks: a sweep cannot recover the unrecorded lease.
- KY-READ — A sweep finds readable intents of the pool in filename order and rechecks the listed file under its key lock. Breaks: a reservation gets replayed after its writer finished or a different reservation loses its key.

## Ended leases, branch placements and pool token scopes

- EH-BYTES — Two leases that ended under one alias keep separate records in the exact format an older zcp reads. Breaks: a second release erases the first lease's explanation.
- EH-LIST — History reads every readable end newest first, whatever its age or file name, except names starting with a dot. Breaks: a killed writer leaves a second end, or an older end disappears before pruning.
- EH-PRUNE — Even after a failed write, pruning checks all aliases newest first and removes expired records by their recorded alias and time. Breaks: old leases accumulate or a differently named file is deleted.
- EH-EDIT — If the edit accepts a notice, a failed rewrite still lets the caller deliver it. Breaks: a conversation hears nothing about the lease it lost.
- EH-HOLD — A later edit waits for the drop's record lock and reads the matching acquisition under it. Breaks: the reason for release or a conversation's notice is lost.
- EH-BRANCH — Each application, repository and branch keeps its own placement byte for byte until its change opens. Breaks: opening a released branch loses its base or takes another branch's combination.
- EH-UNREAD — A missing placement leaves the branch free to open, but an unreadable placement stops it. Breaks: a change opens on the wrong base.
- EH-SCOPE — A pool's token scope keeps the recorded host and port in a private file outside the active lease list. Breaks: zcp forgets the binding or a scope blocks every lease lookup.
- EH-UNBOUND — A missing or unreadable scope gives the checkout no recorded host, even if part of the record decodes. Breaks: a partial record selects the host that receives the token.
