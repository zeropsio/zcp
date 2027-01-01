package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// pooledPlanFixture is a Mate whose stand-up records every call a pooled
// plan's birth would make: each request to its HQ and each import on its
// platform. HQ refuses every call, so a birth that starts stops at its first
// HQ call, recorded.
type pooledPlanFixture struct {
	dir     string
	mu      sync.Mutex
	hqCalls int
	client  *importCountingClient
	birth   *pooledBirth
	rt      runtime.Info
}

// importCountingClient is the platform mock counting the imports made on it.
type importCountingClient struct {
	*platform.Mock
	mu      sync.Mutex
	imports int
}

func (c *importCountingClient) ImportServices(ctx context.Context, projectID, yaml string) (*platform.ImportResult, error) {
	c.mu.Lock()
	c.imports++
	c.mu.Unlock()
	return c.Mock.ImportServices(ctx, projectID, yaml)
}

func newPooledPlanFixture(t *testing.T) *pooledPlanFixture {
	t.Helper()
	f := &pooledPlanFixture{dir: t.TempDir(), client: &importCountingClient{Mock: platform.NewMock()}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		f.hqCalls++
		f.mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"forbidden","reason":"the fake refuses every call"}`))
	}))
	t.Cleanup(srv.Close)
	f.rt = runtime.Info{InContainer: true, MateEnabled: true, ProjectID: "p1", ServiceName: "zcp"}
	f.birth = &pooledBirth{d: standupDeps{
		batch:    batchDeployer{client: f.client, httpClient: srv.Client(), projectID: "p1", rtInfo: f.rt, stateDir: f.dir},
		identity: func() hq.Identity { return hq.Identity{Origin: srv.URL, OrgID: "org", ProjectID: "p1", Key: "key"} },
	}, progress: newStandupProgress(nil)}
	return f
}

// calls is what the stand-up made so far: HQ requests and imports.
func (f *pooledPlanFixture) calls() (hqCalls, imports int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.client.mu.Lock()
	defer f.client.mu.Unlock()
	return f.hqCalls, f.client.imports
}

// send completes discover of engine's bootstrap with plan and repository, as
// zerops_workflow does, and returns the answer's text and whether it is an
// error.
func (f *pooledPlanFixture) send(t *testing.T, engine *workflow.Engine, plan []workflow.BootstrapTarget, repository string) (string, bool) {
	t.Helper()
	input := WorkflowInput{Step: workflow.StepDiscover, Plan: plan, Repository: repository}
	result, _, err := handleBootstrapComplete(context.Background(), engine, f.client, nil, nil, input, nil, "p1", f.dir, nil, nil, f.rt, f.birth)
	if err != nil {
		t.Fatalf("handleBootstrapComplete: %v", err)
	}
	return extractText(result), result.IsError
}

// startedMateEngine is a Mate engine over dir with a classic bootstrap at
// discover.
func startedMateEngine(t *testing.T, dir string) *workflow.Engine {
	t.Helper()
	engine := workflow.NewMateEngine(dir, workflow.EnvContainer, nil)
	if _, err := engine.BootstrapStartWithRoute("p1", "two parts", workflow.BootstrapRouteClassic, ""); err != nil {
		t.Fatalf("start bootstrap: %v", err)
	}
	return engine
}

// pooledParts is a plan of a part per name, each its pool beside its stage.
func pooledParts(names ...string) []workflow.BootstrapTarget {
	plan := make([]workflow.BootstrapTarget, 0, len(names))
	for _, n := range names {
		plan = append(plan, workflow.BootstrapTarget{Runtime: workflow.RuntimeTarget{
			DevHostname: n + "pool", ExplicitStage: n + "stage", Type: "nodejs@22", BootstrapMode: topology.PlanModeStandard,
			PublicAccess: string(topology.PublicAccessSubdomain),
		}})
	}
	return plan
}

// completedPooledDiscover is the record a pooled plan's discover leaves once
// its parts stand: the plan's parts as existing targets, with the
// repository they share.
func completedPooledDiscover(t *testing.T, engine *workflow.Engine, plan []workflow.BootstrapTarget, repository string) {
	t.Helper()
	if _, err := engine.BootstrapCompletePooledPlan(pooledPlanTargets(plan), repository, "", nil, nil); err != nil {
		t.Fatalf("complete the pooled discover: %v", err)
	}
}

// interrupted makes engine's session the session of a process that ended.
func interrupted(t *testing.T, engine *workflow.Engine) string {
	t.Helper()
	id := engine.SessionID()
	state, err := workflow.LoadSessionByID(engine.StateDir(), id)
	if err != nil {
		t.Fatal(err)
	}
	state.PID, state.StartTime = 0, ""
	if err := workflow.SaveSessionState(engine.StateDir(), id, state); err != nil {
		t.Fatal(err)
	}
	if err := workflow.UnregisterSession(engine.StateDir(), id); err != nil {
		t.Fatal(err)
	}
	if err := workflow.RegisterSession(engine.StateDir(), workflow.SessionEntry{SessionID: id, Workflow: workflow.WorkflowBootstrap, ProjectID: "p1"}); err != nil {
		t.Fatal(err)
	}
	return id
}

// assertReplayed holds the replay answer: the bootstrap's provision step as
// status gives it, and the stand-up called nothing.
func assertReplayed(t *testing.T, f *pooledPlanFixture, text string, isError bool) {
	t.Helper()
	if isError || !strings.Contains(text, `"name":"provision"`) {
		t.Fatalf("the same plan again is not answered with the provision step:\n%s", text)
	}
	if hqCalls, imports := f.calls(); hqCalls != 0 || imports != 0 {
		t.Fatalf("the replay made %d HQ calls and %d imports, want none", hqCalls, imports)
	}
}

// witness: internal/tools/pooled_part.go | if samePooledPlan(state.Bootstrap.Plan, targets, repository) { → if false {
func TestPooledPlan_PPReplay_SamePlanAnswersTheCurrentStepAndRunsNothing(t *testing.T) {
	t.Parallel()
	f := newPooledPlanFixture(t)
	engine := startedMateEngine(t, f.dir)
	plan := pooledParts("lfa", "lfb")
	completedPooledDiscover(t, engine, plan, "l2fmono")

	text, isError := f.send(t, engine, pooledParts("lfa", "lfb"), "l2fmono")
	assertReplayed(t, f, text, isError)
}

// witness: internal/tools/pooled_part.go | recordedPlanWords(state.Bootstrap.Plan) → "its plan"
func TestPooledPlan_PPOther_DifferentPlanRefusedWithTheRecordedPlan(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		plan       []workflow.BootstrapTarget
		repository string
	}{
		{"another part", pooledParts("lfa", "lfc"), "l2fmono"},
		{"another repository", pooledParts("lfa", "lfb"), "l2fother"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newPooledPlanFixture(t)
			engine := startedMateEngine(t, f.dir)
			completedPooledDiscover(t, engine, pooledParts("lfa", "lfb"), "l2fmono")

			text, isError := f.send(t, engine, tc.plan, tc.repository)
			if !isError {
				t.Fatalf("a different plan past discover is not refused:\n%s", text)
			}
			for _, want := range []string{
				"Discover of this bootstrap is complete with its recorded plan",
				`lfapool \u2192 lfastage (nodejs@22), lfbpool \u2192 lfbstage (nodejs@22) in repository \"l2fmono\"`,
				`zerops_workflow action=\"reset\"`,
			} {
				if !strings.Contains(text, want) && !strings.Contains(text, strings.ReplaceAll(want, `\u2192`, "→")) {
					t.Errorf("the refusal lacks %s:\n%s", want, text)
				}
			}
			if strings.Contains(text, "send the same plan again") {
				t.Errorf("the refusal says to send the same plan again:\n%s", text)
			}
			if hqCalls, imports := f.calls(); hqCalls != 0 || imports != 0 {
				t.Errorf("the refusal made %d HQ calls and %d imports, want none", hqCalls, imports)
			}
		})
	}
}

// witness: internal/tools/pooled_part.go | errors.As(err, &held) && held.Interrupted { → errors.As(err, &held) && !held.Interrupted {
func TestPooledPlan_PPHeld_InterruptedSessionNamesItsResume(t *testing.T) {
	t.Parallel()
	f := newPooledPlanFixture(t)
	first := startedMateEngine(t, f.dir)
	completedPooledDiscover(t, first, pooledParts("lfa", "lfb"), "l2fmono")
	firstID := interrupted(t, first)

	second := startedMateEngine(t, f.dir)
	text, isError := f.send(t, second, pooledParts("lfa", "lfb"), "l2fmono")
	if !isError {
		t.Fatalf("a plan an interrupted bootstrap holds is not refused:\n%s", text)
	}
	for _, want := range []string{firstID, `zerops_workflow action=\"resume\" sessionId=\"` + firstID + `\"`, `zerops_workflow action=\"start\" workflow=\"bootstrap\" route=\"classic\"`} {
		if !strings.Contains(text, want) {
			t.Errorf("the refusal lacks %s:\n%s", want, text)
		}
	}
	if strings.Contains(strings.ToLower(text), "send the same plan again") {
		t.Errorf("the refusal says to send the same plan again:\n%s", text)
	}
	if hqCalls, imports := f.calls(); hqCalls != 0 || imports != 0 {
		t.Fatalf("the refusal made %d HQ calls and %d imports, want none", hqCalls, imports)
	}

	if _, err := second.Resume(firstID); err != nil {
		t.Fatalf("resume the interrupted bootstrap: %v", err)
	}
	text, isError = f.send(t, second, pooledParts("lfa", "lfb"), "l2fmono")
	assertReplayed(t, f, text, isError)
}

