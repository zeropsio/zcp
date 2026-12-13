package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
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

// wakingRead is read as shareMateState hands it with the wakes of numbers,
// delivered w1, w2, ... before HQ was asked.
func wakingRead(t *testing.T, read hq.MateRead, numbers ...int) hq.MateRead {
	t.Helper()
	file := mateStateTestFile(t)
	deliveries := make([]string, 0, len(numbers))
	for i, number := range numbers {
		deliveries = append(deliveries, fmt.Sprintf(`{"delivery":"w%d","type":"wake","number":%d}`, i+1, number))
	}
	file.name(`"deliveries":[` + strings.Join(deliveries, ",") + `]`)
	return file.seen(func() hq.MateRead { return read })(file.named(), nil)
}

// witness: internal/tools/preview_wake.go | case change.Previews != hq.PreviewsRun: → case false:
// witness: internal/tools/preview_wake.go | case preview.Mark.Number != wake.Number: → case false:
// witness: internal/tools/preview_wake.go | case svc.Status.Is(platform.ServiceStatusStopped): → case true:
// witness: internal/tools/preview_wake.go | case len(starting) > 0: → case false:
func TestPreviewPass_MRWake_AWakeStartsItsChangesStoppedPreviews(t *testing.T) {
	t.Parallel()
	change := func(number int, previews string) hq.MateChange {
		return hq.MateChange{Number: number, State: hq.ChangeOpen, Previews: previews, Repos: []hq.ChangeRepo{{Repo: "api"}}}
	}
	draft := change(16, hq.PreviewsStop)
	draft.Branch = "mate/p/16"
	read := wakingRead(t, hq.HeardMateRead(hq.MateFacts{Changes: []hq.MateChange{
		change(15, hq.PreviewsRun), draft, change(17, hq.PreviewsRun), change(18, hq.PreviewsRun),
		{Number: 19, State: hq.ChangeMerged, Repos: []hq.ChangeRepo{{Repo: "api"}}},
	}}), 15, 16, 19, 99, 17)
	preview := func(name string, number int, status string) ops.PreviewService {
		svc := runsTestService(name, 3000, "v-"+name)
		svc.Status = platform.ReadServiceStatus(status)
		return ops.PreviewService{Service: svc, Mark: topology.PreviewMark{Number: number, Part: "apistage", Role: topology.PreviewChanged}}
	}
	stopped, starting := "STOPPED", "STARTING"
	previews := []ops.PreviewService{
		preview("apic15", 15, stopped), preview("webc15", 15, stopped), preview("dbc15", 15, "ACTIVE"),
		preview("apic16", 16, stopped), preview("apic17", 17, starting), preview("apic18", 18, stopped), preview("apic19", 19, stopped),
	}
	got := map[int]string{}
	for _, act := range previewWakes(read, previews) {
		started := make([]string, 0, len(act.start))
		for _, svc := range act.start {
			started = append(started, svc.Name)
		}
		got[act.wake.Number] = strings.Join(started, ",") + "|" + act.draft + "|" + act.outcome
	}
	want := map[int]string{
		15: "apic15,webc15||",
		16: "|mate/p/16|",
		17: "||nothing to start: apic17 starting already",
		19: "||nothing to wake: HQ lists the change open no more",
		99: "||nothing to wake: HQ lists the change open no more",
	}
	if !maps.Equal(got, want) {
		t.Errorf("the wakes act as %v, want %v: the woken change's stopped previews, its Draft when its previews stop, nothing of another change", got, want)
	}
}

// A wake whose change HQ's read cannot tell starts nothing and is said not
// started: the person presses again.
// witness: internal/tools/preview_wake.go | case err != nil: → case false:
func TestPreviewPass_MRWakeUnread_AnUnreadChangeIsSaidNotStarted(t *testing.T) {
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
		acts := previewWakes(wakingRead(t, runsTestState(t, fields), 15), previews)
		if len(acts) != 1 || len(acts[0].start) != 0 || acts[0].draft != "" || !strings.HasPrefix(acts[0].outcome, "not started: its change could not be read") {
			t.Errorf("%s: the wake acts as %+v; want nothing started, said not started as its change could not be read", name, acts)
		}
	}
}

