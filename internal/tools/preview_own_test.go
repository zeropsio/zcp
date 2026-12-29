package tools

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// linkedTestRuntime is a Mate whose HQ answers its state with state, or does
// not answer when state is "".
func linkedTestRuntime(t *testing.T, state string) runtime.Info {
	t.Helper()
	return runtime.Info{MateEnabled: true, ProjectID: "project", HQ: &runtime.HQLink{Origin: "https://hq.example.test", ProjectID: "project", Key: "key",
		StatePath: filepath.Join(t.TempDir(), "state.json"), HTTP: hqtest.StateHQ(state, nil)}}
}

const placedInAppState = `{"rev":1,"projectId":"project","appId":"app","repos":[]}`

// The table of whose a preview is: a Mate works for application "app" and its
// project holds a preview of change #15 whose mark names that application, a
// former one, or none (an earlier zcp wrote it), beside what the ledger keeps
// of app's #15. Each row is one act that shows, opens or starts a preview.
//
// witness: internal/tools/subdomain.go | if !ownPreview(changes, app, preview) { → if false && !ownPreview(changes, app, preview) {
// witness: internal/tools/subdomain.go | if preview.Mark.Elsewhere(app) { → if false {
// witness: internal/tools/subdomain.go | if unplaced != nil { → if false {
// witness: internal/tools/mate_runs.go | return !ownPreview(read.changes, app, preview) → return false && !ownPreview(read.changes, app, preview)
// witness: internal/tools/mate_runs.go | if read.unplaced && old == nil { → if false {
// witness: internal/tools/mate_runs.go | if read.unplaced && run.Address != old.Address { → if false {
// witness: internal/tools/preview_wake.go | if !ownPreview(changes, app, preview) { → if false {
// witness: internal/tools/preview_own.go | && !recorded.After(made) → && !recorded.After(made.AddDate(1, 0, 0))
// witness: internal/tools/preview_own.go | c.AppID == app && → c.AppID != "" &&
func TestPreviewOwn_MROWN_APreviewIsOpenedShownAndWokenForItsOwnApplicationAlone(t *testing.T) {
	// Not parallel: the runs value's file is named by the process environment.
	const made, before, after = "2026-12-20T10:00:00Z", "2026-12-20T09:00:00Z", "2026-12-20T11:00:00Z"
	type column struct {
		name, app string
		ledger    *workflow.HQChange
	}
	kept := func(app, recorded string) *workflow.HQChange {
		return &workflow.HQChange{AppID: app, Number: 15, Repos: []string{"api"}, RecordedAt: recorded}
	}
	columns := []column{
		{"its own", "app", nil},
		{"former", "former", kept("app", before)},
		{"unmarked, #15 kept before its version", "", kept("app", before)},
		{"unmarked, #15 kept after its version", "", kept("app", after)},
		{"unmarked, the former #15 kept", "", kept("former", before)},
		{"unmarked, nothing kept", "", nil},
	}
	const open, closed, warned = "opened", "closed", "closed, said why"
	const address, noAddress, none = "address", "no address", "no run"
	const starts, stays, told = "starts", "sleeps", "sleeps, said why"
	project := func(c column, status string) (*switchCalls, ops.PreviewService, string) {
		dir := t.TempDir()
		closedTestPart(t, dir, topology.PublicAccessSubdomain)
		if c.ledger != nil {
			if err := workflow.UpsertHQChange(dir, c.ledger.AppID, c.ledger.Number, func(k *workflow.HQChange, _ bool) error {
				*k = *c.ledger
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		svc := runsTestService("apic15", 3000, "v-15")
		svc.ProjectID, svc.Status, svc.ActiveAppVersion.Created = "project", platform.ReadServiceStatus(status), made
		mark := topology.PreviewMark{Number: 15, Part: "apistage", Role: topology.PreviewChanged, App: c.app}
		mock := platform.NewMock().WithProject(&platform.Project{ID: "project", SubdomainHost: runsTestSubdomainHost}).WithServices([]platform.ServiceStack{svc}).
			WithServiceEnv(svc.ID, []platform.ServiceEnvVar{{Key: topology.PreviewMarkKey, Content: mark.Encode()}}).
			WithProcess(&platform.Process{ID: "proc-subdomain-enable-" + svc.ID, Status: platform.ProcessStatusFinished})
		return &switchCalls{Mock: mock}, ops.PreviewService{Service: svc, Mark: mark}, dir
	}
	enable := func(state string) func(*testing.T, column) string {
		return func(t *testing.T, c column) string {
			t.Helper()
			client, preview, dir := project(c, "ACTIVE")
			preview.Service.SubdomainAccess = false
			client.WithServices([]platform.ServiceStack{preview.Service})
			left := switchPreviewsOf(t.Context(), client, hqIdentity(linkedTestRuntime(t, state)), "project", dir, "apistage", actionEnable)
			switch {
			case len(client.made) > 0:
				return open
			case len(left) > 0:
				return warned
			}
			return closed
		}
	}
	// A run the value held before with address held, or none held.
	runs := func(state string, launch bool, held *string) func(*testing.T, column) string {
		return func(t *testing.T, c column) string {
			t.Helper()
			client, preview, dir := project(c, "ACTIVE")
			path := filepath.Join(t.TempDir(), "status.json")
			p := mateRuns{client: client, projectID: "project", stateDir: dir, statusPath: path, log: func(string) {}, launch: launch}
			if !launch {
				p.repos = mateReposFor(linkedTestRuntime(t, state))
			}
			if held != nil {
				stored := mate.Run{Slot: mate.RunPreview, Change: 15, Part: "apistage", Host: "apic15", ServiceID: preview.Service.ID,
					Role: string(topology.PreviewChanged), State: mate.RunRunning, Address: *held}
				if err := mate.UpdateRuns(path, func(*mate.CopyStatus, []mate.Run) []mate.Run { return []mate.Run{stored} }); err != nil {
					t.Fatal(err)
				}
			}
			p.publish(t.Context())
			status, err := mate.ReadStatus(path)
			if err != nil || status.Runs == nil {
				t.Fatalf("status = %+v, %v", status, err)
			}
			for _, run := range *status.Runs {
				switch {
				case run.Slot != mate.RunPreview:
				case run.Address != "":
					return address
				default:
					return noAddress
				}
			}
			return none
		}
	}
	wake := func(t *testing.T, c column) string {
		t.Helper()
		_, preview, dir := project(c, "STOPPED")
		changes, err := workflow.ListHQChanges(dir)
		if err != nil {
			t.Fatal(err)
		}
		read := wakingRead(t, hq.HeardMateRead(hq.MateFacts{Changes: []hq.MateChange{
			{Number: 15, State: hq.ChangeOpen, Previews: hq.PreviewsRun, Repos: []hq.ChangeRepo{{Repo: "api"}}}}}), 15)
		acts := previewWakes(read, read.Wakes(), "app", []ops.PreviewService{preview}, changes)
		switch {
		case len(acts) != 1:
			t.Fatalf("the wake acts as %+v, want one act", acts)
		case len(acts[0].start) > 0:
			return starts
		case strings.HasPrefix(acts[0].outcome, "not started"):
			return told
		}
		return stays
	}
	own, elsewhere := "https://apic15-a001-3000.prg1.zerops.app", ""
	for _, row := range []struct {
		name string
		act  func(*testing.T, column) string
		want [6]string // by columns
	}{
		{"public access asked", enable(placedInAppState), [6]string{open, closed, open, warned, warned, warned}},
		{"public access asked, HQ silent", enable(""), [6]string{warned, warned, warned, warned, warned, warned}},
		{"public access asked, HQ names no application", enable(`{"rev":1,"projectId":"project","appId":null,"repos":[]}`),
			[6]string{warned, warned, warned, warned, warned, warned}},
		{"what runs", runs(placedInAppState, false, nil), [6]string{address, none, address, none, none, none}},
		{"what runs, told before", runs(placedInAppState, false, &own), [6]string{address, none, address, none, none, none}},
		{"what runs, HQ silent", runs("", false, nil), [6]string{none, none, none, none, none, none}},
		{"what runs, HQ silent, told without address", runs("", false, &elsewhere),
			[6]string{noAddress, noAddress, noAddress, noAddress, noAddress, noAddress}},
		{"what runs, HQ silent, told before", runs("", false, &own), [6]string{address, address, address, address, address, address}},
		{"a launch, told before", runs("", true, &own), [6]string{noAddress, noAddress, noAddress, noAddress, noAddress, noAddress}},
		{"a wake", wake, [6]string{starts, stays, starts, told, told, told}},
	} {
		for i, c := range columns {
			got := row.act(t, c)
			t.Logf("%-46s | %-38s | %s", row.name, c.name, got)
			if got != row.want[i] {
				t.Errorf("%s, a preview %s: %s, want %s", row.name, c.name, got, row.want[i])
			}
		}
	}
}

// A link that closes and opens again while HQ still answers a whole read: the
// Mate may have moved meanwhile, so the next delivery asks HQ whole.
//
// witness: internal/tools/mate_state_reads.go | unlinked.Store(true) → unlinked.Store(false)
func TestShareMateState_MRRELINK_ALinkReopenedDuringAReadReadsWhole(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		state := func(app, main string) hq.MateRead {
			return hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}}})
		}
		file := mateStateTestFile(t)
		file.name(`"deliveries":[]`)
		changed, reader, opened := make(chan struct{}), make(chan hq.MateRead, 1), make(chan struct{}, 1)
		reads, answering := 0, make(chan struct{})
		go shareMateState(ctx, changed, file.named, file.seen(func() hq.MateRead {
			reads++
			if reads == 1 {
				<-answering
				return state("former", "former-1")
			}
			return state("app", "own-1")
		}), noBuildRead, func(string) {}, opened, []chan hq.MateRead{reader})
		tell := func(fields string) {
			file.name(fields)
			changed <- struct{}{}
			time.Sleep(time.Millisecond)
			synctest.Wait()
		}
		synctest.Wait()
		tell(`"link":"not-linked","deliveries":[]`)
		tell(`"deliveries":[]`)
		close(answering)
		synctest.Wait()
		<-reader
		tell(`"deliveries":[{"delivery":"m1","type":"merged","repo":"api","sha":"former-2"}]`)
		var got []string
		select {
		case read := <-reader:
			app, _ := read.App()
			repo, _ := read.Repo("api")
			got = []string{*app, *repo.MainHead}
		default:
		}
		if want := []string{"app", "own-1"}; !slices.Equal(got, want) || reads != 2 || len(opened) != 1 {
			t.Errorf("handed %q after %d whole reads, %d openings told; want %q after 2, 1", got, reads, len(opened), want)
		}
	})
}
