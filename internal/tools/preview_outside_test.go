package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// outsideEnd is how one send of a call outside zcp ends.
type outsideEnd string

const (
	endAnswered  outsideEnd = "answered"
	endRefused   outsideEnd = "refused"
	endUnwritten outsideEnd = "answer lost, nothing written"
	endWritten   outsideEnd = "answer lost, written"
	endZCP       outsideEnd = "written, zcp ends"
)

var errOutsideLost = fmt.Errorf("no answer: %w", io.ErrUnexpectedEOF)

// outside is the calls zcp sends outside, each named by its place among the
// calls of its kind ("take 1"); a call with no end of its own is answered.
type outside struct {
	ends map[string]outsideEnd

	lock sync.Mutex
	sent map[string]int
	// order is every call in the order of its first run's sends.
	order []string
}

// outsideLife is one run of zcp: after over it reaches nothing.
type outsideLife struct {
	at   *outside
	over bool
	stop context.CancelFunc
	// next ends this run where it stands and starts the next one.
	next func()
}

// ask is one send of a call of the kind by this run of zcp.
func ask[T any](l *outsideLife, kind string, refused, act func() (T, error)) (T, error) {
	var none T
	l.at.lock.Lock()
	over, end := l.over, endAnswered
	if !over {
		l.at.sent[kind]++
		name := fmt.Sprintf("%s %d", kind, l.at.sent[kind])
		l.at.order = append(l.at.order, name)
		if own, ok := l.at.ends[name]; ok {
			end = own
		}
	}
	l.at.lock.Unlock()
	switch {
	case over:
		return none, context.Canceled
	case end == endRefused:
		return refused()
	case end == endUnwritten:
		return none, errOutsideLost
	}
	answer, err := act()
	if end == endZCP {
		l.next()
	}
	if end != endAnswered {
		return none, errOutsideLost
	}
	return answer, err
}

// finish is the end of this run: it sends and says nothing more.
func (l *outsideLife) finish() {
	l.at.lock.Lock()
	l.over = true
	l.at.lock.Unlock()
	l.stop()
}

func newOutside(ends map[string]outsideEnd) *outside {
	return &outside{ends: ends, sent: make(map[string]int)}
}

// askZerops is one send of a call of the kind to Zerops.
func askZerops[T any](l *outsideLife, kind string, act func() (T, error)) (T, error) {
	return ask(l, kind, func() (none T, err error) {
		return none, &platform.PlatformError{Code: platform.ErrAPIError, APICode: "invalidUserInput", Message: "refused"}
	}, act)
}

// previewWorld is the Accept of hqtest's change #7 with one dev copy: HQ keeps
// the build by the rules it publishes (zeropsio/mate-hq:spec/changes.md),
// Zerops makes and serves the preview, and zcp may end and start again.
type previewWorld struct {
	*outside
	*previewProject
	t *testing.T
	// refusal is the reason of HQ's 409 for a refused send, or its 503.
	refusal string
	start   time.Time

	life *previewLife
	// heard is HQ's state as zcp has it: a write of HQ reaches it with its wake.
	heard    hq.MateRead
	build    hq.PreviewBuild
	sequence int
	deadline time.Time
	ended    time.Time
	lines    []string
	versions map[string]string
	// unread is how many next reads of the state HQ does not answer.
	unread int
}

// previewLife is one run of zcp in the world.
type previewLife struct {
	*previewWorld
	*outsideLife
	outsideGit
	dir    string
	reads  chan hq.MateRead
	opened chan struct{}
}

// again ends this run of zcp where it stands and starts the next one on what
// the state directory held then.
func (l *previewLife) again() {
	dir := l.t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(l.dir)); err != nil {
		l.t.Error(err)
	}
	l.finish()
	l.live(dir)
}

// live starts zcp's observer on the state directory dir.
func (w *previewWorld) live(dir string) {
	ctx, stop := context.WithCancel(w.t.Context())
	l := &previewLife{previewWorld: w, outsideLife: &outsideLife{at: w.outside, stop: stop}, dir: dir, reads: make(chan hq.MateRead, 8), opened: make(chan struct{}, 1)}
	l.next = l.again
	w.lock.Lock()
	w.life = l
	w.lock.Unlock()
	w.hear()
	d := previewTestDeps(w.t)
	d.client, d.httpClient, d.stateDir, d.release = l, l, dir, l.release
	d.rt.HQ.HTTP = l
	o := previewObserver{read: w.read, mains: finishedMains(w.read()), deps: func(context.Context) (devGitDeps, bool) { return d, true },
		log: l.say, jobs: make(map[string]*previewJob), retry: make(chan previewRetry), done: make(chan previewDone)}
	l.reads <- w.read()
	go o.run(ctx, l.reads, l.opened, nil)
}