// A wake travels with the one whole read its delivery asks, taken once the
// state file named it, with its change as HQ holds it then: a read taken
// before carries none, and no read after carries it again, patched or whole.
// witness: internal/hq/mate_read.go | read.wakes = names.WakesAfter(acted) → _ = acted
// witness: internal/hq/mate_delivered.go | case d.Type == DeliveryChangeEnded, d.Type == DeliveryWake, → case d.Type == DeliveryChangeEnded,
// witness: internal/tools/mate_state_reads.go | for _, wake := range carried { → for _, wake := range carried[:0] {
// witness: internal/hq/mate_delivered.go | next.wakes = nil → _ = 0
func TestPreviewPass_MRWakeRead_AWakeTravelsOnlyWithTheReadThatSawIt(t *testing.T) {
	t.Parallel()
	change := func(previews, branch string) []hq.MateChange {
		return []hq.MateChange{{Number: 15, State: hq.ChangeOpen, Previews: previews, Branch: branch, Repos: []hq.ChangeRepo{{Repo: "api"}}}}
	}
	previews := []ops.PreviewService{{Service: func() platform.ServiceStack {
		svc := runsTestService("apic15", 3000, "v-apic15")
		svc.Status = platform.ReadServiceStatus("STOPPED")
		return svc
	}(), Mark: topology.PreviewMark{Number: 15, Part: "apistage", Role: topology.PreviewChanged}}}
	for name, tc := range map[string]struct {
		before, after []hq.MateChange
		wake          string
		start         int
		draft         string
	}{
		"a wake delivery": {[]hq.MateChange{}, change(hq.PreviewsRun, "f"),
			`{"delivery":"w1","type":"wake","number":15,"previews":"run","branch":"f"}`, 1, ""},
		"a wake naming no previews (an older HQ's) of a change the last read does not list": {[]hq.MateChange{}, change(hq.PreviewsRun, "f"),
			`{"delivery":"w1","type":"wake","number":15}`, 1, ""},
		// The last read holds the change stopped; an Accept since ran its
		// previews, which no delivery carries, and they slept again.
		"a wake naming no previews of a change the last read holds stopped": {change(hq.PreviewsStop, "f"), change(hq.PreviewsRun, "f"),
			`{"delivery":"w1","type":"wake","number":15}`, 1, ""},
		"a wake of a Draft naming no branch": {[]hq.MateChange{}, change(hq.PreviewsStop, "mate/p/15"),
			`{"delivery":"w1","type":"wake","number":15,"previews":"stop"}`, 0, "mate/p/15"},
		"a change's end beside the wake": {[]hq.MateChange{}, change(hq.PreviewsRun, "f"),
			`{"delivery":"e1","type":"change-ended","number":9,"state":"merged"},{"delivery":"w1","type":"wake","number":15,"previews":"run","branch":"f"}`, 1, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				file := mateStateTestFile(t)
				file.name(`"deliveries":[]`)
				answer := hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: "api"}}, Changes: tc.before})
				changed := make(chan struct{})
				preview := make(chan hq.MateRead, 1)
				go shareMateState(ctx, changed, file.named, file.seen(func() hq.MateRead { return answer }), noBuildRead, func(string) {}, []chan hq.MateRead{preview})
				synctest.Wait()
				stale := <-preview
				answer = hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: "api"}}, Changes: tc.after})
				next := func(deliveries string) hq.MateRead {
					file.name(`"deliveries":[` + deliveries + `]`)
					changed <- struct{}{}
					synctest.Wait()
					return <-preview
				}
				fresh := next(tc.wake)
				if acts := previewWakes(stale, previews); len(acts) != 0 {
					t.Errorf("the read taken before the wake acts as %+v; want nothing", acts)
				}
				acts := previewWakes(fresh, previews)
				if len(acts) != 1 || acts[0].wake.Delivery != "w1" || len(acts[0].start) != tc.start || acts[0].draft != tc.draft {
					t.Errorf("the read that saw the wake acts as %+v; want w1 alone, %d started, Draft %q", acts, tc.start, tc.draft)
				}
				merged := tc.wake + `,{"delivery":"m1","type":"merged","repo":"api","sha":"b"}`
				if patched := next(merged); len(patched.Wakes()) != 0 {
					t.Errorf("a merge patched in after the wake carries wakes %v; want none: a wake travels with one read", patched.Wakes())
				}
				if whole := next(merged + `,{"delivery":"e2","type":"change-ended","number":8,"state":"closed"}`); len(whole.Wakes()) != 0 {
					t.Errorf("a whole read after the wake carries wakes %v; want none: a wake is acted on once", whole.Wakes())
				}
			})
		})
	}
}

