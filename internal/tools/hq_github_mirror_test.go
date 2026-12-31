// Tests for: tools/hq_github_mirror.go — the repository pass says once that
// HQ mirrors a repository to GitHub, and once that the two diverged, run
// against a fake HQ that serves real git (hq_lab_test.go).
package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/testhttp"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// kioskOnGitHub is the kiosk's GitHub repository, connected through the
// organisation's GitHub app.
var kioskOnGitHub = hq.RepoOrigin{URL: "https://github.com/acme/kiosk", Mode: hq.OriginOnGitHub}

// TestHQPass_GitHubMirror_SaidOnceWhenHQMirrorsTheRepository is a Mate on
// its project: after every merged change it cherry-picked the change onto
// GitHub's master in a clone of its own and pushed it, as its memory said to.
// Once the organisation's GitHub app connects the repository, HQ mirrors it —
// `main` to GitHub's default branch, each change as its pull request — and a
// sync by hand fights HQ's follow. The pass says so once, when the
// repository's remote becomes the app's; a remote reached with a person's
// token is no mirror and says nothing.
func TestHQPass_GitHubMirror_SaidOnceWhenHQMirrorsTheRepository(t *testing.T) {
	t.Parallel()
	const said = "HQ mirrors it to GitHub now (acme/kiosk)"
	tests := []struct {
		name   string
		origin hq.RepoOrigin
		want   bool
	}{
		{name: "connected through the organisation's GitHub app", origin: kioskOnGitHub, want: true},
		{name: "followed with a person's token", origin: hq.RepoOrigin{URL: kioskOnGitHub.URL, Mode: hq.OriginFollowed}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := newHQLab(t)
			lab.wire()
			if report := lab.passReport(); strings.Contains(report, "mirrors it to GitHub") {
				t.Fatalf("a repository HQ alone keeps is said mirrored:\n%s", report)
			}
			lab.hq.keepOn(tt.origin)

			report := lab.passReport()

			if got := strings.Contains(report, said); got != tt.want {
				t.Fatalf("the pass says %q = %v, want %v:\n%s", said, got, tt.want, report)
			}
			if !tt.want {
				return
			}
			for _, want := range []string{
				`repository "appdev": `,
				"and alone pushes there: its checkout's origin stays its repository in HQ, and `zcp git` refuses a push to GitHub",
				"Drop any note of your own that says to push to GitHub or to sync it after a merge",
				"puts each open change's branch there and opens its pull request",
				"a merged change reaches GitHub as that pull request",
			} {
				if !strings.Contains(report, want) {
					t.Errorf("the pass misses %q:\n%s", want, report)
				}
			}
			if again := lab.passReport(); strings.Contains(again, "mirrors it to GitHub") {
				t.Errorf("the next pass says it again:\n%s", again)
			}
			// Disconnected, so the state no longer names it github: the
			// pass still says once that the mirror stopped.
			lab.hq.keepOn(hq.RepoOrigin{URL: kioskOnGitHub.URL, Mode: hq.OriginFollowed})
			if stopped := lab.passReport(); !strings.Contains(stopped, "HQ no longer mirrors it to GitHub (acme/kiosk)") {
				t.Errorf("a stopped mirror is not said:\n%s", stopped)
			}
			if after := lab.passReport(); strings.Contains(after, "mirrors it to GitHub") {
				t.Errorf("the next pass says the mirror again:\n%s", after)
			}
		})
	}
}

