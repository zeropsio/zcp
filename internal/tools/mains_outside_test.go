package tools

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// mainsWorld is one main's preview at Zerops and the pass that brings it to
// the moved main.
type mainsWorld struct {
	*outside
	*previewProject
	t     *testing.T
	main  string
	tier  string // HQ's answer to the read of the AI Agent tier
	life  *mainsLife
	takes time.Duration // how long Zerops builds main
	// fails ends each build of main failed, as it says; failed holds those builds.
	fails  func(*platform.Process)
	failed []platform.Process
	lines  []string
	// brought is when the preview ran main with its variables, settled when the pass first said so.
	brought, settled time.Time
}

// version is the ID Zerops gives the version of main.
func (w *mainsWorld) version() string { return "av-main-" + ops.AppVersionName(w.main) }

// mainsLife is one run of zcp in the world.
type mainsLife struct {
	*mainsWorld
	*outsideLife
	outsideGit
	reads chan hq.MateRead
	mains *PreviewMains
}

func (w *mainsWorld) read() hq.MateRead {
	app, main := "app", w.main
	return hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "code", MainHead: &main}, {Name: hq.RecipeRepo, MainHead: &main}}})
}

// live starts zcp's pass on the state directory dir.
func (w *mainsWorld) live(dir string) {
	ctx, stop := context.WithCancel(w.t.Context())
	l := &mainsLife{mainsWorld: w, outsideLife: &outsideLife{at: w.outside}, reads: make(chan hq.MateRead, 8), mains: NewPreviewMains()}
	l.stop = func() { stop(); close(l.reads) }
	w.lock.Lock()
	w.life = l
	w.lock.Unlock()
	d := previewTestDeps(w.t)
	d.client, d.httpClient, d.stateDir = l, l, dir
	l.next = func() {
		next := w.t.TempDir()
		if err := os.CopyFS(next, os.DirFS(dir)); err != nil {
			w.t.Error(err)
		}
		l.finish()
		w.live(next)
	}
	l.reads <- w.read()
	go func() {
		select {
		case <-l.mains.wake:
			w.lock.Lock()
			if !l.over && w.settled.IsZero() {
				w.settled = time.Now()
			}
			w.lock.Unlock()
		case <-ctx.Done():
		}
	}()
	go keepMainsBeside(ctx, func(context.Context) (devGitDeps, bool) { return d, true }, l.reads, l.mains, func(line string) {
		w.lock.Lock()
		defer w.lock.Unlock()
		if !l.over && !strings.HasPrefix(line, "preview pass: added project variables SHARED") {
			w.lines = append(w.lines, line)
		}
	})
}

func (l *mainsLife) Do(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "hq.example" {
		return previewTestAnswer("ok"), nil
	}
	if req.URL.Path == "/api/mate/services" {
		return previewTestAnswer(`{"asks":[]}`), nil
	}
	return ask(l.outsideLife, "tier", func() (*http.Response, error) {
		return previewTestRefusal(http.StatusForbidden, `{"code":"forbidden"}`), nil
	}, func() (*http.Response, error) { return previewTestAnswer(l.tier), nil })
}

func (l *mainsLife) ListServicesDirect(ctx context.Context, project string) ([]platform.ServiceStack, error) {
	return askZerops(l.outsideLife, "services", func() ([]platform.ServiceStack, error) {
		return l.Mock.ListServicesDirect(ctx, project)
	})
}

func (l *mainsLife) GetService(ctx context.Context, id string) (*platform.ServiceStack, error) {
	return askZerops(l.outsideLife, "service", func() (*platform.ServiceStack, error) {
		return l.Mock.GetService(ctx, id)
	})
}

func (l *mainsLife) GetServiceEnv(ctx context.Context, id string) ([]platform.ServiceEnvVar, error) {
	return askZerops(l.outsideLife, "variables", func() ([]platform.ServiceEnvVar, error) {
		return l.Mock.GetServiceEnv(ctx, id)
	})
}

func (l *mainsLife) GetProjectEnv(ctx context.Context, id string) ([]platform.ProjectEnvVar, error) {
	return askZerops(l.outsideLife, "shared", func() ([]platform.ProjectEnvVar, error) {
		return l.Mock.GetProjectEnv(ctx, id)
	})
}

