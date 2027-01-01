package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// deployEnd is one way a deploy can end: the word its version has once the
// push ran, and what else happened.
type deployEnd struct {
	name, word string
	// failedPipeline is a version whose build Zerops marked as failed.
	failedPipeline bool
	// unread is a version zcp may not read.
	unread bool
	// zeropsFailed is a build that Zerops itself failed, processesUnread one
	// zcp cannot read that of.
	zeropsFailed, processesUnread bool
	push                          pushFate
}

// pushFate is what became of the push itself.
type pushFate int

const (
	pushWent pushFate = iota
	// pushConfigRefused is a zerops.yaml that Zerops refuses before the push,
	// told at the last read every door makes before it.
	pushConfigRefused
	// pushCut is a session that ended before the upload did.
	pushCut
	// pushAnswerLost is a session that ended once the build was asked for.
	pushAnswerLost
	// pushEndedAlone is a zcli that ended with an error and left no build.
	pushEndedAlone
)

var deployEnds = []deployEnd{
	{name: "ACTIVE", word: "ACTIVE"},
	{name: "ACTIVE, a newer version replaced it since", word: "BACKUP"},
	{name: "BUILD_VALIDATION_FAILED", word: "BUILD_VALIDATION_FAILED"},
	{name: "BUILD_FAILED", word: "BUILD_FAILED"},
	{name: "BUILD_FAILED by Zerops itself", word: "BUILD_FAILED", zeropsFailed: true},
	{name: "BUILD_FAILED, the processes not read", word: "BUILD_FAILED", processesUnread: true},
	{name: "PREPARING_RUNTIME_FAILED", word: "PREPARING_RUNTIME_FAILED"},
	{name: "DEPLOY_FAILED", word: "DEPLOY_FAILED"},
	{name: "CANCELED", word: "CANCELED"},
	{name: "BUILDING, its pipeline marked failed", word: "BUILDING", failedPipeline: true},
	{name: "BUILDING past the wait", word: "BUILDING"},
	{name: "a word zcp does not know", word: "SOME_NEW_WORD"},
	{name: "not read", word: "ACTIVE", unread: true},
	{name: "sent, the answer lost", word: "ACTIVE", push: pushAnswerLost},
	{name: "the push cut before its upload", push: pushCut},
	{name: "zcli ended before a build", push: pushEndedAlone},
	{name: "Zerops refused the configuration", push: pushConfigRefused},
}

// deployDoor is one way code is sent, or a version put up, to one kind of
// target. tell answers how it told end and what it wrote down of the attempt;
// cannot says why an end does not happen there.
type deployDoor struct {
	name   string
	cannot func(end deployEnd) string
	tell   func(t *testing.T, p *deployEndProject) any
}

var deployDoors = []deployDoor{
	{name: "ssh to a stage", tell: pushOverSSH("appstage")},
	{name: "ssh to a stage, taken up", cannot: neverKept, tell: takenUpSSH("appstage")},
	{name: "ssh to its own service", tell: pushOverSSH("appdev")},
	{name: "ssh to its own service, taken up", cannot: neverKept, tell: takenUpSSH("appdev")},
	{name: "ssh to a pool", tell: pushOverSSH("webpool")},
	{name: "ssh to a pool, taken up", cannot: neverKept, tell: takenUpSSH("webpool")},
	{name: "batch to a stage", tell: pushInBatch("appstage")},
	{name: "batch to its own service", tell: pushInBatch("appdev")},
	{name: "batch to a pool", tell: pushInBatch("webpool")},
	{name: "laptop to a stage", cannot: notOnALaptop, tell: pushFromLaptop("appstage")},
	{name: "laptop to a stage, taken up", cannot: neverKept, tell: takenUpLaptop("appstage")},
	{name: "laptop to a pool", cannot: notOnALaptop, tell: pushFromLaptop("webpool")},
	{name: "laptop to a pool, taken up", cannot: neverKept, tell: takenUpLaptop("webpool")},
	{name: "an older version", cannot: notWithoutABuild, tell: putUp("av-old", false)},
	{name: "an older version, taken up", cannot: keptWithoutABuild, tell: putUp("av-old", true)},
	{name: "the newest version again", cannot: notWithoutABuild, tell: putUp(appVersionLatest, false)},
	{name: "the newest version again, taken up", cannot: keptWithoutABuild, tell: putUp(appVersionLatest, true)},
	{name: "the supervisor's redeploy", tell: supervisorsRedeploy},
	{name: "git push", cannot: notByGit, tell: pushByGit(false)},
	{name: "git push, taken up", cannot: notByGit, tell: pushByGit(true)},
}

func neverKept(end deployEnd) string {
	if end.push != pushWent {
		return "a deploy is kept once its push went through, and then its build's end is all there is"
	}
	return ""
}

func notOnALaptop(end deployEnd) string {
	if end.push == pushCut {
		return "zcli runs beside zcp, so no session carries the push"
	}
	return ""
}

func notWithoutABuild(end deployEnd) string {
	switch {
	case end.push == pushCut, end.push == pushEndedAlone:
		return "no zcli runs"
	case end.word == "BACKUP", end.failedPipeline:
		return "the end of the process that puts the version up is read, not the version"
	case end.word != "" && platform.ReadVersionStatus(end.word).Failed() && end.word != "DEPLOY_FAILED":
		return "nothing is built"
	}
	return ""
}

func keptWithoutABuild(end deployEnd) string {
	return cmp.Or(neverKept(end), notWithoutABuild(end))
}

func notByGit(end deployEnd) string {
	if end.push != pushWent {
		return "no build follows a git push that failed, and git's own words tell why"
	}
	return ""
}

