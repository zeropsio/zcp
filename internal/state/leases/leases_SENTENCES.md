# What zcp remembers of its leases

One line per sentence; its `Test*` is in `leases_test.go`, LE-TWO's in `leases_process_test.go`. What a record's lease allows is DP-2's (docs/spec-workflows.md §8).

- LE-SAME — A record an earlier zcp wrote reads whole, and written again it is the same file, byte for byte. Breaks: after an update the older zcp still running loses a lease it holds, or the new one forgets what the old one took.
- LE-OLDER — A record without the later fields reads as the lease it is, and a field no zcp writes any more is ignored. Breaks: an update strands every container taken before it.
- LE-UNREAD — A record that is no JSON, names another lease than its file, or cannot be read is told as unread with its file, never as missing and never as a lease; who needs every record gets none then. Breaks: the only copy of a lease is dropped as if there were none, or zcp acts on another lease than it was asked about.
- LE-CARD — What a record tells an answer never holds its secret; a start HQ refused is not told, and an unread record tells of no lease. Breaks: a lease's secret reaches a conversation.
- LE-OWN — A hold reads, writes and removes the record of its own alias only, and none once released. Breaks: a write under one lease's lock lands over another's record.
- LE-TWO — Two processes that change one record one after another lose no change. Breaks: two agents' zcp write over each other, and a task or a take-over is gone.