func (l *mainsLife) CreateProjectEnv(ctx context.Context, _, key, value string, _ bool) (*platform.Process, error) {
	return askZerops(l.outsideLife, "set", func() (*platform.Process, error) {
		l.WithProjectEnv([]platform.ProjectEnvVar{{ID: "shared", Key: key, Content: value}})
		process := &platform.Process{ID: "set", Status: platform.ProcessStatusFinished}
		l.WithProcess(process)
		return process, nil
	})
}

func (l *mainsLife) GetProject(ctx context.Context, id string) (*platform.Project, error) {
	return askZerops(l.outsideLife, "project", func() (*platform.Project, error) {
		return l.Mock.GetProject(ctx, id)
	})
}

func (l *mainsLife) GetProjectProcessesDirect(ctx context.Context, project string) ([]platform.Process, error) {
	return askZerops(l.outsideLife, "processes", func() ([]platform.Process, error) {
		return l.Mock.GetProjectProcessesDirect(ctx, project)
	})
}

func (l *mainsLife) ListServiceAppVersions(ctx context.Context, id string) ([]platform.AppVersionEvent, error) {
	return askZerops(l.outsideLife, "versions", func() ([]platform.AppVersionEvent, error) {
		return l.Mock.ListServiceAppVersions(ctx, id)
	})
}

func (l *mainsLife) ListServiceAppVersionNames(ctx context.Context, project, id string) (map[string]string, error) {
	return askZerops(l.outsideLife, "names", func() (map[string]string, error) {
		return l.Mock.ListServiceAppVersionNames(ctx, project, id)
	})
}

func (l *mainsLife) ListUploadingAppVersions(ctx context.Context, project, id string) ([]platform.AppVersionEvent, error) {
	return askZerops(l.outsideLife, "uploads", func() ([]platform.AppVersionEvent, error) {
		return l.Mock.ListUploadingAppVersions(ctx, project, id)
	})
}

func (l *mainsLife) GetProcess(ctx context.Context, id string) (*platform.Process, error) {
	return askZerops(l.outsideLife, "process", func() (*platform.Process, error) {
		return l.Mock.GetProcess(ctx, id)
	})
}

func (l *mainsLife) CreateAppVersion(ctx context.Context, id, name string) (string, error) {
	return askZerops(l.outsideLife, "create", func() (string, error) { return l.Mock.CreateAppVersion(ctx, id, name) })
}

func (l *mainsLife) UploadAppVersion(ctx context.Context, version string, archive io.Reader) error {
	_, err := askZerops(l.outsideLife, "upload", func() (struct{}, error) {
		return struct{}{}, l.Mock.UploadAppVersion(ctx, version, archive)
	})
	return err
}

func (l *mainsLife) BuildAndDeployAppVersion(ctx context.Context, _, _, _ string) (*platform.Process, error) {
	return askZerops(l.outsideLife, "submit", func() (*platform.Process, error) {
		process := l.build(context.WithoutCancel(ctx))
		return &process, nil
	})
}

func (l *mainsLife) EnableSubdomainAccess(ctx context.Context, id string) (*platform.Process, error) {
	return askZerops(l.outsideLife, "switch-on", func() (*platform.Process, error) {
		l.update(ctx, id, func(svc *platform.ServiceStack) { svc.SubdomainAccess = true })
		process := &platform.Process{ID: "enable", Status: platform.ProcessStatusFinished}
		l.WithProcess(process)
		return process, nil
	})
}

func (l *mainsLife) RestartService(ctx context.Context, _ string) (*platform.Process, error) {
	return askZerops(l.outsideLife, "restart", func() (*platform.Process, error) {
		if held, _ := l.Mock.GetProjectEnv(ctx, "project"); len(held) > 0 {
			l.brought = time.Now()
		}
		process := &platform.Process{ID: "restart", Status: platform.ProcessStatusFinished}
		l.WithProcess(process)
		return process, nil
	})
}

