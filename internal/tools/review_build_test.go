package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

func reviewTestProcess(name, status string) platform.Process {
	return platform.Process{ID: "process", ActionName: "stack.build", Status: status,
		ServiceStacks: []platform.ServiceStackRef{{ID: "preview"}}, AppVersion: &platform.ProcessAppVersion{ID: "version", Name: name}}
}

// witness: internal/tools/review_build.go | if ops.IsProcessLive(p.Status) && p.ID != "" { → if !ops.IsProcessLive(p.Status) && p.ID != "" {
func TestReviewVersion_RBFlight_Restart_JoinsHead(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"PENDING", "RUNNING"} {
		got := reviewVersionOf("abcdef", "preview", "", nil, []platform.Process{reviewTestProcess("zcp abcdef", status)})
		if got.seen != seenLive || got.id != "version" || got.process != "process" {
			t.Fatalf("%s: got %+v", status, got)
		}
	}
}

// witness: internal/tools/review_build.go | v.ID == active → v.ID != active
// witness: internal/tools/review_build.go | seen = seenInactive → seen = seenActive
func TestReviewVersion_RBActive_ActiveHead_Probes(t *testing.T) {
	t.Parallel()
	other := reviewTestProcess("zcp other", "RUNNING")
	other.AppVersion.ID = "other"
	ended, elsewhere, unnamed, own := other, other, other, other
	ended.Status, unnamed.AppVersion = "FINISHED", nil
	elsewhere.ServiceStacks = []platform.ServiceStackRef{{ID: "web"}}
	own.ActionName, own.AppVersion = "stack.deploy", &platform.ProcessAppVersion{ID: "version", Name: "zcp abcdef"}
	for _, tc := range []struct {
		name    string
		process platform.Process
		want    previewSeen
	}{
		{"its build finished", reviewTestProcess("zcp abcdef", "FINISHED"), seenActive},
		{"its build failed", reviewTestProcess("zcp abcdef", "FAILED"), seenActive},
		{"its own deploy is live", own, seenActive},
		{"another build ended", ended, seenActive},
		{"another stage builds", elsewhere, seenActive},
		{"another build is live", other, seenInactive},
		{"a process without a version is live", unnamed, seenInactive},
	} {
		got := reviewVersionOf("abcdef", "preview", "version", []platform.AppVersionEvent{{ID: "version", Name: "zcp abcdef", Status: platform.AppVersionStatusActive.Status()}}, []platform.Process{tc.process})
		if got.seen != tc.want || got.id != "version" {
			t.Errorf("%s: got %+v, want %d", tc.name, got, tc.want)
		}
	}
}

// witness: internal/tools/review_build.go | if failed { → if !failed {
func TestReviewVersion_RBFailed_EndedHead_ReportsFailure(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"BUILD_FAILED", "DEPLOY_FAILED", "PREPARING_RUNTIME_FAILED", "BUILDING"} {
		got := reviewVersionOf("abcdef", "preview", "", []platform.AppVersionEvent{{ID: "version", Name: "zcp abcdef", Status: platform.ReadVersionStatus(status)}}, []platform.Process{reviewTestProcess("zcp abcdef", "FAILED")})
		if got.seen != seenFailed || got.id != "version" || got.status.String() != status {
			t.Fatalf("%s: got %+v", status, got)
		}
	}
}

// witness: internal/tools/review_build.go | meta.HQ.Repo != repo → meta.HQ.Repo == repo
func TestReviewStages_RBStages_Repository_CoversParts(t *testing.T) {
	t.Parallel()
	metas := []*workflow.ServiceMeta{
		{HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"}, Stages: []topology.StageRef{{Hostname: "webstage", SetupName: "web"}, {Hostname: "apistage", SetupName: "api"}}},
		{HQ: &workflow.HQRepoRef{AppID: "app", Repo: "other"}, Stages: []topology.StageRef{{Hostname: "otherstage"}}},
	}
	for _, tc := range []struct {
		repo string
		want []topology.StageRef
	}{
		{"code", []topology.StageRef{{Hostname: "webstage", SetupName: "web"}, {Hostname: "apistage", SetupName: "api"}}},
		{"none", nil},
	} {
		if got := reviewStages(metas, "app", tc.repo); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s: got %+v, want %+v", tc.repo, got, tc.want)
		}
	}
}

// witness: internal/tools/review_build_values.go | part.Role, part.Calls = topology.PreviewCaller, a.Calls → part.Role, part.Calls = topology.PreviewCaller, nil
// witness: internal/tools/review_build_values.go | values.Values[setup+" build "+name] = value → _, _ = name, value
// witness: internal/tools/review_build_values.go | values.Values[host+" vault "+row.Key] = row.Content → _ = row
// witness: internal/tools/review_build_values.go | for _, setup := range []string{part.Setup, p.poolSetups[part.Part]} { → for _, setup := range []string{part.Setup, pool} {
func TestPreviewTake_RBCalls_EachPartCallsThePartsItsValuesPointAt(t *testing.T) {
	t.Parallel()
	code := hq.BuildRepo{Repo: "code", Head: "head", Main: "main"}
	other := hq.BuildRepo{Repo: "other", Main: "other-main"}
	// jobsstage's pool, migrated from a pair, deploys the pair's dev setup.
	jobs := &workflow.ServiceMeta{Hostname: "jobspool", DevPool: &workflow.DevPoolRef{}, PrimarySetupName: "jobsdev",
		HQ: &workflow.HQRepoRef{AppID: "app", Repo: "other"}, Stages: []topology.StageRef{{Hostname: "jobsstage", SetupName: "jobs"}}}
	values := newPreviewValues(devGitDeps{}, "app", []*workflow.ServiceMeta{jobs})
	values.yaml = map[hq.BuildRepo]string{
		code: "zerops: [{setup: api}, {setup: web, run: {envVariables: {API_URL: 'http://apistage:3000'}}}]",
		// adminstage's build reaches apistage's public address.
		other: "zerops: [{setup: admin, build: {envVariables: {API: 'https://apistage-${zeropsSubdomainHost}-3000.prg1.zerops.app'}}}, {setup: docs}, {setup: mail}, " +
			"{setup: jobs}, {setup: jobsdev, run: {envVariables: {API: 'apistage:3000'}}}]",
	}
	services := make([]platform.ServiceStack, 0, 6)
	for _, name := range []string{"apistage", "webstage", "adminstage", "docsstage", "mailstage", "jobsstage", "jobspool"} {
		services = append(services, platform.ServiceStack{ID: name, Name: name, ProjectID: "project"})
	}
	values.d = devGitDeps{rt: runtime.Info{ProjectID: "project"}, client: platform.NewMock().
		WithProject(&platform.Project{ID: "project", SubdomainHost: "test"}).WithServices(services).
		WithServiceEnv("docsstage", []platform.ServiceEnvVar{{Key: "ADMIN_HOST", Content: "adminstage"}}).
		WithServiceEnv("mailstage", []platform.ServiceEnvVar{{Key: "RELAY", Content: "relay.example"}})}
	part := func(repo, name, setup string) hq.PreviewPart {
		return hq.PreviewPart{Repo: repo, Part: name, Setup: setup}
	}
	all := []hq.PreviewPart{part("code", "apistage", "api"), part("code", "webstage", "web"),
		part("other", "adminstage", "admin"), part("other", "docsstage", "docs"), part("other", "mailstage", "mail"),
		part("other", "jobsstage", "jobs")}
	got, _, err := values.affected(t.Context(), all, []hq.BuildRepo{code}, ops.Affecting{}, func(string) string { return other.Main })
	if err != nil {
		t.Fatal(err)
	}
	role := func(p hq.PreviewPart, r topology.PreviewRole, calls ...string) hq.PreviewPart {
		p.Role, p.Calls = r, calls
		return p
	}
	want := []hq.PreviewPart{
		role(all[0], topology.PreviewChanged),
		role(all[1], topology.PreviewChanged, "apistage"),
		role(all[2], topology.PreviewCaller, "apistage"),
		role(all[3], topology.PreviewCaller, "adminstage"),
		role(all[5], topology.PreviewCaller, "apistage"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("part set %+v, want %+v", got, want)
	}
}

// witness: internal/tools/review_build_take.go | if !slices.ContainsFunc(stages, func(recorded topology.StageRef) bool { return recorded.Hostname == stage.Hostname }) { → if false {
// witness: internal/tools/review_build_take.go | if len(build.Parts) == 0 { → if false {
func TestPreviewInventory_RBInventory_RequiresEveryDeclaredStage(t *testing.T) {
	t.Parallel()
	changed := func(part, setup string) hq.PreviewPart {
		return hq.PreviewPart{Repo: "code", Part: part, Setup: setup, Role: topology.PreviewChanged}
	}
	recorded := func(part, setup string) hq.PreviewPart { return hq.PreviewPart{Repo: "code", Part: part, Setup: setup} }
	for _, tc := range []struct {
		name, tier string
		stages     []topology.StageRef
		inherited  bool
		missing    string
		want       []hq.PreviewPart
	}{
		{name: "the tier has no stages", tier: hqtest.Recipe(t, "tier.absent"), want: []hq.PreviewPart{}},
		{name: "stand-up has not written its first record", tier: hqtest.Recipe(t, "tier.present"), missing: "apistage"},
		{name: "stand-up wrote one of two parts", tier: hqtest.Recipe(t, "tier.present"), stages: []topology.StageRef{{Hostname: "apistage"}}, missing: "workerstage"},
		{name: "all declared parts", tier: hqtest.Recipe(t, "tier.present"), stages: []topology.StageRef{{Hostname: "apistage"}, {Hostname: "workerstage"}},
			want: []hq.PreviewPart{recorded("apistage", "api"), recorded("workerstage", "worker")}},
		{name: "inherited take has no parts", inherited: true, missing: "the taken part set is missing"},
		{name: "inherited take has its recorded parts", inherited: true, want: []hq.PreviewPart{changed("apistage", "api"), {Repo: "site", Part: "site", Setup: "site", Role: topology.PreviewCaller, Calls: []string{"apistage"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				if tc.inherited || req.Method != http.MethodGet || req.URL.Path != "/api/mate/recipe/mate" {
					t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
				}
				return previewTestAnswer(tc.tier), nil
			})
			d := previewTestDeps(t)
			worker := previewTestMain()
			worker.ID, worker.Name = "worker", "workerstage"
			site := previewTestMain()
			site.ID, site.Name = "site", "site"
			previewTestServices(d.client.(*platform.Mock), previewTestPreview(), worker, site)
			if len(tc.stages) > 0 {
				meta := &workflow.ServiceMeta{Hostname: "apidev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"}, Stages: tc.stages}
				if err := workflow.WriteServiceMeta(d.stateDir, meta); err != nil {
					t.Fatal(err)
				}
			}
			fixture := hqtest.Change(t, "state.previewBuild.queued")
			if tc.inherited {
				fixture = hqtest.Change(t, "state.previewBuild.building")
			}
			state := previewTestState(t, fixture)
			work := previewTestWork(state, state.Mate.PreviewBuilds[0])
			if tc.missing != "" && tc.inherited {
				work.build.Parts = nil
			}
			// A queued build's inventory is every part of the application,
			// before its values choose the affected ones.
			got := []hq.PreviewPart{}
			var err error
			if tc.inherited {
				var bindings previewPrepared
				bindings, err = preparePreviewBuild(t.Context(), d, client, *work)
				for _, binding := range bindings.bindings {
					got = append(got, binding.part)
				}
			} else {
				metas, _ := workflow.ListServiceMetas(d.stateDir)
				var all []hq.PreviewPart
				all, _, err = (&previewInventory{}).previewAppParts(t.Context(), client, "app", work.build, work.read(), metas)
				got = append(got, all...)
			}
			if (err != nil) != (tc.missing != "") || (err != nil && !strings.Contains(err.Error(), tc.missing)) {
				t.Fatalf("part set returned %v, missing part %q", err, tc.missing)
			}
			if err != nil {
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("part set = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// witness: internal/tools/review_build.go | if pair.RepoName != repo { → if pair.RepoName == repo {
func TestReviewSetups_RBSetup_Tier_ResolvesOnlyTheRepository(t *testing.T) {
	t.Parallel()
	tier := workflow.MateTier{Pairs: []workflow.MateTierPair{
		{RepoName: "other", Stages: []workflow.MateTierRuntime{{Hostname: "apistage", Setup: "wrong"}}},
		{RepoName: "app", Stages: []workflow.MateTierRuntime{{Hostname: "apistage", Setup: "api"}}},
	}}
	for _, tc := range []struct {
		repo, host, want string
		wantErr          bool
	}{
		{"app", "apistage", "api", false},
		{"app", "missing", "", true},
		{"none", "apistage", "", true},
	} {
		stages := []topology.StageRef{{Hostname: tc.host}}
		err := reviewStageSetups(stages, tier, tc.repo)
		if (err != nil) != tc.wantErr || stages[0].SetupName != tc.want {
			t.Fatalf("%s/%s: got %+v, %v", tc.repo, tc.host, stages, err)
		}
	}
}

// witness: internal/tools/hq_dev_git.go | stateRead = nil → return
func TestMateWatch_RBDevwatch_Ended_ContinuesReading(t *testing.T) {
	t.Parallel()
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "reopened", true: "reopen failed"}[fail], func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				first, next := make(chan struct{}), make(chan struct{}, 1)
				initial := true
				watch := func(context.Context) (<-chan struct{}, error) {
					if initial {
						initial = false
						return first, nil
					}
					if fail {
						return nil, errors.New("watch refused")
					}
					return next, nil
				}
				var said string
				file := mateStateTestFile(t)
				file.name(`"builds":[]`)
				stateRead := make(chan hq.MateRead, 1)
				go shareMateState(ctx, watchMateState(ctx, watch, func(err error) { said = err.Error() }), file.named,
					file.seen(func() hq.MateRead { return hq.HeardMateRead(hq.MateFacts{}) }), noBuildRead, func(string) {}, nil, []chan hq.MateRead{stateRead})
				ticks := make(chan time.Time, 1)
				reads := make(chan string, 4)
				state := "first"
				deps := func(context.Context) (devGitDeps, bool) {
					reads <- state
					return devGitDeps{rt: runtime.Info{ProjectID: state}}, false
				}
				go keepMateDevGit(ctx, deps, time.Time{}, devGitRetryClock{ticks, func(bool) {}}, stateRead, func(string) {})
				synctest.Wait()
				if got := <-reads; got != "first" {
					t.Fatalf("initial state = %q", got)
				}
				state = "after"
				file.name(`"builds":["b1"]`)
				close(first)
				synctest.Wait()
				if fail {
					if said != "watch refused" {
						t.Fatalf("reopen error = %q", said)
					}
					ticks <- time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
					synctest.Wait()
				}
				select {
				case got := <-reads:
					if got != "after" {
						t.Fatalf("read state %q, want after", got)
					}
				default:
					t.Fatal("the observer did not read after the watch ended")
				}
				if !fail {
					state = "next"
					file.name(`"builds":["b1","b2"]`)
					next <- struct{}{}
					synctest.Wait()
					select {
					case got := <-reads:
						if got != "next" {
							t.Fatalf("read state %q, want next", got)
						}
					default:
						t.Fatal("the reopened watch did not deliver the next state")
					}
				}
				cancel()
				synctest.Wait()
			})
		})
	}
}

// witness: internal/tools/hq_dev_git.go | devGitStateChanged(self(), d.stateDir) → devGitStateChanged(hqIdentity(d.rt).ReadMate(), d.stateDir)
func TestMateWatch_RBDevread_OneWakeReadsStateOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		dir := t.TempDir()
		counted := &stateReadCount{hq: hqtest.StateHQ(`{"rev":1,"projectId":"p1","appId":"app-1","repos":[],"changes":[]}`, nil)}
		d := devGitDeps{stateDir: dir, rt: runtime.Info{InContainer: true, MateEnabled: true, ProjectID: "p1",
			HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "p1", Key: "test-key",
				StatePath: filepath.Join(dir, "hq-state.json"), HTTP: counted}},
			release: func(context.Context, string, string, string, func([]ops.LeaseTargetInfo) bool) (ops.LeaseChange, error) {
				return ops.LeaseChange{}, nil
			}}
		stateRead := make(chan hq.MateRead, 1)
		stateRead <- hqIdentity(d.rt).ReadMate(hq.MatePartRepos, hq.MatePartChanges, hq.MatePartPreviewBuilds, hq.MatePartInventoryBranches)
		go keepMateDevGit(ctx, func(context.Context) (devGitDeps, bool) { return d, true }, time.Time{},
			devGitRetryClock{make(chan time.Time), func(bool) {}}, stateRead, func(string) {})
		synctest.Wait()
		handed := hqIdentity(d.rt).ReadMate(hq.MatePartRepos, hq.MatePartChanges, hq.MatePartPreviewBuilds, hq.MatePartInventoryBranches)
		before := counted.reads()
		stateRead <- handed
		synctest.Wait()
		if got := counted.reads() - before; got != 0 {
			t.Fatalf("a handed read of the Mate's state was followed by %d more reads of HQ, want 0", got)
		}
		cancel()
		synctest.Wait()
	})
}

// witness: internal/tools/mate_state_reads.go | if applied[d.Delivery] { → if false {
// witness: internal/tools/mate_state_reads.go | if len(deliveries) >= deliveriesCarried && !applied[deliveries[0].Delivery] { → if false {
// witness: internal/tools/mate_state_reads.go | if !listed { → if !listed && false {
// witness: internal/tools/mate_state_reads.go | if deliveries, values := names.Deliveries(); values && heard != nil { → if deliveries, values := names.Deliveries(); false && values && heard != nil {
func TestMateStateShare_RBValues_ADeliveryPatchesTheLastReadOnceAndReadsNothing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		file := mateStateTestFile(t)
		file.name(`"builds":[],"deliveries":[]`)
		main := "a"
		answer := hq.HeardMateRead(hq.MateFacts{
			Repos:   []hq.MateRepo{{Name: "api", MainHead: &main}},
			Changes: []hq.MateChange{{Number: 15, State: hq.ChangeOpen, Previews: hq.PreviewsRun}},
		})
		reads, builds, buildRepo := 0, 0, "api"
		build := func(_ context.Context, id string) (hq.PreviewBuild, bool, error) {
			builds++
			return hq.PreviewBuild{ID: id, Number: 15, State: hq.PreviewBuildQueued, Repos: []hq.BuildRepo{{Repo: buildRepo}}}, true, nil
		}
		changed := make(chan struct{})
		preview := make(chan hq.MateRead, 1)
		go shareMateState(ctx, changed, file.named, file.seen(func() hq.MateRead { reads++; return answer }), build, func(string) {}, nil, []chan hq.MateRead{preview})
		synctest.Wait()
		<-preview
		merged := `{"delivery":"d3","type":"merged","repo":"api","sha":"b"}`
		queued := `{"delivery":"d4","type":"build","id":"b1"}`
		type stand struct {
			main   string
			builds int
		}
		for _, step := range []struct {
			name, deliveries string
			want             *stand
		}{
			{"a merge", merged, &stand{"b", 0}},
			{"the merge told again in its place", merged, nil},
			{"a build", merged + "," + queued, &stand{"b", 1}},
			{"the link went down", merged + "," + queued, nil},
		} {
			file.name(`"builds":["b1"],"deliveries":[` + step.deliveries + `]`)
			changed <- struct{}{}
			synctest.Wait()
			if reads != 1 {
				t.Fatalf("%s: %d reads of HQ's whole state, want the start's alone", step.name, reads)
			}
			var handed *hq.MateRead
			select {
			case read := <-preview:
				handed = &read
			default:
			}
			switch {
			case step.want == nil && handed != nil:
				t.Errorf("%s: a read was handed though nothing new was delivered", step.name)
			case step.want != nil && handed == nil:
				t.Errorf("%s: no read was handed", step.name)
			case step.want != nil:
				repo, _ := handed.Repo("api")
				list, _ := handed.PreviewBuilds()
				got := stand{*repo.MainHead, len(list)}
				if got != *step.want {
					t.Errorf("%s: %+v, want %+v", step.name, got, *step.want)
				}
			}
		}
		if builds != 1 {
			t.Errorf("%d reads of the build, want 1", builds)
		}
		// The worker passed b1, which the last read still lists queued: only a
		// whole read lets a close stop its preview, and a newer Accept keeps it.
		for n, step := range []struct {
			name, previews string
			want           previewFate
		}{
			{"newer work closed the preview", hq.PreviewsStop, previewStop},
			{"a newer version was Accepted since the close", hq.PreviewsRun, previewKeep},
		} {
			answer = hq.HeardMateRead(hq.MateFacts{
				Repos:   []hq.MateRepo{{Name: "api", MainHead: &main}},
				Changes: []hq.MateChange{{Number: 15, State: hq.ChangeOpen, Previews: step.previews}},
			})
			file.name(fmt.Sprintf(`"builds":["b1"],"deliveries":[%s,%s,{"delivery":"c%d","type":"preview-closed","number":15,"version":1}]`, merged, queued, n))
			changed <- struct{}{}
			synctest.Wait()
			if got := previewFateOf(<-preview, runsTestMark("apistage", topology.PreviewChanged), true); got != step.want || reads != 2+n {
				t.Errorf("%s: fate %d after %d reads of HQ's whole state, want %d after %d", step.name, got, reads, step.want, 2+n)
			}
		}
		// A full list whose oldest delivery was never applied may have
		// dropped one: only a whole read answers then.
		full := make([]string, 0, deliveriesCarried)
		for n := range deliveriesCarried {
			full = append(full, fmt.Sprintf(`{"delivery":"m%d","type":"merged","repo":"api","sha":"c"}`, n))
		}
		file.name(`"builds":["b1"],"deliveries":[` + strings.Join(full, ",") + `]`)
		changed <- struct{}{}
		synctest.Wait()
		if reads != 4 {
			t.Errorf("a full list never applied: %d reads of HQ's whole state, want 4", reads)
		}
		// A repository made since the read: its merge reads whole once, and
		// that read's repository then takes the build of it by a patch.
		<-preview
		web := "w"
		answer = hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: "api", MainHead: &main}, {Name: "web", MainHead: &web}}})
		file.name(`"builds":[],"deliveries":[{"delivery":"n1","type":"merged","repo":"web","sha":"w"}]`)
		changed <- struct{}{}
		synctest.Wait()
		if reads != 5 {
			t.Fatalf("a merge of a repository the read does not list: %d reads of HQ's whole state, want 5", reads)
		}
		<-preview
		buildRepo = "web"
		file.name(`"builds":["b2"],"deliveries":[{"delivery":"n1","type":"merged","repo":"web","sha":"w"},{"delivery":"n2","type":"build","id":"b2"}]`)
		changed <- struct{}{}
		synctest.Wait()
		if reads != 5 {
			t.Errorf("a build of the repository the whole read listed: %d reads of HQ's whole state, want 5", reads)
		}
		select {
		case read := <-preview:
			if list, _ := read.PreviewBuilds(); len(list) != 1 || list[0].ID != "b2" {
				t.Errorf("the build of the listed repository: builds %+v, want b2", list)
			}
		default:
			t.Error("the build of the listed repository handed no read")
		}
	})
}

// witness: internal/tools/mate_state_reads.go | if answer.Err() == nil { → if answer.Err() != nil {
// witness: internal/tools/mate_state_reads.go | heard, last = &names, answer → last = answer
// witness: internal/tools/mate_state_reads.go | names.Linked() && (closed || !linked) → names.Linked() && (closed || linked)
func TestMateStateShare_RBShare_OneReadPerNamedMoveForBothObservers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		file := mateStateTestFile(t)
		file.name(`"builds":[],"merged":[]`)
		answer := hq.HeardMateRead(hq.MateFacts{})
		reads := 0
		changed, opened := make(chan struct{}), make(chan struct{}, 1)
		devGit, preview := make(chan hq.MateRead, 1), make(chan hq.MateRead, 1)
		go shareMateState(ctx, changed, file.named, file.seen(func() hq.MateRead { reads++; return answer }), noBuildRead, func(string) {}, opened, []chan hq.MateRead{devGit, preview})
		// The start's read is done once the sharer waits on changed: the steps
		// below write answer and count reads only while it waits.
		synctest.Wait()
		if reads != 1 {
			t.Fatalf("the service's start: %d reads of HQ, want 1", reads)
		}
		for observer, reader := range map[string]chan hq.MateRead{"dev git": devGit, "Preview": preview} {
			select {
			case <-reader:
			default:
				t.Errorf("the service's start: the %s observer was not handed the read", observer)
			}
		}
		for _, step := range []struct {
			name, names string
			down        bool
			opened      bool
			reads       int
		}{
			{name: "a replacement with the link up", names: `"link":"linked","builds":[],"merged":[]`},
			{name: "a Preview build delivered", names: `"link":"linked","builds":["b1"],"merged":[]`, reads: 1},
			{name: "a merge delivered", names: `"link":"linked","builds":["b1"],"merged":["m1"]`, reads: 1},
			{name: "the link went down", names: `"link":"not-linked","reason":"closed","builds":["b1"],"merged":["m1"]`},
			{name: "a build HQ did not answer the read of", names: `"link":"linked","builds":["b1","b2"],"merged":["m1"]`, down: true, opened: true, reads: 1},
			{name: "the link after an unanswered read", names: `"link":"not-linked","reason":"closed","builds":["b1","b2"],"merged":["m1"]`, reads: 1},
			{name: "the link opened after it was answered", names: `"link":"linked","builds":["b1","b2"],"merged":["m1"]`, opened: true},
			{name: "a closed preview delivered", names: `"link":"linked","builds":["b1","b2"],"merged":["m1"],"ended":[],"closed":["c1"]`, reads: 1},
			{name: "an ended change delivered", names: `"link":"linked","builds":["b1","b2"],"merged":["m1"],"ended":["e1"],"closed":["c1"]`, reads: 1},
			{name: "a replacement naming nothing new", names: `"link":"linked","builds":["b1","b2"],"merged":["m1"],"ended":["e1"],"closed":["c1"]`},
		} {
			answer = hq.HeardMateRead(hq.MateFacts{})
			if step.down {
				answer = hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}
			}
			before := reads
			if step.names != "" {
				file.name(step.names)
				changed <- struct{}{}
			}
			synctest.Wait()
			if got := reads - before; got != step.reads {
				t.Fatalf("%s: HQ was asked %d times, want %d", step.name, got, step.reads)
			}
			if got := len(opened) == 1; got != step.opened {
				t.Errorf("%s: the link's opening rang = %t, want %t", step.name, got, step.opened)
			}
			for len(opened) > 0 {
				<-opened
			}
			for observer, reader := range map[string]chan hq.MateRead{"dev git": devGit, "Preview": preview} {
				select {
				case <-reader:
					if step.reads == 0 {
						t.Errorf("%s: the %s observer was handed a read", step.name, observer)
					}
				default:
					if step.reads == 1 {
						t.Errorf("%s: the %s observer was not handed the read", step.name, observer)
					}
				}
			}
		}
	})
}

// witness: internal/tools/review_build_watch.go | if len(o.jobs) > 0 { → if true {
func TestPreviewObserver_RBOpened_TheLinksOpeningReadsHQOnlyForAHeldBuild(t *testing.T) {
	t.Parallel()
	for held, want := range map[bool]int{true: 1, false: 0} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reads, opened := 0, make(chan struct{}, 1)
			o := previewObserver{jobs: make(map[string]*previewJob), mains: NewPreviewMains(), log: func(string) {},
				read: func() hq.MateRead { reads++; return hq.HeardMateRead(hq.MateFacts{}) }}
			if held {
				o.jobs["build-1"] = &previewJob{state: jobToTake}
			}
			go o.run(ctx, nil, opened, nil)
			opened <- struct{}{}
			synctest.Wait()
			if reads != want {
				t.Errorf("a build held %t: the link's opening read HQ %d times, want %d", held, reads, want)
			}
		})
	}
}

// witness: internal/tools/review_build_watch.go | job.services = errors.As(err, &wait) → job.services = errors.As(err, &wait) && false
func TestPreviewObserver_RBServiceWait_ThePassStartsABuildThatWaitedForAServiceAgain(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"waited for a service": {fmt.Errorf("run Preview build build-1: %w", previewServiceWaitError{"redis"}), true},
		"HQ was not read":      {errors.New("the part set was unavailable before Take"), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				state := previewTestState(t, hqtest.Change(t, "state.previewBuild.queued"))
				read := state.read()
				builds, err := read.PreviewBuilds()
				if err != nil {
					t.Fatal(err)
				}
				job := &previewJob{build: builds[0], cancel: func() {}, changed: make(chan struct{}, 1)}
				started := false
				o := previewObserver{jobs: map[string]*previewJob{builds[0].ID: job}, mains: finishedMains(read), last: read, log: func(string) {},
					deps: func(context.Context) (devGitDeps, bool) { started = true; return devGitDeps{}, false }}
				o.end(builds[0].ID, job, tc.err)
				go o.run(ctx, nil, nil, nil)
				synctest.Wait()
				if started != tc.want {
					t.Errorf("the pass started the build again: %t, want %t", started, tc.want)
				}
			})
		})
	}
}

// witness: internal/tools/mate_state_reads.go | again = time.After(delay) → again = nil
// witness: internal/tools/mate_state_reads.go | } else if retryMateRead(answer.Err()) { → } else if answer.Err() != nil {
func TestMateStateShare_RBAskedAgain_AWholeReadHQDidNotAnswerIsAskedAgain(t *testing.T) {
	t.Parallel()
	unavailable := hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}
	for _, tc := range []struct {
		name    string
		failure hq.MateRead
		fails   int
		reads   int
		heard   bool
	}{
		{"HQ answers the next try", unavailable, 1, 2, true},
		{"HQ answers after ten minutes", unavailable, 12, 13, true},
		{"HQ cuts its answer", hq.MateRead{Cause: &hq.MalformedAnswerError{Err: &json.SyntaxError{}}}, 12, 13, true},
		{"no identity", hq.MateRead{Cause: hq.ErrNoIdentity}, 1, 1, false},
		{"wrong shape", hq.MateRead{Cause: errors.New("mate is missing")}, 1, 1, false},
		{"HQ refuses", hq.MateRead{Cause: &hq.RefusedError{Status: http.StatusForbidden, Code: "forbidden"}}, 1000, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				file := mateStateTestFile(t)
				file.name(`"link":"not-linked","deliveries":[]`)
				queued := previewTestState(t, hqtest.Change(t, "state.previewBuild.queued"))
				answer, fails, reads := hq.HeardMateRead(hq.MateFacts{}), 0, 0
				changed, preview := make(chan struct{}), make(chan hq.MateRead, 1)
				var logs []string
				go shareMateState(ctx, changed, file.named, file.seen(func() hq.MateRead {
					reads++
					if fails > 0 {
						fails--
						return tc.failure
					}
					return answer
				}), noBuildRead, func(line string) { logs = append(logs, line) }, make(chan struct{}, 1), []chan hq.MateRead{preview})
				synctest.Wait()
				<-preview

				// The link opens and HQ delivers a build: the server acknowledges
				// it, so the file is not replaced again.
				file.name(`"link":"linked","deliveries":[{"delivery":"b1","type":"build","id":"build-1"}]`)
				logs = nil
				answer, fails, reads = queued.read(), tc.fails, 0
				changed <- struct{}{}
				time.Sleep(10*time.Minute + 11*time.Second)
				synctest.Wait()
				if tc.fails == 12 && (linesWith(logs, "HQ did not answer") != 9 || !strings.Contains(logs[len(logs)-1], "HQ answered")) {
					t.Errorf("want the first failure, eight retries and the answer, got %q", logs)
				}
				if reads != tc.reads {
					t.Errorf("HQ was asked %d times, want %d", reads, tc.reads)
				}
				if builds, err := (<-preview).PreviewBuilds(); (err == nil && len(builds) == 1) != tc.heard {
					t.Errorf("the Preview observer has builds %v, %v; want the queued build: %t", builds, err, tc.heard)
				}
			})
		})
	}
}

// witness: internal/tools/review_build_watch.go | if retryMateRead(read.Err()) { → if false {
// witness: internal/tools/review_build_take.go | if err := read.Err(); retryMateRead(err) { → if err := read.Err(); false {
func TestPreviewObserver_RBOwnRead_AFailedReadOfTheObserverLeavesNoBuildQueued(t *testing.T) {
	t.Parallel()
	for _, lost := range []struct{ from, count int }{{2, 1}, {3, 1}, {4, 1}, {5, 1}, {6, 1}, {7, 1}, {8, 1}, {3, 3}, {4, 3}, {5, 3}, {3, 12}, {4, 12}} {
		t.Run(fmt.Sprintf("%d reads from read %d", lost.count, lost.from), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer func() {
					cancel()
					synctest.Wait()
				}()
				d := previewTestDeps(t)
				state := previewTestState(t, hqtest.Change(t, "state.previewBuild.queued"))
				second := state.Mate.PreviewBuilds[0]
				second.ID = "build-2"
				var mu sync.Mutex
				reads, queued, taken := 0, []hq.PreviewBuild{state.Mate.PreviewBuilds[0], second}, []string(nil)
				read := func() hq.MateRead {
					mu.Lock()
					defer mu.Unlock()
					if reads++; reads >= lost.from && reads < lost.from+lost.count {
						if lost.count == 12 && lost.from == 4 {
							return hq.MateRead{Cause: &hq.MalformedAnswerError{Err: &json.SyntaxError{}}}
						}
						return hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}
					}
					facts := *state.Mate
					facts.PreviewBuilds = slices.Clone(queued)
					return hq.HeardMateRead(facts)
				}
				d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/api/mate/recipe/mate" {
						return previewTestAnswer(hqtest.Recipe(t, "tier.absent")), nil
					}
					id := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/api/mate/preview-builds/"), "/take")
					mu.Lock()
					defer mu.Unlock()
					queued = slices.DeleteFunc(queued, func(b hq.PreviewBuild) bool { return b.ID == id })
					taken = append(taken, id)
					return previewTestAnswer(strings.Replace(recordedReceipt(t, "take.passed"), "build-1", id, 1)), nil
				})
				o := previewObserver{read: read, mains: finishedMains(state.read()), deps: func(context.Context) (devGitDeps, bool) { return d, true },
					log: func(line string) { t.Log(line) }, jobs: make(map[string]*previewJob), retry: make(chan previewRetry), done: make(chan previewDone)}
				changed := make(chan hq.MateRead, 1)
				changed <- read()
				go o.run(ctx, changed, nil, nil)
				time.Sleep(12 * time.Minute)
				synctest.Wait()
				if slices.Sort(taken); !slices.Equal(taken, []string{"build-1", "build-2"}) {
					t.Errorf("%d reads of HQ's state failed from read %d: zcp took %v, want both builds", lost.count, lost.from, taken)
				}
			})
		})
	}
}

