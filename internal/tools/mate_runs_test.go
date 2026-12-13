package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

const runsTestSubdomainHost = "1df2.prg1.zerops.app"

// runsTestPair is a pair of repository repo whose main's preview is stage;
// pool, when set, is the dev pool its copies are leased from.
func runsTestPair(repo, pool, stage string) *workflow.ServiceMeta {
	meta := &workflow.ServiceMeta{Hostname: repo + "dev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: repo},
		Stages: []topology.StageRef{{Hostname: stage, SetupName: repo}}}
	if pool != "" {
		meta.Hostname, meta.DevPool = pool, &workflow.DevPoolRef{}
	}
	return meta
}

// runsTestService is a running service serving HTTP on port with its
// subdomain enabled, its active version the one with the ID version.
func runsTestService(name string, port int, version string) platform.ServiceStack {
	return platform.ServiceStack{ID: name + "-id", Name: name, Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: true,
		Ports:            []platform.Port{{Port: port, Protocol: "tcp", Scheme: "http"}},
		ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: version, Source: "GIT", Built: true}}
}

// runsTestMark is the mark of change #15's preview of part.
func runsTestMark(part string, role topology.PreviewRole) topology.PreviewMark {
	return topology.PreviewMark{Number: 15, Part: part, Role: role}
}

// runsJSON is runs as the status file carries them, decoded generically.
func runsJSON(t *testing.T, runs any) any {
	t.Helper()
	raw, ok := runs.(json.RawMessage)
	if !ok {
		var err error
		if raw, err = json.Marshal(runs); err != nil {
			t.Fatal(err)
		}
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

// witness: internal/tools/mate_runs.go | cmp.Compare(callers[a.Part], callers[b.Part]) → cmp.Compare(callers[b.Part], callers[a.Part])
// witness: internal/tools/mate_runs.go | slot := map[string]int{mate.RunDev: 0, mate.RunPreview: 1, mate.RunMain: 2} → slot := map[string]int{mate.RunDev: 0, mate.RunPreview: 2, mate.RunMain: 1}
// witness: internal/tools/mate_runs.go | record.AppVersionID == svc.ActiveAppVersion.ID && record.Commit != "" → record.Commit != ""
// witness: internal/tools/mate_runs.go | lease.Branch == "" || lease.Branch == leaseMainBranch → lease.Branch == ""
// witness: internal/tools/mate_runs.go | case r.unread[svc.ID]: → case false:
// witness: internal/tools/mate_runs.go | stage, part, ok := partOf(func(p mateRunPart) bool { return p.dev == dev.Hostname }) → stage, part, ok := partOf(func(p mateRunPart) bool { return p.pool == dev.Hostname })
func TestMateRuns_MRRuns_NamesWhatRunsInItsOrder(t *testing.T) {
	t.Parallel()
	fixture, err := os.ReadFile("testdata/mate-contract/status.runs.json")
	if err != nil {
		t.Fatal(err)
	}
	var contract struct {
		Runs json.RawMessage `json:"runs"`
	}
	if err := json.Unmarshal(fixture, &contract); err != nil {
		t.Fatal(err)
	}
	api, web := runsTestPair("api", "", "apistage"), runsTestPair("app", "webpool", "webstage")
	running := []topology.DevServerState{{Name: "web", Port: 4003, URL: "https://webpool-1df2-4003.prg1.zerops.app", Status: "running"}}
	copies := &mate.CopyStatus{Leases: []mate.LeaseCopyStatus{
		{Alias: "webpool-1", Pool: "webpool", Branch: "main", State: mate.CopyRunning, DevServers: &running},
		{Alias: "webpool-3", Pool: "webpool", Branch: "feature/cart", State: mate.CopyRunning, DevServers: &running},
	}}
	apistage, webstage := runsTestService("apistage", 3000, "v-api-main"), runsTestService("webstage", 80, "v-web-main")
	apic15, webc15 := runsTestService("apic15", 3000, "v-apic15"), runsTestService("webc15", 80, "v-webc15")
	commit := func(c byte) string { return strings.Repeat(string(c), 40) }
	fix := "fix"
	for _, tc := range []struct {
		name string
		read mateRunsRead
		want any
	}{
		{name: "the contract's example", want: contract.Runs, read: mateRunsRead{
			metas: []*workflow.ServiceMeta{web, api}, copies: copies,
			records: map[string]ops.PreviewRecord{
				"apic15-id": {Part: "apistage", AppVersionID: "v-apic15", Commit: commit('a')},
				"webc15-id": {Part: "webstage", AppVersionID: "v-webc15", Commit: commit('b'), Calls: []string{"apistage"}},
			},
			services: []platform.ServiceStack{webstage, apistage, apic15, webc15},
			previews: []ops.PreviewService{
				{Service: apic15, Mark: runsTestMark("apistage", topology.PreviewChanged)},
				{Service: webc15, Mark: runsTestMark("webstage", topology.PreviewCaller)},
			},
			failed: map[string]bool{}, unread: map[string]bool{"webstage-id": true},
			names: map[string]string{"apistage-id": "zcp " + commit('c')},
			addresses: map[string]string{"apic15-id": "https://apic15-1df2-3000.prg1.zerops.app",
				"webc15-id": "https://webc15-1df2.prg1.zerops.app", "apistage-id": "https://apistage-1df2-3000.prg1.zerops.app"},
		}},
		{name: "versions zcp built no commit into", read: mateRunsRead{
			metas:    []*workflow.ServiceMeta{api},
			records:  map[string]ops.PreviewRecord{"apic15-id": {Part: "apistage", AppVersionID: "v-earlier", Commit: commit('a')}},
			services: []platform.ServiceStack{apistage, apic15},
			previews: []ops.PreviewService{{Service: apic15, Mark: runsTestMark("apistage", topology.PreviewChanged)}},
			failed:   map[string]bool{}, unread: map[string]bool{},
			names: map[string]string{"apistage-id": "redeployed by hand"},
			addresses: map[string]string{"apic15-id": "https://apic15-1df2-3000.prg1.zerops.app",
				"apistage-id": "https://apistage-1df2-3000.prg1.zerops.app"},
		}, want: json.RawMessage(`[
			{"slot":"preview","repo":"api","part":"apistage","host":"apic15","change":15,"role":"changed","commit":null,"address":"https://apic15-1df2-3000.prg1.zerops.app","state":"running"},
			{"slot":"main","repo":"api","part":"apistage","host":"apistage","commit":null,"address":"https://apistage-1df2-3000.prg1.zerops.app","state":"running"}
		]`)},
		{name: "a classic dev service off main", read: mateRunsRead{
			metas: []*workflow.ServiceMeta{api},
			copies: &mate.CopyStatus{DevServices: []mate.DevCopyStatus{
				{Hostname: "apidev", State: mate.CopyStopped, Branch: &fix},
			}},
			failed: map[string]bool{}, unread: map[string]bool{},
		}, want: json.RawMessage(`[
			{"slot":"dev","repo":"api","part":"apistage","host":"apidev","branch":"fix","commit":null,"state":"asleep"}
		]`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := mateRunsOf(tc.read, nil)
			if !reflect.DeepEqual(runsJSON(t, got), runsJSON(t, tc.want)) {
				raw, _ := json.Marshal(got)
				t.Fatalf("runs = %s\nwant %s", raw, tc.want)
			}
		})
	}
}

// witness: internal/tools/mate_runs.go | if read.processes, read.err = p.client.GetProjectProcessesDirect(ctx, p.projectID); read.err != nil { → if _, read.err = p.client.GetProjectProcessesDirect(ctx, p.projectID); read.err != nil {
func TestMateRuns_MRPush_PublishesWhatZeropsPushes(t *testing.T) {
	t.Parallel()
	path, stateDir := filepath.Join(t.TempDir(), "status.json"), t.TempDir()
	if err := workflow.WriteServiceMeta(stateDir, runsTestPair("api", "", "apistage")); err != nil {
		t.Fatal(err)
	}
	preview := func(status string) []platform.ServiceStack {
		apic15 := runsTestService("apic15", 3000, "v-apic15")
		apic15.Status = platform.ReadServiceStatus(status)
		return []platform.ServiceStack{runsTestService("apistage", 3000, "v-api-main"), apic15}
	}
	deploy := platform.Process{ID: "redeploy", ActionName: "stack.deploy.backup", Status: platform.ProcessStatusRunning,
		ServiceStacks: []platform.ServiceStackRef{{ID: "apic15-id"}}}
	ended := deploy
	ended.Status = platform.ProcessStatusFinished
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project", SubdomainHost: runsTestSubdomainHost}).
		WithServices(preview("ACTIVE")).
		WithServiceEnv("apic15-id", []platform.ServiceEnvVar{{Key: topology.PreviewMarkKey, Content: runsTestMark("apistage", topology.PreviewChanged).Encode()}})
	p := mateRuns{client: mock, projectID: "project", stateDir: stateDir, statusPath: path, log: func(line string) { t.Error(line) }}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		wakes := make(chan struct{})
		go p.keep(ctx, func(context.Context) <-chan struct{} { return wakes })
		// A person stops the preview in Zerops, then redeploys it: zcp
		// started neither.
		for _, step := range []struct {
			name, status   string
			process        platform.Process
			state, address string
		}{
			{"stopped", "STOPPED", ended, mate.RunAsleep, "https://apic15-1df2-3000.prg1.zerops.app"},
			{"a redeploy runs", "ACTIVE", deploy, mate.RunBuilding, "https://apic15-1df2-3000.prg1.zerops.app"},
			{"the redeploy ended", "ACTIVE", ended, mate.RunRunning, "https://apic15-1df2-3000.prg1.zerops.app"},
		} {
			mock.WithProjectProcesses([]platform.Process{step.process}).WithServices(preview(step.status))
			wakes <- struct{}{}
			synctest.Wait()
			status, err := mate.ReadStatus(path)
			if err != nil || status.Runs == nil {
				t.Fatalf("%s: the status file holds no runs (%v)", step.name, err)
			}
			i := slices.IndexFunc(*status.Runs, func(run mate.Run) bool { return run.Host == "apic15" })
			if i < 0 || (*status.Runs)[i].State != step.state || (*status.Runs)[i].Address != step.address {
				t.Fatalf("%s: runs = %+v, want apic15 %s at %q", step.name, *status.Runs, step.state, step.address)
			}
		}
	})
}