// The file's wakes have one answer, its wake list and the wakes of its
// deliveries, each once, oldest first, and a wake a read carried is never
// carried again: a file
// whose deliveries zcp cannot read still hands its new wake on, and the file
// after it, read whole, carries no wake acted on before.
// witness: internal/hq/mate_state.go | for _, wake := range n.wake { → for _, wake := range n.wake[:0] {
// witness: internal/hq/mate_state.go | if !acted[wake.Delivery] && !seen[wake.Delivery] { → if !seen[wake.Delivery] {
func TestPreviewPass_MRWakeIds_AWakeIsActedOnOnceWhateverTheFileReads(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		file := mateStateTestFile(t)
		file.name(`"deliveries":[]`)
		changed := make(chan struct{})
		preview := make(chan hq.MateRead, 1)
		go shareMateState(ctx, changed, file.named, file.seen(func() hq.MateRead {
			return hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: "api"}}, Changes: []hq.MateChange{}})
		}), noBuildRead, func(string) {}, []chan hq.MateRead{preview})
		synctest.Wait()
		<-preview
		wakesOf := func(fields string) []string {
			file.name(fields)
			changed <- struct{}{}
			synctest.Wait()
			taken := (<-preview).Wakes()
			got := make([]string, 0, len(taken))
			for _, wake := range taken {
				got = append(got, wake.Delivery)
			}
			return got
		}
		w1, w2 := `{"delivery":"w1","type":"wake","number":15}`, `{"delivery":"w2","type":"wake","number":15}`
		for _, step := range []struct {
			name, fields string
			want         []string
		}{
			{"w1 delivered", `"deliveries":[` + w1 + `],"wake":[` + w1 + `]`, []string{"w1"}},
			{"w2 beside a delivery zcp cannot read", `"deliveries":[{"delivery":5},` + w1 + `,` + w2 + `],"wake":[` + w1 + `,` + w2 + `]`, []string{"w2"}},
			// 64 later deliveries pushed w3 out of deliveries; the wake list keeps it.
			{"w3 left in the wake list alone", `"deliveries":[` + w1 + `,` + w2 + `],"wake":[` + w1 + `,` + w2 + `,{"delivery":"w3","type":"wake","number":15}]`, []string{"w3"}},
			{"the unreadable delivery gone", `"deliveries":[` + w1 + `,` + w2 + `,{"delivery":"e1","type":"change-ended","number":9,"state":"closed"}],"wake":[` + w1 + `,` + w2 + `]`, []string{}},
		} {
			if got := wakesOf(step.fields); !slices.Equal(got, step.want) {
				t.Errorf("%s: the read carries wakes %v, want %v", step.name, got, step.want)
			}
		}
	})
}

// A read replaced before the pass took it hands its wakes on with the read
// that replaced it: however many wakes come while the pass works (a main's
// deploy), each reaches it once.
// witness: internal/tools/mate_state_reads.go | read = read.TakingWakesOf(untaken) → _ = untaken
func TestPreviewPass_MRWakeHand_EveryWakeReachesThePassOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		file := mateStateTestFile(t)
		file.name(`"deliveries":[]`)
		changed := make(chan struct{})
		preview := make(chan hq.MateRead, 1)
		go shareMateState(ctx, changed, file.named, file.seen(func() hq.MateRead {
			return hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: "api"}}, Changes: []hq.MateChange{}})
		}), noBuildRead, func(string) {}, []chan hq.MateRead{preview})
		synctest.Wait()
		<-preview
		var deliveries, want []string
		for i := 1; i <= 33; i++ {
			deliveries = append(deliveries, fmt.Sprintf(`{"delivery":"w%d","type":"wake","number":15}`, i))
			want = append(want, fmt.Sprintf("w%d", i))
			file.name(`"deliveries":[` + strings.Join(deliveries, ",") + `]`)
			changed <- struct{}{}
			synctest.Wait()
		}
		taken := (<-preview).Wakes()
		got := make([]string, 0, len(taken))
		for _, wake := range taken {
			got = append(got, wake.Delivery)
		}
		if !slices.Equal(got, want) {
			t.Errorf("the pass took wakes %v, want %v: each of 33 wakes delivered while it worked, once", got, want)
		}
	})
}