// build is Zerops's build of main, which serves once it ends.
func (w *mainsWorld) build(ctx context.Context) platform.Process {
	process := platform.Process{ID: "build", ActionName: "stack.build", Status: platform.ProcessStatusRunning, Created: time.Now().Format(time.RFC3339Nano),
		ServiceStacks: []platform.ServiceStackRef{{ID: "main"}}, AppVersion: &platform.ProcessAppVersion{ID: w.version(), Name: ops.AppVersionName(w.main)}}
	running := process
	w.WithProcess(&running).WithProjectProcesses(append(slices.Clone(w.failed), running))
	w.versions(platform.BuildStatusBuilding)
	time.AfterFunc(w.takes, func() {
		ended := process
		if w.fails != nil {
			ended.Status = platform.ProcessStatusFailed
			w.fails(&ended)
			w.failed = append(w.failed, ended)
			w.versions(platform.BuildStatusDeployFailed)
			w.WithProjectProcesses(slices.Clone(w.failed)).WithProcess(&ended)
			return
		}
		ended.Status = platform.ProcessStatusFinished
		w.versions(platform.AppVersionStatusActive)
		w.serve(ctx, "main", w.version())
		w.brought = time.Now()
		// Last: a pass that reads the end acts at once, beside the writes above.
		w.WithProjectProcesses([]platform.Process{ended}).WithProcess(&ended)
	})
	return process
}

// versions lists main's version with the status word, none without one, beside
// the older one and one before it, which only the name search names.
func (w *mainsWorld) versions(word ...platform.VersionWord) {
	versions := []platform.AppVersionEvent{{ID: "v-old", ServiceStackID: "main", Name: ops.AppVersionName(strings.Repeat("0", 40)), Status: platform.AppVersionStatusActive.Status()},
		{ID: "v-older", ServiceStackID: "main", Name: ops.AppVersionName(strings.Repeat("1", 40)), Status: platform.BuildStatusBackup.Status()}}
	for _, status := range word {
		versions = append([]platform.AppVersionEvent{{ID: w.version(), ServiceStackID: "main", Name: ops.AppVersionName(w.main), Status: status.Status()}}, versions...)
	}
	w.WithServiceAppVersions("main", versions).WithAppVersionEvents(versions)
}

const (
	fromOlderMain = "runs an older main"
	fromBuilding  = "builds main"
	fromGained    = "runs main and gains a variable"
)

// newMainsWorld is a main's preview at from with zcp's pass over it begun, the
// calls of ends ending as they say and main built in takes, its build failed
// as fails writes where given.
func newMainsWorld(t *testing.T, from string, takes time.Duration, ends map[string]outsideEnd, fails func(*platform.Process)) *mainsWorld {
	t.Helper()
	stage := previewTestMain()
	stage.ServiceStackTypeInfo.ServiceStackTypeCategoryName, stage.SubdomainAccess = "USER", false
	stage.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "v-old", Source: "GIT", Built: true}
	w := &mainsWorld{outside: newOutside(ends), t: t, takes: takes, fails: fails, main: strings.Repeat("c", 40), tier: hqtest.Recipe(t, "tier.absent"),
		previewProject: &previewProject{Mock: platform.NewMock().WithProject(&platform.Project{ID: "project", SubdomainHost: runsTestSubdomainHost}).
			WithServices([]platform.ServiceStack{stage}).WithPushes(make(chan struct{}))}}
	w.versions()
	switch from {
	case fromBuilding:
		w.build(t.Context())
	case fromGained:
		w.versions(platform.AppVersionStatusActive)
		w.serve(t.Context(), "main", w.version())
		w.update(t.Context(), "main", func(svc *platform.ServiceStack) { svc.SubdomainAccess = true })
		w.tier = `{"state":"present","mainHead":"` + w.main + `","importYaml":` + mustJSON(t, "#zeropsPreprocessor=on\nproject:\n  name: shop\n  vault:\n    SHARED: {value: <@generateRandomString(<24>)>, sensitive: true}\nservices:\n  - hostname: apistage\n    type: nodejs@22\n") + `}`
	}
	dir := t.TempDir()
	outsideStage(t, dir)
	w.live(dir)
	return w
}

// end is what the pass left an hour later: main brought to its preview or not,
// unawaited when the pass was recorded as finished before, closed without a
// public address, told when the Mate's log names what failed.
func (w *mainsWorld) end() string {
	time.Sleep(time.Hour)
	synctest.Wait()
	w.life.finish()
	left := "brought"
	switch {
	case w.brought.IsZero():
		left = "not brought"
	case w.settled.Before(w.brought):
		left += " unawaited"
	}
	if services, _ := w.ListServicesDirect(w.t.Context(), "project"); !services[0].SubdomainAccess {
		left += ", closed"
	}
	if len(w.lines) > 0 {
		left += ", told"
	}
	return left
}