// deployEndProject is a project where a deploy comes to end.
type deployEndProject struct {
	end      deployEnd
	stateDir string
	client   *platform.Mock
	logs     platform.LogFetcher
}

const (
	deployEndDir   = "/var/www"
	deployEndWords = "error: the push's"
)

var (
	errDeployEndRefused = platform.NewPlatformError(platform.ErrPermissionDenied, "this key may not read the service", "")
	deployEndAuth       = &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}
	deployEndIDs        = map[string]string{"appdev": "svc-dev", "appstage": "svc-stage", "webpool": "svc-pool"}
)

// newDeployEndProject is a pair on a shared code volume, deployed before and
// delivered by git push, beside a dev pool. A work session holds all three.
func newDeployEndProject(t *testing.T, end deployEnd, stateDir string) *deployEndProject {
	t.Helper()
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
		Hostname: "appdev", Mode: topology.PlanModeStandard, Stages: []topology.StageRef{{Hostname: "appstage", SetupName: "prod"}},
		GitPushState: topology.GitPushConfigured, BuildIntegration: topology.BuildIntegrationActions, RemoteURL: "https://example.test/app.git",
		CodeVolume: &topology.CodeVolume{Hostname: "appcode", MountPath: "/var/www/app"}, BootstrappedAt: "2026-01-01", FirstDeployedAt: "2026-01-01",
	}); err != nil {
		t.Fatal(err)
	}
	if err := workflow.SaveWorkSession(stateDir, workflow.NewWorkSession("proj-1", string(workflow.EnvContainer), "ship it", []string{"appdev", "appstage", "webpool"})); err != nil {
		t.Fatal(err)
	}
	service := func(name, runs string) platform.ServiceStack {
		return platform.ServiceStack{ID: deployEndIDs[name], Name: name, Status: platform.ReadServiceStatus("ACTIVE"), Ports: []platform.Port{{Port: 3000, Protocol: "tcp", Scheme: "http"}},
			ActiveAppVersion:     &platform.ActiveAppVersionDigest{ID: "previous", Source: "CLI", Built: true},
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: runs, ServiceStackTypeCategoryName: "USER"}}
	}
	client := platform.NewMock().WithPushes(make(chan struct{})).WithLogAccess(&platform.LogAccess{URL: "https://logs.example"}).
		WithProject(&platform.Project{ID: "proj-1", Name: "demo"}).
		WithServices([]platform.ServiceStack{service("appdev", "nodejs@22"), service("appstage", "nodejs@22"), service("webpool", "swarm@1")})
	for _, id := range deployEndIDs {
		client.WithProcess(&platform.Process{ID: "proc-subdomain-enable-" + id, Status: platform.ProcessStatusFinished})
	}
	if end.push == pushConfigRefused {
		client.WithError("NextAppVersionSequence", platform.NewPlatformError(platform.ErrInvalidZeropsYml, "run.start: unknown field", "Fix zerops.yaml."))
	}
	stamp := time.Now().Add(time.Minute).Format(time.RFC3339)
	line := func(tag, message string) *platform.MockLogFetcher {
		return platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{{ID: message, Facility: "local0", Severity: "Error", Timestamp: stamp, Tag: tag, Message: message}})
	}
	builds := platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{
		{ID: "own", Facility: "local0", Severity: "Error", Timestamp: stamp, Tag: "zbuilder@av-1", Message: "error: the build's"},
		{ID: "old", Facility: "local0", Severity: "Error", Timestamp: stamp, Tag: "zbuilder@av-old", Message: "error: an older build's"}})
	return &deployEndProject{end: end, stateDir: stateDir, client: client, logs: standupLogSource{
		"": builds, "svc-dev": line("", "error: the container's"), "svc-stage": line("", "error: the container's"), "svc-pool": line("", "error: the container's"),
	}}
}

// pushed is what Zerops shows once a push to target went through.
func (p *deployEndProject) pushed(target string) {
	if p.end.word == "" {
		return
	}
	at := time.Now().Format(time.RFC3339)
	version := platform.AppVersionEvent{ID: "av-1", ProjectID: "proj-1", ServiceStackID: deployEndIDs[target], Source: "CLI", Sequence: 2,
		Status: platform.ReadVersionStatus(p.end.word), Created: at, Build: &platform.BuildInfo{PipelineStart: &at}}
	if p.end.failedPipeline {
		version.Build.PipelineFailed = &at
	}
	p.client.WithServiceAppVersions(version.ServiceStackID, []platform.AppVersionEvent{version})
	if p.end.unread {
		p.client.WithError("ListServiceAppVersions", errDeployEndRefused)
	}
	if p.end.zeropsFailed {
		p.client.WithProjectProcesses([]platform.Process{{ID: "proc-build-1", Status: platform.ProcessStatusFailed, ErrorCode: "internalServerError", Created: at, AppVersion: &platform.ProcessAppVersion{ID: "av-1"}}})
	}
	if p.end.processesUnread {
		p.client.WithError("GetProjectProcessesDirect", errDeployEndRefused)
	}
}

// ssh is the dev service whose zcli pushes to target.
func (p *deployEndProject) ssh(target string) *deployEndSSH {
	return &deployEndSSH{fate: p.end.push, pushed: func() { p.pushed(target) }}
}

type deployEndSSH struct {
	fate   pushFate
	pushed func()
}

var errDeployEndSession = errors.New("ssh appdev: exit status 255")

