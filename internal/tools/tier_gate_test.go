package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/workflow"
)

const gateTier = `project:
  name: shop
  vault:
    SHARED: hello
services:
  - hostname: apipool
    type: swarm@1
  - hostname: apistage
    type: nodejs@22
    buildFromGit: https://hq.example/git/org/app/api.git
    zeropsSetup: api
  - hostname: redis
    type: valkey:single@7
`

type gateProject struct {
	*platform.Mock
	imports []string
	fault   string
}

func (p *gateProject) ImportServices(ctx context.Context, project, content string) (*platform.ImportResult, error) {
	host, _, _ := strings.Cut(strings.Split(content, "hostname: ")[1], "\n")
	p.imports = append(p.imports, host)
	if host == "redis" && p.fault == "refused" {
		return nil, errors.New("no capacity")
	}
	if host == "redis" && p.fault == "process" {
		why := "no capacity"
		proc := platform.Process{ID: "create-redis", Status: platform.ProcessStatusFailed, FailReason: &why}
		p.WithProcess(&proc)
		return &platform.ImportResult{ProjectID: project, ServiceStacks: []platform.ImportedServiceStack{{Name: host, Processes: []platform.Process{proc}}}}, nil
	}
	live, _ := p.ListServicesDirect(ctx, project)
	p.WithServices(append(slices.Clone(live), platform.ServiceStack{ID: host, Name: host, ProjectID: project, Status: platform.ReadServiceStatus("ACTIVE")}))
	if p.fault == "lost" {
		return nil, &platform.PlatformError{Code: platform.ErrAPITimeout, Message: "lost"}
	}
	return &platform.ImportResult{ProjectID: project}, nil
}

type gateRequest struct {
	Application string              `json:"application"`
	Recipe      string              `json:"recipe"`
	Needs       []string            `json:"needs"`
	Failed      []hq.ServiceFailure `json:"failed"`
}

