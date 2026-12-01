# Inventory

- IN-PROJECTION — The inventory names every host and lists its observed checkouts with their unsaved and unpushed work, a running address when available, and unchecked branches with work outside main, so an unanswered copy can be kept and a released copy removed.
- IN-READ — Reading the inventory reports the work it can see by the deadline while leaving reservations, records, Git and lease locks alone.
- IN-CONTENT — A branch's empty net change, exact change in main, or a patch match for each commit past its fork in changes merged since that fork proves its commits are held. Breaks: work that landed in separate squashes looks unpushed, or a partial or older match hides new work.
- IN-SETTLED — The inventory omits retired heads and clean copies whose commits already landed, and still reports work after that head. Breaks: a branch appears as a new draft after Merge or Drop, or fresh edits disappear.
- IN-PRUNE — An unused local branch can be deleted at its newest merged or dropped head or when every commit past its fork has landed by patch match and no open change holds the branch. Breaks: the Mate deletes newer work or keeps an unused ref whose work has all landed.
