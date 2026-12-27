package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/links"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/mate_runs.go | state := devServerRunState(server.Status) → state := mate.RunRunning
// witness: internal/tools/mate_runs.go | State: devRunState(dev.State), Address: devRunAddress(dev.State, dev.DevServers), ServiceID: ids[dev.Hostname]} → State: devRunState(dev.State), Address: devRunAddress(dev.State, dev.DevServers)}
// witness: internal/tools/mate_runs.go | if server.Port <= 0 { → if server.Port <= 0 || server.URL == "" {
// witness: internal/tools/mate_runs.go | run.Pages, run.PagesAt = &pages, &mate.RunPagesAt{Commit: checkout.Commit, Dirty: checkout.Dirty} → run.Pages, run.PagesAt = &pages, &mate.RunPagesAt{Commit: checkout.Commit}
// witness: internal/tools/mate_runs.go | if checkout.LinksUnread || checkout.Commit == "" || setup == "" { → if checkout.Commit == "" || setup == "" {
// witness: internal/tools/mate_runs.go | Pages: &links.ServicePages{State: links.StateUnknown}} → Pages: &links.ServicePages{State: links.StateUndescribed}}
func TestMateRuns_MRPlaces_ARunNamesItsServiceCheckoutAndPlaces(t *testing.T) {
	t.Parallel()
	web, api := runsTestPair("app", "webpool", "webstage"), runsTestPair("api", "", "apistage")
	head, older := strings.Repeat("e", 40), strings.Repeat("c", 40)
	shop := `{"service":"app","page":"store","label":"Store","purpose":"app","path":"/"}
`
	checkout := func(dirty bool, text *string, unread bool) *mate.CopyCheckout {
		return &mate.CopyCheckout{Commit: head, Dirty: dirty, Links: text, LinksUnread: unread, ReadAt: "2026-12-16T10:00:00Z"}
	}
	lease := func(state mate.CopyState, servers []topology.DevServerState, at *mate.CopyCheckout) *mate.CopyStatus {
		return &mate.CopyStatus{Leases: []mate.LeaseCopyStatus{{Alias: "webpool-3", Pool: "webpool", Branch: "feature/cart",
			State: state, AcquiredAt: "2026-12-16T09:00:00Z", DevServers: &servers, Checkout: at}}}
	}
	served := func(name string, port int, url, status string) topology.DevServerState {
		return topology.DevServerState{Name: name, Port: port, URL: url, Status: status}
	}
	webURL := "https://webpool-a001-4003.prg1.zerops.app"
	fix := "fix"
	for _, tc := range []struct {
		name string
		read mateRunsRead
		want string
	}{
		{"a lease with two servers, one stopped", mateRunsRead{metas: []*workflow.ServiceMeta{web},
			copies:   lease(mate.CopyRunning, []topology.DevServerState{served("web", 4003, webURL, "running"), served("worker", 5173, "", "stopped")}, checkout(false, &shop, false)),
			services: []platform.ServiceStack{runsTestService("webpool", 4003, "v-pool")}},
			`[{"slot":"dev","repo":"app","part":"webstage","setup":"app","host":"webpool-3","branch":"feature/cart","commit":"` + head + `","address":"` + webURL + `","state":"running",
			  "serviceId":"webpool-id","acquiredAt":"2026-12-16T09:00:00Z",
			  "listeners":[{"server":"web","port":4003,"state":"running"},{"server":"worker","port":5173,"state":"asleep"}],
			  "pages":{"state":"described","pages":[{"key":"store","label":"Store","purpose":"app","path":"/"}]},"pagesAt":{"commit":"` + head + `"}}]`},
		{"a classic dev service on another branch", mateRunsRead{metas: []*workflow.ServiceMeta{api},
			copies: &mate.CopyStatus{DevServices: []mate.DevCopyStatus{{Hostname: "apidev", State: mate.CopyRunning, Branch: &fix,
				DevServers: &[]topology.DevServerState{served("api", 3000, "", "running")}, Checkout: checkout(false, nil, false)}}},
			services: []platform.ServiceStack{{ID: "apidev-id", Name: "apidev"}}},
			`[{"slot":"dev","repo":"api","part":"apistage","setup":"api","host":"apidev","branch":"fix","commit":"` + head + `","state":"running",
			  "serviceId":"apidev-id","listeners":[{"server":"api","port":3000,"state":"running"}],
			  "pages":{"state":"undescribed"},"pagesAt":{"commit":"` + head + `"}}]`},
		{"a listener no subdomain maps", mateRunsRead{metas: []*workflow.ServiceMeta{web},
			copies: lease(mate.CopyRunning, []topology.DevServerState{served("admin", 9000, "", "running")}, nil)},
			`[{"slot":"dev","repo":"app","part":"webstage","setup":"app","host":"webpool-3","branch":"feature/cart","commit":null,"state":"running",
			  "acquiredAt":"2026-12-16T09:00:00Z","listeners":[{"server":"admin","port":9000,"state":"running"}]}]`},
		{"a dirty checkout", mateRunsRead{metas: []*workflow.ServiceMeta{web},
			copies: lease(mate.CopyStopped, nil, checkout(true, &shop, false))},
			`[{"slot":"dev","repo":"app","part":"webstage","setup":"app","host":"webpool-3","branch":"feature/cart","commit":"` + head + `","state":"asleep",
			  "acquiredAt":"2026-12-16T09:00:00Z","listeners":[],
			  "pages":{"state":"described","pages":[{"key":"store","label":"Store","purpose":"app","path":"/"}]},"pagesAt":{"commit":"` + head + `","dirty":true}}]`},
		{"a page file that could not be read", mateRunsRead{metas: []*workflow.ServiceMeta{web},
			copies: lease(mate.CopyStopped, nil, checkout(false, nil, true))},
			`[{"slot":"dev","repo":"app","part":"webstage","setup":"app","host":"webpool-3","branch":"feature/cart","commit":"` + head + `","state":"asleep",
			  "acquiredAt":"2026-12-16T09:00:00Z","listeners":[],"pages":{"state":"unknown"}}]`},
		{"a main whose active version is not main's head", mateRunsRead{metas: []*workflow.ServiceMeta{api},
			services: []platform.ServiceStack{runsTestService("apistage", 3000, "v-older")},
			names:    map[string]string{"apistage-id": "zcp " + older}},
			`[{"slot":"main","repo":"api","part":"apistage","setup":"api","host":"apistage","commit":"` + older + `","state":"running",
			  "serviceId":"apistage-id","appVersionId":"v-older","listeners":[{"port":3000,"state":"running"}],"pages":{"state":"unknown"}}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.read.failed, tc.read.unread = map[string]bool{}, map[string]bool{}
			got := mateRunsOf(tc.read, nil)
			if !reflect.DeepEqual(runsJSON(t, got), runsJSON(t, json.RawMessage(tc.want))) {
				raw, _ := json.Marshal(got)
				t.Fatalf("runs = %s\nwant %s", raw, tc.want)
			}
		})
	}
}

// witness: internal/tools/mate_runs.go | read := mateRunsRead{copies: copies, err: errZeropsNotAsked, → read := mateRunsRead{err: errZeropsNotAsked,
func TestMateRuns_MRDevPortion_EachSaveAndAReleaseSayTheDevRunAgain(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	path := filepath.Join(stateDir, "status.json")
	if err := workflow.WriteServiceMeta(stateDir, runsTestPair("app", "webpool", "webstage")); err != nil {
		t.Fatal(err)
	}
	mainCommit := strings.Repeat("c", 40)
	main := mate.Run{Slot: mate.RunMain, Repo: "app", Part: "webstage", Setup: "app", Host: "webstage", Commit: &mainCommit, State: mate.RunRunning,
		ServiceID: "webstage-id", AppVersionID: "v-main", Pages: &links.ServicePages{State: links.StateUnknown}}
	served := []topology.DevServerState{{Name: "web", Port: 4003, URL: "https://webpool-a001-4003.prg1.zerops.app", Status: "running"}}
	lease := mate.LeaseCopyStatus{Alias: "webpool-3", Pool: "webpool", Branch: "feature/cart", State: mate.CopyRunning,
		AcquiredAt: "2026-12-16T09:00:00Z", DevServers: &served}
	if err := mate.UpdateStatus(path, func(s *mate.Status) {
		s.Copies = &mate.CopyStatus{Leases: []mate.LeaseCopyStatus{lease}}
		s.Runs = &[]mate.Run{main}
	}); err != nil {
		t.Fatal(err)
	}
	store := `{"service":"app","page":"store","purpose":"app","path":"/"}
`
	admin := store + `{"service":"app","page":"admin","purpose":"admin","path":"/app"}
`
	heard := map[string]string{}
	for _, step := range []struct {
		name   string
		copies []mate.LeaseCopyStatus
		want   []string // the dev run's commit and its pages' keys; none when no dev run
	}{
		{"a save with one page", []mate.LeaseCopyStatus{withCheckout(lease, "a", store)}, []string{strings.Repeat("a", 40), "store"}},
		{"a save adding a page", []mate.LeaseCopyStatus{withCheckout(lease, "b", admin)}, []string{strings.Repeat("b", 40), "admin", "store"}},
		{"the lease released", nil, nil},
	} {
		if err := mate.UpdateStatus(path, func(s *mate.Status) { s.Copies.Leases = step.copies }); err != nil {
			t.Fatal(err)
		}
		if err := publishMateDevRuns(t.Context(), stateDir, path, heard); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		status, err := mate.ReadStatus(path)
		if err != nil || status.Runs == nil {
			t.Fatalf("%s: status %v (%v)", step.name, status.Runs, err)
		}
		var dev []string
		for _, run := range *status.Runs {
			switch {
			case run.Slot == mate.RunMain && !reflect.DeepEqual(run, main):
				t.Errorf("%s: main's run = %+v, want it as it was: no Zerops event was read", step.name, run)
			case run.Slot == mate.RunDev && run.Commit != nil && run.Pages != nil:
				dev = append(dev, *run.Commit)
				for _, page := range run.Pages.Pages {
					dev = append(dev, page.Key)
				}
			case run.Slot == mate.RunDev:
				dev = append(dev, "a dev run with no commit or pages")
			}
		}
		if !reflect.DeepEqual(dev, step.want) {
			t.Errorf("%s: dev run = %v, want %v", step.name, dev, step.want)
		}
	}
}

// withCheckout is lease whose checkout was read at a commit of c repeated,
// its page file holding text.
func withCheckout(lease mate.LeaseCopyStatus, c, text string) mate.LeaseCopyStatus {
	lease.Checkout = &mate.CopyCheckout{Commit: strings.Repeat(c, 40), Links: &text, ReadAt: "2026-12-16T10:00:00Z"}
	return lease
}

// witness: internal/tools/mate_runs.go | if n := size(run.Pages); n > at { → if n := size(run.Pages); n < at {
func TestMateRuns_MRBound_OversizedRunsGiveUpTheLargestPagesFirst(t *testing.T) {
	t.Parallel()
	pages := func(n int) *links.ServicePages {
		p := &links.ServicePages{State: links.StateDescribed}
		for i := range n {
			p.Pages = append(p.Pages, links.Page{Key: "page" + strings.Repeat("x", i), Purpose: "app", Path: "/"})
		}
		return p
	}
	at := &mate.RunPagesAt{Commit: strings.Repeat("a", 40)}
	runs := []mate.Run{
		{Slot: mate.RunDev, Host: "webpool-1", Branch: "a", ServiceID: "webpool-id", Pages: pages(40), PagesAt: at},
		{Slot: mate.RunDev, Host: "webpool-2", Branch: "b", ServiceID: "webpool-id", Pages: pages(3), PagesAt: at},
	}
	raw, err := json.Marshal(runs)
	if err != nil {
		t.Fatal(err)
	}
	got := fitMateRuns(runs, len(raw)-1)
	if got[0].Pages.State != links.StateUnknown || got[0].PagesAt != nil || got[0].ServiceID != "webpool-id" || got[0].Host != "webpool-1" {
		t.Errorf("largest run = %+v, want its pages unknown with no commit, its identity kept", got[0])
	}
	if got[1].Pages.State != links.StateDescribed || len(got[1].Pages.Pages) != 3 || got[1].PagesAt == nil {
		t.Errorf("smaller run = %+v, want its pages kept", got[1])
	}
}

// witness: internal/tools/mate_copies.go | if lease.Alias == host { → if lease.Alias == "" {
// witness: internal/tools/mate_copies.go | if line := run.Pages.Line(part.setup); line != "" { → if line := run.Pages.Summary(part.setup); line != "" {
func TestMateRuns_MRPagesLine_AResultSaysTheCopysPagesAsItsCheckoutDescribes(t *testing.T) {
	t.Parallel()
	shop := `{"service":"app","page":"store","label":"Store","purpose":"app","path":"/"}
`
	read := &mate.CopyCheckout{Commit: strings.Repeat("e", 40), Links: &shop, ReadAt: "2026-12-16T10:00:00Z"}
	for _, tc := range []struct {
		name, host string
		checkout   *mate.CopyCheckout
		want       string
	}{
		{"a classic dev service", "appdev", read, "pages app: store Store /"},
		{"a checkout whose page file names no page of it", "appdev", &mate.CopyCheckout{Commit: read.Commit, ReadAt: read.ReadAt}, ""},
		{"a checkout not read", "appdev", nil, ""},
		{"a host of no part", "otherdev", read, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := workflow.WriteServiceMeta(dir, runsTestPair("app", "", "appstage")); err != nil {
				t.Fatal(err)
			}
			if got := copyPagesLine(dir, tc.host, tc.checkout); got != tc.want {
				t.Errorf("pages line = %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("a lease of the part's pool", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := workflow.WriteServiceMeta(dir, runsTestPair("app", "webpool", "appstage")); err != nil {
			t.Fatal(err)
		}
		writeLeaseFile(t, dir)
		if got, want := copyPagesLine(dir, "webpool-3", read), "pages app: store Store /"; got != want {
			t.Errorf("pages line = %q, want %q", got, want)
		}
	})
}

// witness: internal/tools/mate_runs.go | (run.State == mate.RunRunning || run.State == mate.RunBuilding) && !replayed → run.State == mate.RunBuilding && !replayed
func TestMateRuns_MRAwake_ACopyStartedAgainRunsWithNoZeropsEvent(t *testing.T) {
	t.Parallel()
	webURL := "https://webpool-a001-4003.prg1.zerops.app"
	servers := []topology.DevServerState{{Name: "web", Port: 4003, URL: webURL, Status: "running"}}
	for _, tc := range []struct {
		name  string
		state mate.CopyState
		want  string
	}{
		{"started again", mate.CopyRunning, mate.RunRunning},
		{"still stopped", mate.CopyStopped, mate.RunAsleep},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			copies := &mate.CopyStatus{Leases: []mate.LeaseCopyStatus{{Alias: "webpool-3", Pool: "webpool", Branch: "feature/cart",
				State: tc.state, AcquiredAt: "2026-12-16T09:00:00Z", DevServers: &servers}}}
			asleep := mate.Run{Slot: mate.RunDev, Repo: "app", Part: "webstage", Setup: "app", Host: "webpool-3", Branch: "feature/cart", State: mate.RunAsleep}
			read := mateRunsRead{metas: []*workflow.ServiceMeta{runsTestPair("app", "webpool", "webstage")}, copies: copies, err: errZeropsNotAsked}
			runs := mateRunsOf(read, []mate.Run{asleep})
			if len(runs) != 1 || runs[0].State != tc.want {
				t.Fatalf("dev run = %+v, want one %s", runs, tc.want)
			}
		})
	}
}

// witness: internal/tools/mate_runs.go | read.replayed[lease.Alias] = lease.StateAt != "" && heard[key] == lease.StateAt → read.replayed[lease.Alias] = false
// witness: internal/tools/mate_runs.go | 				said[key] = lease.StateAt → 				said[key] = "never"
// witness: internal/tools/mate_runs.go | 				said[key] = lease.StateAt → 				said[key], heard[key] = lease.StateAt, lease.StateAt
func TestMateRuns_MRReplay_WhatACopyLastSaidWakesNoPool(t *testing.T) {
	t.Parallel()
	stateDir, statusDir := t.TempDir(), t.TempDir()
	path := filepath.Join(statusDir, "status.json")
	if err := workflow.WriteServiceMeta(stateDir, runsTestPair("app", "webpool", "webstage")); err != nil {
		t.Fatal(err)
	}
	servers := []topology.DevServerState{{Name: "web", Port: 4003, URL: "https://webpool-a001-4003.prg1.zerops.app", Status: "running"}}
	heard := map[string]string{}
	for _, step := range []struct {
		name, at, pool, want string // pool is what a Zerops read made of the run before
		unwritten            bool   // the status file's first write fails
	}{
		{"the copy runs", "2026-12-16T10:00:00Z", "", mate.RunRunning, false},
		{"its pool goes to sleep", "2026-12-16T10:00:00Z", mate.RunUnknown, mate.RunUnknown, false},
		{"its pool sleeps", "2026-12-16T10:00:00Z", mate.RunAsleep, mate.RunAsleep, false},
		{"the copy runs again", "2026-12-16T11:00:00Z", "", mate.RunRunning, true},
	} {
		if err := mate.UpdateStatus(path, func(s *mate.Status) {
			s.Copies = &mate.CopyStatus{Leases: []mate.LeaseCopyStatus{{Alias: "webpool-3", Pool: "webpool", Branch: "feature/cart",
				State: mate.CopyRunning, StateAt: step.at, AcquiredAt: "2026-12-16T09:00:00Z", DevServers: &servers}}}
			if s.Runs == nil {
				s.Runs = &[]mate.Run{}
			}
			if step.pool != "" {
				(*s.Runs)[0].State, (*s.Runs)[0].Address = step.pool, ""
			}
		}); err != nil {
			t.Fatal(err)
		}
		if step.unwritten {
			if err := os.Chmod(statusDir, 0o500); err != nil {
				t.Fatal(err)
			}
			err := publishMateDevRuns(t.Context(), stateDir, path, heard)
			if chmodErr := os.Chmod(statusDir, 0o700); chmodErr != nil {
				t.Fatal(chmodErr)
			}
			if err == nil {
				t.Fatalf("%s: the runs were published into a directory that refuses writes", step.name)
			}
		}
		if err := publishMateDevRuns(t.Context(), stateDir, path, heard); err != nil {
			t.Fatal(err)
		}
		status, err := mate.ReadStatus(path)
		if err != nil || status.Runs == nil || len(*status.Runs) != 1 {
			t.Fatalf("%s: status = %+v (%v)", step.name, status, err)
		}
		if run := (*status.Runs)[0]; run.State != step.want || (run.Address != "") != (step.want == mate.RunRunning) {
			t.Errorf("%s: dev run = %+v, want %s", step.name, run, step.want)
		}
	}
}

// witness: internal/tools/lease_sync.go | if m.Outcome == ops.LeaseSyncFastForwarded && m.Alias != source { → if m.Alias == "" {
func TestMateRuns_MRSynced_ASyncReadsEveryCheckoutItMoved(t *testing.T) {
	t.Parallel()
	view := ops.LeaseSyncView{Members: []ops.LeaseSyncMember{
		{Alias: "webpool-1", Outcome: ops.LeaseSyncUpToDate},
		{Alias: "apipool-1", Outcome: ops.LeaseSyncFastForwarded},
		{Alias: "workerpool-1", Outcome: ops.LeaseSyncHasOwnCommits},
	}}
	if got, want := syncedAliases("webpool-1", view), []string{"webpool-1", "apipool-1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("synced = %v, want %v", got, want)
	}
}
