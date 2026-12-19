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
				{ID: "old", ServiceStackID: "svc-1", Status: "ACTIVE", Created: "2026-06-10T11:00:00Z"},
				{ID: "new", ServiceStackID: "svc-1", Status: "ACTIVE", Created: "2026-06-10T12:00:05.123456Z"},
				{ID: "other", ServiceStackID: "svc-2", Status: "ACTIVE", Created: "2026-06-10T12:00:06Z"},
			})
			res, err := WatchIntegrationBuild(context.Background(), client, "proj", "svc-1", pushedAt, nil)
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
				{ID: "b1", ServiceStackID: "svc-1", Status: "FAILED", Created: "2026-06-10T12:01:00Z"},
			})
			res, err := WatchIntegrationBuild(context.Background(), client, "proj", "svc-1", pushedAt, nil)
			if err != nil {
				t.Fatalf("watch: %v", err)
			}
			if !res.Observed || res.Event.Status != "FAILED" {
				t.Fatalf("expected FAILED terminal; got %+v", res)
			}
		})
	})

	t.Run("nothing fires within discovery budget", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client := platform.NewMock().WithAppVersionEvents([]platform.AppVersionEvent{
				{ID: "pre", ServiceStackID: "svc-1", Status: "ACTIVE", Created: "2026-06-10T11:59:59Z"},
			}).WithPushes(make(chan struct{}))
			res, err := WatchIntegrationBuild(context.Background(), client, "proj", "svc-1", pushedAt, nil)
			if err != nil {
				t.Fatalf("watch: %v", err)
			}
			if res.Observed {
				t.Fatalf("pre-push event must not count as this push's build; got %+v", res)
			}
		})
	})
}

// witness: internal/ops/build_watch.go | 		versions, err := client.ListServiceAppVersions(ctx, serviceID) → 		versions, err := client.SearchAppVersions(ctx, "proj", 30)
func TestWatchIntegrationBuild_BWWatch_ReadsTheDirectListAtPushes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		pushes := make(chan struct{})
		pushedAt := time.Now()
		client := platform.NewMock().WithPushes(pushes)
		go func() {
			time.Sleep(time.Minute)
			client.WithAppVersionEvents([]platform.AppVersionEvent{{ID: "ours", ServiceStackID: "svc-1", Status: "ACTIVE", Created: time.Now().Format(time.RFC3339Nano)}})
			pushes <- struct{}{}
		}()
		res, err := WatchIntegrationBuild(context.Background(), client, "proj", "svc-1", pushedAt, nil)
		if err != nil || !res.Observed || res.Event.ID != "ours" {
			t.Fatalf("watch = %+v, %v; want the build that appeared a minute after the push", res, err)
		}
		if n := client.CallCount("ListServiceAppVersions"); n != 2 {
			t.Errorf("direct list read %d times, want 2: once at the start and once at Zerops' push", n)
		}
		if n := client.CallCount("SearchAppVersions"); n != 0 {
			t.Errorf("the lagging search was read %d times", n)
		}
	})
}
