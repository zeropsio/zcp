package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// namedAt is where Zerops holds the name of the version a reader asks about.
type namedAt struct {
	// service, process and search are the name in the service's own read, in
	// a process of the project (action, a build by default) and in the name
	// search; nil where that read does not hold the version.
	service, process, search *string
	action                   string
	// unread are the reads Zerops does not answer.
	unread []string
	// bare is a service that runs no deployed code: no version, or the
	// placeholder it was imported with.
	bare string
}

var whichCommitCells = func() []struct {
	name string
	at   namedAt
} {
	commit := strings.Repeat("a", 40)
	zcp, none := ops.AppVersionName(commit), ""
	bare, clean, dirty := commit, "main "+commit[:7], "main "+commit[:7]+"-dirty"
	candidate, other := topology.AppVersionPrefix+"candidate", ops.AppVersionName(strings.Repeat("b", 40))
	const processes, search = "GetProjectProcessesDirect", "ListServiceAppVersionNames"
	return []struct {
		name string
		at   namedAt
	}{
		{"its service names it", namedAt{service: &zcp}},
		{"its service says it has no name", namedAt{service: &none}},
		{"its build is listed", namedAt{process: &zcp, search: &zcp}},
		{"its build is listed, the search lags", namedAt{process: &zcp}},
		{"only a later deploy of it is listed", namedAt{process: &zcp, action: "stack.deploy", search: &zcp}},
		{"only a later deploy of it is listed, the search lags", namedAt{process: &zcp, action: "stack.deploy"}},
		{"only the search holds it", namedAt{search: &zcp}},
		{"the search says it has no name", namedAt{search: &none}},
		{"no read holds it yet", namedAt{}},
		{"its service names it, the processes unread", namedAt{service: &zcp, unread: []string{processes}}},
		{"the processes unread", namedAt{search: &zcp, unread: []string{processes}}},
		{"the search unread, its build listed", namedAt{process: &zcp, unread: []string{search}}},
		{"the search unread", namedAt{unread: []string{search}}},
		{"named by the bare commit", namedAt{service: &bare}},
		{"named by a clean checkout", namedAt{service: &clean}},
		{"named by a dirty checkout", namedAt{service: &dirty}},
		{"named by a preview's candidate", namedAt{service: &candidate}},
		{"named by another commit", namedAt{service: &other}},
		{"named by another commit, only the search holds it", namedAt{search: &other}},
		{"it runs no version", namedAt{bare: "none"}},
		{"it runs the placeholder of its import", namedAt{bare: "placeholder"}},
	}
}()

// client holds svc, whose version asked about is the one with the ID version.
func (at namedAt) client(svc *platform.ServiceStack, version string, versions ...platform.AppVersionEvent) *platform.Mock {
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices([]platform.ServiceStack{*svc}).
		WithServiceAppVersions(svc.ID, versions)
	if at.process != nil {
		mock.WithProjectProcesses([]platform.Process{{ID: "p-1", ActionName: cmp.Or(at.action, "stack.build"), Status: platform.ProcessStatusFinished,
			ServiceStacks: []platform.ServiceStackRef{{ID: svc.ID}}, AppVersion: &platform.ProcessAppVersion{ID: version, Name: *at.process}}})
	}
	for _, read := range at.unread {
		mock.WithError(read, platform.NewPlatformError(platform.ErrAPITimeout, "unanswered", ""))
	}
	return mock
}

// namesSearched is a client whose name search holds names, apart from its
// service's own read.
type namesSearched struct {
	platform.Client
	names map[string]string
}

func (c namesSearched) ListServiceAppVersionNames(ctx context.Context, projectID, serviceID string) (map[string]string, error) {
	if _, err := c.Client.ListServiceAppVersionNames(ctx, projectID, serviceID); err != nil {
		return nil, err
	}
	return c.names, nil
}

// running is a stage as at says, with the client that answers for it.
func (at namedAt) running() (*platform.ServiceStack, platform.Client) {
	svc := runsTestService("apistage", 3000, "v-1")
	svc.ProjectID = "project"
	svc.ActiveAppVersion.Name = at.service
	versions := []platform.AppVersionEvent{{ID: "v-1", ServiceStackID: svc.ID, Status: platform.AppVersionStatusActive.Status(), Created: "2026-12-01T10:00:00Z"}}
	switch at.bare {
	case "none":
		svc.ActiveAppVersion, versions = nil, nil
	case "placeholder":
		empty := ""
		svc.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "v-1", Name: &empty, Source: platform.AppVersionSourceNone}
	}
	return &svc, at.searched(at.client(&svc, "v-1", versions...), "v-1")
}

