package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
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

// acceptTakeRig is change #7 of application app-1 on branch feature, leased
// in repositories appdev (webpool-1) and api (apipool-1), beside a lease of
// another branch (apipool-2): it takes a queued build of origin with an empty
// part set, which HQ answers at the Take, through the release zcp makes
// itself over the real lease operations, the copies' unsaved work as files.
// It answers the leases still held and the lines the build said.
func acceptTakeRig(t *testing.T, origin hq.PreviewBuildOrigin, files map[string]string) ([]string, []string) {
	t.Helper()
	return acceptTakeRigWith(t, origin, files, nil)
}

// acceptTakeRigWith is acceptTakeRig with a copy zcp holds for a caller of
// the Draft (DP-44) on branch feature in each repository of callers, on its
// pool <repository>pool.
func acceptTakeRigWith(t *testing.T, origin hq.PreviewBuildOrigin, files map[string]string, callers []string) ([]string, []string) {
	t.Helper()
	dir, deps := acceptCopies(t, files, callers)
	return acceptTakeRigIn(t, origin, dir, deps)
}

// acceptTakeRigIn is acceptTakeRig over the copies acceptCopies made.
func acceptTakeRigIn(t *testing.T, origin hq.PreviewBuildOrigin, dir string, deps ops.LeaseDeps) ([]string, []string) {
	t.Helper()
	state, build := acceptBuildState(t, origin)
	hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
		return previewTestAnswer(recordedReceipt(t, "take.passed")), nil
	})
	d := previewTestDeps(t)
	d.stateDir, d.release = dir, settledRelease(deps)
	var mu sync.Mutex
	var lines []string
	work := previewTestWork(state, build)
	work.log = func(line string) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, line)
	}
	if err := executePreviewBuild(t.Context(), d, hqc, work, previewPrepared{at: previewMainsAt(t, state)}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	return leaseRecordsLeft(t, dir), lines
}

// acceptCopies is the rig's state directory with its three leases and a
// caller's copy in each repository of callers, acquired at
// 2026-10-25T10:00:00Z, and the real lease operations over them.
func acceptCopies(t *testing.T, files map[string]string, callers []string) (string, ops.LeaseDeps) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("ZCP_MATE_ENABLED", "1")
	t.Setenv(mate.EnvStatusFile, filepath.Join(dir, "status.json"))
	const api = "https://hq.example/git/org-1/app-1/api"
	writeHQLeaseRecord(t, dir, "webpool", 1, leaseReleaseHQRepo, "feature")
	writeHQLeaseRecord(t, dir, "apipool", 1, api, "feature")
	writeHQLeaseRecord(t, dir, "apipool", 2, api, "other")
	names := append(make([]string, 0, 2+len(callers)), "webpool", "apipool")
	for _, repo := range callers {
		writeHQLeaseRecord(t, dir, repo+"pool", 1, "https://hq.example/git/org-1/app-1/"+repo, "feature")
		markCallerCopy(t, dir, repo+"pool-1")
		names = append(names, repo+"pool")
	}
	pools := make([]platform.ServiceStack, 0, len(names))
	for _, pool := range names {
		pools = append(pools, platform.ServiceStack{ID: "svc-" + pool, Name: pool, ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}})
	}
	client := platform.NewMock().WithProject(&platform.Project{ID: "p1"}).WithServices(pools)
	for _, pool := range pools {
		client = client.WithServiceEnv(pool.ID, []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: "test-bearer"}})
	}
	deps := ops.LeaseDeps{Client: client, ProjectID: "p1", StateDir: dir, SSH: &guardSSH{files: files},
		Swarm: func(string, string) ops.SwarmAPI { return mateCopySwarm{} }, Env: func(string) (string, bool) { return "", false }}
	return dir, deps
}

// acceptBuildState is HQ's state of the rig's change with its queued build
// of origin.
func acceptBuildState(t *testing.T, origin hq.PreviewBuildOrigin) (previewStateFixture, hq.PreviewBuild) {
	t.Helper()
	state := previewTestState(t, hqtest.Change(t, "state.previewBuild.queued"))
	app := "app-1"
	state.Mate.AppID, state.Mate.Changes[0].Branch = &app, "feature"
	build := state.Mate.PreviewBuilds[0]
	build.Origin = origin
	state.Mate.PreviewBuilds[0] = build
	return state, build
}

