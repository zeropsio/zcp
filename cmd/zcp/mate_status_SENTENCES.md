# Mate status

- MST-FAILEDREAD — A release read that fails, such as GitHub answering 429, makes `zcp mate status` and its `--local` answer report that it couldn't check and naming the host's answer, with the version and time of the last good read; it never reports that last read as the latest. Breaks: a Mate's settings say Up to date while every read is refused.
- MST-PIN — while a dev pin is active `zcp mate status` never reads the zcp `behind`, whatever its version reads, so no keep job asks for the restart that installs the latest release. Breaks: a pinned dev zcp named like a release is replaced by a container restart.