// The preview pass acts on a wake once: a start refused is said with its
// reason, naming the change, and nothing keeps the wake, so neither a later
// read nor an hour starts anything again; the person presses again.
// witness: internal/tools/preview_wake.go | return "not started: " + strings.Join(failed, "; ") → return started
func TestPreviewPass_MRWakeOnce_AFailedWakeIsSaidOnceAndNothingKeepsIt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		svc := runsTestService("apic15", 3000, "v-apic15")
		svc.ProjectID, svc.Status = "project", platform.ReadServiceStatus("STOPPED")
		mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices([]platform.ServiceStack{svc}).
			WithServiceEnv("apic15-id", []platform.ServiceEnvVar{{Key: topology.PreviewMarkKey, Content: runsTestMark("apistage", topology.PreviewChanged).Encode()}}).
			WithError("StartService", errors.New("refused"))
		d := devGitDeps{client: mock, stateDir: t.TempDir(), rt: runtime.Info{ProjectID: "project"}}
		app := "app"
		facts := hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api"}}, PreviewBuilds: []hq.PreviewBuild{},
			Changes: []hq.MateChange{{Number: 15, State: hq.ChangeOpen, Previews: hq.PreviewsRun, Branch: "f", Repos: []hq.ChangeRepo{{Repo: "api"}}}}}
		reads := make(chan hq.MateRead)
		var said []string
		var mu sync.Mutex
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			keepMatePreviews(ctx, func(context.Context) (devGitDeps, bool) { return d, true }, reads, NewPreviewMains(), nil, func(line string) {
				mu.Lock()
				defer mu.Unlock()
				said = append(said, line)
			})
		}()
		outcomes := func(when string) {
			t.Helper()
			synctest.Wait()
			mu.Lock()
			defer mu.Unlock()
			var wakes []string
			for _, line := range said {
				if strings.Contains(line, "apic15") {
					wakes = append(wakes, line)
				}
			}
			if want := []string{"preview pass: the wake of change #15: not started: could not start apic15: refused"}; !slices.Equal(wakes, want) {
				t.Fatalf("%s: the pass said %q of apic15, want %q", when, wakes, want)
			}
		}
		reads <- wakingRead(t, hq.HeardMateRead(facts), 15)
		outcomes("the read carrying the wake")
		reads <- hq.HeardMateRead(facts)
		outcomes("a later read carrying none")
		time.Sleep(time.Hour)
		outcomes("an hour on")
		cancel()
		<-ended
	})
}

// A wake the pass could not reach (the project's services unread) is said
// not started, naming its change, and nothing keeps it.
// witness: internal/tools/preview_pass.go | return append([]string{fmt.Sprintf("could not read the project's services: %v", err)}, wakesNotStarted(read, "the project's services could not be read")...) → return []string{fmt.Sprintf("could not read the project's services: %v", err)}
func TestPreviewPass_MRWakeUnreached_AWakeThePassCouldNotReachIsSaidNotStarted(t *testing.T) {
	t.Parallel()
	app := "app"
	read := wakingRead(t, hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api"}}, PreviewBuilds: []hq.PreviewBuild{},
		Changes: []hq.MateChange{{Number: 15, State: hq.ChangeOpen, Previews: hq.PreviewsRun, Branch: "f", Repos: []hq.ChangeRepo{{Repo: "api"}}}}}), 15)
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithError("ListServicesDirect", errors.New("down"))
	d := devGitDeps{client: mock, stateDir: t.TempDir(), rt: runtime.Info{ProjectID: "project"}}
	lines := previewPass(t.Context(), d, read, func() {})
	if !slices.Contains(lines, "the wake of change #15: not started: the project's services could not be read") {
		t.Errorf("the pass said %q, want the wake of change #15 said not started", lines)
	}
}

