package main

import (
	"context"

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
// under local). Behind is the updater's own rule (zcpBehind, docs/spec-mate.md §2.1a).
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

// zcpBehind is whether the updater replaces installed by latest: update.Due, its one rule.
func zcpBehind(installed, latest string, pinned bool) bool {
	return update.Due(latest, installed, "", false, pinned)
}
