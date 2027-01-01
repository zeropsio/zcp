package tools

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/testhttp"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

const stoppedOnGitHub = "https://github.com/acme/app"

func connectionSays(word, label, line, turn string) *hq.Connection {
	c := &hq.Connection{Stands: hq.Says{Word: word, Label: label, Line: line}}
	if turn != "" {
		c.Turn = &turn
	}
	return c
}

// HM-FIRSTSTOP: A Mate hears each stop of a repository's GitHub connection once, with HQ's reason and that merging waits, also when it begins beside one already stopped; an unclear or unfamiliar answer keeps the stop as told, or, where none was, says the one the repository's origin reports, and recovery says the mirror anew; breaks: a Mate works for days beside a suspended GitHub app and nobody hears why its merge waits, or it says the same reason at every pass.
// witness: internal/tools/hq_github_mirror.go | case now.StopWord != "" && now.StopWord != told.StopWord: → case now.StopWord != "" && told.Mirror != "":
// witness: internal/tools/hq_github_mirror.go | case now.StopWord != "" && now.StopWord != told.StopWord: → case now.StopWord != "":
// witness: internal/tools/hq_github_mirror.go | cmp.Or(github.Word, told.StopWord, unnamedStop) → cmp.Or(github.Word, unnamedStop)
// witness: internal/tools/hq_github_mirror.go | listed.GitHub(origin) → listed.GitHub(nil)
// witness: internal/tools/hq_github_mirror.go | case hq.GitHubUnknown: → case hq.GitHubStand(-1):
// witness: internal/hq/repos.go | "main_refused": false, → "main_refused": true,
func TestTellMirror_HMFirstStop_SaysEachStopOnce(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	hqc, err := hq.Open(testhttp.Own(t), hq.Identity{Origin: "https://hq.example", Key: "k", ProjectID: labMate, OrgID: labOrg})
	if err != nil {
		t.Fatal(err)
	}
	app := &hq.RepoRemote{URL: stoppedOnGitHub, Via: hq.RemoteViaApp}
	gone := &hq.RepoRemote{URL: stoppedOnGitHub, Via: hq.RemoteViaApp, InvalidSince: "2026-12-29T10:00:00Z", GitHubState: hq.GitHubArchived}
	suspended := connectionSays("suspended", "Suspended", "GitHub suspended the GitHub app on acme.", hq.TurnStructureWriters)
	archived := connectionSays("archived", "Archived", "GitHub archived this repository.", "")
	inStep := connectionSays("in_step", "In sync", "Mate and GitHub are in sync.", "nobody")
	down := &hq.RepoOrigin{URL: stoppedOnGitHub, Mode: hq.OriginOnGitHub, Main: hq.OriginMainStopped}
	for _, step := range []struct {
		name   string
		repo   hq.AppRepo
		want   []string
		origin *hq.RepoOrigin
	}{
		{"a Mate begins beside a stop", hq.AppRepo{Remote: app, Connection: suspended}, []string{"GitHub suspended the GitHub app on acme.", "Keep working against origin in Mate.", "Merging waits for an Owner or Admin to restore access.", "Never push directly to GitHub."}, nil},
		{"the same stop", hq.AppRepo{Remote: app, Connection: suspended}, nil, nil},
		{"HQ cannot tell", hq.AppRepo{Remote: app, Connection: connectionSays("unknown", "Connection unclear", "", "")}, nil, nil},
		{"a word of tomorrow", hq.AppRepo{Remote: app, Connection: connectionSays("resting", "Resting", "", "")}, nil, nil},
		{"another reason", hq.AppRepo{Remote: gone, Connection: archived}, []string{"GitHub archived this repository.", "Merging waits until that is solved."}, nil},
		{"HQ cannot tell whether it is over", hq.AppRepo{Remote: app, Connection: connectionSays("unknown", "Connection unclear", "", "")}, nil, down},
		{"recovery", hq.AppRepo{Remote: app, Connection: inStep}, []string{"HQ mirrors it to GitHub now (acme/app)"}, nil},
		{"in step still", hq.AppRepo{Remote: app, Connection: inStep}, nil, nil},
		{"GitHub's branch rules refuse HQ's push of main, and pull requests merge", hq.AppRepo{Remote: app, Connection: connectionSays("main_refused", "Push refused", "GitHub refused Mate’s push of main. Check the branch rules there.", hq.TurnStructureWriters)}, nil, nil},
		{"the first reason again", hq.AppRepo{Remote: app, Connection: suspended}, []string{"GitHub suspended the GitHub app on acme."}, nil},
		{"disconnected", hq.AppRepo{Connection: connectionSays("mate_only", "Only in Mate", "", "nobody")}, []string{"is over: its GitHub remote was disconnected", "Merging in Mate no longer waits for it."}, nil},
		{"disconnected still", hq.AppRepo{Connection: connectionSays("mate_only", "Only in Mate", "", "nobody")}, nil, nil},
		{"a stop with no answer on the connection", hq.AppRepo{Remote: app}, []string{"Its GitHub connection has stopped. The repository is archived or gone there", "a person restores it in Mate. Keep working", "Merging waits until that is solved."}, down},
		{"the same stop under a word of tomorrow", hq.AppRepo{Remote: app, Connection: connectionSays("resting", "Resting", "", "")}, nil, down},
		{"its reason named", hq.AppRepo{Remote: app, Connection: suspended}, []string{"GitHub suspended the GitHub app on acme."}, down},
		{"over", hq.AppRepo{Remote: app, Connection: inStep}, []string{"HQ mirrors it to GitHub now (acme/app)"}, nil},
		{"a word of tomorrow stops it, and says why", hq.AppRepo{Remote: app, Connection: connectionSays("resting", "Resting", "GitHub put this repository to rest.", "")}, []string{"GitHub put this repository to rest."}, down},
		{"HQ reaches it again and names nothing", hq.AppRepo{Remote: app}, []string{"HQ mirrors it to GitHub now (acme/app)"}, nil},
	} {
		lines := tellMirror(stateDir, hqc, labApp, "appdev", step.repo, step.origin, mergeGuidance{known: true}, repoRoute{}, false)
		said := strings.Join(lines, "\n")
		if len(lines) != min(len(step.want), 1) {
			t.Fatalf("%s: said %q", step.name, lines)
		}
		for _, want := range step.want {
			if !strings.Contains(said, want) {
				t.Errorf("%s: %q misses %q", step.name, said, want)
			}
		}
	}
}

