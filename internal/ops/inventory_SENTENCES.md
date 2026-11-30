# Inventory

- IN-PROJECTION — The inventory names every host and lists its observed checkouts with their unsaved and unpushed work, a running address when available, and unchecked branches with work outside main, so an unanswered copy can be kept and a released copy removed.
- IN-READ — Reading the inventory reports the work it can see by the deadline while leaving reservations, records, Git and lease locks alone.
- IN-CONTENT — A branch's empty net change or its exact change in main answers whether its local commits are already held, even when main squashed them and later changed those files. Breaks: a leftover ref looks like new work, or a match from before the branch was cut hides new work.
- IN-SETTLED — The inventory omits retired heads and clean copies whose commits already landed, and still reports work after that head. Breaks: a branch appears as a new draft after Merge or Drop, or fresh edits disappear.
- IN-PRUNE — Only the newest merged or dropped change on a branch authorizes deletion of its unused local ref at the settled head. Breaks: the Mate deletes newer work or retains an unused ref of the settled change.