// TestHQPass_GitHubMirror_DivergenceSaidOnceWithTheRealignment: while
// neither GitHub's default branch nor HQ's `main` holds the other, HQ's
// follow moves neither and the repository's remote reads divergedSince. The
// pass says so once, with the one change that brings them back in step — a
// branch holding both, merged, squashed on GitHub, onto which HQ then moves
// `main` (mate-hq protocol, GitHub "Realignment") — in git commands, never a
// force or a rebase; in step again it says nothing, and a later divergence
// is said anew.
func TestHQPass_GitHubMirror_DivergenceSaidOnceWithTheRealignment(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.wire()
	lab.hq.keepOn(kioskOnGitHub)
	lab.passReport()
	lab.hq.diverge("appdev", "2026-10-28T10:00:00.000Z")

	report := lab.passReport()

	for _, want := range []string{
		`repository "appdev": `,
		"have diverged",
		"since 2026-10-28T10:00:00.000Z",
		"zcp git appdev fetch " + kioskOnGitHub.URL + " +HEAD:refs/remotes/github/default",
		"+main:refs/remotes/hq/main",
		"zcp git appdev checkout -b realign-github-20261028100000 refs/remotes/github/default",
		"zcp git appdev merge --allow-unrelated-histories refs/remotes/hq/main",
		"zcp git appdev push " + lab.hq.url + "/git/" + labOrg + "/" + labApp + "/appdev.git realign-github-20261028100000",
		`action="open-change" branch="realign-github-20261028100000"`,
		"squash",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the pass misses %q:\n%s", want, report)
		}
	}
	for _, never := range []string{"--force", "rebase", "origin/HEAD", "set-head"} {
		if strings.Contains(report, never) {
			t.Errorf("the pass names %q:\n%s", never, report)
		}
	}
	if again := lab.passReport(); strings.Contains(again, "have diverged") {
		t.Errorf("the next pass says it again:\n%s", again)
	}
	lab.hq.diverge("appdev", "")
	if inStep := lab.passReport(); strings.Contains(inStep, "have diverged") {
		t.Errorf("a pass in step says they diverged:\n%s", inStep)
	}
	lab.hq.diverge("appdev", "2026-10-29T08:00:00.000Z")
	if later := lab.passReport(); !strings.Contains(later, "since 2026-10-29T08:00:00.000Z") {
		t.Errorf("a later divergence is not said:\n%s", later)
	}
}

// TestDivergedWords_RunsGitInTheService: the realignment is git in the
// repository's dev service through `zcp git <host>` — its origin is HQ, so
// GitHub's default branch is fetched by GitHub's address, which zcp answers
// with a read token for a URL in a fetch's argv, and the fetch and the push
// of HQ name HQ's address, which zcp answers with the Mate's credential —
// never in the agent's own shell on the mount, and never a push to GitHub.
func TestDivergedWords_RunsGitInTheService(t *testing.T) {
	t.Parallel()
	const github = "https://github.com/acme/app"
	lab := newHQLab(t)
	lab.wire()
	hqc, linked := openHQ(lab.hq.client(), lab.rt)
	if !linked {
		t.Fatal("the lab's Mate is not linked")
	}
	address := lab.hq.url + "/git/" + labOrg + "/" + labApp + "/appdev.git"

	free := func(string, string) workflow.WhereCopy { return *handedOverCopy() }
	route := repoDevHost(lab.stateDir, labApp, "appdev").readingCopy(free, "appdev")
	words, _ := divergedWords(hqc, labApp, "appdev", route, github, "2026-10-28T10:00:00.000Z", mergeGuidance{known: true})

	for _, want := range []string{
		"in its dev service appdev",
		"`zcp git appdev fetch " + github + " +HEAD:refs/remotes/github/default`",
		"`zcp git appdev fetch " + address + " +main:refs/remotes/hq/main`",
		"`zcp git appdev checkout -b realign-github-20261028100000 refs/remotes/github/default && zcp git appdev merge --allow-unrelated-histories refs/remotes/hq/main`",
		"`zcp git appdev push " + address + " realign-github-20261028100000`",
		"Never push to GitHub — HQ alone does — and never force-push",
	} {
		if !strings.Contains(words, want) {
			t.Errorf("the realignment lacks %q: %s", want, words)
		}
	}
	for _, never := range []string{"own shell", "mounted checkout", "(`git ", "`git ", "origin/HEAD", "push " + github} {
		if strings.Contains(words, never) {
			t.Errorf("the realignment says %q: %s", never, words)
		}
	}
}