// witness: internal/tools/pooled_part.go | if state.Bootstrap.CurrentStepName() != workflow.StepDiscover { → if state.Bootstrap.CurrentStepName() == workflow.StepDiscover {
func TestPooledPlan_PPRetry_RefusedBirthLeavesDiscoverForTheSamePlan(t *testing.T) {
	t.Parallel()
	f := newPooledPlanFixture(t)
	engine := startedMateEngine(t, f.dir)
	for call := 1; call <= 2; call++ {
		text, isError := f.send(t, engine, pooledParts("lfa", "lfb"), "l2fmono")
		if !isError || !strings.Contains(text, "HQ did not ensure the repository") || !strings.Contains(text, "send the same plan again") {
			t.Fatalf("call %d is not HQ's refusal with the way on:\n%s", call, text)
		}
		if hqCalls, imports := f.calls(); hqCalls != call || imports != 0 {
			t.Fatalf("after call %d the birth made %d HQ calls and %d imports, want %d and none", call, hqCalls, imports, call)
		}
		state, err := engine.GetState()
		if err != nil || state.Bootstrap.CurrentStepName() != workflow.StepDiscover || state.Bootstrap.Plan != nil {
			t.Fatalf("after call %d the bootstrap is not at discover without a plan: %v %+v", call, err, state)
		}
	}
}

// witness: internal/tools/pooled_part.go | stageType:    rt.StageEffectiveType(), → stageType:    rt.Type,
func TestPooledPlan_PPStage_BirthAndProvisionAgreeOnStageType(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, stageType, wantStage string
	}{
		{name: "dev type by default", wantStage: "nodejs@22"},
		{name: "static stage with Node.js tooling", stageType: "static", wantStage: "static"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			plan := pooledParts("site")
			plan[0].Runtime.StageType = tt.stageType
			parts := pooledPartsFromPlan(plan)

			client := platform.NewMock().WithImportResult(&platform.ImportResult{})
			birth := pooledBirth{d: standupDeps{batch: batchDeployer{client: client, projectID: "p1",
				rtInfo: runtime.Info{ServiceName: "zcp"},
			}}}
			if err := birth.importParts(t.Context(), parts, nil); err != nil {
				t.Fatalf("import pooled part: %v", err)
			}
			var imported struct {
				Services []struct {
					Hostname string `yaml:"hostname"`
					Type     string `yaml:"type"`
				} `yaml:"services"`
			}
			if err := yaml.Unmarshal([]byte(client.CapturedImportYAML), &imported); err != nil {
				t.Fatalf("decode parts import: %v", err)
			}
			types := make(map[string]string, len(imported.Services))
			live := make([]platform.ServiceStack, 0, len(imported.Services))
			for _, svc := range imported.Services {
				types[svc.Hostname] = svc.Type
				live = append(live, platform.ServiceStack{
					Name: svc.Hostname, Status: platform.ReadServiceStatus("ACTIVE"),
					ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: svc.Type},
				})
			}
			if types["sitepool"] != "swarm@1" || types["sitestage"] != tt.wantStage {
				t.Errorf("imported types = %v, want sitepool swarm@1 and sitestage %s", types, tt.wantStage)
			}
			if tier := parts[0].tierPair("site", ""); tier.Dev.Type != "swarm@1" || tier.Stages[0].Type != tt.wantStage {
				t.Errorf("stand-up pair = %+v, want pool swarm@1 and stage %s", tier, tt.wantStage)
			}
			checker := checkProvision(client.WithServices(live), nil, "p1", nil)
			got, err := checker(t.Context(), &workflow.ServicePlan{Targets: pooledPlanTargets(plan)}, nil)
			if err != nil {
				t.Fatalf("check provision: %v", err)
			}
			if !got.Passed {
				t.Errorf("provision failed on the imported types: %+v", got.Checks)
			}
		})
	}
}

// PP-POOL-SCALE — A new part's pool is imported at the vertical scale of the
// project's part pool with the most memory, never a Box's, and at the
// template's 0.5 GB floor only where the project has no other pool.
// witness: internal/tools/pooled_part.go | vertical = b.siblingPoolScale(ctx, live) → vertical = nil
// witness: internal/tools/pooled_part.go | scale.MinRAM > chosen.MinRAM || → scale.MinRAM < chosen.MinRAM ||
// witness: internal/tools/pooled_part.go | if !topology.IsPoolType(typ) || topology.IsPoolVMType(typ) { → if !topology.IsPoolType(typ) {
func TestPooledPlan_PPPoolScale_NewPoolTakesItsSiblingsScale(t *testing.T) {
	t.Parallel()
	pool := func(id, name, typ string, minCPU int32, minRAM, maxRAM float64) platform.ServiceStack {
		return platform.ServiceStack{ID: id, Name: name, Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: typ},
			CustomAutoscaling: &platform.CustomAutoscaling{HorizontalMaxCount: 3, CPUMode: "SHARED",
				MinCPU: minCPU, MaxCPU: 8, MinRAM: minRAM, MaxRAM: maxRAM, MinDisk: 1, MaxDisk: 250}}
	}
	for _, tt := range []struct {
		name           string
		live           []platform.ServiceStack
		minRAM, maxRAM float64
		minCPU         int
	}{
		{name: "the roomiest sibling pool, not the Box", live: []platform.ServiceStack{
			pool("s1", "docspool", "swarm@1", 1, 1, 8),
			pool("s2", "webpool", "swarm@1", 2, 4, 48),
			pool("s3", "box", "swarm-vm@1", 4, 8, 16),
		}, minRAM: 4, maxRAM: 48, minCPU: 2},
		{name: "no sibling pool: the floor", minRAM: 0.5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := platform.NewMock().WithImportResult(&platform.ImportResult{}).WithServices(tt.live)
			birth := pooledBirth{d: standupDeps{batch: batchDeployer{client: client, projectID: "p1",
				rtInfo: runtime.Info{ServiceName: "zcp"},
			}}}
			if err := birth.importParts(t.Context(), pooledPartsFromPlan(pooledParts("catalogue")), nil); err != nil {
				t.Fatalf("import pooled part: %v", err)
			}
			var imported struct {
				Services []struct {
					Hostname string `yaml:"hostname"`
					Vertical struct {
						MinCPU int     `yaml:"minCpu"`
						MinRAM float64 `yaml:"minRam"`
						MaxRAM float64 `yaml:"maxRam"`
					} `yaml:"verticalAutoscaling"`
				} `yaml:"services"`
			}
			if err := yaml.Unmarshal([]byte(client.CapturedImportYAML), &imported); err != nil {
				t.Fatalf("decode parts import: %v", err)
			}
			for _, svc := range imported.Services {
				if svc.Hostname != "cataloguepool" {
					continue
				}
				if got := svc.Vertical; got.MinRAM != tt.minRAM || got.MaxRAM != tt.maxRAM || got.MinCPU != tt.minCPU {
					t.Errorf("cataloguepool scale = %+v, want minRam %v, maxRam %v, minCpu %d", got, tt.minRAM, tt.maxRAM, tt.minCPU)
				}
				return
			}
			t.Fatalf("no cataloguepool in the import:\n%s", client.CapturedImportYAML)
		})
	}
}