func (s *deployEndSSH) ExecSSH(ctx context.Context, _, command string) ([]byte, error) {
	switch {
	case strings.Contains(command, "ZCP_PUSH_RC="):
		if s.fate == pushEndedAlone {
			return []byte("ZCP_PUSH_RC=1\n" + deployEndWords), nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	case strings.Contains(command, "zcli") && strings.Contains(command, " push "):
		if s.fate == pushCut {
			return []byte(deployEndWords), errDeployEndSession
		}
		s.pushed()
		if s.fate == pushAnswerLost {
			return []byte("BUILD ARTEFACTS READY TO DEPLOY"), errDeployEndSession
		}
		return []byte("ok"), nil
	case strings.Contains(command, "rev-parse"):
		return nil, errStubSSHNoRepo
	case strings.Contains(command, "@@zcp-devsup "):
		return []byte("@@zcp-devsup declaration 1\n@@zcp-devsup version 127\n"), nil // no supervisor there
	case strings.Contains(command, "@@zcp code-volume "):
		return []byte("@@zcp code-volume filled"), nil
	}
	return []byte("ok"), nil
}

func (s *deployEndSSH) ExecSSHStdin(ctx context.Context, host, command string, _ []byte) ([]byte, error) {
	return s.ExecSSH(ctx, host, command)
}

func pushOverSSH(target string) func(*testing.T, *deployEndProject) any {
	return func(t *testing.T, p *deployEndProject) any {
		t.Helper()
		return resultText(t, runDeploySSHZCLIPush(t.Context(), nil, p.client, okHTTP, p.ssh(target), deployEndAuth, p.logs, runtime.Info{InContainer: true}, "proj-1", p.stateDir, "zerops.yml",
			DevsupSource{}, nil, DeploySSHInput{SourceService: "appdev", TargetService: target, Setup: "prod"}))
	}
}

func pushInBatch(target string) func(*testing.T, *deployEndProject) any {
	return func(t *testing.T, p *deployEndProject) any {
		t.Helper()
		d := batchDeployer{client: p.client, httpClient: okHTTP, projectID: "proj-1", sshDeployer: p.ssh(target), authInfo: deployEndAuth, logFetcher: p.logs,
			rtInfo: runtime.Info{InContainer: true}, stateDir: p.stateDir, keep: true}
		entry := d.deploy(t.Context(), nil, []ops.DeployBatchTarget{{SourceService: "appdev", TargetService: target, Setup: "prod", ConfigFile: "zerops.yml"}}, nil).Entries[0]
		if entry.Result != nil {
			return entry.Result
		}
		return entry
	}
}

// deployEndZCLI is the laptop's zcli: it returns once the build ended.
type deployEndZCLI struct {
	end    deployEnd
	pushed func()
}

func (deployEndZCLI) LookPath(string) (string, error) { return "/usr/local/bin/zcli", nil }

func (z deployEndZCLI) Run(context.Context, []string, string, ...string) (stdout, stderr string, err error) {
	z.pushed()
	status := platform.ReadVersionStatus(z.end.word)
	switch {
	case z.end.word == "":
		return "", deployEndWords, errors.New("exit status 1")
	case z.end.push != pushWent || z.end.failedPipeline || status.Failed() || status.Cancelled() || status.InProgress():
		return "", "Deploying service\n" + deployEndWords, errors.New("exit status 1")
	}
	return "", "", nil
}

func pushFromLaptop(target string) func(*testing.T, *deployEndProject) any {
	return func(t *testing.T, p *deployEndProject) any {
		t.Helper()
		defer ops.OverrideRunnerForTest(deployEndZCLI{end: p.end, pushed: func() { p.pushed(target) }})()
		dir := t.TempDir()
		if err := os.WriteFile(dir+"/zerops.yaml", []byte("zerops:\n  - setup: prod\n    build:\n      deployFiles: ./\n    run:\n      base: nodejs@22\n      start: node .\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p.deployFolder(t, target, dir)
	}
}

func (p *deployEndProject) deployFolder(t *testing.T, target, dir string) string {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeployLocal(srv, p.client, okHTTP, "proj-1", deployEndAuth, p.logs, p.stateDir, testDeployEngine(t), nil)
	return getTextContent(t, callTool(t, srv, "zerops_deploy", map[string]any{"targetService": target, "setup": "prod", "workingDir": dir, "breakGlass": true}))
}

// triggered is the record a zcp leaves of its deploy to target.
func triggered(mode, source, target string) ops.KeptDeploy {
	runs, sent := "nodejs@22", fmt.Sprintf("Build triggered from %s to %s via SSH", source, target)
	if target == "webpool" {
		runs = "swarm@1"
	}
	if mode == "local" {
		sent = fmt.Sprintf("Build triggered for %s via zcli push", target)
	}
	if target == "webpool" {
		sent += ops.PoolDeployNote(target, "")
	}
	return ops.KeptDeploy{BuildFrom: 1, BuildID: "av-1", Result: &ops.DeployResult{Mode: mode, SourceService: source, TargetService: target,
		TargetServiceID: deployEndIDs[target], TargetServiceType: runs, ReachesNewContainersOnly: target == "webpool",
		Message: sent}}
}

func (p *deployEndProject) takenUp(t *testing.T, tool string, ssh ops.SSHDeployer, steps any) any {
	t.Helper()
	kept := keepSteps(p.stateDir, "proj-1", tool, steps)
	defer kept.done()
	finish := KeptCallFinishers(KeptCallDeps{Client: p.client, HTTPClient: okHTTP, SSH: ssh, LogFetcher: p.logs, ProjectID: "proj-1", StateDir: p.stateDir, RtInfo: runtime.Info{InContainer: true}})
	return resultText(t, finish[tool](t.Context(), kept))
}

func deployEndAttempt(strategy string) workflow.DeployAttempt {
	return workflow.DeployAttempt{AttemptedAt: time.Now().UTC().Format(time.RFC3339), Setup: "prod", Strategy: strategy}
}

func takenUpSSH(target string) func(*testing.T, *deployEndProject) any {
	return func(t *testing.T, p *deployEndProject) any {
		t.Helper()
		p.pushed(target)
		return p.takenUp(t, keptDeploySSH, p.ssh(target), deploySSHSteps{Deploy: triggered("ssh", "appdev", target), ConfigFile: "zerops.yml", Attempt: deployEndAttempt(deployStrategyZCLILabel),
			Input: DeploySSHInput{SourceService: "appdev", TargetService: target, Setup: "prod"}})
	}
}

func takenUpLaptop(target string) func(*testing.T, *deployEndProject) any {
	return func(t *testing.T, p *deployEndProject) any {
		t.Helper()
		p.pushed(target)
		return p.takenUp(t, keptDeployLocal, nil, deployLocalSteps{Deploy: triggered("local", "", target), Target: target, WorkingDir: t.TempDir(), Attempt: deployEndAttempt(deployStrategyZCLILabel)})
	}
}

// putUp puts version up on appstage: the process that does it ends as the
// version does.
func putUp(version string, takenUp bool) func(*testing.T, *deployEndProject) any {
	return func(t *testing.T, p *deployEndProject) any {
		t.Helper()
		ends := map[string]string{"ACTIVE": platform.ProcessStatusFinished, "DEPLOY_FAILED": platform.ProcessStatusFailed, "CANCELED": platform.ProcessStatusCanceled, "BUILDING": platform.ProcessStatusRunning}
		status, known := ends[p.end.word]
		if !known {
			status = p.end.word
		}
		put := platform.Process{ID: "proc-put", ActionName: "stack.deploy.backup", Status: status, Created: time.Now().Format(time.RFC3339)}
		from := platform.BuildStatusBackup
		if version == appVersionLatest {
			from = platform.BuildStatusDeployFailed
		}
		p.client.WithServiceAppVersions("svc-stage", []platform.AppVersionEvent{{ID: "av-old", ServiceStackID: "svc-stage", Status: from.Status(), Sequence: 1}}).
			WithAppVersionZeropsYaml("av-old", "run:\n  start: node .\n").WithRedeployAppVersionProcess(&put).WithProcess(&put)
		switch {
		case p.end.unread:
			p.client.WithError("GetProcess", errDeployEndRefused)
		case p.end.push == pushAnswerLost:
			p.client.WithError("RedeployAppVersion", platform.NewPlatformError(platform.ErrZeropsWriteUncertain, "Zerops did not answer", ""))
		case p.end.push == pushConfigRefused:
			p.client.WithError("RedeployAppVersion", platform.NewPlatformError(platform.ErrInvalidZeropsYml, "run.start: unknown field", "Fix zerops.yaml."))
		}
		if !takenUp {
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterDeploySSH(srv, p.client, okHTTP, "proj-1", p.ssh("appstage"), deployEndAuth, p.logs, runtime.Info{InContainer: true}, p.stateDir, testDeployEngine(t), nil, DevsupSource{})
			return getTextContent(t, callTool(t, srv, "zerops_deploy", map[string]any{"targetService": "appstage", "setup": "prod", "appVersion": version}))
		}
		steps := appVersionSteps{Target: "appstage", Attempt: deployEndAttempt(deployStrategyRollbackLabel), Put: &ops.Reactivation{
			Result:  &ops.DeployResult{Mode: "ssh", TargetService: "appstage", TargetServiceID: "svc-stage", AppVersionID: "av-old"},
			Process: ops.StartedProcess{ProcessID: "proc-put", Action: "stack.deploy.backup"}, Done: "re-activated appVersion av-old on appstage without a rebuild (stack.deploy.backup)"}}
		if version == appVersionLatest {
			steps.Public, steps.Put.Result.AppVersionID, steps.Put.Done = true, "", "Successfully redeployed the built artifact to appstage."
		}
		return p.takenUp(t, keptAppVersion, nil, steps)
	}
}

func supervisorsRedeploy(t *testing.T, p *deployEndProject) any {
	t.Helper()
	return redeployForSupervisor(t.Context(), nil, DevServerDeps{Client: p.client, HTTPClient: okHTTP, ProjectID: "proj-1", SSH: p.ssh("appdev"), StateDir: p.stateDir, AuthInfo: deployEndAuth, LogFetcher: p.logs},
		"appdev", "prod", "", &migrationTimes{})
}

func pushByGit(takenUp bool) func(*testing.T, *deployEndProject) any {
	return func(t *testing.T, p *deployEndProject) any {
		t.Helper()
		steps := gitPushSteps{Result: &ops.GitPushResult{Status: "PUSHED"}, Input: DeploySSHInput{TargetService: "appdev", Setup: "prod"}, ConfigFile: "zerops.yml", PushedAt: time.Now().UTC()}
		p.pushed("appstage")
		if takenUp {
			return p.takenUp(t, keptGitPush, nil, steps)
		}
		return resultText(t, finishGitPush(t.Context(), KeptCallDeps{Client: p.client, LogFetcher: p.logs, ProjectID: "proj-1", StateDir: p.stateDir, RtInfo: runtime.Info{InContainer: true}}, steps, false, nil, nil))
	}
}

// deployTold is one line of the table: what a field of the answer says at end,
// and the doors that say it.
type deployTold struct {
	End   string   `json:"end"`
	Field string   `json:"field"`
	Doors []string `json:"doors"`
	Value any      `json:"value"`
}

// deployEndNames are the services by their part in a deploy, so that two
// doors that tell an end alike read alike.
var deployEndNames = strings.NewReplacer("from appdev", "from SOURCE", "service=\\\"appdev\\\"", "service=\\\"PAIR\\\"", "appstage", "TARGET", "webpool", "TARGET", "appdev", "TARGET",
	"svc-stage", "TARGET-ID", "svc-pool", "TARGET-ID", "svc-dev", "TARGET-ID")

// deployStatusLines is what action="status" says of the deploy afterwards, and
// what it names next.
var deployStatusLines = map[string]*regexp.Regexp{
	"status says":  regexp.MustCompile(`(?m)^Progress:\n  - (.+)$`),
	"status next":  regexp.MustCompile(`(?m)^→ Auto-close blocked: .*? Next: (.+)$`),
	"status names": regexp.MustCompile(`(?m)^  ▸ Primary: (.+)$`),
}

// told is each field of what door says of end, and under "recorded" what it
// wrote down of the attempt. The project's state and the services' names are
// left out: they are the same at every end.
func (door deployDoor) told(t *testing.T, end deployEnd) map[string]any {
	t.Helper()
	if door.cannot != nil {
		if why := door.cannot(end); why != "" {
			return map[string]any{"cannot": why}
		}
	}
	var told map[string]any
	stateDir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		p := newDeployEndProject(t, end, stateDir)
		said := door.tell(t, p)
		if _, isText := said.(string); !isText {
			raw, err := json.Marshal(said)
			if err != nil {
				t.Fatal(err)
			}
			said = string(raw)
		}
		session, err := workflow.LoadWorkSession(stateDir, os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		session.Services = slices.Sorted(maps.Keys(session.Deploys))
		if err := workflow.SaveWorkSession(stateDir, session); err != nil {
			t.Fatal(err)
		}
		status, _, err := handleLifecycleStatus(t.Context(), workflow.NewEngine(stateDir, workflow.EnvContainer, nil), p.client, "proj-1", runtime.Info{InContainer: true}, nil)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(slices.Concat(slices.Collect(maps.Values(session.Deploys))...))
		if err != nil {
			t.Fatal(err)
		}
		answer, recorded := deployEndNames.Replace(said.(string)), deployEndNames.Replace(string(raw))
		if err := json.Unmarshal([]byte(strings.TrimSuffix(strings.TrimSpace(answer), "}")+`,"recorded":`+recorded+"}"), &told); err != nil {
			t.Fatalf("%v: %s, %s", err, answer, recorded)
		}
		for field, line := range deployStatusLines {
			if found := line.FindStringSubmatch(getTextContent(t, status)); found != nil && len(session.Deploys) > 0 {
				told[field] = deployEndNames.Replace(found[1])
			}
		}
		for _, field := range []string{"envelope", "workSessionState", "mode", "sourceService", "targetService", "targetServiceId", "targetServiceType", "target"} {
			delete(told, field)
		}
	})
	return told
}

// DE-CAUSE — Every door names the phase that failed and shows its log.
// witness: internal/tools/deploy_git_push.go | first.BuildLogs, first.RuntimeLogs → first.BuildLogs, nil
func TestDeployEnds_DECause_EveryDoorNamesTheSame(t *testing.T) {
	causes := map[string]string{
		"BUILD_VALIDATION_FAILED": "class build, the build's log", "BUILD_FAILED": "class build, the build's log", "BUILDING, its pipeline marked failed": "class build, the build's log",
		"PREPARING_RUNTIME_FAILED": "class start, the build's log", "DEPLOY_FAILED": "class start, the container's log", "CANCELED": "no class",
	}
	for _, end := range deployEnds {
		want, fails := causes[end.name]
		if !fails {
			continue
		}
		for _, door := range deployDoors {
			told := door.told(t, end)
			if told["cannot"] != nil {
				continue
			}
			cause := "no class"
			if classified, _ := told["failureClassification"].(map[string]any); classified != nil {
				cause = fmt.Sprintf("class %v", classified["category"])
				if told["buildLogs"] != nil {
					cause += ", the build's log"
				}
				if told["runtimeLogs"] != nil {
					cause += ", the container's log"
				}
			}
			if cause != want {
				t.Errorf("%s, %s: %s, want %s", end.name, door.name, cause, want)
			}
		}
	}
}

// witness: internal/ops/deploy_common.go | if left := r.AfterFailure(); left != "" && end.Failed() { → if left := r.AfterFailure(); left != "" && end.Open() {
func TestDeployEnds_DELeft_AFailedDeployNamesWhatGitIgnores(t *testing.T) {
	for _, word := range []string{"BUILD_FAILED", "DEPLOY_FAILED", "ACTIVE"} {
		for _, ignores := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, git ignores a file: %v", word, ignores), func(t *testing.T) {
				dir, _ := gitRepoFixture(t)
				files := map[string]string{"zerops.yaml": "zerops:\n  - setup: prod\n    build:\n      buildCommands: [make]\n      deployFiles: ./\n"}
				if ignores {
					files[".gitignore"], files["model.bin"] = "model.bin\n", "x"
				}
				for name, body := range files {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				stateDir := t.TempDir()
				synctest.Test(t, func(t *testing.T) {
					p := newDeployEndProject(t, deployEnd{name: word, word: word}, stateDir)
					defer ops.OverrideRunnerForTest(deployEndZCLI{end: p.end, pushed: func() { p.pushed("appstage") }})()
					var told struct {
						NextActions string `json:"nextActions"`
					}
					if err := json.Unmarshal([]byte(p.deployFolder(t, "appstage", dir)), &told); err != nil {
						t.Fatal(err)
					}
					const says = "did not send what git ignores: model.bin."
					want := ignores && word != "ACTIVE"
					if got := strings.Contains(told.NextActions, says); got != want {
						t.Errorf("names the file: %v, want %v: %+v", got, want, told)
					}
				})
			})
		}
	}
}