// TestDivergedWords_InALease_GitHubIsFetchedThroughZcpGit: a repository only
// pairs keyed by dev pools hold is realigned in a lease, whose own git over
// ssh holds no credential for GitHub or for HQ's address: the fetch of
// GitHub's default branch, the fetch of HQ's `main` and the push to HQ all
// go through `zcp git <alias>`, which answers GitHub with a read token and
// HQ with the Mate's credential, and the branch is cut and merged the same
// way — nothing of it over ssh.
//
// witness: internal/tools/hq_repo_host.go | case r.leased(): → case false:
func TestDivergedWords_InALease_GitHubIsFetchedThroughZcpGit(t *testing.T) {
	t.Parallel()
	const github = "https://github.com/acme/app"
	hqc, err := hq.Open(testhttp.Own(t), hq.Identity{Origin: "https://hq.example", Key: "k", ProjectID: labMate, OrgID: labOrg})
	if err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
		Hostname: "webpool", Mode: topology.PlanModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}},
		BootstrapSession: "test", BootstrappedAt: "2026-10-02", GitPushState: topology.GitPushConfigured,
		HQ: &workflow.HQRepoRef{AppID: labApp, Repo: "appdev"}, DevPool: &workflow.DevPoolRef{ServiceID: "svc-webpool"},
	}); err != nil {
		t.Fatal(err)
	}
	address := "https://hq.example/git/" + labOrg + "/" + labApp + "/appdev.git"

	words, _ := divergedWords(hqc, labApp, "appdev", repoDevHost(stateDir, labApp, "appdev"), github, "2026-10-28T10:00:00.000Z", mergeGuidance{known: true})

	for _, want := range []string{
		"in a lease of the dev pool webpool",
		"`zcp git <alias> fetch " + github + " +HEAD:refs/remotes/github/default`",
		"`zcp git <alias> fetch " + address + " +main:refs/remotes/hq/main`",
		"`zcp git <alias> checkout -b realign-github-20261028100000 refs/remotes/github/default && zcp git <alias> merge --allow-unrelated-histories refs/remotes/hq/main`",
		"`zcp git <alias> push " + address + " realign-github-20261028100000`",
	} {
		if !strings.Contains(words, want) {
			t.Errorf("the realignment lacks %q: %s", want, words)
		}
	}
	if strings.Contains(words, "ssh <alias>") {
		t.Errorf("the realignment runs git over ssh in the lease, where no credential answers GitHub or HQ's address: %s", words)
	}
}

// witness: internal/tools/hq_github_mirror.go | if !offered { → if offered {
func TestTellMirror_DGRealign_OffersTheCommandWhenTheCopyFrees(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	hqc, err := hq.Open(testhttp.Own(t), hq.Identity{Origin: "https://hq.example", Key: "k", ProjectID: labMate, OrgID: labOrg})
	if err != nil {
		t.Fatal(err)
	}
	app := &hq.RepoRemote{URL: "https://github.com/acme/app.git", Via: hq.RemoteViaApp}
	diverged := &hq.RepoRemote{URL: app.URL, Via: hq.RemoteViaApp, DivergedSince: "2026-10-28T10:00:00.000Z"}
	token := &hq.RepoRemote{URL: app.URL, Via: hq.RemoteViaToken}
	archived := &hq.RepoRemote{URL: app.URL, Via: hq.RemoteViaApp, InvalidSince: "2026-12-13T03:00:00.000Z", GitHubState: hq.GitHubArchived}
	steps := []struct {
		name        string
		remote      *hq.RepoRemote
		route       repoRoute
		wantLines   int
		wantCommand bool
		wantSaid    string
	}{
		{name: "the app connects it", remote: app, wantLines: 1},
		{name: "the same mirror", remote: app},
		{name: "they diverge while the copy is occupied", remote: diverged, route: plannedRoute(occupiedCopy()), wantLines: 1},
		{name: "the copy frees", remote: diverged, route: plannedRoute(handedOverCopy()), wantLines: 1, wantCommand: true},
		{name: "the command was already offered", remote: diverged, route: plannedRoute(handedOverCopy())},
		{name: "in step again", remote: app},
		{name: "archived on GitHub", remote: archived, wantLines: 1, wantSaid: "HQ no longer mirrors it to GitHub (acme/app): the repository is archived on GitHub; a person unarchives it there, or disconnects it in Mate"},
		{name: "still archived", remote: archived},
		{name: "live again", remote: app, wantLines: 1, wantSaid: "HQ mirrors it to GitHub now (acme/app)"},
		{name: "a token's remote", remote: token, wantLines: 1, wantSaid: "HQ no longer mirrors it to GitHub (acme/app): it now goes through a person's token, which HQ only follows"},
		{name: "no remote", remote: nil},
		{name: "the app connects it again", remote: app, wantLines: 1},
	}
	const command = "zcp git appdev checkout -b realign-github"
	for _, step := range steps {
		lines := tellMirror(stateDir, hqc, labApp, "appdev", hq.AppRepo{Remote: step.remote}, nil, mergeGuidance{known: true}, step.route, false)
		offered := strings.Contains(strings.Join(lines, "\n"), command)
		if len(lines) != step.wantLines || offered != step.wantCommand || !strings.Contains(strings.Join(lines, "\n"), step.wantSaid) {
			t.Fatalf("%s: said %q, want %d lines with command = %v saying %q", step.name, lines, step.wantLines, step.wantCommand, step.wantSaid)
		}
		t.Logf("%s: lines = %d, realignment command = %v", step.name, len(lines), offered)
	}
}

