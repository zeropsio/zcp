# Mate status

- MST-FAILEDREAD — A release read that fails, such as GitHub answering 429, makes `zcp mate status` and its `--local` answer report that it couldn't check and naming the host's answer, with the version and time of the last good read; it never reports that last read as the latest. Breaks: a Mate's settings say Up to date while every read is refused.
- MST-PIN — `zcp mate status` reads the zcp `behind` by the updater's own rule (update.Due): a dev zcp is behind a known release exactly when no dev pin is active, a release zcp as always. Breaks: the status says up to date over a dev zcp the updater is about to replace, or behind over a pinned one.