// non-parallel: a release publishes through the process environment.
// witness: internal/tools/review_build_run.go | if build.Origin == hq.PreviewBuildAccept && (receipt.State == hq.PreviewBuildBuilding || receipt.State == hq.PreviewBuildPassed) { → if false {
// witness: internal/tools/hq_lease_completion.go | 		if group.branch != change.Branch { → 		if false {
// witness: internal/tools/hq_lease_completion.go | 		if head == "" { → 		if false {
func TestPreviewTake_LRAccept_APassedAcceptReleasesTheChangesDevCopies(t *testing.T) {
	held, lines := acceptTakeRig(t, hq.PreviewBuildAccept, nil)
	if !slices.Equal(held, []string{"apipool-2"}) {
		t.Fatalf("held after the Accept's take = %v, lines %q; want only the other branch's apipool-2", held, lines)
	}
	if len(lines) != 2 || !strings.Contains(strings.Join(lines, "\n"), "the build accepting change #7 passed and its previews answer, so zcp released") {
		t.Errorf("lines = %q, want one release line per repository", lines)
	}
}

// non-parallel: a release publishes through the process environment.
// witness: internal/ops/lease_group.go | refusal = members[0].refusal(d) → refusal = members[0].err
// witness: internal/tools/hq_lease_completion.go | stay while they hold what stands nowhere else, also once → stay until
func TestPreviewTake_LRAcceptUnsaved_UnsavedWorkKeepsItsCopy(t *testing.T) {
	for _, tc := range onlyHereWork {
		t.Run(tc.name, func(t *testing.T) {
			held, lines := acceptTakeRig(t, hq.PreviewBuildAccept, map[string]string{"webpool-1": tc.read})
			if !slices.Equal(held, []string{"apipool-2", "webpool-1"}) {
				t.Fatalf("held after the Accept's take = %v, lines %q; want webpool-1 kept for its unsaved work and api's copy released", held, lines)
			}
			said := strings.Join(lines, "\n")
			if !strings.Contains(said, "webpool-1 holds "+tc.said) || !strings.Contains(said, "stay while they hold what stands nowhere else") {
				t.Errorf("lines = %q, want the kept copy named with its work and how long it stays", lines)
			}
		})
	}
}

// onlyHereWork is what a copy's checkouts may alone hold, as the guard's read
// answers it, and how the refused release says it.
var onlyHereWork = []struct{ name, read, said string }{
	{"a changed file", "?? local.txt\n", "1 uncommitted or untracked file(s) (?? local.txt)"},
	{"a stash", "@@ stash stash@{0}: WIP on feature\n", "a git stash"},
	{"uploads", "@@ tree \n!! node_modules/\n!! uploads/\n", "1 file or folder git ignores: uploads/"},
	{"a database file in a linked worktree", "@@ tree /var/www/.crew/crew1-menu\n!! dev.db\n", "1 file or folder git ignores: /var/www/.crew/crew1-menu/dev.db"},
}

// non-parallel: a release publishes through the process environment.
// witness: internal/tools/review_build_run.go | if build.Origin == hq.PreviewBuildAccept && (receipt.State → if (receipt.State
func TestPreviewTake_LRRebuild_ReleasesNothing(t *testing.T) {
	held, lines := acceptTakeRig(t, hq.PreviewBuildRebuild, nil)
	if !slices.Equal(held, []string{"apipool-1", "apipool-2", "webpool-1"}) || len(lines) != 0 {
		t.Fatalf("held after a Rebuild's take = %v, lines %q; want every copy kept and nothing said", held, lines)
	}
}