// TestTellMirror_DGResay_DevelopStartSaysAStandingDivergenceAgain is an agent
// on a repository connected after its develop start: the divergence notice and
// its realignment are said once per divergence by the backed-off pass, so an
// agent the notice never reached, asked to bring the two mains in step, had
// only the rule against joining histories. Develop's start says a standing
// divergence with its command again; a backed-off pass still says it once.
// witness: internal/tools/hq_github_mirror.go | (now.DivergedSince != told.DivergedSince || again) → (now.DivergedSince != told.DivergedSince)
func TestTellMirror_DGResay_DevelopStartSaysAStandingDivergenceAgain(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	hqc, err := hq.Open(testhttp.Own(t), hq.Identity{Origin: "https://hq.example", Key: "k", ProjectID: labMate, OrgID: labOrg})
	if err != nil {
		t.Fatal(err)
	}
	diverged := &hq.RepoRemote{URL: "https://github.com/acme/app.git", Via: hq.RemoteViaApp, DivergedSince: "2026-12-12T14:47:58.000Z"}
	inStep := &hq.RepoRemote{URL: diverged.URL, Via: hq.RemoteViaApp}
	const command = "zcp git appdev checkout -b realign-github-20261212144758 refs/remotes/github/default && zcp git appdev merge --allow-unrelated-histories refs/remotes/hq/main"
	steps := []struct {
		name        string
		remote      *hq.RepoRemote
		again       bool
		wantCommand bool
	}{
		{name: "the divergence is first said", remote: diverged, wantCommand: true},
		{name: "a backed-off pass", remote: diverged},
		{name: "develop's start", remote: diverged, again: true, wantCommand: true},
		{name: "develop's start in step", remote: inStep, again: true},
	}
	for _, step := range steps {
		lines := strings.Join(tellMirror(stateDir, hqc, labApp, "appdev", hq.AppRepo{Remote: step.remote}, nil, mergeGuidance{known: true}, plannedRoute(handedOverCopy()), step.again), "\n")
		if got := strings.Contains(lines, command); got != step.wantCommand {
			t.Fatalf("%s: the realignment command said = %v, want %v:\n%s", step.name, got, step.wantCommand, lines)
		}
	}
}

// TestRealignBranchOf_DGBranch_OneBranchPerDivergence: the realignment's
// branch is named by its divergence. A fixed name meets a branch of that name
// a closed change left on the GitHub repository (an earlier divergence's, or
// another Mate's on the same repository), which HQ did not make there and so
// never pushes over: the realignment's pull request never opens and its Merge
// is refused as "changed on GitHub". A later divergence names another branch;
// the same divergence said again names the same one.
//
// witness: internal/tools/hq_github_mirror.go | return realignBranch + "-" + stamp.String() → return realignBranch
func TestRealignBranchOf_DGBranch_OneBranchPerDivergence(t *testing.T) {
	t.Parallel()
	first := realignBranchOf("2026-12-20T08:25:03.120Z")
	if first != "realign-github-20261220082503" {
		t.Fatalf("the realignment's branch = %q, want realign-github-20261220082503", first)
	}
	if again := realignBranchOf("2026-12-20T08:25:03.120Z"); again != first {
		t.Errorf("the same divergence names %q, then %q", first, again)
	}
	if later := realignBranchOf("2026-12-21T00:38:03.000Z"); later == first || later == realignBranch {
		t.Errorf("a later divergence names %q, the earlier %q", later, first)
	}
	if bare := realignBranchOf(""); bare != realignBranch {
		t.Errorf("a divergence with no date names %q, want %q", bare, realignBranch)
	}
}