// say keeps what this run of zcp says until it ends.
func (l *previewLife) say(line string) {
	l.lock.Lock()
	defer l.lock.Unlock()
	if !l.over && !strings.Contains(line, " worker ") {
		l.lines = append(l.lines, line)
	}
}

func (w *previewWorld) read() hq.MateRead {
	w.lock.Lock()
	defer w.lock.Unlock()
	if w.unread > 0 {
		w.unread--
		return hq.MateRead{Kind: hq.MateUnreadable, Cause: errOutsideLost}
	}
	return w.heard
}

// hear brings HQ's state of the Mate to zcp: a build that ended is not in it.
func (w *previewWorld) hear() hq.MateRead {
	w.lock.Lock()
	defer w.lock.Unlock()
	builds := ""
	if w.ended.IsZero() {
		data, err := json.Marshal(w.build)
		if err != nil {
			w.t.Error(err)
		}
		builds = string(data)
	}
	state := previewTestState(w.t, builds)
	state.Mate.Changes[0].Branch = "feature"
	w.heard = state.read()
	return w.heard
}

// keep is one write HQ made of the build. Its wake comes after HQ's answer.
func (w *previewWorld) keep(state hq.PreviewBuildState, reason string, window time.Duration) {
	w.lock.Lock()
	w.build.State, w.build.Reason = state, reason
	if w.deadline = time.Now().Add(window); window == 0 {
		w.ended = time.Now()
	}
	w.lock.Unlock()
	if state == hq.PreviewBuildBuilding && w.refusal == takenOtherSetup {
		w.hear()
		return
	}
	time.AfterFunc(time.Millisecond, func() {
		w.lock.Lock()
		reads := w.life.reads
		w.lock.Unlock()
		reads <- w.hear()
	})
}

// expire is HQ's own end of a build nobody took in two hours, or nobody
// reported on in 45 minutes.
func (w *previewWorld) expire() (over bool) {
	w.lock.Lock()
	late, state, ended := !time.Now().Before(w.deadline), w.build.State, !w.ended.IsZero()
	w.lock.Unlock()
	switch {
	case ended:
		return true
	case late && state == hq.PreviewBuildQueued:
		w.keep(hq.PreviewBuildUnavailable, "not_taken", 0)
	case late:
		w.keep(hq.PreviewBuildUnavailable, "no_report", 0)
	}
	return late
}

const outsideYaml = "zerops:\n- setup: api\n  build:\n    base: nodejs@22\n    deployFiles: ./\n  run:\n    base: nodejs@22\n    ports:\n    - port: 80\n      httpSupport: true\n    start: node .\n"

// outsideGit answers git's reads of the one repository, whose head merges.
type outsideGit struct{}

func (outsideGit) RunGit(_ context.Context, _ string, _ []string, _ io.Reader, args []string) (stdout, stderr []byte, err error) {
	line := strings.Join(args, " ")
	switch {
	case strings.Contains(line, "merge-tree"):
		return []byte(reviewTestTree + "\x00"), nil, nil
	case strings.Contains(line, "ls-tree") && (strings.HasSuffix(line, "zerops.yaml") || !strings.Contains(line, " -- ")):
		return []byte("100644 blob dddddddddddddddddddddddddddddddddddddddd\tzerops.yaml\x00"), nil, nil
	case strings.Contains(line, "cat-file"):
		return []byte(outsideYaml), nil, nil
	}
	return nil, nil, nil
}

