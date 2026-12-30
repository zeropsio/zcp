package ops

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// narrowWatchBudgets shrinks the watch tuning for fast failure-path tests.
// non-parallel callers only (mutates package vars).
func narrowWatchBudgets(t *testing.T) {
	t.Helper()
	prevD, prevF := BuildWatchDiscoverBudget, BuildWatchFollowBudget
	BuildWatchDiscoverBudget, BuildWatchFollowBudget = 30*time.Millisecond, 30*time.Millisecond
	t.Cleanup(func() {
		BuildWatchDiscoverBudget, BuildWatchFollowBudget = prevD, prevF
	})
}

// TestWatchIntegrationBuild_Table pins the §6.1 watch outcomes: terminal
// build found (ACTIVE/FAILED), discovery timeout (nothing fired), and the
// pre-push event filter (a build created BEFORE the push belongs to an
// earlier delivery — parse-compare, never lexicographic).
func TestWatchIntegrationBuild_Table(t *testing.T) {
	// non-parallel: narrows the package-level watch budgets.
	narrowWatchBudgets(t)
	pushedAt := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

	t.Run("active build observed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client := platform.NewMock().WithAppVersionEvents([]platform.AppVersionEvent{
				{ID: "old", ServiceStackID: "svc-1", Status: platform.AppVersionStatusActive.Status(), Created: "2026-06-10T11:00:00Z"},
				{ID: "new", ServiceStackID: "svc-1", Status: platform.AppVersionStatusActive.Status(), Created: "2026-06-10T12:00:05.123456Z"},
				{ID: "other", ServiceStackID: "svc-2", Status: platform.AppVersionStatusActive.Status(), Created: "2026-06-10T12:00:06Z"},
			})
			res, err := WatchIntegrationBuild(context.Background(), client, "svc-1", IntegrationPush{At: pushedAt}, nil)
			if err != nil {
				t.Fatalf("watch: %v", err)
			}
			if !res.Observed || res.Event == nil || res.Event.ID != "new" {
				t.Fatalf("expected the post-push build on svc-1; got %+v", res)
			}
			if res.TimedOut {
				t.Errorf("terminal build must not be timed out")
			}
		})
	})

	t.Run("failed build observed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client := platform.NewMock().WithAppVersionEvents([]platform.AppVersionEvent{
				{ID: "b1", ServiceStackID: "svc-1", Status: platform.BuildStatusBuildFailed.Status(), Created: "2026-06-10T12:01:00Z"},
			})
			res, err := WatchIntegrationBuild(context.Background(), client, "svc-1", IntegrationPush{At: pushedAt}, nil)
			if err != nil {
				t.Fatalf("watch: %v", err)
			}
			if !res.Observed || !res.Event.Status.Is(platform.BuildStatusBuildFailed) {
				t.Fatalf("expected BUILD_FAILED terminal; got %+v", res)
			}
		})
	})

	t.Run("nothing fires within discovery budget", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client := platform.NewMock().WithAppVersionEvents([]platform.AppVersionEvent{
				{ID: "pre", ServiceStackID: "svc-1", Status: platform.AppVersionStatusActive.Status(), Created: "2026-06-10T11:59:59Z"},
			}).WithPushes(make(chan struct{}))
			res, err := WatchIntegrationBuild(context.Background(), client, "svc-1", IntegrationPush{At: pushedAt}, nil)
			if err != nil {
				t.Fatalf("watch: %v", err)
			}
			if res.Observed {
				t.Fatalf("pre-push event must not count as this push's build; got %+v", res)
			}
		})
	})
}

// witness: internal/ops/progress.go | if !created.Equal(firstAt) { → if !firstAt.IsZero() {
func TestSelectBuild_BWSameSecond_BothWaitsFollowTheFirstBuild(t *testing.T) {
	t.Parallel()
	client := platform.NewMock().WithServiceAppVersions("svc-1", []platform.AppVersionEvent{
		{ID: "later", ServiceStackID: "svc-1", Sequence: 2, Created: "2026-06-10T12:00:00Z", Status: platform.AppVersionStatusActive.Status()},
		{ID: "ours", ServiceStackID: "svc-1", Sequence: 1, Created: "2026-06-10T12:00:00Z", Status: platform.BuildStatusBuildFailed.Status()},
	})
	push := IntegrationPush{At: time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)}
	watch, err := WatchIntegrationBuild(t.Context(), client, "svc-1", push, nil)
	if err != nil || watch.Event == nil {
		t.Fatalf("integration watch = %+v, %v", watch, err)
	}
	build, err := PollBuild(t.Context(), client, &DeployResult{TargetServiceID: "svc-1", buildFrom: 1}, nil)
	if err != nil || build == nil {
		t.Fatalf("deploy build = %+v, %v", build, err)
	}
	if watch.Event.ID != "ours" || build.ID != "ours" || !watch.Event.Status.Is(platform.BuildStatusBuildFailed) || !build.Status.Is(platform.BuildStatusBuildFailed) {
		t.Fatalf("integration = %d %s, deploy = %d %s, want 1 BUILD_FAILED for both", watch.Event.Sequence, watch.Event.Status, build.Sequence, build.Status)
	}
}

