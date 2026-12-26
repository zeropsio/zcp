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

// IntegrationPush is a push an integration builds from. BuildID is its build
// when that was seen already (a push taken up by another zcp); Seen hears the
// build's id once it appears, nil tells nobody.
type IntegrationPush struct {
	At      time.Time
	BuildID string
	Seen    func(versionID string)
}

// WatchIntegrationBuild discovers the integration-triggered build on the
// build target (a new appVersion created at-or-after push.At) and follows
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
// A push whose build is known already (push.BuildID) follows that one, also
// when a newer one replaced it since.
//
// onProgress (nilable) hears each answer that is not final, after it.
func WatchIntegrationBuild(
	ctx context.Context,
	client platform.Client,
	serviceID string,
	push IntegrationPush,
	onProgress ProgressCallback,
) (IntegrationBuildResult, error) {
	res := IntegrationBuildResult{}
	read := func(ctx context.Context) (*platform.AppVersionEvent, bool, error) {
		versions, err := client.ListServiceAppVersions(ctx, serviceID)
		if err != nil {
			return res.Event, false, err
		}
		if res.Event == nil {
			ev := namedBuild(versions, push.BuildID)
			if push.BuildID == "" {
				ev = firstBuildSince(versions, serviceID, push.At)
			}
			if ev != nil && push.Seen != nil {
				push.Seen(ev.ID)
			}
			if ev != nil {
				tellBuildStarted(ctx, client, ev)
			}
			return ev, ev != nil, nil
		}
		ev := namedBuild(versions, res.Event.ID)
		if ev == nil {
			ev = res.Event
		}
		res.Event = ev
		tellBuildStarted(ctx, client, ev)
		return ev, isBuildTerminal(ev), nil
	}
	var waiting func(*platform.AppVersionEvent, time.Duration, *silence)
	if onProgress != nil {
		waiting = func(ev *platform.AppVersionEvent, _ time.Duration, silent *silence) {
			if ev != nil {
				onProgress("integration build "+ev.Status.String()+" on "+serviceID+silent.String(), 0, 0)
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

// firstBuildSince returns the appVersion event for serviceID created first
// at-or-after pushedAt (parse-compare): a later one is another push's.
func firstBuildSince(events []platform.AppVersionEvent, serviceID string, pushedAt time.Time) *platform.AppVersionEvent {
	since := pushedAt.Truncate(time.Second) // Zerops writes created in whole seconds
	var first *platform.AppVersionEvent
	var firstAt time.Time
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
		if created.Before(since) {
			continue
		}
		if first == nil || created.Before(firstAt) {
			first = ev
			firstAt = created
		}
	}
	return first
}
