package ops

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/zeropsio/zcp/internal/platform"
)

// SV-COMMIT-FLIGHT — Only the requested commit's build may be joined.
// witness: internal/ops/commit_deploy.go | p.AppVersion.Name != name → p.AppVersion.Name == name
func TestCommitFlight_SVCommitFlight_RequestedHead_OrdersBuilds(t *testing.T) {
	t.Parallel()
	build := func(id, service, name, status string) platform.Process {
		return platform.Process{ID: id, ActionName: "stack.build", Status: status,
			ServiceStacks: []platform.ServiceStackRef{{ID: service}},
			AppVersion:    &platform.ProcessAppVersion{ID: "v-" + id, Name: name}}
	}
	for _, tc := range []struct {
		name      string
		processes []platform.Process
		settled   map[string]bool
		want      flightDecision
		process   string
	}{
		{"none", nil, nil, flightNone, ""},
		{"same commit", []platform.Process{build("same", "stage", "zcp abc123", "RUNNING")}, nil, flightJoin, "same"},
		{"another commit", []platform.Process{build("old", "stage", "zcp def456", "PENDING")}, nil, flightWait, "old"},
		{"unnamed", []platform.Process{build("other", "stage", "", "RUNNING")}, nil, flightWait, "other"},
		{"missing process id", []platform.Process{build("", "stage", "zcp abc123", "RUNNING")}, nil, flightWait, ""},
		{"version deploy", []platform.Process{{ID: "redeploy", ActionName: "stack.deploy", Status: "RUNNING", ServiceStacks: []platform.ServiceStackRef{{ID: "stage"}}}}, nil, flightWait, "redeploy"},
		{"missing version", []platform.Process{{ID: "other", ActionName: "stack.build", Status: "RUNNING", ServiceStacks: []platform.ServiceStackRef{{ID: "stage"}}}}, nil, flightWait, "other"},
		{"other stage", []platform.Process{build("other", "other-stage", "zcp def456", "RUNNING")}, nil, flightNone, ""},
		{"finished", []platform.Process{build("old", "stage", "zcp def456", "FINISHED")}, nil, flightNone, ""},
		{"cancelling", []platform.Process{build("old", "stage", "zcp def456", "CANCELING")}, nil, flightWait, "old"},
		{"other before join", []platform.Process{build("same", "stage", "zcp abc123", "PENDING"), build("old", "stage", "zcp def456", "RUNNING")}, nil, flightWait, "old"},
		{"settled other", []platform.Process{build("same", "stage", "zcp abc123", "PENDING"), build("old", "stage", "zcp def456", "RUNNING")}, map[string]bool{"old": true}, flightJoin, "same"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, decision := commitFlight(tc.processes, "stage", "zcp abc123", tc.settled)
			if decision != tc.want || got.ProcessID != tc.process {
				t.Fatalf("decision = %v, process = %q; want %v, %q", decision, got.ProcessID, tc.want, tc.process)
			}
		})
	}
}

