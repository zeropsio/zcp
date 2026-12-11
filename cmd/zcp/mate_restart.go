package main

import (
	"context"
	"strings"

	"github.com/zeropsio/zcp/internal/update"
)

// zcpReleaseStatus is `zcp mate status --json`'s "zcp" key, always present:
// this binary against the release install.sh installs, the tag GitHub's
// releases/latest names. Latest is "" while that release is unknown, and
// Behind is then false.
type zcpReleaseStatus struct {
	Installed string `json:"installed"`
	Latest    string `json:"latest"`
	Behind    bool   `json:"behind"`
}

// startZCPReleaseLookup starts reading the latest zcp release from its source
// beside the manifest read and returns the wait for the "zcp" key; local
// answers from the release last read instead, without a network call. Latest
// stays "" when the release is unknown (offline, refused, nothing read yet
// under local). A build no release names (update.IsRelease) is read the same
// way and is behind only when pinned is false (no active dev pin) and its
// base is older than latest; under an active pin nothing is behind (docs/spec-mate.md §2.1a).
func startZCPReleaseLookup(ctx context.Context, installed string, local, pinned bool) func() zcpReleaseStatus {
	if installed == "" {
		installed = "dev"
	}
	done := make(chan zcpReleaseStatus, 1)
	go func() {
		checker := update.NewChecker(installed)
		var latest string
		if local {
			latest, _ = checker.LastReadLatest()
		} else if tag, err := checker.Latest(ctx); err == nil {
			latest = tag
		}
		done <- zcpReleaseStatus{Installed: installed, Latest: latest, Behind: zcpBehind(installed, latest, pinned)}
	}()
	return func() zcpReleaseStatus { return <-done }
}

// zcpBehind is whether a restart, which installs latest, would replace
// installed: a release older than latest, or a dev build with no active dev
// pin whose base (its version up to the first "-") is older than latest or
// is no release at all.
func zcpBehind(installed, latest string, pinned bool) bool {
	if pinned {
		return false // the pin keeps the zcp whatever its version reads: a dev build cut at a tag names that release
	}
	if update.IsRelease(installed) {
		return update.Behind(installed, latest)
	}
	if !update.IsRelease(latest) {
		return false
	}
	base, _, _ := strings.Cut(installed, "-")
	return !update.IsRelease(base) || update.Behind(base, latest)
}