// witness: internal/tools/preview_pass.go | tries+1, time.After(delay) → tries+1, nil
// witness: internal/tools/review_build_run.go | case ctx.Err() == nil && platform.ClassOf(err).WaitedOn(): → case false:
// witness: internal/tools/tier_gate.go | slices.Collect(maps.Keys(g.live)) → slices.Collect(maps.Keys(g.live))[:0]
func TestPreviewPass_MRUnread_EveryAnswerOfThePassHasItsEnd(t *testing.T) {
	t.Parallel()
	// unwritten is the end of a lost answer; an act whose lost answer Zerops
	// wrote down ends as written. zcp ending after a call leaves main brought.
	type row struct{ call, refused, unwritten, written string }
	for _, tc := range []struct {
		from  string
		calls []row
	}{
		{fromOlderMain, []row{
			{"services 1", "not brought, closed, told", "brought, told", ""},
			{"tier 1", "brought", "brought", ""},
			{"service 1", "not brought, closed, told", "brought, told", ""},
			{"versions 1", "not brought, closed, told", "brought, told", ""},
			{"processes 1", "not brought, closed, told", "brought, told", ""},
			{"names 1", "not brought, closed, told", "brought, told", ""},
			{"processes 2", "not brought, closed, told", "brought", ""},
			{"service 2", "not brought, closed, told", "brought, told", ""},
			{"services 2", "not brought, closed, told", "brought, told", ""},
			{"service 3", "not brought, closed, told", "brought, told", ""},
			{"processes 3", "not brought, closed, told", "brought, told", ""},
			{"service 4", "not brought, closed, told", "brought", ""},
			{"processes 4", "not brought, closed, told", "brought", ""},
			{"uploads 1", "not brought, closed, told", "brought", ""},
			{"create 1", "not brought, closed, told", "brought", ""},
			{"upload 1", "not brought, closed, told", "brought", ""},
			{"submit 1", "not brought, closed, told", "brought, told", "brought"},
			{"uploads 2", "brought", "brought", ""},
			{"process 1", "brought unawaited, closed, told", "brought", ""},
			{"process 2", "brought unawaited, closed, told", "brought", ""},
			{"services 3", "brought, closed, told", "brought, told", ""},
			{"service 5", "brought, closed, told", "brought, told", ""},
			{"processes 5", "brought, closed, told", "brought, told", ""},
			{"services 4", "brought, closed, told", "brought, told", ""},
			{"service 6", "brought, closed, told", "brought, told", ""},
			{"processes 6", "brought, closed, told", "brought, told", ""},
			{"services 5", "brought, closed, told", "brought, told", ""},
			{"service 7", "brought, closed, told", "brought, told", ""},
			{"switch-on 1", "brought, closed, told", "brought, told", ""},
			{"project 1", "brought", "brought", ""},
			{"service 8", "brought", "brought", ""},
			{"service 9", "brought, told", "brought, told", ""},
			{"project 2", "brought", "brought", ""},
		}},
		{fromBuilding, []row{
			{"services 1", "brought unawaited, closed, told", "brought, told", ""},
			{"tier 1", "brought", "brought", ""},
			{"processes 1", "brought unawaited, closed, told", "brought, told", ""},
			{"names 1", "brought unawaited, closed, told", "brought, told", ""},
			{"service 1", "brought unawaited, closed, told", "brought, told", ""},
			{"versions 1", "brought unawaited, closed, told", "brought, told", ""},
			{"processes 2", "brought unawaited, closed, told", "brought, told", ""},
			{"process 1", "brought unawaited, closed, told", "brought", ""},
			{"process 2", "brought unawaited, closed, told", "brought", ""},
			{"services 2", "brought, closed, told", "brought, told", ""},
			{"service 2", "brought, closed, told", "brought, told", ""},
			{"processes 3", "brought, closed, told", "brought, told", ""},
			{"services 3", "brought, closed, told", "brought, told", ""},
			{"service 3", "brought, closed, told", "brought, told", ""},
			{"processes 4", "brought, closed, told", "brought, told", ""},
			{"services 4", "brought, closed, told", "brought, told", ""},
			{"service 4", "brought, closed, told", "brought, told", ""},
			{"switch-on 1", "brought, closed, told", "brought, told", ""},
			{"project 1", "brought", "brought", ""},
			{"service 5", "brought", "brought", ""},
			{"service 6", "brought, told", "brought, told", ""},
			{"project 2", "brought", "brought", ""},
		}},
		{fromGained, []row{
			{"services 1", "not brought, told", "brought, told", ""},
			{"tier 1", "brought", "brought", ""},
			{"shared 1", "brought", "brought", ""},
			{"set 1", "brought", "brought", ""},
			{"process 1", "brought", "brought", ""},
			{"service 1", "not brought, told", "brought, told", ""},
			{"restart 1", "not brought, told", "brought, told", ""},
			{"process 2", "brought, told", "brought", ""},
		}},
	} {
		t.Run(tc.from, func(t *testing.T) {
			t.Parallel()
			check := func(call string, end outsideEnd, want string) (order []string) {
				synctest.Test(t, func(t *testing.T) {
					w := newMainsWorld(t, tc.from, time.Minute, map[string]outsideEnd{call: end}, nil)
					if got := w.end(); got != want {
						t.Errorf("%s %s: main's preview %s, want %s", call, end, got, want)
					}
					order = w.order
				})
				return order
			}
			calls := make([]string, 0, len(tc.calls))
			for _, row := range tc.calls {
				calls = append(calls, row.call)
				check(row.call, endRefused, row.refused)
				check(row.call, endUnwritten, row.unwritten)
				check(row.call, endWritten, cmp.Or(row.written, row.unwritten))
				check(row.call, endZCP, "brought")
			}
			order := slices.DeleteFunc(check("", endAnswered, "brought"), func(call string) bool {
				poll, isPoll := strings.CutPrefix(call, "process ")
				return isPoll && poll != "1" && poll != "2"
			})
			if !slices.Equal(order, calls) {
				t.Errorf("the pass calls %q, the table holds %q", order, calls)
			}
		})
	}
}