// witness: internal/ops/stage_deploy.go | process.ActionName == actionStackBuild → process.ActionName != actionStackBuild
func TestStageBuilds_SLPending_LiveBuilds_IdentifyTargets(t *testing.T) {
	t.Parallel()
	process := func(id, action, status, service string) platform.Process {
		return platform.Process{ID: id, ActionName: action, Status: status, ServiceStacks: []platform.ServiceStackRef{{ID: service}}}
	}
	for _, tc := range []struct {
		name      string
		processes []platform.Process
		want      []string
		wantErr   bool
	}{
		{"none", nil, nil, false},
		{"live versions", []platform.Process{process("a", "stack.build", "RUNNING", "stage"), process("b", "stack.deploy", "PENDING", "stage"), process("c", "stack.deploy.backup", "RUNNING", "stage")}, []string{"a", "b", "c"}, false},
		{"other service", []platform.Process{process("a", "stack.build", "RUNNING", "other")}, nil, false},
		{"finished", []platform.Process{process("a", "stack.build", "FINISHED", "stage")}, nil, false},
		{"other operation", []platform.Process{process("a", "stack.restart", "RUNNING", "stage")}, nil, false},
		{"missing id", []platform.Process{process("", "stack.build", "RUNNING", "stage")}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := stageVersionProcessIDs(tc.processes, "stage")
			if (err != nil) != tc.wantErr || !slices.Equal(got, tc.want) {
				t.Errorf("ids = %v, error = %v; want %v, error %t", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// earlierDeploy is a project whose process an earlier deploy still runs. Its
// first read has no answer, and the deploy ends after left more.
type earlierDeploy struct {
	*platform.Mock
	reads, left int
}

func (d *earlierDeploy) GetProjectProcessesDirect(context.Context, string) ([]platform.Process, error) {
	if d.reads++; d.reads == 1 {
		return nil, platform.NewPlatformError(platform.ErrAPITimeout, "Zerops did not answer", "")
	}
	if d.reads > d.left+1 {
		return nil, nil
	}
	return []platform.Process{{ID: "proc-earlier", ActionName: "stack.build", Status: "RUNNING", ServiceStacks: []platform.ServiceStackRef{{ID: "stage"}}}}, nil
}

// SL-UNANSWERED — A read without an answer does not end the wait.
// witness: internal/ops/stage_deploy.go | return ids, len(ids) == 0, err → return ids, len(ids) == 0 || true, err
func TestPrepareDeploy_SLUnanswered_ReadLost_WaitsOn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		left    int
		wantErr string
	}{
		{"the earlier deploy ends", 3, ""},
		{"the earlier deploy never ends", 1 << 20, "earlier deploys of this service (process proc-earlier) to end"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				project := &earlierDeploy{Mock: platform.NewMock().WithPushes(make(chan struct{})), left: tc.left}
				err := PrepareDeploy(t.Context(), project, "proj-1", &platform.ServiceStack{ID: "stage"}, false)
				if tc.wantErr == "" && (err != nil || project.reads != tc.left+2) {
					t.Errorf("err = %v after %d reads, want the deploy to go on once the earlier one ended", err, project.reads)
				}
				if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
					t.Errorf("err = %v, want one naming %q", err, tc.wantErr)
				}
			})
		})
	}
}

// SV-COMMIT-NAME — The whole commit names its build.
// witness: internal/ops/commit_deploy.go | return topology.AppVersionPrefix + commit → return topology.AppVersionPrefix + commit[:12]
func TestCommitName_SVCommitName_WholeCommit_DistinguishesHeads(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ commit, want string }{
		{"abcdef1234560000000000000000000000000000", "zcp abcdef1234560000000000000000000000000000"},
		{"abcdef1234561111111111111111111111111111", "zcp abcdef1234561111111111111111111111111111"},
		{"abcdef1234560000000000000000000000000000000000000000000000000000", "zcp abcdef1234560000000000000000000000000000000000000000000000000000"},
	} {
		if got := AppVersionName(tc.commit); got != tc.want {
			t.Errorf("AppVersionName(%q) = %q, want %q", tc.commit, got, tc.want)
		}
	}
}

// SL-HEALTH — A 4xx is a failed Review build health check.
// witness: internal/ops/verify_checks.go | if status >= 200 && status < 400 { → if status >= 200 && status < 500 {
func TestStageProbe_SLHealth_HTTPStatus_RequiresSuccess(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status int
		want   string
	}{{0, "failed"}, {199, "failed"}, {200, "ok"}, {399, "ok"}, {400, "failed"}, {404, "failed"}, {500, "failed"}} {
		if got := stageProbeVerdict("v1", "v1", "v1", tc.status, false); got != tc.want {
			t.Errorf("status %d: got %q, want %q", tc.status, got, tc.want)
		}
	}
}

