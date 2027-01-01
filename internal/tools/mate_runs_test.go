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
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/links"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/devservertest"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

const runsTestSubdomainHost = "a001.prg1.zerops.app"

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

// placedInApp is an HQ that places the Mate in application "app".
func placedInApp() hq.MateRead {
	app := "app"
	return hq.HeardMateRead(hq.MateFacts{AppID: &app})
}

// runsTestMark is the mark of change #15's preview of part.
func runsTestMark(part string, role topology.PreviewRole) topology.PreviewMark {
	return topology.PreviewMark{Number: 15, Part: part, Role: role, App: "app"}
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

// witness: internal/tools/mate_runs.go | slot := map[string]int{mate.RunDev: 0, mate.RunPreview: 1, mate.RunMain: 2} → slot := map[string]int{mate.RunDev: 0, mate.RunPreview: 2, mate.RunMain: 1}
// witness: internal/tools/mate_runs.go | record.AppVersionID == svc.ActiveAppVersion.ID && record.Commit != "" → record.Commit != ""
// witness: internal/tools/mate_runs.go | lease.Branch == "" || lease.Branch == leaseMainBranch → lease.Branch == ""
// witness: internal/tools/mate_runs.go | Part: stage, Setup: part.setup, Host: lease.Alias, → Part: stage, Host: lease.Alias,
// witness: internal/tools/mate_runs.go | Part: mark.Part, Setup: parts[mark.Part].setup, → Part: mark.Part,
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
	running := []topology.DevServerState{{Name: "web", Port: 4003, URL: "https://webpool-a001-4003.prg1.zerops.app", Status: "running"}}
	cartLinks := `{"service":"app","name":"Shop"}
{"service":"app","page":"store","label":"Store","purpose":"app","path":"/"}
{"service":"app","page":"admin","purpose":"admin","path":"/app"}
{"service":"app","usual":"store"}
{"service":"api","page":"docs","purpose":"docs","path":"/docs"}
`
	copies := &mate.CopyStatus{Leases: []mate.LeaseCopyStatus{
		{Alias: "webpool-1", Pool: "webpool", Branch: "main", State: mate.CopyRunning, DevServers: &running},
		{Alias: "webpool-3", Pool: "webpool", Branch: "feature/cart", State: mate.CopyRunning, DevServers: &running,
			AcquiredAt: "2026-12-09T14:00:00Z", Checkout: &mate.CopyCheckout{Commit: strings.Repeat("e", 40), Dirty: true, ReadAt: "2026-12-09T14:59:00Z",
				Links: &cartLinks}},
	}}
	apistage, webstage := runsTestService("apistage", 3000, "v-api-main"), runsTestService("webstage", 80, "v-web-main")
	apic15, webc15 := runsTestService("apic15", 3000, "v-apic15"), runsTestService("webc15", 80, "v-webc15")
	unsaid := webstage
	unsaid.Status = platform.ReadServiceStatus("")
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
			services: []platform.ServiceStack{unsaid, apistage, apic15, webc15, runsTestService("webpool", 4003, "v-pool")},
			previews: []ops.PreviewService{
				{Service: apic15, Mark: runsTestMark("apistage", topology.PreviewChanged)},
				{Service: webc15, Mark: runsTestMark("webstage", topology.PreviewCaller)},
			},
			failed: map[string]bool{}, unread: map[string]bool{"webstage-id": true},
			names: map[string]string{"apistage-id": "zcp " + commit('c')},
			addresses: map[string]string{"apic15-id": "https://apic15-a001-3000.prg1.zerops.app",
				"webc15-id": "https://webc15-a001.prg1.zerops.app", "apistage-id": "https://apistage-a001-3000.prg1.zerops.app"},
		}},
		{name: "versions zcp built no commit into", read: mateRunsRead{
			metas:    []*workflow.ServiceMeta{api},
			records:  map[string]ops.PreviewRecord{"apic15-id": {Part: "apistage", AppVersionID: "v-earlier", Commit: commit('a')}},
			services: []platform.ServiceStack{apistage, apic15},
			previews: []ops.PreviewService{{Service: apic15, Mark: runsTestMark("apistage", topology.PreviewChanged)}},
			failed:   map[string]bool{}, unread: map[string]bool{},
			names: map[string]string{"apistage-id": "redeployed by hand"},
			addresses: map[string]string{"apic15-id": "https://apic15-a001-3000.prg1.zerops.app",
				"apistage-id": "https://apistage-a001-3000.prg1.zerops.app"},
		}, want: json.RawMessage(`[
			{"slot":"preview","repo":"api","part":"apistage","setup":"api","host":"apic15","change":15,"role":"changed","commit":null,"address":"https://apic15-a001-3000.prg1.zerops.app","state":"running",
			 "serviceId":"apic15-id","appVersionId":"v-apic15","listeners":[{"port":3000,"state":"running"}]},
			{"slot":"main","repo":"api","part":"apistage","setup":"api","host":"apistage","commit":null,"address":"https://apistage-a001-3000.prg1.zerops.app","state":"running",
			 "serviceId":"apistage-id","appVersionId":"v-api-main","listeners":[{"port":3000,"state":"running"}],"pages":{"state":"unknown"}}
		]`)},
		{name: "a classic dev service off main", read: mateRunsRead{
			metas: []*workflow.ServiceMeta{api},
			copies: &mate.CopyStatus{DevServices: []mate.DevCopyStatus{
				{Hostname: "apidev", State: mate.CopyStopped, Branch: &fix},
			}},
			failed: map[string]bool{}, unread: map[string]bool{},
		}, want: json.RawMessage(`[
			{"slot":"dev","repo":"api","part":"apistage","setup":"api","host":"apidev","branch":"fix","commit":null,"state":"asleep"}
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

// The classic stand-up names a stage by its checkout, `main <7 hex>`: HQ, which
// holds the repository's commits, tells the whole one, and a main that moved on
// takes it back from no run.
// witness: internal/tools/mate_runs.go | 		repos: mateReposFor(rt), → 		repos: nil,
// witness: internal/tools/mate_runs.go | known = append(known, *before.Commit) → known = append(known, "")
func TestMateRuns_MRShortName_AStageNamedByItsCheckoutSaysItsWholeCommit(t *testing.T) {
	stateDir, path := t.TempDir(), filepath.Join(t.TempDir(), "status.json")
	t.Setenv(mate.EnvStatusFile, path)
	if err := workflow.WriteServiceMeta(stateDir, runsTestPair("api", "", "apistage")); err != nil {
		t.Fatal(err)
	}
	first, moved := strings.Repeat("c", 40), strings.Repeat("d", 40)
	for _, step := range []struct {
		what, name, stage, main string
		want                    *string
	}{
		{"a commit HQ does not hold", "main " + first[:7], moved, moved, nil},
		{"the main it was cut from", "main " + first[:7], first, first, &first},
		{"main moved on", "main " + first[:7], moved, moved, &first},
		{"the stage HQ pins behind main", "main " + moved[:7], moved, strings.Repeat("e", 40), &moved},
		{"a tree with unsaved work", "main " + moved[:7] + "-dirty", moved, moved, nil},
	} {
		stage := runsTestService("apistage", 3000, "v-stand")
		versions := []platform.AppVersionEvent{{ID: "v-stand", ServiceStackID: stage.ID, Status: platform.AppVersionStatusActive.Status(), Name: step.name}}
		mock := platform.NewMock().WithProject(&platform.Project{ID: "project", SubdomainHost: runsTestSubdomainHost}).
			WithServices([]platform.ServiceStack{stage}).
			WithServiceAppVersions(stage.ID, versions).WithAppVersionEvents(versions)
		rt := runtime.Info{MateEnabled: true, ProjectID: "project", HQ: &runtime.HQLink{Origin: "https://hq.example.test", ProjectID: "project", Key: "key",
			StatePath: filepath.Join(t.TempDir(), "state.json"),
			HTTP:      hqtest.StateHQ(`{"rev":1,"projectId":"project","appId":"app","repos":[{"name":"api","mainHead":"`+step.main+`","stageHead":"`+step.stage+`"}]}`, nil)}}
		publishMateRuns(t.Context(), mock, "project", stateDir, rt)
		status, err := mate.ReadStatus(path)
		if err != nil || status.Runs == nil || len(*status.Runs) != 1 {
			t.Fatalf("%s: status = %+v, %v; want main's preview alone", step.what, status, err)
		}
		if got := (*status.Runs)[0].Commit; !reflect.DeepEqual(got, step.want) {
			t.Errorf("%s: %q says commit %v, want %v", step.what, step.name, sayCommit(got), sayCommit(step.want))
		}
	}
}

func sayCommit(commit *string) string {
	if commit == nil {
		return "none"
	}
	return *commit
}

// witness: internal/tools/mate_runs.go | 			run.FailedCommit = read.builtFrom(read.failures[svc.ID], part.repo, before(run)) → 			run.FailedCommit = ""
func TestMateRuns_MRFailedCommit_AFailedMainsPreviewNamesTheCommitThatFailed(t *testing.T) {
	t.Parallel()
	api := runsTestPair("api", "", "apistage")
	apistage := runsTestService("apistage", 3000, "v-api-main")
	older, failed := strings.Repeat("c", 40), strings.Repeat("d", 40)
	read := func(state map[string]bool, failures map[string]string, unread bool) mateRunsRead {
		return mateRunsRead{
			metas: []*workflow.ServiceMeta{api}, services: []platform.ServiceStack{apistage},
			failed: state, unread: map[string]bool{"apistage-id": unread},
			names: map[string]string{"apistage-id": "zcp " + older}, failures: failures,
		}
	}
	main := func(state, failedCommit string) mate.Run {
		return mate.Run{Slot: mate.RunMain, Repo: "api", Part: "apistage", Setup: "api", Host: "apistage", Commit: &older,
			FailedCommit: failedCommit, State: state, ServiceID: "apistage-id", AppVersionID: "v-api-main",
			Listeners: &[]mate.RunListener{{Port: 3000, State: state}}, Pages: &links.ServicePages{State: links.StateUnknown}}
	}
	for _, tc := range []struct {
		name   string
		read   mateRunsRead
		stored []mate.Run
		want   mate.Run
	}{
		{"its newest version failed", read(map[string]bool{"apistage-id": true}, map[string]string{"apistage-id": "zcp " + failed}, false), nil,
			main(mate.RunFailed, failed)},
		{"a failed version zcp did not build", read(map[string]bool{"apistage-id": true}, map[string]string{"apistage-id": "redeployed by hand"}, false), nil,
			main(mate.RunFailed, "")},
		{"its newest version built", read(map[string]bool{}, map[string]string{}, false), nil, main(mate.RunRunning, "")},
		{"versions unread keep the failed commit", read(map[string]bool{}, map[string]string{}, true),
			[]mate.Run{main(mate.RunFailed, failed)}, main(mate.RunFailed, failed)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := mateRunsOf(tc.read, tc.stored)
			if len(got) != 1 || !reflect.DeepEqual(got[0], tc.want) {
				raw, _ := json.Marshal(got)
				want, _ := json.Marshal(tc.want)
				t.Fatalf("runs = %s\nwant [%s]", raw, want)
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
	p := mateRuns{client: mock, projectID: "project", stateDir: stateDir, statusPath: path, log: func(line string) { t.Error(line) }, repos: placedInApp}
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
			{"stopped", "STOPPED", ended, mate.RunAsleep, "https://apic15-a001-3000.prg1.zerops.app"},
			{"a redeploy runs", "ACTIVE", deploy, mate.RunBuilding, "https://apic15-a001-3000.prg1.zerops.app"},
			{"the redeploy ended", "ACTIVE", ended, mate.RunRunning, "https://apic15-a001-3000.prg1.zerops.app"},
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

// witness: internal/ops/version_name.go | version, ok = v.Listed(id) → version, ok = NamedVersion{ID: id}, true
// witness: internal/tools/mate_runs.go | failed, _ := names.Of(ctx, failedID) → failed := ops.NamedVersion{}
func TestMateRuns_MRNameGone_NamesWhatRunsAndWhatFailedOnceTheirBuildsAreNotListed(t *testing.T) {
	t.Parallel()
	older, failed := strings.Repeat("a", 40), strings.Repeat("f", 40)
	stage := runsTestService("apistage", 3000, "v-old")
	versions := []platform.AppVersionEvent{
		{ID: "v-fail", ServiceStackID: stage.ID, Status: platform.BuildStatusDeployFailed.Status(), Name: "zcp " + failed, Created: "2026-02-02T10:00:00Z"},
		{ID: "v-old", ServiceStackID: stage.ID, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + older, Created: "2026-02-01T10:00:00Z"},
	}
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project", SubdomainHost: runsTestSubdomainHost}).
		WithServices([]platform.ServiceStack{stage}).WithServiceAppVersions(stage.ID, versions).WithAppVersionEvents(versions)
	read := mateRunsRead{metas: []*workflow.ServiceMeta{runsTestPair("api", "", "apistage")}}
	mateRuns{client: mock, projectID: "project"}.readZerops(t.Context(), &read)
	if read.err != nil || read.names[stage.ID] != "zcp "+older || read.failures[stage.ID] != "zcp "+failed {
		t.Errorf("what runs is named %q, what failed %q (%v), want %s and %s", read.names[stage.ID], read.failures[stage.ID], read.err, older, failed)
	}
}

// witness: internal/tools/mate_runs.go | runs[i].State, runs[i].Address, runs[i].Commit = mate.RunUnknown, "", nil → runs[i].State, runs[i].Address, runs[i].Commit = mate.RunUnknown, runs[i].Address, nil
// witness: internal/tools/mate_runs.go | log: log, launch: true} → log: log, launch: false}
// witness: internal/tools/mate_runs.go | read.launch = p.launch → read.launch = false
// witness: internal/tools/mate_runs.go | runs[i].AppVersionID, runs[i].Listeners, runs[i].FailedCommit = "", nil, "" → runs[i].AppVersionID, runs[i].Listeners = "", nil
// witness: internal/tools/mate_runs.go | if run.Slot != mate.RunDev { → if run.Slot == mate.RunPreview {
func TestMateRuns_MRBoot_UnreadZeropsLeavesNoAddress(t *testing.T) {
	t.Parallel()
	stateDir, path := t.TempDir(), filepath.Join(t.TempDir(), "status.json")
	if err := workflow.WriteServiceMeta(stateDir, runsTestPair("api", "", "apistage")); err != nil {
		t.Fatal(err)
	}
	commit, failed := strings.Repeat("a", 40), strings.Repeat("f", 40)
	// Main's preview failed before the restart: an unknown run names no
	// failed commit, which HQ refuses on any run but a failed main.
	before := []mate.Run{
		{Slot: mate.RunPreview, Repo: "api", Part: "apistage", Setup: "api", Host: "apic15", Change: 15, Role: "changed",
			Commit: &commit, Address: "https://apic15-a001-3000.prg1.zerops.app", State: mate.RunRunning},
		{Slot: mate.RunMain, Repo: "api", Part: "apistage", Setup: "api", Host: "apistage", Commit: &commit, FailedCommit: failed,
			Address: "https://apistage-a001-3000.prg1.zerops.app", State: mate.RunFailed},
	}
	draft := mate.Run{Slot: mate.RunDev, Repo: "app", Part: "webstage", Setup: "app", Host: "webpool-3", Branch: "feature/cart", State: mate.RunAsleep}
	if err := workflow.WriteServiceMeta(stateDir, runsTestPair("app", "webpool", "webstage")); err != nil {
		t.Fatal(err)
	}
	if err := mate.UpdateStatus(path, func(s *mate.Status) {
		s.Copies = &mate.CopyStatus{Leases: []mate.LeaseCopyStatus{{Alias: "webpool-3", Pool: "webpool", Branch: "feature/cart", State: mate.CopyRunning}}}
		runs := append([]mate.Run{draft}, before...)
		s.Runs = &runs
	}); err != nil {
		t.Fatal(err)
	}
	draft.State = mate.RunRunning
	live := map[string]string{"ZCP_MATE_ENABLED": "1", "serviceId": "service", "projectId": "project"}
	unanswered, cancel := context.WithCancel(t.Context())
	cancel()
	PublishMateRunsAtBoot(unanswered, func() func(string) string { return func(key string) string { return live[key] } }, stateDir, path, func(string) {})
	want := []mate.Run{
		draft,
		{Slot: mate.RunPreview, Repo: "api", Part: "apistage", Setup: "api", Host: "apic15", Change: 15, Role: "changed", State: mate.RunUnknown},
		{Slot: mate.RunMain, Repo: "api", Part: "apistage", Setup: "api", Host: "apistage", State: mate.RunUnknown},
	}
	status, err := mate.ReadStatus(path)
	if err != nil || status.Runs == nil || !reflect.DeepEqual(runsJSON(t, *status.Runs), runsJSON(t, want)) {
		t.Fatalf("after boot the status file holds %+v (%v), want %+v", status.Runs, err, want)
	}
}

// unansweredProcesses answers the project's processes with errs in order,
// then as the Mock.
type unansweredProcesses struct {
	*platform.Mock
	mu    sync.Mutex
	errs  []error
	calls int
}

func (u *unansweredProcesses) GetProjectProcessesDirect(ctx context.Context, projectID string) ([]platform.Process, error) {
	u.mu.Lock()
	u.calls++
	var err error
	if len(u.errs) > 0 {
		err, u.errs = u.errs[0], u.errs[1:]
	}
	u.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return u.Mock.GetProjectProcessesDirect(ctx, projectID)
}

// witness: internal/tools/mate_runs.go | for _, run := range stored { → for _, run := range forgotten(stored) {
// witness: internal/tools/mate_runs.go | if read.err == nil || !platform.IsTransient(read.err) { → if true {
// witness: internal/tools/mate_runs.go | if read.err == nil || !platform.IsTransient(read.err) { → if read.err == nil {
// witness: internal/tools/mate_runs.go | failed = before != nil && before.State == mate.RunFailed → failed = false
// witness: internal/tools/mate_runs.go | if run.Address == "" && svc.SubdomainAccess && before != nil { → if false {
// witness: internal/tools/mate_runs.go | read.unread[svc.ID] = true → read.unread[svc.ID] = true; continue
// witness: internal/tools/mate_runs.go | held = replayed || !notAsked && !read.launch → held = replayed
// witness: internal/tools/mate_runs.go | runs[i].State, runs[i].Address = old.State, old.Address → runs[i].State, runs[i].Address = run.State, run.Address
func TestMateRuns_MRUnanswered_AFailedReadTakesBackNoFact(t *testing.T) {
	t.Parallel()
	unavailable := platform.NewPlatformError(platform.ErrNetworkError, "Service Unavailable", "")
	refused := platform.NewPlatformError(platform.ErrPermissionDenied, "forbidden", "")
	commit := strings.Repeat("c", 40)
	address := func(host string) string { return "https://" + host + "-a001-3000.prg1.zerops.app" }
	// The value before: a Draft's pool sleeps, change #15's preview failed,
	// main's preview runs main. Change #16's preview is not in it.
	served := "https://apipool-a001-4003.prg1.zerops.app"
	servers := []topology.DevServerState{{Name: "api", Port: 4003, URL: served, Status: "running"}}
	draft := func(state string) mate.Run {
		return mate.Run{Slot: mate.RunDev, Repo: "api", Part: "apistage", Setup: "api", Host: "apipool-1", Branch: "fix", Address: served, State: state}
	}
	before := []mate.Run{
		draft(mate.RunAsleep),
		{Slot: mate.RunPreview, Repo: "api", Part: "apistage", Setup: "api", Host: "apic15", Change: 15, Role: "changed", Address: address("apic15"), State: mate.RunFailed},
		{Slot: mate.RunMain, Repo: "api", Part: "apistage", Setup: "api", Host: "apistage", Commit: &commit, Address: address("apistage"), State: mate.RunRunning},
	}
	// What runs read again: the Draft's places from its copy, a service's
	// identity, active version and ports from Zerops.
	heard := func(run mate.Run) mate.Run {
		port := 3000
		if run.Slot == mate.RunDev {
			run.Listeners = &[]mate.RunListener{{Server: "api", Port: 4003, State: run.State}}
			return run
		}
		run.ServiceID, run.AppVersionID = run.Host+"-id", "v-"+run.Host
		run.Listeners = &[]mate.RunListener{{Port: port, State: run.State}}
		if run.Slot == mate.RunMain {
			run.AppVersionID, run.Pages = "v-api-main", &links.ServicePages{State: links.StateUnknown}
		}
		return run
	}
	kept := []mate.Run{heard(draft(mate.RunAsleep)), before[1], before[2]}
	preview := func(number int, state, address string) mate.Run {
		host := fmt.Sprintf("apic%d", number)
		return heard(mate.Run{Slot: mate.RunPreview, Repo: "api", Part: "apistage", Setup: "api", Host: host, Change: number, Role: "changed", Address: address, State: state})
	}
	main := func(state string) mate.Run {
		return heard(mate.Run{Slot: mate.RunMain, Repo: "api", Part: "apistage", Setup: "api", Host: "apistage", Commit: &commit, Address: address("apistage"), State: state})
	}
	for _, tc := range []struct {
		name      string
		errs      []error
		failing   string // a Mock method that fails throughout
		drafted   string // the Draft's state in the value before, if not asleep
		want      []mate.Run
		wantCalls int
	}{
		{name: "Zerops unanswered, asked again", errs: []error{unavailable, unavailable}, want: kept, wantCalls: 2},
		{name: "a refusal, not asked again", errs: []error{refused}, want: kept, wantCalls: 1},
		{name: "a pool that was stopping", drafted: mate.RunUnknown, errs: []error{refused}, wantCalls: 1,
			want: []mate.Run{heard(draft(mate.RunUnknown)), before[1], before[2]}},
		{name: "answered when asked again", errs: []error{unavailable}, wantCalls: 2, want: []mate.Run{
			heard(draft(mate.RunRunning)), preview(15, mate.RunRunning, address("apic15")), preview(16, mate.RunRunning, address("apic16")), main(mate.RunRunning),
		}},
		{name: "versions unread", failing: "ListServiceAppVersions", wantCalls: 1, want: []mate.Run{
			heard(draft(mate.RunRunning)), preview(15, mate.RunFailed, address("apic15")), preview(16, mate.RunRunning, address("apic16")), main(mate.RunRunning),
		}},
		{name: "the subdomain host unread", failing: "GetProject", wantCalls: 1, want: []mate.Run{
			heard(draft(mate.RunRunning)), preview(15, mate.RunRunning, address("apic15")), preview(16, mate.RunRunning, ""), main(mate.RunRunning),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path, stateDir := filepath.Join(t.TempDir(), "status.json"), t.TempDir()
			if err := workflow.WriteServiceMeta(stateDir, runsTestPair("api", "apipool", "apistage")); err != nil {
				t.Fatal(err)
			}
			if err := mate.UpdateStatus(path, func(s *mate.Status) {
				s.Copies = &mate.CopyStatus{Leases: []mate.LeaseCopyStatus{
					{Alias: "apipool-1", Pool: "apipool", Branch: "fix", State: mate.CopyRunning, DevServers: &servers},
				}}
				stored := slices.Clone(before)
				if tc.drafted != "" {
					stored[0].State = tc.drafted
				}
				s.Runs = &stored
			}); err != nil {
				t.Fatal(err)
			}
			mark := func(number int) []platform.ServiceEnvVar {
				return []platform.ServiceEnvVar{{Key: topology.PreviewMarkKey, Content: topology.PreviewMark{Number: number, Part: "apistage", Role: topology.PreviewChanged, App: "app"}.Encode()}}
			}
			mock := platform.NewMock().WithProject(&platform.Project{ID: "project", SubdomainHost: runsTestSubdomainHost}).
				WithServices([]platform.ServiceStack{runsTestService("apistage", 3000, "v-api-main"),
					runsTestService("apic15", 3000, "v-apic15"), runsTestService("apic16", 3000, "v-apic16")}).
				WithServiceEnv("apic15-id", mark(15)).WithServiceEnv("apic16-id", mark(16)).
				WithAppVersionEvents([]platform.AppVersionEvent{{ID: "v-api-main", ServiceStackID: "apistage-id", Name: topology.AppVersionPrefix + commit}})
			if tc.failing != "" {
				mock.WithError(tc.failing, unavailable)
			}
			client := &unansweredProcesses{Mock: mock, errs: tc.errs}
			p := mateRuns{client: client, projectID: "project", stateDir: stateDir, statusPath: path, log: func(line string) { t.Error(line) }, repos: placedInApp}
			synctest.Test(t, func(t *testing.T) { p.publish(t.Context()) })
			status, err := mate.ReadStatus(path)
			if err != nil || status.Runs == nil || !reflect.DeepEqual(runsJSON(t, *status.Runs), runsJSON(t, tc.want)) {
				raw, _ := json.Marshal(status.Runs)
				t.Fatalf("runs = %s (%v)\nwant %+v", raw, err, tc.want)
			}
			if client.calls != tc.wantCalls {
				t.Errorf("processes read %d times, want %d", client.calls, tc.wantCalls)
			}
		})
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
// witness: internal/tools/preview_pass.go | 	case change == nil: → 	case false:
// witness: internal/tools/preview_pass.go | 	case change.Settled(): → 	case change.State == hq.ChangeMerged:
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
		if got := previewFateOf(tc.read, runsTestMark("apistage", topology.PreviewChanged), tc.live); got != tc.want {
			t.Errorf("%s: fate = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// wakingRead is read as shareMateState hands it with the wakes of numbers,
// delivered w1, w2, ... before HQ was asked.
func wakingRead(t *testing.T, read hq.MateRead, numbers ...int) hq.MateRead {
	t.Helper()
	deliveries := make([]string, 0, len(numbers))
	for i, number := range numbers {
		deliveries = append(deliveries, fmt.Sprintf(`{"delivery":"w%d","type":"wake","number":%d}`, i+1, number))
	}
	return copyWakingRead(t, read, deliveries)
}

// copyWakingRead is read once a state file named the wake entries wakes.
func copyWakingRead(t *testing.T, read hq.MateRead, deliveries []string) hq.MateRead {
	t.Helper()
	file := mateStateTestFile(t)
	file.name(`"deliveries":[` + strings.Join(deliveries, ",") + `],"wake":[` + strings.Join(deliveries, ",") + `]`)
	return file.seen(func() hq.MateRead { return read })(file.named())
}

// witness: internal/tools/preview_wake.go | case change.Previews != hq.PreviewsRun: → case false:
// witness: internal/tools/preview_wake.go | case !preview.Mark.Of(app, wake.Number): → case false:
// witness: internal/tools/preview_wake.go | case platform.RunStopped, platform.RunStopping: → case platform.RunStopped, platform.RunStopping, platform.RunRunning:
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
		return ops.PreviewService{Service: svc, Mark: topology.PreviewMark{Number: number, Part: "apistage", Role: topology.PreviewChanged, App: "app"}}
	}
	stopped, starting := "STOPPED", "STARTING"
	former := preview("oldc15", 15, stopped)
	former.Mark.App = "former"
	previews := []ops.PreviewService{
		former, preview("apic15", 15, stopped), preview("webc15", 15, stopped), preview("dbc15", 15, "ACTIVE"),
		preview("apic16", 16, stopped), preview("apic17", 17, starting), preview("apic18", 18, stopped), preview("apic19", 19, stopped),
	}
	got := map[int]string{}
	for _, act := range previewWakes(read, read.Wakes(), "app", previews, nil) {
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

// A wake of the Draft copy wakes the change's Draft by its branch whatever
// its previews; a wake of the preview copy, or none named, wakes what its open
// is; a copy zcp does not know wakes nothing.
// A wake whose change HQ's read cannot tell starts nothing and is said not
// started: a later read works it again.
// witness: internal/tools/preview_wake.go | case err != nil: → case false:
func TestPreviewPass_MRWakeUnread_AnUnreadChangeIsSaidNotStarted(t *testing.T) {
	t.Parallel()
	previews := []ops.PreviewService{{Service: func() platform.ServiceStack {
		svc := runsTestService("apic15", 3000, "v-apic15")
		svc.Status = platform.ReadServiceStatus("STOPPED")
		return svc
	}(), Mark: topology.PreviewMark{Number: 15, Part: "apistage", Role: topology.PreviewChanged, App: "app"}}}
	for name, fields := range map[string]string{
		"its entry unread":   `"changes":[{"number":15,"repos":[{"repo":"api"}],"branch":"f","state":"open","previews":"run","previewBuild":"foreign"}]`,
		"the changes unread": `"changes":{}`,
	} {
		read := wakingRead(t, runsTestState(t, fields), 15)
		acts := previewWakes(read, read.Wakes(), "app", previews, nil)
		if len(acts) != 1 || len(acts[0].start) != 0 || acts[0].draft != "" || !strings.HasPrefix(acts[0].outcome, "not started: its change could not be read") {
			t.Errorf("%s: the wake acts as %+v; want nothing started, said not started as its change could not be read", name, acts)
		}
	}
}

// A wake is worked against a read taken once the state file named it, with
// its change as HQ holds it then: the read taken before carries none, the
// whole read its delivery asks carries it, and so does every read after,
// patched or whole, as the file stands.
// witness: internal/hq/mate_read.go | read.wakes = names.Wakes() → _ = names
// witness: internal/hq/mate_delivered.go | d.Type != DeliveryMerged && d.Type != DeliveryStage && d.Type != DeliveryBuild, → d.Type != DeliveryMerged && d.Type != DeliveryStage && d.Type != DeliveryBuild && d.Type != DeliveryWake,
func TestPreviewPass_MRWakeRead_AWakeIsWorkedOnAReadTakenAfterIt(t *testing.T) {
	t.Parallel()
	change := func(previews, branch string) []hq.MateChange {
		return []hq.MateChange{{Number: 15, State: hq.ChangeOpen, Previews: previews, Branch: branch, Repos: []hq.ChangeRepo{{Repo: "api"}}}}
	}
	previews := []ops.PreviewService{{Service: func() platform.ServiceStack {
		svc := runsTestService("apic15", 3000, "v-apic15")
		svc.Status = platform.ReadServiceStatus("STOPPED")
		return svc
	}(), Mark: topology.PreviewMark{Number: 15, Part: "apistage", Role: topology.PreviewChanged, App: "app"}}}
	for name, tc := range map[string]struct {
		before, after []hq.MateChange
		wake          string
		start         int
		draft         string
	}{
		"a wake delivery": {[]hq.MateChange{}, change(hq.PreviewsRun, "f"),
			`{"delivery":"w1","type":"wake","number":15,"previews":"run","branch":"f"}`, 1, ""},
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
				file.name(`"deliveries":[],"wake":[]`)
				answer := hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: "api"}}, Changes: tc.before})
				changed := make(chan struct{})
				preview := make(chan hq.MateRead, 1)
				go shareMateState(ctx, changed, file.named, file.seen(func() hq.MateRead { return answer }), noBuildRead, func(string) {}, nil, []chan hq.MateRead{preview})
				synctest.Wait()
				stale := <-preview
				answer = hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: "api"}}, Changes: tc.after})
				next := func(deliveries string) hq.MateRead {
					file.name(`"deliveries":[` + deliveries + `],"wake":[{"delivery":"w1","number":15}]`)
					changed <- struct{}{}
					synctest.Wait()
					return <-preview
				}
				fresh := next(tc.wake)
				if acts := previewWakes(stale, stale.Wakes(), "app", previews, nil); len(acts) != 0 {
					t.Errorf("the read taken before the wake acts as %+v; want nothing", acts)
				}
				acts := previewWakes(fresh, fresh.Wakes(), "app", previews, nil)
				if len(acts) != 1 || acts[0].wake.Delivery != "w1" || len(acts[0].start) != tc.start || acts[0].draft != tc.draft {
					t.Errorf("the read that saw the wake acts as %+v; want w1 alone, %d started, Draft %q", acts, tc.start, tc.draft)
				}
				merged := tc.wake + `,{"delivery":"m1","type":"merged","repo":"api","sha":"b"}`
				if patched := next(merged); len(patched.Wakes()) != 1 {
					t.Errorf("a merge patched in after the wake carries wakes %v; want w1: the file still names it", patched.Wakes())
				}
			})
		})
	}
}

// The pass works each wake once, whatever reads carry it: its record in the
// state directory names it worked, so neither a later read nor a zcp restart
// works it again, while a wake delivered while zcp was down is worked by the
// start's read. A state directory with no record takes the wakes of its first
// read as worked.
// witness: internal/tools/preview_wake.go | if i := slices.IndexFunc(w.wakes, func(t wakeTried) bool { return t.Delivery == wake.Delivery }); i < 0 || !w.wakes[i].Worked { → if true {
// witness: internal/tools/preview_wake.go | wakes = append(wakes, wakeTried{Delivery: wake.Delivery, Worked: true}) → wakes = append(wakes, wakeTried{Delivery: wake.Delivery})
// witness: internal/tools/preview_wake.go | if w.found && len(done) == 0 { → if len(done) == 0 {
func TestPreviewPass_MRWakeWorked_AWakeIsWorkedOnceAcrossReadsAndRestarts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mock, facts := wakeTestProject(nil)
		d := devGitDeps{client: mock, stateDir: t.TempDir(), rt: runtime.Info{ProjectID: "project"}}
		pass := startWakePasses(t, d)
		pass.read(t, hq.HeardMateRead(facts))
		pass.read(t, wakingRead(t, hq.HeardMateRead(facts), 15))
		pass.read(t, wakingRead(t, hq.HeardMateRead(facts), 15, 15))
		pass.read(t, wakingRead(t, hq.HeardMateRead(facts), 15, 15))
		pass.stop()
		// A restart: the start's read carries w1, w2 and w3, delivered while zcp was down.
		again := startWakePasses(t, d)
		again.read(t, wakingRead(t, hq.HeardMateRead(facts), 15, 15, 15))
		again.stop()
		said := len(pass.said("the wake of change #15")) + len(again.said("the wake of change #15"))
		if got, want := triedWakes(t, d.stateDir), "w1:1,w2:1,w3:1"; got != want || said != 3 {
			t.Errorf("the passes worked %s in %d lines, want %s in 3: each wake once; said %q", got, said, want, slices.Concat(pass.said("#15"), again.said("#15")))
		}
		fresh := devGitDeps{client: mock, stateDir: t.TempDir(), rt: runtime.Info{ProjectID: "project"}}
		first := startWakePasses(t, fresh)
		first.read(t, wakingRead(t, hq.HeardMateRead(facts), 15))
		first.read(t, wakingRead(t, hq.HeardMateRead(facts), 15, 15))
		first.stop()
		if got, want := triedWakes(t, fresh.stateDir), "w1:0,w2:1"; got != want || len(first.said("the wake of change #15")) != 1 {
			t.Errorf("with no record the passes worked %s, want %s: the first read's wakes count worked, none acted on", got, want)
		}
	})
}

// A wake whose start did not finish stays unworked: each later read's pass
// works it again, at most three passes in all, then it counts worked.
// witness: internal/tools/preview_wake.go | return "not started: " + strings.Join(failed, "; "), false → return "not started: " + strings.Join(failed, "; "), true
// witness: internal/tools/preview_wake.go | wakes[i].Worked = wakes[i].Worked || d.worked || wakes[i].Tries >= wakeTries → wakes[i].Worked = wakes[i].Worked || d.worked
func TestPreviewPass_MRWakeBound_AFailedWakeIsWorkedAgainAtMostThreeTimes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mock, facts := wakeTestProject(errors.New("refused"))
		d := devGitDeps{client: mock, stateDir: t.TempDir(), rt: runtime.Info{ProjectID: "project"}}
		pass := startWakePasses(t, d)
		pass.read(t, hq.HeardMateRead(facts))
		for range 5 {
			pass.read(t, wakingRead(t, hq.HeardMateRead(facts), 15))
		}
		pass.stop()
		want := slices.Repeat([]string{"preview pass: the wake of change #15: not started: could not start apic15: refused"}, 3)
		if got := pass.said("#15"); !slices.Equal(got, want) {
			t.Errorf("the passes said %q, want %q: a failed start retried by the next reads, three passes in all", got, want)
		}
	})
}

// stoppingUntil answers apic15 STOPPING to every listing, and to a read of the
// service by its ID until until, then with the status after.
type stoppingUntil struct {
	*platform.Mock
	until   time.Time
	after   string
	readErr error // answers every read by ID, when set
	started *atomic.Int32
}

func (s stoppingUntil) StartService(ctx context.Context, id string) (*platform.Process, error) {
	s.started.Add(1)
	return s.Mock.StartService(ctx, id)
}

func (s stoppingUntil) GetService(ctx context.Context, id string) (*platform.ServiceStack, error) {
	if s.readErr != nil {
		return nil, s.readErr
	}
	svc, err := s.Mock.GetService(ctx, id)
	if err != nil {
		return nil, err
	}
	svc.Status = platform.ReadServiceStatus("STOPPING")
	if !time.Now().Before(s.until) {
		svc.Status = platform.ReadServiceStatus(s.after)
	}
	return svc, nil
}

// A wake pressed while its preview's stop still ends is carried out once it
// reads stopped, asks nothing of one that came back, and says why when the
// stop does not end within the wait.
// witness: internal/tools/preview_wake.go | case platform.RunStopped, platform.RunStopping: → case platform.RunStopped:
// witness: internal/tools/preview_wake.go | case err != nil && !platform.ClassOf(err).WaitedOn(): → case false:
// witness: internal/tools/preview_wake.go | case err == nil && svc.Status.Stands() != platform.RunStopping: → case err == nil:
func TestPreviewPass_MRWakeStopping_AWakeWaitsOutItsPreviewsStop(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		ends   time.Duration
		after  string
		err    error
		starts int32
		worked string
		said   string
	}{
		"its stop ends":            {20 * time.Second, "STOPPED", nil, 1, "w1:1", "apic15 started or runs already"},
		"it runs again":            {20 * time.Second, "ACTIVE", nil, 0, "w1:1", "apic15 started or runs already"},
		"its stop does not end":    {time.Hour, "STOPPED", nil, 0, "", "not started: could not start apic15: it still reads STOPPING: context deadline exceeded"},
		"it failed after stopping": {20 * time.Second, "FAILED", nil, 0, "", "not started: could not start apic15: it reads FAILED"},
		"it is gone":               {20 * time.Second, "STOPPED", platform.NewPlatformError(platform.ErrServiceNotFound, "gone", ""), 0, "", "not started: could not start apic15: its stop's end could not be read: gone"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var started atomic.Int32
				mock, facts := wakeTestProject(nil)
				svc := runsTestService("apic15", 3000, "v-apic15")
				svc.ProjectID, svc.Status = "project", platform.ReadServiceStatus("STOPPING")
				mock.WithServices([]platform.ServiceStack{svc})
				d := devGitDeps{client: stoppingUntil{mock, time.Now().Add(tc.ends), tc.after, tc.err, &started}, stateDir: t.TempDir(), rt: runtime.Info{ProjectID: "project"}}
				pass := startWakePasses(t, d)
				pass.read(t, hq.HeardMateRead(facts))
				pass.read(t, wakingRead(t, hq.HeardMateRead(facts), 15))
				wait := 3 * time.Minute
				if tc.err != nil {
					wait = 3 * time.Second // a refusal ends the wait at once
				}
				time.Sleep(wait)
				synctest.Wait()
				got := pass.said("#15") // before the pass is cut: its cancel ends a wait too
				pass.stop()
				if want := []string{"preview pass: the wake of change #15: " + tc.said}; !slices.Equal(got, want) {
					t.Errorf("the pass said %q, want %q", got, want)
				}
				if got := triedWakes(t, d.stateDir); got != tc.worked || started.Load() != tc.starts {
					t.Errorf("worked %q with %d starts, want %q with %d", got, started.Load(), tc.worked, tc.starts)
				}
			})
		})
	}
}

// wakeTestProject is a Mate's project whose change 15 is open with previews
// running and its preview apic15 stopped; its start fails with startErr.
func wakeTestProject(startErr error) (*platform.Mock, hq.MateFacts) {
	svc := runsTestService("apic15", 3000, "v-apic15")
	svc.ProjectID, svc.Status = "project", platform.ReadServiceStatus("STOPPED")
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices([]platform.ServiceStack{svc}).
		WithServiceEnv("apic15-id", []platform.ServiceEnvVar{{Key: topology.PreviewMarkKey, Content: runsTestMark("apistage", topology.PreviewChanged).Encode()}}).
		WithProcess(&platform.Process{ID: "proc-start-apic15-id", Status: platform.ProcessStatusFinished})
	if startErr != nil {
		mock = mock.WithError("StartService", startErr)
	}
	app := "app"
	return mock, hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api"}}, PreviewBuilds: []hq.PreviewBuild{},
		Changes: []hq.MateChange{{Number: 15, State: hq.ChangeOpen, Previews: hq.PreviewsRun, Branch: "f", Repos: []hq.ChangeRepo{{Repo: "api"}}}}}
}

// wakePasses is one zcp service's preview pass, fed reads one by one.
type wakePasses struct {
	reads  chan hq.MateRead
	cancel context.CancelFunc
	ended  chan struct{}
	mu     sync.Mutex
	lines  []string
}

func startWakePasses(t *testing.T, d devGitDeps) *wakePasses {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	p := &wakePasses{reads: make(chan hq.MateRead), cancel: cancel, ended: make(chan struct{})}
	go func() {
		defer close(p.ended)
		keepMatePreviews(ctx, func(context.Context) (devGitDeps, bool) { return d, true }, p.reads, NewPreviewMains(), nil, func(line string) {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.lines = append(p.lines, line)
		})
	}()
	return p
}

func (p *wakePasses) read(t *testing.T, read hq.MateRead) {
	t.Helper()
	p.reads <- read
	synctest.Wait()
}

func (p *wakePasses) stop() {
	p.cancel()
	<-p.ended
}

// said are the lines naming what.
func (p *wakePasses) said(what string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var lines []string
	for _, line := range p.lines {
		if strings.Contains(line, what) {
			lines = append(lines, line)
		}
	}
	return lines
}

// triedWakes is the pass's record in stateDir: each worked wake with how
// many passes worked it, in its order.
func triedWakes(t *testing.T, stateDir string) string {
	t.Helper()
	worked := readWakesWorked(stateDir)
	if !worked.found {
		t.Fatal("the state directory holds no record of worked wakes")
	}
	var said []string
	for _, wake := range worked.wakes {
		if wake.Worked {
			said = append(said, fmt.Sprintf("%s:%d", wake.Delivery, wake.Tries))
		}
	}
	return strings.Join(said, ",")
}

// A wake the pass could not reach (the project's services unread) is said
// not started, naming its change, and stays unworked.
// witness: internal/tools/preview_pass.go | return []string{fmt.Sprintf("could not read the project's services: %v", err)}, wakesNotStarted(wakes, "the project's services could not be read") → return []string{fmt.Sprintf("could not read the project's services: %v", err)}, nil
func TestPreviewPass_MRWakeUnreached_AWakeThePassCouldNotReachIsSaidNotStarted(t *testing.T) {
	t.Parallel()
	app := "app"
	read := wakingRead(t, hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api"}}, PreviewBuilds: []hq.PreviewBuild{},
		Changes: []hq.MateChange{{Number: 15, State: hq.ChangeOpen, Previews: hq.PreviewsRun, Branch: "f", Repos: []hq.ChangeRepo{{Repo: "api"}}}}}), 15)
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithError("ListServicesDirect", errors.New("down"))
	d := devGitDeps{client: mock, stateDir: t.TempDir(), rt: runtime.Info{ProjectID: "project"}}
	_, done := previewPass(t.Context(), d, read, read.Wakes(), func() {})
	if len(done) != 1 || done[0].worked || done[0].line != "the wake of change #15: not started: the project's services could not be read" {
		t.Errorf("the pass did %+v, want the wake of change #15 said not started, unworked", done)
	}
}

// A Draft's wake is said by its pools' wakes: one pool that did not wake
// makes it not started, with that pool's reason.
// witness: internal/tools/preview_wake.go | if pool.Err != nil { → if false {
// witness: internal/tools/preview_wake.go | case act.draft != "" && draft.err != nil: → case false:
func TestPreviewPass_MRWakeDraft_ADraftWhosePoolDidNotWakeIsSaidNotStarted(t *testing.T) {
	t.Parallel()
	act := wakeAct{wake: hq.MateWake{Delivery: "w1", Number: 16}, draft: "mate/p/16"}
	woke := ops.PoolWake{Pool: "devpool1", Note: "pool devpool1 woke"}
	refused := ops.PoolWake{Pool: "devpool2", Err: errors.New("Pool 'devpool2' sleeps and did not wake: refused")}
	for name, tc := range map[string]struct {
		draft  draftWake
		want   string
		worked bool
	}{
		"a pool refused":    {draftWake{pools: []ops.PoolWake{woke, refused}}, "not started: Pool 'devpool2' sleeps and did not wake: refused", false},
		"both woke":         {draftWake{pools: []ops.PoolWake{woke, {Pool: "devpool2"}}}, "woke the pools of its Draft: devpool1, devpool2", true},
		"its leases unread": {draftWake{err: errors.New("unreadable")}, "not started: which dev copies hold mate/p/16 could not be read: unreadable", false},
		"no copy holds it":  {draftWake{}, "nothing to wake: no dev copy holds its Draft mate/p/16", true},
		"a dev service":     {draftWake{devs: []devWake{{host: "appdev"}}}, "woke the dev services of its Draft: appdev", true},
		"one unreached":     {draftWake{pools: []ops.PoolWake{woke}, devs: []devWake{{host: "appdev", err: errors.New("appdev: no answer")}}}, "not started: appdev: no answer", false},
	} {
		if got, worked := wakeOutcome(act, nil, map[string]draftWake{"mate/p/16": tc.draft}); got != tc.want || worked != tc.worked {
			t.Errorf("%s: %q (worked %t), want %q (worked %t)", name, got, worked, tc.want, tc.worked)
		}
	}
}

// checkedOutSSH answers a read of a host's checkout with the branch it is on;
// a host not in branches fails the read.
type checkedOutSSH struct {
	*rewireToolSSH
	branches map[string]string
}

func (s checkedOutSSH) ExecSSH(ctx context.Context, host, command string) ([]byte, error) {
	if strings.Contains(command, "checkout-head:") {
		branch, ok := s.branches[host]
		if !ok {
			return nil, fmt.Errorf("%s: no checkout is read here", host)
		}
		return []byte("checkout-head:" + strings.Repeat("a", 40) + "\ncheckout-branch:" + branch + "\ncheckout-clean\nlinks-none\n"), nil
	}
	return s.rewireToolSSH.ExecSSH(ctx, host, command)
}

// A wake of a Draft on a standalone dev service starts that service's stopped
// dev server, and no other branch's or application's, nor one whose checkout
// left the Draft since it was last read. A service last read on another branch
// is not asked at all.
// witness: internal/tools/preview_wake.go | draft.devs, draft.err = wakeDraftDevs(ctx, d, app, branch) → _ = wakeDraftDevs
// witness: internal/tools/preview_wake.go | if dev.Branch == nil || *dev.Branch != branch { → if dev.Branch == nil {
// witness: internal/tools/preview_wake.go | meta.HQ.AppID == app && → true &&
// witness: internal/tools/preview_wake.go | if on != branch { → if on == "" {
func TestPreviewPass_MRWakeDev_ADraftsWakeStartsItsStandaloneDevServer(t *testing.T) {
	status, state := filepath.Join(t.TempDir(), "status.json"), t.TempDir()
	t.Setenv(mate.EnvStatusFile, status)
	pairs := map[string]*workflow.ServiceMeta{"api": runsTestPair("api", "", "apistage"), "web": runsTestPair("web", "", "webstage"), "old": runsTestPair("old", "", "oldstage"), "left": runsTestPair("left", "", "leftstage")}
	pairs["old"].HQ.AppID = "former"
	draft, other := "mate/p/16", "mate/p/17"
	copies := &mate.CopyStatus{DevServices: []mate.DevCopyStatus{{Hostname: "apidev", Branch: &draft}, {Hostname: "webdev", Branch: &other}, {Hostname: "olddev", Branch: &draft}, {Hostname: "leftdev", Branch: &draft}}}
	if err := mate.UpdateStatus(status, func(s *mate.Status) { s.Copies = copies }); err != nil {
		t.Fatal(err)
	}
	ssh := &rewireToolSSH{containers: map[string]*devservertest.Container{}}
	for name, meta := range pairs {
		if err := workflow.WriteServiceMeta(state, meta); err != nil {
			t.Fatal(err)
		}
		c := devservertest.NewSupervised(`{"version":1,"servers":[{"name":"web","command":"node web.js","port":3000}]}`)
		c.Running, c.Capabilities = true, slices.Clone(devsup.Capabilities)
		c.Servers = map[string]*devsup.ServerState{"web": {Source: devsup.SourceDeclared, Desired: devsup.DesiredStopped, Status: devsup.StatusStopped}}
		ssh.containers[name+"dev"] = c
	}
	change := hq.MateChange{Number: 16, State: hq.ChangeOpen, Previews: hq.PreviewsStop, Branch: draft, Repos: []hq.ChangeRepo{{Repo: "api"}}}
	read := wakingRead(t, hq.HeardMateRead(hq.MateFacts{Changes: []hq.MateChange{change}}), 16)
	live := checkedOutSSH{ssh, map[string]string{"apidev": draft, "olddev": draft, "leftdev": other}}
	d := devGitDeps{client: platform.NewMock(), stateDir: state, ssh: live, rt: runtime.Info{ProjectID: "project"}}
	done, acted := wakePreviews(t.Context(), d, read, read.Wakes(), "app", nil, func() {})
	if len(done) != 1 || !done[0].worked || !acted || done[0].line != "the wake of change #16: woke the dev services of its Draft: apidev" {
		t.Errorf("the pass did %+v (acted %t), want apidev's dev server started", done, acted)
	}
	got := map[string]devsup.Desired{}
	for host, c := range ssh.containers {
		got[host] = c.Servers["web"].Desired
	}
	if want := map[string]devsup.Desired{"apidev": devsup.DesiredRunning, "webdev": devsup.DesiredStopped, "olddev": devsup.DesiredStopped, "leftdev": devsup.DesiredStopped}; !maps.Equal(got, want) {
		t.Errorf("the dev servers are desired %v, want %v", got, want)
	}
}

// witness: internal/tools/preview_pass.go | if !born && !at.gained { → if false {
// witness: internal/tools/preview_pass.go | at.seen, at.gained = mainEnded, → at.seen, at.gained = mainOther,
// witness: internal/tools/preview_pass.go | case found.seen == seenUnbuilt, found.outrun: → case found.seen == seenUnbuilt:
// witness: internal/tools/review_build.go | runs.ID == active && runs.Sequence > sequence && → runs.ID == active &&
// witness: internal/tools/review_build.go | build: v.Build, created: v.Created, outrun: outruns(v.Sequence)} → build: v.Build, created: v.Created}
// witness: internal/tools/review_build.go | id: p.AppVersion.ID, outrun: outruns(0)} → id: p.AppVersion.ID}
// witness: internal/tools/review_build.go | && topology.AppVersionCommit(runs.Name) != "" → && true
// witness: internal/tools/preview_pass.go | || slices.Contains(done, stage.Hostname) { → {
// witness: internal/tools/preview_pass.go | if topology.VersionBuiltFrom(running.Name, s.main) { → if topology.AppVersionCommit(running.Name) == s.main {
// witness: internal/ops/version_name.go | if processes, err = client.GetProjectProcessesDirect(ctx, projectID); err != nil { → if err == nil {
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
		{built("oldstage", "v-old"), []platform.AppVersionEvent{{ID: "v-old", Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + strings.Repeat("b", 40)}}, true},
		{built("runstage", "v-run"), []platform.AppVersionEvent{{ID: "v-run", Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + main}}, false},
		{built("failstage", "v-old2"), []platform.AppVersionEvent{
			{ID: "v-fail", Status: platform.BuildStatusDeployFailed.Status(), Name: "zcp " + main},
			{ID: "v-old2", Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + strings.Repeat("b", 40)}}, false},
		{built("buildstage", "v-old3"), []platform.AppVersionEvent{
			{ID: "v-build", Status: platform.BuildStatusBuilding.Status(), Name: "zcp " + main},
			{ID: "v-old3", Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + strings.Repeat("b", 40)}}, false},
		{built("standstage", "v-stand"), []platform.AppVersionEvent{{ID: "v-stand", Status: platform.AppVersionStatusActive.Status(), Name: "main " + main[:7]}}, false},
		{built("barestage", "v-bare"), []platform.AppVersionEvent{{ID: "v-bare", Status: platform.AppVersionStatusActive.Status(), Name: main}}, false},
		{built("dirtystage", "v-dirty"), []platform.AppVersionEvent{{ID: "v-dirty", Status: platform.AppVersionStatusActive.Status(), Name: "main " + main[:7] + "-dirty"}}, true},
		{unborn, []platform.AppVersionEvent{{ID: "v-unborn", Status: platform.BuildStatusDeployFailed.Status(), Name: "zcp " + main}}, false},
		// Zerops names a service by its last deploy, here a failed one of another commit: what runs is still told.
		{built("afterfailstage", "v-old4"), []platform.AppVersionEvent{
			{ID: "v-fail4", Status: platform.BuildStatusDeployFailed.Status(), Name: "zcp " + strings.Repeat("d", 40)},
			{ID: "v-old4", Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + strings.Repeat("b", 40)}}, true},
		{built("mainfailstage", "v-run5"), []platform.AppVersionEvent{
			{ID: "v-fail5", Status: platform.BuildStatusDeployFailed.Status(), Name: "zcp " + strings.Repeat("d", 40)},
			{ID: "v-run5", Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + main}}, false},
		// main moved back to a commit the stage ran before the one it runs.
		{built("backstage", "v-next"), []platform.AppVersionEvent{
			{ID: "v-next", Sequence: 2, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + strings.Repeat("b", 40)},
			{ID: "v-main", Sequence: 1, Status: platform.BuildStatusBackup.Status(), Name: "zcp " + main}}, true},
		{built("backfailstage", "v-next2"), []platform.AppVersionEvent{
			{ID: "v-next2", Sequence: 2, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + strings.Repeat("b", 40)},
			{ID: "v-main2", Sequence: 1, Status: platform.BuildStatusDeployFailed.Status(), Name: "zcp " + main}}, true},
		// Zerops lists main's version no more, only the build that made it.
		{built("backgonestage", "v-next3"), []platform.AppVersionEvent{
			{ID: "v-next3", Sequence: 12, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + strings.Repeat("b", 40)}}, true},
		{built("handstage", "v-hand"), []platform.AppVersionEvent{
			{ID: "v-hand", Sequence: 2, Status: platform.AppVersionStatusActive.Status(), Name: "try " + strings.Repeat("b", 7)},
			{ID: "v-main6", Sequence: 1, Status: platform.BuildStatusBackup.Status(), Name: "zcp " + main}}, false},
		{built("olderstage", "v-older"), []platform.AppVersionEvent{
			{ID: "v-main7", Sequence: 2, Status: platform.BuildStatusBackup.Status(), Name: "zcp " + main},
			{ID: "v-older", Sequence: 1, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + strings.Repeat("b", 40)}}, false},
	}
	meta := runsTestPair("api", "", "")
	meta.Stages = nil
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).
		WithProjectProcesses([]platform.Process{{ID: "build", ActionName: "stack.build", Status: platform.ProcessStatusRunning,
			ServiceStacks: []platform.ServiceStackRef{{ID: "buildstage-id"}}, AppVersion: &platform.ProcessAppVersion{ID: "v-build", Name: "zcp " + main}},
			{ID: "build-gone", ActionName: "stack.build", Status: platform.ProcessStatusFinished,
				ServiceStacks: []platform.ServiceStackRef{{ID: "backgonestage-id"}}, AppVersion: &platform.ProcessAppVersion{ID: "v-gone", Name: "zcp " + main}}}).
		// The build of main the pass finds is followed to its end (MR-REJOIN), here already reached.
		WithProcess(&platform.Process{ID: "build", ActionName: "stack.build", Status: platform.ProcessStatusFinished})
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
	end := keepMainsOnMain(t.Context(), d, read, app, listedServices(t, mock), nil)
	lines := end.lines
	deployed := make([]string, 0, len(lines))
	var left []string
	for _, line := range lines {
		stage, ok := strings.CutPrefix(line, "could not deploy main to ")
		if !ok {
			left = append(left, line)
			continue
		}
		stage, _, _ = strings.Cut(stage, ":")
		deployed = append(deployed, stage)
	}
	if !slices.Equal(deployed, want) {
		t.Fatalf("main was deployed to %v, want %v", deployed, want)
	}
	kept := []string{"v-fail does not run on failstage (DEPLOY_FAILED)", "v-main6 does not run on handstage (BACKUP)", "v-main7 does not run on olderstage (BACKUP)"}
	if !slices.EqualFunc(left, kept, func(line, want string) bool { return strings.HasPrefix(line, "main's version "+want) }) {
		t.Fatalf("the pass said %q, want why each of %q is left", left, kept)
	}
	// While another main's preview is asked again, those the pass ended with are passed by.
	if again := keepMainsOnMain(t.Context(), d, read, app, listedServices(t, mock), end.done); len(again.lines) != 0 {
		t.Errorf("asked again, the pass said %q of previews it had ended with", again.lines)
	}
}

// witness: internal/tools/preview_pass.go | main := previewStage(read, meta.HQ.Repo) → main := previewMain(read, meta.HQ.Repo)
// witness: internal/tools/preview_pass.go | if stage := repo.Stage(); stage != "" { → if stage := repo.MainHead; stage != nil { stage := *stage
func TestPreviewPass_MRHeld_AHeldStageRunsItsPinNeverTheMovedMain(t *testing.T) {
	t.Parallel()
	main, pinned, other := strings.Repeat("c", 40), strings.Repeat("b", 40), strings.Repeat("d", 40)
	svc := runsTestService("apistage", 3000, "v-pin")
	svc.ProjectID = "project"
	versions := []platform.AppVersionEvent{{ID: "v-pin", ServiceStackID: svc.ID, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + pinned}}
	for _, tc := range []struct {
		name   string
		stage  hq.StageHead
		deploy bool
		mains  map[string]string
	}{
		{"held on the commit it runs", hq.StageHead{Named: true, Commit: &pinned}, false, map[string]string{"api": pinned}},
		{"held with none pinned", hq.StageHead{Named: true}, false, map[string]string{}},
		{"updated to another commit", hq.StageHead{Named: true, Commit: &other}, true, map[string]string{"api": other}},
		{"following main", hq.StageHead{}, true, map[string]string{"api": main}},
	} {
		mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices([]platform.ServiceStack{svc}).
			WithServiceAppVersions(svc.ID, versions).WithAppVersionEvents(versions)
		meta := runsTestPair("api", "", "")
		meta.Stages = []topology.StageRef{{Hostname: svc.Name, SetupName: "api"}}
		stateDir := t.TempDir()
		if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
			t.Fatal(err)
		}
		d := devGitDeps{client: mock, stateDir: stateDir, rt: runtime.Info{ProjectID: "project",
			HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"}}}
		app := "app"
		read := hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main, StageHead: tc.stage}}})
		lines := keepMainsOnMain(t.Context(), d, read, app, listedServices(t, mock), nil).lines
		if deployed := len(lines) == 1 && strings.HasPrefix(lines[0], "could not deploy main to apistage"); deployed != tc.deploy || len(lines) > 1 {
			t.Errorf("%s: the pass answered %q, want a deploy %t", tc.name, lines, tc.deploy)
		}
		if mains, err := readMains(read); err != nil || !maps.Equal(mains, tc.mains) {
			t.Errorf("%s: B1 waits on %v (%v), want %v", tc.name, mains, err, tc.mains)
		}
	}
}

// witness: internal/tools/preview_pass.go | err = s.follow(ctx, d, at.build); err == nil { → err = nil; err == nil {
// witness: internal/tools/preview_pass.go | 	case found.seen == seenLive: → 	case found.seen == seenFailed:
// witness: internal/tools/preview_pass.go | at.addressed, err = true, s.open(ctx, d) → at.addressed, err = true, nil
func TestPreviewPass_MRRejoin_ALiveBuildOfMainIsWaitedForAndNotBuiltAgain(t *testing.T) {
	// non-parallel: the HTTP readiness wait's bounds are the package's.
	restore := ops.OverrideHTTPReadyConfigForTest(time.Millisecond, 50*time.Millisecond)
	defer restore()
	synctest.Test(t, func(t *testing.T) {
		main, older := strings.Repeat("c", 40), strings.Repeat("b", 40)
		svc := runsTestService("apistage", 3000, "v-old")
		svc.ProjectID, svc.SubdomainAccess = "project", false
		svc.ServiceStackTypeInfo = platform.ServiceTypeInfo{ServiceStackTypeCategoryName: "USER", ServiceStackTypeVersionName: "nodejs@22"}
		versions := []platform.AppVersionEvent{
			{ID: "v-main", ServiceStackID: svc.ID, Status: platform.BuildStatusBuilding.Status(), Name: "zcp " + main},
			{ID: "v-old", ServiceStackID: svc.ID, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + older},
		}
		build := platform.Process{ID: "build", ActionName: "stack.build", Status: platform.ProcessStatusRunning,
			ServiceStacks: []platform.ServiceStackRef{{ID: svc.ID}}, AppVersion: &platform.ProcessAppVersion{ID: "v-main", Name: "zcp " + main}}
		running := build
		mock := platform.NewMock().WithProject(&platform.Project{ID: "project", SubdomainHost: runsTestSubdomainHost}).WithServices([]platform.ServiceStack{svc}).WithService(&svc).
			WithServiceAppVersions(svc.ID, versions).WithAppVersionEvents(versions).
			WithProjectProcesses([]platform.Process{build}).WithProcess(&running).
			WithProcess(&platform.Process{ID: "proc-subdomain-enable-" + svc.ID, Status: platform.ProcessStatusFinished})
		// Zerops pushes a change of its processes: the wait reads the build again on each.
		pushes := make(chan struct{}, 1)
		mock.WithPushes(pushes)
		meta := runsTestPair("api", "apipool", "apistage")
		meta.Mode = topology.PlanModeStandard
		meta.Stages = []topology.StageRef{{Hostname: svc.Name, SetupName: "api"}}
		stateDir := t.TempDir()
		if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
			t.Fatal(err)
		}
		// HQ's identity names no organisation, so a deploy the pass started
		// would end in its answer, naming the stage.
		d := devGitDeps{client: mock, httpClient: okHTTP, stateDir: stateDir, rt: runtime.Info{ProjectID: "project",
			HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"}}}
		app := "app"
		read := hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}}})
		done := make(chan []string, 1)
		go func() {
			lines := keepMainsOnMain(t.Context(), d, read, app, listedServices(t, mock), nil).lines
			done <- lines
		}()
		synctest.Wait()
		select {
		case lines := <-done:
			t.Fatalf("the pass ended while main's build ran, answering %q", lines)
		default:
		}
		finished := build
		finished.Status = platform.ProcessStatusFinished
		mock.WithProcess(&finished)
		pushes <- struct{}{}
		if lines := <-done; len(lines) != 0 {
			t.Fatalf("the pass answered %q, want main's build followed to its end and nothing built", lines)
		}
		if got := mock.CallCount("EnableSubdomainAccess"); got != 1 {
			t.Errorf("apistage's subdomain was switched on %d times once the build of main it waited for ended, want once", got)
		}
	})
}

// witness: internal/tools/preview_pass.go | 	return lines, done → 	return append(lines, previewMainsPass(ctx, d, read, new(tierValues), nil).lines...), done
func TestPreviewPass_MRBeside_AMergedChangesPreviewsGoWhileTheStageStillBuilds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		main, older := strings.Repeat("c", 40), strings.Repeat("b", 40)
		stage, preview := runsTestService("apistage", 3000, "v-old"), runsTestService("apic15", 3000, "v-15")
		stage.ProjectID, preview.ProjectID = "project", "project"
		versions := []platform.AppVersionEvent{
			{ID: "v-main", ServiceStackID: stage.ID, Status: platform.BuildStatusBuilding.Status(), Name: "zcp " + main},
			{ID: "v-old", ServiceStackID: stage.ID, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + older},
		}
		build := platform.Process{ID: "build", ActionName: "stack.build", Status: platform.ProcessStatusRunning,
			ServiceStacks: []platform.ServiceStackRef{{ID: stage.ID}}, AppVersion: &platform.ProcessAppVersion{ID: "v-main", Name: "zcp " + main}}
		running := build
		mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices([]platform.ServiceStack{stage, preview}).
			WithServiceEnv("apic15-id", []platform.ServiceEnvVar{{Key: topology.PreviewMarkKey, Content: runsTestMark("apistage", topology.PreviewChanged).Encode()}}).
			WithServiceAppVersions(stage.ID, versions).WithAppVersionEvents(versions).
			WithProjectProcesses([]platform.Process{build}).WithProcess(&running).
			WithProcess(&platform.Process{ID: "proc-delete-apic15-id", Status: platform.ProcessStatusFinished})
		pushes := make(chan struct{}, 1)
		mock.WithPushes(pushes)
		meta := runsTestPair("api", "", "")
		meta.Stages = []topology.StageRef{{Hostname: stage.Name, SetupName: "api"}}
		stateDir := t.TempDir()
		if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
			t.Fatal(err)
		}
		d := devGitDeps{client: mock, stateDir: stateDir, rt: runtime.Info{ProjectID: "project",
			HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"}}}
		app := "app"
		facts := func(state string) hq.MateFacts {
			return hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}}, PreviewBuilds: []hq.PreviewBuild{},
				Changes: []hq.MateChange{{Number: 15, State: state, Previews: hq.PreviewsRun, Branch: "f", Repos: []hq.ChangeRepo{{Repo: "api"}}}}}
		}
		// The merge's read, the change still open, then the change's end.
		reads := make(chan hq.MateRead, 2)
		reads <- hq.HeardMateRead(facts(hq.ChangeOpen))
		ended := hq.HeardMateRead(facts(hq.ChangeMerged))
		reads <- ended
		mains := NewPreviewMains()
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			keepMatePreviews(ctx, func(context.Context) (devGitDeps, bool) { return d, true }, reads, mains, nil, func(string) {})
		}()
		synctest.Wait()
		if n := mock.CallCount("DeleteService"); n != 1 || mains.settled(ended) {
			t.Fatalf("while main's build ran: %d deletes, main's previews settled %t; want the merged change's preview deleted, main not settled", n, mains.settled(ended))
		}
		finished := build
		finished.Status = platform.ProcessStatusFinished
		mock.WithProcess(&finished)
		pushes <- struct{}{}
		synctest.Wait()
		if !mains.settled(ended) {
			t.Fatal("main's previews did not settle once main's build ended")
		}
		cancel()
		<-stopped
	})
}

// A main's preview zcp's commit deploy brought to an active version switches
// its subdomain on, as a zerops_deploy's would: in a Mate nothing else
// deploys a stage half, so nothing else ever would.
// witness: internal/tools/standup_pooled.go | case mate.RowStage: → case mate.StandupRowKind("stages"):
func TestMainsPreview_MROpened_ACommitDeployThatWentActiveSwitchesTheSubdomainOn(t *testing.T) {
	// non-parallel: the HTTP readiness wait's bounds are the package's.
	restore := ops.OverrideHTTPReadyConfigForTest(time.Millisecond, 50*time.Millisecond)
	defer restore()
	commit := strings.Repeat("c", 40)
	stage := runsTestService("apistage", 3000, "v-main")
	stage.ProjectID, stage.SubdomainAccess = "project", false
	stage.ServiceStackTypeInfo = platform.ServiceTypeInfo{ServiceStackTypeCategoryName: "USER", ServiceStackTypeVersionName: "nodejs@22"}
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project", SubdomainHost: runsTestSubdomainHost}).
		WithServices([]platform.ServiceStack{stage}).WithService(&stage).
		// The build of main the deploy joins, and its end.
		WithProjectProcesses([]platform.Process{{ID: "build", ActionName: "stack.build", Status: platform.ProcessStatusRunning,
			ServiceStacks: []platform.ServiceStackRef{{ID: stage.ID}}, AppVersion: &platform.ProcessAppVersion{ID: "v-main", Name: ops.AppVersionName(commit)}}}).
		WithProcess(&platform.Process{ID: "build", Status: platform.ProcessStatusFinished}).
		WithProcess(&platform.Process{ID: "proc-subdomain-enable-" + stage.ID, Status: platform.ProcessStatusFinished}).
		WithServiceAppVersions(stage.ID, []platform.AppVersionEvent{{ID: "v-main", ServiceStackID: stage.ID, Status: platform.AppVersionStatusActive.Status()}})
	stateDir := t.TempDir()
	meta := runsTestPair("api", "apipool", "apistage")
	meta.Mode = topology.PlanModeStandard
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	d := standupDeps{batch: batchDeployer{client: mock, httpClient: okHTTP, projectID: "project", stateDir: stateDir}}
	pair := &standupPair{repository: "app/api", pair: workflow.MateTierPair{RepoName: "api", Dev: workflow.MateTierRuntime{Hostname: "apipool"}}}
	service := pooledService{pair: pair, host: "apistage", kind: mate.RowStage, setup: "api"}
	rows := newStandupVerdictRows(newStandupStatus(filepath.Join(t.TempDir(), "status.json")), []pooledService{service})
	if end := d.commitDeployOne(t.Context(), pair, service, &stage, commit, nil, rows, newStandupProgress(nil)); !end.started {
		t.Fatal("the deploy of main to apistage did not start")
	}
	if got := mock.CallCounts["EnableSubdomainAccess"]; got != 1 {
		t.Errorf("apistage's subdomain was switched on %d times after main went active on it, want once", got)
	}
}

// A main's preview the stand-up made without an address, already running
// main, gets its subdomain from the preview pass without waiting for main to
// move; one zcp switched on before and someone switched off since stays off.
// witness: internal/tools/preview_pass.go | addressed: s.svc.SubdomainAccess || mainNeedsNoAddress( → addressed: true || mainNeedsNoAddress(
func TestPreviewPass_MRHeal_AStageOnMainWithNoAddressGetsIt(t *testing.T) {
	// non-parallel: the HTTP readiness wait's bounds are the package's.
	restore := ops.OverrideHTTPReadyConfigForTest(time.Millisecond, 50*time.Millisecond)
	defer restore()
	main := strings.Repeat("c", 40)
	for _, tc := range []struct {
		name    string
		stamped string
		want    int
	}{
		{"never switched on", "", 1},
		{"switched on by zcp, off since", "2026-12-01T10:00:00Z", 0},
	} {
		stage := runsTestService("apistage", 3000, "v-main")
		stage.ProjectID, stage.SubdomainAccess = "project", false
		stage.ServiceStackTypeInfo = platform.ServiceTypeInfo{ServiceStackTypeCategoryName: "USER", ServiceStackTypeVersionName: "nodejs@22"}
		versions := []platform.AppVersionEvent{{ID: "v-main", ServiceStackID: stage.ID, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + main}}
		mock := platform.NewMock().WithProject(&platform.Project{ID: "project", SubdomainHost: runsTestSubdomainHost}).
			WithServices([]platform.ServiceStack{stage}).WithService(&stage).
			WithServiceAppVersions(stage.ID, versions).WithAppVersionEvents(versions).
			WithProcess(&platform.Process{ID: "proc-subdomain-enable-" + stage.ID, Status: platform.ProcessStatusFinished})
		stateDir := t.TempDir()
		meta := runsTestPair("api", "apipool", "apistage")
		meta.Mode = topology.PlanModeStandard
		if tc.stamped != "" {
			meta.SetPublicAccess("apistage", topology.PublicAccessRecord{Intent: topology.PublicAccessAuto, SubdomainEnabledByZcpAt: tc.stamped})
		}
		if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
			t.Fatal(err)
		}
		d := devGitDeps{client: mock, httpClient: okHTTP, stateDir: stateDir, rt: runtime.Info{ProjectID: "project",
			HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"}}}
		app := "app"
		read := hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}}})
		lines := keepMainsOnMain(t.Context(), d, read, app, listedServices(t, mock), nil).lines
		if got := mock.CallCounts["EnableSubdomainAccess"]; got != tc.want {
			t.Errorf("%s: apistage's subdomain was switched on %d times, want %d (lines %q)", tc.name, got, tc.want, lines)
		}
	}
}

// Zerops switches a stage's subdomain off when a main without a port goes live.
// The next main with a port gets its address, unless a person switched the
// subdomain off while the main before had a port, also during the deploy.
// A person who switches a closed subdomain on again opens it for good.
// witness: internal/ops/public_access.go | !slices.ContainsFunc(svc.Ports, IsHTTPPort), → false,
// witness: internal/ops/public_access.go | obs.Observed.Asked, obs.Observed.FormerAsked = switches.asked, switches.formerAsked → obs.Observed.FormerAsked = switches.formerAsked
// witness: internal/tools/deploy_subdomain.go | if rec.Intent == topology.PublicAccessNone && !svc.SubdomainAccess { → if rec.Intent == topology.PublicAccessNone {
// witness: internal/ops/public_access.go | if created.After(newest) { → if true || created.After(newest) {
// witness: internal/ops/public_access.go | if action != liveOpActionSubdomainEnable && action != liveOpActionSubdomainDisable { → if action != liveOpActionSubdomainDisable {
// witness: internal/tools/preview_pass.go | || mainNeedsNoAddress(d.stateDir, s.svc)} → }
// witness: internal/tools/preview_pass.go | if _, _, err := recordMainsPublicAccess(ctx, d.client, d.rt.ProjectID, d.stateDir, s.svc.Name); err != nil { → if err := error(nil); err != nil {
func TestPreviewPass_MRFirstPort_MainGetsItsAddressWhenAPortComesBack(t *testing.T) {
	// non-parallel: the HTTP readiness wait's bounds are the package's.
	restore := ops.OverrideHTTPReadyConfigForTest(time.Millisecond, 50*time.Millisecond)
	defer restore()
	const stamp = "2026-12-01T10:00:00Z"
	switched := func(to, day, status string) platform.Process {
		return platform.Process{ID: "p-" + to, ActionName: "stack." + to + "SubdomainAccess", Status: status, Created: "2026-12-" + day + "T10:00:00.5Z"}
	}
	zcps := topology.PublicAccessRecord{Intent: topology.PublicAccessAuto, SubdomainEnabledByZcpAt: stamp}
	closed := topology.PublicAccessRecord{Intent: topology.PublicAccessNone, SubdomainEnabledByZcpAt: stamp}
	planned := topology.PublicAccessRecord{Intent: topology.PublicAccessNone}
	for _, tc := range []struct {
		name     string
		rec      topology.PublicAccessRecord
		on       bool               // the subdomain while the main with a port still ran
		switches []platform.Process // the subdomain's switches, oldest last
		want     int
	}{
		{"closed, then switched on again in Zerops", closed, true, nil, 1},
		{"planned private, then switched on in Zerops", planned, true, nil, 1},
		{"closed once Zerops had switched it off, which starts no process", closed, false, []platform.Process{switched("enable", "20", platform.ProcessStatusFinished)}, 0},
		{"closed, on and closed again", closed, true, []platform.Process{switched("disable", "22", platform.ProcessStatusFinished), switched("enable", "21", platform.ProcessStatusFinished)}, 0},
		{"closed", closed, false, nil, 0},
		{"planned private", planned, false, nil, 0},
		{"never switched on by zcp, closed by a person", topology.PublicAccessRecord{Intent: topology.PublicAccessAuto}, false, []platform.Process{switched("disable", "20", platform.ProcessStatusFinished)}, 0},
		{"on until the port went", zcps, true, nil, 1},
		{"switched off by a person", zcps, false, nil, 0},
		{"switched off by a person during the deploy", zcps, true, []platform.Process{switched("disable", "20", platform.ProcessStatusFinished), switched("enable", "01", platform.ProcessStatusFinished)}, 0},
		{"never switched on by zcp, switched off by a person during the deploy", topology.PublicAccessRecord{Intent: topology.PublicAccessSubdomain}, true, []platform.Process{switched("disable", "20", platform.ProcessStatusFinished)}, 0},
		{"switched off and on again", zcps, true, []platform.Process{switched("enable", "21", platform.ProcessStatusFinished), switched("disable", "20", platform.ProcessStatusFinished)}, 1},
		{"a switch-off still waiting behind the deploy", zcps, true, []platform.Process{switched("disable", "20", platform.ProcessStatusPending)}, 0},
		{"switched off, then on without a port to serve", zcps, true, []platform.Process{switched("enable", "21", platform.ProcessStatusFailed), switched("disable", "20", platform.ProcessStatusFinished)}, 1},
	} {
		synctest.Test(t, func(t *testing.T) { // the wait for a port that never shows takes no time
			stage := runsTestService("apistage", 3000, "v-port")
			stage.ProjectID, stage.SubdomainAccess = "project", tc.on
			stage.ServiceStackTypeInfo = platform.ServiceTypeInfo{ServiceStackTypeCategoryName: "USER", ServiceStackTypeVersionName: "nodejs@22"}
			mock := platform.NewMock().WithProject(&platform.Project{ID: "project", SubdomainHost: runsTestSubdomainHost}).
				WithProcess(&platform.Process{ID: "proc-subdomain-enable-" + stage.ID, Status: platform.ProcessStatusFinished})
			stateDir := t.TempDir()
			meta := runsTestPair("api", "apipool", "apistage")
			meta.Mode = topology.PlanModeStandard
			meta.SetPublicAccess("apistage", tc.rec)
			if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
				t.Fatal(err)
			}
			d := devGitDeps{client: mock, httpClient: okHTTP, stateDir: stateDir, rt: runtime.Info{ProjectID: "project",
				HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"}}}
			// pass runs the preview pass for main while the stage runs version, built from runs.
			app := "app"
			pass := func(version, runs, main string) {
				t.Helper()
				stage.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: version, Source: "GIT", Built: true}
				versions := []platform.AppVersionEvent{{ID: version, ServiceStackID: stage.ID, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + runs}}
				mock.WithServices([]platform.ServiceStack{stage}).WithService(&stage).
					WithServiceAppVersions(stage.ID, versions).WithAppVersionEvents(versions)
				read := hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}}})
				keepMainsOnMain(t.Context(), d, read, app, listedServices(t, mock), nil)
			}
			first, bare, again := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
			// Main moves to a commit without a port. The deploy does not start here: HQ's identity names no organisation.
			pass("v-port", first, bare)
			for i := range tc.switches {
				tc.switches[i].ServiceStacks = []platform.ServiceStackRef{{ID: stage.ID, Name: stage.Name}}
			}
			mock.WithProjectProcesses(tc.switches)
			// Zerops took the port and the subdomain with it.
			stage.Ports, stage.SubdomainAccess = nil, false
			openMainsPreview(t.Context(), mock, okHTTP, "project", stateDir, "apistage") // the end of that deploy
			reads := mock.CallCounts["ListPublicHTTPRoutings"]
			pass("v-bare", bare, bare)
			if got := mock.CallCounts["ListPublicHTTPRoutings"]; got != reads {
				t.Errorf("%s: a pass over a main without a port, already recorded, read the project's routes %d times", tc.name, got-reads)
			}
			if got := mock.CallCounts["EnableSubdomainAccess"]; got != 0 {
				t.Errorf("%s: a main without a port had its subdomain switched on %d times", tc.name, got)
			}
			mock.WithProjectProcesses(nil) // Zerops keeps about a day of them
			stage.Ports = []platform.Port{{Port: 3000, Protocol: "tcp", Scheme: "http"}}
			pass("v-again", again, again)
			if got := mock.CallCounts["EnableSubdomainAccess"]; got != tc.want {
				t.Errorf("%s: apistage's subdomain was switched on %d times once main had a port again, want %d", tc.name, got, tc.want)
			}
		})
	}
}

// witness: internal/tools/deploy_subdomain.go | && !out.Marks(obs.Created) { → && false {
func TestReconcilePublicAccess_MRPersonOpen_APersonsSwitchOnIsStamped(t *testing.T) {
	t.Parallel()
	opened := reconcilePublicAccess(topology.PublicAccessRecord{Intent: topology.PublicAccessNone}, topology.PublicAccessObserved{Subdomain: topology.SubdomainOn})
	closed := reconcilePublicAccess(opened, topology.PublicAccessObserved{Subdomain: topology.SubdomainOff})
	if opened.Intent != topology.PublicAccessSubdomain || closed.Intent != topology.PublicAccessNone {
		t.Errorf("a planned private main a person opened is recorded %+v, and %+v once closed; want subdomain, then none", opened, closed)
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
			version := []platform.AppVersionEvent{{ID: svc.ActiveAppVersion.ID, ServiceStackID: svc.ID, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + older}}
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
		go func() {
			lines := keepMainsOnMain(t.Context(), d, read, app, listedServices(t, mock), nil).lines
			done <- lines
		}()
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
// witness: internal/ops/stage_deploy.go | IsProcessLive(p.Status) && touches(p, serviceID) → IsProcessLive(p.Status)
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
		if got := read.stateOf(&tc.svc, nil); got != tc.want {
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
		return platform.ServiceEnvVar{Key: topology.PreviewMarkKey, Content: topology.PreviewMark{Number: number, Part: "appstage", Role: topology.PreviewChanged, App: "app"}.Encode()}
	}
	// The project answers its subdomain host as a bare prefix: each address
	// comes from the service's own advertised list.
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project", SubdomainHost: "a001"}).
		WithServices([]platform.ServiceStack{appstage, appc7, appc8}).
		WithServiceEnv("appc7-id", append(advertised("https://appc7-a001-3000.prg1.zerops.app"), mark(7))).
		WithServiceEnv("appc8-id", append(advertised("https://appc8-a001-3000.prg1.zerops.app"), mark(8))).
		WithServiceEnv("appstage-id", advertised("https://appstage-a001-3000.prg1.zerops.app"))
	p := mateRuns{client: mock, projectID: "project", stateDir: stateDir, statusPath: path, log: func(line string) { t.Error(line) }, repos: placedInApp}
	p.publish(t.Context())
	status, err := mate.ReadStatus(path)
	if err != nil || status.Runs == nil {
		t.Fatalf("the status file holds no runs (%v)", err)
	}
	want := map[string]string{
		"appc7":    "https://appc7-a001-3000.prg1.zerops.app",
		"appc8":    "",
		"appstage": "https://appstage-a001-3000.prg1.zerops.app",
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

// witness: internal/tools/preview_pass.go | return []string{fmt.Sprintf("kept every preview as it is: %v", err)}, wakesNotStarted(wakes, err.Error()) → return nil, nil
func TestPreviewPass_MRPassUnread_AnUnansweredReadActsOnNothingAndSaysWhy(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project"})
	d := devGitDeps{client: mock, stateDir: t.TempDir(), rt: runtime.Info{ProjectID: "project"}}
	read := hq.MateRead{Cause: errors.New("hq unavailable")}
	lines, _ := previewPass(t.Context(), d, read, nil, func() {})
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
			WithServiceAppVersions("apistage-id", []platform.AppVersionEvent{{ID: "v-old", ServiceStackID: "apistage-id", Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + older}}).
			WithAppVersionEvents([]platform.AppVersionEvent{{ID: "v-old", ServiceStackID: "apistage-id", Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + older}})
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
		_, _ = previewPass(t.Context(), d, read, nil, func() {
			at = append(at, fmt.Sprintf("deleted %d, main read %d", mock.CallCount("DeleteService"), mock.CallCount("GetService")))
		})
		if want := []string{"deleted 1, main read 0"}; !slices.Equal(at, want) {
			t.Fatalf("runs written at %v, want %v: once the delete ended, before main's preview is looked at", at, want)
		}
		// HQ's identity names no organisation, so the deploy main's previews
		// then start ends in its answer.
		if lines := previewMainsPass(t.Context(), d, read, new(tierValues), nil).lines; !slices.ContainsFunc(lines, func(line string) bool { return strings.HasPrefix(line, "could not deploy main to apistage") }) {
			t.Fatalf("main's preview was not brought to main after the runs were written: %v", lines)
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
	got, worked := wakeOutcome(act, unstarted, nil)
	if worked || !strings.HasPrefix(got, "not started: webc15's start") || !strings.Contains(got, "start-webc15") || strings.Contains(got, "apic15") {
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
		}), noBuildRead, func(string) {}, nil, []chan hq.MateRead{preview})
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

// listedServices is what the pass is handed: the project's services as Zerops
// lists them, each with its running version's name.
func listedServices(t *testing.T, mock *platform.Mock) []platform.ServiceStack {
	t.Helper()
	services, err := mock.ListServicesDirect(t.Context(), "project")
	if err != nil {
		t.Fatal(err)
	}
	return services
}

// witness: internal/tools/mate_runs.go | case word == platform.RunRunning: → case word != platform.RunEmpty:
// witness: internal/tools/mate_runs.go | word := svc.Runs(work) → word := svc.Status.Stands()
// witness: internal/tools/mate_runs.go | 		if !svc.HasDeployedCode() { → 		if false {
func TestMateRuns_MRProved_OnlyAVersionThatServesRuns(t *testing.T) {
	t.Parallel()
	process := func(action string) []platform.Process {
		return []platform.Process{{ID: action, ActionName: action, Status: platform.ProcessStatusRunning, ServiceStacks: []platform.ServiceStackRef{{ID: "apic15-id"}}}}
	}
	version := &platform.ActiveAppVersionDigest{ID: "v-1", Source: "GIT", Built: true}
	for _, tc := range []struct {
		name, status string
		version      *platform.ActiveAppVersionDigest
		processes    []platform.Process
		state        string
		addressed    bool
	}{
		{"runs its version", "ACTIVE", version, nil, mate.RunRunning, true},
		{"scales", "SCALING", version, nil, mate.RunRunning, true},
		{"never had a version", "ACTIVE", nil, nil, mate.RunUnknown, false},
		{"waits for its first version", "READY_TO_DEPLOY", nil, nil, mate.RunUnknown, false},
		{"no word read", "", version, nil, mate.RunUnknown, true},
		{"a word nobody knows", "TELEPORTING", version, nil, mate.RunUnknown, true},
		{"starts", "STARTING", version, nil, mate.RunWaking, true},
		{"stops", "STOPPING", version, nil, mate.RunUnknown, true},
		{"a stop runs", "ACTIVE", version, process("stack.stop"), mate.RunUnknown, true},
		{"restarts", "ACTIVE", version, process("stack.restart"), mate.RunUnknown, true},
	} {
		svc := runsTestService("apic15", 3000, "")
		svc.Status, svc.ActiveAppVersion = platform.ReadServiceStatus(tc.status), tc.version
		read := mateRunsRead{metas: []*workflow.ServiceMeta{runsTestPair("api", "", "apistage")}, services: []platform.ServiceStack{svc},
			previews: []ops.PreviewService{{Service: svc, Mark: runsTestMark("apistage", topology.PreviewChanged)}},
			failed:   map[string]bool{}, unread: map[string]bool{}, processes: tc.processes, addresses: map[string]string{svc.ID: "https://apic15.example.test"}}
		runs := mateRunsOf(read, nil)
		if len(runs) != 1 || runs[0].State != tc.state || (runs[0].Address != "") != tc.addressed {
			t.Errorf("%s: runs = %+v, want one %s, addressed %v", tc.name, runs, tc.state, tc.addressed)
		}
	}
}

// witness: internal/tools/mate_runs.go | same := func(a, b string) bool { return a == b || → same := func(a, b string) bool { return a != b ||
func TestMateRuns_MRSameRun_AnotherServiceOrAcquisitionInheritsNothing(t *testing.T) {
	t.Parallel()
	failed := mate.Run{Slot: mate.RunPreview, Repo: "api", Part: "apistage", Setup: "api", Host: "apic15", Change: 15, Role: "changed", ServiceID: "gone-id", State: mate.RunFailed}
	svc := runsTestService("apic15", 3000, "v-1")
	asleep := mate.Run{Slot: mate.RunDev, Repo: "app", Part: "webstage", Setup: "app", Host: "webpool-3", Branch: "feature/cart", AcquiredAt: "2026-12-16T09:00:00Z", State: mate.RunAsleep}
	read := mateRunsRead{metas: []*workflow.ServiceMeta{runsTestPair("api", "", "apistage"), runsTestPair("app", "webpool", "webstage")},
		services: []platform.ServiceStack{svc}, previews: []ops.PreviewService{{Service: svc, Mark: runsTestMark("apistage", topology.PreviewChanged)}},
		failed: map[string]bool{}, unread: map[string]bool{svc.ID: true}}
	if runs := mateRunsOf(read, []mate.Run{failed}); len(runs) != 1 || runs[0].State != mate.RunRunning {
		t.Errorf("a new service under the old name = %+v, want one running", runs)
	}
	read = mateRunsRead{metas: read.metas, err: context.DeadlineExceeded, copies: &mate.CopyStatus{Leases: []mate.LeaseCopyStatus{
		{Alias: "webpool-3", Pool: "webpool", Branch: "feature/cart", State: mate.CopyRunning, AcquiredAt: "2026-12-17T09:00:00Z"}}}}
	if runs := mateRunsOf(read, []mate.Run{asleep}); len(runs) != 1 || runs[0].State != mate.RunRunning {
		t.Errorf("a new acquisition of the copy = %+v, want one running", runs)
	}
}

// witness: internal/tools/mate_runs.go | Awaits: read.awaits, → Awaits: nil,
// witness: internal/tools/mate_runs.go | runs[i].Awaits = hosts → runs[i].Awaits = hosts[:0]
func TestMateRuns_MRAwaits_AWaitAloneUpdatesEveryMain(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "status.json")
	t.Setenv(mate.EnvStatusFile, path)
	services := make([]platform.ServiceStack, 0, 2)
	for _, repo := range []string{"api", "web"} {
		if err := workflow.WriteServiceMeta(dir, runsTestPair(repo, "", repo+"stage")); err != nil {
			t.Fatal(err)
		}
		services = append(services, runsTestService(repo+"stage", 3000, "v1"))
	}
	p := mateRuns{client: platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices(services),
		projectID: "project", stateDir: dir, statusPath: path, log: func(line string) { t.Error(line) }}
	g := tierGate{rt: runtime.Info{MateEnabled: true}, stateDir: dir, waiting: []string{"redis", "db"}}
	check := func(want ...string) {
		t.Helper()
		status, err := mate.ReadStatus(path)
		if err != nil || status.Runs == nil || len(*status.Runs) != 2 {
			t.Fatalf("want two main runs, got %v (%v)", status.Runs, err)
		}
		for _, run := range *status.Runs {
			got, present := runsJSON(t, run).(map[string]any)["awaits"]
			if present != (len(want) > 0) || !reflect.DeepEqual(got, runsJSON(t, want)) {
				t.Errorf("%s awaits %v, want %v", run.Host, got, want)
			}
		}
	}
	if err := g.record(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.publish(t.Context())
	check("db", "redis")
	g.waiting = nil
	g.allowed = map[string]string{"redis": "ask"}
	if err := g.record(t.Context()); err != nil {
		t.Fatal(err)
	}
	check()
	g.waiting = []string{"db"}
	if err := g.record(t.Context()); err != nil {
		t.Fatal(err)
	}
	check("db")
	g.waiting, g.allowed = nil, nil
	if err := g.record(t.Context()); err != nil {
		t.Fatal(err)
	}
	check()
}