// witness: internal/tools/preview_pass.go | (!end.zeropsFailed || time.Since(began) → (time.Since(began)
// witness: internal/tools/preview_pass.go | maps.Equal(wanted, asked) { → !maps.Equal(wanted, asked) {
// witness: internal/tools/preview_pass.go | log(fmt.Sprintf("preview pass: %s; zcp asked %d times, so Preview builds no longer wait for main's previews", unread, tries+1)) → continue
func TestPreviewPass_MRAskAgain_AnUnansweredPassIsAskedAgainAndThenEnds(t *testing.T) {
	t.Parallel()
	main, moved := strings.Repeat("c", 40), strings.Repeat("d", 40)
	for _, tc := range []struct {
		name    string
		unread  int    // how many reads of the preview's versions go unanswered
		heard   string // the main of a read that comes five seconds in, "" for none
		settled time.Duration
		left    string
	}{
		{"asked again", 1, "", 70 * time.Second, "brought, told"},
		{"asked again twice", 2, "", 90 * time.Second, "brought, told"},
		{"the same main heard before the next try", 1, main, 70 * time.Second, "brought, told"},
		{"main moved before the next try", 1, moved, 65 * time.Second, "brought, told"},
		{"every try unanswered", 9, "", 370 * time.Second, "not brought, closed, told"},
		{"an address unanswered after a long build", 0, "", 31*time.Minute + 10*time.Second, "brought, told"},
	} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			ends := map[string]outsideEnd{}
			for n := range tc.unread {
				ends[fmt.Sprintf("versions %d", n+1)] = endUnwritten
			}
			takes := time.Minute
			if tc.unread == 0 {
				takes, ends["switch-on 1"] = 31*time.Minute, endUnwritten
			}
			w := newMainsWorld(t, fromOlderMain, takes, ends, nil)
			if tc.heard != "" {
				time.Sleep(5 * time.Second)
				synctest.Wait()
				w.main = tc.heard
				w.life.reads <- w.read()
			}
			left := w.end()
			if settled := w.settled.Sub(start).Truncate(time.Second); left != tc.left || settled != tc.settled {
				t.Errorf("%s: main's preview %s, settled after %s, want %s after %s (said %q)", tc.name, left, settled, tc.left, tc.settled, w.lines)
			}
		})
	}
}