// non-parallel: a release publishes through the process environment.
// A take resumed after a restart runs the release its earlier run started
// and did not finish, for the copies acquired before that run's take was
// answered, and nothing more: not a release that ran, not one it never
// recorded, and never a group holding a copy acquired for newer work.
// witness: internal/ops/accept_release.go | 		delete(records, build) → 		_ = records
// witness: internal/ops/accept_release.go | 		if resumed { → 		if false {
// witness: internal/tools/hq_lease_completion.go | lease.HQ.Repo != group.repo || !lease.Caller && lease.AcquiredAfter(takenAt) → lease.HQ.Repo != group.repo
func TestPreviewTake_LRAcceptOnce_AResumedTakeReleasesOnlyWhatItsFirstRunOwed(t *testing.T) {
	recorded := func(takenAt string, done bool) func(dir, build string) {
		return func(dir, build string) {
			at, err := time.Parse(time.RFC3339, takenAt)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := ops.AcceptReleaseDue(t.Context(), dir, build, false, at); err != nil {
				t.Fatal(err)
			}
			if done {
				if err := ops.FinishAcceptRelease(t.Context(), dir, build); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	all := []string{"apipool-1", "apipool-2", "webpool-1"}
	for _, tc := range []struct {
		name string
		seed func(dir, build string)
		want []string
	}{
		{name: "the release ran", seed: recorded("2026-10-25T11:00:00Z", true), want: all},
		{name: "the release never recorded", want: all},
		{name: "the release did not finish", seed: recorded("2026-10-25T11:00:00Z", false), want: []string{"apipool-2"}},
		{name: "the copies acquired after the take", seed: recorded("2026-10-25T09:00:00Z", false), want: all},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, deps := acceptCopies(t, nil, nil)
			state, build := acceptBuildState(t, hq.PreviewBuildAccept)
			build.State = hq.PreviewBuildBuilding
			if tc.seed != nil {
				tc.seed(dir, build.ID)
			}
			lines := releaseAcceptedCopies(t.Context(), dir, "app-1", acceptOwed(t, dir, build, true), hq.PreviewBuildPassed, previewTestWork(state, build).read(), settledRelease(deps))
			if held := leaseRecordsLeft(t, dir); !slices.Equal(held, tc.want) {
				t.Errorf("held after a resumed take = %v, lines %q; want %v", held, lines, tc.want)
			}
		})
	}
}

// acceptOwed is the release build's take owes, as the run records it when HQ
// answers the take; resumed is a take an earlier run may have recorded.
func acceptOwed(t *testing.T, dir string, build hq.PreviewBuild, resumed bool) *acceptRelease {
	t.Helper()
	owed, lines := takeAcceptRelease(t.Context(), dir, build, resumed)
	if len(lines) != 0 {
		t.Fatalf("take lines = %q", lines)
	}
	return owed
}

// acceptCopiesInBubble is acceptCopies for a synctest bubble, whose clock
// starts in 2000: the copies were acquired before it.
func acceptCopiesInBubble(t *testing.T) (string, ops.LeaseDeps) {
	t.Helper()
	dir, deps := acceptCopies(t, nil, nil)
	records, err := filepath.Glob(filepath.Join(dir, "leases", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range records {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(strings.ReplaceAll(string(raw), "2026-10-25T10:00:00Z", "1999-12-31T10:00:00Z")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, deps
}

// non-parallel: a release publishes through the process environment.
// A failed Accept build releases nothing: the Mate repairs the change in its
// copies, held through the whole run and past its finish.
// witness: internal/tools/hq_lease_completion.go | 	if outcome == hq.PreviewBuildPassed { → 	if true {
func TestPreviewTake_LRAcceptFailed_AFailedBuildKeepsTheCopies(t *testing.T) {
	dir, deps := acceptCopiesInBubble(t)
	all := []string{"apipool-1", "apipool-2", "webpool-1"}
	synctest.Test(t, func(t *testing.T) {
		d := previewTestDeps(t)
		d.stateDir, d.release = dir, settledRelease(deps)
		meta := &workflow.ServiceMeta{Hostname: "apidev", HQ: &workflow.HQRepoRef{AppID: "app-1", Repo: "code"},
			Stages: []topology.StageRef{{Hostname: "apistage", SetupName: "api"}}}
		if err := workflow.WriteServiceMeta(d.stateDir, meta); err != nil {
			t.Fatal(err)
		}
		candidate := previewCandidateName("build-1", hqtest.PreviewMain, hqtest.PreviewHead)
		d.client.(*platform.Mock).WithProjectProcesses([]platform.Process{reviewTestProcess(ops.AppVersionName(candidate), platform.ProcessStatusFailed)}).
			WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: "version", Status: platform.BuildStatusBuildFailed.Status()}})
		finished := make(chan []string, 1)
		d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/api/mate/recipe/mate":
				return previewTestAnswer(hqtest.Recipe(t, "tier.absent")), nil
			case "/api/mate/preview-builds/build-1/take":
				return previewTestAnswer(hqtest.Change(t, "take.building")), nil
			case "/api/mate/preview-builds/build-1/progress":
				_, reply := previewAnswerProgress(t, req)
				return reply, nil
			case "/api/mate/preview-builds/build-1/finish":
				finished <- leaseRecordsLeft(t, dir)
				return previewTestAnswer(hqtest.Change(t, "finish.failed")), nil
			default:
				return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
			}
		})
		state, _ := acceptBuildState(t, hq.PreviewBuildAccept)
		var mu sync.Mutex
		var lines []string
		o := previewObserver{read: state.read, mains: finishedMains(state.read()), deps: func(context.Context) (devGitDeps, bool) { return d, true },
			log: func(line string) {
				mu.Lock()
				defer mu.Unlock()
				lines = append(lines, line)
			}, jobs: make(map[string]*previewJob), retry: make(chan previewRetry), done: make(chan previewDone)}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started := make(chan hq.MateRead, 1)
		started <- state.read()
		go o.run(ctx, started, nil, nil)
		select {
		case held := <-finished:
			if !slices.Equal(held, all) {
				t.Errorf("held at the failed build's finish = %v, want every copy", held)
			}
		case <-time.After(70 * time.Minute):
			t.Fatal("the build did not finish")
		}
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		if held := leaseRecordsLeft(t, dir); !slices.Equal(held, all) || !strings.Contains(strings.Join(lines, "\n"), "the build accepting change #7 ended failed, so its dev copies stay") {
			t.Errorf("held after the failed build = %v, lines %q; want every copy kept and the line saying so", held, lines)
		}
		if owed, _ := takeAcceptRelease(t.Context(), dir, hq.PreviewBuild{ID: "build-1", Number: 7}, true); owed != nil {
			t.Errorf("a resumed take of the failed build owes %+v, want nothing", owed)
		}
	})
}