// Do is HQ's Mate door and the preview's own address.
func (l *previewLife) Do(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "hq.example" {
		return previewTestAnswer("ok"), nil
	}
	if req.URL.Path == "/api/mate/preview-builds/build-1" {
		l.lock.Lock()
		defer l.lock.Unlock()
		body, err := json.Marshal(map[string]hq.PreviewBuild{"build": l.build})
		return previewTestAnswer(string(body)), err
	}
	_, call, ok := strings.Cut(req.URL.Path, "/preview-builds/build-1/")
	if !ok {
		return previewTestAnswer(hqtest.Recipe(l.t, "tier.absent")), nil
	}
	return ask(l.outsideLife, call, func() (*http.Response, error) {
		switch l.refusal {
		case "unavailable":
			return previewTestRefusal(http.StatusServiceUnavailable, hqUnavailableBody), nil
		case "build_taken", takenBefore, takenUnread:
			reply, err := l.take(req, true)
			if l.refusal == takenUnread { // the read of the Take's ID, and the one its wake asks
				l.lock.Lock()
				l.unread = 2
				l.lock.Unlock()
			}
			return reply, err
		case "build_not_found":
			return previewTestRefusal(http.StatusNotFound, `{"code":"build_not_found"}`), nil
		case "revision_moved", "mate_gone":
			l.keep(hq.PreviewBuildVoid, l.refusal, 0)
		case "build_ended":
			l.keep(hq.PreviewBuildStopped, "", 0)
		}
		return previewTestRefusal(http.StatusConflict, fmt.Sprintf(`{"code":"conflict","reason":%q}`, l.refusal)), nil
	}, func() (*http.Response, error) {
		switch call {
		case "take":
			return l.take(req, false)
		case "progress":
			l.lock.Lock()
			kept := previewMarks{}
			for _, part := range l.build.Parts {
				if part.AppVersionID != "" {
					kept[part.Part] = part.AppVersionID
				}
			}
			report, _ := previewAnswerProgress(l.t, req)
			if report.Sequence > l.sequence {
				for i, step := range report.Steps {
					if step.AppVersionID != "" && (kept[step.Part] == "" || kept[step.Part] == step.InsteadOf) {
						kept[step.Part] = step.AppVersionID
						for j, part := range l.build.Parts {
							if part.Part == step.Part {
								l.build.Parts[j].AppVersionID = step.AppVersionID
							}
						}
					}
					report.Steps[i].AppVersionID, report.Steps[i].InsteadOf = "", ""
				}
				l.sequence, l.build.Steps, l.deadline = report.Sequence, report.Steps, time.Now().Add(45*time.Minute)
			}
			reply := kept.reply(l.t, l.sequence)
			l.lock.Unlock()
			return reply, nil
		default:
			var result hq.PreviewBuildFinish
			if err := json.NewDecoder(req.Body).Decode(&result); err != nil {
				return nil, err
			}
			l.lock.Lock()
			kept := !l.ended.IsZero()
			l.lock.Unlock()
			if !kept {
				l.keep(result.Outcome, result.Reason, 0)
			}
			return previewTestAnswer(strings.Replace(recordedReceipt(l.t, "finish.passed"), "passed", string(result.Outcome), 1)), nil
		}
	})
}

// takenBefore is build_taken for a Take an earlier run of zcp sent at an older main.
const takenBefore = "build_taken before"

const takenOtherSetup = "build_taken with another setup"

// takenUnread is build_taken with HQ's state unanswered at the next two reads.
const takenUnread = "build_taken unread"

// take is HQ's one Take of a queued build; repeated is the second send of one HQ recorded.
func (l *previewLife) take(req *http.Request, repeated bool) (*http.Response, error) {
	var take hq.PreviewBuildTake
	if err := json.NewDecoder(req.Body).Decode(&take); err != nil {
		return nil, err
	}
	if l.refusal == takenOtherSetup {
		take.Parts[0].Setup = "previous"
	}
	if l.refusal == takenBefore {
		take.Repos[0].Main = strings.Repeat("9", 40)
	}
	l.lock.Lock()
	state := l.build.State
	if state == hq.PreviewBuildQueued {
		l.build.Repos, l.build.TakeID, l.build.Parts = take.Repos, "take-1", nil
		for _, part := range take.Parts {
			l.build.Parts = append(l.build.Parts, hq.PreviewBuildPart{PreviewPart: part.PreviewPart, Main: part.Main})
		}
	}
	l.lock.Unlock()
	if state == hq.PreviewBuildQueued {
		l.keep(hq.PreviewBuildBuilding, "", 45*time.Minute)
		if !repeated {
			return previewTestAnswer(hqtest.Change(l.t, "take.building")), nil
		}
	} else if state != hq.PreviewBuildBuilding {
		return previewTestRefusal(http.StatusConflict, hqtest.Change(l.t, "take.build-ended")), nil
	}
	return previewTestRefusal(http.StatusConflict, hqtest.Change(l.t, "take.build-taken")), nil
}