// PP-UNBORN-ORIGIN — A plan onto a repository with no main yet, whose origin
// HQ is still bringing in, is refused naming that origin and the wait, never
// as a repository a person made empty; while HQ cannot reach the origin, it
// names the cause and what a person does, never a wait.
// witness: internal/tools/pooled_part.go | 		origin = r.Origin → 		origin = &hq.RepoOrigin{}
// witness: internal/tools/pooled_part.go | case hq.GitHubStopped, hq.GitHubOff: → case hq.GitHubOff:
func TestPooledPlan_PPUnbornOrigin_StillBroughtInFromItsOrigin(t *testing.T) {
	t.Parallel()
	const url = "https://github.com/acme/docs"
	archived := func(string) ([]hq.AppRepo, error) {
		return []hq.AppRepo{{Name: "docs", Remote: &hq.RepoRemote{Via: hq.RemoteViaApp, GitHubState: hq.GitHubArchived, InvalidSince: "2026-12-29T10:00:00Z"}}}, nil
	}
	refused := func(string) ([]hq.AppRepo, error) {
		return []hq.AppRepo{{Name: "docs", Remote: &hq.RepoRemote{Via: hq.RemoteViaApp}, Connection: connectionSays("content_refused", "Files refused", "Mate could not take in the files.", "")}}, nil
	}
	works := func(string) ([]hq.AppRepo, error) {
		return []hq.AppRepo{{Name: "docs", Remote: &hq.RepoRemote{Via: hq.RemoteViaApp}}}, nil
	}
	unborn := hq.FirstUnborn
	tests := []struct {
		name    string
		repos   []hq.MateRepo
		want    []string
		not     string
		remotes func(string) ([]hq.AppRepo, error)
	}{
		{"unborn, its files refused", []hq.MateRepo{{Name: "docs", First: &unborn, Origin: &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: "copying"}}}, []string{url, "Mate could not take in the files", "waiting does not bring it in"}, "has a first commit", refused},
		{"unborn, its origin works", []hq.MateRepo{{Name: "docs", First: &unborn, Origin: &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: "copying"}}}, []string{"has a first commit"}, "HQ cannot reach", works},
		{"kept on GitHub, main not in yet", []hq.MateRepo{{Name: "docs", Origin: &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub}}}, []string{url, "takes a moment"}, "a person made it empty", works},
		{"on GitHub, out of HQ's reach", []hq.MateRepo{{Name: "docs", Origin: &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: hq.OriginMainStopped}}}, []string{"HQ cannot reach " + url, "a person unarchives it there", "waiting does not bring it in"}, "takes a moment", archived},
		{"no origin", []hq.MateRepo{{Name: "docs"}}, []string{"a person made it empty"}, "origin", works},
		{"another repository's origin", []hq.MateRepo{{Name: "web", Origin: &hq.RepoOrigin{URL: "https://github.com/acme/web"}}}, []string{"a person made it empty"}, "origin", works},
	}
	for _, tt := range tests {
		refusal := (*platform.PlatformError)(nil)
		if err := unbornMainOf(tt.repos, tt.remotes, "a1/docs", "a1", "docs"); !errors.As(err, &refusal) {
			t.Fatalf("%s: %v, want a refusal", tt.name, err)
		}
		said := refusal.Message + " " + refusal.Suggestion
		for _, want := range tt.want {
			if !strings.Contains(said, want) {
				t.Errorf("%s: %q lacks %q", tt.name, said, want)
			}
		}
		if strings.Contains(said, tt.not) {
			t.Errorf("%s: %q says %q", tt.name, said, tt.not)
		}
	}
}

// PP-DEPSHAPE — A dependency the parts' birth imports takes the shape its type
// takes: object storage with its size and never a mode, a database with the
// variant its mode names (NON_HA → :single) and never the deprecated mode field.
// witness: internal/tools/pooled_part.go | services = append(services, bundle.NewManagedImportEntry(dep.Hostname, dep.Type, dep.Mode)) → services = append(services, map[string]any{"hostname": dep.Hostname, "type": dep.Type, "mode": dep.Mode})
func TestPooledPlan_PPDepShape_ObjectStorageTakesNoMode(t *testing.T) {
	t.Parallel()
	client := platform.NewMock().WithImportResult(&platform.ImportResult{})
	birth := pooledBirth{d: standupDeps{batch: batchDeployer{client: client, projectID: "p1", rtInfo: runtime.Info{ServiceName: "zcp"}}}}
	deps := []workflow.Dependency{
		{Hostname: "storage", Type: "object-storage", Mode: "NON_HA", Resolution: workflow.ResolutionCreate},
		{Hostname: "db", Type: "postgresql@18", Mode: "NON_HA", Resolution: workflow.ResolutionCreate},
	}
	if err := birth.importParts(t.Context(), pooledPartsFromPlan(pooledParts("visits")), deps); err != nil {
		t.Fatalf("import: %v", err)
	}
	var imported struct {
		Services []map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(client.CapturedImportYAML), &imported); err != nil {
		t.Fatalf("decode import: %v", err)
	}
	got := map[string]map[string]any{}
	for _, s := range imported.Services {
		name, _ := s["hostname"].(string)
		got[name] = s
	}
	if s := got["storage"]; s == nil || s["mode"] != nil || s["objectStorageSize"] == nil {
		t.Errorf("storage entry = %v, want a size and no mode:\n%s", s, client.CapturedImportYAML)
	}
	if s := got["db"]; s == nil || s["mode"] != nil || s["type"] != "postgresql:single@18" {
		t.Errorf("db entry = %v, want type postgresql:single@18 and no mode:\n%s", s, client.CapturedImportYAML)
	}
}