// witness: internal/tools/tier_gate.go | if ask.Answer == hq.ServiceCreate { → if ask.Answer != "not_now" {
// witness: internal/tools/tier_gate.go | if len(g.report.Needs) > 0 { → if len(g.report.Needs) > 0 && len(g.report.Needs) != 2 {
// witness: internal/tools/tier_gate.go | Ask: g.allowed[host] → Ask: host
func TestTierGate_MRServices_MainWaitsForPermission(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		answer         string
		two            bool
		imports        []string
		deploy, unread bool
	}{
		{"asked", false, nil, false, false}, {"not_now", false, nil, false, false}, {"create", false, []string{"redis"}, true, false},
		{"partial", true, []string{"redis"}, false, false}, {"refused", true, []string{"redis", "store"}, false, false},
		{"process", true, []string{"redis", "store"}, false, false}, {"lost", false, []string{"redis"}, true, false}, {"silent", false, nil, false, true}, {"missing", false, nil, false, true},
		{"recipe_moved", false, nil, false, true}, {"application_moved", false, nil, false, true}, {"by hand", false, []string{"redis"}, true, false},
	} {
		t.Run(tc.answer, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				mock, d, _, _ := movedWaiting(t, "")
				stage := listedServices(t, mock)[0]
				if tc.answer == "by hand" {
					name := "before the demo"
					stage.ActiveAppVersion.Name = &name
				}
				pool := builtService("apipool")
				pool.ProjectID = "project"
				mock.WithServices([]platform.ServiceStack{stage, pool}).WithProcess(&platform.Process{ID: "proc-projenvset", Status: platform.ProcessStatusFinished})
				p := &gateProject{Mock: mock, fault: tc.answer}
				d.client = p
				app, main, recipe := "app", strings.Repeat("b", 40), strings.Repeat("4", 40)
				read := hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}, {Name: hq.RecipeRepo, MainHead: &recipe}}})
				tier := gateTier
				want := []string{"redis"}
				if tc.two {
					tier += "  - hostname: store\n    type: valkey:single@7\n"
					want = append(want, "store")
				}
				var requests []gateRequest
				failed := false
				d.rt.OrgID = "org"
				mock.WithProcess(&platform.Process{ID: "build-av-" + stage.ID + "-zcp " + main, Status: platform.ProcessStatusFinished})
				d.httpClient = gateHQ{answer: func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/api/mate/recipe/mate":
						return previewTestAnswer(gateJSON(t, hq.RecipeTier{State: "present", MainHead: recipe, ImportYAML: tier})), nil
					case "/api/mate/services":
						var req gateRequest
						if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
							t.Fatal(err)
						}
						requests = append(requests, req)
						switch tc.answer {
						case "silent":
							return nil, errors.New("silent")
						case "missing":
							return previewTestRefusal(404, "{}"), nil
						case "application_moved", "recipe_moved":
							return previewTestRefusal(409, `{"reason":"`+tc.answer+`"}`), nil
						}
						if len(req.Failed) > 0 {
							if len(req.Failed) != 1 || req.Failed[0].Ask != "id-redis" || !strings.Contains(req.Failed[0].Why, "no capacity") {
								t.Fatalf("failure %+v", req)
							}
							failed = true
						}
						asks := []map[string]string{}
						for _, host := range req.Needs {
							answer := "create"
							if tc.answer == "asked" || tc.answer == "not_now" {
								answer = tc.answer
							}
							if host == "store" && tc.answer == "partial" || host == "redis" && failed {
								answer = "asked"
							}
							id := "id-" + host
							if failed && host == "redis" {
								id = "new-redis"
							}
							asks = append(asks, map[string]string{"id": id, "hostname": host, "answer": answer})
						}
						return previewTestAnswer(gateJSON(t, map[string]any{"asks": asks})), nil
					}
					return previewTestRefusal(404, "{}"), nil
				}}
				var v tierValues
				end := previewMainsPass(t.Context(), d, read, &v, nil)
				if len(requests) == 0 || requests[0].Recipe != recipe || requests[0].Application != app || !slices.Equal(requests[0].Needs, want) {
					t.Fatalf("requests %+v, pass %+v", requests, end)
				}
				if !slices.Equal(p.imports, tc.imports) || failed != (tc.answer == "refused" || tc.answer == "process") || tc.deploy != (mock.CallCount("BuildAndDeployAppVersion") == 1 && end.followed) || tc.unread != (len(end.unread) > 0) {
					t.Fatalf("imports %v, reports %+v, pass %+v", p.imports, requests, end)
				}
				if !tc.deploy && len(tc.imports) == 0 && mock.CallCount("CreateProjectEnv") != 0 {
					t.Fatal("wrote variables while waiting")
				}
				if !tc.deploy || tc.answer == "lost" {
					before := len(requests)
					previewMainsPass(t.Context(), d, read, &v, nil)
					if !slices.Equal(p.imports, tc.imports) || tc.answer != "lost" && len(requests) == before {
						t.Fatalf("second pass imports %v, reports %+v", p.imports, requests)
					}
				}
				if tc.answer == "asked" {
					tc.answer = "create"
					end = previewMainsPass(t.Context(), d, read, &v, nil)
					if !end.followed || !slices.Equal(p.imports, []string{"redis"}) || mock.CallCount("BuildAndDeployAppVersion") != 1 {
						t.Fatalf("after permission: imports %v, pass %+v", p.imports, end)
					}
				}
			})
		})
	}
}

func gateJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type gateHQ struct {
	answer checkLogDoer
	files  map[string]string
}

func (h gateHQ) Do(r *http.Request) (*http.Response, error) { return h.answer(r) }

func (h gateHQ) RunGit(ctx context.Context, dir string, env []string, in io.Reader, args []string) ([]byte, []byte, error) {
	if slices.Contains(args, "rev-parse") {
		return []byte(standupHead), nil, nil
	}
	if slices.Contains(args, "--batch") {
		query, err := io.ReadAll(in)
		if err != nil {
			return nil, nil, err
		}
		_, path, _ := strings.Cut(strings.TrimSpace(string(query)), ":")
		body := h.files[path]
		return fmt.Appendf(nil, "type tree 0\n\nfile blob %d\n%s\n", len(body), body), nil, nil
	}
	return (outsideGit{}).RunGit(ctx, dir, env, in, args)
}