// witness: internal/tools/mate_runs.go | run.State, run.Address, run.Commit = mate.RunUnknown, "", nil → run.State, run.Address, run.Commit = mate.RunUnknown, run.Address, nil
// witness: internal/tools/mate_runs.go | if run.Slot != mate.RunDev { → if run.Slot == mate.RunPreview {
func TestMateRuns_MRBoot_UnreadZeropsLeavesNoAddress(t *testing.T) {
	t.Parallel()
	stateDir, path := t.TempDir(), filepath.Join(t.TempDir(), "status.json")
	if err := workflow.WriteServiceMeta(stateDir, runsTestPair("api", "", "apistage")); err != nil {
		t.Fatal(err)
	}
	commit := strings.Repeat("a", 40)
	before := []mate.Run{
		{Slot: mate.RunPreview, Repo: "api", Part: "apistage", Host: "apic15", Change: 15, Role: "changed",
			Commit: &commit, Address: "https://apic15-1df2-3000.prg1.zerops.app", State: mate.RunRunning},
		{Slot: mate.RunMain, Repo: "api", Part: "apistage", Host: "apistage", Commit: &commit, Address: "https://apistage-1df2-3000.prg1.zerops.app", State: mate.RunRunning},
	}
	if err := mate.UpdateRuns(path, func([]mate.Run) []mate.Run { return before }); err != nil {
		t.Fatal(err)
	}
	live := map[string]string{"ZCP_MATE_ENABLED": "1", "serviceId": "service", "projectId": "project"}
	unanswered, cancel := context.WithCancel(t.Context())
	cancel()
	PublishMateRunsAtBoot(unanswered, func() func(string) string { return func(key string) string { return live[key] } }, stateDir, path, func(string) {})
	want := []mate.Run{
		{Slot: mate.RunPreview, Repo: "api", Part: "apistage", Host: "apic15", Change: 15, Role: "changed", State: mate.RunUnknown},
		{Slot: mate.RunMain, Repo: "api", Part: "apistage", Host: "apistage", State: mate.RunUnknown},
	}
	status, err := mate.ReadStatus(path)
	if err != nil || status.Runs == nil || !reflect.DeepEqual(runsJSON(t, *status.Runs), runsJSON(t, want)) {
		t.Fatalf("after boot the status file holds %+v (%v), want %+v", status.Runs, err, want)
	}
}