func (l *previewLife) ImportServices(ctx context.Context, projectID, content string) (*platform.ImportResult, error) {
	return ask(l.outsideLife, "import", func() (*platform.ImportResult, error) {
		return nil, &platform.PlatformError{Code: platform.ErrAPIError, APICode: "serviceStackNameUnavailable", Message: "refused"}
	}, func() (*platform.ImportResult, error) {
		return l.previewProject.ImportServices(ctx, projectID, content)
	})
}

// CreateAppVersion is a version whose name Zerops lists.
func (l *previewLife) CreateAppVersion(ctx context.Context, id, name string) (string, error) {
	return ask(l.outsideLife, "create", nil, func() (string, error) {
		version, err := l.previewProject.CreateAppVersion(ctx, id, name)
		l.lock.Lock()
		defer l.lock.Unlock()
		l.WithServiceAppVersions(id, []platform.AppVersionEvent{{ID: version, Status: platform.AppVersionStatusUploading.Status()}})
		l.versions[version] = id + "\x00" + name
		return version, err
	})
}

// BuildAndDeployAppVersion ends in a minute with the version serving.
func (l *previewLife) BuildAndDeployAppVersion(ctx context.Context, version, _, _ string) (*platform.Process, error) {
	ctx = context.WithoutCancel(ctx)
	return askZerops(l.outsideLife, "submit", func() (*platform.Process, error) {
		l.lock.Lock()
		id, name, _ := strings.Cut(l.versions[version], "\x00")
		l.lock.Unlock()
		process := platform.Process{ID: "build-" + id, ActionName: "stack.build", Status: "RUNNING", Created: time.Now().Format(time.RFC3339Nano),
			ServiceStacks: []platform.ServiceStackRef{{ID: id}}, AppVersion: &platform.ProcessAppVersion{ID: version, Name: name}}
		asked := process
		l.WithProcess(&asked).WithProjectProcesses([]platform.Process{asked})
		l.WithServiceAppVersions(id, []platform.AppVersionEvent{{ID: version, Status: platform.BuildStatusBuilding.Status()}})
		time.AfterFunc(time.Minute, func() {
			ended := process
			ended.Status = platform.ProcessStatusFinished
			l.WithProcess(&ended).WithProjectProcesses([]platform.Process{ended})
			l.WithServiceAppVersions(id, []platform.AppVersionEvent{{ID: version, Status: platform.AppVersionStatusActive.Status()}})
			l.update(ctx, id, func(svc *platform.ServiceStack) { svc.Ports = []platform.Port{{Port: 80, Scheme: "http"}} })
			l.serve(ctx, id, version)
		})
		return &process, nil
	})
}

func (l *previewLife) EnableSubdomainAccess(ctx context.Context, id string) (*platform.Process, error) {
	return askZerops(l.outsideLife, "switch-on", func() (*platform.Process, error) {
		process := &platform.Process{ID: "enable-" + id, Status: platform.ProcessStatusFinished}
		l.WithProcess(process)
		l.update(ctx, id, func(svc *platform.ServiceStack) { svc.SubdomainAccess = true })
		return process, nil
	})
}

// release ends the change's one dev copy.
func (l *previewLife) release(_ context.Context, _, _, _ string, confirm func([]ops.LeaseTargetInfo) bool) (ops.LeaseChange, error) {
	leases, err := ops.LeaseBranches(l.dir)
	if err != nil {
		return ops.LeaseChange{}, err
	}
	if len(leases) == 0 || !confirm(leases) {
		return ops.LeaseChange{}, ops.ErrNoLeaseOfBranch
	}
	return ask(l.outsideLife, "release", func() (ops.LeaseChange, error) {
		return ops.LeaseChange{}, &ops.LeaseUnsavedError{}
	}, func() (ops.LeaseChange, error) {
		return ops.LeaseChange{Leases: []ops.LeaseView{{Alias: "codepool-1"}}}, os.Remove(l.dir + "/leases/codepool-1.json")
	})
}