// DE-TABLE — Every door tells an end as stored.
// witness: internal/tools/deploy_end.go | cause.ZeropsProcess = ops.ZeropsFailedVersion(processes, version.ID) → _ = processes
// witness: internal/ops/deploy_rollback.go | version.Status = platform.BuildStatusDeployFailed.Status() → version.Status = platform.BuildStatusBuildFailed.Status()
func TestDeployEnds_DETable_EveryDoorTellsAnEndAsStored(t *testing.T) {
	const file = "testdata/deploy_ends.jsonl"
	var now strings.Builder
	out := json.NewEncoder(&now)
	out.SetEscapeHTML(false)
	for _, end := range deployEnds {
		var lines []deployTold
		for _, door := range deployDoors {
			told := door.told(t, end)
			for _, field := range slices.Sorted(maps.Keys(told)) {
				at := slices.IndexFunc(lines, func(l deployTold) bool { return l.Field == field && reflect.DeepEqual(l.Value, told[field]) })
				if at < 0 {
					at = len(lines)
					lines = append(lines, deployTold{End: end.name, Field: field, Value: told[field]})
				}
				lines[at].Doors = append(lines[at].Doors, door.name)
			}
		}
		recorded := map[string][]string{}
		for _, line := range lines {
			attempts, _ := line.Value.([]any)
			if line.Field != "recorded" || len(attempts) == 0 {
				continue
			}
			word := attempts[0].(map[string]any)["end"].(map[string]any)["word"].(string)
			recorded[word] = append(recorded[word], line.Doors...)
		}
		// A rollback reads its process: an answer lost before it began names no
		// process, and one that has not ended runs, whatever its word.
		if len(recorded) != 1 && end.push != pushAnswerLost && end.word != "SOME_NEW_WORD" {
			t.Errorf("%s: the doors record %v, want one word", end.name, recorded)
		}
		slices.SortStableFunc(lines, func(a, b deployTold) int { return strings.Compare(a.Field, b.Field) })
		for _, line := range lines {
			if err := out.Encode(line); err != nil {
				t.Fatal(err)
			}
		}
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	stored := string(raw)
	if stored == now.String() {
		return
	}
	for line := range strings.Lines(stored) {
		if !strings.Contains(now.String(), line) {
			t.Errorf("told no longer: %s", line)
		}
	}
	for line := range strings.Lines(now.String()) {
		if !strings.Contains(stored, line) {
			t.Errorf("told now: %s", line)
		}
	}
	t.Logf("%s as the doors tell now:\n%s", file, now.String())
}

// witness: internal/tools/deploy_end.go | version, wholeBuildLog, lines) → version, lines, lines)
func TestTellFailedEnd_DEWhy_ABuildsCauseIsTold(t *testing.T) {
	t.Parallel()
	started := "2026-12-24T22:00:00Z"
	entry := func(line string) platform.LogEntry {
		return platform.LogEntry{Facility: "local0", Tag: "zbuilder@av", Message: line}
	}
	entries := []platform.LogEntry{entry("npm error Missing: left-pad@1.3.0 from lock file"), entry("npm error Usage: npm ci"), entry("npm error Run npm help ci")}
	d := KeptCallDeps{Client: platform.NewMock().WithLogAccess(&platform.LogAccess{URL: "https://log.example.com"}), LogFetcher: platform.NewMockLogFetcher().WithEntries(entries), ProjectID: "p1"}
	var result ops.DeployResult
	d.tellFailedEnd(t.Context(), &result, &platform.AppVersionEvent{ID: "av", Status: platform.BuildStatusBuildFailed.Status(), Build: &platform.BuildInfo{PipelineStart: &started}}, nil, "", 1)
	if want := []string{entries[0].Message, entries[2].Message}; !slices.Equal(result.BuildLogs, want) {
		t.Errorf("build log = %q, want %q", result.BuildLogs, want)
	}
}

// portShownLate is Zerops from a build's end on: until shown the service has no
// port, until live it still names the version it ran before, if any. A custom
// domain is there with the port.
type portShownLate struct {
	*platform.Mock
	live, shown time.Time
	before      *platform.ActiveAppVersionDigest
	domain      bool
}

func (z portShownLate) GetService(ctx context.Context, id string) (*platform.ServiceStack, error) {
	svc, err := z.Mock.GetService(ctx, id)
	if err != nil {
		return nil, err
	}
	seen := *svc
	if time.Now().Before(z.shown) {
		seen.Ports = nil
	}
	if time.Now().Before(z.live) {
		seen.ActiveAppVersion = z.before
	}
	return &seen, nil
}

func (z portShownLate) ListPublicHTTPRoutings(context.Context, string) ([]platform.PublicHTTPRouting, error) {
	if !z.domain || time.Now().Before(z.shown) {
		return nil, nil
	}
	return []platform.PublicHTTPRouting{{ID: "r-1", Domains: []platform.PublicHTTPDomain{{Name: "shop.example"}},
		Locations: []platform.PublicHTTPLocation{{Path: "/", ServiceID: autoEnableTestServiceID}}}}, nil
}

func (z portShownLate) EnableSubdomainAccess(ctx context.Context, id string) (*platform.Process, error) {
	if time.Now().Before(z.shown) {
		return nil, &platform.PlatformError{Code: platform.ErrAPIError, Message: "Service stack is not http or https", APICode: apiCodeServiceStackIsNotHTTP}
	}
	return z.Mock.EnableSubdomainAccess(ctx, id)
}

// witness: internal/tools/deploy_subdomain.go | if fresh := ops.AwaitHTTPPort(ctx, client, svc); fresh != svc { → if fresh := svc; fresh != svc {
// witness: internal/tools/deploy_subdomain.go | if obs, rec, err = recordPublicAccess(ctx, client, projectID, stateDir, svc, rec); err != nil { → if err != nil {
// witness: internal/tools/deploy_subdomain.go | if svc != nil && rec.Intent != topology.PublicAccessNone { → if svc != nil && rec.Intent == topology.PublicAccessNone {
// witness: internal/ops/public_access.go | context.WithTimeout(ctx, portsShownWithin) → context.WithTimeout(ctx, 100*portsShownWithin)
func TestEndDeploy_DEAddress_APortShownLateStillGetsItsAddress(t *testing.T) {
	doors := map[string]func(context.Context, platform.Client, string) []string{
		"zerops_deploy": func(ctx context.Context, client platform.Client, dir string) []string {
			result := &ops.DeployResult{}
			ensurePublicAccess(ctx, client, okHTTP, "proj-1", dir, autoEnableTestHostname, result)
			return result.Warnings
		},
		"a deploy of main": func(ctx context.Context, client platform.Client, dir string) []string {
			return openMainsPreview(ctx, client, okHTTP, "proj-1", dir, autoEnableTestHostname)
		},
	}
	placeholder := &platform.ActiveAppVersionDigest{ID: "v-0", Source: platform.AppVersionSourceNone}
	for door, open := range doors {
		for _, tc := range []struct {
			name        string
			live, shown time.Duration
			before      *platform.ActiveAppVersionDigest
			domain      bool
			enabled     int
			within      time.Duration
		}{
			{"the port shows late", 0, 20 * time.Millisecond, nil, false, 1, 90 * time.Millisecond},
			{"the version shows late too", 20 * time.Millisecond, 40 * time.Millisecond, placeholder, false, 1, 90 * time.Millisecond},
			{"the first version shows late", 40 * time.Millisecond, 40 * time.Millisecond, nil, false, 1, 90 * time.Millisecond},
			{"a person's domain shows with the port", 0, 20 * time.Millisecond, nil, true, 0, 90 * time.Millisecond},
			{"a version without an HTTP port", 0, time.Second, nil, false, 0, 150 * time.Millisecond},
		} {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				writeMeta(t, dir, topology.PlanModeStandard)
				mock := autoEnableTestMock(t, false)
				svc, err := mock.GetService(t.Context(), autoEnableTestServiceID)
				if err != nil {
					t.Fatal(err)
				}
				deployed := *svc
				deployed.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "v-1", Built: true}
				mock.WithService(&deployed)
				began := time.Now()
				warnings := open(t.Context(), portShownLate{mock, began.Add(tc.live), began.Add(tc.shown), tc.before, tc.domain}, dir)
				if got := mock.CallCounts["EnableSubdomainAccess"]; got != tc.enabled {
					t.Errorf("%s, %s: the subdomain was switched on %d times, want %d", door, tc.name, got, tc.enabled)
				}
				if took := time.Since(began); took > tc.within {
					t.Errorf("%s, %s: took %s, want at most %s", door, tc.name, took, tc.within)
				}
				if len(warnings) > 0 {
					t.Errorf("%s, %s: warned %q", door, tc.name, warnings)
				}
			})
		}
	}
}