// previewLabHQ is a lab HQ whose API answer gives and whose git is the lab's.
type previewLabHQ struct {
	lab    hq.Doer
	answer func(*http.Request) (*http.Response, error)
}

func (h previewLabHQ) Do(req *http.Request) (*http.Response, error) { return h.answer(req) }

func (h previewLabHQ) RunGit(ctx context.Context, dir string, env []string, stdin io.Reader, args []string) (stdout, stderr []byte, err error) {
	if git, ok := h.lab.(interface {
		RunGit(ctx context.Context, dir string, env []string, stdin io.Reader, args []string) (stdout, stderr []byte, err error)
	}); ok {
		return git.RunGit(ctx, dir, env, stdin, args)
	}
	return hq.ProcessGit{}.RunGit(ctx, dir, env, stdin, args)
}

// witness: internal/tools/review_build_take.go | if mainsMoved(at, mains) { → if mainsMoved(at, mains) && false {
// witness: internal/tools/review_build_take.go | if now[repo] != main { → if now[repo] != main || len(now) != len(at) {
func TestPreviewTake_RBNewMain_ThePartSetIsTheOneOfTheMainTheTakeNames(t *testing.T) {
	t.Parallel()
	fake := newFakeHQ(t)
	const lone, calling = "zerops:\n  - setup: web\n", "zerops:\n  - setup: web\n    run:\n      envVariables:\n        API_URL: http://apistage:3000\n"
	fake.landOnMain("code", map[string]string{"zerops.yaml": "zerops:\n  - setup: api\n"})
	fake.landOnMain("web", map[string]string{"zerops.yaml": lone})
	mainOf := func(repo string) string {
		return fake.git(t.Context(), fake.repoDir(labApp, repo), "rev-parse", "main")
	}
	codeMain, before := mainOf("code"), mainOf("web")
	fake.landOnMain("web", map[string]string{"zerops.yaml": calling})
	after := mainOf("web")
	app, born := labApp, strings.Repeat("a", 40)
	build := hq.PreviewBuild{ID: "build-1", Number: 7, Origin: hq.PreviewBuildAccept, State: hq.PreviewBuildQueued,
		Repos: []hq.BuildRepo{{Repo: "code", Head: codeMain}}}
	at := func(webMain string, more ...hq.MateRepo) hq.MateRead {
		return hq.HeardMateRead(hq.MateFacts{AppID: &app, PreviewBuilds: []hq.PreviewBuild{build},
			Repos: append([]hq.MateRepo{{Name: "code", MainHead: &codeMain}, {Name: "web", MainHead: &webMain}}, more...)})
	}
	d := previewTestDeps(t)
	takes := make(chan hq.PreviewBuildTake, 1)
	var reads, takenOn atomic.Int32
	d.rt.HQ, d.rt.OrgID = fake.link(t), labOrg
	d.httpClient = previewLabHQ{lab: fake.client(), answer: func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/take"):
			var take hq.PreviewBuildTake
			if err := json.NewDecoder(req.Body).Decode(&take); err != nil {
				return nil, err
			}
			takenOn.Store(reads.Load())
			takes <- take
			return previewTestRefusal(http.StatusConflict, hqtest.Change(t, "take.build-ended")), nil
		case req.URL.Path == "/api/mate/recipe/mate":
			return previewTestAnswer(hqtest.Recipe(t, "tier.absent")), nil
		}
		return fake.client().Do(req)
	}}
	web := previewTestMain()
	web.ID, web.Name = "web", "webstage"
	previewTestServices(d.client.(*platform.Mock), web)
	for _, meta := range []*workflow.ServiceMeta{
		{Hostname: "apidev", HQ: &workflow.HQRepoRef{AppID: app, Repo: "code"}, Stages: []topology.StageRef{{Hostname: "apistage", SetupName: "api"}}},
		{Hostname: "webdev", HQ: &workflow.HQRepoRef{AppID: app, Repo: "web"}, Stages: []topology.StageRef{{Hostname: "webstage", SetupName: "web"}}},
	} {
		if err := workflow.WriteServiceMeta(d.stateDir, meta); err != nil {
			t.Fatal(err)
		}
	}
	alone := hq.PreviewTakePart{PreviewPart: previewTestBinding().part}
	called := []hq.PreviewTakePart{alone, {PreviewPart: hq.PreviewPart{Repo: "web", Part: "webstage", Setup: "web", Role: topology.PreviewCaller, Calls: []string{"apistage"}}, Main: after}}
	for _, tc := range []struct {
		name string
		// moves is the read of the state that first names now; the pass ends
		// on it at the read after, unless HQ told nobody of the move.
		moves  int32
		now    hq.MateRead
		untold bool
		// reads is the reads up to the Take: a job's part set and its Take
		// read once each, and so does the observer after a job.
		reads int32
		want  []hq.PreviewTakePart
	}{
		{"web merges after the part set is read", 2, at(after), false, 5, called},
		{"HQ moves web's main before the part set is read and tells nobody", 1, at(after), true, 2, called},
		{"a repository is made after the part set is read", 2, at(before, hq.MateRepo{Name: "worker", MainHead: &born}), false, 2, []hq.PreviewTakePart{alone}},
	} {
		func() {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			mains := finishedMains(at(before))
			changed := make(chan hq.MateRead, 2)
			changed <- at(before)
			reads.Store(0)
			late := make(chan struct{})
			o := previewObserver{read: func() hq.MateRead {
				n := reads.Add(1)
				if n == tc.reads+1 && len(takes) == 0 {
					close(late)
				}
				if n < tc.moves {
					return at(before)
				}
				if n == tc.moves+1 && !tc.untold {
					mains.finish(tc.now)
					changed <- tc.now
				}
				return tc.now
			}, mains: mains, deps: func(context.Context) (devGitDeps, bool) { return d, true },
				log: func(line string) { t.Log(line) }, jobs: make(map[string]*previewJob), retry: make(chan previewRetry), done: make(chan previewDone)}
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				o.run(ctx, changed, nil, nil)
			}()
			var take hq.PreviewBuildTake
			select {
			case take = <-takes:
				if got := takenOn.Load(); got != tc.reads {
					t.Errorf("%s: the Take was sent on read %d, want %d", tc.name, got, tc.reads)
				}
			case <-late:
				t.Errorf("%s: zcp read past the Take's turn", tc.name)
			case <-time.After(time.Minute):
				t.Errorf("%s: zcp sent no Take", tc.name)
			}
			cancel()
			<-ended
			if !reflect.DeepEqual(take.Parts, tc.want) {
				t.Errorf("%s: the Take's part set %+v, want %+v", tc.name, take.Parts, tc.want)
			}
		}()
	}
}

// mateStateFile is the Mate's state file its server replaces.
type mateStateFile struct {
	t    *testing.T
	path string
}

func mateStateTestFile(t *testing.T) mateStateFile {
	t.Helper()
	return mateStateFile{t: t, path: filepath.Join(t.TempDir(), "state.json")}
}

// name replaces the file with one naming fields, which hold the link's
// standing unless they name it.
func (f mateStateFile) name(fields string) {
	f.t.Helper()
	if !strings.Contains(fields, `"link"`) {
		fields = `"link":"linked",` + fields
	}
	if !strings.Contains(fields, `"merged"`) {
		fields += `,"merged":[]`
	}
	if err := os.WriteFile(f.path, []byte("{"+fields+"}"), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// noBuildRead is a build read a case without builds never makes.
func noBuildRead(context.Context, string) (hq.PreviewBuild, bool, error) {
	return hq.PreviewBuild{}, false, errors.New("this case reads no build")
}

func (f mateStateFile) named() hq.MateStateNamed {
	return hq.NewHQMateStateSource(nil, hq.Identity{}, f.path).Named()
}

// answerStateSource is the Mate's state source of a case: HQ answers what
// read gives, and the state file is never read through it.
type answerStateSource struct{ read func() hq.MateRead }

func (s answerStateSource) Read(...hq.MatePart) hq.MateRead { return s.read() }
func (s answerStateSource) Named() hq.MateStateNamed        { return hq.MateStateNamed{} }
func (s answerStateSource) Watch(context.Context) (<-chan struct{}, error) {
	return nil, errors.New("this case watches no file")
}

// seen is a whole read of the Mate's state from an HQ answering read, asked
// after the names given, as shareMateState takes it (hq.Identity.ReadMateAfter).
func (f mateStateFile) seen(read func() hq.MateRead) func(hq.MateStateNamed) hq.MateRead {
	return func(names hq.MateStateNamed) hq.MateRead {
		return hq.Identity{State: answerStateSource{read: read}}.ReadMateAfter(names)
	}
}

// stateReadCount is an HQ that counts the Mate's state reads it answers.
type stateReadCount struct {
	hq hq.Doer
	mu sync.Mutex
	n  int
}

func (c *stateReadCount) Do(req *http.Request) (*http.Response, error) {
	if req.URL.Path == "/api/mate/state" {
		c.mu.Lock()
		c.n++
		c.mu.Unlock()
	}
	return c.hq.Do(req)
}

func (c *stateReadCount) reads() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// witness: internal/tools/hq_change_description.go | edit.ExpectedHeads = ask.Heads → _ = ask.Heads
func TestDescriptionEdit_RBDescribeHead_BindsWordsToCommit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, head, body, title string
	}{
		{"first commit", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "first description", "First"},
		{"different commit", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "second description", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := descriptionEdit(tc.body, tc.title, &handoverAsk{Heads: map[string]string{"code": tc.head}, Handover: true})
			if got.ExpectedHeads["code"] != tc.head || got.Body == nil || *got.Body != tc.body || (tc.title == "" && got.Title != nil) || (tc.title != "" && (got.Title == nil || *got.Title != tc.title)) {
				t.Fatalf("description edit = %+v, want body, title and expected head for %s", got, tc.head)
			}
		})
	}
}

// witness: internal/ops/review_readiness.go | if !public { → if public {
func TestReviewSetup_RBWorker_PreservesDeclaredReadiness(t *testing.T) {
	t.Parallel()
	body := "zerops:\n  - setup: worker\n    run:\n      start: worker\n    deploy:\n      temporaryShutdown: true\n      readinessCheck:\n        exec:\n          command: check-worker\n"
	stage, err := ops.ReviewStageSetup(body, "worker", 0, false, false)
	got, path := stage.Yaml, stage.Path
	if err != nil || path != "" || stage.HTTPPort != 0 {
		t.Fatalf("worker setup: path %q, error %v", path, err)
	}
	var doc struct {
		Zerops []struct {
			Deploy struct {
				TemporaryShutdown bool           `yaml:"temporaryShutdown"`
				ReadinessCheck    map[string]any `yaml:"readinessCheck"`
			} `yaml:"deploy"`
		} `yaml:"zerops"`
	}
	if err := yaml.Unmarshal([]byte(got), &doc); err != nil {
		t.Fatal(err)
	}
	check := doc.Zerops[0].Deploy.ReadinessCheck
	exec, _ := check["exec"].(map[string]any)
	if doc.Zerops[0].Deploy.TemporaryShutdown || exec["command"] != "check-worker" || check["httpGet"] != nil {
		t.Fatalf("worker deploy: %+v", doc.Zerops[0].Deploy)
	}
}

// witness: internal/ops/review_readiness.go | check["httpGet"] = map[string]any{"path": path, "port": port} → check["httpGet"] = map[string]any{"path": "/", "port": port}
func TestReviewSetup_RBReadiness_PublicStage_UsesProbePath(t *testing.T) {
	t.Parallel()
	body := "zerops:\n  - setup: base\n    run:\n      healthCheck:\n        httpGet:\n          path: /ready\n  - setup: web\n    extends: base\n    deploy:\n      temporaryShutdown: true\n"
	body = strings.Replace(body, "path: /ready", "path: /ready\n          port: 3000", 1)
	stage, err := ops.ReviewStageSetup(body, "web", 80, true, true)
	got, path := stage.Yaml, stage.Path
	if err != nil || path != "/ready" || stage.HTTPPort != 3000 {
		t.Fatalf("public setup: path %q, error %v", path, err)
	}
	var doc struct {
		Zerops []struct {
			Deploy struct {
				TemporaryShutdown bool `yaml:"temporaryShutdown"`
				ReadinessCheck    struct {
					HTTPGet struct {
						Path string `yaml:"path"`
						Port int    `yaml:"port"`
					} `yaml:"httpGet"`
				} `yaml:"readinessCheck"`
			} `yaml:"deploy"`
		} `yaml:"zerops"`
	}
	if err := yaml.Unmarshal([]byte(got), &doc); err != nil {
		t.Fatal(err)
	}
	check := doc.Zerops[1].Deploy.ReadinessCheck.HTTPGet
	if doc.Zerops[1].Deploy.TemporaryShutdown || check.Path != path || check.Port != 3000 {
		t.Fatalf("public deploy: %+v", doc.Zerops[1].Deploy)
	}
}

// witness: internal/tools/review_build_run.go | b.http || listens, b.dynamic) → b.http, b.dynamic)
// witness: internal/ops/review_readiness.go | if dynamic { → if false {
// witness: internal/tools/review_build_run.go | setup, port.Port, b.http || listens → setup, port.Port*0, b.http || listens
func TestReviewStage_RBListener_PooledListenerNeedsCandidatePort(t *testing.T) {
	t.Parallel()
	const (
		noPort   = "zerops:\n  - setup: app\n    run:\n      start: zsc noop --silent\n"
		withPort = "zerops:\n  - setup: app\n    run:\n      start: node server.js\n      ports:\n        - port: 3000\n          httpSupport: true\n"
		static   = "zerops:\n  - setup: app\n    build:\n      deployFiles: ./\n    run:\n      base: static@1\n"
		listener = `{"version":1,"servers":[{"name":"apppool-1","port":3000,"command":"node server.js","service":"apppool"}]}`
		worker   = `{"version":1,"servers":[{"name":"worker","command":"node worker.js","service":"apppool"}]}`
	)
	metas := []*workflow.ServiceMeta{{
		Hostname: "apppool", DevPool: &workflow.DevPoolRef{},
		HQ:     &workflow.HQRepoRef{AppID: "app", Repo: "code"},
		Stages: []topology.StageRef{{Hostname: "apistage", SetupName: "app"}},
	}}
	pool := reviewPoolForStage(metas, "app", "code", "apistage")
	if pool != "apppool" {
		t.Fatalf("stage pool = %q, want apppool", pool)
	}
	for _, row := range []struct {
		name, yaml, declaration    string
		dynamic, public, wantBuild bool
	}{
		{name: "listening dynamic part without a stage port", yaml: noPort, declaration: listener, dynamic: true},
		{name: "dynamic worker without a listener", yaml: noPort, declaration: worker, dynamic: true, wantBuild: true},
		{name: "dynamic candidate adds the stage port", yaml: withPort, declaration: listener, dynamic: true, wantBuild: true},
		{name: "public static stage uses its platform port", yaml: static, declaration: `{"version":1}`, public: true, wantBuild: true},
	} {
		d := previewTestDeps(t)
		mock := d.client.(*platform.Mock).WithError("BuildAndDeployAppVersion", errors.New("stop after opening the candidate source"))
		client := &previewSubmission{Client: mock}
		d.client = client
		report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
			_, reply := previewAnswerProgress(t, req)
			return reply, nil
		}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
		source := reviewTestSource{yaml: row.yaml, devServers: row.declaration}
		run := previewTestRun(t, d, &report, source)
		binding := previewTestBinding()
		binding.part.Setup, binding.pool, binding.dynamic, binding.http = "app", pool, row.dynamic, row.public
		part, _, err := previewTestPass(t, &run, binding, partUnread)
		if err != nil {
			t.Fatalf("%s: %v", row.name, err)
		}
		if row.wantBuild {
			if client.creates != 1 || part.Outcome == reviewOutcomeFailed {
				t.Errorf("%s: candidate creations %d, part %+v; want one private/candidate-port build", row.name, client.creates, part)
			}
			continue
		}
		if client.creates != 0 || part.Outcome != reviewOutcomeFailed || part.Phase != reviewPhaseBuild {
			t.Errorf("%s: candidate creations %d, part %+v; want a build refusal", row.name, client.creates, part)
		}
		for _, want := range []string{"apppool-1", "3000", "setup app", "run.ports", "real start"} {
			if !strings.Contains(part.Reason, want) {
				t.Errorf("%s: reason %q lacks %q", row.name, part.Reason, want)
			}
		}
	}

	prepared, err := ops.ReviewStageSetup(withPort, "app", 80, true, true)
	rewritten := prepared.Yaml
	if err != nil {
		t.Fatalf("candidate port: %v", err)
	}
	if readiness := ops.ReviewReadinessOf(rewritten, "app"); readiness.Port != 3000 {
		t.Errorf("candidate readiness = %+v, want its own port 3000", readiness)
	}
}

// previewStateFixture is HQ's answer to the Mate's state read; while Down,
// HQ does not answer it.
type previewStateFixture struct {
	Mate *hq.MateFacts `json:"mate"`
	Down bool          `json:"-"`
}

func (s *previewStateFixture) read() hq.MateRead {
	if s.Down {
		return hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}
	}
	return hq.HeardMateRead(*s.Mate)
}

func previewTestState(t *testing.T, builds string) previewStateFixture {
	t.Helper()
	var state previewStateFixture
	if err := json.Unmarshal([]byte(hqtest.PreviewState(builds)), &state); err != nil {
		t.Fatal(err)
	}
	return state
}

func previewTestHQ(t *testing.T, doer checkLogDoer) hq.Client {
	t.Helper()
	hqc, err := hq.Open(doer, hq.Identity{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"})
	if err != nil {
		t.Fatal(err)
	}
	return hqc
}

func previewTestAnswer(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func previewTestRefusal(status int, body string) *http.Response {
	response := previewTestAnswer(body)
	response.StatusCode = status
	return response
}

// previewTestBinding is the part apistage of repo code, as change #7 of
// hqtest's state touches it.
func previewTestBinding() previewBinding {
	main := previewTestMain()
	return previewBinding{part: hq.PreviewPart{Repo: "code", Part: "apistage", Setup: "api", Role: topology.PreviewChanged},
		stage: &main, main: hqtest.PreviewMain}
}

// previewTestVersion is the name of the candidate a run of hqtest's build
// submits for a part the change touches.
var previewTestVersion = ops.AppVersionName(previewCandidateName("build-1", hqtest.PreviewMain, hqtest.PreviewHead))

// previewTestMain is apistage, the part's main's preview.
func previewTestMain() platform.ServiceStack {
	return platform.ServiceStack{ID: "main", Name: "apistage", ProjectID: "project", Status: platform.ReadServiceStatus("ACTIVE"),
		Ports: []platform.Port{{Port: 80, Scheme: "http"}}, ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}}
}

// previewTestPreview is apic7, change #7's preview of apistage; its mark is
// set by previewTestServices.
func previewTestPreview() platform.ServiceStack {
	svc := previewTestMain()
	svc.ID, svc.Name = "preview", "apic7"
	return svc
}

// previewTestMark is the mark of repo code's change number's preview of part.
func previewTestMark(number int, part string) []platform.ServiceEnvVar {
	return []platform.ServiceEnvVar{{Key: topology.PreviewMarkKey, Content: topology.PreviewMark{Number: number, Part: part, Role: topology.PreviewChanged, App: "app"}.Encode()}}
}

// previewTestServices makes the project apistage and services: the one
// with the ID "preview" marked as change #7's preview of apistage.
func previewTestServices(mock *platform.Mock, services ...platform.ServiceStack) *platform.Mock {
	return mock.WithServices(append([]platform.ServiceStack{previewTestMain()}, services...)).
		WithServiceEnv("preview", previewTestMark(7, "apistage"))
}

// previewTestRun runs hqtest's taken build from source.
func previewTestRun(t *testing.T, d devGitDeps, report *previewReport, source ops.DeploySource) previewRun {
	t.Helper()
	build := previewTestState(t, hqtest.Change(t, "state.previewBuild.building")).Mate.PreviewBuilds[0]
	if report != nil && report.waits == nil {
		report.waits = &previewWaits{}
	}
	return previewRun{d: d, work: &previewWork{app: "app", build: build}, trees: map[string]string{}, report: report,
		previewSources: previewSources{app: "app", repos: build.Repos, merged: map[string]ops.DeploySource{"code": source}, plain: source}}
}

// ringAt is a retry clock on the test's own time.
func ringAt(_ context.Context, at time.Time) (<-chan struct{}, error) {
	ring := make(chan struct{}, 1)
	time.AfterFunc(time.Until(at), func() { ring <- struct{}{} })
	return ring, nil
}

func previewTestDeps(t *testing.T) devGitDeps {
	t.Helper()
	client := previewTestServices(platform.NewMock().WithProject(&platform.Project{ID: "project"}), previewTestPreview())
	return devGitDeps{client: client, stateDir: t.TempDir(), rt: runtime.Info{ProjectID: "project", OrgID: "org",
		HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"}}}
}

// previewRetryWaits are the waits between the nine tries of what does not answer.
var previewRetryWaits = []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, time.Minute, time.Minute, time.Minute, time.Minute, time.Minute}

// rung is a retry clock's alarm whose time came.
func rung() <-chan struct{} {
	ready := make(chan struct{}, 1)
	ready <- struct{}{}
	return ready
}

func previewTestWork(state previewStateFixture, build hq.PreviewBuild) *previewWork {
	return &previewWork{app: *state.Mate.AppID, build: build, read: state.read}
}

// witness: internal/tools/review_build.go | build.ID == "" → build.ID == "no-id"
func TestPreviewAdmission_RBAdmission_QueueStartsTheExactBuild(t *testing.T) {
	t.Parallel()
	queued := previewTestState(t, hqtest.Change(t, "state.previewBuild.queued")).Mate.PreviewBuilds[0]
	building := previewTestState(t, hqtest.Change(t, "state.previewBuild.building")).Mate.PreviewBuilds[0]
	for _, tc := range []struct {
		name  string
		build hq.PreviewBuild
		want  previewAction
	}{
		{"described change alone", hq.PreviewBuild{Origin: "accept", State: "queued", Repos: queued.Repos}, previewIgnore},
		{"queued Accept", queued, previewTake},
		{"queued Rebuild", hq.PreviewBuild{ID: queued.ID, Origin: "rebuild", State: "queued", Repos: queued.Repos}, previewTake},
		{"work origin", hq.PreviewBuild{ID: queued.ID, Origin: "work", State: "queued", Repos: queued.Repos}, previewIgnore},
		{"existing take", building, previewResume},
		{"stopped", hq.PreviewBuild{ID: queued.ID, Origin: "accept", State: "stopped", Repos: queued.Repos}, previewIgnore},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := previewAdmission(tc.build); got != tc.want {
				t.Errorf("action = %v, want %v", got, tc.want)
			}
		})
	}
}

// witness: internal/tools/review_build.go | }) || build.Origin != hq.PreviewBuildAccept && build.Origin != hq.PreviewBuildRebuild { → }) {
func TestPreviewBuild_RBAcceptOnly_ABuildOfAnotherOriginIsNeverTaken(t *testing.T) {
	t.Parallel()
	queued := previewTestState(t, hqtest.Change(t, "state.previewBuild.queued")).Mate.PreviewBuilds[0]
	building := previewTestState(t, hqtest.Change(t, "state.previewBuild.building")).Mate.PreviewBuilds[0]
	for _, origin := range []hq.PreviewBuildOrigin{"describe", "check", ""} {
		for _, build := range []hq.PreviewBuild{queued, building} {
			build.Origin = origin
			if got := previewAdmission(build); got != previewIgnore {
				t.Errorf("a %s build of origin %q: action = %v, want it never taken", build.State, origin, got)
			}
		}
	}
}

func readWithoutSnapshot(t *testing.T, req *http.Request, result any) error {
	t.Helper()
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if _, found := fields["snapshot"]; found {
		t.Error("the request includes an environment snapshot")
	}
	return json.Unmarshal(raw, result)
}

// witness: internal/tools/review_build_take.go | repos[i] = hq.BuildRepo{Repo: r.Repo, Head: r.Head, Main: previewMain(read, r.Repo)} → repos[i] = hq.BuildRepo{Repo: r.Repo, Head: r.Main, Main: previewMain(read, r.Repo)}
func TestPreviewTake_RBEmpty_AnEmptySetEndsWithoutASnapshot(t *testing.T) {
	t.Parallel()
	for _, origin := range []string{"accept", "rebuild"} {
		t.Run(origin, func(t *testing.T) {
			t.Parallel()
			state := previewTestState(t, strings.Replace(hqtest.Change(t, "state.previewBuild.queued"), "accept", origin, 1))
			build := state.Mate.PreviewBuilds[0]
			// The change's mutable head is deliberately different from the queued head.
			other := "newer-draft"
			state.Mate.Changes[0].Repos[0].Head = &other
			var calls int
			client := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				calls++
				var take hq.PreviewBuildTake
				if err := readWithoutSnapshot(t, req, &take); err != nil {
					return nil, err
				}
				if req.Method != http.MethodPost || req.URL.Path != "/api/mate/preview-builds/build-1/take" || !slices.Equal(take.Repos, []hq.BuildRepo{{Repo: "code", Head: hqtest.PreviewHead, Main: hqtest.PreviewMain}}) || take.Parts == nil || len(take.Parts) > 0 {
					t.Errorf("Take = %s %s %+v", req.Method, req.URL.Path, take)
				}
				return previewTestAnswer(recordedReceipt(t, "take.passed")), nil
			})
			d := previewTestDeps(t)
			err := executePreviewBuild(t.Context(), d, client, previewTestWork(state, build), previewPrepared{at: previewMainsAt(t, state)})
			if err != nil || calls != 1 {
				t.Fatalf("empty Take made %d calls: %v", calls, err)
			}
		})
	}
}

// witness: internal/tools/review_build_take.go | 				return none, errPreviewPrepareAgain → 				return hq.PreviewBuildReceipt{State: current.State, TakeID: current.TakeID}, nil
// witness: internal/tools/review_build_take.go | return hqWaitsForMateUpdate(err) || previewTakeRefusal(err) → return previewTakeRefusal(err)
// witness: internal/tools/review_build_take.go | && !hqWaitsForMateUpdate(sent): → :
// witness: internal/tools/review_build_take.go | return none, fmt.Errorf("%w: %w", errPreviewPrepareAgain, sent) → return none, sent
// witness: internal/tools/review_build_take.go | case platform.ClassOf(sent) == platform.ClassRefused && !hqWaitsForMateUpdate(sent): → case false:
// witness: internal/tools/review_build_take.go | delay := hqRetryDelay(w.waits.take) → delay := cmp.Or(reviewRetryDelay(w.waits.take), 24*time.Hour)
// witness: internal/tools/review_build_take.go | read, err = work.readQueue(ctx) → read = work.read()
func TestPreviewTake_RBReceipt_AnUnansweredTakeUsesHQsState(t *testing.T) {
	t.Parallel()
	const saysSpent = "Preview build build-1: HQ recorded none of 9 Takes, so zcp sends it every minute until HQ does: hq unavailable: hq /api/mate/preview-builds/build-1/take: no answer: unexpected EOF"
	const saysUnsent = "Preview build build-1: HQ recorded none of 9 Takes, so zcp sends it every minute until HQ does: hq unavailable: unavailable"
	for _, tc := range []struct {
		// takes is how each send of the Take comes back, the later ones answered.
		takes   []outsideEnd
		refusal string
		// opens is when the Mate's link opens again, 0 for never.
		opens time.Duration
		want  string
		says  string
	}{
		{[]outsideEnd{endWritten}, takenOtherSetup, 0, "failed after 0s, sent 1, copies stay", prepareAgain},
		{[]outsideEnd{endWritten}, "", 0, "passed after 1m1s, sent 1, copies stay", prepareAgain},
		{[]outsideEnd{endUnwritten, endAnswered}, "", 0, "passed after 1m11s, sent 2, copies end", saysEnded},
		{[]outsideEnd{endUnwritten, endWritten}, "", 0, "passed after 1m11s, sent 2, copies stay", prepareAgain},
		{[]outsideEnd{endUnwritten, endZCP}, "", 0, "passed after 1m11s, sent 2, copies stay", ""},
		{[]outsideEnd{endUnwritten, endUnwritten}, "", 0, "passed after 1m31s, sent 3, copies end", saysEnded},
		{slices.Repeat([]outsideEnd{endUnwritten}, 12), "", 0, "passed after 11m11s, sent 13, copies end", saysSpent + "\n" + saysEnded},
		{slices.Repeat([]outsideEnd{endUnwritten}, 1000), "", 0, "unavailable not_taken after 2h0m0s, sent 122, copies stay", saysSpent},
		{[]outsideEnd{endUnwritten}, "", 5 * time.Second, "passed after 1m11s, sent 2, copies end", saysEnded},
		{slices.Repeat([]outsideEnd{endRefused}, 12), "unavailable", 0, "passed after 11m11s, sent 13, copies end", saysUnsent + "\n" + saysEnded},
		{[]outsideEnd{endRefused}, reasonMateNeedsUpdate, 0, "passed after 1m11s, sent 2, copies end", saysEnded},
		{[]outsideEnd{endUnwritten, endRefused}, reasonMateNeedsUpdate, 0, "passed after 1m31s, sent 3, copies end", saysEnded},
		{[]outsideEnd{endUnwritten, endRefused}, "unavailable", 0, "passed after 1m31s, sent 3, copies end", saysEnded},
		{[]outsideEnd{endUnwritten, endRefused}, "build_taken", 0, "passed after 1m11s, sent 2, copies stay", prepareAgain},
		{[]outsideEnd{endUnwritten, endRefused}, takenUnread, 0, "passed after 1m41s, sent 2, copies stay", prepareAgain},
		{[]outsideEnd{endUnwritten, endRefused}, takenBefore, 0, "passed after 1m11s, sent 2, copies stay", prepareAgain},
		{[]outsideEnd{endUnwritten, endRefused}, "build_ended", 0, "stopped after 10s, sent 2, copies stay", ""},
		{[]outsideEnd{endUnwritten, endRefused}, "main_moved", 0, "passed after 1m11s, sent 3, copies end", prepareAgain + ": hq refused: 409 conflict (main_moved)\n" + saysEnded},
		{[]outsideEnd{endUnwritten, endRefused}, "mate_gone", 0, "void mate_gone after 10s, sent 2, copies stay", saysTake + "(mate_gone)"},
		{[]outsideEnd{endUnwritten, endRefused}, "revision_moved", 0, "void revision_moved after 10s, sent 2, copies stay", saysTake + "(revision_moved)"},
		{[]outsideEnd{endUnwritten, endRefused}, "build_not_found", 0, "unavailable not_taken after 2h0m0s, sent 2, copies stay",
			"Preview build build-1: HQ refused the Take sent again, so the build waits until HQ's state shows it taken or ended: hq refused: 404 build_not_found"},
		{[]outsideEnd{endUnwritten, endRefused}, "build_not_found", time.Hour, "unavailable not_taken after 2h0m0s, sent 2, copies stay",
			"Preview build build-1: HQ refused the Take sent again, so the build waits until HQ's state shows it taken or ended: hq refused: 404 build_not_found"},
	} {
		t.Run(strings.TrimSpace(fmt.Sprint(tc.takes, tc.refusal, tc.opens)), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				if got, says := previewOutside(t, "take", tc.refusal, tc.opens, tc.takes...); got != tc.want || says != tc.says {
					t.Errorf("the build %s\nsaying %q\nwant %s\nsaying %q", got, says, tc.want, tc.says)
				}
			})
		})
	}
}