// runsTestState is HQ's answer to the Mate's state read with mate's fields,
// decoded as zcp decodes HQ's answer.
func runsTestState(t *testing.T, fields string) hq.MateRead {
	t.Helper()
	id := hq.Identity{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"}
	id.State = hq.NewHQMateStateSource(hqtest.StateHQ(`{"projectId":"project","rev":1,"chief":null,"appId":"app",`+
		`"repos":[{"name":"api","mainHead":null}],`+fields+`}`, nil), id, filepath.Join(t.TempDir(), "state.json"))
	read := id.ReadMate(hq.MatePartRepos, hq.MatePartChanges, hq.MatePartPreviewBuilds)
	if err := read.Err(); err != nil {
		t.Fatalf("the test state was not heard: %v", err)
	}
	return read
}

// witness: internal/tools/preview_pass.go | b.State == hq.PreviewBuildQueued || b.State == hq.PreviewBuildBuilding → b.State == hq.PreviewBuildBuilding
// witness: internal/tools/preview_pass.go | case change == nil, change.Settled(): → case change != nil && change.Settled():
// witness: internal/tools/preview_pass.go | case change == nil, change.Settled(): → case change == nil, change.State == hq.ChangeMerged:
// witness: internal/tools/preview_pass.go | change, err := read.Change(number) → change, err := read.Change(number + 1)
// witness: internal/tools/preview_pass.go | case err != nil, change == nil && read.Patched(): → case err != nil:
func TestPreviewPass_MRPass_KeepsStopsOrDeletesByTheChange(t *testing.T) {
	t.Parallel()
	change := func(state, previews string) string {
		return `{"number":15,"repos":[{"repo":"api","head":null}],"branch":"cart","state":"` + state + `","previews":"` + previews + `"}`
	}
	// A caller's preview runs in a part outside the change's repository.
	inWeb := `{"number":15,"repos":[{"repo":"web","head":null}],"branch":"cart","state":"open","previews":"run"}`
	build := func(state string) string {
		return `{"id":"build-1","number":15,"repos":[{"repo":"api","head":"` + hqtest.PreviewHead + `"}],"origin":"accept","state":"` + state + `","at":"2026-12-09T15:00:00Z"}`
	}
	for _, tc := range []struct {
		name string
		read hq.MateRead
		live bool
		want previewFate
	}{
		{"open with previews running", runsTestState(t, `"changes":[`+change("open", "run")+`],"previewBuilds":[]`), true, previewKeep},
		{"open with previews stopped", runsTestState(t, `"changes":[`+change("open", "stop")+`],"previewBuilds":[]`), true, previewStop},
		{"merged", runsTestState(t, `"changes":[`+change("merged", "")+`],"previewBuilds":[]`), true, previewDelete},
		{"closed", runsTestState(t, `"changes":[`+change("closed", "")+`],"previewBuilds":[]`), false, previewDelete},
		{"absent from changes read whole", runsTestState(t, `"changes":[],"previewBuilds":[]`), true, previewDelete},
		{"absent from a read patched since", patchedRead(runsTestState(t, `"changes":[],"previewBuilds":[]`)), true, previewKeep},
		{"absent from changes not read whole", runsTestState(t, `"changes":[{"repos":[{"repo":"api"}],"number":"16"}],"previewBuilds":[]`), true, previewKeep},
		{"absent while another repository's changes went unread", runsTestState(t, `"changes":[{"repos":[{"repo":"web"}],"number":"16"}],"previewBuilds":[]`), true, previewKeep},
		{"open in the repository of another part", runsTestState(t, `"changes":[`+inWeb+`],"previewBuilds":[]`), true, previewKeep},
		{"merged while its build is queued", runsTestState(t, `"changes":[`+change("merged", "")+`],"previewBuilds":[`+build("queued")+`]`), true, previewKeep},
		{"stopped while its build runs", runsTestState(t, `"changes":[`+change("open", "stop")+`],"previewBuilds":[`+build("building")+`]`), true, previewKeep},
		{"merged with the builds unread", runsTestState(t, `"changes":[`+change("merged", "")+`],"previewBuilds":"unread"`), true, previewKeep},
		{"a read HQ did not answer", hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}, true, previewKeep},
	} {
		if got := previewFateOf(tc.read, 15, tc.live, false); got != tc.want {
			t.Errorf("%s: fate = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// witness: internal/tools/preview_pass.go | case change.Previews != hq.PreviewsRun: → case false:
// witness: internal/tools/preview_pass.go | if preview.Mark.Number == wake.Number && svc.Status → if svc.Status
// witness: internal/tools/preview_pass.go | svc.Status.Is(platform.ServiceStatusStopped) && → true &&
// witness: internal/tools/preview_pass.go | if worked[wake.Delivery] || slices.Contains(works, wake.Delivery) { → if slices.Contains(works, wake.Delivery) {
func TestPreviewPass_MRWake_AWakeStartsItsChangesStoppedPreviews(t *testing.T) {
	t.Parallel()
	change := func(number int, previews string) hq.MateChange {
		return hq.MateChange{Number: number, State: hq.ChangeOpen, Previews: previews, Repos: []hq.ChangeRepo{{Repo: "api"}}}
	}
	draft := change(16, hq.PreviewsStop)
	draft.Branch = "mate/p/16"
	read := hq.HeardMateRead(hq.MateFacts{Changes: []hq.MateChange{
		change(15, hq.PreviewsRun), draft, change(17, hq.PreviewsRun), change(18, hq.PreviewsRun),
		{Number: 19, State: hq.ChangeMerged, Repos: []hq.ChangeRepo{{Repo: "api"}}},
	}})
	preview := func(name string, number int, live bool) ops.PreviewService {
		svc := runsTestService(name, 3000, "v-"+name)
		if !live {
			svc.Status = platform.ReadServiceStatus("STOPPED")
		}
		return ops.PreviewService{Service: svc, Mark: topology.PreviewMark{Number: number, Part: "apistage", Role: topology.PreviewChanged}}
	}
	previews := []ops.PreviewService{
		preview("apic15", 15, false), preview("webc15", 15, false), preview("dbc15", 15, true),
		preview("apic16", 16, false), preview("apic17", 17, false), preview("apic18", 18, false), preview("apic19", 19, false),
	}
	wakes := []hq.MateWake{
		{Delivery: "w0", Number: 18}, {Delivery: "w1", Number: 15}, {Delivery: "w2", Number: 16},
		{Delivery: "w3", Number: 19}, {Delivery: "w4", Number: 99}, {Delivery: "w1", Number: 15},
	}
	start, drafts, works, waits := previewWakes(read.WithWakes(wakes), map[string]bool{"w0": true}, previews)
	if len(waits) != 0 {
		t.Errorf("waits %v, want none: every wake's change was read", waits)
	}
	started := make([]string, 0, len(start))
	for _, svc := range start {
		started = append(started, svc.Name)
	}
	if want := []string{"apic15", "webc15"}; !slices.Equal(started, want) {
		t.Errorf("started %v, want %v: the woken change's stopped previews, nothing of another change or one with previews stopped", started, want)
	}
	if want := []string{"w1", "w2", "w3", "w4"}; !slices.Equal(works, want) {
		t.Errorf("worked %v, want %v: every wake not worked before, once", works, want)
	}
	if want := []string{"mate/p/16"}; !slices.Equal(drafts, want) {
		t.Errorf("drafts %v, want %v: a woken change whose previews stop wakes its Draft's pools, never its previews", drafts, want)
	}
}

// A wake is worked once its change is read: while HQ's read cannot tell what
// the woken change is, the wake starts nothing and waits for the next read.
// witness: internal/tools/preview_pass.go | if changeErr != nil { → if false {
func TestPreviewPass_MRWakeUnread_AnUnreadChangeKeepsItsWake(t *testing.T) {
	t.Parallel()
	previews := []ops.PreviewService{{Service: func() platform.ServiceStack {
		svc := runsTestService("apic15", 3000, "v-apic15")
		svc.Status = platform.ReadServiceStatus("STOPPED")
		return svc
	}(), Mark: topology.PreviewMark{Number: 15, Part: "apistage", Role: topology.PreviewChanged}}}
	for name, fields := range map[string]string{
		"its entry unread":   `"changes":[{"number":15,"repos":[{"repo":"api"}],"branch":"f","state":"open","previews":"run","previewBuild":"foreign"}]`,
		"the changes unread": `"changes":{}`,
	} {
		read := runsTestState(t, fields)
		start, drafts, works, waits := previewWakes(read.WithWakes([]hq.MateWake{{Delivery: "w1", Number: 15}}), map[string]bool{}, previews)
		if len(start) != 0 || len(drafts) != 0 || len(works) != 0 || len(waits) != 1 || !strings.Contains(waits[0], "#15") {
			t.Errorf("%s: started %d, drafts %v, worked %v, waits %v; want the wake kept and said to wait", name, len(start), drafts, works, waits)
		}
	}
}

// A wake travels with the read taken once the state file named it: a read
// taken before the wake carries none, so a pass on it consumes nothing, and
// the read that saw it, read whole or patched, carries it with its change.
// witness: internal/tools/mate_state_reads.go | answer := read().WithWakes(names.Wakes()) → answer := read()
// witness: internal/tools/mate_state_reads.go | handAll(patched.WithWakes(names.Wakes())) → handAll(patched)
func TestPreviewPass_MRWakeRead_AWakeTravelsOnlyWithTheReadThatSawIt(t *testing.T) {
	t.Parallel()
	before := hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: "api"}}, Changes: []hq.MateChange{}})
	after := hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: "api"}}, Changes: []hq.MateChange{
		{Number: 15, State: hq.ChangeOpen, Previews: hq.PreviewsRun, Branch: "f", Repos: []hq.ChangeRepo{{Repo: "api"}}}}})
	previews := []ops.PreviewService{{Service: func() platform.ServiceStack {
		svc := runsTestService("apic15", 3000, "v-apic15")
		svc.Status = platform.ReadServiceStatus("STOPPED")
		return svc
	}(), Mark: topology.PreviewMark{Number: 15, Part: "apistage", Role: topology.PreviewChanged}}}
	for name, files := range map[string][2]string{
		"read whole": {`"wake":[]`, `"wake":[{"delivery":"w1","number":15}]`},
		"patched": {`"wake":[],"deliveries":[]`,
			`"wake":[{"delivery":"w1","number":15}],"deliveries":[{"delivery":"w1","type":"wake","number":15,"previews":"run","branch":"f"}]`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				file := mateStateTestFile(t)
				file.name(files[0])
				answer := before
				changed := make(chan struct{})
				preview := make(chan hq.MateRead, 1)
				go shareMateState(ctx, changed, file.named, func() hq.MateRead { return answer }, noBuildRead, func(string) {}, []chan hq.MateRead{preview})
				synctest.Wait()
				stale := <-preview
				answer = after
				file.name(files[1])
				changed <- struct{}{}
				synctest.Wait()
				fresh := <-preview
				if start, _, works, _ := previewWakes(stale, map[string]bool{}, previews); len(start) != 0 || len(works) != 0 {
					t.Errorf("the read taken before the wake started %d and worked %v; want nothing, the wake kept", len(start), works)
				}
				start, _, works, _ := previewWakes(fresh, map[string]bool{}, previews)
				if len(start) != 1 || start[0].Name != "apic15" || !slices.Equal(works, []string{"w1"}) {
					t.Errorf("the read that saw the wake started %d and worked %v; want apic15 started and w1 worked", len(start), works)
				}
			})
		})
	}
}