func (at namedAt) searched(client platform.Client, version string) platform.Client {
	names := map[string]string{}
	if at.search != nil {
		names[version] = *at.search
	}
	return namesSearched{client, names}
}

// whichCommitAnswers is what every reader of this package answers to each
// cell; main and a change's head are the commit a zcp names.
var whichCommitAnswers = []struct {
	reader string
	answer func(t *testing.T, at namedAt) string
}{
	{"kept row of a stand-up", func(t *testing.T, at namedAt) string {
		t.Helper()
		svc, client := at.running()
		if !svc.HasDeployedCode() {
			return "no row is kept: it is built"
		}
		pair := &standupPair{repository: "app/api", pair: workflow.MateTierPair{RepoName: "api", Dev: workflow.MateTierRuntime{Hostname: "apipool"}}}
		service := pooledService{pair: pair, host: svc.Name, kind: mate.RowStage, setup: "api"}
		rows := newStandupVerdictRows(newStandupStatus(filepath.Join(t.TempDir(), "status.json")), []pooledService{service})
		standupDeps{batch: batchDeployer{client: client, projectID: "project"}}.keepBuilt(t.Context(), service, svc, rows)
		return cmp.Or(rows.inputs[svc.Name].Commit, "names no commit")
	}},
	{"pass over main's preview", func(t *testing.T, at namedAt) string {
		t.Helper()
		svc, client := at.running()
		d := devGitDeps{client: client, stateDir: t.TempDir(), rt: runtime.Info{ProjectID: "project"}}
		look, err := mainStage{svc: svc, main: strings.Repeat("a", 40), gained: gainedIn(t.TempDir())}.look(t.Context(), d)
		switch {
		case unanswered(err):
			return "asks again: " + err.Error()
		case err != nil:
			return "leaves it: " + err.Error()
		}
		return map[mainSeen]string{mainRuns: "runs main", mainBuilds: "builds main", mainEnded: "main ended there", mainOther: "deploys main", mainNone: "leaves it to the stand-up"}[look.seen]
	}},
	{"runs value", func(t *testing.T, at namedAt) string {
		t.Helper()
		_, client := at.running()
		return whichCommitRuns(t, client, func(run mate.Run) string {
			if run.Commit == nil {
				return "names no commit"
			}
			return *run.Commit
		})
	}},
	{"runs value, the version failed", func(t *testing.T, at namedAt) string {
		t.Helper()
		if at.service != nil || at.bare != "" {
			return "cannot be: a service names only what it runs"
		}
		name := "main"
		svc := runsTestService("apistage", 3000, "v-0")
		svc.ProjectID, svc.ActiveAppVersion.Name = "project", &name
		client := at.searched(at.client(&svc, "v-1",
			platform.AppVersionEvent{ID: "v-1", ServiceStackID: svc.ID, Status: platform.BuildStatusBuildFailed.Status(), Created: "2026-12-02T10:00:00Z"},
			platform.AppVersionEvent{ID: "v-0", ServiceStackID: svc.ID, Status: platform.AppVersionStatusActive.Status(), Created: "2026-12-01T10:00:00Z"}), "v-1")
		return whichCommitRuns(t, client, func(run mate.Run) string { return cmp.Or(run.FailedCommit, "names no failed commit") })
	}},
	{"a change's preview", func(t *testing.T, at namedAt) string {
		t.Helper()
		svc, client := at.running()
		_, found, err := reviewReadStageVersion(t.Context(), devGitDeps{client: client, rt: runtime.Info{ProjectID: "project"}}, svc.ID, strings.Repeat("a", 40))
		switch {
		case unanswered(err):
			return "asks again: " + err.Error()
		case err != nil:
			return "refuses: " + err.Error()
		}
		return map[previewSeen]string{seenAbsent: "no version of the head", seenActive: "the head runs"}[found.seen]
	}},
	{"where", func(t *testing.T, at namedAt) string {
		t.Helper()
		return whichCommitWhere(t, at)
	}},
	{"verify of a stage", func(t *testing.T, at namedAt) string {
		t.Helper()
		dir := t.TempDir()
		if err := workflow.WriteServiceMeta(dir, runsTestPair("api", "apipool", "apistage")); err != nil {
			t.Fatal(err)
		}
		_, client := at.running()
		stage := readStageVersions(t.Context(), client, "project", dir, true, true)["apistage"]
		if stage.id == "" {
			return "runs nothing"
		}
		return cmp.Or(stage.commit, "names no commit")
	}},
}