const (
	saysEnded    = "Preview build build-1: repository \"code\": the build accepting change #7 passed and its previews answer, so zcp released the copies of \"feature\": codepool-1"
	saysStay     = "Preview build build-1: repository \"code\": the build accepting change #7 passed and its previews answer, but its copies codepool-1 of \"feature\" stay until the change merges or is dropped"
	saysHeld     = "Preview build build-1: repository \"code\": the build accepting change #7 passed and its previews answer, but its copies codepool-1 of \"feature\" stay while they hold what stands nowhere else, also once the change merges or is dropped"
	prepareAgain = "run Preview build build-1: execute Preview build: admit Preview build: receive the Preview take: the Preview build needs fresh preparation"
	saysTake     = "run Preview build build-1: execute Preview build: admit Preview build: receive the Preview take: take Preview build: hq refused: 409 conflict "
)

func saysKept(outcome hq.PreviewBuildState) string {
	return fmt.Sprintf("Preview build build-1: the build accepting change #7 ended %s, so its dev copies stay: a later accepting build that passes, or the change's merge or drop, ends them", outcome)
}

// HQ keeps one Take per build, so its refusal take_moved cannot come.
// witness: internal/tools/review_build_take.go | if previewTakeRefusal(err) != takeBuildTaken { → if true {
func TestPreviewBuild_RBOutside_EveryAnswerOfACallOutsideHasItsEnd(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		call    string
		end     outsideEnd
		refusal string
		want    string
		says    string
	}{
		{"take", endAnswered, "", "passed after 1m1s, sent 1, copies end", saysEnded},
		{"take", endRefused, "build_ended", "stopped after 0s, sent 1, copies stay", saysTake + "(build_ended)"},
		{"take", endRefused, "build_taken", "passed after 1m1s, sent 1, copies stay", saysTake + "(build_taken)"},
		{"take", endRefused, "main_moved", "passed after 1m11s, sent 2, copies end", saysEnded},
		{"take", endRefused, "mate_gone", "void mate_gone after 0s, sent 1, copies stay", saysTake + "(mate_gone)"},
		{"take", endRefused, "revision_moved", "void revision_moved after 0s, sent 1, copies stay", saysTake + "(revision_moved)"},
		{"take", endUnwritten, "", "passed after 1m11s, sent 2, copies end", saysEnded},
		{"take", endWritten, "", "passed after 1m1s, sent 1, copies stay", prepareAgain},
		{"take", endZCP, "", "passed after 1m1s, sent 1, copies stay", ""},
		{"import", endAnswered, "", "passed after 1m1s, sent 1, copies end", saysEnded},
		{"import", endRefused, "", "failed after 0s, sent 1, copies stay", saysKept(hq.PreviewBuildFailed)},
		{"import", endUnwritten, "", "unavailable a part's preview did not answer: apistage. apistage: the change has no preview of the part yet after 1h0m0s, sent 1, copies stay", saysKept(hq.PreviewBuildUnavailable)},
		{"import", endWritten, "", "passed after 1m1s, sent 1, copies end", saysEnded},
		{"import", endZCP, "", "passed after 1m1s, sent 1, copies end", saysEnded},
		{"submit", endAnswered, "", "passed after 1m1s, sent 1, copies end", saysEnded},
		{"submit", endRefused, "", "failed after 0s, sent 1, copies stay", "Preview build build-1, part apistage: refused\n" + saysKept(hq.PreviewBuildFailed)},
		{"submit", endUnwritten, "", "passed after 1m11s, sent 2, copies end", saysEnded},
		{"submit", endWritten, "", "passed after 1m1s, sent 1, copies end", saysEnded},
		{"submit", endZCP, "", "passed after 1m1s, sent 1, copies end", saysEnded},
		{"progress", endAnswered, "", "passed after 1m1s, sent 7, copies end", saysEnded},
		{"progress", endRefused, "build_ended", "stopped after 0s, sent 1, copies stay", "run Preview build build-1: execute Preview build: stopped before its end: run Preview part apistage: report build start: write Preview progress: receive Preview progress: write Preview build: report progress: hq refused: 409 conflict (build_ended)"},
		{"progress", endUnwritten, "", "passed after 1m11s, sent 8, copies end", saysEnded},
		{"progress", endWritten, "", "passed after 1m11s, sent 8, copies end", saysEnded},
		{"progress", endZCP, "", "passed after 1m1s, sent 9, copies end", saysEnded},
		{"finish", endAnswered, "", "passed after 1m1s, sent 1, copies end", saysEnded},
		{"finish", endRefused, "build_ended", "stopped after 1m1s, sent 1, copies stay", "run Preview build build-1: execute Preview build: could not finish the Preview build at HQ: write Preview build: finish Preview build: hq refused: 409 conflict (build_ended)"},
		{"finish", endUnwritten, "", "passed after 1m11s, sent 2, copies end", saysEnded},
		{"finish", endWritten, "", "passed after 1m1s, sent 1, copies stay", ""},
		{"finish", endZCP, "", "passed after 1m1s, sent 1, copies stay", ""},
		{"release", endAnswered, "", "passed after 1m1s, sent 1, copies end", saysEnded},
		{"release", endRefused, "", "passed after 1m1s, sent 1, copies stay", saysHeld + ": "},
		{"release", endUnwritten, "", "passed after 1m1s, sent 1, copies stay", saysStay + " (no answer: unexpected EOF)"},
		{"release", endWritten, "", "passed after 1m1s, sent 1, copies end", saysStay + " (no answer: unexpected EOF)"},
		{"release", endZCP, "", "passed after 1m1s, sent 1, copies end", ""},
		{"switch-on", endAnswered, "", "passed after 1m1s, sent 1, copies end", saysEnded},
		{"switch-on", endRefused, "", "passed after 1m11s, sent 2, copies end", saysEnded},
		{"switch-on", endUnwritten, "", "passed after 1m11s, sent 2, copies end", saysEnded},
		{"switch-on", endWritten, "", "passed after 1m11s, sent 1, copies end", saysEnded},
		{"switch-on", endZCP, "", "passed after 1m1s, sent 1, copies end", saysEnded},
	} {
		t.Run(strings.TrimSpace(fmt.Sprintf("%s %s %s", tc.call, tc.end, tc.refusal)), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				if got, says := previewOutside(t, tc.call, tc.refusal, 0, tc.end); got != tc.want || says != tc.says {
					t.Errorf("the build %s\nsaying %q\nwant %s\nsaying %q", got, says, tc.want, tc.says)
				}
			})
		})
	}
}

