package tools

import (
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/workflow"
)

// entryTestPreview is change #15's preview host of part, serving HTTP when
// http; it calls the parts its record names.
func entryTestPreview(host, part string, http bool) mate.Run {
	run := mate.Run{Slot: mate.RunPreview, Repo: "code", Part: part, Setup: "code", Host: host, Change: 15, ServiceID: host + "-id"}
	if http {
		run.Listeners = &[]mate.RunListener{{Port: 80, State: mate.RunRunning}}
	}
	return run
}

func entryTestHosts(runs []mate.Run) []string {
	hosts := make([]string, 0, len(runs))
	for _, run := range runs {
		hosts = append(hosts, run.Host)
	}
	return hosts
}

// witness: internal/tools/mate_runs.go | if changeOf(run) > 0 && run.Listeners != nil → if false && run.Listeners != nil
func TestRunsValue_ENEntry_AChangesEntryPartsComeFirst(t *testing.T) {
	t.Parallel()
	// A storefront calls the api; a worker beside it calls the api too and
	// serves no HTTP.
	runs := []mate.Run{entryTestPreview("apic15", "apistage", true), entryTestPreview("jobsc15", "jobsstage", false),
		entryTestPreview("storec15", "storestage", true)}
	records := map[string]ops.PreviewRecord{
		"storec15-id": {Part: "storestage", Calls: []string{"apistage"}},
		"jobsc15-id":  {Part: "jobsstage", Calls: []string{"apistage"}},
	}
	got := entryTestHosts(orderMateRuns(runs, records, nil, nil))
	if want := []string{"storec15", "jobsc15", "apic15"}; !slices.Equal(got, want) {
		t.Errorf("runs %q, want %q", got, want)
	}
}

// witness: internal/tools/mate_runs.go | cmp.Compare(callers[a.Part], callers[b.Part]) → cmp.Compare(callers[b.Part], callers[a.Part])
func TestRunsValue_ENNoEntry_PartsAllPointedAtKeepTheCallsThenHostOrder(t *testing.T) {
	t.Parallel()
	// A storefront and its api name each other; the api calls auth.
	runs := []mate.Run{entryTestPreview("authc15", "authstage", true), entryTestPreview("storec15", "storestage", true),
		entryTestPreview("apic15", "apistage", true)}
	records := map[string]ops.PreviewRecord{
		"storec15-id": {Part: "storestage", Calls: []string{"apistage"}},
		"apic15-id":   {Part: "apistage", Calls: []string{"storestage", "authstage"}},
		"authc15-id":  {Part: "authstage"},
	}
	got := entryTestHosts(orderMateRuns(runs, records, nil, nil))
	if want := []string{"apic15", "storec15", "authc15"}; !slices.Equal(got, want) {
		t.Errorf("runs %q, want %q", got, want)
	}
}

// witness: internal/tools/mate_runs.go | return changes[i].Number → return 0
func TestRunsValue_ENGroup_ACallersCopyGroupsWithItsChangeAcrossRepositories(t *testing.T) {
	t.Parallel()
	copyOf := func(host, repo, branch string) mate.Run {
		return mate.Run{Slot: mate.RunDev, Repo: repo, Part: repo + "stage", Host: host, Branch: branch}
	}
	runs := []mate.Run{copyOf("apipool-2", "api", "fix"), copyOf("webpool-1", "web", "feature/cart"),
		copyOf("apipool-1", "api", "feature/cart")}
	changes := []workflow.HQChange{{AppID: "app", Number: 15, Repos: []string{"web"}, Branch: "feature/cart"}}
	got := entryTestHosts(orderMateRuns(runs, nil, nil, changes))
	if want := []string{"apipool-1", "webpool-1", "apipool-2"}; !slices.Equal(got, want) {
		t.Errorf("runs %q, want %q", got, want)
	}
}

// witness: internal/tools/mate_runs.go | return copyCalls[run.Host] → return nil
func TestRunsValue_ENDraft_ADraftsCopiesOrderByTheCallsItsLeasesKeep(t *testing.T) {
	t.Parallel()
	// The app calls the api; both copies serve HTTP, and the api's host
	// sorts first.
	copyOf := func(host, part string) mate.Run {
		return mate.Run{Slot: mate.RunDev, Repo: "code", Part: part, Setup: "code", Host: host, Branch: "feature/cart",
			Listeners: &[]mate.RunListener{{Port: 8080, State: mate.RunRunning}}}
	}
	runs := []mate.Run{copyOf("apipool-1", "apistage"), copyOf("apppool-1", "appstage")}
	calls := map[string][]string{"apppool-1": {"apistage"}}
	changes := []workflow.HQChange{{AppID: "app", Number: 15, Repos: []string{"code"}, Branch: "feature/cart"}}
	got := entryTestHosts(orderMateRuns(runs, nil, calls, changes))
	if want := []string{"apppool-1", "apipool-1"}; !slices.Equal(got, want) {
		t.Errorf("runs %q, want %q", got, want)
	}
}