// non-parallel: a release publishes through the process environment.
// witness: internal/tools/review_build_run.go | 	if err := ops.FinishAcceptRelease(context.WithoutCancel(ctx), d.stateDir, work.build.ID); err != nil { → 	if err := ctx.Err(); err != nil {
// witness: internal/tools/review_build_run.go | return time.Since(p.seen) > previewEndLate → return false
// witness: internal/tools/review_build_run.go | return time.Since(p.seen) > previewEndLate → return true
// witness: internal/tools/review_build_run.go | cmp.Or(end.SeenAt, time.Unix(0, 0))} → end.SeenAt}
func TestPreviewTake_LRAcceptLate_AnEndSentAfterARestartReleasesTheCopiesInTime(t *testing.T) {
	all := []string{"apipool-1", "apipool-2", "webpool-1"}
	for _, tc := range []struct {
		name    string
		ago     time.Duration // since the pass was seen, 0 when its file has no time
		takenAt string        // the recorded take, "" for now
		held    []string
		line    string
	}{
		{"seconds after the pass", 5 * time.Second, "", []string{"apipool-2"}, "zcp released"},
		{"ten minutes after the pass", 10 * time.Minute, "", all, "so its dev copies stay"},
		{"an end kept without its time", 0, "", all, "so its dev copies stay"},
		{"seconds after the pass, the copies acquired after the take", 5 * time.Second, "2026-10-25T09:00:00Z", all, ""},
		{"ten minutes after the pass, the copies acquired after the take", 10 * time.Minute, "2026-10-25T09:00:00Z", all, "so its dev copies stay"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, deps := acceptCopies(t, nil, nil)
			state, build := acceptBuildState(t, hq.PreviewBuildAccept)
			at := time.Now()
			if tc.takenAt != "" {
				var err error
				if at, err = time.Parse(time.RFC3339, tc.takenAt); err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := ops.AcceptReleaseDue(t.Context(), dir, build.ID, false, at); err != nil {
				t.Fatal(err)
			}
			build.State, build.TakeID = hq.PreviewBuildBuilding, "take-1"
			end := ops.PreviewEnd{PreviewBuildFinish: hq.PreviewBuildFinish{TakeID: "take-1", Outcome: hq.PreviewBuildPassed,
				Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead, BuiltTree: reviewTestTree}}}}
			if tc.ago != 0 {
				end.SeenAt = time.Now().Add(-tc.ago)
			}
			if err := ops.KeepPreviewEnd(dir, build.ID, end); err != nil {
				t.Fatal(err)
			}
			d := previewTestDeps(t)
			d.stateDir, d.release = dir, settledRelease(deps)
			var lines []string
			work := previewTestWork(state, build)
			work.log = func(line string) { lines = append(lines, line) }
			hqc := previewTestHQ(t, func(*http.Request) (*http.Response, error) {
				return previewTestAnswer(recordedReceipt(t, "take.passed")), nil
			})
			sent, err := resumeTestEnd(t, d, hqc, work)
			if held := leaseRecordsLeft(t, dir); err != nil || !sent || !slices.Equal(held, tc.held) || !strings.Contains(strings.Join(lines, "\n"), tc.line) {
				t.Errorf("sent %v, %v; held %v, lines %q; want the end sent, %v held and a line with %q", sent, err, held, lines, tc.held, tc.line)
			}
			if owed, _ := takeAcceptRelease(t.Context(), dir, build, true); owed != nil {
				t.Errorf("the settled build still owes %+v", owed)
			}
		})
	}
}