// witness: internal/tools/preview_pass.go | err = gate.check(ctx, values.source, read) → if values.head == "" { err = gate.check(ctx, values.source, read) }
// witness: internal/tools/tier_gate.go | if !deploy { → if !deploy && len(missing)==0 {
func TestTierGate_MRServicesFirst_ADeletedServiceWaitsForTheNextDeploy(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mock, d, read, _ := movedWaiting(t, "")
		stage := listedServices(t, mock)[0]
		pool := builtService("apipool")
		mock.WithServices([]platform.ServiceStack{stage, pool})
		var reports [][]string
		d.httpClient = checkLogDoer(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet {
				return previewTestAnswer(gateJSON(t, hq.RecipeTier{State: "present", MainHead: standupHead, ImportYAML: strings.Replace(gateTier, "    SHARED: hello", "", 1)})), nil
			}
			var req gateRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatal(err)
			}
			reports = append(reports, req.Needs)
			if len(req.Needs) == 0 {
				return previewTestAnswer(`{"asks":[]}`), nil
			}
			return previewTestAnswer(`{"asks":[{"hostname":"redis","id":"one","answer":"asked"}]}`), nil
		})
		var v tierValues
		for range 2 {
			previewMainsPass(t.Context(), d, read, &v, nil)
		}
		if len(reports) != 1 || reports[0] == nil || len(reports[0]) != 0 {
			t.Fatalf("while running main: %v", reports)
		}
		app, main := "app", strings.Repeat("b", 40)
		read = hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}, {Name: hq.RecipeRepo, MainHead: &main}}})
		for range 2 {
			end := previewMainsPass(t.Context(), d, read, &v, nil)
			if len(end.waiting) == 0 || len(end.done) != 0 || len(end.unread) != 0 {
				t.Fatalf("moved main: %+v", end)
			}
		}
		if len(reports) != 3 || !slices.Equal(reports[2], []string{"redis"}) {
			t.Fatalf("reports %v", reports)
		}
		// A stand-up asks and creates beside a pass that had cleared HQ's asks.
		v.cleared = true
		mock.WithServices([]platform.ServiceStack{stage, pool, builtService("redis")})
		if end := previewMainsPass(t.Context(), d, read, &v, nil); len(end.unread) != 0 || len(reports) != 4 || len(reports[3]) != 0 {
			t.Fatalf("HQ keeps the stand-up's ask: %+v, reports %v", end, reports)
		}
	})
}

// witness: internal/tools/preview_pass.go | slices.Equal(waiting, tierServiceNames(live)) → !slices.Equal(waiting, tierServiceNames(live))
func TestTierGate_MRServicePush_HandCreationLetsMainDeployBeforeTheEmptyReport(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		mock, d, _, _ := movedWaiting(t, "")
		d.rt.OrgID = "org"
		stage := listedServices(t, mock)[0]
		live := []platform.ServiceStack{stage, builtService("apipool")}
		mock.WithServices(live).WithProcess(&platform.Process{ID: "proc-projenvset", Status: platform.ProcessStatusFinished}).WithProcess(&platform.Process{ID: "build-av-" + stage.ID + "-zcp " + standupHead, Status: platform.ProcessStatusFinished})
		var reports []int
		d.httpClient = gateHQ{answer: func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet {
				return previewTestAnswer(gateJSON(t, hq.RecipeTier{State: "present", MainHead: standupHead, ImportYAML: gateTier})), nil
			}
			var req gateRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				return nil, err
			}
			reports = append(reports, mock.CallCount("BuildAndDeployAppVersion"))
			if len(req.Needs) > 0 {
				return previewTestAnswer(`{"asks":[{"hostname":"redis","id":"one","answer":"asked"}]}`), nil
			}
			return previewTestAnswer(`{"asks":[]}`), nil
		}}
		app, main := "app", standupHead
		reads := make(chan hq.MateRead, 1)
		reads <- hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}, {Name: hq.RecipeRepo, MainHead: &main}}})
		pushes := make(chan struct{}, 1)
		mains := NewPreviewMains()
		mains.pushes = func(context.Context) <-chan struct{} { return pushes }
		go keepMainsBeside(ctx, func(context.Context) (devGitDeps, bool) { return d, true }, reads, mains, func(line string) { t.Log(line) })
		synctest.Wait()
		if hosts, err := awaitedServices(d.stateDir); err != nil || !slices.Equal(hosts, []string{"redis"}) {
			t.Fatalf("waiting %v: %v", hosts, err)
		}
		pushes <- struct{}{}
		synctest.Wait()
		if len(reports) != 1 {
			t.Fatalf("unchanged names: %v", reports)
		}
		mock.WithServices(append(live, builtService("redis")))
		pushes <- struct{}{}
		synctest.Wait()
		if hosts, err := awaitedServices(d.stateDir); err != nil || hosts != nil || !slices.Equal(reports, []int{0, 1}) {
			t.Fatalf("waiting %v: %v, builds at reports %v", hosts, err, reports)
		}
	})
}