// PP-DEPS — The parts' birth imports each dependency the plan resolves CREATE
// that the project lacks, at priority 10 in the parts' import, before the
// stand-up builds a stage; one resolved EXISTS, or already present, is not
// imported.
// witness: internal/tools/pooled_part.go | if dep.Resolution != workflow.ResolutionCreate || live[dep.Hostname] != nil { → if true {
func TestPooledPlan_PPDeps_BirthImportsThePlansNewServices(t *testing.T) {
	t.Parallel()
	client := platform.NewMock().WithImportResult(&platform.ImportResult{}).WithServices([]platform.ServiceStack{
		{ID: "c1", Name: "cache", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "valkey@7.2"}},
	})
	birth := pooledBirth{d: standupDeps{batch: batchDeployer{client: client, projectID: "p1", rtInfo: runtime.Info{ServiceName: "zcp"}}}}
	deps := []workflow.Dependency{
		{Hostname: "mariadb", Type: "mariadb:single@10.6", Resolution: workflow.ResolutionCreate},
		{Hostname: "db", Type: "postgresql:single@18", Resolution: workflow.ResolutionExists},
		{Hostname: "cache", Type: "valkey@7.2", Resolution: workflow.ResolutionCreate},
	}
	if err := birth.importParts(t.Context(), pooledPartsFromPlan(pooledParts("visits")), deps); err != nil {
		t.Fatalf("import: %v", err)
	}
	var imported struct {
		Services []struct {
			Hostname string `yaml:"hostname"`
			Type     string `yaml:"type"`
			Priority int    `yaml:"priority"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(client.CapturedImportYAML), &imported); err != nil {
		t.Fatalf("decode import: %v", err)
	}
	got := map[string]int{}
	for _, s := range imported.Services {
		got[s.Hostname] = s.Priority
	}
	if p, ok := got["mariadb"]; !ok || p != 10 {
		t.Errorf("mariadb not imported at priority 10:\n%s", client.CapturedImportYAML)
	}
	for _, not := range []string{"db", "cache"} {
		if _, ok := got[not]; ok {
			t.Errorf("%s imported though the plan or project has it:\n%s", not, client.CapturedImportYAML)
		}
	}
}

// PP-TIMINGS — The plan's answer carries how long each phase of the birth
// took and each built row's queue and run as its process timed them; a row
// whose process has not finished or cannot be read is left out.
// witness: internal/tools/pooled_part.go | return started.Sub(created), finished.Sub(started), true → return finished.Sub(started), started.Sub(created), true
// witness: internal/tools/pooled_part.go | t.Builds = b.buildTimings(ctx, stood) → t.Builds = nil
func TestPooledPlan_PPTimings_AnswerNamesEachPhaseAndBuild(t *testing.T) {
	t.Parallel()
	at := func(s string) *string { return &s }
	client := platform.NewMock().
		WithProcess(&platform.Process{ID: "pr-pool", Created: "2026-12-12T08:00:00Z", Started: at("2026-12-12T08:00:05Z"), Finished: at("2026-12-12T08:01:05Z")}).
		WithProcess(&platform.Process{ID: "pr-stage", Created: "2026-12-12T08:00:00.5Z", Started: at("2026-12-12T08:00:02Z")})
	birth := pooledBirth{d: standupDeps{batch: batchDeployer{client: client, projectID: "p1"}},
		timings: pooledPlanTimings{RepositoryMs: 400, SeedMs: 2500, ImportMs: 900, StandUpMs: 70000}}
	stood := standupResponse{Services: []standupService{
		{Hostname: "sitepool", Verdict: &mate.StandupRow{ProcessID: "pr-pool"}},
		{Hostname: "sitestage", Verdict: &mate.StandupRow{ProcessID: "pr-stage"}},
		{Hostname: "db"},
		{Hostname: "gone", Verdict: &mate.StandupRow{ProcessID: "pr-missing"}},
	}}
	got := birth.answeredTimings(t.Context(), stood, time.Now().Add(-75*time.Second))
	if got.RepositoryMs != 400 || got.SeedMs != 2500 || got.ImportMs != 900 || got.StandUpMs != 70000 {
		t.Errorf("phases = %+v, want those the birth recorded", got)
	}
	if got.TotalMs < 75000 {
		t.Errorf("totalMs = %d, want the whole call (>= 75000)", got.TotalMs)
	}
	want := []pooledBuildTiming{{Hostname: "sitepool", QueuedMs: 5000, RunMs: 60000}}
	if !slices.Equal(got.Builds, want) {
		t.Errorf("builds = %+v, want %+v", got.Builds, want)
	}
}

// stateReadRepos is partRepositories answering only the Mate's state, read
// as read says: the origin ask's check reads nothing else.
type stateReadRepos struct {
	partRepositories
	read hq.MateRead
	// listed is HQ's list of the application's repositories, nil where it does not read.
	listed []hq.AppRepo
}

func (r stateReadRepos) AppRepos(context.Context, string) ([]hq.AppRepo, error) {
	if r.listed == nil {
		return nil, errors.New("HQ does not answer")
	}
	return r.listed, nil
}

func (r stateReadRepos) ReadMate(...hq.MatePart) hq.MateRead { return r.read }

// PP-ORIGINASK — While this Mate's ask of where a repository's code is kept
// is open, the parts' birth lands nothing in it: neither the seed nor a
// Draft's setups. Only HQ's record ends it: HQ's state read at that moment
// naming the asked address as the repository's origin, or the repository
// mirrored to GitHub, ends the ask and the birth goes on; a state that did
// not read, names another address it only follows, or names a GitHub
// repository HQ cannot reach, leaves it open, and
// the refusal says a member's pick waits on the card for an Owner or Admin,
// never that the code is kept in Mate.
// witness: internal/tools/pooled_part.go | (topology.SameRepoURL(r.Origin.URL, url) || r.Origin.Mode == hq.OriginOnGitHub) → (r.Origin.URL != "" || r.Origin.Mode == hq.OriginOnGitHub)
func TestPooledPlan_PPOriginAsk_NothingLandsWhileTheAskIsOpen(t *testing.T) {
	t.Parallel()
	const asked = "https://github.com/acme/later"
	heard := func(repos ...hq.MateRepo) hq.MateRead { return hq.HeardMateRead(hq.MateFacts{Repos: repos}) }
	tests := []struct {
		name     string
		asked    bool
		read     hq.MateRead
		refused  bool
		openLeft bool
		says     []string // nil: the words of an unanswered ask
	}{
		{name: "nothing asked", read: hq.MateRead{Cause: errors.New("never read")}},
		{name: "asked, unanswered", asked: true, read: heard(hq.MateRepo{Name: "app"}), refused: true, openLeft: true},
		{name: "asked, another repository connected", asked: true, read: heard(hq.MateRepo{Name: "web", Origin: &hq.RepoOrigin{URL: asked, Mode: hq.OriginOnGitHub}}), refused: true, openLeft: true},
		{name: "asked, kept on GitHub", asked: true, read: heard(hq.MateRepo{Name: "app", Origin: &hq.RepoOrigin{URL: asked, Mode: hq.OriginOnGitHub}})},
		{name: "asked, copied to GitHub", asked: true, read: heard(hq.MateRepo{Name: "app", Origin: &hq.RepoOrigin{URL: asked, Mode: hq.OriginOnGitHub, Main: "copied"}})},
		{name: "asked, kept on GitHub, which HQ cannot reach", asked: true, read: heard(hq.MateRepo{Name: "app", Origin: &hq.RepoOrigin{URL: asked, Mode: hq.OriginOnGitHub, Main: hq.OriginMainStopped}}), refused: true, openLeft: true, says: []string{"HQ cannot reach " + asked, "connection has to be restored in Mate", "zerops_origin action=\"withdraw\"", "its parts go to the Draft"}},
		{name: "asked, kept in Mate", asked: true, read: heard(hq.MateRepo{Name: "app", Origin: &hq.RepoOrigin{URL: asked, Mode: hq.OriginFollowed}})},
		{name: "asked, mirrored to GitHub, another address named", asked: true, read: heard(hq.MateRepo{Name: "app", Origin: &hq.RepoOrigin{URL: "https://github.com/acme/mirror", Mode: hq.OriginOnGitHub}})},
		{name: "asked, another address followed", asked: true, read: heard(hq.MateRepo{Name: "app", Origin: &hq.RepoOrigin{URL: "https://github.com/acme/other", Mode: hq.OriginFollowed}}), refused: true, openLeft: true},
		{name: "asked, the state unread", asked: true, read: hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}, refused: true, openLeft: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			if tt.asked {
				if err := workflow.RecordHQOriginAsk(stateDir, workflow.HQOriginAsk{URL: asked, Repo: "app"}); err != nil {
					t.Fatal(err)
				}
			}
			err := awaitOriginAnswer(stateDir, stateReadRepos{read: tt.read}, "app-1/app", "app")
			if (err != nil) != tt.refused {
				t.Fatalf("refused = %v, want %v", err, tt.refused)
			}
			if _, open, _ := workflow.ReadHQOriginAsk(stateDir, "app"); open != tt.openLeft {
				t.Errorf("the ask open = %v, want %v", open, tt.openLeft)
			}
			if tt.refused && tt.read.Err() == nil {
				var refusal *platform.PlatformError
				if !errors.As(err, &refusal) {
					t.Fatalf("refusal %T, want a platform error", err)
				}
				says := tt.says
				if says == nil {
					says = []string{asked, "never land around it", "zerops_origin action=\"withdraw\"", "where HQ refused the person", "an Owner or Admin of the application answers the same question — never that the code is kept in Mate"}
				}
				for _, want := range says {
					if !strings.Contains(refusal.Message+" "+refusal.Suggestion, want) {
						t.Errorf("the refusal lacks %q: %s / %s", want, refusal.Message, refusal.Suggestion)
					}
				}
			}
		})
	}
}

// listedRepos is partRepositories answering only the application's repository
// list.
type listedRepos struct {
	partRepositories
	rows []hq.AppRepo
	err  error
}

func (r listedRepos) AppRepos(context.Context, string) ([]hq.AppRepo, error) { return r.rows, r.err }

// PP-TRUNK — The birth takes the repository's own name for its main branch
// from HQ's list of the application's repositories, and says "main" only when
// that is its name or the list does not say.
// witness: internal/tools/pooled_part.go | m.trunk = listed[i].Main.Branch → _ = listed[i].Main.Branch
// witness: internal/tools/pooled_part.go | return r.Name == repository }) → return r.Name != repository })
func TestTrunkOf_PPTrunk_TheRepositorysOwnNameForItsMain(t *testing.T) {
	t.Parallel()
	row := func(name, branch string) hq.AppRepo { return hq.AppRepo{Name: name, Main: hq.RepoMain{Branch: branch}} }
	tests := []struct {
		name  string
		repos listedRepos
		want  string
	}{
		{name: "another name", repos: listedRepos{rows: []hq.AppRepo{row("group", "main"), row("app", "trunk")}}, want: "trunk"},
		{name: "main", repos: listedRepos{rows: []hq.AppRepo{row("app", "main"), row("docs", "trunk")}}},
		{name: "a repository the list lacks", repos: listedRepos{rows: []hq.AppRepo{row("docs", "trunk")}}},
		{name: "no list", repos: listedRepos{err: errors.New("HQ does not answer")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var m birthMain
			m.readListed(t.Context(), tt.repos, "app-1", "app")
			if m.trunk != tt.want {
				t.Errorf("trunk = %q, want %q", m.trunk, tt.want)
			}
		})
	}
}

// witness: internal/tools/pooled_part.go | GitHubStopped: b.main.stopped, → GitHubStopped: false,
func TestCodeOnGitHub_PPBuilds_StoppedOriginPromisesNoAutomaticBuilds(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		origin *hq.RepoOrigin
		want   bool
	}{
		{name: "connected", origin: &hq.RepoOrigin{Mode: hq.OriginOnGitHub}, want: true},
		{name: "stopped", origin: &hq.RepoOrigin{Mode: hq.OriginOnGitHub, Main: hq.OriginMainStopped}},
		{name: "followed", origin: &hq.RepoOrigin{Mode: hq.OriginFollowed}},
		{name: "no origin"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			read := hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: "app", Origin: tt.origin}}})
			repos := stateReadRepos{read: read}
			b := pooledBirth{main: birthMain{github: codeOnGitHub(repos, "app")}}
			b.main.readListed(t.Context(), repos, "app-1", "app")
			if birth := b.birthOf(nil, nil); (birth.OnGitHub && !birth.GitHubStopped) != tt.want {
				t.Errorf("the birth says %+v, want automatic builds %v", birth, tt.want)
			}
		})
	}
}

// PP-FOLLOWED-EMPTY — A repository whose code is kept in Mate, following its
// origin, while its main is still HQ's empty first commit gets no seed: the
// birth is refused naming the origin and that HQ brings the code in as main,
// and a state that did not read refuses too; one with no origin is seeded,
// and one kept on GitHub has its parts ride on the Draft.
// witness: internal/tools/pooled_part.go | if github := githubOrigin(r); github != nil { → if github := r.Origin; github != nil {
func TestPooledPlan_PPFollowedEmpty_NoSeedUnderAFollowedOrigin(t *testing.T) {
	t.Parallel()
	const followed = "https://github.com/acme/docs"
	heard := func(repos ...hq.MateRepo) hq.MateRead { return hq.HeardMateRead(hq.MateFacts{Repos: repos}) }
	tests := []struct {
		name     string
		read     hq.MateRead
		refused  bool
		onGitHub bool
	}{
		{name: "kept in Mate", read: heard(hq.MateRepo{Name: "app", Origin: &hq.RepoOrigin{URL: followed, Mode: hq.OriginFollowed}}), refused: true},
		{name: "kept on GitHub", read: heard(hq.MateRepo{Name: "app", Origin: &hq.RepoOrigin{URL: followed, Mode: hq.OriginOnGitHub}}), onGitHub: true},
		{name: "kept on GitHub, which HQ cannot reach", read: heard(hq.MateRepo{Name: "app", Origin: &hq.RepoOrigin{URL: followed, Mode: hq.OriginOnGitHub, Main: hq.OriginMainStopped}}), onGitHub: true},
		{name: "no origin", read: heard(hq.MateRepo{Name: "app"})},
		{name: "another repository followed", read: heard(hq.MateRepo{Name: "web", Origin: &hq.RepoOrigin{URL: followed, Mode: hq.OriginFollowed}})},
		{name: "the state unread", read: hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}, refused: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			github, err := emptyMainOnGitHub(stateReadRepos{read: tt.read}, "app-1/app", "app")
			if (err != nil) != tt.refused {
				t.Fatalf("refused = %v, want %v", err, tt.refused)
			}
			if onGitHub := github != nil; onGitHub != tt.onGitHub {
				t.Errorf("onGitHub = %v, want %v", onGitHub, tt.onGitHub)
			}
			if tt.refused && tt.read.Err() == nil {
				var refusal *platform.PlatformError
				if !errors.As(err, &refusal) {
					t.Fatalf("refusal %T, want a platform error", err)
				}
				for _, want := range []string{followed, "nothing is seeded onto it", "HQ brings the followed code in as main"} {
					if !strings.Contains(refusal.Message+" "+refusal.Suggestion, want) {
						t.Errorf("the refusal lacks %q: %s / %s", want, refusal.Message, refusal.Suggestion)
					}
				}
			}
		})
	}
}

// witness: internal/tools/pooled_part.go | 		if !l.Answered || ops.IsGitHubRepository(l.URL) { → 		if !l.Answered {
// witness: internal/tools/pooled_part.go | 		if !l.Answered || ops.IsGitHubRepository(l.URL) { → 		if ops.IsGitHubRepository(l.URL) {
// witness: internal/tools/pooled_part.go | 		if kept == nil || !l.At.Before(kept.At) { → 		if kept == nil {
func TestKeptOutsideGitHub_PPOutsideKept_ThePersonsAnswerNamesTheHistory(t *testing.T) {
	t.Parallel()
	const outside = "https://gitlab.com/pages/hugo"
	answer := func(url, repo, ref string) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) {
			t.Helper()
			if err := workflow.RecordHQOriginAnswered(dir, workflow.HQOriginAsk{URL: url, Repo: repo, Ref: ref}, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	withdraw := func(url string) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) {
			t.Helper()
			if err := workflow.RecordHQOriginLetGo(dir, workflow.HQOriginAsk{URL: url, Repo: "docs"}, false); err != nil {
				t.Fatal(err)
			}
		}
	}
	tests := []struct {
		name    string
		records []func(t *testing.T, dir string)
		url     string
		ref     string
		refused bool
	}{
		{name: "kept in Mate, told by the Mate, with its branch", records: []func(*testing.T, string){answer(outside, "docs", "pages")}, url: outside, ref: "pages"},
		{name: "withdrawn by the agent, a reference only", records: []func(*testing.T, string){withdraw(outside)}},
		{name: "the answer over a later withdrawal of another address", records: []func(*testing.T, string){answer(outside, "docs", ""), withdraw("https://codeberg.org/acme/docs")}, url: outside},
		{name: "the newer of two answers", records: []func(*testing.T, string){answer("https://codeberg.org/acme/docs", "docs", ""), answer(outside, "docs", "")}, url: outside},
		{name: "a GitHub address answered", records: []func(*testing.T, string){answer("https://github.com/acme/docs", "docs", "")}},
		{name: "asked for another repository", records: []func(*testing.T, string){answer(outside, "web", "")}},
		{name: "never asked"},
		{name: "the record unread", refused: true, records: []func(*testing.T, string){func(t *testing.T, dir string) {
			t.Helper()
			path := filepath.Join(dir, "hq", "origin-let-go", "docs.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for _, record := range tt.records {
				record(t, dir)
			}
			kept, err := keptOutsideGitHub(dir, "app-1/docs", "docs")
			if (err != nil) != tt.refused {
				t.Fatalf("refused = %v, want %v", err, tt.refused)
			}
			url, ref := "", ""
			if kept != nil {
				url, ref = kept.URL, kept.Ref
			}
			if url != tt.url || ref != tt.ref {
				t.Errorf("kept = %q at %q, want %q at %q (\"\": seeded)", url, ref, tt.url, tt.ref)
			}
		})
	}
}

// witness: internal/tools/pooled_part.go | EnableSubdomainAccess: p.publicAccess != string(topology.PublicAccessNone), → EnableSubdomainAccess: true,
func TestPooledPlan_PPPublic_ThePlansIntentReachesThePool(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, publicAccess string
		wantFlag           bool
	}{
		{name: "omitted: auto", publicAccess: "", wantFlag: true},
		{name: "subdomain", publicAccess: "subdomain", wantFlag: true},
		{name: "none: internal only", publicAccess: "none", wantFlag: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			plan := pooledParts("site")
			plan[0].Runtime.PublicAccess = tt.publicAccess
			parts := pooledPartsFromPlan(plan)
			client := platform.NewMock().WithImportResult(&platform.ImportResult{})
			birth := pooledBirth{d: standupDeps{batch: batchDeployer{client: client, projectID: "p1",
				rtInfo: runtime.Info{ServiceName: "zcp"},
			}}}
			if err := birth.importParts(t.Context(), parts, nil); err != nil {
				t.Fatalf("import pooled part: %v", err)
			}
			var imported struct {
				Services []struct {
					Hostname  string `yaml:"hostname"`
					Subdomain bool   `yaml:"enableSubdomainAccess"`
				} `yaml:"services"`
			}
			if err := yaml.Unmarshal([]byte(client.CapturedImportYAML), &imported); err != nil {
				t.Fatalf("decode parts import: %v", err)
			}
			for _, svc := range imported.Services {
				if svc.Hostname == "sitepool" && svc.Subdomain != tt.wantFlag {
					t.Errorf("sitepool enableSubdomainAccess = %v, want %v: a part planned internal-only gets a public preview", svc.Subdomain, tt.wantFlag)
				}
			}
			if got := parts[0].tierPair("site", "").PublicAccess; got != tt.publicAccess {
				t.Errorf("the stand-up's pair carries publicAccess %q, want %q: the pool is recorded with another intent than the plan's", got, tt.publicAccess)
			}
		})
	}
}

// PP-WHOCALLS — see pooled_part_SENTENCES.md.
// witness: internal/tools/pooled_part.go | beside := len(parts) > 1 → beside := false
// witness: internal/tools/pooled_part.go | p.publicAccess == "" || p.publicAccess == string(topology.PublicAccessAuto) → p.publicAccess == ""
// witness: internal/tools/pooled_part.go | return m.Hostname != parts[0].pool && → return m.Hostname == parts[0].pool &&
func TestPooledPlan_PPWhoCalls_PartsBesideEachOtherSayWhoCallsThem(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		access  []string // of web, api
		running string   // a part the project runs already
		refused string
	}{
		{name: "neither says", access: []string{"", ""}, refused: "who calls webpool, apipool"},
		{name: "the api leaves it to the default", access: []string{"subdomain", "auto"}, refused: "who calls apipool"},
		{name: "both say", access: []string{"subdomain", "none"}},
		{name: "alone in the project", access: []string{""}},
		{name: "a part joins one that runs", access: []string{""}, running: "api", refused: "who calls webpool"},
		{name: "the same part sent again", access: []string{""}, running: "web"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newPooledPlanFixture(t)
			if tt.running != "" {
				writePoolPair(t, f.dir, tt.running)
			}
			plan := pooledParts([]string{"web", "api"}[:len(tt.access)]...)
			for i, access := range tt.access {
				plan[i].Runtime.PublicAccess = access
			}
			_, _, pe := checkPooledPlan(WorkflowInput{Plan: plan, Repository: "shop"}, nil, true, f.dir)
			switch {
			case tt.refused == "" && pe != nil:
				t.Fatalf("refused: %v", pe)
			case tt.refused != "" && (pe == nil || !strings.Contains(pe.Message, tt.refused+".")):
				t.Fatalf("refusal = %v, want one naming %q: a part only the others call opens to anybody", pe, tt.refused)
			}
		})
	}
}

// PP-KEEPSOPEN — see pooled_part_SENTENCES.md.
// witness: internal/tools/pooled_part.go | !m.IsComplete() || !said || rec.Intent == topology.PublicAccessNone { → !m.IsComplete() || !said && false || rec.Intent == topology.PublicAccessNone {
// witness: internal/tools/pooled_part.go | parts[i].publicAccess = string(topology.PublicAccessSubdomain) → parts[i].publicAccess = string(topology.PublicAccessNone)
func TestPooledPlan_PPKeepsOpen_APartRecordedOpenIsNeverCalledClosed(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, was string // api's record, "" for none of its access, "new" for no record
		open      bool
	}{
		{"recorded open", "subdomain", true},
		{"recorded with the default", "auto", true},
		{"recorded closed", "none", false},
		{"recorded with nothing of it", "", false},
		{"a new part", "new", false},
	} {
		dir := t.TempDir()
		if tt.was != "new" {
			writePoolPair(t, dir, "api")
		}
		if intent, ok := topology.ParsePublicAccessIntent(tt.was); ok && tt.was != "" {
			if err := workflow.UpdateServiceMeta(dir, "apipool", func(m *workflow.ServiceMeta) error {
				m.SetPublicAccess("apistage", topology.PublicAccessRecord{Intent: intent})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		plan := pooledParts("web", "api")
		plan[1].Runtime.PublicAccess = "none"
		parts, targets := pooledPartsFromPlan(plan), pooledPlanTargets(plan)

		said := openLine(keepOpenParts(parts, targets, dir))

		closed := closedLine(parts)
		if strings.Contains(closed, "api") == tt.open || strings.Contains(said, "Still public") != tt.open || (targets[1].Runtime.PublicAccess == "none") == tt.open {
			t.Errorf("%s: the answer says closed %q and open %q, want api open: %v", tt.name, closed, said, tt.open)
		}
	}
}

// writePoolPair records part's pool with its stage as a pair of this Mate.
func writePoolPair(t *testing.T, dir, part string) {
	t.Helper()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
		Hostname: part + "pool", Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: part + "stage"}},
		BootstrappedAt: "2026-12-24", DevPool: &workflow.DevPoolRef{ServiceID: part + "-id"},
	}); err != nil {
		t.Fatalf("write %s's record: %v", part, err)
	}
}

// PP-SETUPDOOR — Setups a person wrote that a pool cannot run are refused
// and never rewritten by zcp; the fix is the agent's, on the Draft that
// carries the parts, wherever the code is kept: kept in Mate (no origin, or
// one only followed) or kept on GitHub, where the Draft reaches GitHub as
// its pull request and the refusal says so; a state that does not read, or
// another error, leaves the refusal as written.
// witness: internal/tools/pooled_draft.go | return readErr == nil, githubOrigin(repo) → return readErr != nil, githubOrigin(repo)
// witness: internal/tools/pooled_part.go | repo.Origin != nil && repo.Origin.Mode == hq.OriginOnGitHub → repo.Origin != nil
func TestFixedOnDraft_PPSetupDoor_TheFixIsTheMatesDraftWhereverTheCodeIsKept(t *testing.T) {
	t.Parallel()
	const followed = "https://github.com/acme/docs"
	heard := func(repos ...hq.MateRepo) hq.MateRead { return hq.HeardMateRead(hq.MateFacts{Repos: repos}) }
	refused := platform.NewPlatformError(platform.ErrPrerequisiteMissing, "refused", "")
	refused.Cause = &ops.SetupRefusedError{Lacks: []string{"setup \"docspool\" run.ports lacks 4004."}}
	tests := []struct {
		name string
		read hq.MateRead
		err  error
		kept bool
		// onGitHub: the refusal names the Draft's pull request on GitHub.
		onGitHub bool
	}{
		{name: "followed, kept in Mate", read: heard(hq.MateRepo{Name: "docs", Origin: &hq.RepoOrigin{URL: followed, Mode: hq.OriginFollowed}}), err: refused, kept: true},
		{name: "no origin", read: heard(hq.MateRepo{Name: "docs"}), err: refused, kept: true},
		{name: "another repository kept on GitHub", read: heard(hq.MateRepo{Name: "web", Origin: &hq.RepoOrigin{URL: followed, Mode: hq.OriginOnGitHub}}), err: refused, kept: true},
		{name: "kept on GitHub", read: heard(hq.MateRepo{Name: "docs", Origin: &hq.RepoOrigin{URL: followed, Mode: hq.OriginOnGitHub}}), err: refused, kept: true, onGitHub: true},
		{name: "the state unread", read: hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}, err: refused},
		{name: "another error", read: heard(hq.MateRepo{Name: "docs"}), err: errors.New("other")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, github := fixedOnDraft(stateReadRepos{read: tt.read}, "docs", tt.err)
			if onGitHub := github != nil; got != tt.kept || onGitHub != tt.onGitHub {
				t.Errorf("fixedOnDraft = %v, %v, want %v, %v", got, onGitHub, tt.kept, tt.onGitHub)
			}
		})
	}
}

// PP-DONE — see pooled_part_SENTENCES.md.
// witness: internal/tools/workflow_bootstrap.go | draftGuidance = workflow.PooledClosing( → _ = workflow.PooledClosing(
func TestPooledPlan_PPDone_TheClosingAnswerSaysThePartsRunMain(t *testing.T) {
	t.Parallel()
	f := newPooledPlanFixture(t)
	engine := startedMateEngine(t, f.dir)
	plan := pooledParts("app")
	completedPooledDiscover(t, engine, plan, "app")
	if err := workflow.AdoptPoolPair(f.dir, pooledPlanTargets(plan)[0], "pool-1", "2026-12-21"); err != nil {
		t.Fatalf("record the pool pair: %v", err)
	}
	client := platform.NewMock().WithProject(&platform.Project{ID: "p1", SubdomainHost: "a006.prg1.zerops.app"}).WithServices([]platform.ServiceStack{
		{ID: "pool-1", Name: "apppool", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "stage-1", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: true, Ports: []platform.Port{{Port: 3000}}},
	})
	input := WorkflowInput{Step: workflow.StepProvision, Attestation: "the parts stand"}
	result, _, err := handleBootstrapComplete(t.Context(), engine, client, nil, nil, input, nil, "p1", f.dir, nil, nil, f.rt, f.birth)
	if err != nil || result.IsError {
		t.Fatalf("complete provision: %v %s", err, extractText(result))
	}
	text := extractText(result)
	for _, want := range []string{
		"built from repository \\\"app\\\" at the head of its main",
		"No stage is known to run the person's code",
		"https://appstage-a006-3000.prg1.zerops.app",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("closing answer lacks %q:\n%s", want, text)
		}
	}
	for _, forbidden := range []string{"adopted as they are", "Once the draft is ready", "set from minContainers"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("closing answer says %q:\n%s", forbidden, text)
		}
	}
}

// PP-NAMED-FIRST — A pooled plan whose bootstrap task names a repository's
// address is built only once that code came into the plan's repository: with
// no open ask, no origin HQ records for any address named and the address
// not let go of in this bootstrap, the birth is refused before anything
// lands, naming the zerops_origin request to make (a branch page kept); an
// open ask, HQ naming a named address as the repository's origin, an address
// let go of since the bootstrap started, or a task naming no address let it
// go on; a single address another repository follows refuses naming that
// repository, and among several such an address is the other bootstrap's;
// several addresses none in refuse naming each; a state that does not read
// refuses.
// witness: internal/tools/pooled_part.go | if originRecorded(rows, repository, a.URL) { → if originRecorded(rows, repository, a.URL+"/x") {
// witness: internal/tools/pooled_part.go | if _, open, err := workflow.ReadHQOriginAsk(stateDir, repository); err == nil && open { → if _, open, err := workflow.ReadHQOriginAsk(stateDir, repository); err == nil && !open {
// witness: internal/tools/pooled_part.go | if l.At.Before(since) && !l.Answered { → if false {
// witness: internal/tools/pooled_part.go | 		if !ops.IsGitHubRepository(a.URL) { → 		if false {
// witness: internal/tools/pooled_part.go | case held >= 0 && len(named) == 1: → case held >= 0:
// witness: internal/tools/pooled_part.go | return r.Name != repository && r.Origin.Lost() → return r.Name != repository && false
func TestPooledPlan_PPNamedFirst_TheNamedCodeComesInBeforeAnyPart(t *testing.T) {
	t.Parallel()
	const shop, api, outside = "https://github.com/acme/shop", "https://github.com/acme/api", "https://gitlab.com/acme/shop"
	heard := func(repos ...hq.MateRepo) hq.MateRead { return hq.HeardMateRead(hq.MateFacts{Repos: repos}) }
	follows := func(name, url string) hq.MateRepo {
		return hq.MateRepo{Name: name, Origin: &hq.RepoOrigin{URL: url, Mode: hq.OriginFollowed}}
	}
	unread := hq.MateRead{Cause: errors.New("never read")}
	started := time.Now().Add(-time.Minute)
	tests := []struct {
		name       string
		task       string
		asked      bool
		letGoAt    time.Time
		repository string
		read       hq.MateRead
		refused    []string
	}{
		{name: "the task names no address", task: "a todo app", read: unread},
		{name: "named, never asked", task: "bring " + shop + " in", read: heard(hq.MateRepo{Name: "shop"}),
			refused: []string{"The task names " + shop, "zerops_origin action=\"request\" url=\"" + shop + "\" repo=\"shop\"", "Nothing was opened, written or imported"}},
		{name: "a branch page named", task: "bring " + shop + "/tree/develop in", read: heard(),
			refused: []string{"url=\"" + shop + "/tree/develop\""}},
		{name: "named and asked", task: shop, asked: true, read: unread},
		{name: "named, kept in Mate", task: shop, read: heard(follows("shop", shop+".git"))},
		{name: "named, kept on GitHub", task: shop, read: heard(hq.MateRepo{Name: "shop", Origin: &hq.RepoOrigin{URL: shop, Mode: hq.OriginOnGitHub}})},
		{name: "named, kept on GitHub, which HQ cannot reach", task: shop, read: heard(hq.MateRepo{Name: "shop", Origin: &hq.RepoOrigin{URL: shop, Mode: hq.OriginOnGitHub, Main: hq.OriginMainStopped}}),
			refused: []string{"zerops_origin action=\"request\" url=\"" + shop + "\" repo=\"shop\""}},
		{name: "named, kept on GitHub, which HQ cannot reach, let go of in this bootstrap", task: shop, letGoAt: time.Now(), read: heard(hq.MateRepo{Name: "shop", Origin: &hq.RepoOrigin{URL: shop, Mode: hq.OriginOnGitHub, Main: hq.OriginMainStopped}})},
		{name: "named, let go of in this bootstrap", task: shop, letGoAt: time.Now(), read: unread},
		{name: "named, let go of before it", task: shop, letGoAt: started.Add(-time.Hour), read: heard(), refused: []string{"zerops_origin action=\"request\""}},
		{name: "named, another repository follows it", task: shop, read: heard(follows("web", shop)),
			refused: []string{"repository=\"web\"", "code=\"new\""}},
		{name: "named, another repository holds it, its GitHub stopped", task: shop, read: heard(hq.MateRepo{Name: "app", Origin: &hq.RepoOrigin{URL: shop, Mode: hq.OriginOnGitHub, Main: hq.OriginMainStopped}}),
			refused: []string{"zerops_origin action=\"request\"", "repository=\"app\" instead", "code=\"new\""}},
		{name: "named outside GitHub", task: "bring " + outside + " in", read: heard(),
			refused: []string{"Send the same call again with code=\"" + outside + "\"", "code=\"new\"", "Never ask the person"}},
		{name: "two named, this one's in", task: shop + " and " + api, repository: "api", read: heard(follows("shop", shop), follows("api", api))},
		{name: "two named, the other's in", task: shop + " and " + api, repository: "api", read: heard(follows("shop", shop)),
			refused: []string{"url=\"" + api + "\" repo=\"api\""}},
		{name: "two named, none in", task: shop + " and " + api, read: heard(), refused: []string{shop + ", " + api, "url=<that address>"}},
		{name: "named, the state unread", task: shop, read: hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}, refused: []string{"HQ's state did not read"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			repository := cmp.Or(tt.repository, "shop")
			if tt.asked {
				if err := workflow.RecordHQOriginAsk(stateDir, workflow.HQOriginAsk{URL: shop, Repo: repository}); err != nil {
					t.Fatal(err)
				}
			}
			if !tt.letGoAt.IsZero() {
				writeLetGo(t, stateDir, repository, shop, tt.letGoAt)
			}
			err := originNamedFirst(stateDir, stateReadRepos{read: tt.read}, repository, repositoryAddresses(tt.task), started)
			if (err != nil) != (tt.refused != nil) {
				t.Fatalf("refused = %v, want %v", err, tt.refused != nil)
			}
			var refusal *platform.PlatformError
			if err != nil && !errors.As(err, &refusal) {
				t.Fatalf("refusal %T, want a platform error", err)
			}
			for _, want := range tt.refused {
				if !strings.Contains(refusal.Message+" "+refusal.Suggestion, want) {
					t.Errorf("the refusal lacks %q: %s / %s", want, refusal.Message, refusal.Suggestion)
				}
			}
		})
	}
}

// writeLetGo keeps a let-go of url for repo made at.
func writeLetGo(t *testing.T, stateDir, repo, url string, at time.Time) {
	t.Helper()
	data, err := json.Marshal([]workflow.HQOriginLetGoRecord{{URL: url, At: at}})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(stateDir, "hq", "origin-let-go")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, repo+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// PP-NAMED-ORDER — The named-code guard runs before the birth asks HQ for
// anything: a plan it refuses has HQ make no repository.
// witness: internal/tools/pooled_part.go | birth.named = codeAddresses(state.Intent, input.Code) → birth.named = nil
func TestPooledPlan_PPNamedOrder_RefusedBeforeTheRepositoryIsMade(t *testing.T) {
	t.Parallel()
	f := newPooledPlanFixture(t)
	engine := workflow.NewMateEngine(f.dir, workflow.EnvContainer, nil)
	if _, err := engine.BootstrapStartWithRoute("p1", "bring github.com/acme/shop in", workflow.BootstrapRouteClassic, ""); err != nil {
		t.Fatalf("start bootstrap: %v", err)
	}
	text, isErr := f.send(t, engine, pooledParts("app"), "app")
	if !isErr || !strings.Contains(text, "Whether the code the task names came into") {
		t.Fatalf("the plan was not refused by the guard first: %s", text)
	}
	if hqCalls, imports := f.calls(); hqCalls != 0 || imports != 0 {
		t.Errorf("HQ calls %d, imports %d: want no repository made and nothing imported", hqCalls, imports)
	}
}

// PP-NAMED-ADDRS — The repository addresses a task's words name.
// witness: internal/tools/pooled_part.go | segments := strings.Split(strings.TrimRight(m[3], "."), "/") → segments := strings.Split(m[3], "/")
// witness: internal/tools/pooled_part.go | u = "https://" + u[len("http://"):] → u = u
// witness: internal/tools/pooled_part.go | if len(name) < 2 || (host == "github.com" && slices.Contains(githubNonRepositories, strings.ToLower(name[0]))) { → if len(name) < 2 {
func TestPooledPlan_PPNamedAddrs_TheTasksAddresses(t *testing.T) {
	t.Parallel()
	got := repositoryAddresses("Bring the Deno app (github.com/acme/deno-app, port 8000) in, like https://github.com/acme/deno-app.git " +
		"and http://git.example.org/team/tool.git. See github.com/acme/later. Branch https://github.com/acme/web/tree/release/2.1, " +
		"gitlab.com/group/sub/project/-/tree/develop, git@codeberg.org:me/notes.git; not gist.github.com/u/abc, api.github.com/repos/a/b " +
		"nor github.com/features/actions.")
	want := []namedAddress{
		{URL: "https://github.com/acme/deno-app", Page: "https://github.com/acme/deno-app"},
		{URL: "https://git.example.org/team/tool", Page: "https://git.example.org/team/tool"},
		{URL: "https://github.com/acme/later", Page: "https://github.com/acme/later"},
		{URL: "https://github.com/acme/web", Page: "https://github.com/acme/web/tree/release/2.1"},
		{URL: "https://gitlab.com/group/sub/project", Page: "https://gitlab.com/group/sub/project/-/tree/develop"},
		{URL: "https://codeberg.org/me/notes", Page: "https://codeberg.org/me/notes"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("addresses =\n%q\nwant\n%q", got, want)
	}
	if got := repositoryAddresses("Build a todo app with a database."); got != nil {
		t.Errorf("addresses = %q, want none", got)
	}
}

// TestLetGo_PPOutsideRef_TheOpenAsksBranchIsExact: the branch or tag kept
// with an address is the open ask's exactly, its HEAD included, when a
// withdrawal or the person's answer ends it; only a record with no ask open
// keeps an earlier one's.
// witness: internal/workflow/hq_origin_ask.go | 		if !asked { → 		if true {
// witness: internal/tools/origin.go | 		if open && topology.SameRepoURL(ask.URL, w.URL) { → 		if open && false {
func TestLetGo_PPOutsideRef_TheOpenAsksBranchIsExact(t *testing.T) {
	t.Parallel()
	const outside = "https://gitlab.com/pages/hugo"
	ask := func(ref string) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) {
			t.Helper()
			if err := workflow.RecordHQOriginAsk(dir, workflow.HQOriginAsk{URL: outside, Repo: "docs", Ref: ref}); err != nil {
				t.Fatal(err)
			}
		}
	}
	answered := func(ref string, asked bool) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) {
			t.Helper()
			if err := workflow.RecordHQOriginAnswered(dir, workflow.HQOriginAsk{URL: outside, Repo: "docs", Ref: ref}, asked); err != nil {
				t.Fatal(err)
			}
		}
	}
	withdrawn := func(t *testing.T, dir string) {
		t.Helper()
		if err := endOriginAsks(dir, ops.OriginWithdrawal{URL: outside, Repo: "docs"}); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name  string
		steps []func(t *testing.T, dir string)
		want  string
	}{
		{name: "the ask withdrawn by its repository", steps: []func(*testing.T, string){ask("pages"), withdrawn}, want: "pages"},
		{name: "a new answer for its HEAD", steps: []func(*testing.T, string){answered("develop", true), answered("", true)}},
		{name: "a repeated tell", steps: []func(*testing.T, string){answered("develop", true), answered("", false)}, want: "develop"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for _, step := range tt.steps {
				step(t, dir)
			}
			letGo, err := workflow.HQOriginLetGo(dir, "docs")
			if err != nil || len(letGo) != 1 {
				t.Fatalf("records = %v, %v; want one", letGo, err)
			}
			if letGo[0].Ref != tt.want {
				t.Errorf("ref = %q, want %q", letGo[0].Ref, tt.want)
			}
		})
	}
}

// TestHistoryTitle_PPOutsideTitle_BoundedForHQ: the history's change title
// stays within the 120 characters HQ keeps, so a long address is never
// refused on every plan.
// witness: internal/tools/pooled_part.go | 	if len(title) > changeTitleRunes { → 	if false {
func TestHistoryTitle_PPOutsideTitle_BoundedForHQ(t *testing.T) {
	t.Parallel()
	for _, n := range []int{97, 98, 300} {
		url := "https://gitlab.com/" + strings.Repeat("a", n-len("https://gitlab.com/"))
		title := historyTitle(url)
		if got := utf8.RuneCountInString(title); got > changeTitleRunes {
			t.Errorf("a %d-character address: title of %d characters", n, got)
		}
		if n == 97 && title != "Bring in the code from "+url {
			t.Errorf("a %d-character address cut: %q", n, title)
		}
	}
}

// witness: internal/tools/hq_pair.go | if pool == "" { → if false {
func TestPooledPlan_PPUnnamed_ATargetWithoutANameIsToldTheShape(t *testing.T) {
	t.Parallel()
	for _, plan := range [][]workflow.BootstrapTarget{
		{{Runtime: workflow.RuntimeTarget{Type: "nodejs@24"}}},
		{{Runtime: workflow.RuntimeTarget{Type: "nodejs@24", ExplicitStage: "web"}}},
	} {
		refused := matePooledPlanError(plan, true)
		if refused == nil {
			t.Fatal("a target without a devHostname is taken")
		}
		for _, said := range []string{refused.Message, refused.Suggestion} {
			if strings.Contains(said, `devHostname ""`) || !strings.Contains(said, `devHostname "<part>pool", stageHostname "<part>stage"`) {
				t.Errorf("said %q, want the names a part takes", said)
			}
		}
	}
}

// witness: internal/tools/pooled_part.go | r.Name != repository && originSelects(r.Origin, a.URL) → r.Name != repository && r.Origin != nil && topology.SameRepoURL(r.Origin.URL, a.URL)
func TestPooledPlan_PPReused_OnlyTheCurrentRepositoryHoldsTheAddress(t *testing.T) {
	t.Parallel()
	const url = "https://github.com/example/app"
	old := hq.MateRepo{Name: "old", Origin: &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: hq.OriginMainStopped}}
	live := hq.MateRepo{Name: "live", Origin: &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: "copied"}}
	dir := t.TempDir()
	for _, rows := range [][]hq.MateRepo{{old, live}, {live, old}, {old}} {
		repos := stateReadRepos{read: hq.HeardMateRead(hq.MateFacts{Repos: rows})}
		want, holder := `repository="live"`, "live"
		if len(rows) == 1 {
			want, holder = `zerops_origin action="request"`, ""
		}
		err := originNamedFirst(dir, repos, "newapp", repositoryAddresses(url), time.Time{})
		var refusal *platform.PlatformError
		if !errors.As(err, &refusal) || !strings.Contains(refusal.Suggestion, want) {
			t.Errorf("first %s: plan should say %s, got %v", rows[0].Name, want, err)
		}
		if got, _ := originHolder(ops.OriginRequest{Repo: "newapp", URL: url}, rows); got != holder {
			t.Errorf("holder %q, want %q", got, holder)
		}
		if got, _ := originHolder(ops.OriginRequest{Repo: "old", URL: url}, rows); got != "old" {
			t.Errorf("reconnect went to %q", got)
		}
		if taken, err := addressTaken(t.Context(), dir, repos, nil, "a1/old", "old", url); taken || err == nil {
			t.Errorf("stopped history = %v, %v, want unknown", taken, err)
		}
	}
}

// PP-STOPPEDWORDS: Parts born, handed over and repaired on a Draft say that merging waits by HQ's one answer on the connection: also where HQ still holds the address and GitHub refuses its push; breaks: the Mate promises a pull request and tests on GitHub that never come.
// witness: internal/tools/pooled_part.go | GitHubStopped: b.main.stopped, → GitHubStopped: false,
// witness: internal/tools/pooled_part.go | return listed, err }, appID, repository, m.github) → return nil, err }, appID, repository, m.github)
// witness: internal/tools/hq_change_description.go | born.GitHubStopped = gitHubStopped(remotes, pair.HQ.AppID, repo.Name, origin) → born.GitHubStopped = origin.Lost()
// witness: internal/tools/hq_change_description.go | origin != nil && !gitHubStopped(remotes, appID, name, origin) → origin != nil && !origin.Lost()
func TestPooledPlan_PPStoppedWords_TheDraftAndItsRepairWaitForReconnection(t *testing.T) {
	t.Parallel()
	const url = "https://github.com/example/app"
	t.Run("the address let go", func(t *testing.T) {
		t.Parallel()
		saysMergingWaits(t, &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: hq.OriginMainStopped}, nil)
	})
	t.Run("the push refused", func(t *testing.T) {
		t.Parallel()
		saysMergingWaits(t, &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: "copied"}, pushRefused("app", url))
	})
}

// pushRefused is HQ's list of one repository whose push GitHub refuses.
func pushRefused(name, url string) []hq.AppRepo {
	return []hq.AppRepo{{Name: name, Remote: &hq.RepoRemote{URL: url, Via: hq.RemoteViaApp}, Connection: connectionSays("refused", "Push refused", "GitHub refused the push.", hq.TurnStructureWriters)}}
}

func saysMergingWaits(t *testing.T, origin *hq.RepoOrigin, listed []hq.AppRepo) {
	t.Helper()
	repos := stateReadRepos{read: hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: "app", Origin: origin}}}), listed: listed}
	remotes := func(app string) ([]hq.AppRepo, error) { return repos.AppRepos(t.Context(), app) }
	empty, err := emptyMainOnGitHub(repos, "a1/app", "app")
	if err != nil {
		t.Fatal(err)
	}
	for _, github := range []*hq.RepoOrigin{empty, codeOnGitHub(repos, "app")} {
		b := pooledBirth{main: birthMain{github: github}}
		b.main.readListed(t.Context(), repos, "app", "app")
		body, err := json.Marshal(b.birthOf(nil, nil))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), `"githubStopped":true`) || !strings.Contains(string(body), `"onGitHub":true`) {
			t.Errorf("saved birth lost the stopped connection: %s", body)
		}
	}
	state := hq.NewMateState(hq.MateFacts{Repos: []hq.MateRepo{{Name: "app", Origin: origin}}})
	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "apppool", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "app"}, BornOnDraft: &workflow.BirthDraft{Number: 7, OnGitHub: true}}); err != nil {
		t.Fatal(err)
	}
	joined := hq.NewMateState(hq.MateFacts{Repos: []hq.MateRepo{{Name: "app", Origin: origin}, {Name: "web", Origin: &hq.RepoOrigin{Mode: hq.OriginOnGitHub, URL: "https://github.com/example/web", Main: "copied"}}}})
	var change hq.Change
	if err := json.Unmarshal([]byte(recordedOpenChange(t, "draft.ready")), &change); err != nil {
		t.Fatal(err)
	}
	head := hqtest.PreviewHead
	change.Repos = []hq.ChangeRepo{{Repo: "app", Head: &head}, {Repo: "web", Head: &head}}
	for _, target := range []string{"app", "web"} {
		copies := []workflow.EditCopy{{Name: "pool", Ref: &topology.BranchRef{Head: head, Published: true}}}
		step := workflow.PlanEdit(copies, editChange(&change, target, nil), true)
		result := changeDescriptionResult{PullRequest: 7, Described: true}
		result.handover(target, head, step, &change, nil, handoverBirth(dir, 7, joined, remotes), func() []topology.DevServerState { return nil })
		if !strings.Contains(result.Message, "Merging waits") || strings.Contains(result.Message, "pull request") {
			t.Errorf("handover through %s: %s", target, result.Message)
		}
	}
	if anyOnGitHub(state, map[string]string{"app": "head"}, "app", remotes) {
		t.Error("handover promises GitHub tests after acceptance")
	}
	refused := platform.NewPlatformError(platform.ErrPrerequisiteMissing, "refused", "")
	refused.Cause = &ops.SetupRefusedError{Lacks: []string{"port"}}
	fixed, github := fixedOnDraft(repos, "app", refused)
	var repair *platform.PlatformError
	if !fixed || !errors.As(repairOnDraft(refused, "app", "", hq.OpenedChange{}, github != nil, gitHubStopped(remotes, "app", "app", github)), &repair) {
		t.Fatal("missing Draft repair")
	}
	if strings.Contains(repair.Suggestion, "pull request") || !strings.Contains(repair.Suggestion, "Merging waits") || !strings.Contains(repair.Suggestion, "git push origin") {
		t.Errorf("repair promises delivery or loses the push: %s", repair.Suggestion)
	}
}

// witness: internal/tools/pooled_part.go | case hq.FirstAsked: → case hq.FirstWord("ask"):
func TestPooledPlan_PPFirstAsk_AnotherMatesChoiceHoldsThePlan(t *testing.T) {
	t.Parallel()
	for _, word := range []string{"asked", "coming", "future", "there", ""} {
		var repo hq.MateRepo
		if err := json.Unmarshal([]byte(`{"name":"app","first":"`+word+`"}`), &repo); err != nil {
			t.Fatal(err)
		}
		repos := stateReadRepos{read: hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{repo}})}
		_, err := emptyMainOnGitHub(repos, "a/app", "app")
		var waiting codeSourceOpenError
		if err == nil || (word == "asked" || word == "coming") && !errors.As(err, &waiting) {
			t.Errorf("first %q allows work or misses the wait, got %v", word, err)
		}
	}
}