// non-parallel: a release publishes through the process environment.
// The observer withdraws a build's job, cancelling its context, once a read
// names the build passed: the release that settles it runs on regardless.
// witness: internal/tools/review_build_run.go | 	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), acceptReleaseBound) → 	ctx, cancel := context.WithTimeout(ctx, acceptReleaseBound)
func TestPreviewTake_LRAcceptWithdrawn_TheReleaseOutlivesTheWithdrawnJob(t *testing.T) {
	dir, deps := acceptCopies(t, nil, nil)
	state, build := acceptBuildState(t, hq.PreviewBuildAccept)
	d := previewTestDeps(t)
	settled := settledRelease(deps)
	d.stateDir = dir
	d.release = func(ctx context.Context, repo, branch, head string, confirm func([]ops.LeaseTargetInfo) bool) (ops.LeaseChange, error) {
		if err := ctx.Err(); err != nil {
			return ops.LeaseChange{}, err // the guard's ssh ends with its context
		}
		return settled(ctx, repo, branch, head, confirm)
	}
	var lines []string
	work := previewTestWork(state, build)
	work.log = func(line string) { lines = append(lines, line) }
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	settleAcceptRelease(ctx, d, work, acceptOwed(t, dir, build, false), hq.PreviewBuildPassed)
	if held := leaseRecordsLeft(t, dir); !slices.Equal(held, []string{"apipool-2"}) {
		t.Errorf("held after a passed build whose job was withdrawn = %v, lines %q; want only the other branch's apipool-2", held, lines)
	}
}

// non-parallel: a release publishes through the process environment.
// A push after the pass made the change a Draft again: its copies run that
// newer work, so the passed build's release leaves them.
// witness: internal/tools/hq_lease_completion.go | 	if change.Previews == hq.PreviewsStop { → 	if false {
func TestPreviewTake_LRAcceptDraftAgain_ANewerDraftKeepsItsCopies(t *testing.T) {
	dir, deps := acceptCopies(t, nil, nil)
	state, build := acceptBuildState(t, hq.PreviewBuildAccept)
	state.Mate.Changes[0].Previews = hq.PreviewsStop
	lines := releaseAcceptedCopies(t.Context(), dir, "app-1", acceptOwed(t, dir, build, false), hq.PreviewBuildPassed, previewTestWork(state, build).read(), settledRelease(deps))
	if held := leaseRecordsLeft(t, dir); !slices.Equal(held, []string{"apipool-1", "apipool-2", "webpool-1"}) || !strings.Contains(strings.Join(lines, "\n"), "is a Draft again") {
		t.Errorf("held = %v, lines %q; want every copy kept for the newer Draft and the line saying so", held, lines)
	}
}

