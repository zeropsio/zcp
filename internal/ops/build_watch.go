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
	// Commit is what the push sent and ProjectID where it builds; a build named
	// after another commit is another push's. "" takes the first build after At.
	ProjectID, Commit string
	Seen              func(versionID string)
}

// WatchIntegrationBuild waits for the integration's build to appear, then
// follows that version by ID. Each wait has its own budget.
func WatchIntegrationBuild(
	ctx context.Context,
	client platform.Client,
	serviceID string,
	push IntegrationPush,
	onProgress ProgressCallback,
) (IntegrationBuildResult, error) {
	res := IntegrationBuildResult{}
	query := buildQuery{ServiceID: serviceID, BuildID: push.BuildID, PushedAt: push.At, ProjectID: push.ProjectID, Commit: push.Commit}
	read := func(ctx context.Context) (*platform.AppVersionEvent, bool, error) {
		ev, err := selectBuild(ctx, client, query)
		if err != nil {
			return res.Event, false, err
		}
		if res.Event == nil {
			if ev == nil {
				return nil, false, nil
			}
			query.BuildID = ev.ID
			if push.Seen != nil {
				push.Seen(ev.ID)
			}
			tellBuildStarted(ctx, client, ev)
			return ev, true, nil
		}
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