// whichCommitRuns is what said reads from the runs value's run of apistage.
func whichCommitRuns(t *testing.T, client platform.Client, said func(mate.Run) string) string {
	t.Helper()
	read := mateRunsRead{metas: []*workflow.ServiceMeta{runsTestPair("api", "apipool", "apistage")}}
	mateRuns{client: client, projectID: "project"}.readZerops(t.Context(), &read)
	if read.err != nil {
		return "unread: " + read.err.Error()
	}
	runs := mateRunsOf(read, nil)
	if len(runs) == 0 {
		return "says no run"
	}
	return said(runs[0])
}

// whichCommitWhere is what where says apistage runs, no run of it stored.
func whichCommitWhere(t *testing.T, at namedAt) string {
	t.Helper()
	dir := t.TempDir()
	pair := runsTestPair("api", "apipool", "apistage")
	pair.BootstrappedAt = "2026-12-01"
	if err := workflow.WriteServiceMeta(dir, pair); err != nil {
		t.Fatal(err)
	}
	svc, client := at.running()
	client.(namesSearched).Client.(*platform.Mock).WithServices([]platform.ServiceStack{*svc, swarmPoolService("svc-pool", "apipool", "STOPPED")})
	g := newWhereGatherer(ops.LeaseDeps{Client: client, ProjectID: "project", StateDir: dir}, runtime.Info{}, nil, time.Now())
	if err := g.gather(t.Context()); err != nil {
		t.Fatal(err)
	}
	stages := g.facts().Stages
	if len(stages) != 1 {
		t.Fatalf("where tells of %d stages, want apistage alone: %+v", len(stages), stages)
	}
	return cmp.Or(stages[0].Unread, stages[0].Version, "runs nothing")
}

// witness: internal/ops/version_name.go | names[active.ID] = *active.Name → _ = active.Name
// witness: internal/ops/version_name.go | if _, ok := v.names[id]; !ok { → if _, ok := v.names[id]; ok {
// witness: internal/tools/standup_pooled.go | running, _ := ops.RunningVersion(ctx, d.batch.client, d.batch.projectID, svc) → running := ops.NamedVersion{}
// witness: internal/tools/where.go | for _, host := range service.PairStageHostnames() { → for _, host := range service.PairStageHostnames()[:0] {
// witness: internal/tools/verify.go | running, _ := ops.RunningVersion(ctx, client, projectID, service) → running := ops.NamedVersion{}
// witness: internal/tools/where.go | if i := g.service(event.host); event.err == nil { → if i := g.service(event.host); event.err != nil {
func TestWhichCommit_WCReaders_EveryReaderAnswersEachCellAsStored(t *testing.T) {
	t.Parallel()
	const file = "testdata/which_commit.json"
	got := map[string]map[string]string{}
	for _, reader := range whichCommitAnswers {
		got[reader.reader] = map[string]string{}
		for _, cell := range whichCommitCells {
			answer := strings.ReplaceAll(reader.answer(t, cell.at), strings.Repeat("a", 40), "<commit>")
			got[reader.reader][cell.name] = strings.ReplaceAll(answer, strings.Repeat("b", 40), "<another commit>")
		}
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]map[string]string
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	for reader, answers := range got {
		for cell, answer := range answers {
			if was, ok := stored[reader][cell]; !ok || was != answer {
				t.Errorf("%s, %s: %q, stored %q", reader, cell, answer, was)
			}
		}
	}
	if len(stored) != len(got) {
		t.Errorf("%s holds %d readers, the table %d", file, len(stored), len(got))
	}
	if t.Failed() {
		now, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s as the readers answer now:\n%s", file, now)
	}
}

