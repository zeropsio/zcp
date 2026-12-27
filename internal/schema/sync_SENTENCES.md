# The schema sync and drift check (`sync.go`)

- SY-ALLOF — Two published schemas that differ only in the order of `allOf` branches have the same canonical JSON; the order of any other list is kept. Breaks: the daily drift check fails although Zerops changed nothing, and a sync's diff hides the versions that are new.