// witness: internal/tools/preview_pass.go | if main == "" || stage.SetupName == "" || i < 0 || !services[i].HasDeployedCode() { → if main == "" || stage.SetupName == "" || i < 0 {
// witness: internal/tools/preview_pass.go | found.seen != seenAbsent { → found.seen == seenActive || found.seen == seenLive {
// witness: internal/tools/preview_pass.go | return topology.VersionBuiltFrom(name, commit), true → return topology.AppVersionCommit(name) == commit, true
func TestPreviewPass_MRMains_DeploysMainWhereNoVersionOfItIs(t *testing.T) {
	t.Parallel()
	main := strings.Repeat("c", 40)
	built := func(name, version string) platform.ServiceStack {
		svc := runsTestService(name, 3000, version)
		svc.ProjectID = "project"
		return svc
	}
	unborn := built("newstage", "")
	unborn.ActiveAppVersion = nil
	stages := []struct {
		svc      platform.ServiceStack
		versions []platform.AppVersionEvent
		deployed bool
	}{
		{built("oldstage", "v-old"), []platform.AppVersionEvent{{ID: "v-old", Status: platform.AppVersionStatusActive, Name: "zcp " + strings.Repeat("b", 40)}}, true},
		{built("runstage", "v-run"), []platform.AppVersionEvent{{ID: "v-run", Status: platform.AppVersionStatusActive, Name: "zcp " + main}}, false},
		{built("failstage", "v-old2"), []platform.AppVersionEvent{
			{ID: "v-fail", Status: platform.BuildStatusDeployFailed, Name: "zcp " + main},
			{ID: "v-old2", Status: platform.AppVersionStatusActive, Name: "zcp " + strings.Repeat("b", 40)}}, false},
		{built("buildstage", "v-old3"), []platform.AppVersionEvent{
			{ID: "v-build", Status: platform.BuildStatusBuilding, Name: "zcp " + main},
			{ID: "v-old3", Status: platform.AppVersionStatusActive, Name: "zcp " + strings.Repeat("b", 40)}}, false},
		{built("standstage", "v-stand"), []platform.AppVersionEvent{{ID: "v-stand", Status: platform.AppVersionStatusActive, Name: "main " + main[:7]}}, false},
		{built("barestage", "v-bare"), []platform.AppVersionEvent{{ID: "v-bare", Status: platform.AppVersionStatusActive, Name: main}}, false},
		{built("dirtystage", "v-dirty"), []platform.AppVersionEvent{{ID: "v-dirty", Status: platform.AppVersionStatusActive, Name: "main " + main[:7] + "-dirty"}}, true},
		{unborn, nil, false},
	}
	meta := runsTestPair("api", "", "")
	meta.Stages = nil
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).
		WithProjectProcesses([]platform.Process{{ID: "build", ActionName: "stack.build", Status: platform.ProcessStatusRunning,
			ServiceStacks: []platform.ServiceStackRef{{ID: "buildstage-id"}}, AppVersion: &platform.ProcessAppVersion{ID: "v-build", Name: "zcp " + main}}})
	services := make([]platform.ServiceStack, 0, len(stages))
	events := make([]platform.AppVersionEvent, 0, len(stages))
	var want []string
	for _, stage := range stages {
		meta.Stages = append(meta.Stages, topology.StageRef{Hostname: stage.svc.Name, SetupName: "api"})
		services = append(services, stage.svc)
		for i := range stage.versions {
			stage.versions[i].ServiceStackID = stage.svc.ID
		}
		mock.WithServiceAppVersions(stage.svc.ID, stage.versions)
		events = append(events, stage.versions...)
		if stage.deployed {
			want = append(want, stage.svc.Name)
		}
	}
	mock.WithServices(services).WithAppVersionEvents(events)
	stateDir := t.TempDir()
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	// HQ's identity names no organisation, so no deploy source opens: each
	// deploy the pass starts ends in its answer, naming its stage.
	d := devGitDeps{client: mock, stateDir: stateDir, rt: runtime.Info{ProjectID: "project",
		HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"}}}
	app := "app"
	read := hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}}})
	lines := keepMainsOnMain(t.Context(), d, read, app, services)
	deployed := make([]string, 0, len(lines))
	for _, line := range lines {
		stage, ok := strings.CutPrefix(line, "could not deploy main to ")
		if !ok {
			t.Fatalf("the pass answered %q", line)
		}
		stage, _, _ = strings.Cut(stage, ":")
		deployed = append(deployed, stage)
	}
	if !slices.Equal(deployed, want) {
		t.Fatalf("main was deployed to %v, want %v", deployed, want)
	}
}