// witness: internal/ops/progress.go | if firstAt.IsZero() && buildAppeared(v) → if buildAppeared(v)
func TestWatchIntegrationBuild_BWOwnPush_APushStillUploadingKeepsItsBuild(t *testing.T) {
	t.Parallel()
	pushedAt := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	later := platform.AppVersionEvent{ID: "later", ServiceStackID: "svc-1", Sequence: 2, Created: "2026-06-10T12:00:20Z", Status: platform.AppVersionStatusActive.Status()}
	ours := platform.AppVersionEvent{ID: "ours", ServiceStackID: "svc-1", Sequence: 1, Created: "2026-06-10T12:00:10Z", Status: platform.AppVersionStatusUploading.Status()}
	build, err := selectBuild(t.Context(), platform.NewMock().WithServiceAppVersions("svc-1", []platform.AppVersionEvent{later, ours}), buildQuery{ServiceID: "svc-1", PushedAt: pushedAt})
	if err != nil || build == nil || build.ID != "ours" {
		t.Fatalf("build = %+v, %v, want the one first created, still uploading", build, err)
	}
}

// witness: internal/ops/progress.go | query.PushedAt.Truncate(time.Second) → query.PushedAt
func TestWatchIntegrationBuild_BWWatch_ReadsTheDirectListByTheWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(400 * time.Millisecond)
		pushedAt := time.Now()
		created := pushedAt.Truncate(time.Second).Format(time.RFC3339) // as Zerops writes it: the push's own second
		client := platform.NewMock().WithPushes(make(chan struct{}))
		go func() {
			time.Sleep(time.Minute)
			client.WithAppVersionEvents([]platform.AppVersionEvent{{ID: "ours", ServiceStackID: "svc-1", Status: platform.AppVersionStatusActive.Status(), Created: created}})
		}()
		res, err := WatchIntegrationBuild(context.Background(), client, "svc-1", IntegrationPush{At: pushedAt}, nil)
		if err != nil || !res.Observed || res.Event.ID != "ours" {
			t.Fatalf("watch = %+v, %v; want the build that appeared a minute after the push", res, err)
		}
		if late := time.Since(pushedAt) - time.Minute; late > 2*time.Second {
			t.Errorf("the build that ended at a minute was heard %s after, on a silent socket", late)
		}
	})
}

// witness: internal/ops/progress.go | if !named && (ownNamed || query.Commit → if false && (ownNamed || query.Commit
// witness: internal/ops/progress.go | if query.Commit != "" && !ownNamed && !buildAppeared(own) { → if false {
func TestSelectBuild_BWOwnCommit_IsTheBuildOfThePushedCommit(t *testing.T) {
	t.Parallel()
	const ours, theirs = "1111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "2222222bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	active, failed, uploading := platform.AppVersionStatusActive.Status(), platform.BuildStatusBuildFailed.Status(), platform.AppVersionStatusUploading.Status()
	for name, tc := range map[string]struct {
		first, second         platform.VersionStatus
		firstName, secondName string
		commit, want          string
	}{
		"another push's success came first": {active, failed, "main " + theirs[:7], "main " + ours[:7], ours, "second"},
		"only another push's is there yet":  {active, uploading, "main " + theirs[:7], "", ours, ""},
		"its own came first":                {failed, active, "main " + ours[:7], "main " + theirs[:7], ours, "first"},
		"no name says a commit":             {active, failed, "", "a title", ours, "first"},
		"the commit is not known":           {active, failed, "main " + theirs[:7], "main " + ours[:7], "", "first"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := platform.NewMock().WithServiceAppVersions("svc-1", []platform.AppVersionEvent{
				{ID: "second", ServiceStackID: "svc-1", Sequence: 2, Created: "2026-06-10T12:00:20Z", Status: tc.second},
				{ID: "first", ServiceStackID: "svc-1", Sequence: 1, Created: "2026-06-10T12:00:10Z", Status: tc.first},
			}).WithProjectProcesses([]platform.Process{
				{ID: "p-1", AppVersion: &platform.ProcessAppVersion{ID: "first", Name: tc.firstName}},
				{ID: "p-2", AppVersion: &platform.ProcessAppVersion{ID: "second", Name: tc.secondName}},
			})
			build, err := selectBuild(t.Context(), client, buildQuery{ServiceID: "svc-1", ProjectID: "proj-1", Commit: tc.commit,
				PushedAt: time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)})
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if build != nil {
				got = build.ID
			}
			if got != tc.want {
				t.Errorf("the push follows %q, want %q", got, tc.want)
			}
		})
	}
}