// HM-STOPREAD: A stop told is read again though no change, pair, lease or GitHub origin names its repository any more, and a list HQ cuts short changes nothing told; breaks: a Mate keeps saying merging waits after the connection was removed, or a cut list ends a stop that stands.
// witness: internal/workflow/hq_repo_told.go | t.Mirror != "" || t.StopWord != "" → t.Mirror != ""
func TestMirrorPass_HMStopRead_ReadsAToldStopAgain(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	const app = "app-1"
	if err := workflow.TellHQRepo(stateDir, app, "appdev", func(told *workflow.HQRepoTold) error {
		told.StopWord = "suspended"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !hqChangesHaveRepo(stateDir, nil) {
		t.Fatal("a told stop alone does not bring the repository pass")
	}
	id := hq.Identity{Origin: "https://hq.example", Key: "unit-key", ProjectID: "p1"}
	state, err := hq.NewHQMateStateSource(hqtest.StateHQ(`{"rev":1,"projectId":"p1","appId":"app-1","repos":[],"changes":[],"chief":null}`, nil), id, filepath.Join(stateDir, "mate.json")).Read(hq.MatePartRepos).State()
	if err != nil {
		t.Fatal(err)
	}
	pass := func(list string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, list) }))
		defer srv.Close()
		hqc, err := hq.Open(srv.Client(), hq.Identity{Origin: srv.URL, Key: "unit-key", ProjectID: "p1"})
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(hqMirrorPass(t.Context(), stateDir, hqc, state, nil, false), "\n")
	}
	if said := pass(`{"repos":[],"next":"api"}`); said != "" || workflow.ReadHQRepoTold(stateDir, app, "appdev").StopWord != "suspended" {
		t.Errorf("a list cut short says %q and leaves %+v told", said, workflow.ReadHQRepoTold(stateDir, app, "appdev"))
	}
	if said := pass(`{"repos":[]}`); !strings.Contains(said, "is over") || workflow.ReadHQRepoTold(stateDir, app, "appdev").StopWord != "" {
		t.Errorf("a whole list without the repository says %q and leaves %+v told", said, workflow.ReadHQRepoTold(stateDir, app, "appdev"))
	}
}

