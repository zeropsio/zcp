package ops

import (
	"context"
	"errors"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// Build-watch tuning (spec-git-delivery-target §6.1). Initialized package
// vars so tests can narrow them; production values cover the integration
// latency envelope: a platform webhook fires in seconds, a GitHub Actions
// runner adds ~1–3 min of spin-up + zcli before the platform even sees
// the build.
//
//nolint:gochecknoglobals // tuning knobs, initialized; test-narrowed
var (
	// BuildWatchDiscoverBudget bounds the wait for the integration-
	// triggered build to APPEAR on the build target.
	BuildWatchDiscoverBudget = 4 * time.Minute
	// BuildWatchFollowBudget bounds the observed build's run to terminal.
	BuildWatchFollowBudget = 10 * time.Minute
)

// IntegrationBuildResult is the outcome of WatchIntegrationBuild.
type IntegrationBuildResult struct {
	// Observed: an integration build for the target appeared at-or-after
	// the push. False = nothing fired within the discovery budget
	// (integration missing/broken/slow) — the push itself still landed.
	Observed bool
	// Event is the LATEST read of the observed build (terminal when
	// TimedOut=false). Nil when !Observed.
	Event *platform.AppVersionEvent
	// TimedOut: the build was observed but did not reach a terminal
	// status within the follow budget.
	TimedOut bool
}

// WatchIntegrationBuild discovers the integration-triggered build on the
// build target (a new appVersion created at-or-after pushedAt) and follows
// it to a terminal status — the L1 monitoring primitive
// (spec-git-delivery-target §6.1): in repo delivery the PUSH is the
// deploy, so it gets the same synchronous treatment ZCP's own deploys
// have (the old PUSHED-and-walk-away left watching to agent memory).
// No answer names the build's id up front, so the service's direct
// (lag-free) version list is read, as PollBuild reads it: within
// BuildWatchDiscoverBudget for the build to appear, then
// BuildWatchFollowBudget for it to end.
//
// Timestamp comparison is parse-compare, never lexicographic (the
// logfetcher invariant — RFC3339 fractional precision varies).
//
// onProgress (nilable) hears each answer that is not final, after it.
func WatchIntegrationBuild(
	ctx context.Context,
	client platform.Client,
	serviceID string,
	pushedAt time.Time,
	onProgress ProgressCallback,
) (IntegrationBuildResult, error) {
	res := IntegrationBuildResult{}
	read := func(ctx context.Context) (*platform.AppVersionEvent, bool, error) {
		versions, err := client.ListServiceAppVersions(ctx, serviceID)
		if err != nil {
			return res.Event, false, err
		}
		if res.Event == nil {
			ev := newestBuildSince(versions, serviceID, pushedAt)
			return ev, ev != nil, nil
		}
		ev := refreshEvent(versions, res.Event.ID)
		if ev == nil {
			ev = res.Event
		}
		return ev, isBuildTerminal(ev), nil
	}
	var waiting func(*platform.AppVersionEvent, time.Duration, *silence)
	if onProgress != nil {
		waiting = func(ev *platform.AppVersionEvent, _ time.Duration, silent *silence) {
			if ev != nil {
				onProgress("integration build "+ev.Status+" on "+serviceID+silent.String(), 0, 0)
				return
			}
			onProgress("waiting for the integration build to appear on "+serviceID+silent.String(), 0, 0)
		}
	}
	follow := wait[*platform.AppVersionEvent]{
		timeout: BuildWatchDiscoverBudget, pushes: client.Pushes, read: read, waiting: waiting,
		name: "integration build on service " + serviceID, endedAt: buildEndedAt,
	}
	ev, err := follow.await(ctx)
	if errors.Is(err, errWaitUp) {
		return res, nil
	}
	if err != nil {
		return res, err
	}
	res.Observed, res.Event = true, ev
	if isBuildTerminal(ev) {
		return res, nil
	}
	follow.timeout = BuildWatchFollowBudget
	ev, err = follow.await(ctx)
	if ev != nil {
		res.Event = ev
	}
	if errors.Is(err, errWaitUp) {
		res.TimedOut = true
		return res, nil
	}
	return res, err
}

// newestBuildSince returns the newest appVersion event for serviceID whose
// Created is at-or-after pushedAt (parse-compare).
func newestBuildSince(events []platform.AppVersionEvent, serviceID string, pushedAt time.Time) *platform.AppVersionEvent {
	var newest *platform.AppVersionEvent
	var newestAt time.Time
	for i := range events {
		ev := &events[i]
		if ev.ServiceStackID != serviceID {
			continue
		}
		created, err := time.Parse(time.RFC3339Nano, ev.Created)
		if err != nil {
			if created, err = time.Parse(time.RFC3339, ev.Created); err != nil {
				continue
			}
		}
		if created.Before(pushedAt) {
			continue
		}
		if newest == nil || created.After(newestAt) {
			newest = ev
			newestAt = created
		}
	}
	return newest
}

// refreshEvent re-reads the tracked build from a fresh list.
func refreshEvent(events []platform.AppVersionEvent, id string) *platform.AppVersionEvent {
	for i := range events {
		if events[i].ID == id {
			return &events[i]
		}
	}
	return nil
}