// previewOutside is how the Accept ended with the kind's first sends meeting
// ends in turn, and what zcp said. The Mate's link opens again after opens,
// never on 0.
func previewOutside(t *testing.T, kind, refusal string, opens time.Duration, ends ...outsideEnd) (ended, says string) {
	t.Helper()
	dir := t.TempDir()
	outsideStage(t, dir)
	time.Sleep(time.Until(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)))
	writeHQLeaseRecord(t, dir, "codepool", 1, "https://hq.example/git/org/app/code", "feature")
	calls := make(map[string]outsideEnd)
	for i, end := range ends {
		calls[fmt.Sprintf("%s %d", kind, i+1)] = end
	}
	w := &previewWorld{outside: newOutside(calls), t: t, refusal: refusal, start: time.Now(), deadline: time.Now().Add(2 * time.Hour),
		versions: make(map[string]string), build: previewTestState(t, hqtest.Change(t, "state.previewBuild.queued")).Mate.PreviewBuilds[0],
		previewProject: &previewProject{Mock: platform.NewMock().WithProject(&platform.Project{ID: "project"}).
			WithServices([]platform.ServiceStack{previewTestMain()}).WithPushes(make(chan struct{}))}}
	w.live(dir)
	if opens > 0 {
		time.AfterFunc(opens, func() { w.life.opened <- struct{}{} })
	}
	for range 4 * 60 * 60 {
		time.Sleep(time.Second)
		if w.expire() {
			break
		}
	}
	time.Sleep(time.Hour)
	synctest.Wait()
	w.life.finish()
	copies := "copies end"
	if len(leaseRecordsLeft(t, w.life.dir)) > 0 {
		copies = "copies stay"
	}
	outcome := strings.TrimSpace(fmt.Sprintf("%s %s", w.build.State, w.build.Reason))
	return fmt.Sprintf("%s after %s, sent %d, %s", outcome, w.ended.Sub(w.start).Round(time.Second), w.sent[kind], copies), strings.Join(w.lines, "\n")
}

// outsideStage records main's preview of the one repository.
func outsideStage(t *testing.T, dir string) {
	t.Helper()
	meta := &workflow.ServiceMeta{Hostname: "apidev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"},
		Stages: []topology.StageRef{{Hostname: "apistage", SetupName: "api"}}}
	if err := workflow.WriteServiceMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
}
