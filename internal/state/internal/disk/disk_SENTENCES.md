# How a record lies on disk

One line per sentence; its `Test*` is in `disk_test.go`, DK-CUT's, DK-FULL's and DK-DEAD's in `disk_process_test.go`.

- DK-NONE — With no state folder a read finds nothing and a write, a removal and a lock are refused. Breaks: a record or a lock lands in whatever folder zcp was started in.
- DK-INSIDE — A name that leads out of the state folder is refused. Breaks: a name taken from an answer reads or writes a file of the project or of the person.
- DK-FORM — A written record has its own mode in folders of its own mode, and no temporary file stays beside it. Breaks: a secret is readable by another user, or a listing finds a half of a record.
- DK-STREAM — A streamed content takes the record's place only once it was written whole and its check passed. Breaks: a cut-off copy of a project replaces the good one.
- DK-CUT — A process killed in the middle of a write leaves the old record or the new one, whole. Breaks: the only copy of a lease's secret is a cut-off file.
- DK-FULL — A write the disk has no room for leaves the old record and nothing beside it. Breaks: a full disk costs the record, or fills with its leftovers.
- DK-ONE — One holder at a time has a lock, across processes and within one; shared holders have it together. Breaks: two agents' zcp change one record and one change is lost.
- DK-WAIT — A held lock is waited for as long as asked, then refused as held, and a wait ends with its call. Breaks: one stuck holder stops every later call, or a call gives up on a lock that would have come free.
- DK-DEAD — The lock of a killed process is free. Breaks: nobody may write a record until a person deletes the lock file.