// witness: internal/tools/review_build_take.go | previewQueuedMains(latest, work.build, at) → previewQueuedMains(latest, work.build, nil)
// witness: internal/tools/review_build_take.go | previewTakeRefusal(err) == takeMainMoved → previewTakeRefusal(err) == takeBuildTaken
func TestPreviewTake_RBTakeRetry_PreWriteFailureRetriesWithCurrentMain(t *testing.T) {
	t.Parallel()
	const newMain = "cccccccccccccccccccccccccccccccccccccccc"
	for _, tc := range []struct {
		name, body, nextMain string
		status, failedWrites int
		transport            error
		wantErr              bool
	}{
		{name: "HQ unavailable", status: 503, body: hqUnavailableBody, failedWrites: 1},
		{name: "connection refused", transport: syscall.ECONNREFUSED, failedWrites: 1},
		{name: "caller moved after a lost answer", transport: io.ErrUnexpectedEOF, nextMain: newMain, failedWrites: 1, wantErr: true},
		{name: "main moved, not yet read", status: 409, body: hqtest.Change(t, "take.main-moved"), failedWrites: 1},
		{name: "main moved", status: 409, body: hqtest.Change(t, "take.main-moved"), nextMain: newMain, failedWrites: 1, wantErr: true},
		{name: "already taken", status: 409, body: hqtest.Change(t, "take.build-taken"), failedWrites: 1, wantErr: true},
		{name: "HQ unavailable for ten minutes", status: 503, body: hqUnavailableBody, failedWrites: 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				state := previewTestState(t, hqtest.Change(t, "state.previewBuild.queued"))
				callerMain := strings.Repeat("d", 40)
				state.Mate.Repos = append(state.Mate.Repos, hq.MateRepo{Name: "web", MainHead: &callerMain})
				build := state.Mate.PreviewBuilds[0]
				work := previewTestWork(state, build)
				var mains []string
				client := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
					var take hq.PreviewBuildTake
					if err := json.NewDecoder(req.Body).Decode(&take); err != nil {
						return nil, err
					}
					if req.URL.Path != "/api/mate/preview-builds/build-1/take" || len(take.Repos) != 1 || take.Repos[0].Head != build.Repos[0].Head {
						t.Errorf("request changed build identity: %s, %+v", req.URL.Path, take)
					}
					mains = append(mains, take.Repos[0].Main)
					if len(mains) > tc.failedWrites {
						return previewTestAnswer(hqtest.Change(t, "take.building")), nil
					}
					if tc.transport == io.ErrUnexpectedEOF {
						state.Mate.Repos[1].MainHead = &tc.nextMain
					} else if tc.nextMain != "" {
						state.Mate.Repos[0].MainHead = &tc.nextMain
					}
					if tc.transport != nil {
						return nil, tc.transport
					}
					return previewTestRefusal(tc.status, tc.body), nil
				})
				start := time.Now()
				var waits []time.Duration
				work.waits.retryAt = func(_ context.Context, at time.Time) (<-chan struct{}, error) {
					waits = append(waits, at.Sub(start))
					return rung(), nil
				}
				take := hq.PreviewBuildTake{Parts: []hq.PreviewTakePart{{PreviewPart: previewTestBinding().part}}}
				take.Parts = append(take.Parts, hq.PreviewTakePart{PreviewPart: hq.PreviewPart{Repo: "web", Part: "webstage", Role: topology.PreviewCaller, Setup: "web", Calls: []string{"apistage"}}, Main: callerMain})
				receipt, err := previewTakeReceipt(t.Context(), client, work, &take, previewMainsAt(t, state))
				if (err != nil) != tc.wantErr || !tc.wantErr && receipt.TakeID != "take-1" {
					t.Fatalf("Take = %+v, %v", receipt, err)
				}
				wantWaits, wantTakes := []time.Duration{10 * time.Second}, 2
				if tc.transport == io.ErrUnexpectedEOF {
					wantTakes = 1
					if !errors.Is(err, errPreviewPrepareAgain) {
						t.Fatalf("moved caller after a lost answer: %v, want fresh preparation", err)
					}
				}
				switch tc.body {
				case hqtest.Change(t, "take.build-taken"):
					wantWaits, wantTakes = nil, 1
				case hqtest.Change(t, "take.main-moved"):
					if errors.Is(err, errPreviewMainsMoved) != (tc.nextMain != "") {
						t.Fatalf("Take = %v, want a moved main to start the build anew", err)
					}
					if tc.nextMain != "" {
						wantTakes = 1
					}
				}
				for len(wantWaits) > 0 && len(wantWaits) < tc.failedWrites {
					wantWaits = append(wantWaits, previewRetryWaits[min(len(wantWaits), len(previewRetryWaits)-1)])
					wantTakes++
				}
				if !slices.Equal(waits, wantWaits) || len(mains) != wantTakes {
					t.Fatalf("retry times %v, take mains %v, want times %v and %d takes", waits, mains, wantWaits, wantTakes)
				}
				for i, main := range mains {
					if main != hqtest.PreviewMain {
						t.Errorf("Take %d main = %s, want %s, which its part set was chosen on", i, main, hqtest.PreviewMain)
					}
				}
			})
		})
	}
}

// witness: internal/tools/review_build.go | previewPhaseOrder(step.Phase) != previewPhaseOrder(previous.Phase)+1 → previewPhaseOrder(step.Phase) == previewPhaseOrder(previous.Phase)+1
func TestPreviewReport_RBProgress_OnlyLaterStepsAdvance(t *testing.T) {
	t.Parallel()
	last := hq.PreviewBuildProgress{TakeID: "take-1"}
	for _, tc := range []struct {
		part, phase, state string
		sequence           int
	}{
		{"api", "build", "started", 1},
		{"api", "build", "started", 0},
		{"api", "deploy", "started", 0},
		{"api", "build", "passed", 2},
		{"api", "health", "started", 0},
		{"api", "deploy", "started", 3},
		{"api", "build", "passed", 0},
		{"api", "deploy", "passed", 4},
		{"api", "build", "started", 0},
		{"api", "health", "started", 5},
		{"web", "health", "started", 6},
		{"api", "health", "passed", 7},
		{"api", "health", "failed", 0},
		{"web", "health", "failed", 8},
	} {
		step := hq.PreviewBuildStep{Part: tc.part, Phase: tc.phase, State: tc.state}
		next := previewNextReport(last, previewObservation{step: step})
		if (next == nil) != (tc.sequence == 0) {
			t.Fatalf("step %+v after %+v gave %+v", step, last, next)
		}
		if next != nil {
			if next.Sequence != tc.sequence || next.Wait != "" || !slices.Contains(next.Steps, step) || next.TakeID != last.TakeID {
				t.Fatalf("step %+v gave %+v, want sequence %d", step, next, tc.sequence)
			}
			last = *next
		}
	}
	if len(last.Steps) != 4 || slices.ContainsFunc(last.Steps, func(s hq.PreviewBuildStep) bool { return s.State == "started" }) {
		t.Errorf("terminal steps = %+v", last.Steps)
	}
}

// witness: internal/tools/review_build.go | next.Wait = previewWaitUnavailable → next.Wait = ""
// witness: internal/tools/review_build_run.go | delay = min(hqRetryDelay(w.stage), w.silentUntil.Sub(now)) → delay = min(reviewRetryDelay(w.stage), w.silentUntil.Sub(now))
// witness: internal/tools/review_build_run.go | if w.silentUntil.IsZero() { → if w.silentUntil.IsZero() || p.last.Wait == "" {
// witness: internal/tools/review_build.go | if last.Wait != "" && index >= 0 && step == previous → if false && step == previous
func TestReviewRetry_RBRetry_Unavailable_IsBounded(t *testing.T) {
	t.Parallel()
	for _, end := range []string{"answers", "last answer", "stopped", "silent"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				start := time.Now()
				kept := previewMarks{}
				var delays []time.Duration
				run, stage := previewRequestRun(t, kept, func(req *http.Request) (*http.Response, error) {
					sent, reply := kept.answer(t, req)
					if sent.Wait != "" {
						at, err := time.Parse(time.RFC3339Nano, sent.RetryAt)
						if err != nil || sent.Wait != "unavailable" || sent.Steps == nil || !at.After(time.Now()) || at.After(start.Add(time.Hour)) {
							t.Fatalf("invalid wait %+v at %s", sent, time.Since(start))
						}
						delays = append(delays, time.Until(at))
					}
					return reply, nil
				})
				run.report.waits.retryAt = ringAt
				stage.WithError("ListServicesDirect", io.ErrUnexpectedEOF)
				switch end {
				case "answers":
					time.AfterFunc(7*time.Minute, func() { stage.WithError("ListServicesDirect", nil) })
				case "last answer":
					time.AfterFunc(time.Hour-time.Second, func() { stage.WithError("ListServicesDirect", nil) })
				case "stopped":
					time.AfterFunc(15*time.Second, cancel)
				case "silent":
					time.AfterFunc(5*time.Minute, func() { stage.WithError("ListServicesDirect", nil) })
					stage.WithError("UploadAppVersion", io.ErrUnexpectedEOF)
				}
				binding := previewTestBinding()
				result := hq.PreviewBuildFinish{TakeID: "take-1", Repos: previewFinishRepos(run.work.build), Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part}}}
				err := run.run(ctx, []previewBinding{binding}, &result)
				if end == "stopped" {
					if !errors.Is(err, context.Canceled) || time.Since(start) != 15*time.Second || len(stage.asks) != 0 {
						t.Fatalf("Stop at %s: %v, asks %v", time.Since(start), err, stage.asks)
					}
					return
				}
				want, elapsed := hq.PreviewBuildPassed, time.Hour
				if end == "answers" {
					elapsed = 430 * time.Second
				}
				if end == "silent" {
					want = hq.PreviewBuildUnavailable
				}
				if err != nil || result.Outcome != want || time.Since(start) != elapsed || len(delays) < 9 {
					t.Fatalf("after %v: %+v, %v at %s", delays, result, err, time.Since(start))
				}
				for i, delay := range delays {
					wantDelay := previewRetryWaits[min(i, 7)]
					if i == 61 {
						wantDelay = 50 * time.Second
					}
					if delay != wantDelay {
						t.Fatalf("delays %v", delays)
					}
				}
			})
		})
	}
	last := hq.PreviewBuildProgress{TakeID: "take-1", Wait: "unavailable", RetryAt: "2026-11-28T12:00:10Z", Steps: []hq.PreviewBuildStep{{Part: "apistage", Phase: "build", State: "started"}}}
	again := previewNextReport(last, previewObservation{step: last.Steps[0]})
	if again == nil || again.Wait != "" || again.RetryAt != "" || !slices.Equal(again.Steps, last.Steps) {
		t.Errorf("the part goes on after the wait and the report is %+v", again)
	}
}

// witness: internal/tools/review_build.go | case reviewOutcomeFailed: → case "invalid-failure":
func TestPreviewOutcome_RBOutcome_AnUnhealthyPartFailsTheBuild(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ api, worker, outcome string }{
		{"ok", "ok", "passed"},
		{"failed", "ok", "failed"},
		{"ok", "failed", "failed"},
		{"unavailable", "failed", "failed"},
		{"ok", "unavailable", "unavailable"},
		{"not_run", "ok", "unavailable"},
	} {
		parts := []hq.PreviewBuildPart{
			{PreviewPart: hq.PreviewPart{Part: "api"}, Outcome: tc.api, Phase: "health"},
			{PreviewPart: hq.PreviewPart{Part: "worker"}, Outcome: tc.worker, Phase: "health"},
		}
		if got := previewOutcome(parts); string(got) != tc.outcome {
			t.Errorf("%+v = %s, want %s", parts, got, tc.outcome)
		}
	}
}

// witness: internal/tools/review_build_take.go | buildID + "\x00" + main → main + "\x00" + main
// witness: internal/tools/review_build_take.go | []byte(buildID + "\x00" + main + "\x00" + head) → []byte(buildID + "\x00" + main + "\x00" + main)
func TestReviewCandidate_RBCandidate_MainAndHead_IdentifyTheSource(t *testing.T) {
	t.Parallel()
	a := previewCandidateName("build-1", "main-one", "feature")
	for _, tc := range []struct {
		id, main, head string
		same           bool
	}{
		{"build-1", "main-one", "feature", true},
		{"build-1", "main-two", "feature", false},
		{"build-1", "main-one", "another", false},
		{"build-2", "main-one", "feature", false},
	} {
		got := previewCandidateName(tc.id, tc.main, tc.head)
		if (got == a) != tc.same || len(got) > 40 || topology.AppVersionCommit(ops.AppVersionName(got)) != "" {
			t.Errorf("candidate for %+v = %s", tc, got)
		}
	}
}

// previewTestPass runs one pass of one part that starts in state.
func previewTestPass(t *testing.T, run *previewRun, binding previewBinding, state previewPartState) (hq.PreviewBuildPart, previewPartState, error) {
	t.Helper()
	parts := []previewPart{{binding: binding, state: state, result: &hq.PreviewBuildPart{PreviewPart: binding.part}}}
	err := run.pass(t.Context(), parts)
	return *parts[0].result, parts[0].state, err
}

// previewStopping is a project whose preview reads as the stop it ran left it.
type previewStopping struct {
	*previewProject
	status string
	// read: the run read the project's processes; status shows from then on.
	read *atomic.Bool
	// stopping counts down the reads that still say STOPPING before status.
	stopping *atomic.Int32
}

func (p previewStopping) GetProjectProcessesDirect(ctx context.Context, projectID string) ([]platform.Process, error) {
	p.read.Store(true)
	return p.previewProject.GetProjectProcessesDirect(ctx, projectID)
}

func (p previewStopping) GetService(ctx context.Context, id string) (*platform.ServiceStack, error) {
	svc, err := p.previewProject.GetService(ctx, id)
	if err != nil || svc == nil || !p.read.Load() {
		return svc, err
	}
	out := *svc
	out.Status = platform.ReadServiceStatus(p.status)
	if p.stopping.Add(-1) >= 0 {
		out.Status = platform.ReadServiceStatus("STOPPING")
	}
	return &out, nil
}

// witness: internal/tools/review_build_run.go | for i := len(ops) - 1; i >= 0; i-- { → for i := 0; i < len(ops); i++ {
// witness: internal/tools/review_build_run.go | part.svc.Status = svc.Status → _ = svc.Status
// witness: internal/tools/review_build_run.go | svc, err := stopEnded(ctx, r.d.client, part.svc.ID) → svc, err := r.d.client.GetService(ctx, part.svc.ID)
// witness: internal/tools/review_build_run.go | return r.processBound(ctx, part, "the preview service's earlier process", bound), nil → return part.wait(submitUnasked, bound.Error()), nil
func TestPreviewPass_RBSettle_ASubmitWaitsOutThePreviewsStop(t *testing.T) {
	t.Parallel()
	process := func(id, action, status string, ago time.Duration) platform.Process {
		return platform.Process{ID: id, ActionName: action, Status: status, Created: time.Now().Add(-ago).Format(time.RFC3339Nano)}
	}
	for _, tc := range []struct {
		name     string
		live     []platform.Process // as the project lists them, newest first
		answered []platform.Process // as Zerops answers each
		stopping int32              // reads of the service still STOPPING after them
		want     []string
		state    previewPartState
		reason   string
	}{
		{"a stop that ended", []platform.Process{process("stop-1", "stack.stop", platform.ProcessStatusRunning, time.Minute)},
			[]platform.Process{process("stop-1", "stack.stop", platform.ProcessStatusFinished, time.Minute)}, 0,
			[]string{"start preview", "submit preview"}, partSubmitted, ""},
		{"a stop whose service still reads STOPPING", nil, nil, 1, []string{"start preview", "submit preview"}, partSubmitted, ""},
		{"a stop that ended before the read", nil, nil, 0, []string{"start preview", "submit preview"}, partSubmitted, ""},
		{"a stop queued behind a stuck build", []platform.Process{process("stop-1", "stack.stop", platform.ProcessStatusPending, 90*time.Minute), process("build-0", "stack.build", platform.ProcessStatusRunning, 2*time.Hour)},
			[]platform.Process{process("stop-1", "stack.stop", platform.ProcessStatusPending, 90*time.Minute), process("build-0", "stack.build", platform.ProcessStatusRunning, 2*time.Hour)}, 0,
			nil, partFailed, "the preview service's earlier process: Zerops process build-0 (stack.build) was still running "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			preview := previewTestPreview()
			preview.Status = platform.ReadServiceStatus("ACTIVE")
			live := slices.Clone(tc.live)
			for i := range live {
				live[i].ServiceStacks = []platform.ServiceStackRef{{ID: preview.ID}}
			}
			mock := previewTestServices(d.client.(*platform.Mock), preview).WithProjectProcesses(live).
				WithError("BuildAndDeployAppVersion", errors.New("the build is not this case's"))
			for i := range tc.answered {
				mock.WithProcess(&tc.answered[i])
			}
			project := &previewProject{Mock: mock}
			stopping := &atomic.Int32{}
			stopping.Store(tc.stopping)
			d.client = previewStopping{previewProject: project, status: "STOPPED", read: &atomic.Bool{}, stopping: stopping}
			report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				_, reply := previewAnswerProgress(t, req)
				return reply, nil
			}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
			run := previewTestRun(t, d, &report, reviewTestSource{yaml: "zerops: [{setup: api}]"})
			part, state, err := previewTestPass(t, &run, previewTestBinding(), partUnread)
			if err != nil {
				t.Fatal(err)
			}
			if got := project.seen(); !slices.Equal(got, tc.want) {
				t.Errorf("the preview saw %q, want %q", got, tc.want)
			}
			if state != tc.state || !strings.HasPrefix(part.Reason, tc.reason) {
				t.Errorf("the part is %v with %q", state, part.Reason)
			}
		})
	}
}

// witness: internal/tools/review_build.go | case state == partUnread && seen == seenMissing: → case state == partUnread && seen == seenAbsent:
// witness: internal/tools/review_build.go | case state == partToCreate && seen == importRefused: → case state == partToCreate && seen == importUnasked:
func TestPreviewPart_RBPart_ChangesOnlyByItsRows(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		states []previewPartState
		seen   previewSeen
		next   previewPartState
	}{
		{[]previewPartState{partUnread}, seenNothing, partUnread},
		{[]previewPartState{partUnread}, seenInactive, partUnread},
		{[]previewPartState{partSubmitted, partBuilding}, seenNothing, partSubmitted},
		{[]previewPartState{partSubmitted, partBuilding}, seenInactive, partSubmitted},
		{[]previewPartState{partUnread}, seenAbsent, partToSubmit},
		{[]previewPartState{partSubmitted}, seenAbsent, partToSubmit},
		{[]previewPartState{partUnread, partSubmitted}, seenUploading, partToSubmit},
		{[]previewPartState{partUnread, partSubmitted, partToSubmit}, namingRefused, partUnavailable},
		{[]previewPartState{partToSubmit}, seenActive, partProbing},
		{[]previewPartState{partToSubmit}, seenFailed, partFailed},
		{[]previewPartState{partToSubmit}, seenLive, partBuilding},
		{[]previewPartState{partUnread, partSubmitted}, seenLive, partBuilding},
		{[]previewPartState{partUnread, partSubmitted, partBuilding}, seenActive, partProbing},
		{[]previewPartState{partUnread, partSubmitted, partBuilding}, seenFailed, partFailed},
		{[]previewPartState{partUnread}, seenUnbuilt, partToSubmit},
		{[]previewPartState{partSubmitted, partBuilding}, seenUnbuilt, partUnread},
		{[]previewPartState{partToSubmit}, submitAccepted, partBuilding},
		{[]previewPartState{partToSubmit}, submitLost, partSubmitted},
		{[]previewPartState{partToSubmit}, submitRefused, partFailed},
		{[]previewPartState{partToSubmit}, submitUnasked, partUnread},
		{[]previewPartState{partProbing}, probeHealthy, partPassed},
		{[]previewPartState{partProbing}, probeUnhealthy, partFailed},
		{[]previewPartState{partProbing}, probeUnverified, partSubmitted},
		{[]previewPartState{partUnread}, seenMissing, partToCreate},
		{[]previewPartState{partToCreate}, importAsked, partUnread},
		{[]previewPartState{partToCreate}, importUnasked, partUnread},
		{[]previewPartState{partToCreate}, importRefused, partFailed},
		{[]previewPartState{partPassed}, seenFailed, partPassed},
		{[]previewPartState{partFailed}, seenActive, partFailed},
		{[]previewPartState{partUnread, partToSubmit, partSubmitted, partBuilding}, seenStuck, partFailed},
	} {
		for _, state := range row.states {
			if next := nextPart(state, row.seen); next != row.next {
				t.Errorf("state %d seeing %d = %d, want %d", state, row.seen, next, row.next)
			}
		}
	}
}

// witness: internal/tools/review_build_run.go | r.advance(ctx, part, seen); err != nil { → r.advance(ctx, part, seen); err != nil || r.follow(ctx, parts[i:i+1]) != nil {
// witness: internal/tools/review_build_run.go | if created { → if false {
func TestPreviewPass_RBSubmitSet_ReadyPartsBuildTogether(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d := previewTestDeps(t)
		project := &previewProject{Mock: d.client.(*platform.Mock), ended: make(map[string]chan struct{})}
		d.client = project
		names := []string{"api", "web", "worker"}
		previews := []string{"preview", "id-webc7", "id-workerc7"}
		mains := []platform.ServiceStack{previewTestMain()}
		parts := make([]previewPart, len(names))
		versions := make([]platform.AppVersionEvent, len(names))
		for i, name := range names {
			main := previewTestMain()
			if i > 0 {
				main.ID, main.Name = name+"-main", name+"stage"
				mains = append(mains, main)
			}
			binding := previewBinding{part: hq.PreviewPart{Repo: "code", Part: main.Name, Setup: name, Role: topology.PreviewChanged}, stage: &main, main: hqtest.PreviewMain}
			parts[i] = previewPart{binding: binding, result: &hq.PreviewBuildPart{PreviewPart: binding.part}}
			version := platform.AppVersionEvent{ID: "av-" + previews[i] + "-" + previewTestVersion, Name: previewTestVersion, ServiceStackID: previews[i]}
			versions[i] = version
			project.ended["build-"+version.ID] = make(chan struct{})
		}
		// The change has its preview of api; web and worker have none yet.
		previewTestServices(project.Mock, append(mains[1:], previewTestPreview())...).WithAppVersionEvents(versions)
		for _, preview := range previews { // the direct lists hold none of the versions before their builds
			project.WithServiceAppVersions(preview, nil)
		}
		kept := previewMarks{}
		hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
			_, reply := kept.answer(t, req)
			return reply, nil
		})
		report := previewReport{hq: hqc, buildID: "build-1", waits: &previewWaits{}, last: hq.PreviewBuildProgress{TakeID: "take-1"}}
		run := previewTestRun(t, d, &report, reviewTestSource{yaml: "zerops: [{setup: api}, {setup: web}, {setup: worker}]"})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		finished := make(chan error, 1)
		go func() { finished <- run.pass(ctx, parts) }()

		synctest.Wait()
		for _, version := range versions {
			process, err := project.Mock.GetProcess(ctx, "build-"+version.ID)
			if err != nil || process.Status != platform.ProcessStatusPending {
				t.Fatalf("before any build ends, %s must have a pending build, got %v (%v)", version.ServiceStackID, process, err)
			}
		}
		events := project.seen()
		if want := []string{"import webc7", "import workerc7"}; len(events) < 2 || !slices.Equal(events[:2], want) || slices.Contains(events[2:], want[0]) || slices.Contains(events[2:], want[1]) {
			t.Fatalf("the pass did %q, want every missing preview created before any part is submitted", events)
		}

		end := func(i int, status, processStatus string) {
			version := versions[i]
			version.Status = platform.ReadVersionStatus(status)
			id := "build-" + version.ID
			project.WithServiceAppVersions(version.ServiceStackID, []platform.AppVersionEvent{version}).
				WithProcess(&platform.Process{ID: id, Status: processStatus})
			close(project.ended[id])
		}
		project.serve(t.Context(), versions[1].ServiceStackID, versions[1].ID)
		project.serve(t.Context(), versions[2].ServiceStackID, versions[2].ID)
		for i := 1; i < len(versions); i++ {
			end(i, platform.AppVersionStatusActive.String(), platform.ProcessStatusFinished)
		}
		synctest.Wait()
		if parts[1].result.Outcome != previewOK || parts[2].result.Outcome != previewOK || parts[0].settled() {
			t.Fatalf("web and worker must pass while api is still pending, got api=%q web=%q worker=%q",
				parts[0].result.Outcome, parts[1].result.Outcome, parts[2].result.Outcome)
		}
		end(0, platform.BuildStatusBuildFailed.String(), platform.ProcessStatusFailed)
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
		if result := parts[0].result; result.Outcome != reviewOutcomeFailed || result.Phase != reviewPhaseBuild {
			t.Fatalf("api must fail in build after web and worker pass, got %+v", result)
		}
	})
}

// previewProject is a project that adds each service an import names, with
// its variables, as an import leaves it (READY_TO_DEPLOY), and whose starts
// and builds end when the test says. It records what was imported, started
// and submitted, in order.
type previewProject struct {
	*platform.Mock
	// ended holds a build process's answer until its channel closes.
	ended map[string]chan struct{}
	// lost loses the answer of every import after Zerops made its service,
	// which the project lists only once revealed.
	lost     bool
	withheld []platform.ServiceStack
	// refuse is Zerops's refusal of every import.
	refuse  error
	imports []previewImport
	// deleted are the IDs of the services deleted.
	deleted []string
	mu      sync.Mutex
	events  []string
}

// previewImport is one service an import asked for.
type previewImport struct {
	Hostname              string                      `yaml:"hostname"`
	Type                  string                      `yaml:"type"`
	MinContainers         int                         `yaml:"minContainers"`
	MaxContainers         int                         `yaml:"maxContainers"`
	EnableSubdomainAccess bool                        `yaml:"enableSubdomainAccess"`
	EnvVariables          map[string]string           `yaml:"envVariables"`
	Vault                 map[string]previewVaultItem `yaml:"vault"`
}

// previewVaultItem is one vault value an import asked for.
type previewVaultItem struct {
	Value     string `yaml:"value"`
	Sensitive bool   `yaml:"sensitive"`
}

// reveal lists the services whose import answers were lost.
func (p *previewProject) reveal() {
	services, _ := p.ListServicesDirect(context.Background(), "project")
	p.WithServices(append(slices.Clone(services), p.withheld...))
	p.withheld = nil
}

func (p *previewProject) record(event string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, event)
}

func (p *previewProject) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.events)
}

// update rewrites the service with id in the project's list.
func (p *previewProject) update(ctx context.Context, id string, change func(*platform.ServiceStack)) {
	services, _ := p.ListServicesDirect(ctx, "project")
	services = slices.Clone(services)
	for i := range services {
		if services[i].ID == id {
			change(&services[i])
		}
	}
	p.WithServices(services)
}

// serve makes version the active one of the service with id.
func (p *previewProject) serve(ctx context.Context, id, version string) {
	p.update(ctx, id, func(svc *platform.ServiceStack) {
		svc.Status, svc.ActiveAppVersion = platform.ReadServiceStatus("ACTIVE"), &platform.ActiveAppVersionDigest{ID: version}
	})
}