// lostPutUp is a platform whose answer to a put-up of av-old is lost. The
// process it started shows at once where shown says so.
type lostPutUp struct {
	*platform.Mock
	shown bool
	asked int
}

func (c *lostPutUp) RedeployAppVersion(context.Context, string, string, string) (*platform.Process, error) {
	c.asked++
	if c.shown {
		c.starts()
	}
	return nil, platform.NewPlatformError(platform.ErrZeropsWriteUncertain, "Zerops did not answer", "")
}

func (c *lostPutUp) starts() {
	put := platform.Process{ID: "proc-put", ActionName: "stack.deploy.backup", Status: platform.ProcessStatusFinished, Created: time.Now().Format(time.RFC3339Nano),
		ServiceStacks: []platform.ServiceStackRef{{ID: "svc-stage"}}, AppVersion: &platform.ProcessAppVersion{ID: "av-old"}}
	c.WithProjectProcesses([]platform.Process{put}).WithProcess(&put)
}

// witness: internal/tools/deploy_rollback.go | if !retained { → if !retained && ws != nil {
func TestDeployEnds_DEPutUnsaved_ALostRollbackNamesTheRequestedVersion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		scope []string
	}{
		{name: "no session"},
		{name: "target outside the session", scope: []string{"other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			neverDeployed(t, stateDir, "appstage")
			if tc.scope != nil {
				ws := workflow.NewWorkSession("proj-1", string(workflow.EnvContainer), "back", tc.scope)
				if err := workflow.SaveWorkSession(stateDir, ws); err != nil {
					t.Fatal(err)
				}
			}
			client := &lostPutUp{Mock: platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-stage", ProjectID: "proj-1", Name: "appstage"}}).
				WithServiceAppVersions("svc-stage", []platform.AppVersionEvent{
					{ID: "av-new", ServiceStackID: "svc-stage", Status: platform.AppVersionStatusActive.Status(), Sequence: 2},
					{ID: "av-old", ServiceStackID: "svc-stage", Status: platform.BuildStatusBackup.Status(), Sequence: 1},
				})}
			d := KeptCallDeps{Client: client, ProjectID: "proj-1", StateDir: stateDir}
			answer := getTextContent(t, runAppVersion(t.Context(), d, "appstage", "prod", "av-old", "ssh"))
			var got struct {
				End struct {
					Word    string `json:"word"`
					Version string `json:"version"`
					Next    string `json:"next"`
				} `json:"end"`
				Recovery RecoveryHint `json:"recovery"`
			}
			if err := json.Unmarshal([]byte(answer), &got); err != nil {
				t.Fatal(err)
			}
			if got.End.Word != "not-known" || got.End.Version != "av-old" || !strings.Contains(got.End.Next, "av-old") ||
				!strings.Contains(got.End.Next, "zerops_events") || strings.Contains(got.End.Next, "record-deploy") ||
				got.Recovery.Tool != "zerops_events" || got.Recovery.Args["serviceHostname"] != "appstage" {
				t.Errorf("want recovery to check av-old on appstage, got %s", answer)
			}
		})
	}
}