// heldReads holds every read of a service until release closes, counting the
// reads begun: CommitDeploy's first call, so each deploy the pass runs at once
// waits there.
type heldReads struct {
	*platform.Mock
	release chan struct{}
	mu      sync.Mutex
	begun   int
}

func (h *heldReads) GetService(ctx context.Context, serviceID string) (*platform.ServiceStack, error) {
	h.mu.Lock()
	h.begun++
	h.mu.Unlock()
	<-h.release
	return h.Mock.GetService(ctx, serviceID)
}

// witness: internal/tools/preview_pass.go | slots := make(chan struct{}, buildsAtOnce) → slots := make(chan struct{}, 1)
// witness: internal/tools/preview_pass.go | slots := make(chan struct{}, buildsAtOnce) → slots := make(chan struct{}, buildsAtOnce+1)
func TestPreviewPass_MRTogether_MainsDeployAtMostFiveAtOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		main, older := strings.Repeat("c", 40), strings.Repeat("b", 40)
		meta := runsTestPair("api", "", "")
		meta.Stages = nil
		services := make([]platform.ServiceStack, 0, 6)
		events := make([]platform.AppVersionEvent, 0, 6)
		mock := platform.NewMock().WithProject(&platform.Project{ID: "project"})
		for n := range 6 {
			svc := runsTestService(fmt.Sprintf("stage%d", n), 3000, fmt.Sprintf("v-%d", n))
			svc.ProjectID = "project"
			version := []platform.AppVersionEvent{{ID: svc.ActiveAppVersion.ID, ServiceStackID: svc.ID, Status: platform.AppVersionStatusActive, Name: "zcp " + older}}
			mock.WithServiceAppVersions(svc.ID, version)
			services, events = append(services, svc), append(events, version...)
			meta.Stages = append(meta.Stages, topology.StageRef{Hostname: svc.Name, SetupName: "api"})
		}
		mock.WithServices(services).WithAppVersionEvents(events)
		stateDir := t.TempDir()
		if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
			t.Fatal(err)
		}
		client := &heldReads{Mock: mock, release: make(chan struct{})}
		d := devGitDeps{client: client, stateDir: stateDir, rt: runtime.Info{ProjectID: "project",
			HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"}}}
		app := "app"
		read := hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}}})
		done := make(chan []string)
		go func() { done <- keepMainsOnMain(t.Context(), d, read, app, services) }()
		synctest.Wait()
		client.mu.Lock()
		begun := client.begun
		client.mu.Unlock()
		if begun != 5 {
			t.Errorf("%d of six main's previews began their deploy at once, want five", begun)
		}
		close(client.release)
		// HQ's identity names no organisation, so no deploy source opens:
		// every deploy ends in its answer, in the stages' order.
		lines := <-done
		deployed := make([]string, 0, len(lines))
		for _, line := range lines {
			stage, _, _ := strings.Cut(strings.TrimPrefix(line, "could not deploy main to "), ":")
			deployed = append(deployed, stage)
		}
		if want := []string{"stage0", "stage1", "stage2", "stage3", "stage4", "stage5"}; !slices.Equal(deployed, want) {
			t.Errorf("main was deployed to %v, want %v", deployed, want)
		}
	})
}