func (p *previewProject) ImportServices(ctx context.Context, projectID, content string) (*platform.ImportResult, error) {
	var doc struct {
		Services []previewImport `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		return nil, fmt.Errorf("read the import: %w", err)
	}
	p.imports = append(p.imports, doc.Services...)
	if p.refuse != nil {
		return nil, p.refuse
	}
	services, _ := p.ListServicesDirect(ctx, projectID)
	services = slices.Clone(services)
	result := &platform.ImportResult{ProjectID: projectID}
	for _, svc := range doc.Services {
		p.record("import " + svc.Hostname)
		id := "id-" + svc.Hostname
		result.ServiceStacks = append(result.ServiceStacks, platform.ImportedServiceStack{ID: id, Name: svc.Hostname})
		made := platform.ServiceStack{ID: id, Name: svc.Hostname, ProjectID: projectID,
			Status: platform.ReadServiceStatus("READY_TO_DEPLOY"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: svc.Type}}
		if p.lost {
			p.withheld = append(p.withheld, made)
		} else {
			services = append(services, made)
		}
		var vars []platform.ServiceEnvVar
		for key, value := range svc.EnvVariables {
			vars = append(vars, platform.ServiceEnvVar{Key: key, Content: value})
		}
		p.WithServiceEnv(id, vars)
	}
	p.WithServices(services)
	if p.lost {
		return nil, platform.NewPlatformError(platform.ErrZeropsWriteUncertain, "Zerops did not answer the import", "")
	}
	return result, nil
}

func (p *previewProject) StartService(ctx context.Context, id string) (*platform.Process, error) {
	p.record("start " + id)
	p.update(ctx, id, func(svc *platform.ServiceStack) { svc.Status = platform.ReadServiceStatus("ACTIVE") })
	process := &platform.Process{ID: "start-" + id, ActionName: "start", Status: platform.ProcessStatusFinished}
	p.WithProcess(process)
	return process, nil
}

func (p *previewProject) CreateAppVersion(ctx context.Context, id, name string) (string, error) {
	p.record("submit " + id)
	return p.Mock.CreateAppVersion(ctx, id, name)
}

func (p *previewProject) BuildAndDeployAppVersion(ctx context.Context, id, yaml, setup string) (*platform.Process, error) {
	process, err := p.Mock.BuildAndDeployAppVersion(ctx, id, yaml, setup)
	if err != nil {
		return nil, fmt.Errorf("submit the build: %w", err)
	}
	p.WithProcess(process)
	return process, nil
}

func (p *previewProject) GetProcess(ctx context.Context, id string) (*platform.Process, error) {
	if ended, held := p.ended[id]; held {
		select {
		case <-ended:
		case <-ctx.Done():
			return nil, fmt.Errorf("wait on the build: %w", ctx.Err())
		}
	}
	return p.Mock.GetProcess(ctx, id)
}

func (p *previewProject) DeleteService(ctx context.Context, id string) (*platform.Process, error) {
	p.mu.Lock()
	p.deleted = append(p.deleted, id)
	p.mu.Unlock()
	return p.Mock.DeleteService(ctx, id)
}

type reviewTestSource struct {
	yaml       string
	devServers string
	pageFile   string
	err        error
	repository string // app/code when empty
	commit     string // any when empty
}

const reviewTestTree = "cccccccccccccccccccccccccccccccccccccccc"

func (s reviewTestSource) Open(_ context.Context, repository, commit string) (ops.CommitSource, error) {
	if s.commit != "" && commit != s.commit {
		return ops.CommitSource{}, errors.New("wrong commit")
	}
	if s.err != nil {
		return ops.CommitSource{}, s.err
	}
	if repository != cmp.Or(s.repository, "app/code") {
		return ops.CommitSource{}, errors.New("wrong repository")
	}
	return ops.CommitSource{Tree: reviewTestTree, ZeropsYaml: s.yaml, DevServersJSON: s.devServers, PageFile: &s.pageFile, Archive: io.NopCloser(strings.NewReader(""))}, nil
}

func previewAnswerProgress(t *testing.T, req *http.Request) (hq.PreviewBuildProgress, *http.Response) {
	t.Helper()
	return previewMarks{}.answer(t, req)
}

type previewMarks map[string]string

func (kept previewMarks) answer(t *testing.T, req *http.Request) (hq.PreviewBuildProgress, *http.Response) {
	t.Helper()
	var report hq.PreviewBuildProgress
	if err := json.NewDecoder(req.Body).Decode(&report); err != nil {
		t.Errorf("read Progress: %v", err)
	}
	for _, step := range report.Steps {
		if step.AppVersionID != "" && (kept[step.Part] == "" || kept[step.Part] == step.InsteadOf) {
			kept[step.Part] = step.AppVersionID
		}
	}
	return report, kept.reply(t, report.Sequence)
}

func (kept previewMarks) reply(t *testing.T, seq int) *http.Response {
	t.Helper()
	var reply hq.PreviewBuildProgressReceipt
	if err := json.Unmarshal([]byte(hqtest.Change(t, "progress.empty")), &reply); err != nil {
		t.Fatal(err)
	}
	reply.Kept, reply.Sequence = kept, seq
	body, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	return previewTestAnswer(string(body))
}

// witness: internal/tools/review_build_run.go | append([]hq.PreviewBuildStep{}, build.Steps...) → append([]hq.PreviewBuildStep{}, build.Steps[:0]...)
func TestPreviewBuild_RBResumeProgress_InheritedTake_ContinuesRecordedSteps(t *testing.T) {
	t.Parallel()
	buildStarted := hq.PreviewBuildStep{Part: "apistage", Phase: "build", State: "started"}
	built := hq.PreviewBuildStep{Part: "apistage", Phase: "build", State: "passed"}
	deploying := hq.PreviewBuildStep{Part: "apistage", Phase: "deploy", State: "started"}
	deployFailed := hq.PreviewBuildStep{Part: "apistage", Phase: "deploy", State: "failed"}
	marked := buildStarted
	marked.AppVersionID = "version"
	namedBuilt := built
	namedBuilt.AppVersionID = "version"
	workerStarted := hq.PreviewBuildStep{Part: "workerstage", Phase: "build", State: "started"}
	for _, tc := range []struct {
		name     string
		sequence int
		recorded []hq.PreviewBuildStep
		want     []hq.PreviewBuildProgress
	}{
		{
			name: "HQ has recorded progress", sequence: 7, recorded: []hq.PreviewBuildStep{workerStarted, built},
			want: []hq.PreviewBuildProgress{
				{TakeID: "take-1", Sequence: 1, Steps: []hq.PreviewBuildStep{workerStarted, built}},
				{TakeID: "take-1", Sequence: 8, Steps: []hq.PreviewBuildStep{workerStarted, built}},
				{TakeID: "take-1", Sequence: 9, Steps: []hq.PreviewBuildStep{workerStarted, namedBuilt}},
				{TakeID: "take-1", Sequence: 10, Steps: []hq.PreviewBuildStep{workerStarted, built, deploying}},
				{TakeID: "take-1", Sequence: 11, Steps: []hq.PreviewBuildStep{workerStarted, built, deployFailed}},
			},
		},
		{
			name: "HQ has no recorded progress",
			want: []hq.PreviewBuildProgress{
				{TakeID: "take-1", Sequence: 1, Steps: []hq.PreviewBuildStep{}},
				{TakeID: "take-1", Sequence: 2, Steps: []hq.PreviewBuildStep{}},
				{TakeID: "take-1", Sequence: 3, Steps: []hq.PreviewBuildStep{buildStarted}},
				{TakeID: "take-1", Sequence: 4, Steps: []hq.PreviewBuildStep{marked}},
				{TakeID: "take-1", Sequence: 5, Steps: []hq.PreviewBuildStep{built}},
				{TakeID: "take-1", Sequence: 6, Steps: []hq.PreviewBuildStep{built, deploying}},
				{TakeID: "take-1", Sequence: 7, Steps: []hq.PreviewBuildStep{built, deployFailed}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			state := previewTestState(t, hqtest.Change(t, "state.previewBuild.building"))
			build := state.Mate.PreviewBuilds[0]
			api := previewTestBinding()
			workerMain, workerPreview := previewTestMain(), previewTestPreview()
			workerMain.ID, workerMain.Name, workerPreview.ID, workerPreview.Name = "worker-main", "workerstage", "worker", "workerc7"
			worker := previewBinding{part: hq.PreviewPart{Repo: "code", Part: "workerstage", Setup: "worker", Role: topology.PreviewChanged},
				stage: &workerMain, main: hqtest.PreviewMain}
			build.Parts = append(build.Parts[:1], hq.PreviewBuildPart{PreviewPart: worker.part, Outcome: "not_run"})
			build.Steps = tc.recorded

			d := previewTestDeps(t)
			mock := d.client.(*platform.Mock)
			process := reviewTestProcess(previewTestVersion, "RUNNING")
			previewTestServices(mock, previewTestPreview(), workerMain, workerPreview).
				WithServiceEnv("worker", previewTestMark(7, "workerstage")).
				WithProjectProcesses([]platform.Process{process}).
				WithServiceAppVersions("worker", []platform.AppVersionEvent{{ID: "worker-version", Status: platform.BuildStatusBackup.Status()}}).
				WithAppVersionEvents([]platform.AppVersionEvent{{ID: "worker-version", Name: previewTestVersion, ServiceStackID: "worker"}})
			d.client = &previewJoinedStage{Client: mock, process: process, status: platform.BuildStatusDeployFailed.String()}

			var reports []hq.PreviewBuildProgress
			highest := tc.sequence
			kept := previewMarks{}
			doer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/api/mate/preview-builds/build-1/progress":
					report, _ := kept.answer(t, req)
					reports = append(reports, report)
					highest = max(highest, report.Sequence)
					return kept.reply(t, highest), nil
				case "/api/mate/preview-builds/build-1/finish":
					return previewTestAnswer(hqtest.Change(t, "finish.failed")), nil
				default:
					t.Errorf("unexpected request %s", req.URL.Path)
					return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
				}
			})
			d.httpClient = doer
			result, err := runPreviewBuild(t.Context(), d, previewTestHQ(t, doer), previewTestWork(state, build), previewPrepared{bindings: []previewBinding{api, worker}})
			if err != nil {
				t.Fatal(err)
			}
			if result.TakeID != "take-1" || result.Outcome != hq.PreviewBuildFailed ||
				result.Parts[0].Phase != deployFailed.Phase || result.Parts[1].Outcome != "unavailable" || result.Parts[1].AppVersionID != "worker-version" {
				t.Fatalf("resumed build settled as %+v", result)
			}
			if !reflect.DeepEqual(reports, tc.want) {
				t.Fatalf("resumed reports = %+v, want %+v", reports, tc.want)
			}
			t.Logf("take %s sent %+v and kept the inactive worker version unavailable", result.TakeID, reports)
		})
	}
}

// witness: internal/tools/review_build_run.go | p.heard.IsZero() && (sequence > report.Sequence → (sequence > report.Sequence
// witness: internal/tools/review_build_run.go | p.resumed && sequence == report.Sequence → p.resumed && sequence != report.Sequence
// witness: internal/tools/review_build_run.go | if err == nil && sequence != report.Sequence { → if false {
func TestPreviewReport_RBProgressReceipt_AForeignReceiptIsPassedOver(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		receipts []int
		requests []int
		resumed  bool
		passed   int // reports said in the journal and passed over
	}{
		{name: "fresh take", receipts: []int{1, 2}, requests: []int{1, 2}},
		{name: "resumed take whose one report was recorded", receipts: []int{1, 2, 3}, requests: []int{1, 2, 3}, resumed: true},
		{name: "resumed take with an equal receipt of its second report", receipts: []int{7, 8, 8}, requests: []int{1, 8, 9}, resumed: true, passed: 1},
		{name: "lower first receipt", receipts: []int{0, 2}, requests: []int{1, 2}, passed: 1},
		{name: "higher receipt during the resend", receipts: []int{7, 9, 12, 13}, requests: []int{1, 8, 9, 13}, passed: 1},
		{name: "higher receipt after the first report", receipts: []int{7, 8, 10}, requests: []int{1, 8, 9}, passed: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var requests []int
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				report, _ := previewAnswerProgress(t, req)
				i := len(requests)
				requests = append(requests, report.Sequence)
				if i >= len(tc.receipts) {
					return nil, errors.New("unexpected progress request")
				}
				if tc.name == "fresh take" {
					want := hq.PreviewBuildProgress{TakeID: "take-1", Sequence: i + 1, Steps: []hq.PreviewBuildStep{
						{Part: "apistage", Phase: "build", State: []string{"started", "passed"}[i]},
					}}
					if !reflect.DeepEqual(report, want) {
						t.Errorf("fresh report = %+v, want %+v", report, want)
					}
				}
				return previewMarks{}.reply(t, tc.receipts[i]), nil
			})
			var journal []string
			report := previewReport{hq: hqc, buildID: "build-1", waits: &previewWaits{}, resumed: tc.resumed,
				last: hq.PreviewBuildProgress{TakeID: "take-1"}, log: func(line string) { journal = append(journal, line) }}
			err := report.step(t.Context(), "apistage", "build", "started")
			if err == nil {
				err = report.step(t.Context(), "apistage", "build", "passed")
			}
			if err != nil || len(journal) != tc.passed || report.last.Sequence != tc.requests[len(tc.requests)-1] {
				t.Errorf("progress write = %v at %d, journal %q; want %d said and passed over", err, report.last.Sequence, journal, tc.passed)
			}
			if !slices.Equal(requests, tc.requests) {
				t.Errorf("progress sequences = %v, want %v", requests, tc.requests)
			}
		})
	}
}

// witness: internal/tools/review_build_run.go | case found.seen == seenActive: → case found.seen != seenActive:
func TestReviewStage_RBResume_HeadInFlight_WaitsForVersion(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"ACTIVE", "DEPLOY_FAILED"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			binding := previewTestBinding()
			mock := d.client.(*platform.Mock)
			process := reviewTestProcess(previewTestVersion, "RUNNING")
			mock.WithProjectProcesses([]platform.Process{process})
			d.client = &previewJoinedStage{Client: mock, process: process, status: status}
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				_, reply := previewAnswerProgress(t, req)
				return reply, nil
			})
			report := previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
			runner := previewTestRun(t, d, &report, reviewTestSource{yaml: "zerops: [{setup: api}]"})
			part, _, err := previewTestPass(t, &runner, binding, partUnread)
			if err != nil {
				t.Fatal(err)
			}
			want := "ok"
			if status == "DEPLOY_FAILED" {
				want = "failed"
			}
			if part.Outcome != want || part.AppVersionID != "version" {
				t.Fatalf("in-flight stage finished %+v, want %s", part, want)
			}
		})
	}
}

// witness: internal/tools/review_build.go | return partToSubmit → return partUnread
func TestPreviewBuild_RBResumeSubmit_MissingCandidate_SubmitsOnTheTakenStages(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		olderVersion bool
	}{
		{name: "empty preview"},
		{name: "unrelated version", olderVersion: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			mock := d.client.(*platform.Mock)
			service := previewTestPreview()
			service.Ports = nil
			previewTestServices(mock, service)
			if tc.olderVersion {
				service.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "prior"}
				previewTestServices(mock, service).WithServiceAppVersions(service.ID, []platform.AppVersionEvent{{ID: "prior", Status: platform.AppVersionStatusActive.Status()}}).
					WithAppVersionEvents([]platform.AppVersionEvent{{ID: "prior", Name: "zcp prior", ServiceStackID: service.ID}})
			}
			stage := &previewPublicStage{Mock: mock, service: service}
			d.client = stage
			var finish hq.PreviewBuildFinish
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/api/mate/preview-builds/build-1/progress":
					_, reply := previewAnswerProgress(t, req)
					return reply, nil
				case "/api/mate/preview-builds/build-1/finish":
					if err := json.NewDecoder(req.Body).Decode(&finish); err != nil {
						return nil, fmt.Errorf("decode Preview finish: %w", err)
					}
					if finish.Outcome == hq.PreviewBuildUnavailable {
						return previewTestAnswer(recordedReceipt(t, "finish.unavailable")), nil
					}
					return previewTestAnswer(recordedReceipt(t, "finish.passed")), nil
				default:
					return nil, fmt.Errorf("unexpected HQ request %s", req.URL.Path)
				}
			})
			binding := previewTestBinding()
			report := previewReport{hq: hqc, buildID: "build-1", waits: &previewWaits{},
				last: hq.PreviewBuildProgress{TakeID: "take-1", Steps: []hq.PreviewBuildStep{{Part: binding.part.Part, Phase: "build", State: "started"}}}}
			source := reviewTestSource{yaml: "zerops: [{setup: api}]"}
			run := previewTestRun(t, d, &report, source)
			result := hq.PreviewBuildFinish{TakeID: "take-1", Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead}},
				Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part, Outcome: previewNotRun}}}
			runErr := run.run(t.Context(), []previewBinding{binding}, &result)
			if _, err := report.complete(t.Context(), result, runErr); err != nil {
				t.Fatal(err)
			}
			active := stage.service.ActiveAppVersion
			if finish.Outcome != hq.PreviewBuildPassed || finish.TakeID != "take-1" || finish.Repos[0].BuiltTree != reviewTestTree ||
				len(finish.Parts) != 1 || active == nil || finish.Parts[0].AppVersionID != active.ID {
				t.Fatalf("inherited take finished as %+v, active version %+v", finish, active)
			}
			t.Logf("inherited take %s submitted %s and finished %s", finish.TakeID, finish.Parts[0].AppVersionID, finish.Outcome)
		})
	}
}

// witness: internal/tools/review_build_take.go | return fmt.Sprintf("preview %x", sum[:16]) → return fmt.Sprintf("preview %x", sum[:14])
func TestPreviewBuild_RBUpdate_ATakeOfAnOlderZcp_IsReadByTheSameRows(t *testing.T) {
	t.Parallel()
	// The record and the version name are what a zcp left at HQ and on the
	// change's preview before a restart: the build waited for Zerops.
	const record = `{"id":"build-1","number":7,"repos":[{"repo":"code","head":"` + hqtest.PreviewHead + `","main":"` + hqtest.PreviewMain + `"}],"origin":"accept","state":"building","takeId":"take-1",
		"wait":"unavailable","retryAt":"2026-11-28T12:05:00Z","steps":[{"part":"apistage","phase":"build","state":"started"}],
		"parts":[{"repo":"code","part":"apistage","setup":"api","role":"changed","outcome":"not_run"}],"at":"2026-11-28T12:00:00Z"}`
	const name = "zcp preview c43f2594b55aadb244b9da7eda2e3c27"
	for _, tc := range []struct {
		name    string
		version platform.AppVersionEvent
		active  bool
		creates int
	}{
		{name: "its candidate serves", version: platform.AppVersionEvent{ID: "version", Status: platform.AppVersionStatusActive.Status()}, active: true},
		{name: "its upload was cut", version: platform.AppVersionEvent{ID: "version", Status: platform.AppVersionStatusUploading.Status()}, creates: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			mock := d.client.(*platform.Mock)
			service := previewTestPreview()
			service.Ports = nil
			if tc.active {
				service.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "version"}
			}
			named := tc.version
			named.Name, named.ServiceStackID, named.ProjectID = name, service.ID, "project"
			previewTestServices(mock, service).WithServiceAppVersions(service.ID, []platform.AppVersionEvent{tc.version}).
				WithAppVersionEvents([]platform.AppVersionEvent{named}).
				WithError("BuildAndDeployAppVersion", errors.New("the stage did not answer"))
			client := &previewSubmission{Client: mock}
			d.client = client
			doer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/progress") {
					_, reply := previewAnswerProgress(t, req)
					return reply, nil
				}
				if tc.active {
					return previewTestAnswer(recordedReceipt(t, "finish.passed")), nil
				}
				return previewTestAnswer(recordedReceipt(t, "finish.unavailable")), nil
			})
			work := previewTestWork(previewTestState(t, record), previewTestState(t, record).Mate.PreviewBuilds[0])
			report := previewReport{hq: previewTestHQ(t, doer), buildID: "build-1", waits: &work.waits,
				last: hq.PreviewBuildProgress{TakeID: work.build.TakeID, Steps: work.build.Steps}}
			run := previewRunOf(t.Context(), d, work, work.build.Repos, &report, nil)
			run.merged = map[string]ops.DeploySource{"code": reviewTestSource{yaml: "zerops: [{setup: api}]"}}
			binding := previewTestBinding()
			result, err := run.build(t.Context(), []previewBinding{binding}, hq.PreviewBuildFinish{TakeID: "take-1", Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead}},
				Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part, Outcome: previewNotRun}}})
			want := hq.PreviewBuildUnavailable
			if tc.active {
				want = hq.PreviewBuildPassed
			}
			if err != nil || result.Outcome != want || client.creates != tc.creates {
				t.Fatalf("the older take ended %+v after %d submissions, %v; want %s after %d", result, client.creates, err, want, tc.creates)
			}
		})
	}
}

type previewJoinedStage struct {
	platform.Client
	process platform.Process
	status  string
}

// GetProcess ends the candidate's build with status on the preview.
func (s *previewJoinedStage) GetProcess(_ context.Context, _ string) (*platform.Process, error) {
	s.process.Status = platform.ProcessStatusFinished
	if s.status == platform.BuildStatusDeployFailed.String() {
		s.process.Status = platform.ProcessStatusFailed
	}
	s.process.AppVersion.Status = platform.ReadVersionStatus(s.status)
	mock := s.Client.(*platform.Mock)
	mock.WithProjectProcesses([]platform.Process{s.process}).
		WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: "version", Status: platform.ReadVersionStatus(s.status)}})
	if s.status == "ACTIVE" {
		preview := previewTestPreview()
		preview.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "version"}
		previewTestServices(mock, preview)
	}
	return &s.process, nil
}

// witness: internal/tools/review_build_run.go | part.svc, line, reasonRedaction, → part.svc, limitPreviewReason(line), reasonRedaction,
func TestReviewStage_RBFailReason_ReportsVersionBuildDiagnostic(t *testing.T) {
	t.Parallel()
	const (
		publicSetup = "zerops: [{setup: api, deploy: {readinessCheck: {httpGet: {path: /healthz, port: 3000}}}}]"
		readiness   = "the readiness check GET /healthz on port 3000 did not pass"
		unready     = "The new version was built, but its readiness check did not pass within 1m."
		built       = "✅ ALL BUILD COMMANDS FINISHED\n┃   PREPARING BUILD.DEPLOY FILES AND FOLDERS   ┃\n✅ BUILD ARTEFACTS READY TO DEPLOY"
		before      = "2026-11-30T10:00:00Z"
		created     = "2026-11-30T10:05:00Z"
		after       = "2026-11-30T10:06:00Z"
		stageValue  = "fixture-stage#value"
		sharedValue = "fixture shared+value"
		managed     = "fixture-managed-value"
		cutValue    = "fixture-value-across-the-reason-limit"
		schemeValue = "fixtureproto"
	)
	runtimeLine := func(at, container, message string) platform.LogEntry {
		return platform.LogEntry{Timestamp: at, Facility: "local0", Tag: "zerops@zerops", ContainerID: container, Message: message}
	}
	servesOn := runtimeLine(before, "previous", "Error: logged before this version")
	cutPrefix := "Error: " + strings.Repeat("é", 278) + " "
	for _, tc := range []struct {
		name, log, want string
		logErr          error
		failed          string
		envRead         string
		setup           string
		private         bool
		runtime         []platform.LogEntry
		ranOut          time.Duration // of the readiness check (ops.Unready)
	}{
		{name: "check ran out", failed: "DEPLOY_FAILED", log: built, setup: publicSetup, ranOut: time.Minute, want: unready + " " + readiness},
		{name: "check ran out with an error in its container", failed: "DEPLOY_FAILED", log: built, setup: publicSetup, ranOut: time.Minute,
			runtime: []platform.LogEntry{runtimeLine(after, "new", "Error: no database")}, want: unready + " Error: no database"},
		{name: "a command's check ran out", failed: "DEPLOY_FAILED", log: built, ranOut: time.Minute,
			setup: "zerops: [{setup: api, deploy: {readinessCheck: {exec: {command: check-worker}}}}]", want: unready},
		{name: "build command exits", log: "┃   RUNNING BUILD.BUILDCOMMANDS    ┃\nchecking the size\nnpm error A complete log of this run can be found in: /home/zerops/.npm/_logs/debug-0.log\n━━━━  ❌ npm run build  ━━━━\n[BUILD ERROR] running build commands failed", want: "npm run build failed: checking the size"},
		{name: "builder wrapper follows diagnostic", log: "Error: build command returned exit 1\n[BUILD ERROR] running build commands failed", want: "Error: build command returned exit 1"},
		{name: "long diagnostic", log: "Error: " + strings.Repeat("é", 300), want: "Error: " + strings.Repeat("é", 293)},
		{name: "both environment scopes", log: "Error: " + stageValue + " and " + sharedValue + " (" + url.QueryEscape(sharedValue) + ") with " + managed + " refused",
			want: "Error: [redacted] and [redacted] ([redacted]) with [redacted] refused"},
		{name: "value crosses the reason limit", log: cutPrefix + cutValue + " end", want: cutPrefix + "[redacted] end"},
		{name: "short and masked values", log: "Error: ready returned REDACTED", want: "Error: ready returned REDACTED"},
		{name: "credential shapes and known values", log: "Error: bearer fixture-bearer and " + stageValue, want: "Error: bearer [redacted] and [redacted]"},
		{name: "known value overlaps credential syntax", log: "Error: " + schemeValue + "://user:fixture-userinfo@example.org/path", want: "BUILD_FAILED"},
		{name: "unreadable stage environment", envRead: "GetServiceEnv", log: "Error: unreadable build diagnostic", want: "BUILD_FAILED"},
		{name: "unreadable project environment", envRead: "GetProjectEnv", failed: "DEPLOY_FAILED", setup: publicSetup,
			runtime: []platform.LogEntry{runtimeLine(after, "new", "Error: unreadable runtime diagnostic")}, want: "DEPLOY_FAILED"},
		{name: "unreadable log", logErr: errors.New("log access unavailable"), want: "BUILD_FAILED"},
		{name: "build log reports only success", log: built, want: "BUILD_FAILED"},
		{name: "deploy with an error in its container", failed: "DEPLOY_FAILED", log: built, setup: publicSetup,
			runtime: []platform.LogEntry{servesOn, runtimeLine(after, "new", "Error: connect ECONNREFUSED 127.0.0.1:5432"),
				runtimeLine(after, "new", "Listening on 3000"), runtimeLine(after, "previous", "Error: the version still serving")},
			want: "Error: connect ECONNREFUSED 127.0.0.1:5432"},
		{name: "deploy error holds a credential", failed: "DEPLOY_FAILED", log: built, setup: publicSetup,
			runtime: []platform.LogEntry{runtimeLine(after, "new", "Error: connect postgres://app:hunter22@db:5432/app?sslmode=off with token=abcd1234 on /hook?key=abcd1234")},
			want:    "Error: connect [redacted] with token=[redacted] on /hook"},
		{name: "deploy without an error line", failed: "DEPLOY_FAILED", log: built, setup: publicSetup,
			runtime: []platform.LogEntry{servesOn, runtimeLine(after, "new", "Listening on 3000")}, want: readiness},
		{name: "only the serving version logs an error", failed: "DEPLOY_FAILED", log: built, setup: publicSetup,
			runtime: []platform.LogEntry{servesOn, runtimeLine(after, "previous", "Error: the version still serving")}, want: readiness},
		{name: "private stage keeps its HTTP check", failed: "DEPLOY_FAILED", log: built, private: true,
			setup: "zerops: [{setup: base, deploy: {readinessCheck: {httpGet: {path: /live, port: 8080}}}}, {setup: api, extends: base}]",
			want:  "the readiness check GET /live on port 8080 did not pass"},
		{name: "private worker without an HTTP check", failed: "DEPLOY_FAILED", log: built, private: true,
			setup: "zerops: [{setup: api, deploy: {readinessCheck: {exec: {command: check-worker}}}}]", want: "DEPLOY_FAILED"},
		{name: "unreadable runtime log", failed: "DEPLOY_FAILED", logErr: errors.New("log access unavailable"), setup: publicSetup, want: readiness},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status, phase := "BUILD_FAILED", reviewPhaseBuild
			if tc.failed != "" {
				status, phase = tc.failed, reviewPhaseDeploy
			}
			containerCreated := created
			process := reviewTestProcess(previewTestVersion, "FAILED")
			if tc.ranOut > 0 {
				process.ErrorCode, process.AppVersion.ReadinessRanOut = "500", tc.ranOut
			}
			d := previewTestDeps(t)
			preview := previewTestPreview()
			preview.Ports = []platform.Port{{Port: 3000, Scheme: "http"}}
			mock := previewTestServices(d.client.(*platform.Mock), preview).
				WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: "version", Status: platform.ReadVersionStatus(status), Build: &platform.BuildInfo{ContainerCreationStart: &containerCreated}}}).
				WithProjectProcesses([]platform.Process{process}).
				WithLogAccess(&platform.LogAccess{URL: "https://logs.example"}).
				WithServiceEnv("preview", append(previewTestMark(7, "apistage"), []platform.ServiceEnvVar{
					{Key: "APP_VALUE", Content: stageValue, Sensitive: true},
					{Key: "LONG_VALUE", Content: cutValue, Sensitive: true},
					{Key: "SHORT_VALUE", Content: "ready", Sensitive: true},
					{Key: "SCHEME_VALUE", Content: schemeValue, Sensitive: true},
					{Key: ops.GitTokenEnvKey, Content: managed},
					{Key: "MASKED_VALUE", Content: platform.MaskedEnvValue, Sensitive: true},
				}...)).
				WithProjectEnv([]platform.ProjectEnvVar{
					{Key: "APP_VALUE", Content: sharedValue, Sensitive: true},
					{Key: "MASKED_VALUE", Content: platform.MaskedEnvValue, Sensitive: true},
				})
			switch tc.envRead {
			case "GetServiceEnv":
				// The run reads the preview's mark first; the read for the
				// reason fails.
				d.client = &previewEnvAfterMark{Mock: mock}
			case "GetProjectEnv":
				mock.WithError(tc.envRead, errors.New("environment unavailable"))
			}
			d.logFetcher = platform.NewMockLogFetcher().WithError(tc.logErr).WithEntries(append([]platform.LogEntry{
				{Timestamp: after, Facility: "local0", Tag: "zbuilder@version", Message: tc.log},
				{Timestamp: after, Facility: "local0", Tag: "zbuilder@other-version", Message: "exit 2"},
			}, tc.runtime...))
			binding := previewTestBinding()
			binding.http, binding.stage.Ports = !tc.private, preview.Ports
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				_, reply := previewAnswerProgress(t, req)
				return reply, nil
			})
			report := &previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
			run := previewTestRun(t, d, report, reviewTestSource{yaml: tc.setup})
			part, _, err := previewTestPass(t, &run, binding, partUnread)
			if err != nil || part.Outcome != "failed" || part.Phase != phase || part.AppVersionID != "version" || part.Reason != tc.want {
				t.Fatalf("failed version reported %+v, error %v, want phase %q and reason %q", part, err, phase, tc.want)
			}
		})
	}
}

// previewEnvAfterMark answers the first read of a service's variables, the
// one that finds the preview's mark, and no later one.
type previewEnvAfterMark struct {
	*platform.Mock
	reads int
}

func (p *previewEnvAfterMark) GetServiceEnv(ctx context.Context, id string) ([]platform.ServiceEnvVar, error) {
	if p.reads++; p.reads > 1 {
		return nil, errors.New("environment unavailable")
	}
	return p.Mock.GetServiceEnv(ctx, id)
}

// witness: internal/ops/preview_version.go | if len(matching) > 0 { → if len(matching) > 1 {
func TestReviewVersion_RBNeeded_ExistingInactiveCandidate_DoesNotBuildAgain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, versionStatus, processStatus string
	}{
		{name: "backup", versionStatus: "BACKUP"},
		{name: "deployed but inactive", versionStatus: "DEPLOYED"},
		{name: "completed process without version", processStatus: "FINISHED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			mock := d.client.(*platform.Mock).WithError("BuildAndDeployAppVersion", errors.New("unexpected deployment"))
			if tc.versionStatus != "" {
				mock.WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: "version", Status: platform.ReadVersionStatus(tc.versionStatus)}}).
					WithAppVersionEvents([]platform.AppVersionEvent{{ID: "version", ServiceStackID: "preview", Name: previewTestVersion}})
			}
			if tc.processStatus != "" {
				mock.WithProjectProcesses([]platform.Process{reviewTestProcess(previewTestVersion, tc.processStatus)})
			}
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				progress, reply := previewAnswerProgress(t, req)
				t.Errorf("unconfirmed candidate advanced: %+v", progress.Steps)
				return reply, nil
			})
			report := &previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
			run := previewTestRun(t, d, report, reviewTestSource{yaml: "zerops: [{setup: api}]"})
			part, _, err := previewTestPass(t, &run, previewTestBinding(), partUnread)
			if err != nil || part.Outcome != "unavailable" || part.AppVersionID != "version" {
				t.Fatalf("stage = %+v, %v", part, err)
			}
		})
	}
}

// witness: internal/ops/preview_version.go | if choice.cut != "" { → if choice.cut == "" {
func TestReviewStage_RBCut_InterruptedUpload_CleansBeforeBuild(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		deleteErr error
		creates   int
	}{
		{"remove the cut upload", nil, 1},
		{"cleanup is refused", errors.New("delete refused"), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			mock := d.client.(*platform.Mock)
			cut := platform.AppVersionEvent{ID: "cut", ProjectID: "project", ServiceStackID: "preview", Name: previewTestVersion, Status: platform.AppVersionStatusUploading.Status()}
			mock.WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: cut.ID, Status: cut.Status}}).
				WithAppVersionEvents([]platform.AppVersionEvent{cut}).
				WithError("BuildAndDeployAppVersion", errors.New("the stage did not answer"))
			if tc.deleteErr != nil {
				mock.WithError("DeleteAppVersion", tc.deleteErr)
			}
			client := &previewSubmission{Client: mock}
			d.client = client
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				_, reply := previewAnswerProgress(t, req)
				return reply, nil
			})
			report := previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
			runner := previewTestRun(t, d, &report, reviewTestSource{yaml: "zerops: [{setup: api}]"})
			binding := previewTestBinding()
			part, _, err := previewTestPass(t, &runner, binding, partUnread)
			if err != nil || part.Outcome != "unavailable" || client.creates != tc.creates {
				t.Fatalf("cut upload: part %+v, creations %d, error %v", part, client.creates, err)
			}
		})
	}
}

// witness: internal/tools/review_build_run.go | found.seen == seenAbsent && unnamed != nil { → found.seen == seenAbsent && unnamed != nil && false {
func TestReviewStage_RBName_SearchLag_DoesNotBuildAgain(t *testing.T) {
	t.Parallel()
	d := previewTestDeps(t)
	d.client.(*platform.Mock).WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: "version", Status: platform.BuildStatusBackup.Status()}})
	_, err := reviewReadStageVersion(t.Context(), d, "preview", "candidate")
	if err == nil || !strings.Contains(err.Error(), "not yet in the name search") {
		t.Fatalf("nameless candidate gave %v", err)
	}
}

// witness: internal/tools/review_build_run.go | AppVersionID: result.AppVersionID, PageFile: opened.PageFile → AppVersionID: result.AppVersionID, PageFile: nil
func TestReviewStage_RBRecoverPages_ActiveCandidateRestoresCommitAndPages(t *testing.T) {
	t.Parallel()
	d := previewTestDeps(t)
	svc := previewTestPreview()
	svc.Ports = nil
	svc.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "version"}
	previewTestServices(d.client.(*platform.Mock), svc).
		WithServiceAppVersions(svc.ID, []platform.AppVersionEvent{{ID: "version", Status: platform.AppVersionStatusActive.Status()}}).
		WithAppVersionEvents([]platform.AppVersionEvent{{ID: "version", Name: previewTestVersion, ServiceStackID: svc.ID}})
	hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
		_, reply := previewAnswerProgress(t, req)
		return reply, nil
	})
	report := previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
	run := previewTestRun(t, d, &report, reviewTestSource{yaml: "zerops: [{setup: api}]", pageFile: versionTestMenu})
	part, _, err := previewTestPass(t, &run, previewTestBinding(), partUnread)
	if err != nil || part.Outcome != previewOK {
		t.Fatalf("recovered candidate = %+v, %v", part, err)
	}
	records, err := ops.ReadPreviewRecords(d.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	pages, err := ops.ReadVersionPages(d.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	runs := mateRunsOf(mateRunsRead{records: records, pages: pages,
		previews: []ops.PreviewService{{Service: svc, Mark: runsTestMark(part.Part, topology.PreviewChanged)}}}, nil)
	if len(runs) != 1 || runs[0].Commit == nil || *runs[0].Commit != hqtest.PreviewHead {
		t.Fatalf("published runs = %+v, want the recovered head", runs)
	}
	if got := runs[0].Pages; got == nil || len(got.Pages) != 1 || got.Pages[0].Key != "menu" {
		t.Fatalf("published pages = %+v, want menu", got)
	}
}

// witness: internal/tools/review_build_run.go | part.result.AppVersionID = part.found.id → part.result.AppVersionID = ""
// witness: internal/tools/review_build_run.go | if stopped := part.svc.Status.Stands() == platform.RunStopped; stopped { → if stopped := false; stopped {
func TestReviewStage_RBCurrent_ActiveVersion_ProbesWithoutRebuilding(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		http, live bool
		refused    bool // the stopped service's start is refused
		httpStatus int
		want       string
	}{
		{"worker", false, true, false, 0, "ok"},
		{"healthy HTTP part", true, true, false, 200, "ok"},
		{"unhealthy HTTP part", true, true, false, 503, "failed"},
		{"stopped worker, started first", false, false, false, 0, "ok"},
		{"stopped HTTP part, started first and probed", true, false, false, 200, "ok"},
		{"stopped worker whose start is refused", false, false, true, 0, "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			binding := previewTestBinding()
			binding.http = tc.http
			service := previewTestPreview()
			service.Status, service.SubdomainAccess, service.Ports = platform.ReadServiceStatus("STOPPED"), tc.http, nil
			service.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "version"}
			if tc.live {
				service.Status = platform.ReadServiceStatus("ACTIVE")
			}
			if tc.http {
				service.Ports = []platform.Port{{Port: 80, Scheme: "http"}}
			}
			mock := previewTestServices(d.client.(*platform.Mock), service).
				WithProject(&platform.Project{ID: "project", SubdomainHost: "test.prg1.zerops.app"}).
				WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: "version", Status: platform.AppVersionStatusActive.Status()}}).
				WithAppVersionEvents([]platform.AppVersionEvent{{ID: "version", Name: previewTestVersion, ServiceStackID: "preview"}}).
				WithError("CreateAppVersion", errors.New("must not create a version"))
			project := &previewProject{Mock: mock}
			if tc.refused {
				mock.WithError("StartService", errors.New("start refused"))
				d.client = mock
			} else {
				d.client = project
			}
			var probes int
			d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
				probes++
				if req.URL.String() != "http://apic7:80/ready" {
					t.Errorf("unexpected probe %s", req.URL)
				}
				return &http.Response{StatusCode: tc.httpStatus, Body: http.NoBody}, nil
			})
			var reports []hq.PreviewBuildProgress
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/api/mate/preview-builds/build-1/progress" {
					t.Errorf("unexpected report %s", req.URL.Path)
				}
				report, answer := previewAnswerProgress(t, req)
				reports = append(reports, report)
				return answer, nil
			})
			source := reviewTestSource{yaml: "zerops:\n  - setup: base\n    run:\n      healthCheck:\n        httpGet:\n          path: /ready\n  - setup: api\n    extends: base\n"}
			if tc.http {
				source.yaml += "    run:\n      ports:\n        - port: 80\n          httpSupport: true\n"
			}
			report := previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
			run := previewTestRun(t, d, &report, source)
			part, _, err := previewTestPass(t, &run, binding, partUnread)
			if err != nil || part.Outcome != tc.want || (!tc.refused && part.AppVersionID != "version") || part.Part != "apistage" || (tc.httpStatus > 0) != (probes > 0) {
				t.Fatalf("active part = %+v, %v, probes %d", part, err, probes)
			}
			if tc.want == "failed" && (part.Phase != "health" || part.Reason == "") {
				t.Errorf("unhealthy part lacks diagnosis: %+v", part)
			}
			if tc.refused {
				if part.Reason != "could not start the stopped preview service" {
					t.Errorf("a refused start reads %q, want the start named", part.Reason)
				}
				return
			}
			if started := slices.Contains(project.seen(), "start preview"); started == tc.live {
				t.Errorf("calls %v: a stopped preview whose active version is the candidate is started before its probe, a running one is not", project.seen())
			}
			if len(reports) != 3 || reports[1].Steps[0].AppVersionID != "version" || len(reports[0].Steps) != 1 || reports[0].Steps[0].Phase != "health" || reports[0].Steps[0].State != "started" {
				t.Errorf("an active candidate reports only its health: %+v", reports)
			}
		})
	}
}

// witness: internal/tools/review_build_run.go | net.JoinHostPort(svc.Name, strconv.Itoa(port)) → net.JoinHostPort(part.binding.stage.Name, strconv.Itoa(port))
// witness: internal/tools/review_build_run.go | result.Address = r.address(ctx, svc, port) → result.Address = ""
// witness: internal/tools/review_build_run.go | part.result.Service = svc, preview.Mark, svc.Name → part.result.Service = svc, preview.Mark, ""
// witness: internal/tools/review_build_run.go | return reviewUnavailable, "could not enable the preview's subdomain" → _ = err
// witness: internal/tools/review_build_run.go | svc = ops.AwaitHTTPPort(ctx, r.d.client, svc) → svc.ID = svc.ID + ""
// witness: internal/tools/review_build_run.go | strings.IndexAny(probe.URL, "?#") → strings.IndexAny(probe.URL, "#")
func TestPreviewStage_RBPublicAccess_FinishReportsTheDeployedAddress(t *testing.T) {
	t.Parallel()
	const (
		probe   = "http://apic7:3000/ready"
		address = "https://apic7-test-3000.prg1.zerops.app"
	)
	for _, tc := range []struct {
		name              string
		failEnable, retry bool
		portLate          time.Duration
		want              hq.PreviewBuildState
	}{
		{name: "serves HTTP", want: hq.PreviewBuildPassed},
		{name: "Zerops shows the port after the build ended", portLate: 50 * time.Millisecond, want: hq.PreviewBuildPassed},
		{name: "failed enable", failEnable: true, want: hq.PreviewBuildUnavailable},
		{name: "failed enable is tried again on the same candidate", failEnable: true, retry: true, want: hq.PreviewBuildPassed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			ports := []platform.Port{{Port: 3000, Scheme: "http"}}
			preview := previewTestPreview()
			preview.Ports = nil
			mock := previewTestServices(d.client.(*platform.Mock), preview).
				WithProject(&platform.Project{ID: d.rt.ProjectID, SubdomainHost: "test.prg1.zerops.app"})
			stage := &previewPublicStage{Mock: mock, service: preview, ports: ports, failEnable: tc.failEnable, portLate: tc.portLate}
			client := &previewSubmission{Client: stage}
			d.client = client
			d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != probe+"?full=1#detail" {
					t.Errorf("unexpected HTTP request %s", req.URL)
				}
				if !stage.service.SubdomainAccess {
					t.Error("the probe ran before Zerops enabled the subdomain")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			})
			var finished hq.PreviewBuildFinish
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/finish") {
					if err := json.NewDecoder(req.Body).Decode(&finished); err != nil {
						return nil, fmt.Errorf("decode Preview finish: %w", err)
					}
					if finished.Outcome == hq.PreviewBuildUnavailable {
						return previewTestAnswer(recordedReceipt(t, "finish.unavailable")), nil
					}
					return previewTestAnswer(recordedReceipt(t, "finish.passed")), nil
				}
				_, reply := previewAnswerProgress(t, req)
				return reply, nil
			})
			report := previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}, waits: &previewWaits{}}
			if tc.retry {
				report.waits.retryAt = func(context.Context, time.Time) (<-chan struct{}, error) { return rung(), nil }
			}
			source := reviewTestSource{yaml: "zerops:\n  - setup: api\n    run:\n      ports:\n        - port: 3000\n          httpSupport: true\n      healthCheck:\n        httpGet:\n          path: /ready?full=1#detail\n"}
			run := previewTestRun(t, d, &report, source)
			run.subdomainHost = "test.prg1.zerops.app"
			binding := previewTestBinding()
			binding.stage.Ports, binding.http = ports, true
			result := hq.PreviewBuildFinish{TakeID: "take-1", Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead}}, Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part}}}
			runErr := run.run(t.Context(), []previewBinding{binding}, &result)
			if _, err := report.complete(t.Context(), result, runErr); err != nil {
				t.Fatal(err)
			}
			part := finished.Parts[0]
			if finished.Outcome != tc.want || client.creates != 1 || stage.enabledBeforeDeploy || part.AppVersionID != stage.service.ActiveAppVersion.ID ||
				!reflect.DeepEqual(part.PreviewPart, binding.part) || part.Service != "apic7" || part.Commit != hqtest.PreviewHead || part.Main != hqtest.PreviewMain {
				t.Fatalf("finish = %s with %+v after %d submissions, want %s for the deployed candidate", finished.Outcome, part, client.creates, tc.want)
			}
			if tc.want != hq.PreviewBuildPassed {
				if part.Address != "" || part.Probe != nil || part.Reason == "" {
					t.Errorf("part whose subdomain was not enabled = %+v", part)
				}
				return
			}
			if part.Address != address || part.Probe == nil || part.Probe.URL != probe || part.Probe.Status == nil || *part.Probe.Status != http.StatusOK {
				t.Errorf("part = %+v with probe %+v, want the address %s and an HTTP 200 probe of %s", part, part.Probe, address, probe)
			}
		})
	}
}

// previewSettling is a public stage whose first deploy ends while Zerops
// still settles its service: the service reads its settling status until its
// read numbered settleAt after the deploy, ACTIVE from then on (0: never).
type previewSettling struct {
	*previewPublicStage
	reads, settleAt int
}

func (s *previewSettling) GetService(ctx context.Context, id string) (*platform.ServiceStack, error) {
	if s.service.ActiveAppVersion != nil && id == s.service.ID {
		s.reads++
		if s.reads == s.settleAt {
			s.service.Status = platform.ReadServiceStatus("ACTIVE")
			previewTestServices(s.Mock, s.service)
		}
	}
	return s.Mock.GetService(ctx, id)
}

// witness: internal/tools/review_build_run.go | if svc.Status.Settling() { → if false {
// witness: internal/ops/progress.go | return svc, !svc.Status.Settling(), nil → return svc, true, nil
func TestPreviewStage_RBPostDeploy_AServiceStillSettlingIsAwaitedNotFailed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		settleAt int
		want     hq.PreviewBuildState
		inReason string
	}{
		{name: "Zerops pushes ACTIVE after the deploy ended", settleAt: 3, want: hq.PreviewBuildPassed},
		{name: "never settles", want: hq.PreviewBuildUnavailable, inReason: "Zerops did not settle the preview service: it still reads READY_TO_DEPLOY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			ports := []platform.Port{{Port: 3000, Scheme: "http"}}
			preview := previewTestPreview()
			preview.Ports = nil
			mock := previewTestServices(d.client.(*platform.Mock), preview).
				WithProject(&platform.Project{ID: d.rt.ProjectID, SubdomainHost: "test.prg1.zerops.app"})
			stage := &previewSettling{previewPublicStage: &previewPublicStage{Mock: mock, service: preview, ports: ports, settling: "READY_TO_DEPLOY"}, settleAt: tc.settleAt}
			client := &previewSubmission{Client: stage}
			d.client = client
			var probes int
			d.httpClient = checkLogDoer(func(*http.Request) (*http.Response, error) {
				probes++
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			})
			var finished hq.PreviewBuildFinish
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/finish") {
					if err := json.NewDecoder(req.Body).Decode(&finished); err != nil {
						return nil, fmt.Errorf("decode Preview finish: %w", err)
					}
					if finished.Outcome == hq.PreviewBuildUnavailable {
						return previewTestAnswer(recordedReceipt(t, "finish.unavailable")), nil
					}
					return previewTestAnswer(recordedReceipt(t, "finish.passed")), nil
				}
				_, reply := previewAnswerProgress(t, req)
				return reply, nil
			})
			// No W2 retry: a pass shows the probe itself waited for the status.
			report := previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}, waits: &previewWaits{}}
			source := reviewTestSource{yaml: "zerops:\n  - setup: api\n    run:\n      ports:\n        - port: 3000\n          httpSupport: true\n      healthCheck:\n        httpGet:\n          path: /ready\n"}
			run := previewTestRun(t, d, &report, source)
			run.subdomainHost, run.settleBound = "test.prg1.zerops.app", 20*time.Millisecond
			binding := previewTestBinding()
			binding.stage.Ports, binding.http = ports, true
			result := hq.PreviewBuildFinish{TakeID: "take-1", Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead}}, Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part}}}
			runErr := run.run(t.Context(), []previewBinding{binding}, &result)
			if _, err := report.complete(t.Context(), result, runErr); err != nil {
				t.Fatal(err)
			}
			part := finished.Parts[0]
			if finished.Outcome != tc.want || client.creates != 1 {
				t.Fatalf("finish = %s with %+v after %d submissions, want %s on one candidate", finished.Outcome, part, client.creates, tc.want)
			}
			if tc.settleAt > 0 && (probes != 1 || stage.reads < tc.settleAt) {
				t.Errorf("a service Zerops settled was probed %d times after %d reads, want once after at least %d", probes, stage.reads, tc.settleAt)
			}
			if tc.settleAt == 0 && (probes != 0 || !strings.Contains(part.Reason, tc.inReason) || strings.Contains(part.Reason, "not running")) {
				t.Errorf("unsettled part = %+v after %d probes, want unavailable with %q", part, probes, tc.inReason)
			}
		})
	}
}

// witness: internal/ops/review_readiness.go | _, public = reviewSetupHTTPPort(entry, nil) → _, _ = reviewSetupHTTPPort(entry, nil)
// witness: internal/tools/review_build_run.go | func (s reviewReadySource) servesHTTP() bool { return *s.serves > 0 } → func (s reviewReadySource) servesHTTP() bool { return false }
func TestPreviewStage_RBFirstSetup_FirstRealSetupIsProbedOverAPlaceholder(t *testing.T) {
	t.Parallel()
	const probe = "http://apic7:3000/"
	for _, tc := range []struct {
		name   string
		status int
		want   hq.PreviewBuildState
		reason string
	}{
		{name: "root answers", status: http.StatusOK, want: hq.PreviewBuildPassed},
		{name: "root answers 404", status: http.StatusNotFound, want: hq.PreviewBuildFailed, reason: "HTTP 404"},
		{name: "root answers 502", status: http.StatusBadGateway, want: hq.PreviewBuildFailed, reason: "HTTP 502"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			preview := previewTestPreview()
			preview.Ports = nil
			mock := previewTestServices(d.client.(*platform.Mock), preview).
				WithProject(&platform.Project{ID: d.rt.ProjectID, SubdomainHost: "test.prg1.zerops.app"})
			stage := &previewPublicStage{Mock: mock, service: preview, ports: []platform.Port{{Port: 3000, Scheme: "http"}}}
			client := &previewSubmission{Client: stage}
			d.client = client
			var probed int
			d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != probe {
					t.Errorf("unexpected HTTP request %s", req.URL)
				}
				probed++
				return &http.Response{StatusCode: tc.status, Body: http.NoBody}, nil
			})
			report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				_, reply := previewAnswerProgress(t, req)
				return reply, nil
			}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}, waits: &previewWaits{}}
			// The candidate's own setup is the first real one: a start and an
			// HTTP port the placeholder main's preview never had.
			source := reviewTestSource{yaml: "zerops:\n  - setup: api\n    run:\n      start: node server.js\n      ports:\n        - port: 3000\n          httpSupport: true\n"}
			run := previewTestRun(t, d, &report, source)
			run.subdomainHost = "test.prg1.zerops.app"
			binding := previewTestBinding()
			binding.stage.Ports, binding.stage.SubdomainAccess, binding.http, binding.dynamic = nil, false, false, true
			result := hq.PreviewBuildFinish{TakeID: "take-1", Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead}}, Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part}}}
			if err := run.run(t.Context(), []previewBinding{binding}, &result); err != nil {
				t.Fatal(err)
			}
			part := result.Parts[0]
			if result.Outcome != tc.want || probed == 0 || !stage.service.SubdomainAccess || !strings.Contains(part.Reason, tc.reason) {
				t.Fatalf("outcome %s, part %+v after %d probes (subdomain %v); want %s with a probed root", result.Outcome, part, probed, stage.service.SubdomainAccess, tc.want)
			}
		})
	}
}

// witness: internal/tools/review_build_take.go | b.dynamic = !ops.IsImplicitWebServerType(runsOn) → _ = runsOn
// witness: internal/tools/review_build_take.go | b.http = slices.ContainsFunc(stage.Ports, ops.IsHTTPPort) → b.http = b.http || slices.ContainsFunc(stage.Ports, ops.IsHTTPPort)
// witness: internal/tools/review_build_run.go | s.binding.own(opened.ZeropsYaml).reviewStage( → s.binding.reviewStage(
// witness: internal/tools/review_build_run.go | server.Service == pool && server.Port > 0 && !ops.IsStaticPreviewServer(server) { → server.Service == pool && server.Port > 0 {
func TestPreviewStage_RBOwnKind_AChangedKindIsJudgedByItsOwnSetup(t *testing.T) {
	t.Parallel()
	const (
		worker = "zerops:\n  - setup: api\n    run:\n      base: alpine/nodejs@26\n      start: node worker.js\n"
		web    = "zerops:\n  - setup: api\n    run:\n      base: alpine/nodejs@26\n      start: node server.js\n      ports:\n        - port: 3000\n          httpSupport: true\n"
		static = "zerops:\n  - setup: api\n    run:\n      base: alpine/static@1.0\n"
		php    = "zerops:\n  - setup: api\n    run:\n      base: php-nginx@8.4\n"
	)
	served, own := []platform.Port{{Port: 80, Scheme: "http"}}, []platform.Port{{Port: 3000, Scheme: "http"}}
	staticServer := `{"version":1,"servers":[{"name":"apipool","port":3999,"command":"npx --yes node-http-server@9.0.2 --port 3999","service":"apipool","preview":true}]}`
	for _, tc := range []struct {
		name, main string
		mainPorts  []platform.Port
		yaml       string
		devServers string
		// candidatePorts are the ports Zerops reads of the deployed candidate.
		candidatePorts []platform.Port
		want           hq.PreviewBuildState
		probe, reason  string
	}{
		{name: "static turned worker", main: "alpine/static@1.0", mainPorts: served, yaml: worker, want: hq.PreviewBuildPassed},
		{name: "static turned worker, its static dev server still declared", main: "alpine/static@1.0", mainPorts: served, yaml: worker, devServers: staticServer, want: hq.PreviewBuildPassed},
		{name: "web turned worker", main: "nodejs@22", mainPorts: own, yaml: worker, want: hq.PreviewBuildPassed},
		{name: "web turned worker, its dev server still listening", main: "nodejs@22", mainPorts: own, yaml: worker,
			devServers: `{"version":1,"servers":[{"name":"apipool","port":3000,"command":"npm run dev","service":"apipool"}]}`,
			want:       hq.PreviewBuildFailed, reason: "take the port off the dev server"},
		{name: "static turned web", main: "alpine/static@1.0", mainPorts: served, yaml: web, candidatePorts: own, want: hq.PreviewBuildPassed, probe: "http://apic7:3000/"},
		{name: "worker turned web", main: "nodejs@22", yaml: web, candidatePorts: own, want: hq.PreviewBuildPassed, probe: "http://apic7:3000/"},
		{name: "worker turned static", main: "nodejs@22", yaml: static, candidatePorts: served, want: hq.PreviewBuildPassed, probe: "http://apic7:80/"},
		{name: "web turned PHP", main: "nodejs@22", mainPorts: own, yaml: php, candidatePorts: served, want: hq.PreviewBuildPassed, probe: "http://apic7:80/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			preview := previewTestPreview()
			preview.Ports = nil
			mock := previewTestServices(d.client.(*platform.Mock), preview).
				WithProject(&platform.Project{ID: d.rt.ProjectID, SubdomainHost: "test.prg1.zerops.app"})
			stage := &previewPublicStage{Mock: mock, service: preview, ports: tc.candidatePorts}
			d.client = &previewSubmission{Client: stage}
			var probed []string
			d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
				if url := req.URL.String(); !slices.Contains(probed, url) {
					probed = append(probed, url)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			})
			report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				_, reply := previewAnswerProgress(t, req)
				return reply, nil
			}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}, waits: &previewWaits{}}
			run := previewTestRun(t, d, &report, reviewTestSource{yaml: tc.yaml, devServers: tc.devServers})
			run.subdomainHost = "test.prg1.zerops.app"
			// The read before the import finds no setup, so the deploy reads it itself.
			previewTestValues(&run, mock, nil, "zerops: []\n")
			binding := previewTestBinding()
			binding.pool, binding.dynamic, binding.http = "apipool", tc.main == "nodejs@22", tc.mainPorts != nil
			binding.stage.Ports, binding.stage.SubdomainAccess = tc.mainPorts, tc.mainPorts != nil
			binding.stage.ServiceStackTypeInfo.ServiceStackTypeVersionName = tc.main
			result := hq.PreviewBuildFinish{TakeID: "take-1", Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead}}, Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part}}}
			if err := run.run(t.Context(), []previewBinding{binding}, &result); err != nil {
				t.Fatal(err)
			}
			part, want := result.Parts[0], []string(nil)
			if tc.probe != "" {
				want = []string{tc.probe}
			}
			if result.Outcome != tc.want || !slices.Equal(probed, want) || stage.service.SubdomainAccess != (tc.probe != "") || !strings.Contains(part.Reason, tc.reason) {
				t.Fatalf("outcome %s, part %+v, probed %q, subdomain %v; want %s, probed %q", result.Outcome, part, probed, stage.service.SubdomainAccess, tc.want, want)
			}
		})
	}
}

// witness: internal/tools/review_build_run.go | parts[i].binding = binding.own(body) → _ = binding.own(body)
// witness: internal/tools/review_build_run.go | r.stages[binding.part.Part] = parts[i].binding.stage → _ = parts[i].binding.stage
func TestPreviewPlace_RBKindPlace_TheImportAndTheTableFollowTheCandidatesSetup(t *testing.T) {
	t.Parallel()
	d := previewTestDeps(t)
	run := previewTestRun(t, d, &previewReport{}, reviewTestSource{})
	run.subdomainHost = "test.prg1.zerops.app"
	previewTestValues(&run, d.client.(*platform.Mock), nil, "zerops:\n  - setup: api\n    run:\n      base: alpine/nodejs@26\n      ports:\n        - port: 3000\n          httpSupport: true\n")
	// Main's preview is a worker: it serves no port.
	main := previewTestBinding()
	main.stage.Ports, main.stage.SubdomainAccess = nil, false
	run.stages = map[string]*platform.ServiceStack{"apistage": main.stage}
	run.view = previewView{services: []platform.ServiceStack{*main.stage}, previews: []ops.PreviewService{{Service: previewTestPreview(),
		Mark: topology.PreviewMark{Number: 7, Part: "apistage", Role: topology.PreviewChanged}}}}
	parts := []previewPart{{binding: main}}

	run.readKinds(t.Context(), parts)

	_, place := run.place()
	if address := place.Rows["apistage"].Addresses[3000]; !parts[0].binding.http || address != "https://apic7-test-3000.prg1.zerops.app" {
		t.Errorf("a worker turned web is imported with a subdomain %v and named to its callers at %q; want its own port 3000", parts[0].binding.http, address)
	}
}

// witness: internal/tools/review_build_run.go | return pinnedSource{DeploySource: r.plain, commit: b.main} → return r.plain
// witness: internal/tools/review_build_run.go | return s.DeploySource.Open(ctx, repository, s.commit) → return s.DeploySource.Open(ctx, repository, "")
func TestPreviewStage_RBCallerMain_ACallerIsReadAtItsMain(t *testing.T) {
	t.Parallel()
	var opened []string
	run := previewTestRun(t, previewTestDeps(t), &previewReport{}, reviewTestSource{})
	run.plain = previewCommitSource{opened: &opened}
	caller := previewTestBinding()
	caller.part.Role = topology.PreviewCaller
	candidate := run.candidate(caller)
	if _, err := run.source(caller).Open(t.Context(), "app/code", candidate); err != nil {
		t.Fatal(err)
	}
	if want := []string{hqtest.PreviewMain}; !slices.Equal(opened, want) {
		t.Errorf("a caller deployed as %q read commits %v, want its main %v", candidate, opened, want)
	}
}

// previewCommitSource records the commits it is asked for.
type previewCommitSource struct{ opened *[]string }

func (s previewCommitSource) Open(_ context.Context, _, commit string) (ops.CommitSource, error) {
	*s.opened = append(*s.opened, commit)
	return ops.CommitSource{Tree: reviewTestTree, Archive: io.NopCloser(strings.NewReader(""))}, nil
}

// witness: internal/ops/review_readiness.go | _, public = reviewSetupHTTPPort(entry, nil) → _, public = reviewSetupHTTPPort(entry, get)
// witness: internal/ops/review_readiness.go | return ReviewStage{Yaml: string(encoded), Path: path}, nil → return ReviewStage{Yaml: string(encoded), Path: path, HTTPPort: 80}, nil
func TestReviewSetup_RBOwnSetup_EachVariantServesWhatItsOwnSetupDeclares(t *testing.T) {
	t.Parallel()
	const (
		ports     = "      ports:\n        - port: 3000\n          httpSupport: true\n"
		twoPorts  = "      ports:\n        - port: 9000\n          httpSupport: true\n        - port: 3000\n          httpSupport: true\n"
		tcpPort   = "      ports:\n        - port: 5000\n"
		readyAt   = "    deploy:\n      readinessCheck:\n        httpGet:\n          path: /health\n          port: 3000\n"
		readyExec = "    deploy:\n      readinessCheck:\n        exec:\n          command: check\n"
	)
	app := func(run, deploy string) string {
		return "zerops:\n  - setup: app\n    run:\n      start: node server.js\n" + run + deploy
	}
	static := "zerops:\n  - setup: app\n    run:\n      base: static@1\n"
	for _, row := range []struct {
		name, yaml      string
		platformPort    int
		public, dynamic bool
		wantPort        int
		wantPath        string
		wantErr         bool
	}{
		{"first real setup over a placeholder", app(ports, ""), 0, false, true, 3000, "/", false},
		{"web on its own port", app(ports, ""), 80, true, true, 3000, "/", false},
		{"several ports: the readiness port", app(twoPorts, readyAt), 0, false, true, 3000, "/health", false},
		{"several ports, no readiness: the preferred one", app(twoPorts, ""), 0, false, true, 9000, "/", false},
		{"worker with an exec readiness", app("", readyExec), 0, false, true, 0, "", false},
		{"worker with an HTTP readiness and no HTTP port", app(tcpPort, readyAt), 0, false, true, 0, "/health", false},
		{"a listening dev server and no HTTP port", app("", ""), 0, true, true, 0, "", true},
		{"static web keeps the platform port", static, 80, true, false, 80, "/", false},
		{"static that serves nothing public", static, 0, false, false, 0, "", false},
	} {
		stage, err := ops.ReviewStageSetup(row.yaml, "app", row.platformPort, row.public, row.dynamic)
		if (err != nil) != row.wantErr || stage.HTTPPort != row.wantPort || stage.Path != row.wantPath {
			t.Errorf("%s: stage %+v, err %v; want port %d path %q error %v", row.name, stage, err, row.wantPort, row.wantPath, row.wantErr)
		}
	}
}

// previewPublicStage is the change's preview of apistage: a submitted
// candidate builds into its active version, serving on ports, and its
// subdomain enables only once a version is active, as Zerops refuses it
// before the first deploy.
type previewPublicStage struct {
	*platform.Mock
	service    platform.ServiceStack
	ports      []platform.Port
	failEnable bool
	// version names the candidate a build deploys, previewTestVersion when "".
	version string
	// enabledBeforeDeploy is set when an enable reached a service with no
	// active version.
	enabledBeforeDeploy bool
	// settling is the status the service reads when the build's process
	// ends, ACTIVE when "".
	settling string
	// portLate is how long after the build Zerops shows no port of the
	// version, and refuses its subdomain.
	portLate time.Duration
	shown    time.Time
}

func (s *previewPublicStage) BuildAndDeployAppVersion(_ context.Context, id, _, _ string) (*platform.Process, error) {
	if s.service.ActiveAppVersion != nil && s.service.ActiveAppVersion.ID == id {
		return nil, errors.New("the candidate is already active")
	}
	s.service.Status, s.service.Ports = platform.ReadServiceStatus(cmp.Or(s.settling, "ACTIVE")), s.ports
	s.service.ActiveAppVersion, s.shown = &platform.ActiveAppVersionDigest{ID: id}, time.Now().Add(s.portLate)
	process := reviewTestProcess(cmp.Or(s.version, previewTestVersion), platform.ProcessStatusFinished)
	process.AppVersion.ID = id
	previewTestServices(s.Mock, s.service).WithProcess(&process).WithProjectProcesses([]platform.Process{process}).
		WithServiceAppVersions(s.service.ID, []platform.AppVersionEvent{{ID: id, Status: platform.AppVersionStatusActive.Status()}})
	return &process, nil
}

func (s *previewPublicStage) GetService(ctx context.Context, id string) (*platform.ServiceStack, error) {
	svc, err := s.Mock.GetService(ctx, id)
	if err != nil || id != s.service.ID || !time.Now().Before(s.shown) {
		return svc, err
	}
	seen := *svc
	seen.Ports = nil
	return &seen, nil
}

func (s *previewPublicStage) EnableSubdomainAccess(_ context.Context, _ string) (*platform.Process, error) {
	if s.service.ActiveAppVersion == nil {
		s.enabledBeforeDeploy = true
		return nil, platform.NewPlatformError(platform.ErrInvalidParameter, "serviceStackIsReadyToDeploy", "")
	}
	if time.Now().Before(s.shown) {
		return nil, &platform.PlatformError{Code: platform.ErrAPIError, APICode: apiCodeServiceStackIsNotHTTP}
	}
	process := &platform.Process{ID: "enable-route", Status: platform.ProcessStatusFailed}
	if s.failEnable {
		s.failEnable = false
		return process, nil
	}
	process.Status = platform.ProcessStatusFinished
	s.WithProcess(process)
	s.service.SubdomainAccess = true
	previewTestServices(s.Mock, s.service)
	return &platform.Process{ID: process.ID, Status: platform.ProcessStatusPending}, nil
}

// witness: internal/tools/review_build_run.go | errors.As(err, &setupErr) → !errors.As(err, &setupErr)
func TestReviewStage_RBSetupFail_InvalidSetup_ReportsFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		yaml, want string
		err        error
	}{
		{yaml: "zerops: [", want: "read stage setup"},
		{yaml: "zerops: [{setup:other}]", want: "setup api is not in the version's zerops.yaml"},
		{err: &ops.MissingDeployConfigError{Tree: "abc"}, want: "commit abc has no zerops.yaml or zerops.yml"},
	} {
		d := previewTestDeps(t)
		report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
			_, reply := previewAnswerProgress(t, req)
			return reply, nil
		}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
		runner := previewTestRun(t, d, &report, reviewTestSource{yaml: tc.yaml, err: tc.err})
		binding := previewTestBinding()
		part, _, err := previewTestPass(t, &runner, binding, partUnread)
		if err != nil || part.Outcome != "failed" || part.Phase != "build" || !strings.Contains(part.Reason, tc.want) {
			t.Errorf("invalid setup: %+v, error %v", part, err)
		}
	}
}

// witness: internal/tools/review_build_run.go | return part.wait(submitRefused, submitted), nil → return part.wait(submitUnasked, submitted), nil
func TestReviewStage_RBSourceRefused_UnbuildableSource_FailsWithItsWords(t *testing.T) {
	t.Parallel()
	for _, said := range []string{"git merge-tree: fatal: refusing to merge unrelated histories", "git ls-tree: fatal: not a tree object"} {
		d := previewTestDeps(t)
		var logged []string
		report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
			_, reply := previewAnswerProgress(t, req)
			return reply, nil
		}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}, log: func(line string) { logged = append(logged, line) }}
		run := previewTestRun(t, d, &report, reviewTestSource{err: errors.New(said)})
		part, _, err := previewTestPass(t, &run, previewTestBinding(), partUnread)
		if err != nil || part.Outcome != "failed" || !strings.Contains(part.Reason, said) {
			t.Fatalf("unbuildable source %q: %+v, error %v; want a failed part with the source's words", said, part, err)
		}
		if !strings.Contains(strings.Join(logged, "\n"), said) {
			t.Fatalf("unbuildable source %q: journal %q; want the source's words", said, logged)
		}
	}
}

// witness: internal/tools/review_build_run.go | refused := platform.ClassOf(err) == platform.ClassRefused → refused := false
// witness: internal/tools/review_build_run.go | said := maskReviewLogCredentials(platform.WordsOf(err)) → said := maskReviewLogCredentials(err.Error())
func TestPreviewDeploy_RBCandidateRefused_ZeropsRefusesTheCandidate_FailsWithItsFields(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		call string
		err  *platform.PlatformError
		want string
	}{
		{call: "BuildAndDeployAppVersion", err: &platform.PlatformError{Code: platform.ErrInvalidZeropsYml, Message: "Invalid parameter provided.", APICode: "zeropsYamlInvalidParameter",
			APIMeta: []platform.APIMetaItem{{Metadata: map[string][]string{"build.base": {"unknown base ubuntu/static@1.0"}}}}},
			want: "Invalid parameter provided. (build.base: unknown base ubuntu/static@1.0)"},
		{call: "CreateAppVersion", err: &platform.PlatformError{Code: platform.ErrPermissionDenied, Message: "Insufficient permissions.", APICode: "insufficientPermissions"},
			want: "Create version of preview: Insufficient permissions."},
		{call: "BuildAndDeployAppVersion", err: &platform.PlatformError{Code: platform.ErrInvalidZeropsYml, Message: "build file too large, over 50kB", APICode: "zeropsYamlTooLarge"},
			want: "Build file too large, over 50kB"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			d.client.(*platform.Mock).WithError(tc.call, tc.err)
			var logged []string
			report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				_, reply := previewAnswerProgress(t, req)
				return reply, nil
			}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}, log: func(line string) { logged = append(logged, line) }}
			run := previewTestRun(t, d, &report, reviewTestSource{yaml: "zerops: [{setup: api}]"})
			part, state, err := previewTestPass(t, &run, previewTestBinding(), partUnread)
			if err != nil || part.Outcome != "failed" || state != partFailed || part.Reason != tc.want {
				t.Fatalf("Zerops refused the candidate: %+v, state %d, error %v; want a failed part whose reason is %q", part, state, err, tc.want)
			}
			if said := tc.err.Message; !strings.Contains(strings.Join(logged, "\n"), said) {
				t.Fatalf("Zerops refused the candidate: journal %q; want %q", logged, said)
			}
		})
	}
}

// witness: internal/tools/review_build_run.go | errors.As(err, &conflict) → !errors.As(err, &conflict)
func TestReviewStage_RBConflict_MergeConflictError_ReportsFiles(t *testing.T) {
	t.Parallel()
	for _, files := range [][]string{{"app.go"}, {"api.go", "web.go"}} {
		d := previewTestDeps(t)
		report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
			_, reply := previewAnswerProgress(t, req)
			return reply, nil
		}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
		run := previewTestRun(t, d, &report, reviewTestSource{err: &ops.MergeConflictError{Paths: files}})
		binding := previewTestBinding()
		part, _, err := previewTestPass(t, &run, binding, partUnread)
		if err != nil || part.Outcome != "failed" || !strings.Contains(part.Reason, strings.Join(files, ", ")) {
			t.Fatalf("conflicted setup: %+v, error %v", part, err)
		}
	}
}

// A change whose branch shares no commit with a main that holds files (HQ's
// `unrelated`) fails its part at once with that reason, never waits out a
// retry as a preview that did not answer.
// witness: internal/tools/review_build_run.go | errors.As(err, &unrelated) → !errors.As(err, &unrelated)
func TestReviewStage_RBUnrelated_AHistoryOfItsOwnFailsWithTheReason(t *testing.T) {
	t.Parallel()
	d := previewTestDeps(t)
	report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
		_, reply := previewAnswerProgress(t, req)
		return reply, nil
	}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
	run := previewTestRun(t, d, &report, reviewTestSource{err: fmt.Errorf("review source: %w", &ops.UnrelatedHistoryError{Main: "fd43f86aa", Head: "172fc8fbb"})})
	part, state, err := previewTestPass(t, &run, previewTestBinding(), partUnread)
	if err != nil || part.Outcome != "failed" || state != partFailed || !strings.Contains(part.Reason, "shares no commit with main") || strings.Contains(part.Reason, "could not submit") {
		t.Fatalf("unrelated history: %+v, state %d, error %v; want a failed part saying its history shares no commit with main", part, state, err)
	}
}

// An import the pass did not ask keeps create's reason: the read of the
// previews after it must not hide it behind "no preview yet".
// witness: internal/tools/review_build_run.go | if part.settled() || unasked[i] { → if part.settled() {
func TestPreviewPass_RBUnasked_AnUnaskedImportKeepsItsReason(t *testing.T) {
	t.Parallel()
	d := previewTestDeps(t)
	d.client = platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices([]platform.ServiceStack{previewTestMain()}).
		WithError("ImportServices", errors.New("the import was not taken"))
	report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
		_, reply := previewAnswerProgress(t, req)
		return reply, nil
	}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
	run := previewTestRun(t, d, &report, reviewTestSource{})
	part, _, err := previewTestPass(t, &run, previewTestBinding(), partUnread)
	if err != nil || part.Outcome != reviewUnavailable || strings.Contains(part.Reason, "no preview of the part yet") || !strings.Contains(part.Reason, "the import was not taken") {
		t.Fatalf("unasked import: %+v, error %v; want unavailable with create's reason", part, err)
	}
}

// witness: internal/tools/review_build_run.go | if !errors.As(err, &fetch) { → if platform.ClassOf(err) == platform.ClassUnreachable || !errors.As(err, &fetch) {
// witness: internal/tools/review_build_run.go | return part.wait(submitUnasked, reason), nil → return part.wait(submitRefused, reason), nil
// witness: internal/tools/review_build_run.go | return reviewUnavailable, reason → return reviewOutcomeFailed, reason
func TestPreviewBuild_RBSource_UnreachableGit_ReportsTheSourceFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, phase, version string
		cause                error
		refused              bool
	}{
		{name: "refused before submission", phase: "build", cause: &hq.RefusedError{Status: http.StatusForbidden}, refused: true},
		{name: "refused for an active candidate", phase: "health", version: "version", cause: &hq.RefusedError{Status: http.StatusForbidden}, refused: true},
		{name: "unanswered before submission", phase: "build", cause: io.ErrUnexpectedEOF},
		{name: "unanswered for an active candidate", phase: "health", version: "version", cause: io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := previewTestDeps(t)
				mock := d.client.(*platform.Mock)
				if tc.version != "" {
					service := previewTestPreview()
					service.Ports = nil
					service.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: tc.version}
					previewTestServices(mock, service).
						WithServiceAppVersions(service.ID, []platform.AppVersionEvent{{ID: tc.version, Status: platform.AppVersionStatusActive.Status()}}).
						WithAppVersionEvents([]platform.AppVersionEvent{{ID: tc.version, Name: previewTestVersion, ServiceStackID: service.ID}})
				}
				diagnostic := fmt.Errorf("git fetch: %w", tc.cause)
				source := reviewTestSource{err: &ops.PreviewFetchError{Err: diagnostic}}
				var finish hq.PreviewBuildFinish
				var steps []hq.PreviewBuildStep
				waits := 0
				hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/mate/preview-builds/build-1/progress":
						progress, reply := previewAnswerProgress(t, req)
						if progress.Wait != "" {
							waits++
						}
						steps = progress.Steps
						return reply, nil
					case "/api/mate/preview-builds/build-1/finish":
						if err := json.NewDecoder(req.Body).Decode(&finish); err != nil {
							return nil, fmt.Errorf("decode Preview finish: %w", err)
						}
						if finish.Outcome == hq.PreviewBuildUnavailable {
							return previewTestAnswer(recordedReceipt(t, "finish.unavailable")), nil
						}
						return previewTestAnswer(hqtest.Change(t, "finish.failed")), nil
					default:
						return nil, fmt.Errorf("unexpected HQ request %s", req.URL.Path)
					}
				})
				var journal []string
				report := previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"},
					waits: &previewWaits{retryAt: ringAt},
					log:   func(line string) { journal = append(journal, line) }}
				run := previewTestRun(t, d, &report, source)
				binding := previewTestBinding()
				result := hq.PreviewBuildFinish{TakeID: "take-1", Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead}},
					Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part, Outcome: previewNotRun}}}
				runErr := run.run(t.Context(), []previewBinding{binding}, &result)
				if _, err := report.complete(t.Context(), result, runErr); err != nil {
					t.Fatal(err)
				}
				outcome, phase, state, tries := "unavailable", "", "started", 62
				if tc.refused {
					outcome, phase, state, tries = "failed", tc.phase, "failed", 0
				}
				if string(finish.Outcome) != outcome || len(finish.Parts) != 1 || waits != tries {
					t.Fatalf("HQ received %+v after %d waits, want %s after %d", finish, waits, outcome, tries)
				}
				part := finish.Parts[0]
				if part.Outcome != outcome || part.Phase != phase || part.AppVersionID != tc.version ||
					!strings.Contains(part.Reason, "source") || !strings.Contains(part.Reason, "HQ") || strings.Contains(part.Reason, diagnostic.Error()) {
					t.Errorf("HQ received %+v, want the source failure for %s", part, tc.phase)
				}
				if len(steps) == 0 || steps[len(steps)-1] != (hq.PreviewBuildStep{Part: binding.part.Part, Phase: tc.phase, State: state}) {
					t.Errorf("HQ progress ended at %+v, want a %s %s", steps, state, tc.phase)
				}
				if !slices.ContainsFunc(journal, func(line string) bool {
					return strings.Contains(line, "build-1") && strings.Contains(line, binding.part.Part) && strings.Contains(line, diagnostic.Error())
				}) {
					t.Errorf("journal %q is missing the build, part or Git diagnostic", journal)
				}
				t.Logf("HQ finished %s with %q after %d waits, journal %q", finish.Outcome, part.Reason, waits, journal)
			})
		})
	}
}

// witness: internal/tools/review_build_watch.go | job.next = time.Now().Add(time.Minute) → job.next = time.Time{}
func TestPreviewWatch_RBPrepareAgain_QueuedBuildRecoversWithoutAWake(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		withdrawn bool
		want      int
	}{
		{"still queued", false, 1},
		{"withdrawn before retry", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				d := previewTestDeps(t)
				client := d.client.(*platform.Mock).WithError("ListServicesDirect", errors.New("services unavailable"))
				state := previewTestState(t, hqtest.Change(t, "state.previewBuild.queued"))
				takes := 0
				d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/mate/recipe/mate":
						return previewTestAnswer(hqtest.Recipe(t, "tier.absent")), nil
					case "/api/mate/preview-builds/build-1/take":
						takes++
						return previewTestAnswer(recordedReceipt(t, "take.passed")), nil
					default:
						return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
					}
				})
				o := previewObserver{read: state.read, mains: finishedMains(state.read()), deps: func(context.Context) (devGitDeps, bool) { return d, true },
					log: func(line string) { t.Log(line) }, jobs: make(map[string]*previewJob), retry: make(chan previewRetry), done: make(chan previewDone)}
				changed := make(chan hq.MateRead, 1)
				changed <- state.read()
				go o.run(ctx, changed, nil, nil)
				time.Sleep(371 * time.Second)
				synctest.Wait()
				if job := o.jobs["build-1"]; takes != 0 || job == nil || job.state != jobToTake {
					t.Fatal("the queued build did not release its turn after preparation failed")
				}
				client.WithError("ListServicesDirect", nil)
				if tc.withdrawn {
					state = previewTestState(t, "")
				}
				// Wait orders only the observer's work before the reads above; this
				// send, of a retry no build holds, orders them before its next work.
				o.retry <- previewRetry{job: &previewJob{}}
				time.Sleep(time.Minute)
				synctest.Wait()
				if takes != tc.want {
					t.Errorf("got %d Takes after recovery, want %d", takes, tc.want)
				}
			})
		})
	}
}

// witness: internal/tools/review_build_watch.go | if work.build.State == hq.PreviewBuildBuilding { → if work.build.State == hq.PreviewBuildQueued {
func TestPreviewWatch_RBUnreadStages_ATakenBuildEndsWithItsFinish(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d := previewTestDeps(t)
		d.client.(*platform.Mock).WithError("ListServicesDirect", errors.New("the parts did not answer"))
		state := previewTestState(t, hqtest.Change(t, "state.previewBuild.building"))
		build := state.Mate.PreviewBuilds[0]
		start := time.Now()
		var last time.Time
		finished := make(chan hq.PreviewBuildFinish, 1)
		d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/progress") {
				report, reply := previewMarks(previewKept(build.Parts)).answer(t, req)
				at, err := time.Parse(time.RFC3339Nano, report.RetryAt)
				if err != nil || report.Wait != "unavailable" || !slices.Equal(report.Steps, build.Steps) || report.TakeID != build.TakeID || !at.After(time.Now()) || time.Until(at) > time.Minute || !last.IsZero() && last.Before(time.Now()) {
					t.Errorf("preparation reported %+v at %s", report, time.Since(start))
				}
				last = at
				return reply, nil
			}
			if req.URL.Path != "/api/mate/preview-builds/build-1/finish" {
				return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
			}
			var result hq.PreviewBuildFinish
			if err := json.NewDecoder(req.Body).Decode(&result); err != nil {
				return nil, err
			}
			if time.Since(start) != time.Hour || !last.Equal(time.Now()) {
				t.Errorf("finished at %s, last retry %s", time.Since(start), last.Sub(start))
			}
			finished <- result
			return previewTestAnswer(recordedReceipt(t, "finish.unavailable")), nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		o := previewObserver{read: state.read, mains: finishedMains(state.read()), deps: func(context.Context) (devGitDeps, bool) { return d, true },
			log: func(line string) { t.Log(line) }, jobs: make(map[string]*previewJob), retry: make(chan previewRetry), done: make(chan previewDone)}
		changed := make(chan hq.MateRead, 1)
		changed <- state.read()
		go o.run(ctx, changed, nil, nil)
		time.Sleep(time.Hour + time.Second)
		synctest.Wait()
		want := hq.PreviewBuildFinish{TakeID: "take-1", Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead}}, Outcome: hq.PreviewBuildUnavailable, Reason: "the part set could not be read",
			Parts: []hq.PreviewBuildPart{{PreviewPart: build.Parts[0].PreviewPart, Outcome: "not_run"}, {PreviewPart: build.Parts[1].PreviewPart, Outcome: "not_run"}}}
		select {
		case result := <-finished:
			if !reflect.DeepEqual(result, want) {
				t.Errorf("finished %+v, want %+v", result, want)
			}
		default:
			t.Error("the taken build did not finish")
		}
	})
}

// A Zerops that no longer answers after the restart would give another end.
//
// witness: internal/tools/review_build_watch.go | if end != nil { → if false {
// witness: internal/tools/review_build_run.go | p.keep(ctx, result) → p.keep(ctx, hq.PreviewBuildFinish{})
// witness: internal/tools/review_build_run.go | 		!hqWaitsForMateUpdate(err) → 		true
// witness: internal/ops/preview_end.go | if end.TakeID != takeID { → if end.TakeID == "" {
func TestPreviewWatch_RBSameEnd_ARestartSendsTheEndHQDidNotAnswer(t *testing.T) {
	t.Parallel()
	for name, away := range map[string]struct {
		status    int
		body      string
		otherTake bool
	}{
		"the same take":                  {http.StatusServiceUnavailable, hqUnavailableBody, false},
		"another take":                   {http.StatusServiceUnavailable, hqUnavailableBody, true},
		"HQ waits for the Mate's update": {http.StatusConflict, hqNeedsUpdateBody, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := previewTestDeps(t)
				state := previewTestState(t, hqtest.Change(t, "state.previewBuild.building"))
				candidate := previewCandidateName("build-1", hqtest.PreviewMain, hqtest.PreviewHead)
				mock := d.client.(*platform.Mock)
				mock.WithProjectProcesses([]platform.Process{reviewTestProcess(ops.AppVersionName(candidate), platform.ProcessStatusFailed)}).
					WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: "version", Status: platform.BuildStatusBuildFailed.Status()}})
				var lock sync.Mutex
				var ends []string
				answers := false
				d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/mate/recipe/mate":
						return previewTestAnswer(hqtest.Recipe(t, "tier.absent")), nil
					case "/api/mate/preview-builds/build-1/progress":
						_, reply := previewAnswerProgress(t, req)
						return reply, nil
					case "/api/mate/preview-builds/build-1/finish":
						body, err := io.ReadAll(req.Body)
						if err != nil {
							return nil, err
						}
						lock.Lock()
						defer lock.Unlock()
						if !slices.Contains(ends, string(body)) {
							ends = append(ends, string(body))
						}
						if !answers {
							return previewTestRefusal(away.status, away.body), nil
						}
						if strings.Contains(string(body), `"outcome":"failed"`) {
							return previewTestAnswer(hqtest.Change(t, "finish.failed")), nil
						}
						return previewTestAnswer(recordedReceipt(t, "finish.unavailable")), nil
					default:
						return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
					}
				})
				live := func(within time.Duration) {
					ctx, stop := context.WithCancel(t.Context())
					o := previewObserver{read: state.read, mains: finishedMains(state.read()), deps: func(context.Context) (devGitDeps, bool) { return d, true },
						log: func(line string) { t.Log(line) }, jobs: make(map[string]*previewJob), retry: make(chan previewRetry), done: make(chan previewDone)}
					started := make(chan hq.MateRead, 1)
					started <- state.read()
					go o.run(ctx, started, nil, nil)
					time.Sleep(within)
					stop()
					synctest.Wait()
				}
				live(70 * time.Minute)
				build := state.Mate.PreviewBuilds[0]
				if kept, err := ops.KeptPreviewEnd(d.stateDir, build.ID, build.TakeID); err != nil || kept == nil || len(ends) != 1 {
					t.Fatalf("after the first run %d ends were sent, and it kept %+v, %v", len(ends), kept, err)
				}
				mock.WithError("ListServicesDirect", errors.New("Zerops did not answer"))
				// The kept end goes at once, before the hour of silence passes.
				within := time.Minute
				if away.otherTake {
					state.Mate.PreviewBuilds[0].TakeID = "take-2"
					within = time.Hour + time.Second
				}
				answers = true
				live(within)
				if want := map[bool]int{false: 1, true: 2}[away.otherTake]; len(ends) != want {
					t.Errorf("%d different ends were sent, want %d: %v", len(ends), want, ends)
				}
				if kept, err := ops.KeptPreviewEnd(d.stateDir, build.ID, state.Mate.PreviewBuilds[0].TakeID); err != nil || kept != nil {
					t.Errorf("an answered end is still kept: %+v, %v", kept, err)
				}
			})
		})
	}
}

// witness: internal/tools/review_build_take.go | delay := reviewRetryDelay(w.hq) → delay := reviewRetryDelay(w.hq + w.stage)
func TestPreviewWaits_RBOwnTries_EachCausePaysOnlyForItself(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var waits []time.Duration
		var sent []hq.PreviewBuildProgress
		client := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
			report, reply := previewAnswerProgress(t, req)
			sent = append(sent, report)
			if len(sent) == 1 {
				return previewTestRefusal(http.StatusServiceUnavailable, hqUnavailableBody), nil
			}
			return reply, nil
		})
		report := previewReport{hq: client, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"},
			waits: &previewWaits{retryAt: func(_ context.Context, at time.Time) (<-chan struct{}, error) {
				waits = append(waits, at.Sub(start))
				return rung(), nil
			}}}
		for range previewRetryWaits {
			if again, err := report.unavailableWait(t.Context(), true, 0); err != nil || !again {
				t.Fatalf("unavailable wait %v, %v", again, err)
			}
		}
		again, err := report.unavailableWait(t.Context(), true, 0)
		if want := append(append([]time.Duration{10 * time.Second}, previewRetryWaits...), time.Minute); err != nil || !again || !slices.Equal(waits, want) {
			t.Errorf("waits %v, again %t, %v; want HQ's 10 s and all of Zerops's own %v", waits, again, err, want)
		}
	})
}

// witness: internal/tools/review_build_watch.go | job.cancel() → job.next = time.Time{}
func TestPreviewWatch_RBVoid_AStoppedBuildReleasesItsStage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d := previewTestDeps(t)
		mock := d.client.(*platform.Mock).WithDeleteRemovesService(true)
		meta := &workflow.ServiceMeta{Hostname: "apidev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"},
			Stages: []topology.StageRef{{Hostname: "apistage", SetupName: "api"}}}
		if err := workflow.WriteServiceMeta(d.stateDir, meta); err != nil {
			t.Fatal(err)
		}
		changed := make(chan hq.MateRead, 1)
		state := previewTestState(t, hqtest.Change(t, "state.previewBuild.queued"))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		holding, stopped := make(chan struct{}), make(chan struct{})
		d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.URL.Path == "/api/mate/recipe/mate":
				return previewTestAnswer(hqtest.Recipe(t, "tier.absent")), nil
			case strings.HasSuffix(req.URL.Path, "/take"):
				return previewTestAnswer(hqtest.Change(t, "take.building")), nil
			case strings.HasSuffix(req.URL.Path, "/progress"):
				close(holding)
				<-req.Context().Done()
				close(stopped)
				return nil, req.Context().Err()
			default:
				t.Errorf("a stopped build reached %s", req.URL.Path)
				return nil, errors.New("unexpected request")
			}
		})
		d.rt.HQ.HTTP = checkLogDoer(func(*http.Request) (*http.Response, error) {
			return previewTestRefusal(404, `{"code":"build_not_found"}`), nil
		})
		o := previewObserver{read: state.read, mains: finishedMains(state.read()), deps: func(context.Context) (devGitDeps, bool) { return d, true },
			log: func(line string) { t.Log(line) }, jobs: make(map[string]*previewJob), retry: make(chan previewRetry), done: make(chan previewDone)}
		changed <- state.read()
		go o.run(ctx, changed, nil, nil)
		synctest.Wait()
		select {
		case <-holding:
		default:
			t.Fatal("build never reached its first step")
		}
		state = previewTestState(t, "")
		changed <- state.read()
		synctest.Wait()
		select {
		case <-stopped:
		default:
			t.Fatal("the withdrawn build did not stop")
		}
		services, err := mock.ListServicesDirect(ctx, "project")
		if err != nil || !slices.ContainsFunc(services, func(svc platform.ServiceStack) bool { return svc.Name == "apic7" }) {
			t.Errorf("the withdrawn build's preview is gone: %+v, %v", services, err)
		}
	})
}

// witness: internal/hq/changes.go | err := c.Once().call.json(ctx, http.MethodPost, previewBuildPath(id, "progress") → err := c.call.json(ctx, http.MethodPost, previewBuildPath(id, "progress")
func TestPreviewWatch_RBHQProgress_TransientProgressSettlesOnTheRetryClock(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, partOutcome string
		declineTake       bool
		failedWrites      int
		reportAt          []time.Duration
		outcome           hq.PreviewBuildState
	}{
		{"progress recovers", "failed", false, 1, []time.Duration{0, 10 * time.Second}, hq.PreviewBuildFailed},
		{"progress after a declined Take has every try", "failed", true, 9, []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 140 * time.Second, 200 * time.Second, 260 * time.Second, 320 * time.Second, 380 * time.Second}, hq.PreviewBuildFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := previewTestDeps(t)
				meta := &workflow.ServiceMeta{Hostname: "apidev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"},
					Stages: []topology.StageRef{{Hostname: "apistage", SetupName: "api"}}}
				if err := workflow.WriteServiceMeta(d.stateDir, meta); err != nil {
					t.Fatal(err)
				}
				candidate := previewCandidateName("build-1", hqtest.PreviewMain, hqtest.PreviewHead)
				d.client.(*platform.Mock).WithProjectProcesses([]platform.Process{reviewTestProcess(ops.AppVersionName(candidate), platform.ProcessStatusFailed)}).
					WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: "version", Status: platform.BuildStatusBuildFailed.Status()}})
				start := time.Now()
				var first hq.PreviewBuildProgress
				var reportAt []time.Duration
				finished := make(chan hq.PreviewBuildFinish, 1)
				d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/mate/recipe/mate":
						return previewTestAnswer(hqtest.Recipe(t, "tier.absent")), nil
					case "/api/mate/preview-builds/build-1/take":
						if tc.declineTake && time.Since(start) == 0 {
							return previewTestRefusal(http.StatusServiceUnavailable, hqUnavailableBody), nil
						}
						return previewTestAnswer(hqtest.Change(t, "take.building")), nil
					case "/api/mate/preview-builds/build-1/progress":
						report, reply := previewAnswerProgress(t, req)
						if report.Sequence == 1 {
							if len(reportAt) == 0 {
								first = report
							} else if !reflect.DeepEqual(first, report) {
								t.Errorf("retried progress changed from %+v to %+v", first, report)
							}
							reportAt = append(reportAt, time.Since(start))
							if len(reportAt) <= tc.failedWrites {
								return previewTestRefusal(http.StatusServiceUnavailable, hqUnavailableBody), nil
							}
						}
						return reply, nil
					case "/api/mate/preview-builds/build-1/finish":
						var result hq.PreviewBuildFinish
						if err := json.NewDecoder(req.Body).Decode(&result); err != nil {
							return nil, err
						}
						finished <- result
						if result.Outcome == hq.PreviewBuildFailed {
							return previewTestAnswer(hqtest.Change(t, "finish.failed")), nil
						}
						return previewTestAnswer(recordedReceipt(t, "finish.unavailable")), nil
					default:
						return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
					}
				})
				state := previewTestState(t, hqtest.Change(t, "state.previewBuild.queued"))
				reports := make(chan string, 100)
				o := previewObserver{read: state.read, mains: finishedMains(state.read()), deps: func(context.Context) (devGitDeps, bool) { return d, true },
					log: func(line string) {
						if !strings.Contains(line, " worker ") {
							reports <- line
						}
					}, jobs: make(map[string]*previewJob), retry: make(chan previewRetry), done: make(chan previewDone)}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				started := make(chan hq.MateRead, 1)
				started <- state.read()
				go o.run(ctx, started, nil, nil)
				select {
				case result := <-finished:
					if result.TakeID != "take-1" || result.Outcome != tc.outcome || len(result.Parts) != 1 || result.Parts[0].Part != "apistage" || result.Parts[0].Outcome != tc.partOutcome {
						t.Errorf("settlement = %+v, want %s with apistage %s", result, tc.outcome, tc.partOutcome)
					}
				case <-time.After(22 * time.Minute):
					select {
					case line := <-reports:
						t.Fatalf("build did not settle on its retry clock: %s", line)
					default:
						t.Fatal("build did not settle on its retry clock")
					}
				}
				synctest.Wait()
				if tc.failedWrites == 9 {
					select {
					case line := <-reports:
						if !strings.Contains(line, "build-1") || !strings.Contains(line, "hq unavailable") {
							t.Errorf("missing the exhausted progress error in %q", line)
						}
					default:
						t.Error("the exhausted progress error was not journaled")
					}
				}
				if !slices.Equal(reportAt, tc.reportAt) {
					t.Errorf("progress sent at %v, want %v", reportAt, tc.reportAt)
				}
			})
		})
	}
}

// witness: internal/tools/review_build.go | cmp.Or(reviewRetryDelay(tries), time.Minute) → cmp.Or(reviewRetryDelay(tries), time.Hour)
// witness: internal/tools/review_build_run.go | time.Since(p.seen) > previewEndLate → time.Since(p.seen) >= previewEndLate
func TestPreviewFinish_RBFinish_ReplaysTheSameResult(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		status   int
		failures int
	}{
		{name: "answered"},
		{name: "lost answer", failures: 1},
		{name: "gateway error", status: http.StatusBadGateway, failures: 1},
		{name: "HQ unavailable", status: http.StatusServiceUnavailable, failures: 1},
		{name: "right at the release limit", status: http.StatusServiceUnavailable, failures: 8},
		{name: "HQ unavailable through every try", status: http.StatusServiceUnavailable, failures: 9},
		{name: "a malformed answer", status: http.StatusOK, failures: 1},
		{name: "request timeout", status: http.StatusRequestTimeout, failures: 1},
		{name: "HQ unavailable for an hour", status: http.StatusServiceUnavailable, failures: 65},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				result := hq.PreviewBuildFinish{TakeID: "take-1", Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead, BuiltTree: "tree"}}, Outcome: hq.PreviewBuildPassed,
					Parts: []hq.PreviewBuildPart{{PreviewPart: previewTestBinding().part, Outcome: "ok"}}}
				var recorded []byte
				var settled hq.PreviewBuildState
				attempt := 0
				client := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
					attempt++
					if req.URL.Path != "/api/mate/preview-builds/build-1/finish" {
						t.Errorf("unexpected path %s", req.URL.Path)
					}
					body, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					if recorded == nil {
						recorded = body
					} else if !slices.Equal(recorded, body) {
						t.Errorf("replayed a different Finish: %s versus %s", recorded, body)
					}
					if attempt <= tc.failures {
						if tc.status == http.StatusOK {
							return previewTestAnswer("{"), nil
						}
						if tc.status != 0 {
							return previewTestRefusal(tc.status, hqUnavailableBody), nil
						}
						settled = result.Outcome
						return nil, errors.New("the response was lost after the write")
					}
					settled = result.Outcome
					return previewTestAnswer(recordedReceipt(t, "take.passed")), nil
				})
				var waits []time.Duration
				report := previewReport{hq: client, buildID: "build-1", waits: &previewWaits{retryAt: func(ctx context.Context, at time.Time) (<-chan struct{}, error) {
					waits = append(waits, time.Until(at))
					return ringAt(ctx, at)
				}}}
				finished, err := report.complete(t.Context(), result, nil)
				delays := make([]time.Duration, 0, tc.failures)
				for i := range tc.failures {
					delays = append(delays, previewRetryWaits[min(i, len(previewRetryWaits)-1)])
				}
				if report.late() != (tc.failures > 8) {
					t.Errorf("late after %d attempts = %t", tc.failures, report.late())
				}
				if want := hq.PreviewBuildPassed; err != nil || finished.Outcome != want || settled != want || !slices.Equal(waits, delays) {
					t.Errorf("Finish settled %q, retries %v, error %v", settled, waits, err)
				}
			})
		})
	}
}

// passedSteps are the steps HQ holds of a part that passed.
func passedSteps(part string) []hq.PreviewBuildStep {
	return []hq.PreviewBuildStep{
		{Part: part, Phase: "build", State: "passed"},
		{Part: part, Phase: "deploy", State: "passed"},
		{Part: part, Phase: "health", State: "passed"},
	}
}

func linesWith(lines []string, words string) int {
	n := 0
	for _, line := range lines {
		if strings.Contains(line, words) {
			n++
		}
	}
	return n
}

// witness: internal/tools/review_build_run.go | if ctx.Err() != nil || previewFinishBlocked(err) { → if true {
// witness: internal/tools/review_build_run.go | if ctx.Err() != nil || previewFinishBlocked(err) { → if ctx.Err() != nil {
// witness: internal/tools/review_build_take.go | && !errors.As(err, &malformed) { → && (errors.As(err, &malformed) || true) {
func TestPreviewBuild_RBSettlement_ReportsTheObservedResult(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, refusal, wantReason, partOutcome string
		want                                   hq.PreviewBuildState
		stopped                                bool
	}{
		{name: "build deploy and probe pass", want: hq.PreviewBuildPassed, partOutcome: "ok"},
		{name: "a progress report refused", refusal: "progress", want: hq.PreviewBuildPassed, partOutcome: "ok"},
		{name: "a progress report answered with an empty 200", refusal: "empty", want: hq.PreviewBuildPassed, partOutcome: "ok"},
		{name: "HQ silent for ten minutes", refusal: "silent", want: hq.PreviewBuildPassed, partOutcome: "ok"},
		{name: "passing finish refused", refusal: "finish", want: hq.PreviewBuildUnavailable, wantReason: "could not finish the Preview build", partOutcome: "ok"},
		{name: "take stopped", stopped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := previewTestDeps(t)
				mock := d.client.(*platform.Mock)
				mock.WithError("GetProjectEnv", errors.New("the vault is unavailable")).WithProject(&platform.Project{ID: d.rt.ProjectID, SubdomainHost: "test.prg1.zerops.app"})
				service := previewTestPreview()
				stage := &previewPublicStage{Mock: mock, service: service, ports: service.Ports}
				d.client = stage
				const address = "http://apic7:80/ready"
				d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
					if req.Method != http.MethodGet || req.URL.String() != address {
						return nil, fmt.Errorf("unexpected health request %s %s", req.Method, req.URL)
					}
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				})
				var steps []hq.PreviewBuildStep
				var second int
				var finish hq.PreviewBuildFinish
				start := time.Now()
				hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
					if tc.refusal == "silent" && time.Since(start) < 10*time.Minute {
						return previewTestRefusal(http.StatusServiceUnavailable, hqUnavailableBody), nil
					}
					switch req.URL.Path {
					case "/api/mate/preview-builds/build-1/progress":
						next, reply := previewAnswerProgress(t, req)
						if next.Sequence == 3 {
							second++
							if tc.stopped {
								return previewTestRefusal(http.StatusConflict, hqtest.Change(t, "take.build-ended")), nil
							}
							if tc.refusal == "progress" {
								return previewTestRefusal(http.StatusBadRequest, `{"code":"invalid"}`), nil
							}
							if tc.refusal == "empty" {
								return previewTestAnswer(""), nil
							}
						}
						steps = next.Steps
						return reply, nil
					case "/api/mate/preview-builds/build-1/finish":
						var next hq.PreviewBuildFinish
						if err := readWithoutSnapshot(t, req, &next); err != nil {
							return nil, fmt.Errorf("decode Preview finish: %w", err)
						}
						if next.Outcome == hq.PreviewBuildPassed && tc.refusal == "finish" {
							return previewTestRefusal(http.StatusBadRequest, `{"code":"invalid"}`), nil
						}
						finish = next
						if finish.Outcome == hq.PreviewBuildFailed {
							return previewTestAnswer(hqtest.Change(t, "finish.failed")), nil
						}
						if finish.Outcome == hq.PreviewBuildUnavailable {
							return previewTestAnswer(recordedReceipt(t, "finish.unavailable")), nil
						}
						return previewTestAnswer(recordedReceipt(t, "take.passed")), nil
					default:
						return nil, fmt.Errorf("unexpected HQ request %s", req.URL.Path)
					}
				})
				var journal []string
				report := previewReport{hq: hqc, buildID: "build-1", waits: &previewWaits{retryAt: ringAt},
					last: hq.PreviewBuildProgress{TakeID: "take-1"}, log: func(line string) { journal = append(journal, line) }}
				source := reviewTestSource{yaml: "zerops: [{setup: api, run: {ports: [{port: 80, httpSupport: true}], healthCheck: {httpGet: {path: /ready}}}}]"}
				run := previewTestRun(t, d, &report, source)
				binding := previewTestBinding()
				result := hq.PreviewBuildFinish{TakeID: "take-1", Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead}},
					Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part, Outcome: previewNotRun}}}
				runErr := run.run(t.Context(), []previewBinding{binding}, &result)
				settled, err := report.complete(t.Context(), result, runErr)
				if tc.stopped {
					var refused *hq.RefusedError
					if !errors.As(err, &refused) || refused.Reason != "build_ended" || finish.TakeID != "" {
						t.Fatalf("stopped take received a Finish: %+v, error %v", finish, err)
					}
					return
				}
				if err != nil || settled.Outcome != tc.want || finish.Outcome != tc.want || finish.TakeID != "take-1" ||
					len(finish.Repos) != 1 || finish.Repos[0].Head != hqtest.PreviewHead || len(finish.Parts) != 1 {
					t.Fatalf("HQ received %+v, runner settled as %q, error %v", finish, settled.Outcome, err)
				}
				part := finish.Parts[0]
				active := stage.service.ActiveAppVersion
				if !reflect.DeepEqual(part.PreviewPart, binding.part) || part.Outcome != tc.partOutcome || active == nil || part.AppVersionID != active.ID {
					t.Fatalf("HQ received part %+v for the deployed candidate", part)
				}
				if tc.refusal != "silent" && !slices.Equal(steps, passedSteps("apistage")) {
					t.Errorf("HQ recorded steps %+v, want %+v", steps, passedSteps("apistage"))
				}
				if tc.want == hq.PreviewBuildPassed {
					if finish.Repos[0].BuiltTree != reviewTestTree ||
						part.Probe == nil || part.Probe.URL != address || part.Probe.Status == nil || *part.Probe.Status != http.StatusOK {
						t.Fatalf("HQ received a pass without the deployed tree or HTTP 200 probe: %+v", finish)
					}
					if tc.refusal == "empty" && second != 9 {
						t.Errorf("HQ received the report %d times after empty answers, want 9", second)
					}
					said := linesWith(journal, "write Preview progress")
					if (said == 0) != (tc.refusal == "") || tc.refusal != "silent" && said > 1 {
						t.Errorf("journal = %q, want each report HQ did not take said once", journal)
					}
					t.Logf("HQ received the passed build, deploy and HTTP %d probe for %s", *part.Probe.Status, part.AppVersionID)
					return
				}
				logged := slices.ContainsFunc(journal, func(line string) bool {
					return strings.Contains(line, "build-1") && strings.Contains(line, tc.wantReason) && strings.Contains(line, "400 invalid")
				})
				if !logged || !strings.Contains(finish.Reason, tc.wantReason) || finish.Repos[0].BuiltTree != "" || part.Probe != nil {
					t.Fatalf("HQ received failure %+v, journal %q", finish, journal)
				}
				t.Logf("HQ received %q for %s and the journal captured the reporting refusal", finish.Outcome, finish.Reason)
			})
		})
	}
}

// witness: internal/tools/review_build_watch.go | if action == previewTake && (o.turnHeld() || slices.ContainsFunc( → if action == previewTake && (slices.ContainsFunc(
func TestPreviewWatch_RBRelink_ReturnClaimsQueuedBuildsOldestFirst(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                   string
		initialDown, withStage bool
	}{
		{"HQ answers again with queued stage builds", true, true},
		{"observer starts with HQ answering", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := previewTestDeps(t)
				if tc.withStage {
					meta := &workflow.ServiceMeta{Hostname: "apidev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"},
						Stages: []topology.StageRef{{Hostname: "apistage", SetupName: "api"}}}
					if err := workflow.WriteServiceMeta(d.stateDir, meta); err != nil {
						t.Fatal(err)
					}
				}
				state := previewTestState(t, hqtest.Change(t, "state.previewBuild.queued"))
				state.Down = tc.initialDown
				const oldest, newest = "older", "newer"
				state.Mate.PreviewBuilds[0].ID = oldest
				second := state.Mate.PreviewBuilds[0]
				second.ID, second.Number, second.At = newest, 8, "2026-11-28T12:01:00Z"
				state.Mate.PreviewBuilds = append(state.Mate.PreviewBuilds, second)

				releaseOldest := make(chan struct{})
				oldestProgress := make(chan struct{})
				var mu sync.Mutex
				var claimed []string
				const takeRoot = "/api/mate/preview-builds/"
				d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/mate/recipe/mate":
						return previewTestAnswer(hqtest.Recipe(t, "tier.absent")), nil
					case takeRoot + oldest + "/take", takeRoot + newest + "/take":
						id := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, takeRoot), "/take")
						if id == oldest {
							select {
							case <-releaseOldest:
							case <-req.Context().Done():
								return nil, req.Context().Err()
							}
						}
						mu.Lock()
						defer mu.Unlock()
						if slices.Contains(claimed, id) {
							t.Errorf("repeated Take of %s", id)
							return previewTestRefusal(http.StatusConflict, hqtest.Change(t, "take.build-taken")), nil
						}
						claimed = append(claimed, id)
						receipt := recordedReceipt(t, "take.passed")
						if tc.withStage {
							receipt = hqtest.Change(t, "take.building")
						}
						return previewTestAnswer(strings.NewReplacer("build-1", id, "take-1", "take-"+id).Replace(receipt)), nil
					case takeRoot + oldest + "/progress", takeRoot + newest + "/progress":
						if req.URL.Path == takeRoot+oldest+"/progress" {
							close(oldestProgress)
						}
						<-req.Context().Done()
						return nil, req.Context().Err()
					default:
						return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
					}
				})
				changed := make(chan hq.MateRead, 1)
				ctx, cancel := context.WithCancel(t.Context())
				// The observer's goroutines write into the temp directory until they end.
				defer func() {
					cancel()
					synctest.Wait()
				}()
				o := previewObserver{read: state.read, mains: finishedMains(state.read()), deps: func(context.Context) (devGitDeps, bool) { return d, true },
					log: func(line string) { t.Log(line) }, jobs: make(map[string]*previewJob), retry: make(chan previewRetry), done: make(chan previewDone)}
				changed <- state.read()
				go o.run(ctx, changed, nil, nil)
				synctest.Wait()
				if tc.initialDown {
					if len(claimed) != 0 {
						t.Fatalf("claims while offline: %v", claimed)
					}
					state.Down = false
					o.mains.finish(state.read()) // the preview pass finished the read HQ answers
					changed <- state.read()
					synctest.Wait()
				}
				if len(claimed) != 0 {
					t.Fatalf("claimed %v while the oldest Take was pending", claimed)
				}
				close(releaseOldest)
				synctest.Wait()
				if !slices.Equal(claimed, []string{oldest, newest}) {
					t.Fatalf("claims after one wake = %v, want [%s %s]", claimed, oldest, newest)
				}
				if tc.withStage {
					select {
					case <-oldestProgress:
					case <-time.After(5 * time.Second): // it may wait for the newest build's lock first
						t.Fatal("the oldest claimed build did not reach stage progress")
					}
				}

				// A wake before HQ's replacement lands can still read the old queue.
				changed <- state.read()
				synctest.Wait()
				state.Down = true
				changed <- state.read()
				synctest.Wait()
				building := ""
				if tc.withStage {
					first := strings.NewReplacer("build-1", oldest, "take-1", "take-"+oldest).Replace(hqtest.Change(t, "state.previewBuild.building"))
					second := strings.NewReplacer("build-1", newest, "take-1", "take-"+newest).Replace(hqtest.Change(t, "state.previewBuild.building"))
					building = first + "," + second
				}
				state = previewTestState(t, building)
				changed <- state.read()
				synctest.Wait()
				if !slices.Equal(claimed, []string{oldest, newest}) {
					t.Errorf("claims after HQ answers a second time = %v, want [%s %s]", claimed, oldest, newest)
				}
			})
		})
	}
}

// witness: internal/tools/review_build_watch.go | if (woke || taken) && job.state == jobToTake { → if taken && job.state == jobToTake {
// witness: internal/tools/review_build_watch.go | if (woke || taken) && job.state == jobToTake { → if (woke || taken && !taken) && job.state == jobToTake {
func TestPreviewWatch_RBQueue_NextPassCanTakeAfterAnUnsentJob(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                                        string
		failBeforeTake, overlap, hqBusy, tookBefore bool
	}{
		{name: "HQ's state read fails before Take", failBeforeTake: true},
		{name: "HQ answers again before the unsent job exits", failBeforeTake: true, overlap: true},
		{name: "HQ stops answering after a pre-write failure", hqBusy: true},
		{name: "HQ refuses the Take"},
		{name: "HQ shows an earlier run's Take before this one's", tookBefore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := previewTestDeps(t)
				state := previewTestState(t, hqtest.Change(t, "state.previewBuild.queued"))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				finishRead := make(chan struct{})
				// The job reads the state for its callers' mains and then for
				// the Take's main: the third read is the one before Take.
				const takeRead = 3
				// The observer reads in its loop and each job reads in its own
				// goroutine, as KeepMatePreviewBuild's read is called: the
				// count and the state the fake answers from are held under mu.
				var mu sync.Mutex
				reads := 0
				read := func() hq.MateRead {
					mu.Lock()
					reads++
					if tc.tookBefore && reads == takeRead {
						state = previewTestState(t, hqtest.Change(t, "state.previewBuild.building"))
					}
					n, answer := reads, state
					mu.Unlock()
					if tc.failBeforeTake && n == takeRead {
						if tc.overlap {
							select {
							case <-finishRead:
							case <-ctx.Done():
							}
						}
						return hq.MateRead{Kind: hq.MateUnreadable, Cause: errors.New("HQ's state answer is temporarily unreadable")}
					}
					return answer.read()
				}
				changed := make(chan hq.MateRead, 1)
				took := false
				var finished atomic.Bool
				d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/mate/preview-builds/build-1/finish":
						finished.Store(true)
						return previewTestAnswer(recordedReceipt(t, "finish.passed")), nil
					case "/api/mate/preview-builds/build-1/progress":
						_, reply := previewAnswerProgress(t, req)
						return reply, nil
					case "/api/mate/recipe/mate":
						return previewTestAnswer(hqtest.Recipe(t, "tier.absent")), nil
					case "/api/mate/preview-builds/build-1/take":
						if !tc.failBeforeTake && !took {
							took = true
							if tc.hqBusy {
								return previewTestRefusal(http.StatusServiceUnavailable, hqUnavailableBody), nil
							}
							return previewTestRefusal(http.StatusConflict, hqtest.Change(t, "take.build-ended")), nil
						}
						mu.Lock()
						state = previewTestState(t, "") // HQ passed the empty stage set.
						mu.Unlock()
						return previewTestAnswer(recordedReceipt(t, "take.passed")), nil
					default:
						return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
					}
				})
				o := previewObserver{read: read, mains: finishedMains(state.read()), deps: func(context.Context) (devGitDeps, bool) { return d, true },
					log: func(line string) {
						t.Log(line)
					}, jobs: make(map[string]*previewJob), retry: make(chan previewRetry), done: make(chan previewDone)}
				changed <- read()
				go o.run(ctx, changed, nil, nil)
				synctest.Wait()
				if tc.tookBefore {
					time.Sleep(time.Hour + time.Second)
					if !finished.Load() {
						t.Error("the build HQ shows taken was not resumed")
					}
					return
				}
				down := func(is bool) {
					mu.Lock()
					defer mu.Unlock()
					state.Down = is
				}
				queued := func() int {
					mu.Lock()
					defer mu.Unlock()
					return len(state.Mate.PreviewBuilds)
				}
				if tc.hqBusy {
					down(true)
					changed <- read()
					time.Sleep(10 * time.Minute)
					synctest.Wait()
					down(false)
					time.Sleep(2 * time.Minute)
					if queued() != 0 {
						t.Error("the build was not taken when HQ answered again")
					}
					return
				}
				if queued() != 1 {
					t.Fatal("build settled on the first pass")
				}
				changed <- read()
				synctest.Wait()
				if tc.overlap {
					close(finishRead)
					synctest.Wait()
				}
				if passed := queued() == 0; passed != tc.failBeforeTake {
					t.Errorf("the queued build settled on the next pass: %t, want %t", passed, tc.failBeforeTake)
				}
			})
		})
	}
}

type previewSubmission struct {
	platform.Client
	creates int
}

func (s *previewSubmission) CreateAppVersion(ctx context.Context, id, name string) (string, error) {
	s.creates++
	return s.Client.CreateAppVersion(ctx, id, name)
}

// witness: internal/tools/review_build_watch.go | stateRead = nil → return
func TestReviewWatch_RBWatch_Ended_ContinuesReading(t *testing.T) {
	t.Parallel()
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				first, next := make(chan struct{}), make(chan struct{}, 1)
				calls, reads := 0, 0
				wake := watchMateState(ctx, func(context.Context) (<-chan struct{}, error) {
					calls++
					if calls == 1 {
						return first, nil
					}
					if fail {
						return nil, errors.New("read stopped")
					}
					return next, nil
				}, func(error) {})
				standup := make(chan struct{}, 1)
				draft := previewTestState(t, "")
				read := func() hq.MateRead { reads++; return draft.read() }
				file := mateStateTestFile(t)
				file.name(`"builds":[]`)
				stateRead := make(chan hq.MateRead, 1)
				go shareMateState(ctx, wake, file.named, file.seen(read), noBuildRead, func(string) {}, nil, []chan hq.MateRead{stateRead})
				o := previewObserver{read: read, mains: finishedMains(draft.read())}
				go o.run(ctx, stateRead, nil, standup)
				synctest.Wait()
				if reads != 1 {
					t.Fatalf("startup reads %d, want 1", reads)
				}
				file.name(`"builds":["b1"]`)
				close(first)
				synctest.Wait()
				if fail {
					standup <- struct{}{}
					synctest.Wait()
				}
				if reads != 2 {
					t.Fatalf("resumed reads %d, want 2", reads)
				}
				if !fail {
					file.name(`"builds":["b1","b2"]`)
					next <- struct{}{}
					synctest.Wait()
					if reads != 3 {
						t.Errorf("reopened reads %d, want 3", reads)
					}
				}
			})
		})
	}
}

// witness: internal/tools/review_build_watch.go | if err := read.Err(); err != nil { → if err := read.Err(); err != nil && false {
func TestPreviewWatch_RBStateRead_UnreadStateIsJournaled(t *testing.T) {
	t.Parallel()
	state := previewTestState(t, "")
	for _, tc := range []struct {
		name    string
		read    hq.MateRead
		journal string
	}{
		{"HQ unavailable", hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable", Err: errors.New("connection refused")}}, "connection refused"},
		{"undecodable answer", hq.MateRead{Cause: errors.New("decode mate: invalid state")}, "invalid state"},
		{"heard", state.read(), ""},
	} {
		var line string
		o := previewObserver{read: func() hq.MateRead { return tc.read }, mains: finishedMains(tc.read), log: func(message string) { line = message }}
		o.look(t.Context(), true, tc.read)
		if tc.journal != "" && (!strings.Contains(line, "Preview build state") || !strings.Contains(line, tc.journal)) ||
			tc.journal == "" && line != "" {
			t.Errorf("%s logged %q, want %q", tc.name, line, tc.journal)
		}
	}
}

// witness: internal/hq/self.go | AcceptedHead *string `json:"acceptedHead"` → AcceptedHead *string `json:"accepted"`
func TestPreviewState_RBWire_AcceptedHeadAndQueuedBuildAreIndependent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		accepted, builds string
		hasAcceptedHead  bool
	}{
		{"null", "", false},
		{"null", hqtest.Change(t, "state.previewBuild.queued"), false},
		{`"` + hqtest.PreviewHead + `"`, "", true},
	} {
		state := previewTestState(t, tc.builds)
		raw := `[{"number":7,"repos":[{"repo":"code","head":"` + hqtest.PreviewHead + `","acceptedHead":` + tc.accepted + `}],"branch":"feature","state":"open"}]`
		if err := json.Unmarshal([]byte(raw), &state.Mate.Changes); err != nil {
			t.Fatal(err)
		}
		current, err := state.read().State()
		if err != nil {
			t.Fatalf("the test state was not heard: %v", err)
		}
		changes, changesErr := current.Changes("")
		builds, buildsErr := current.PreviewBuilds()
		if changesErr != nil || buildsErr != nil || (changes[0].Repos[0].AcceptedHead != nil) != tc.hasAcceptedHead || len(builds) != (map[bool]int{false: 0, true: 1})[tc.builds != ""] {
			t.Errorf("state with %s and %s: %+v", tc.accepted, tc.builds, current)
		}
	}
}

// witness: internal/tools/review_build_run.go | mark := topology.PreviewMark{Number: build.Number, → mark := topology.PreviewMark{Number: build.Number + 1,
// witness: internal/tools/review_build_run.go | if mark.Of(v.app, v.change.Number) && mark.Part == part.Part && mark.Role == part.Role { → if mark.Part == part.Part && mark.Role == part.Role {
// witness: internal/tools/review_build_run.go | if err == nil || platform.IsUncertain(err) || platform.ClassOf(err) == platform.ClassUnreachable { → if err == nil || platform.ClassOf(err) == platform.ClassUnreachable {
// witness: internal/tools/review_build_run.go | part.binding.stage.ServiceStackTypeInfo.ServiceStackTypeVersionName, mark, vault, part.binding.http && !closed, max( → "nodejs@20", mark, vault, part.binding.http && !closed, max(
func TestPreviewPass_RBCreate_APartWithoutAPreviewGetsOne(t *testing.T) {
	t.Parallel()
	other := func(name string) platform.ServiceStack {
		svc := previewTestPreview()
		svc.ID, svc.Name = "other-"+name, name
		return svc
	}
	full := []platform.ServiceStack{other("apic7")}
	for i := 2; i <= 9; i++ {
		full = append(full, other(fmt.Sprintf("apic7x%d", i)))
	}
	for _, tc := range []struct {
		name     string
		services []platform.ServiceStack
		marks    map[string][]platform.ServiceEnvVar
		lost     bool
		refuse   error
		want     string // the preview's hostname, "" when the part fails in deploy
	}{
		{name: "the change has no preview of the part", want: "apic7"},
		{name: "another service holds the name", services: []platform.ServiceStack{other("apic7")}, want: "apic7x2"},
		{name: "another change has its preview of the part", services: []platform.ServiceStack{other("apic8")},
			marks: map[string][]platform.ServiceEnvVar{"other-apic8": previewTestMark(8, "apistage")}, want: "apic7"},
		{name: "a former application's change of the number has its preview of the part", services: []platform.ServiceStack{other("apic7")},
			marks: map[string][]platform.ServiceEnvVar{"other-apic7": {{Key: topology.PreviewMarkKey,
				Content: `{"number":7,"part":"apistage","role":"changed","app":"former"}`}}}, want: "apic7x2"},
		{name: "the import's answer is lost", lost: true, want: "apic7"},
		{name: "no name is free", services: full},
		{name: "Zerops refuses the import", refuse: &platform.PlatformError{Code: platform.ErrAPIError, APICode: "serviceStackNameUnavailable", Message: "refused"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			mock := d.client.(*platform.Mock).WithServices(append([]platform.ServiceStack{previewTestMain()}, tc.services...)).
				WithError("BuildAndDeployAppVersion", errors.New("the build is not this case's"))
			for id, mark := range tc.marks {
				mock.WithServiceEnv(id, mark)
			}
			project := &previewProject{Mock: mock, lost: tc.lost, refuse: tc.refuse}
			d.client = project
			report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				_, reply := previewAnswerProgress(t, req)
				return reply, nil
			}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
			run := previewTestRun(t, d, &report, reviewTestSource{yaml: "zerops: [{setup: api}]"})
			binding := previewTestBinding()
			binding.http = true
			parts := []previewPart{{binding: binding, result: &hq.PreviewBuildPart{PreviewPart: binding.part}}}
			// Zerops lists the service of a lost answer only after two more
			// passes.
			for pass := range 3 {
				if pass == 2 {
					project.reveal()
				}
				if err := run.pass(t.Context(), parts); err != nil {
					t.Fatal(err)
				}
			}
			result := parts[0].result
			if tc.want == "" {
				if result.Outcome != reviewOutcomeFailed || result.Phase != reviewPhaseDeploy || result.Service != "" {
					t.Errorf("part = %+v, want it failed in deploy", result)
				}
				return
			}
			mark := topology.PreviewMark{Number: 7, Part: "apistage", Role: topology.PreviewChanged, App: "app"}.Encode()
			want := []previewImport{{Hostname: tc.want, Type: "nodejs@22", MinContainers: 1, MaxContainers: 1,
				EnableSubdomainAccess: true, EnvVariables: map[string]string{topology.PreviewMarkKey: mark}}}
			if result.Service != tc.want || !reflect.DeepEqual(project.imports, want) {
				t.Errorf("part on %q after the imports %+v, want one import %+v", result.Service, project.imports, want)
			}
		})
	}
}

// witness: internal/tools/review_build_run.go | if !mark.Of(r.app, r.work.build.Number) || !slices.ContainsFunc → if !slices.ContainsFunc
// witness: internal/tools/review_build_run.go | return p.Part == mark.Part && p.Role == mark.Role }) { → return p.Part == mark.Part }) {
// witness: internal/tools/review_build_run.go | if !mark.Of(r.app, r.work.build.Number) || !slices.ContainsFunc(r.set, → if !mark.Of(r.app, r.work.build.Number) || false && !slices.ContainsFunc(r.set,
// witness: internal/tools/review_build_run.go | if address := ops.BuildSubdomainURL(row.Host, r.subdomainHost, port.Port); address != "" { → if address := ops.BuildSubdomainURL(mark.Part, r.subdomainHost, port.Port); address != "" {
// witness: internal/ops/public_address.go | return subdomainHost + "." + domain → return subdomainHost
func TestPreviewRun_RBWired_EachPoolNamesThePartAsTheChangeRunsIt(t *testing.T) {
	t.Parallel()
	service := func(name string, port int) platform.ServiceStack {
		return platform.ServiceStack{ID: name, Name: name, Ports: []platform.Port{{Port: port, Scheme: "http"}}}
	}
	preview := func(name string, number int, part string, role topology.PreviewRole) ops.PreviewService {
		return ops.PreviewService{Service: service(name, 80), Mark: topology.PreviewMark{Number: number, Part: part, Role: role}}
	}
	// oldc7 is a preview of a part the set no longer holds, docsc7 one of
	// docsstage as a caller while the set changes it.
	previews := []ops.PreviewService{
		preview("apic7", 7, "apistage", topology.PreviewChanged),
		preview("webc7", 7, "webstage", topology.PreviewChanged),
		preview("adminc7", 7, "adminstage", topology.PreviewCaller),
		preview("authc8", 8, "authstage", topology.PreviewChanged),
		preview("oldc7", 7, "oldstage", topology.PreviewChanged),
		preview("docsc7", 7, "docsstage", topology.PreviewCaller),
	}
	services := make([]platform.ServiceStack, 0, 6+len(previews))
	services = append(services, service("apistage", 3000), service("webstage", 80), service("adminstage", 80), service("authstage", 80),
		service("oldstage", 80), service("docsstage", 80))
	for _, p := range previews {
		services = append(services, p.Service)
	}
	// The project's subdomain host is a bare label; its domain is the one
	// apistage advertises.
	services[0].SubdomainAccess = true
	d := previewTestDeps(t)
	d.client = platform.NewMock().WithProject(&platform.Project{ID: "project", SubdomainHost: "test"}).WithServices(services).
		WithServiceEnv("apistage", []platform.ServiceEnvVar{{Key: "zeropsSubdomain", Content: "https://apistage-test-3000.prg1.zerops.app"}})
	build := previewTestState(t, hqtest.Change(t, "state.previewBuild.building")).Mate.PreviewBuilds[0]
	run := previewRunOf(t.Context(), d, &previewWork{app: "app", build: build}, build.Repos, nil, nil)
	run.view = previewView{services: services, previews: previews, change: run.work.build}
	in := func(part string, role topology.PreviewRole) hq.PreviewPart {
		return hq.PreviewPart{Part: part, Role: role}
	}
	run.set = []hq.PreviewPart{in("apistage", topology.PreviewChanged), in("webstage", topology.PreviewChanged),
		in("adminstage", topology.PreviewCaller), in("authstage", topology.PreviewChanged), in("docsstage", topology.PreviewChanged)}
	run.stages = map[string]*platform.ServiceStack{}
	for i := range services[:6] {
		run.stages[services[i].Name] = &services[i]
	}
	for value, want := range map[string]string{
		"http://oldstage/":                           "http://oldstage/",
		"http://docsstage/":                          "http://docsstage/",
		"http://apistage:3000":                       "http://apic7:3000",
		"https://apistage-test-3000.prg1.zerops.app": "https://apic7-test-3000.prg1.zerops.app",
		"adminstage":                                 "adminc7",
		"http://webstage/":                           "http://webc7/",
		"https://authstage-test.prg1.zerops.app":     "https://authstage-test.prg1.zerops.app",
	} {
		if got := run.wire(value); got != want {
			t.Errorf("wire(%q) = %q, want %q", value, got, want)
		}
	}
}

// witness: internal/tools/review_build_run.go | if part.svc.Status.Stands() == platform.RunStopped { → if false {
func TestPreviewPass_RBStarted_AStoppedPreviewStartsBeforeItsSubmit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status string
		want   []string
	}{
		{"STOPPED", []string{"start preview", "submit preview"}},
		{"ACTIVE", []string{"submit preview"}},
		{"READY_TO_DEPLOY", []string{"submit preview"}},
	} {
		t.Run(tc.status, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			preview := previewTestPreview()
			preview.Status = platform.ReadServiceStatus(tc.status)
			mock := previewTestServices(d.client.(*platform.Mock), preview).WithError("BuildAndDeployAppVersion", errors.New("the build is not this case's"))
			project := &previewProject{Mock: mock}
			d.client = project
			report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				_, reply := previewAnswerProgress(t, req)
				return reply, nil
			}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
			run := previewTestRun(t, d, &report, reviewTestSource{yaml: "zerops: [{setup: api}]"})
			if _, _, err := previewTestPass(t, &run, previewTestBinding(), partUnread); err != nil {
				t.Fatal(err)
			}
			if got := project.seen(); !slices.Equal(got, tc.want) {
				t.Errorf("a %s preview saw %q, want %q", tc.status, got, tc.want)
			}
		})
	}
}

// previewTestValues gives apistage's main's preview the own variables vault
// as Zerops answers them, run repository code's zerops.yaml at the build's
// revision, as read already, and its set: apistage and webstage, both
// changed.
func previewTestValues(run *previewRun, mock *platform.Mock, vault []platform.ServiceEnvVar, zeropsYaml string) {
	from, _ := repoOf(run.repos, "code")
	mock.WithServiceEnv("main", vault)
	run.set = []hq.PreviewPart{previewTestBinding().part, {Repo: "code", Part: "webstage", Role: topology.PreviewChanged}}
	run.values = &previewValues{d: run.d, yaml: map[hq.BuildRepo]string{from: zeropsYaml}, vault: map[string][]platform.ServiceEnvVar{}}
}

// previewTestWebstage is the part webstage's main's preview and change #7's
// preview of it, webc7, marked.
func previewTestWebstage(mock *platform.Mock) []platform.ServiceStack {
	web, preview := previewTestMain(), previewTestMain()
	web.ID, web.Name, preview.ID, preview.Name = "web", "webstage", "webc7", "webc7"
	mock.WithServiceEnv("webc7", previewTestMark(7, "webstage"))
	return []platform.ServiceStack{web, preview}
}

// previewTestVault is apistage's own vault as a project-scoped key reads it:
// a value pointing at webstage, a secret the platform masks, a name its
// setup's run.envVariables also gives, a system variable and zcp's own.
var previewTestVault = []platform.ServiceEnvVar{
	{Key: "WEB_URL", Content: "http://webstage"},
	{Key: "TOKEN", Content: platform.MaskedEnvValue, Sensitive: true},
	{Key: "PORT", Content: "80"},
	{Key: "hostname", Content: "apistage", Type: platform.ServiceEnvSystem},
	{Key: "ZCP_OWN", Content: "zcp"},
}

// witness: internal/ops/preview_service.go | for _, v := range vault { → for _, v := range vault[:0] {
// witness: internal/tools/review_build_run.go | vault := ops.PreviewVault(b.part.Part, rows, keys, r.wire) → vault := ops.PreviewVault(b.part.Part, rows, keys, func(v string) string { return v })
// witness: internal/ops/preview_service.go | Value: "${" + host + "_" + row.Key + "}" → Value: ""
// witness: internal/ops/preview_service.go | strings.HasPrefix(row.Key, "ZCP_") || setupKeys[row.Key] { → strings.HasPrefix(row.Key, "ZCP_") {
func TestPreviewImport_RBVault_ThePartsOwnValuesReachItsPreviewWired(t *testing.T) {
	t.Parallel()
	d := previewTestDeps(t)
	mock := d.client.(*platform.Mock)
	mock.WithServices(append([]platform.ServiceStack{previewTestMain()}, previewTestWebstage(mock)...)).
		WithError("BuildAndDeployAppVersion", errors.New("the build is not this case's"))
	project := &previewProject{Mock: mock}
	d.client = project
	report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
		_, reply := previewAnswerProgress(t, req)
		return reply, nil
	}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
	run := previewTestRun(t, d, &report, reviewTestSource{yaml: "zerops: [{setup: api}]"})
	previewTestValues(&run, mock, previewTestVault, "zerops: [{setup: base, run: {envVariables: {PORT: '3000', WEB_URL: 'http://base'}}}, {setup: api, extends: base, run: {envVariables: {WEB_URL: null}}}]")
	if _, _, err := previewTestPass(t, &run, previewTestBinding(), partUnread); err != nil {
		t.Fatal(err)
	}
	mark := topology.PreviewMark{Number: 7, Part: "apistage", Role: topology.PreviewChanged, App: "app"}.Encode()
	want := []previewImport{{Hostname: "apic7", Type: "nodejs@22", MinContainers: 1, MaxContainers: 1,
		EnvVariables: map[string]string{topology.PreviewMarkKey: mark},
		Vault:        map[string]previewVaultItem{"WEB_URL": {Value: "http://webc7"}, "TOKEN": {Value: "${apistage_TOKEN}", Sensitive: true}}}}
	if !reflect.DeepEqual(project.imports, want) {
		t.Errorf("imports %+v, want %+v", project.imports, want)
	}
}

// witness: internal/tools/review_build_run.go | vault = append(vault, brought...) → vault = append(vault, brought[:0]...)
// witness: internal/tools/review_build_values.go | held = append(held, row.Key) → held = append(held, row.Key[:0])
// witness: internal/tools/review_build_values.go | shared = append(shared, row.Key) → shared = append(shared, row.Key[:0])
// witness: internal/tools/review_build_values.go | return bundle.SetupRunKeys(body, setup), nil → return bundle.SetupRunKeys(body, "-"+setup), nil
// witness: internal/tools/review_build_values.go | if !strings.Contains(value, "<@") { → if true {
func TestPreviewVault_RBPool_AValueTheMergeBringsReachesThePreview(t *testing.T) {
	t.Parallel()
	d := previewTestDeps(t)
	mock := d.client.(*platform.Mock)
	pool := previewTestMain()
	pool.ID, pool.Name, pool.ServiceStackTypeInfo.ServiceStackTypeVersionName = "pool", "apipool", "swarm@1"
	mock.WithServices(append([]platform.ServiceStack{previewTestMain(), pool}, previewTestWebstage(mock)...)).
		WithProjectEnv([]platform.ProjectEnvVar{{Key: "SHARED", Content: "project"}}).
		WithServiceEnv("pool", []platform.ServiceEnvVar{
			{Key: "RETURN_DAYS", Content: "30"},
			{Key: "MAIL_KEY", Content: platform.MaskedEnvValue, Sensitive: true},
			{Key: "GIT_TOKEN", Content: platform.MaskedEnvValue, Sensitive: true},
			{Key: "ONLY_HERE", Content: "x"},
		})
	tier := `#zeropsPreprocessor=on
services:
  - hostname: apistage
    type: nodejs@22
    vault:
      RETURN_DAYS: 30
      WEB_URL: http://elsewhere
      SHARED: tier
      PORT: 1
      MAIL_KEY: <@generateRandomString(<32>)>
      NOT_HERE: <@generateRandomString(<32>)>
`
	report := previewReport{buildID: "build-1"}
	run := previewTestRun(t, d, &report, reviewTestSource{yaml: "zerops: [{setup: api}]"})
	previewTestValues(&run, mock, []platform.ServiceEnvVar{{Key: "WEB_URL", Content: "http://webstage"}}, "zerops: [{setup: api, run: {envVariables: {PORT: 3000}}}]")
	run.values.pools = map[string]string{"apistage": "apipool"}
	run.values.tiers = map[string]string{"group-head": tier}
	run.repos = append(slices.Clone(run.repos), hq.BuildRepo{Repo: hq.RecipeRepo, Head: "group-head"})

	got, err := run.vault(t.Context(), previewTestBinding())

	want := []ops.PreviewVaultValue{
		{Key: "WEB_URL", Value: run.wire("http://webstage")},
		{Key: "MAIL_KEY", Value: "${apipool_MAIL_KEY}", Sensitive: true, Shared: true},
		{Key: "RETURN_DAYS", Value: "30"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("the preview's vault = %+v, %v, want %+v", got, err, want)
	}
}

// witness: internal/tools/review_build_run.go | err = ops.ApplyPreviewVault(ctx, r.d.client, part.svc.ID, vault) → err = ops.ApplyPreviewVault(ctx, r.d.client, part.svc.ID, vault[:0])
// witness: internal/ops/preview_service.go | case keep && !row.Masked && row.Content == v.Value && row.Sensitive == v.Sensitive, → case keep && !row.Masked && row.Sensitive == v.Sensitive,
// witness: internal/ops/preview_service.go | (v.Shared || v.Drawn) && row.Sensitive: → (v.Shared || v.Drawn) && false:
func TestPreviewBuild_RBVaultAgain_EachBuildAppliesTheVaultsValuesAgain(t *testing.T) {
	t.Parallel()
	d := previewTestDeps(t)
	mock := d.client.(*platform.Mock)
	preview := previewTestPreview()
	mock.WithServices(append([]platform.ServiceStack{previewTestMain(), preview}, previewTestWebstage(mock)...)).
		WithServiceEnv("preview", append(previewTestMark(7, "apistage"),
			platform.ServiceEnvVar{ID: "held-web", Key: "WEB_URL", Content: "http://webstage"},
			platform.ServiceEnvVar{ID: "held-gone", Key: "GONE", Content: "removed from the vault"},
			platform.ServiceEnvVar{ID: "held-token", Key: "TOKEN", Content: platform.MaskedEnvValue, Sensitive: true})).
		WithError("BuildAndDeployAppVersion", errors.New("the build is not this case's"))
	d.client = &previewProject{Mock: mock}
	report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
		_, reply := previewAnswerProgress(t, req)
		return reply, nil
	}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
	run := previewTestRun(t, d, &report, reviewTestSource{yaml: "zerops: [{setup: api}]"})
	previewTestValues(&run, mock, []platform.ServiceEnvVar{{Key: "WEB_URL", Content: "http://webstage"}, {Key: "ADDED", Content: "since the import"},
		{Key: "TOKEN", Content: platform.MaskedEnvValue, Sensitive: true}}, "zerops: [{setup: api}]")
	if _, _, err := previewTestPass(t, &run, previewTestBinding(), partUnread); err != nil {
		t.Fatal(err)
	}
	held, _ := mock.GetServiceEnv(t.Context(), "preview")
	got := map[string]string{}
	for _, row := range held {
		got[row.Key] = row.Content
	}
	// The shared secret, masked on the preview too, is kept as written.
	want := map[string]string{topology.PreviewMarkKey: previewTestMark(7, "apistage")[0].Content, "WEB_URL": "http://webc7", "ADDED": "since the import",
		"TOKEN": platform.MaskedEnvValue}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the preview holds %v, want %v", got, want)
	}
}

// witness: internal/tools/review_build_take.go | && !hqWaitsForMateUpdate(err) →
// witness: internal/tools/review_build_run.go | r.report.deleteUntaken(ctx, r.d, r.work, *result) → _ = result
// witness: internal/tools/review_build_run.go | 	if p.late() { → 	if false {
// witness: internal/tools/review_build_run.go | 	if p.late() { → 	if true {
// witness: internal/tools/review_build_run.go | 		_ = ops.ForgetVersionPages(ctx, d.stateDir, preview.Service.ID) → 		_ = preview
// witness: internal/tools/review_build_run.go | if mark.Number != work.build.Number || taken → if taken
// witness: internal/tools/review_build_run.go | taken && !mark.Elsewhere(work.app) { → taken {
// witness: internal/tools/review_build_run.go | taken := end.Outcome != hq.PreviewBuildPassed || → taken := false ||
func TestPreviewBuild_RBShrank_APassDeletesThePreviewsOfUntakenParts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		status  string
		want    hq.PreviewBuildState
		deleted []string
		silent  string // HQ's refusal of every report once the part passed
	}{
		{"passed", platform.AppVersionStatusActive.String(), hq.PreviewBuildPassed, []string{"worker", "former"}, ""},
		{"failed", platform.BuildStatusBuildFailed.String(), hq.PreviewBuildFailed, []string{"former"}, ""},
		{"passed while HQ is away", platform.AppVersionStatusActive.String(), hq.PreviewBuildPassed, nil, hqUnavailableBody},
		{"passed while HQ is away for five minutes", platform.AppVersionStatusActive.String(), hq.PreviewBuildPassed, []string{"worker", "former"}, hqUnavailableBody},
		{"passed while HQ waits for the Mate's update", platform.AppVersionStatusActive.String(), hq.PreviewBuildPassed, nil, hqNeedsUpdateBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := previewTestDeps(t)
				api, worker, other, former := previewTestPreview(), previewTestPreview(), previewTestPreview(), previewTestPreview()
				former.ID, former.Name = "former", "formerc7"
				api.Ports, worker.ID, worker.Name, other.ID, other.Name = nil, "worker", "workerc7", "other", "workerc8"
				process := reviewTestProcess(previewTestVersion, platform.ProcessStatusFinished)
				if tc.status != platform.AppVersionStatusActive.String() {
					process.Status = platform.ProcessStatusFailed
				} else {
					api.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "version"}
				}
				mock := previewTestServices(d.client.(*platform.Mock), api, worker, other, former).
					WithServiceEnv("former", []platform.ServiceEnvVar{{Key: topology.PreviewMarkKey,
						Content: topology.PreviewMark{Number: 7, Part: "apistage", Role: topology.PreviewChanged, App: "former"}.Encode()}}).
					WithServiceEnv("worker", previewTestMark(7, "workerstage")).
					WithServiceEnv("other", previewTestMark(8, "workerstage")).
					WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: "version", Status: platform.ReadVersionStatus(tc.status)}}).
					WithProjectProcesses([]platform.Process{process})
				if err := ops.RecordVersionPages(t.Context(), d.stateDir, "worker", "worker", ops.CommitDeployResult{AppVersionID: "v", PageFile: new(string)}); err != nil {
					t.Fatal(err)
				}
				project := &previewProject{Mock: mock}
				d.client = project
				start := time.Now()
				report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
					time.Sleep(time.Second) // an answer takes time, so W3's tries last longer than their waits
					sent, reply := previewAnswerProgress(t, req)
					if strings.HasSuffix(tc.name, "five minutes") && time.Since(start) > 5*time.Minute {
						return reply, nil
					}
					if tc.silent != "" && slices.ContainsFunc(sent.Steps, func(s hq.PreviewBuildStep) bool { return s.Phase == previewPhaseHealth && s.State == previewPassed }) {
						status := http.StatusServiceUnavailable
						if tc.silent == hqNeedsUpdateBody {
							status = http.StatusConflict
						}
						return previewTestRefusal(status, tc.silent), nil
					}
					return reply, nil
				}), buildID: "build-1", waits: &previewWaits{retryAt: ringAt}, last: hq.PreviewBuildProgress{TakeID: "take-1"}}
				run := previewTestRun(t, d, &report, reviewTestSource{yaml: "zerops: [{setup: api}]"})
				binding := previewTestBinding()
				result := hq.PreviewBuildFinish{TakeID: "take-1", Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead}}, Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part, Outcome: previewNotRun}}}
				if err := run.run(t.Context(), []previewBinding{binding}, &result); err != nil {
					t.Fatal(err)
				}
				if result.Outcome != tc.want || !slices.Equal(project.deleted, tc.deleted) {
					t.Errorf("a %s build deleted %q, want %q", result.Outcome, project.deleted, tc.deleted)
				}
				pages, err := ops.ReadVersionPages(d.stateDir)
				if err != nil {
					t.Fatal(err)
				}
				if _, kept := pages["worker"]; kept == slices.Contains(tc.deleted, "worker") {
					t.Errorf("a %s build keeps the pages of worker's versions = %v", result.Outcome, kept)
				}
			})
		})
	}
}

// A Mate left its application and came back: change #7's preview, which an
// earlier zcp marked without an application, is proven its own again by the
// build that puts this application's version on it, and by nothing before.
//
// witness: internal/tools/review_build_run.go | if part.mark.App == "" { → if false {
// witness: internal/ops/preview_service.go | mark.App = app → mark.App = ""
// witness: internal/tools/review_build_run.go | return part.wait(probeUnverified, "could not mark the preview as this application's: "+previewReason(err.Error())), nil → _ = err
func TestPreviewBuild_RBNAMED_TheBuildNamesItsApplicationInAnUnmarkedPreview(t *testing.T) {
	t.Parallel()
	const refused = "refused, then taken"
	for _, tc := range []struct {
		name, status string
		want         []string // the mark's application after each pass
	}{
		{"passed", platform.AppVersionStatusActive.String(), []string{"app"}},
		{"failed", platform.BuildStatusBuildFailed.String(), []string{""}},
		{refused, platform.AppVersionStatusActive.String(), []string{"", "app"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			preview := previewTestPreview()
			preview.Ports = nil
			process := reviewTestProcess(previewTestVersion, platform.ProcessStatusFinished)
			if tc.name == "failed" {
				process.Status = platform.ProcessStatusFailed
			} else {
				preview.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "version", Created: "2026-12-20T10:00:00Z"}
			}
			mark := topology.PreviewMark{Number: 7, Part: "apistage", Role: topology.PreviewChanged}
			mock := previewTestServices(d.client.(*platform.Mock), preview).
				WithServiceEnv("preview", []platform.ServiceEnvVar{{ID: "mark", Key: topology.PreviewMarkKey, Content: mark.Encode()}}).
				WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: "version", Status: platform.ReadVersionStatus(tc.status)}}).
				WithProjectProcesses([]platform.Process{process})
			d.client = &previewProject{Mock: mock}
			report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				_, reply := previewAnswerProgress(t, req)
				return reply, nil
			}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
			run := previewTestRun(t, d, &report, reviewTestSource{yaml: "zerops: [{setup: api}]"})
			returned := []workflow.HQChange{{AppID: "app", Number: 7, RecordedAt: "2026-12-20T11:00:00Z"}}
			for i, want := range tc.want {
				mock.WithError("UpdateServiceEnvVar", nil)
				if tc.name == refused && i == 0 {
					mock.WithError("UpdateServiceEnvVar", errors.New("Zerops did not answer"))
				}
				part, state, err := previewTestPass(t, &run, previewTestBinding(), partSubmitted)
				if err != nil {
					t.Fatal(err)
				}
				rows, _ := mock.GetServiceEnv(t.Context(), "preview")
				got, ok := topology.ParsePreviewMark(rows[0].Content)
				mark.App = want
				if !ok || got != mark || len(rows) != 1 || rows[0].ID != "mark" {
					t.Errorf("pass %d left the variables %+v, want the one mark %+v", i, rows, mark)
				}
				if passed := state == partPassed; passed != (want == "app") {
					t.Errorf("pass %d left the part %v (%+v), want it passed only with its mark", i, state, part)
				}
				if own := ownPreview(returned, "app", ops.PreviewService{Service: preview, Mark: got}); own != (want == "app") {
					t.Errorf("pass %d: the preview is the Mate's own = %t", i, own)
				}
			}
		})
	}
}

// finishedMains is the order of a preview pass that finished read.
func finishedMains(read hq.MateRead) *PreviewMains {
	mains := NewPreviewMains()
	mains.finish(read)
	return mains
}

// witness: internal/tools/preview_pass.go | if finished[repo] != main { → if finished[repo] != main && finished[repo] != "" {
func TestPreviewMains_RBMainsFirst_TakeWaitsForThePassOnTheReadsMains(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		wanted, finished map[string]string
		settled          bool
	}{
		{"the pass finished the same mains", map[string]string{"api": "a2", "web": "w1"}, map[string]string{"api": "a2", "web": "w1"}, true},
		{"a merge moved api's main past the pass", map[string]string{"api": "a2", "web": "w1"}, map[string]string{"api": "a1", "web": "w1"}, false},
		{"no pass finished yet", map[string]string{"api": "a2"}, map[string]string{}, false},
		{"a repository without a main waits for nothing", map[string]string{}, map[string]string{"api": "a1"}, true},
	} {
		if got := mainsSettled(tc.wanted, tc.finished); got != tc.settled {
			t.Errorf("%s: settled %t, want %t", tc.name, got, tc.settled)
		}
	}
}

// The heads and mains of change #7 built across the repositories code and
// web, with admin a repository it leaves alone.
const (
	twoReposCodeHead  = "1111111111111111111111111111111111111111"
	twoReposWebHead   = "2222222222222222222222222222222222222222"
	twoReposCodeMain  = "3333333333333333333333333333333333333333"
	twoReposWebMain   = "4444444444444444444444444444444444444444"
	twoReposAdminMain = "5555555555555555555555555555555555555555"
	twoReposCodeTree  = "6666666666666666666666666666666666666666"
	twoReposWebTree   = "7777777777777777777777777777777777777777"
)

// previewMainsAt is each repository's main a part set chosen on state names.
func previewMainsAt(t *testing.T, state previewStateFixture) map[string]string {
	t.Helper()
	at, err := queueMains(state.read())
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// previewTwoReposState is the Mate's state with change #7's build queued
// across code and web, and each repository's main.
func previewTwoReposState() previewStateFixture {
	app, codeMain, webMain, adminMain := "app", twoReposCodeMain, twoReposWebMain, twoReposAdminMain
	build := hq.PreviewBuild{ID: "build-1", Number: 7, Origin: hq.PreviewBuildAccept, State: hq.PreviewBuildQueued,
		Repos: []hq.BuildRepo{{Repo: "code", Head: twoReposCodeHead}, {Repo: "web", Head: twoReposWebHead}}}
	return previewStateFixture{Mate: &hq.MateFacts{AppID: &app, PreviewBuilds: []hq.PreviewBuild{build},
		Repos: []hq.MateRepo{{Name: "code", MainHead: &codeMain}, {Name: "web", MainHead: &webMain}, {Name: "admin", MainHead: &adminMain}}}}
}

// twoReposTaken is each repository of change #7's build with its queued head
// and the main a take names for it.
var twoReposTaken = []hq.BuildRepo{{Repo: "code", Head: twoReposCodeHead, Main: twoReposCodeMain}, {Repo: "web", Head: twoReposWebHead, Main: twoReposWebMain}}

// witness: internal/tools/review_build_take.go | repos[i] = hq.BuildRepo{Repo: r.Repo, Head: r.Head, Main: previewMain(read, r.Repo)} → repos[i] = hq.BuildRepo{Repo: r.Repo, Head: r.Head, Main: previewMain(read, build.Repos[0].Repo)}
func TestPreviewTake_RBTakeRepos_EachRepositoryWithItsHeadAndMain(t *testing.T) {
	t.Parallel()
	state := previewTwoReposState()
	work := previewTestWork(state, state.Mate.PreviewBuilds[0])
	var got hq.PreviewBuildTake
	client := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
		if err := json.NewDecoder(req.Body).Decode(&got); err != nil {
			return nil, err
		}
		return previewTestAnswer(hqtest.Change(t, "take.building")), nil
	})
	take := hq.PreviewBuildTake{Parts: []hq.PreviewTakePart{{PreviewPart: previewTestBinding().part}}}
	if _, err := previewTakeReceipt(t.Context(), client, work, &take, previewMainsAt(t, state)); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Repos, twoReposTaken) {
		t.Fatalf("Take repos = %+v, want %+v", got.Repos, twoReposTaken)
	}
}

// witness: internal/tools/review_build_run.go | own, _ := repoOf(r.repos, b.part.Repo) → own := r.repos[0]
func TestPreviewRun_RBRepoSource_EachPartBuildsFromItsOwnRepositorysHeadOnItsMain(t *testing.T) {
	t.Parallel()
	state := previewTwoReposState()
	code, web := reviewTestSource{yaml: "code"}, reviewTestSource{yaml: "web"}
	run := previewRun{work: &previewWork{app: "app", build: state.Mate.PreviewBuilds[0]},
		previewSources: previewSources{repos: twoReposTaken, merged: map[string]ops.DeploySource{"code": code, "web": web}}}
	for _, tc := range []struct {
		repo, part, head, main string
		source                 ops.DeploySource
	}{
		{"code", "apistage", twoReposCodeHead, twoReposCodeMain, code},
		{"web", "webstage", twoReposWebHead, twoReposWebMain, web},
	} {
		binding := previewBinding{part: hq.PreviewPart{Repo: tc.repo, Part: tc.part, Role: topology.PreviewChanged}}
		if got, want := run.candidate(binding), previewCandidateName("build-1", tc.main, tc.head); got != want {
			t.Errorf("%s candidate = %s, want %s from its own head on its own main", tc.part, got, want)
		}
		if got := run.commit(binding); got != tc.head {
			t.Errorf("%s commit = %s, want %s", tc.part, got, tc.head)
		}
		if got := run.source(binding); got != tc.source {
			t.Errorf("%s source = %+v, want its repository's", tc.part, got)
		}
	}
}

// witness: internal/tools/review_build_run.go | tree := read[repos[i].Repo] → tree := read[repos[0].Repo]
func TestPreviewFinish_RBFinishRepos_EachRepositoryWithItsHeadAndBuiltTree(t *testing.T) {
	t.Parallel()
	run := previewRun{trees: map[string]string{"code": twoReposCodeTree, "web": twoReposWebTree}}
	result := hq.PreviewBuildFinish{TakeID: "take-1", Repos: previewFinishRepos(previewTwoReposState().Mate.PreviewBuilds[0]), Outcome: hq.PreviewBuildPassed, Parts: []hq.PreviewBuildPart{}}
	if why, err := run.builtTrees(t.Context(), run.trees, result.Repos); why != "" || err != nil {
		t.Fatal("the built trees were not read")
	}
	body, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	want := `"repos":[{"repo":"code","head":"` + twoReposCodeHead + `","builtTree":"` + twoReposCodeTree + `"},{"repo":"web","head":"` + twoReposWebHead + `","builtTree":"` + twoReposWebTree + `"}]`
	if !strings.Contains(string(body), want) {
		t.Fatalf("Finish = %s, want %s", body, want)
	}
}

// witness: internal/tools/review_build_take.go | if row == nil || row.MainHead == nil { → if row == nil {
// witness: internal/tools/review_build_take.go | unwired = append(unwired, previewUnwiredLine(repo, reviewStages(metas, app, repo), row == nil)) → unwired = append(unwired, repo)
func TestPreviewParts_RBCallerNoMain_ARepositoryWithoutAMainGoesUnwired(t *testing.T) {
	t.Parallel()
	pooled := func(pool, repo, stage, setup string) *workflow.ServiceMeta {
		return &workflow.ServiceMeta{Hostname: pool, HQ: &workflow.HQRepoRef{AppID: "app", Repo: repo},
			DevPool: &workflow.DevPoolRef{ServiceID: "svc-" + pool}, Stages: []topology.StageRef{{Hostname: stage, SetupName: setup}}}
	}
	metas := []*workflow.ServiceMeta{pooled("apipool", "code", "apistage", "api"), pooled("webpool", "web", "webstage", "web"),
		pooled("adminpool", "admin", "adminstage", "admin"), pooled("legacypool", "legacy", "legacystage", "legacy")}
	state := previewTwoReposState()
	state.Mate.Repos[2].MainHead = nil // admin: HQ holds no main of it yet; legacy: HQ does not know it
	client := previewTestHQ(t, func(*http.Request) (*http.Response, error) {
		return previewTestAnswer(hqtest.Recipe(t, "tier.absent")), nil
	})
	got, unwired, err := (&previewInventory{}).previewAppParts(t.Context(), client, "app", state.Mate.PreviewBuilds[0], state.read(), metas)
	if err != nil || len(got) != 2 || len(unwired) != 2 {
		t.Fatalf("parts = %+v, unwired = %q, %v; want code's and web's parts and two lines", got, unwired, err)
	}
	for i, want := range []string{"parts adminstage of repository admin are not wired as callers: HQ holds no main of it yet", "parts legacystage of repository legacy are not wired as callers: HQ does not know that repository"} {
		if !strings.HasPrefix(unwired[i], want) {
			t.Errorf("unwired[%d] = %q, want it to start %q", i, unwired[i], want)
		}
	}
}

// witness: internal/tools/review_build_values.go | if in.Changed(hq.PartRef{Repo: part.Repo, Part: part.Part}) { → if true {
// witness: internal/tools/review_build_values.go | values.Values = read.Values → if err == nil { values.Values = read.Values }
// witness: internal/tools/review_build_values.go | if part.caller { → if false {
// witness: internal/tools/review_build_take.go | if _, covered := build.In(repo); err != nil && !covered { → if _, covered := build.In(repo); false && !covered {
func TestPreviewTake_RBUnread_APartOutsideTheChangeThatCannotBeReadPointsAtNothing(t *testing.T) {
	t.Parallel()
	t.Run("values", func(t *testing.T) {
		t.Parallel()
		code := hq.BuildRepo{Repo: "code", Head: "head", Main: "main"}
		services := []platform.ServiceStack{{ID: "apistage", Name: "apistage"}, {ID: "adminstage", Name: "adminstage"}}
		values := newPreviewValues(devGitDeps{rt: runtime.Info{ProjectID: "project"}, client: platform.NewMock().
			WithProject(&platform.Project{ID: "project"}).WithServices(services).
			WithError("GetServiceEnv", errors.New("the variables did not answer"))}, "app", nil)
		values.yaml = map[hq.BuildRepo]string{code: "zerops: [{setup: api}]", {Repo: "admin", Main: "admin-main"}: "zerops: [{setup: admin}]"}
		all := []hq.PreviewPart{{Repo: "code", Part: "apistage", Setup: "api"}, {Repo: "admin", Part: "adminstage", Setup: "admin"}}
		mainOf := func(string) string { return "admin-main" }
		// apistage's variables were read; adminstage's do not answer.
		values.vault["apistage"] = nil
		got, unread, err := values.affected(t.Context(), all, []hq.BuildRepo{code}, ops.Affecting{}, mainOf)
		want := []hq.PreviewPart{{Repo: "code", Part: "apistage", Setup: "api", Role: topology.PreviewChanged}}
		if err != nil || !reflect.DeepEqual(got, want) || len(unread) != 1 || !strings.Contains(unread[0], "part adminstage of repository admin") {
			t.Fatalf("part set %+v, unread %q, %v; want apistage alone and adminstage named", got, unread, err)
		}
		// A part whose setup calls the changed one is known as a caller.
		values.yaml[hq.BuildRepo{Repo: "admin", Main: "admin-main"}] = "zerops: [{setup: admin, run: {envVariables: {API_URL: 'http://apistage:3000'}}}]"
		if got, unread, err := values.affected(t.Context(), all, []hq.BuildRepo{code}, ops.Affecting{}, mainOf); err == nil || !strings.Contains(err.Error(), "part adminstage of repository admin calls the change") {
			t.Errorf("part set %+v, unread %q, %v; want the caller to hold the build", got, unread, err)
		}
		// A changed part that cannot be read holds the build.
		delete(values.vault, "apistage")
		if _, _, err := values.affected(t.Context(), all, []hq.BuildRepo{code}, ops.Affecting{}, mainOf); err == nil {
			t.Error("a changed part's unread values were passed over")
		}
	})
	t.Run("stage records", func(t *testing.T) {
		t.Parallel()
		pooled := func(pool, repo, stage, setup string) *workflow.ServiceMeta {
			return &workflow.ServiceMeta{Hostname: pool, HQ: &workflow.HQRepoRef{AppID: "app", Repo: repo},
				DevPool: &workflow.DevPoolRef{ServiceID: "svc-" + pool}, Stages: []topology.StageRef{{Hostname: stage, SetupName: setup}}}
		}
		state := previewTwoReposState()
		client := previewTestHQ(t, func(*http.Request) (*http.Response, error) {
			return previewTestAnswer(hqtest.Recipe(t, "tier.absent")), nil
		})
		// admin, which the build does not cover, records its stage with no
		// setup, and no tier names one.
		metas := []*workflow.ServiceMeta{pooled("apipool", "code", "apistage", "api"), pooled("webpool", "web", "webstage", "web"),
			pooled("adminpool", "admin", "adminstage", "")}
		got, unwired, err := (&previewInventory{}).previewAppParts(t.Context(), client, "app", state.Mate.PreviewBuilds[0], state.read(), metas)
		if err != nil || len(got) != 2 || len(unwired) != 1 || !strings.HasPrefix(unwired[0], "parts adminstage of repository admin are not wired as callers") {
			t.Fatalf("parts = %+v, unwired = %q, %v; want code's and web's parts and adminstage named", got, unwired, err)
		}
		// A covered repository's unread records hold the build.
		metas[1] = pooled("webpool", "web", "webstage", "")
		if _, _, err := (&previewInventory{}).previewAppParts(t.Context(), client, "app", state.Mate.PreviewBuilds[0], state.read(), metas); err == nil {
			t.Error("a covered repository's unread stage record was passed over")
		}
	})
}

// witness: internal/tools/review_build_values.go | asked.Touched = append(asked.Touched, r.Repo) → asked.Touched = append(asked.Touched, r.Repo[:0]+repos[0].Repo)
func TestPreviewParts_RBTouches_EveryPartOfEachRepositoryOfTheBuild(t *testing.T) {
	t.Parallel()
	fake := newFakeHQ(t)
	fake.landOnMain("code", map[string]string{"zerops.yaml": "zerops:\n  - setup: api\n"})
	fake.landOnMain("web", map[string]string{"zerops.yaml": "zerops:\n  - setup: web\n    run:\n      envVariables:\n        API_URL: http://apistage:3000\n"})
	mainOf := func(repo string) string {
		return fake.git(t.Context(), fake.repoDir(labApp, repo), "rev-parse", "main")
	}
	codeMain, webMain := mainOf("code"), mainOf("web")
	app := labApp
	// The change's head in each repository is its main: each part builds
	// from the zerops.yaml there.
	build := hq.PreviewBuild{ID: "build-1", Number: 7, Origin: hq.PreviewBuildAccept, State: hq.PreviewBuildQueued,
		Repos: []hq.BuildRepo{{Repo: "code", Head: codeMain}, {Repo: "web", Head: webMain}}}
	state := previewStateFixture{Mate: &hq.MateFacts{AppID: &app, PreviewBuilds: []hq.PreviewBuild{build},
		Repos: []hq.MateRepo{{Name: "code", MainHead: &codeMain}, {Name: "web", MainHead: &webMain}}}}
	d := previewTestDeps(t)
	d.rt.HQ, d.rt.OrgID, d.httpClient = fake.link(t), labOrg, fake.client()
	web := previewTestMain()
	web.ID, web.Name = "web", "webstage"
	previewTestServices(d.client.(*platform.Mock), web)
	for _, meta := range []*workflow.ServiceMeta{
		{Hostname: "apidev", HQ: &workflow.HQRepoRef{AppID: app, Repo: "code"}, Stages: []topology.StageRef{{Hostname: "apistage", SetupName: "api"}}},
		{Hostname: "webdev", HQ: &workflow.HQRepoRef{AppID: app, Repo: "web"}, Stages: []topology.StageRef{{Hostname: "webstage", SetupName: "web"}}},
	} {
		if err := workflow.WriteServiceMeta(d.stateDir, meta); err != nil {
			t.Fatal(err)
		}
	}
	tier := previewTestHQ(t, func(*http.Request) (*http.Response, error) {
		return previewTestAnswer(hqtest.Recipe(t, "tier.absent")), nil
	})
	prepared, err := preparePreviewBuild(t.Context(), d, tier, *previewTestWork(state, build))
	if err != nil {
		t.Fatal(err)
	}
	got := make([]hq.PreviewPart, 0, len(prepared.bindings))
	for _, b := range prepared.bindings {
		got = append(got, b.part)
	}
	want := []hq.PreviewPart{{Repo: "code", Part: "apistage", Setup: "api", Role: topology.PreviewChanged},
		{Repo: "web", Part: "webstage", Setup: "web", Role: topology.PreviewChanged, Calls: []string{"apistage"}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("part set %+v, want %+v", got, want)
	}
}

// hqUnavailableBody is HQ's refusal body while it cannot answer
// (zeropsio/mate-hq:spec/conventions.md).
const hqUnavailableBody = `{"code":"unavailable"}`

const hqNeedsUpdateBody = `{"code":"conflict","reason":"` + reasonMateNeedsUpdate + `"}`

// recordedReceipt is HQ's recorded Preview build receipt name as it answers
// for build-1, the build these cases take: each recorded build has an id of
// its own. HQ records no receipt of a finish that passed (that needs a Git
// box), so take.passed, the receipt of a take that passed, stands for it.
func recordedReceipt(t *testing.T, name string) string {
	t.Helper()
	var receipt map[string]any
	if err := json.Unmarshal([]byte(hqtest.Change(t, name)), &receipt); err != nil {
		t.Fatal(err)
	}
	receipt["buildId"] = "build-1"
	data, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// previewLatePush is Zerops whose process ended at at, its push not heard:
// only a read outside the wait (no deadline of its own) sees the end.
type previewLatePush struct {
	*platform.Mock
	at time.Time
}

func (p previewLatePush) GetProcess(ctx context.Context, id string) (*platform.Process, error) {
	process, err := p.Mock.GetProcess(ctx, id)
	if _, waiting := ctx.Deadline(); err == nil && !waiting && !time.Now().Before(p.at) {
		process.Status = platform.ProcessStatusFinished
	}
	return process, err
}

// witness: internal/tools/review_build_run.go | if bound.stuck { → if false {
// witness: internal/tools/review_build_run.go | stuck: !time.Now().Before(since.Add(previewProcessLimit))} → stuck: true}
// witness: internal/tools/review_build_run.go | if limit.Before(next) { → if false {
// witness: internal/tools/review_build_run.go | if process, err = read(ctx); err != nil { → if false {
func TestPreviewBuild_RBStuck_AProcessPastItsLimitFailsByItsId(t *testing.T) {
	t.Parallel()
	started := func(ago time.Duration) platform.Process {
		at := time.Now().Add(-ago).Format(time.RFC3339Nano)
		return platform.Process{ID: "build-1", ActionName: "stack.build", Status: platform.ProcessStatusRunning, Created: time.Now().Add(-3 * time.Hour).Format(time.RFC3339Nano), Started: &at}
	}
	if got := time.Until(processUntil(started(25 * time.Minute))); got.Round(time.Minute) != standupBuildWait {
		t.Errorf("a build 25 minutes in is waited %s more", got)
	}
	if got := time.Until(processUntil(started(time.Hour))); got.Round(time.Minute) != previewProcessLimit-time.Hour {
		t.Errorf("a build an hour in is waited %s more", got)
	}
	for _, tc := range []struct {
		name   string
		ago    time.Duration
		seen   previewSeen
		reason string
	}{
		{"past its limit", 70 * time.Minute, seenStuck, "the candidate's build: Zerops process build-1 (stack.build) was still running 1h10m0s after it started, past Zerops's own limit; "},
		{"before its limit", 30 * time.Minute, seenNothing, "the candidate's build: Zerops process build-1 (stack.build) was still running 30m0s after it started"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			process := started(tc.ago)
			mock := d.client.(*platform.Mock).WithProcess(&process)
			run := previewTestRun(t, d, &previewReport{}, nil)
			begun := time.Now()
			_, err := waitPreviewProcess(t.Context(), mock, "build-1", func(platform.Process) time.Time { return time.Now() }, nil)
			if time.Since(begun) > time.Second {
				t.Fatalf("a process past its bound was waited for (%s)", time.Since(begun))
			}
			part := &previewPart{result: &hq.PreviewBuildPart{}}
			if seen := run.readBuiltCandidate(t.Context(), part, "", err); seen != tc.seen || !strings.HasPrefix(part.reason, tc.reason) {
				t.Fatalf("a stuck build read %v: %q", seen, part.reason)
			}
		})
	}
	t.Run("an end whose push came late", func(t *testing.T) {
		t.Parallel()
		process := started(70 * time.Minute)
		// It ends as the wait's bound passes: only the read after the wait sees it.
		until := time.Now().Add(50 * time.Millisecond)
		late := previewLatePush{Mock: platform.NewMock().WithProcess(&process), at: until}
		if outcome, err := waitPreviewProcess(t.Context(), late, "build-1", func(platform.Process) time.Time { return until }, nil); err != nil || outcome != ops.ProcessFinished {
			t.Fatalf("an ended build read %q, %v", outcome, err)
		}
	})
}

// witness: internal/tools/review_build_run.go | line += " (Zerops process " + id + ")" → line += ""
func TestReviewRetry_RBRetryEnd_NamesEachWaitingPartAndItsZeropsProcess(t *testing.T) {
	t.Parallel()
	parts := []previewPart{
		{state: partBuilding, reason: "Zerops did not answer about the candidate's build",
			found: reviewVersion{process: "proc-7"}, result: &hq.PreviewBuildPart{PreviewPart: hq.PreviewPart{Part: "apistage"}}},
		{state: partPassed, result: &hq.PreviewBuildPart{PreviewPart: hq.PreviewPart{Part: "webstage"}}},
	}
	want := "a part's preview did not answer: apistage (Zerops process proc-7). apistage: Zerops did not answer about the candidate's build"
	if got := previewUnansweredReason(parts); got != want {
		t.Errorf("end = %q, want %q", got, want)
	}
	// Three waiting parts with Zerops's 22-character ids: the length bound
	// cuts the whys, never an id.
	three := make([]previewPart, 0, 3)
	for _, name := range []string{"apistage", "webstage", "workerstage"} {
		three = append(three, previewPart{state: partBuilding, reason: "Zerops did not answer about the candidate's build",
			found: reviewVersion{process: name + strings.Repeat("x", 22-len(name))}, result: &hq.PreviewBuildPart{PreviewPart: hq.PreviewPart{Part: name}}})
	}
	got := previewUnansweredReason(three)
	for _, part := range three {
		if !strings.Contains(got, "(Zerops process "+part.found.process+")") {
			t.Errorf("end %q lost %s's process %s", got, part.result.Part, part.found.process)
		}
	}
}

// witness: internal/tools/review_build_take.go | if len(inv.omitted[ref]) > 0 { → if len(inv.omitted[ref]) > 1 {
func TestPreviewTake_RBAwaits_OnlyPartsWaitingForPermissionStayOut(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		waiting   []string
		wantError string
	}{
		{"another part builds", []string{"workerstage"}, ""},
		{"every part waits", []string{"workerstage", "apistage"}, "Needs you"},
		{"another service waits", []string{"redis"}, "the stage record for workerstage has not been written"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			g := tierGate{stateDir: d.stateDir, waiting: tc.waiting}
			if err := g.record(t.Context()); err != nil {
				t.Fatal(err)
			}
			client := previewTestHQ(t, func(*http.Request) (*http.Response, error) {
				return previewTestAnswer(hqtest.Recipe(t, "tier.present")), nil
			})
			state := previewTestState(t, hqtest.Change(t, "state.previewBuild.queued"))
			work := previewTestWork(state, state.Mate.PreviewBuilds[0])
			got, err := preparePreviewBindings(t.Context(), d, client, *work, []*workflow.ServiceMeta{runsTestPair("code", "", "apistage")})
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || !strings.Contains(err.Error(), "workerstage") || tc.wantError == "Needs you" && !strings.Contains(err.Error(), "apistage") {
					t.Fatalf("got %v, want %s and the affected services", err, tc.wantError)
				}
			} else if err != nil || len(got.bindings) != 1 || got.bindings[0].part.Part != "apistage" {
				t.Fatalf("want apistage alone, got %+v (%v)", got.bindings, err)
			}
		})
	}
}

// witness: internal/tools/review_build_watch.go | delay := reviewRetryDelay(tries) → delay := reviewRetryDelay(tries + 1)
// witness: internal/tools/review_build_run.go | const previewEndLate = 6*time.Minute + 10*time.Second → const previewEndLate = time.Hour
func TestPreviewWaits_RBWaitLimits_TheHourBelongsOnlyToTakenChecks(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		state := previewTestState(t, hqtest.Change(t, "state.previewBuild.queued"))
		d := previewTestDeps(t)
		d.client.(*platform.Mock).WithError("ListServicesDirect", io.ErrUnexpectedEOF)
		work := previewTestWork(state, state.Mate.PreviewBuilds[0])
		start := time.Now()
		work.waits.retryAt = ringAt
		o := previewObserver{log: func(line string) { t.Log(line) }}
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
		defer cancel()
		err := o.execute(ctx, d, work, nil)
		if err == nil || time.Since(start) != 370*time.Second || work.report != nil {
			t.Fatalf("preparation before Take ended after %s with %v", time.Since(start), err)
		}
		p := previewReport{seen: start}
		if p.late() || reviewRetryDelay(8) != 0 || hqRetryDelay(8) != time.Minute {
			t.Fatal("the late copy, ordinary progress, main or queue limit changed")
		}
		time.Sleep(time.Nanosecond)
		if !p.late() {
			t.Fatal("the pass still releases copies past 370 seconds")
		}
	})
}