// witness: internal/tools/standup.go | if p.draft != "" || p.holdStages { → if p.draft != "" {
// witness: internal/tools/standup_boot.go | !projectHasPool(live) && !src.gate.permitsPart() → !projectHasPool(live)
// witness: internal/tools/standup_boot.go | if err := d.gateStandup(readCtx, hqc, &src); → d.startPooledRows(readCtx, src, nil); if err := d.gateStandup(readCtx, hqc, &src);
func TestTierGate_SBPermission_TheStandupLeavesWaitingPartsAndBuildsAllowedOnes(t *testing.T) {
	t.Parallel()
	for _, answer := range []string{"asked", "create", "not_now"} {
		t.Run(answer, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				files, err := ops.SetupFiles([]ops.PoolPart{{Part: "api", Pool: "apipool", Stage: "apistage", DevType: "nodejs@22", StageType: "nodejs@22"}}, schema.Embedded(), "", "", "")
				if err != nil {
					t.Fatal(err)
				}
				app, main, held := "app", standupHead, strings.Repeat("c", 40)
				read := hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main, StageHead: hq.StageHead{Named: true, Commit: &held}}, {Name: hq.RecipeRepo, MainHead: &main}}})
				id := hq.Identity{Origin: "https://hq.example", OrgID: "org", ProjectID: "project", Key: "test", State: taskStateSource{read: read}}
				tier := strings.Replace(gateTier, "    SHARED: hello", "", 1)
				live := []platform.ServiceStack{builtService("redis")}
				want := []string{"apipool", "apistage"}
				if answer == "asked" {
					tier += `  - hostname: sitepool
    type: swarm@1
  - hostname: sitestage
    type: nodejs@22
    buildFromGit: https://hq.example/git/org/app/site.git
    zeropsSetup: site
`
					want = []string{"sitepool", "sitestage"}
					pool := platform.ServiceStack{ID: "apipool", Name: "apipool", ProjectID: "project", Status: platform.ReadServiceStatus("READY_TO_DEPLOY"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}}
					stage := builtService("apistage")
					name := "zcp " + held
					stage.ActiveAppVersion.Name = &name
					live = append(live, pool, stage)
				}
				p := &gateProject{Mock: platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices(live)}
				for host, commit := range map[string]string{"apipool": main, "apistage": held} {
					version := "av-" + host + "-zcp " + commit
					p.WithProcess(&platform.Process{ID: "build-" + version, Status: platform.ProcessStatusFinished}).WithServiceAppVersions(host, []platform.AppVersionEvent{{ID: version, ServiceStackID: host, Status: platform.AppVersionStatusActive.Status()}})
				}
				p.WithAppVersionEvents([]platform.AppVersionEvent{{ID: "av-apistage-zcp " + held, ServiceStackID: "apistage", Name: ops.AppVersionName(held)}})
				path := filepath.Join(t.TempDir(), "status.json")
				asked := 0
				server := gateHQ{files: files, answer: func(r *http.Request) (*http.Response, error) {
					if strings.HasPrefix(r.URL.Path, "/git/") {
						return previewTestAnswer(""), nil
					}
					if r.Method == http.MethodGet {
						return previewTestAnswer(gateJSON(t, hq.RecipeTier{State: "present", MainHead: main, ImportYAML: tier})), nil
					}
					if st, err := mate.ReadStatus(path); err == nil && (len(st.Standup.Services) > 0 || st.Standup.Verdict != nil) {
						t.Error("rows before permission")
					}
					var req gateRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						return nil, err
					}
					if !slices.Equal(req.Needs, want) {
						t.Errorf("asked for %v, want %v", req.Needs, want)
					}
					asked++
					var asks []hq.ServiceAsk
					for _, host := range want {
						asks = append(asks, hq.ServiceAsk{ID: "id-" + host, Hostname: host, Answer: answer})
					}
					return previewTestAnswer(gateJSON(t, map[string]any{"asks": asks})), nil
				}}
				d := standupDeps{identity: func() hq.Identity { return id }, statusPath: path, status: newStandupStatus(path), batch: batchDeployer{client: p, projectID: "project", stateDir: t.TempDir(), httpClient: server}, source: reviewTestSource{yaml: files["zerops.yaml"], repository: "app/api"}, readBearer: func(context.Context, string) (string, error) { return "ready", nil }, runBound: time.Minute}
				progress := newStandupProgress(func(line string, _, _ float64) { t.Log(line) })
				progress.status = d.status
				run := func() {
					job := d.bootRun(ctx, ctx, progress)
					if job != nil {
						job()
					}
				}
				if answer == "create" {
					// Another stand-up runs while the permission comes.
					release, _, err := holdStandup(d.batch.stateDir)
					if err != nil {
						t.Fatal(err)
					}
					time.AfterFunc(12*time.Second, release)
					_, dep, _, _ := movedWaiting(t, "")
					dep.client, dep.httpClient, dep.stateDir = p, server, d.batch.stateDir
					mains := NewPreviewMains()
					start := make(chan struct{}, 1)
					mains.standup = start
					finished := make(chan struct{})
					go KeepStandupOnRecipeMerge(ctx, nil, start, func() { run(); close(finished) })
					reads := make(chan hq.MateRead, 1)
					reads <- read
					go keepMainsBeside(ctx, func(context.Context) (devGitDeps, bool) { return dep, true }, reads, mains, func(line string) { t.Log(line) })
					select {
					case <-finished:
					case <-time.After(time.Minute):
						t.Fatal("the allowed part did not stand up")
					}
				} else {
					run()
				}
				if asked == 0 {
					t.Fatal("no gate")
				}
				if answer == "not_now" {
					result := d.run(ctx, progress)
					if result.IsError || !strings.Contains(getTextContent(t, result), "apipool") || len(p.imports) > 0 {
						t.Fatalf("waiting stand-up: %s", getTextContent(t, result))
					}
					return
				}
				st, err := mate.ReadStatus(path)
				if err != nil {
					t.Fatal(err)
				}
				rows := st.Standup.Verdict
				count := 1
				if answer == "create" {
					count = 2
					if !slices.Equal(p.imports, want) {
						t.Errorf("imports %v", p.imports)
					}
				}
				if rows == nil || len(rows.Rows) != count || rows.Headline != mate.HeadlineDone || p.CallCount("BuildAndDeployAppVersion") != count {
					t.Fatalf("rows %+v, builds %d", rows, p.CallCount("BuildAndDeployAppVersion"))
				}
				meta, err := workflow.ReadServiceMeta(d.batch.stateDir, "apipool")
				if err != nil || meta == nil || len(meta.Stages) != 1 {
					t.Fatalf("lost stage: %+v, %v", meta, err)
				}
			})
		})
	}
}