// SL-VERSION — A response observed around a version move proves no verdict.
// witness: internal/ops/verify_checks.go | if unreadable || expected == "" || before != expected || after != expected { → if unreadable || expected == "" || before != expected && after != expected {
func TestStageProbe_SLVersion_ActiveVersion_BindsObservation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                    string
		expected, before, after string
		unreadable              bool
		want                    string
	}{
		{"stable", "v1", "v1", "v1", false, "ok"},
		{"moved before", "v1", "v2", "v1", false, "unavailable"},
		{"moved after", "v1", "v1", "v2", false, "unavailable"},
		{"unreadable", "v1", "v1", "v1", true, "unavailable"},
		{"no expected version", "", "", "", false, "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := stageProbeVerdict(tc.expected, tc.before, tc.after, 200, tc.unreadable); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// SL-PRIVATE — Private stages have no public probe.
// witness: internal/ops/verify_checks.go | return StageProbe{Outcome: "ok"} → return StageProbe{Outcome: "unavailable"}
func TestStageProbe_SLPrivate_PrivatePart_BuildIsEnough(t *testing.T) {
	t.Parallel()
	for _, url := range []string{"", "https://stage.example"} {
		got := ProbeStage(context.Background(), nil, nil, "stage", "v1", url, "/health", false)
		if got.Outcome != "ok" || got.URL != "" || !got.At.IsZero() {
			t.Errorf("private part with address %q: got %+v", url, got)
		}
	}
}

// lostBuildAnswer is a platform that answers the build request with answer,
// after it started the build where started says so.
type lostBuildAnswer struct {
	*platform.Mock
	answer  error
	started bool
	asked   int
}

func (c *lostBuildAnswer) BuildAndDeployAppVersion(ctx context.Context, id, yaml, setup string) (*platform.Process, error) {
	c.asked++
	if c.started {
		if _, err := c.Mock.BuildAndDeployAppVersion(ctx, id, yaml, setup); err != nil {
			return nil, err
		}
		c.WithProjectProcesses([]platform.Process{{ID: "build", ActionName: actionStackBuild, Status: platform.ProcessStatusRunning,
			ServiceStacks: []platform.ServiceStackRef{{ID: "stage"}}, AppVersion: &platform.ProcessAppVersion{ID: id, Name: AppVersionName("abc123")}}})
	}
	return nil, c.answer
}

// witness: internal/ops/commit_deploy.go | case platform.IsUncertain(err) || platform.ClassOf(err) == platform.ClassUnreachable: → case platform.ClassOf(err) == platform.ClassUnreachable:
func TestCommitDeploy_SLBuildLost_ALostAnswerKeepsTheVersionItMayBuild(t *testing.T) {
	t.Parallel()
	lost := platform.NewPlatformError(platform.ErrZeropsWriteUncertain, "Zerops did not answer the build request", "")
	refused := &platform.PlatformError{Code: platform.ErrAPIError, APICode: "invalidZeropsYaml", Message: "refused"}
	for _, tc := range []struct {
		name        string
		answer      error
		started     bool
		wantProcess string
		wantErr     error
		wantKept    bool
	}{
		{name: "lost, the build runs", answer: lost, started: true, wantProcess: "build", wantKept: true},
		{name: "lost, no build seen", answer: lost, wantErr: lost, wantKept: true},
		{name: "refused", answer: refused, wantErr: refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := &lostBuildAnswer{answer: tc.answer, started: tc.started, Mock: platform.NewMock().WithService(&platform.ServiceStack{
				ID: "stage", ProjectID: "project", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE"),
				CurrentAutoscaling: &platform.CustomAutoscaling{MinRAM: 2, MaxRAM: 6, MinCPU: 1},
			})}
			res, err := CommitDeploy(t.Context(), client, stageMemorySource{}, CommitDeployRequest{
				ServiceID: "stage", Hostname: "appstage", Setup: "app", Repository: "app/code", Commit: "abc123",
			})
			if !errors.Is(err, tc.wantErr) || res.ProcessID != tc.wantProcess || !res.BuildRequested {
				t.Errorf("deploy = %+v, %v; want process %q, error %v and the build requested", res, err, tc.wantProcess, tc.wantErr)
			}
			if kept := client.CallCount("DeleteAppVersion") == 0; kept != tc.wantKept || (res.AppVersionID != "") != tc.wantKept {
				t.Errorf("version kept = %t and answered as %q, want kept %t", kept, res.AppVersionID, tc.wantKept)
			}
			if client.asked != 1 {
				t.Errorf("the build was requested %d times, want once", client.asked)
			}
		})
	}
}