// witness: internal/tools/mate_runs.go | 		return mate.RunWaking → 		return mate.RunAsleep
// witness: internal/ops/stage_deploy.go | process.ActionName == actionStackStart && touches(process, serviceID) → process.ActionName == actionStackStart
func TestMateRuns_MRWaking_AStartRunningOnAPreviewIsWaking(t *testing.T) {
	t.Parallel()
	stopped := func(name string) platform.ServiceStack {
		svc := runsTestService(name, 3000, "v-"+name)
		svc.Status = platform.ReadServiceStatus("STOPPED")
		return svc
	}
	process := func(action, status string, services ...string) platform.Process {
		p := platform.Process{ID: action + "-" + services[0], ActionName: action, Status: status}
		for _, svc := range services {
			p.ServiceStacks = append(p.ServiceStacks, platform.ServiceStackRef{ID: svc + "-id"})
		}
		return p
	}
	read := mateRunsRead{failed: map[string]bool{}, unread: map[string]bool{}, processes: []platform.Process{
		process("stack.start", platform.ProcessStatusRunning, "apic15", "apistage"),
		process("stack.start", platform.ProcessStatusFinished, "webc15"),
		process("stack.start", platform.ProcessStatusPending, "apic16"),
		process("stack.build", platform.ProcessStatusRunning, "apic16"),
	}}
	for _, tc := range []struct {
		svc  platform.ServiceStack
		want string
	}{
		{stopped("apic15"), mate.RunWaking},
		{stopped("apistage"), mate.RunWaking},
		{stopped("webc15"), mate.RunAsleep},
		{stopped("webc16"), mate.RunAsleep},
		{stopped("apic16"), mate.RunBuilding},
	} {
		if got := read.stateOf(&tc.svc); got != tc.want {
			t.Errorf("%s: state = %s, want %s", tc.svc.Name, got, tc.want)
		}
	}
}

