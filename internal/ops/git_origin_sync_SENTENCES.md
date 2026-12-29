# Pointing a service's origin (`git_auth_probe.go`)

- GO-NETRC — Pointing a service's origin leaves `~/.netrc` as it was; zcp's credential helper stands in the repository's own config. Breaks: a sign-in a person set for a package host is gone, and the next install is refused.