// witness: internal/ops/deploy_rollback.go | if platform.IsUncertain(err) { → if false {
// witness: internal/tools/deploy_rollback.go | if steps.Put != nil && platform.IsUncertain(err) { → if false {
// witness: internal/tools/workflow_record_deploy.go | if unanswered && by == nil { → if false {
// witness: internal/tools/workflow_record_deploy.go | end.Version() == "" || open.End.Version() == end.Version()) → open.End.Version() == end.Version())
func TestDeployEnds_DEPutLost_ALostAnswerIsReadNotTakenForAFailure(t *testing.T) {
	t.Parallel()
	const readIt = "record-deploy"
	for _, tc := range []struct {
		name, version string
		shown, later  bool   // the process shows at once, or by the time of the read
		now           string // the version's status by the time of the read
		want, next    string
	}{
		{name: "the process shows", version: "av-old", shown: true, want: "deployed"},
		{name: "the process shows later", version: "av-old", later: true, want: "deployed"},
		{name: "it runs, its process not listed", version: "av-old", now: "ACTIVE", want: "deployed"},
		{name: "none started", version: "av-old", now: "BACKUP", want: "failed-unclear", next: `appVersion="av-old"`},
		{name: "none started for the newest", version: appVersionLatest, now: "DEPLOY_FAILED", want: "failed-unclear", next: `appVersion="latest"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			neverDeployed(t, stateDir, "appstage")
			if err := workflow.SaveWorkSession(stateDir, workflow.NewWorkSession("proj-1", string(workflow.EnvContainer), "back", []string{"appstage"})); err != nil {
				t.Fatal(err)
			}
			from := platform.BuildStatusBackup
			if tc.version == appVersionLatest {
				from = platform.BuildStatusDeployFailed
			}
			client := &lostPutUp{shown: tc.shown, Mock: platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-stage", ProjectID: "proj-1", Name: "appstage"}}).
				WithAppVersionZeropsYaml("av-old", "run:\n  start: node .\n")}
			at := func(status platform.VersionStatus) {
				client.WithServiceAppVersions("svc-stage", []platform.AppVersionEvent{{ID: "av-old", ServiceStackID: "svc-stage", Status: status, Sequence: 1}})
			}
			at(from.Status())
			type told struct {
				Word string `json:"word"`
				Next string `json:"next"`
			}
			end := func(answer string) told {
				var said struct {
					End told `json:"end"`
				}
				if err := json.Unmarshal([]byte(answer), &said); err != nil {
					t.Fatalf("%v: %s", err, answer)
				}
				return said.End
			}
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterDeploySSH(srv, client, okHTTP, "proj-1", &stubSSH{}, deployEndAuth, nil, runtime.Info{InContainer: true}, stateDir, testDeployEngine(t), nil, DevsupSource{})
			got := end(getTextContent(t, callTool(t, srv, "zerops_deploy", map[string]any{"targetService": "appstage", "setup": "prod", "appVersion": tc.version})))
			if !tc.shown {
				if got.Word != "not-known" || !strings.Contains(got.Next, readIt) {
					t.Fatalf("the deploy is told as %+v, want it not known and read by %s", got, readIt)
				}
				if tc.later {
					client.starts()
				}
				if tc.now != "" {
					at(platform.ReadVersionStatus(tc.now))
				}
				result, _, err := handleRecordDeploy(t.Context(), KeptCallDeps{Client: client, ProjectID: "proj-1", StateDir: stateDir}, WorkflowInput{TargetService: "appstage"})
				if err != nil {
					t.Fatal(err)
				}
				got = end(getTextContent(t, result))
			}
			if got.Word != tc.want || !strings.Contains(got.Next, tc.next) {
				t.Errorf("the end = %+v, want %s and next with %q", got, tc.want, tc.next)
			}
			ws, err := workflow.CurrentWorkSession(stateDir)
			if err != nil {
				t.Fatal(err)
			}
			if _, open := workflow.OpenDeploy(ws, "appstage"); open || len(ws.Deploys["appstage"]) != 1 {
				t.Errorf("the task holds %+v, want one settled deploy", ws.Deploys["appstage"])
			}
			if client.asked != 1 {
				t.Errorf("Zerops was asked %d times, want once", client.asked)
			}
		})
	}
}