// witness: internal/tools/mate_runs.go | read.addresses[svc.ID] = ops.SubdomainAddress(ctx, p.client, subdomainHost, &svc, port.Port) → read.addresses[svc.ID] = ops.BuildSubdomainURL(svc.Name, subdomainHost, port.Port)
// witness: internal/tools/mate_runs.go | 		if svc.SubdomainAccess { → 		if true {
func TestMateRuns_MRAddress_AnEnabledSubdomainIsTheRunsAddress(t *testing.T) {
	t.Parallel()
	path, stateDir := filepath.Join(t.TempDir(), "status.json"), t.TempDir()
	if err := workflow.WriteServiceMeta(stateDir, runsTestPair("appdev", "", "appstage")); err != nil {
		t.Fatal(err)
	}
	advertised := func(url string) []platform.ServiceEnvVar {
		return []platform.ServiceEnvVar{{Key: "zeropsSubdomain", Content: url}}
	}
	appc7, appc8, appstage := runsTestService("appc7", 3000, "v7"), runsTestService("appc8", 3000, "v8"), runsTestService("appstage", 3000, "vm")
	appc8.SubdomainAccess = false
	mark := func(number int) platform.ServiceEnvVar {
		return platform.ServiceEnvVar{Key: topology.PreviewMarkKey, Content: topology.PreviewMark{Number: number, Part: "appstage", Role: topology.PreviewChanged}.Encode()}
	}
	// The project answers its subdomain host as a bare prefix: each address
	// comes from the service's own advertised list.
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project", SubdomainHost: "1df2"}).
		WithServices([]platform.ServiceStack{appstage, appc7, appc8}).
		WithServiceEnv("appc7-id", append(advertised("https://appc7-1df2-3000.prg1.zerops.app"), mark(7))).
		WithServiceEnv("appc8-id", append(advertised("https://appc8-1df2-3000.prg1.zerops.app"), mark(8))).
		WithServiceEnv("appstage-id", advertised("https://appstage-1df2-3000.prg1.zerops.app"))
	p := mateRuns{client: mock, projectID: "project", stateDir: stateDir, statusPath: path, log: func(line string) { t.Error(line) }}
	p.publish(t.Context())
	status, err := mate.ReadStatus(path)
	if err != nil || status.Runs == nil {
		t.Fatalf("the status file holds no runs (%v)", err)
	}
	want := map[string]string{
		"appc7":    "https://appc7-1df2-3000.prg1.zerops.app",
		"appc8":    "",
		"appstage": "https://appstage-1df2-3000.prg1.zerops.app",
	}
	for _, run := range *status.Runs {
		if address, ok := want[run.Host]; !ok || run.Address != address {
			t.Errorf("%s (%s) address = %q, want %q", run.Host, run.Slot, run.Address, address)
		}
		delete(want, run.Host)
	}
	if len(want) > 0 {
		t.Errorf("runs lack %v", want)
	}
}

// witness: internal/tools/preview_pass.go | return []string{fmt.Sprintf("kept every preview as it is: %v", err)} → return nil
func TestPreviewPass_MRPassUnread_AnUnansweredReadActsOnNothingAndSaysWhy(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project"})
	d := devGitDeps{client: mock, stateDir: t.TempDir(), rt: runtime.Info{ProjectID: "project"}}
	read := hq.MateRead{Cause: errors.New("hq unavailable")}
	lines := previewPass(t.Context(), d, read, map[string]bool{}, map[string]int{}, func() {})
	if want := []string{"kept every preview as it is: the Mate's state was not read from HQ: hq unavailable"}; !slices.Equal(lines, want) {
		t.Fatalf("lines %q, want %q", lines, want)
	}
	if n := mock.CallCount("DeleteService") + mock.CallCount("StopService"); n != 0 {
		t.Fatalf("%d stops or deletes on an unread pass", n)
	}
}

// witness: internal/tools/preview_pass.go | if acted { → if !acted {
// witness: internal/tools/preview_pass.go | 		acted = true → 		acted = false
// witness: internal/tools/review_build_run.go | if r.work.published != nil { → if r.work.published == nil {
func TestPreviewPass_MRWritten_RunsAreWrittenOnceThePassOrABuildActed(t *testing.T) {
	t.Parallel()
	t.Run("the pass", func(t *testing.T) {
		t.Parallel()
		main, older := strings.Repeat("c", 40), strings.Repeat("b", 40)
		stage, preview := runsTestService("apistage", 3000, "v-old"), runsTestService("apic15", 3000, "v-15")
		stage.ProjectID, preview.ProjectID = "project", "project"
		mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices([]platform.ServiceStack{stage, preview}).
			WithServiceEnv("apic15-id", []platform.ServiceEnvVar{{Key: topology.PreviewMarkKey, Content: runsTestMark("apistage", topology.PreviewChanged).Encode()}}).
			WithServiceAppVersions("apistage-id", []platform.AppVersionEvent{{ID: "v-old", ServiceStackID: "apistage-id", Status: platform.AppVersionStatusActive, Name: "zcp " + older}}).
			WithAppVersionEvents([]platform.AppVersionEvent{{ID: "v-old", ServiceStackID: "apistage-id", Status: platform.AppVersionStatusActive, Name: "zcp " + older}})
		stateDir := t.TempDir()
		if err := workflow.WriteServiceMeta(stateDir, runsTestPair("api", "", "apistage")); err != nil {
			t.Fatal(err)
		}
		app := "app"
		read := hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}},
			Changes: []hq.MateChange{{Number: 15, State: hq.ChangeMerged, Repos: []hq.ChangeRepo{{Repo: "api"}}}}, PreviewBuilds: []hq.PreviewBuild{}})
		d := devGitDeps{client: mock, stateDir: stateDir, rt: runtime.Info{ProjectID: "project",
			HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"}}}
		var at []string
		lines := previewPass(t.Context(), d, read, map[string]bool{}, map[string]int{}, func() {
			at = append(at, fmt.Sprintf("deleted %d, main read %d", mock.CallCount("DeleteService"), mock.CallCount("GetService")))
		})
		if want := []string{"deleted 1, main read 0"}; !slices.Equal(at, want) {
			t.Fatalf("runs written at %v, want %v: once the delete ended, before main's preview is looked at", at, want)
		}
		// HQ's identity names no organisation, so the deploy the pass then
		// starts ends in its answer.
		if !slices.ContainsFunc(lines, func(line string) bool { return strings.HasPrefix(line, "could not deploy main to apistage") }) {
			t.Fatalf("the pass did not go on to main's preview after writing the runs: %v", lines)
		}
	})
	t.Run("a build", func(t *testing.T) {
		t.Parallel()
		var order []string
		hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/finish") {
				order = append(order, "finish")
				return previewTestAnswer(`{"buildId":"build-1","state":"unavailable"}`), nil
			}
			return nil, fmt.Errorf("unexpected %s", req.URL.Path)
		})
		report := previewReport{hq: hqc, buildID: "build-1", waits: &previewWaits{}, last: hq.PreviewBuildProgress{TakeID: "take-1"}}
		run := previewTestRun(t, previewTestDeps(t), &report, reviewTestSource{})
		run.work.published = func() { order = append(order, "runs") }
		if _, err := run.build(t.Context(), nil, hq.PreviewBuildFinish{TakeID: "take-1", Parts: []hq.PreviewBuildPart{}}); err != nil {
			t.Fatal(err)
		}
		if want := []string{"finish", "runs"}; !slices.Equal(order, want) {
			t.Fatalf("a build did %v, want %v", order, want)
		}
	})
}