// markCallerCopy records the lease at alias as zcp's copy of a Draft's
// caller, as the callers pass leases it.
func markCallerCopy(t *testing.T, stateDir, alias string) {
	t.Helper()
	path := filepath.Join(stateDir, "leases", alias+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rec map[string]any
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	rec["caller"] = true
	if raw, err = json.Marshal(rec); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// non-parallel: a release publishes through the process environment.
// witness: internal/tools/hq_lease_completion.go | 		if lease.MateHeld { → 		if lease.MateHeld || lease.Caller {
func TestPreviewTake_LRAcceptCaller_ACallersCopyGoesWithTheDraftsCopies(t *testing.T) {
	held, lines := acceptTakeRigWith(t, hq.PreviewBuildAccept, nil, []string{"docs"})
	if !slices.Equal(held, []string{"apipool-2"}) {
		t.Fatalf("held after the Accept's take = %v, lines %q; want the caller's docspool-1 released with the Draft's copies", held, lines)
	}
	if said := strings.Join(lines, "\n"); !strings.Contains(said, `repository "docs"`) || !strings.Contains(said, "docspool-1") {
		t.Errorf("lines = %q, want the caller's repository and copy named", lines)
	}
}

// non-parallel: a release publishes through the process environment.
// witness: internal/tools/hq_lease_completion.go | !lease.Caller && lease.AcquiredAfter(takenAt) → lease.AcquiredAfter(takenAt)
func TestPreviewTake_LRAcceptLateCaller_ACallersCopyLeasedAfterTheTakeGoesToo(t *testing.T) {
	dir, deps := acceptCopies(t, nil, []string{"docs"})
	// The callers pass leased the docs copy half an hour after the take.
	path := filepath.Join(dir, "leases", "docspool-1.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), "2026-10-25T10:00:00Z", "2026-10-25T11:30:00Z", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	state, build := acceptBuildState(t, hq.PreviewBuildAccept)
	build.State = hq.PreviewBuildBuilding
	takenAt, err := time.Parse(time.RFC3339, "2026-10-25T11:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ops.AcceptReleaseDue(t.Context(), dir, build.ID, false, takenAt); err != nil {
		t.Fatal(err)
	}
	lines := releaseAcceptedCopies(t.Context(), dir, "app-1", acceptOwed(t, dir, build, true), hq.PreviewBuildPassed, previewTestWork(state, build).read(), settledRelease(deps))
	if held := leaseRecordsLeft(t, dir); !slices.Equal(held, []string{"apipool-2"}) {
		t.Errorf("held after the Accept's take = %v, lines %q; want the caller's late docspool-1 released with the Draft's copies", held, lines)
	}
}

// non-parallel: a release publishes through the process environment.
// witness: internal/tools/review_build_watch.go | var previewObserverParts = []hq.MatePart{hq.MatePartRepos, hq.MatePartChanges, hq.MatePartPreviewBuilds} → var previewObserverParts = []hq.MatePart{hq.MatePartRepos, hq.MatePartPreviewBuilds}
// witness: internal/tools/hq_lease_completion.go | 	if !branchRead { → 	if !branchRead && false {
func TestPreviewTake_LRAcceptObserverRead_TheObserversReadNamesTheBranchItReleases(t *testing.T) {
	dir, deps := acceptCopies(t, nil, nil)
	state, build := acceptBuildState(t, hq.PreviewBuildAccept)
	build.State = hq.PreviewBuildBuilding
	// HQ down at the take: nothing is released, and the release stays due.
	state.Down = true
	lines := releaseAcceptedCopies(t.Context(), dir, "app-1", acceptOwed(t, dir, build, false), hq.PreviewBuildPassed, state.read(), settledRelease(deps))
	if held := leaseRecordsLeft(t, dir); len(held) != 3 || !strings.Contains(strings.Join(lines, "\n"), "its branch was not read") {
		t.Fatalf("held with HQ down = %v, lines %q; want every copy kept and the unread branch said", held, lines)
	}
	mate, err := json.Marshal(state.Mate)
	if err != nil {
		t.Fatal(err)
	}
	rt := runtime.Info{InContainer: true, MateEnabled: true, ProjectID: state.Mate.ProjectID,
		HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: state.Mate.ProjectID, Key: "test-key",
			StatePath: filepath.Join(dir, "hq-state.json"), HTTP: hqtest.StateHQ(string(mate), nil)}}
	// The resumed take reads the state as the live observer asks it.
	lines = releaseAcceptedCopies(t.Context(), dir, "app-1", acceptOwed(t, dir, build, true), hq.PreviewBuildPassed, hqIdentity(rt).ReadMate(previewObserverParts...), settledRelease(deps))
	if held := leaseRecordsLeft(t, dir); !slices.Equal(held, []string{"apipool-2"}) {
		t.Errorf("held after the resumed take = %v, lines %q; want only the other branch's apipool-2", held, lines)
	}
}

// non-parallel: a release publishes through the process environment.
// witness: internal/tools/hq_lease_completion.go | fmt.Sprintf("the person accepted #%d and its build passed", number) → fmt.Sprint(number)
func TestPreviewTake_LREndNamed_AnAcceptedCopyReleasedAgainSaysWhy(t *testing.T) {
	dir, deps := acceptCopies(t, nil, nil)
	acceptTakeRigIn(t, hq.PreviewBuildAccept, dir, deps)
	change, err := ops.LeaseReleaseChange(t.Context(), deps, "webpool-1", ops.LeaseReleaseBy{}, ops.LeaseDiscard{})
	if err != nil || len(change.Leases) != 1 || !strings.Contains(change.Leases[0].Note, "zcp released it when the person accepted #") {
		t.Fatalf("a release after the Accept = %+v, %v, want it done, with the Accept named", change, err)
	}
}
