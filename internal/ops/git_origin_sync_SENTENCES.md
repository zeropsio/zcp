# Pointing a service's origin (`git_auth_probe.go`)

- GO-NETRC — Pointing a service's origin leaves `~/.netrc` as it was; zcp's credential helper stands in the repository's own config. Breaks: a sign-in a person set for a package host is gone, and the next install is refused.
- GO-BASEOWN — A working copy with no commits of its own takes HQ's `main` only when nothing local stands in its files' way: a file where `main` has a folder, a folder where it has a file, and a name outside ASCII or with a quote or a backslash in it are each named and kept. Breaks: a Mate's first connection to HQ replaces a file nobody committed.