// patchedRead is read patched by the end of a change it does not list.
func patchedRead(read hq.MateRead) hq.MateRead {
	patched, _ := read.Delivered(hq.MateDelivery{Type: hq.DeliveryMerged, Repo: "api", Sha: hqtest.PreviewHead}, nil)
	return patched
}

// witness: internal/tools/preview_pass.go | if i >= 0 && len(pending[wakes[i].Number]) > 0 { → if i >= 0 && false {
// witness: internal/tools/preview_pass.go | say(svc.ID, fmt.Sprintf("%s's %s %s", svc.Name, verb, outcome)) → _ = verb
func TestPreviewPass_MRWakeStart_AWakeWhoseStartDidNotFinishIsWorkedAgain(t *testing.T) {
	t.Parallel()
	preview := func(name string, number int) ops.PreviewService {
		svc := runsTestService(name, 3000, "v-"+name)
		svc.Status = platform.ReadServiceStatus("STOPPED")
		return ops.PreviewService{Service: svc, Mark: topology.PreviewMark{Number: number, Part: "apistage", Role: topology.PreviewChanged}}
	}
	previews := []ops.PreviewService{preview("apic15", 15), preview("webc15", 15), preview("apic16", 16)}
	starts := []platform.ServiceStack{previews[0].Service, previews[1].Service, previews[2].Service}
	mock := platform.NewMock().
		WithProcess(&platform.Process{ID: "start-apic15", Status: platform.ProcessStatusFinished}).
		WithProcess(&platform.Process{ID: "start-webc15", Status: platform.ProcessStatusFailed}).
		WithProcess(&platform.Process{ID: "start-apic16", Status: platform.ProcessStatusFinished})
	d := devGitDeps{client: mock}
	start := func(_ context.Context, id string) (*platform.Process, error) {
		for _, svc := range starts {
			if svc.ID == id {
				return &platform.Process{ID: "start-" + svc.Name, Status: platform.ProcessStatusPending}, nil
			}
		}
		return nil, fmt.Errorf("no service %s", id)
	}
	lines, unstarted := previewProcesses(t.Context(), d, starts, "start", start, nil)
	wakes := []hq.MateWake{{Delivery: "w1", Number: 15}, {Delivery: "w2", Number: 16}}
	done, _ := previewWakesDone([]string{"w1", "w2"}, wakes, previews, unstarted, map[string]int{})
	if want := []string{"w2"}; !slices.Equal(done, want) {
		t.Errorf("wakes done %v, want %v: a wake whose start failed is worked again by the next pass", done, want)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "webc15") {
		t.Errorf("the pass said %q, want one line naming webc15's start", lines)
	}
}

// witness: internal/tools/preview_pass.go | if slices.Contains(unstarted, svc.ID) || svc.Status.Is(platform.ServiceStatusStarting) { → if slices.Contains(unstarted, svc.ID) {
// witness: internal/tools/preview_pass.go | if tries[delivery] < wakeTries { → if true {
func TestPreviewPass_MRWakeBound_AWakeWhoseStartIsUnseenWaitsAtMostItsPasses(t *testing.T) {
	t.Parallel()
	starting := runsTestService("apic15", 3000, "v-apic15")
	starting.Status = platform.ReadServiceStatus("STARTING")
	previews := []ops.PreviewService{{Service: starting, Mark: topology.PreviewMark{Number: 15, Part: "apistage", Role: topology.PreviewChanged}}}
	wakes := []hq.MateWake{{Delivery: "w1", Number: 15}}
	tries := map[string]int{}
	for pass := 1; pass < 3; pass++ {
		if done, lines := previewWakesDone([]string{"w1"}, wakes, previews, nil, tries); len(done) != 0 || len(lines) != 0 {
			t.Fatalf("pass %d worked %v (%q) while apic15 reads starting: a start in flight whose end no pass saw is worked again", pass, done, lines)
		}
	}
	done, lines := previewWakesDone([]string{"w1"}, wakes, previews, nil, tries)
	if !slices.Equal(done, []string{"w1"}) || len(lines) != 1 || !strings.Contains(lines[0], "apic15") {
		t.Errorf("the third pass worked %v and said %q, want w1 given up with a line naming apic15: a wake that never starts is retried without bound", done, lines)
	}
	if _, kept := tries["w1"]; kept {
		t.Errorf("a given-up wake keeps its count %d", tries["w1"])
	}
}