// witness: internal/workflow/work_session.go | earlier.AppVersionID == attempt.AppVersionID → earlier.InFlight()
// witness: internal/tools/workflow_record_deploy.go | AppVersionID: judged.ID → AppVersionID: ""
func TestWhichCommit_WCRecord_ARecordedDeployHasItsOwnVersionsCommit(t *testing.T) {
	commit := strings.Repeat("a", 40)
	const inFlight = workflow.DeployBuildInFlightError
	recordDeploy := func(t *testing.T, dir string) {
		t.Helper()
		client := aiKeyMock().WithServiceAppVersions("svc-app", []platform.AppVersionEvent{
			{ID: "v-2", ServiceStackID: "svc-app", Source: "CLI", Status: platform.AppVersionStatusActive.Status(), Sequence: 2, Build: &platform.BuildInfo{}, Created: time.Now().UTC().Format(time.RFC3339)}})
		if result, _, err := handleRecordDeploy(t.Context(), client, nil, "proj-1", dir, WorkflowInput{TargetService: "app"}, runtime.Info{}); err != nil || result.IsError {
			t.Fatalf("record-deploy: %v, %s", err, getTextContent(t, result))
		}
	}
	rollback := func(t *testing.T, dir string) {
		t.Helper()
		recordEndedAttempt(dir, "app", endedAttempt(workflow.DeployAttempt{Strategy: deployStrategyRollbackLabel, AppVersionID: "v-2"},
			&ops.DeployResult{Status: platform.BuildStatusDeployed}, "2026-12-23T04:10:00Z"), false)
	}
	for _, tc := range []struct {
		name   string
		before []workflow.DeployAttempt
		record func(*testing.T, string)
		commit string
		dirty  bool
	}{
		{"record-deploy of the version whose wait ran out", []workflow.DeployAttempt{{Error: inFlight, SHA: commit, AppVersionID: "v-2"}}, recordDeploy, commit, false},
		{"the same from a dirty tree", []workflow.DeployAttempt{{Error: inFlight, SHA: commit, Dirty: true, AppVersionID: "v-2"}}, recordDeploy, commit, true},
		{"the same with a refused deploy between", []workflow.DeployAttempt{{Error: inFlight, SHA: commit, AppVersionID: "v-2"}, {Error: "refused"}}, recordDeploy, commit, false},
		{"record-deploy of another version", []workflow.DeployAttempt{{Error: inFlight, SHA: commit, AppVersionID: "v-1"}}, recordDeploy, "", false},
		{"record-deploy after a deploy whose version was not seen", []workflow.DeployAttempt{{Error: inFlight, SHA: commit}}, recordDeploy, "", false},
		{"record-deploy after a deploy that ended", []workflow.DeployAttempt{{SucceededAt: "2026-12-23T03:00:00Z", SHA: commit, AppVersionID: "v-1"}}, recordDeploy, "", false},
		{"record-deploy alone", nil, recordDeploy, "", false},
		{"a rollback while another version builds", []workflow.DeployAttempt{{Error: inFlight, SHA: commit, AppVersionID: "v-1"}}, rollback, "", false},
		{"a rollback to a version deployed here", []workflow.DeployAttempt{{SucceededAt: "2026-12-23T03:00:00Z", SHA: commit, AppVersionID: "v-2"}, {Error: inFlight, AppVersionID: "v-1"}}, rollback, commit, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "app", Mode: topology.PlanModeSimple, BootstrappedAt: "2026-11-25"}); err != nil {
				t.Fatal(err)
			}
			if err := workflow.SaveWorkSession(dir, workflow.NewWorkSession("proj-1", string(workflow.EnvContainer), "ship it", []string{"app"})); err != nil {
				t.Fatal(err)
			}
			for _, attempt := range tc.before {
				if err := workflow.RecordDeployAttempt(dir, "app", attempt); err != nil {
					t.Fatal(err)
				}
			}
			tc.record(t, dir)
			ws, err := workflow.CurrentWorkSession(dir)
			if err != nil || ws == nil {
				t.Fatalf("session: %v, %v", ws, err)
			}
			got := ws.Deploys["app"][len(ws.Deploys["app"])-1]
			if got.AppVersionID != "v-2" || got.SHA != tc.commit || got.Dirty != tc.dirty {
				t.Errorf("recorded version %q, commit %q, dirty %v; want v-2, %q, %v", got.AppVersionID, got.SHA, got.Dirty, tc.commit, tc.dirty)
			}
		})
	}
}