// HM-OLDACTS: The command that realigns GitHub and HQ, a fetch from GitHub with it, is offered only while the connection works, whatever HQ's sentence on it, and offered once it works again; breaks: a Mate is sent to fetch from a repository whose app GitHub suspended, and tells the person its own failed fetch.
// witness: internal/hq/repos.go | case r.Connection != nil && !settled: → case r.Connection == nil && !settled:
func TestTellMirror_HMOldActs_OffersTheRealignmentWhileItWorks(t *testing.T) {
	t.Parallel()
	hqc, err := hq.Open(testhttp.Own(t), hq.Identity{Origin: "https://hq.example", Key: "k", ProjectID: labMate, OrgID: labOrg})
	if err != nil {
		t.Fatal(err)
	}
	diverged := &hq.RepoRemote{URL: stoppedOnGitHub, Via: hq.RemoteViaApp, DivergedSince: "2026-12-12T14:47:58.000Z"}
	said := func(dir, word string, again bool) string {
		return strings.Join(tellMirror(dir, hqc, labApp, "appdev", hq.AppRepo{Remote: diverged, Connection: connectionSays(word, "x", "Another sentence.", "mate")}, nil, mergeGuidance{known: true}, plannedRoute(handedOverCopy()), again), "\n")
	}
	const fetch = "fetch " + stoppedOnGitHub
	for _, word := range []string{"suspended", "out_of_reach", "unknown", "resting"} {
		dir := t.TempDir()
		if got := said(dir, word, true); strings.Contains(got, fetch) || strings.Contains(got, "HQ mirrors it to GitHub now") {
			t.Errorf("%s: a fetch from GitHub is offered: %s", word, got)
		}
		if got := said(dir, "both_moved", false); !strings.Contains(got, fetch) || !strings.Contains(got, "checkout -b "+realignBranch) {
			t.Errorf("after %s: no realignment: %s", word, got)
		}
	}
}

// HM-STARTSTOP: Develop's start says of a pair whose GitHub connection stopped that merging waits, HQ's sentence and who restores it, even where its remote is still valid; breaks: the start says HQ mirrors a repository whose app GitHub suspended.
// witness: internal/hq/repos.go | return a.Why + "; an Owner or Admin restores it in Mate" → return a.Why
func TestKeptOnGitHub_HMStartStop_SaysTheStop(t *testing.T) {
	t.Parallel()
	said := startSays(t, connectionSays("suspended", "Suspended", "GitHub suspended the GitHub app.", hq.TurnStructureWriters))
	if !strings.Contains(said, "its GitHub connection has stopped: GitHub suspended the GitHub app; an Owner or Admin restores it in Mate. Merging waits.") || strings.Contains(said, "which HQ mirrors") {
		t.Errorf("develop's start says %q", said)
	}
}

// HM-STARTUNCLEAR: Develop's start calls the mirror's state unknown while HQ's answer on the connection is unclear or a word this zcp does not know; breaks: the start says HQ mirrors a repository HQ cannot reach.
// witness: internal/tools/hq_origin_kept.go | case hq.GitHubUnknown: → case hq.GitHubStand(-1):
func TestKeptOnGitHub_HMStartUnclear_ClaimsNoMirror(t *testing.T) {
	t.Parallel()
	for _, word := range []string{"unknown", "resting"} {
		if said := startSays(t, connectionSays(word, "x", "", "")); !strings.Contains(said, "mirror status is unknown") || strings.Contains(said, "which HQ mirrors") {
			t.Errorf("%s: develop's start says %q", word, said)
		}
	}
}

// HM-STARTFETCH: Develop's start names the fetch that continues a branch pushed to GitHub only while GitHub answers one, also where refused files hold merging; breaks: an agent is given a fetch GitHub refuses.
// witness: internal/tools/hq_origin_kept.go | if github.Fetches() && → if
func TestKeptOnGitHub_HMStartFetch_OnlyWhileItWorks(t *testing.T) {
	t.Parallel()
	for word, want := range map[string]bool{"in_step": true, "content_refused": true, "suspended": false, "unknown": false, "resting": false} {
		said := startSays(t, connectionSays(word, "x", "A sentence.", ""))
		if got := strings.Contains(said, "fetch "+stoppedOnGitHub); got != want {
			t.Errorf("%s: a fetch from GitHub offered %v, want %v: %s", word, got, want, said)
		}
	}
}

// startSays is develop's start on a pair kept on GitHub whose origin just moved off it.
func startSays(t *testing.T, connection *hq.Connection) string {
	t.Helper()
	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "appdev", Mode: topology.PlanModeDev, HQ: &workflow.HQRepoRef{AppID: labApp, Repo: "app",
		Origin:      &workflow.HQOrigin{Mode: hq.OriginOnGitHub, URL: stoppedOnGitHub},
		OriginMoved: &workflow.HQOriginMoved{From: stoppedOnGitHub, To: "https://hq.example/git/o/a/app.git"}}}); err != nil {
		t.Fatal(err)
	}
	return strings.Join(hqKeptOnGitHub(dir, hq.MateRead{}, func(string) ([]hq.AppRepo, error) {
		return []hq.AppRepo{{Name: "app", Remote: &hq.RepoRemote{URL: stoppedOnGitHub, Via: hq.RemoteViaApp}, Connection: connection}}, nil
	}), "\n")
}