// witness: internal/tools/preview_pass.go | time.Since(began) < mainsAskedFor) { → time.Since(began) < 24*time.Hour) {
// witness: internal/tools/preview_pass.go | case found.seen == seenUnbuilt && reviewRetryDelay(found.zeropsFailed-1) == 0: → case false:
// witness: internal/tools/preview_pass.go | case unready > 0: → case false:
func TestPreviewPass_ZFMainEnds_AFailedMainHoldsNoPreviewForHours(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		within          time.Duration
		settled         time.Duration
		builds, atLast  int
		says, saysAtEnd string
	}{
		{"its readiness check ran out", 12 * time.Minute, 14 * time.Minute, 1, 1, "readiness check did not pass within 12m", "readiness check did not pass within 12m"},
		{"Zerops itself failed it", 0, 43 * time.Minute, 3, 9, "no longer wait", "Zerops itself failed main's build on apistage 9 times"},
	} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			w := newMainsWorld(t, fromOlderMain, 14*time.Minute, nil, func(p *platform.Process) {
				p.ErrorCode, p.AppVersion = "500", &platform.ProcessAppVersion{ID: p.AppVersion.ID, Name: p.AppVersion.Name, ReadinessRanOut: tc.within}
			})
			time.Sleep(3 * time.Hour)
			synctest.Wait()
			if settled := w.settled.Sub(start); settled < tc.settled-time.Minute || settled > tc.settled+time.Minute || len(w.failed) != tc.builds || !strings.Contains(strings.Join(w.lines, "\n"), tc.says) {
				t.Errorf("%s: Preview builds waited %s for %d builds of main, want %s and %d (said %q)", tc.name, settled, len(w.failed), tc.settled, tc.builds, w.lines)
			}
			for range 5 {
				w.life.reads <- w.read()
				time.Sleep(3 * time.Hour)
				synctest.Wait()
			}
			w.life.finish()
			if len(w.failed) != tc.atLast || !strings.Contains(w.lines[len(w.lines)-1], tc.saysAtEnd) {
				t.Errorf("%s: main was built %d times, want %d (said last %q)", tc.name, len(w.failed), tc.atLast, w.lines[len(w.lines)-1])
			}
		})
	}
}

// witness: internal/tools/preview_pass.go | if !errors.As(err, &runs) { → if !errors.As(err, &runs) || runs != nil {
// witness: internal/tools/preview_pass.go | waitPreviewProcess(ctx, client, id, processUntil, nil) → waitPreviewProcess(ctx, client, id, func(platform.Process) time.Time { return time.Now().Add(standupBuildWait) }, nil)
func TestPreviewPass_MRFollow_ABuildOfMainIsFollowedToItsEndOrItsLimit(t *testing.T) {
	t.Parallel()
	for _, from := range []string{fromOlderMain, fromBuilding} {
		for _, tc := range []struct {
			takes, settles time.Duration
			left           string
		}{
			{time.Minute, time.Minute, "brought"},
			{25 * time.Minute, 25 * time.Minute, "brought"},
			{1000 * time.Hour, previewProcessLimit, "not brought, closed, told"}, // its process stays RUNNING
		} {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				w := newMainsWorld(t, from, tc.takes, nil, nil)
				time.Sleep(tc.settles)
				left := w.end()
				if settled := w.settled.Sub(start); left != tc.left || settled < tc.settles || settled > tc.settles+time.Minute {
					t.Errorf("main's preview %s, built in %s: %s, settled after %s (said %q)", from, tc.takes, left, settled, w.lines)
				}
			})
		}
	}
}

// witness: internal/tools/preview_pass.go | 		case !addressed: → 		case addressed:
// witness: internal/tools/preview_pass.go | 		return mainFollow → 		return mainDeploy
func TestNextMainStep_MRStep_EachThingSeenHasOneNextStep(t *testing.T) {
	t.Parallel()
	type state struct{ gained, addressed bool }
	states := []state{{false, true}, {false, false}, {true, true}, {true, false}}
	for _, tc := range []struct {
		seen mainSeen
		want [4]mainStep // by states
	}{
		{mainUnread, [4]mainStep{mainAskAgain, mainAskAgain, mainAskAgain, mainAskAgain}},
		{mainRuns, [4]mainStep{mainKeep, mainOpen, mainRestart, mainRestart}},
		{mainBuilds, [4]mainStep{mainFollow, mainFollow, mainFollow, mainFollow}},
		{mainEnded, [4]mainStep{mainLeave, mainLeave, mainDeploy, mainDeploy}},
		{mainOther, [4]mainStep{mainDeploy, mainDeploy, mainDeploy, mainDeploy}},
		{mainNone, [4]mainStep{mainKeep, mainKeep, mainKeep, mainKeep}},
	} {
		for n, at := range states {
			if got := nextMainStep(tc.seen, at.gained, at.addressed); got != tc.want[n] {
				t.Errorf("seen %d, %+v: step %d, want %d", tc.seen, at, got, tc.want[n])
			}
		}
	}
}