// A Draft's wake is said by its pools' wakes: one pool that did not wake
// makes it not started, with that pool's reason.
// witness: internal/tools/preview_wake.go | if err := woken[pool].Err; err != nil { → if err := woken[pool].Err; false {
// witness: internal/tools/preview_wake.go | case act.draft != "" && heldErr[act.draft] != nil: → case false:
func TestPreviewPass_MRWakeDraft_ADraftWhosePoolDidNotWakeIsSaidNotStarted(t *testing.T) {
	t.Parallel()
	act := wakeAct{wake: hq.MateWake{Delivery: "w1", Number: 16}, draft: "mate/p/16"}
	held := map[string][]string{"mate/p/16": {"devpool1", "devpool2"}}
	woke := ops.PoolWake{Pool: "devpool1", Note: "pool devpool1 woke"}
	refused := ops.PoolWake{Pool: "devpool2", Err: errors.New("Pool 'devpool2' sleeps and did not wake: refused")}
	for name, tc := range map[string]struct {
		woken   map[string]ops.PoolWake
		heldErr map[string]error
		want    string
	}{
		"a pool refused": {map[string]ops.PoolWake{"devpool1": woke, "devpool2": refused}, nil, "not started: Pool 'devpool2' sleeps and did not wake: refused"},
		"both woke":      {map[string]ops.PoolWake{"devpool1": woke, "devpool2": {Pool: "devpool2"}}, nil, "woke the pools of its Draft: devpool1, devpool2"},
		"its leases unread": {nil, map[string]error{"mate/p/16": errors.New("unreadable")},
			"not started: which pools hold mate/p/16 could not be read: unreadable"},
	} {
		if got := wakeOutcome(act, nil, held, tc.heldErr, tc.woken); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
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

// witness: internal/tools/preview_pass.go | return append([]string{fmt.Sprintf("kept every preview as it is: %v", err)}, wakesNotStarted(read, err.Error())...) → return nil
func TestPreviewPass_MRPassUnread_AnUnansweredReadActsOnNothingAndSaysWhy(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project"})
	d := devGitDeps{client: mock, stateDir: t.TempDir(), rt: runtime.Info{ProjectID: "project"}}
	read := hq.MateRead{Cause: errors.New("hq unavailable")}
	lines := previewPass(t.Context(), d, read, func() {})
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
		lines := previewPass(t.Context(), d, read, func() {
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

// witness: internal/tools/preview_pass.go | say(svc.ID, fmt.Sprintf("%s's %s %s (process %s)", svc.Name, verb, outcome, process.ID)) → _ = verb
func TestPreviewPass_MRWakeStart_AStartThatDidNotFinishIsSaidWithItsProcess(t *testing.T) {
	t.Parallel()
	preview := func(name string) platform.ServiceStack {
		svc := runsTestService(name, 3000, "v-"+name)
		svc.Status = platform.ReadServiceStatus("STOPPED")
		return svc
	}
	starts := []platform.ServiceStack{preview("apic15"), preview("webc15")}
	mock := platform.NewMock().
		WithProcess(&platform.Process{ID: "start-apic15", Status: platform.ProcessStatusFinished}).
		WithProcess(&platform.Process{ID: "start-webc15", Status: platform.ProcessStatusFailed})
	d := devGitDeps{client: mock}
	start := func(_ context.Context, id string) (*platform.Process, error) {
		for _, svc := range starts {
			if svc.ID == id {
				return &platform.Process{ID: "start-" + svc.Name, Status: platform.ProcessStatusPending}, nil
			}
		}
		return nil, fmt.Errorf("no service %s", id)
	}
	_, unstarted := previewProcesses(t.Context(), d, starts, "start", start, nil)
	act := wakeAct{wake: hq.MateWake{Delivery: "w1", Number: 15}, start: starts}
	got := wakeOutcome(act, unstarted, nil, nil, nil)
	if !strings.HasPrefix(got, "not started: webc15's start") || !strings.Contains(got, "start-webc15") || strings.Contains(got, "apic15") {
		t.Errorf("the wake is said %q, want not started naming webc15's start and its process start-webc15", got)
	}
}

// Once a read was answered, a replacement of the state file zcp cannot read
// asks HQ nothing and hands no read: a read asked with it would act on
// nothing.
// witness: internal/tools/mate_state_reads.go | if names.Unread() && heard != nil { → if false {
func TestPreviewPass_MRWakeUnreadFile_AnUnreadStateFileHandsNoRead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		file := mateStateTestFile(t)
		file.name(`"deliveries":[]`)
		reads := 0
		changed := make(chan struct{})
		preview := make(chan hq.MateRead, 1)
		go shareMateState(ctx, changed, file.named, file.seen(func() hq.MateRead {
			reads++
			return hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: "api"}}, Changes: []hq.MateChange{}})
		}), noBuildRead, func(string) {}, []chan hq.MateRead{preview})
		synctest.Wait()
		<-preview
		if err := os.WriteFile(file.path, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		changed <- struct{}{}
		synctest.Wait()
		select {
		case <-preview:
			t.Errorf("an unread state file handed a read after %d reads of HQ", reads)
		default:
		}
	})
}
