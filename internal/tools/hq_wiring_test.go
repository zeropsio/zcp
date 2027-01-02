// Tests for: tools/hq_wiring.go — every bootstrapped pair gets its
// repository in HQ and the Mate's own branch descending from its main, run
// against a fake HQ that serves real git (hq_lab_test.go).
package tools

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// TestReconcileHQRepositories_GivesThePairItsRepositoryOnMain: the pass asks
// HQ for the repository named after the dev half, points the checkout's
// origin at it — storing no credential anywhere: its git reaches HQ through
// the relay — and puts the checkout on `main`, descending from HQ's main.
func TestReconcileHQRepositories_GivesThePairItsRepositoryOnMain(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)

	report := lab.wire()

	if len(report) != 1 || !strings.Contains(report[0], `repository "appdev" wired in HQ`) || !strings.Contains(report[0], `branches cut from "main"`) {
		t.Fatalf("report = %q", report)
	}
	meta := lab.meta()
	if meta.HQ == nil || meta.HQ.AppID != labApp || meta.HQ.Repo != "appdev" {
		t.Fatalf("the pair's HQ record = %+v", meta.HQ)
	}
	if meta.GitPushState != topology.GitPushConfigured || meta.RemoteURL != lab.hq.url+"/git/"+labOrg+"/"+labApp+"/appdev.git" {
		t.Errorf("git-push = %s to %q", meta.GitPushState, meta.RemoteURL)
	}
	if got := lab.git("rev-parse", "--abbrev-ref", "HEAD"); got != "main" {
		t.Errorf("the checkout is on %q, want main", got)
	}
	if got := lab.git("remote", "get-url", "origin"); got != meta.RemoteURL {
		t.Errorf("origin = %q, want the repository in HQ", got)
	}
	if lab.git("rev-parse", "HEAD") != lab.remoteHead("main") {
		t.Errorf("a pair fresh from zcp init is cut AT HQ's main")
	}
	if held := lab.ssh.gitToken(t.Context(), "svc-appdev"); held != "" {
		t.Errorf("the push source holds GIT_TOKEN %q, want no Git credential stored there", held)
	}
	assertNoSecretOnDisk(t, lab.stateDir, labKey)

	// One repository per pair: the next pass asks HQ for none.
	elapseHQBackoff(t, lab.stateDir)
	before := len(lab.hq.calls)
	lab.wire()
	for _, call := range lab.hq.calls[before:] {
		if strings.Contains(call, "/api/mate/repos") {
			t.Errorf("a wired pair asked HQ for its repository again: %v", lab.hq.calls[before:])
		}
	}
}

// elapseHQBackoff makes appdev's next pass due.
func elapseHQBackoff(t *testing.T, stateDir string) {
	t.Helper()
	writeHQPairState(stateDir, "appdev", hqPairState{})
}

// TestReconcileHQRepositories_RewiresAPairToTheRepositoryItsRecordNames: a
// pair whose push an earlier refusal marked is wired again — to the
// repository its record names, which a stand-up took from the group recipe,
// never to one named after its hostname.
func TestReconcileHQRepositories_RewiresAPairToTheRepositoryItsRecordNames(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	if err := workflow.UpdateServiceMeta(lab.stateDir, "appdev", func(m *workflow.ServiceMeta) error {
		m.GitPushState = topology.GitPushBroken
		m.HQ = &workflow.HQRepoRef{AppID: labApp, Repo: "medusa"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	lab.wire()

	meta := lab.meta()
	if meta.HQ == nil || meta.HQ.Repo != "medusa" || !strings.HasSuffix(meta.RemoteURL, "/git/"+labOrg+"/"+labApp+"/medusa.git") {
		t.Fatalf("the pair is wired to %+v at %q, want the repository its record names", meta.HQ, meta.RemoteURL)
	}
	for _, call := range lab.hq.calls {
		if strings.Contains(call, "/git/"+labOrg+"/"+labApp+"/appdev.git") {
			t.Errorf("the pass reached a repository named after the hostname: %s", call)
		}
	}
}

func TestHQAttemptDue(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	tests := []struct {
		name  string
		state hqPairState
		want  bool
	}{
		{name: "never tried", want: true},
		{name: "corrupt timestamp runs", state: hqPairState{Attempts: 3, LastAttemptAt: "not a time"}, want: true},
		{name: "just tried", state: hqPairState{Attempts: 1, LastAttemptAt: at(5 * time.Second)}},
		{name: "first backoff elapsed", state: hqPairState{Attempts: 1, LastAttemptAt: at(time.Minute)}, want: true},
		{name: "second backoff not elapsed", state: hqPairState{Attempts: 2, LastAttemptAt: at(45 * time.Second)}},
		{name: "capped, elapsed", state: hqPairState{Attempts: 40, LastAttemptAt: at(11 * time.Minute)}, want: true},
		{name: "capped, not elapsed", state: hqPairState{Attempts: 40, LastAttemptAt: at(9 * time.Minute)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := hqAttemptDue(tt.state, now); got != tt.want {
				t.Errorf("hqAttemptDue(%+v) = %v, want %v", tt.state, got, tt.want)
			}
		})
	}
}

// TestReconcileHQRepositories_AsksNothingItNeedNot: outside a container
// there is no Mate, and a pair the user pointed at a remote of their own is
// theirs — HQ is asked nothing, since it makes the repository it is asked for.
func TestReconcileHQRepositories_AsksNothingItNeedNot(t *testing.T) {
	t.Parallel()
	t.Run("local mode", func(t *testing.T) {
		t.Parallel()
		lab := newHQLab(t)
		lab.rt = runtime.Info{HQ: lab.rt.HQ}
		if report := lab.wire(); report != nil || len(lab.hq.calls) != 0 {
			t.Errorf("local mode must do nothing, got report=%v calls=%v", report, lab.hq.calls)
		}
	})
	t.Run("a remote of the user's own", func(t *testing.T) {
		t.Parallel()
		lab := newHQLab(t)
		if err := workflow.UpdateServiceMeta(lab.stateDir, "appdev", func(m *workflow.ServiceMeta) error {
			m.GitPushState, m.RemoteURL = topology.GitPushConfigured, "https://github.com/acme/app.git"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if report := lab.wire(); report != nil || len(lab.hq.calls) != 0 {
			t.Errorf("the user's own remote must be left alone, got report=%v calls=%v", report, lab.hq.calls)
		}
	})
}

// TestReconcileHQRepositories_BacksOff: a refusal is said once, and a pass
// inside the backoff window asks HQ nothing.
func TestReconcileHQRepositories_BacksOff(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.hq.moveMate("")

	first := lab.wire()
	if len(first) != 1 || !strings.Contains(first[0], "HQ refuses this Mate a repository") || !strings.Contains(first[0], "not_in_app") {
		t.Fatalf("first pass = %q, want HQ's refusal said once", first)
	}
	asked := len(lab.hq.calls)
	if second := lab.wire(); len(second) != 0 || len(lab.hq.calls) != asked {
		t.Errorf("a pass inside the backoff window must stay silent and ask nothing, got %v and %d more calls", second, len(lab.hq.calls)-asked)
	}
}

// TestReconcileHQRepositories_ARefusalNamesItsRemedy: a branch step refused
// by name — a history of its own against a main that holds code — names the
// one thing to do, and the next attempt after it wires the pair.
func TestReconcileHQRepositories_ARefusalNamesItsRemedy(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.hq.mu.Lock()
	lab.hq.ensureRepo(t.Context(), labApp, "appdev")
	lab.hq.mu.Unlock()
	lab.hq.landOnMain("appdev", map[string]string{"app.js": "the first Mate's work\n"})
	lab.write(map[string]string{"app.js": "this pair's work\n"})
	lab.git("add", "-A")
	lab.git("-c", "user.name=mate", "-c", "user.email=mate@example.invalid", "commit", "-qm", "own history")

	own := lab.git("rev-parse", "--short=12", "HEAD")

	report := lab.wire()
	if len(report) != 1 || !strings.Contains(report[0], "ZCP_BASE_NOT_SEED "+own) {
		t.Fatalf("report = %q, want the refusal carrying the checkout's commit %s", report, own)
	}
	// The remedy runs in the dev service through zcp git and names that
	// commit literally: nothing is left for the agent's shell to work out.
	if want := "`zcp git appdev branch -f own-history-" + own + " " + own + " && zcp git appdev fetch origin 'main' && zcp git appdev reset --keep FETCH_HEAD`"; !strings.Contains(report[0], want) {
		t.Errorf("report = %q, want the remedy %s", report[0], want)
	}
	for _, never := range []string{"$(", "`git ", "&& git "} {
		if strings.Contains(report[0], never) {
			t.Errorf("report = %q says %q", report[0], never)
		}
	}
	if lab.meta().HQ != nil {
		t.Errorf("a refused pair must not be recorded as wired")
	}
}

// TestReconcileHQRepositories_AWiredPairsTrackedRefStaysMain: the wiring
// leaves the pair tracking main — what a release compares against — while a
// push goes to its change.
func TestReconcileHQRepositories_AWiredPairsTrackedRefStaysMain(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.wire()
	if got := lab.meta().TrackedRef; got != "main" {
		t.Errorf("tracked ref = %q, want main", got)
	}
}

// TestReconcileHQRepositories_AShallowCloneIsCompletedFromWhereItCame: a dev
// service that deploys `./` from a recipe holds the build's depth-1 clone, and
// HQ refuses a shallow push. The pass completes the clone from the remote it
// came from — kept as zerops-original-origin once origin points at HQ, which
// holds none of its history — before it puts the checkout on `main`, so the
// Mate's first push of a branch lands in HQ. A clone whose source is gone is
// refused by name with the step that completes it, never wired.
//
// witness: internal/tools/hq_wiring.go | ops.BuildGitShallowFixCommand(hqPairWorkingDir(m), ops.KeptOriginRemote) → ops.BuildGitShallowFixCommand(hqPairWorkingDir(m), "origin")
func TestReconcileHQRepositories_AShallowCloneIsCompletedFromWhereItCame(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		sourceGone bool
	}{
		{name: "the recipe it came from is reachable"},
		{name: "the recipe it came from is gone", sourceGone: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := newHQLab(t)
			recipe := t.TempDir()
			if out, err := lab.hq.lab.combined(t.Context(), "", os.Environ(), "git", "-C", recipe, "init", "-q", "-b", "main"); err != nil {
				t.Fatalf("recipe git init: %v\n%s", err, out)
			}
			for i, body := range []string{"one\n", "two\n"} {
				if err := os.WriteFile(filepath.Join(recipe, "app.js"), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				for _, args := range [][]string{
					{"add", "-A"},
					{"-c", "user.name=recipe", "-c", "user.email=recipe@example.invalid", "commit", "-qm", fmt.Sprintf("recipe %d", i)},
				} {
					if out, err := lab.hq.lab.combined(t.Context(), "", os.Environ(), append([]string{"git", "-C", recipe}, args...)...); err != nil {
						t.Fatalf("recipe git %v: %v\n%s", args, err, out)
					}
				}
			}
			if err := os.RemoveAll(lab.pair); err != nil {
				t.Fatal(err)
			}
			if out, err := lab.hq.lab.combined(t.Context(), "", os.Environ(), "git", "clone", "-q", "--depth", "1", "file://"+recipe, lab.pair); err != nil {
				t.Fatalf("shallow clone: %v\n%s", err, out)
			}
			if lab.git("rev-parse", "--is-shallow-repository") != "true" {
				t.Fatal("the pair's checkout is not a shallow clone")
			}
			if tt.sourceGone {
				if err := os.RemoveAll(recipe); err != nil {
					t.Fatal(err)
				}
			}

			report := lab.wire()

			if tt.sourceGone {
				want := "`zcp git appdev fetch --unshallow zerops-original-origin`"
				if len(report) != 1 || !strings.Contains(report[0], "shallow clone") || !strings.Contains(report[0], want) {
					t.Fatalf("report = %q, want the shallow clone refused with %s", report, want)
				}
				if lab.meta().HQ != nil {
					t.Error("a shallow pair must not be recorded as wired")
				}
				for _, command := range lab.ssh.commands {
					if strings.Contains(command, "ZCP_BRANCH_REFUSED:") {
						t.Error("the checkout was put on main while its clone stayed shallow")
					}
				}
				return
			}
			if lab.meta().HQ == nil {
				t.Fatalf("the pair was not wired: %q", report)
			}
			if _, err := os.Stat(filepath.Join(lab.pair, ".git", "shallow")); !os.IsNotExist(err) {
				t.Errorf(".git/shallow after wiring: %v, want the clone complete", err)
			}
			unshallow, base := -1, -1
			for i, command := range lab.ssh.commands {
				if unshallow < 0 && strings.Contains(command, "fetch --unshallow zerops-original-origin") {
					unshallow = i
				}
				if base < 0 && strings.Contains(command, "ZCP_BRANCH_REFUSED:") {
					base = i
				}
			}
			if unshallow < 0 || base < 0 || unshallow > base {
				t.Errorf("the unshallow from zerops-original-origin ran at %d and main was taken at %d, want the clone completed first", unshallow, base)
			}
			lab.git("checkout", "-q", "-b", "feat-todo")
			lab.write(map[string]string{"todo.js": "todo\n"})
			lab.git("add", "-A")
			lab.git("-c", "user.name=mate", "-c", "user.email=mate@example.invalid", "commit", "-qm", "todo api")
			if out, err := lab.devGit().ExecSSH(t.Context(), "appdev", "cd /var/www && git push -q -u origin feat-todo"); err != nil {
				t.Fatalf("the first push to HQ: %v\n%s", err, out)
			}
			if got, want := lab.remoteHead("feat-todo"), lab.git("rev-parse", "HEAD"); got != want {
				t.Errorf("HQ's feat-todo = %q, want the pushed %s", got, want)
			}
		})
	}
}

// A wired pair hands release to the person even when its checkout is ahead
// of main. Non-parallel: stubs the package-level push-proof reader.
func TestHandleRelease_AWiredPairHandsOff(t *testing.T) {
	lab := newHQLab(t)
	lab.wire()

	var askedRef string
	prev := launchPushProofReader
	launchPushProofReader = func(_ context.Context, _ ops.SSHDeployer, _ runtime.Info, _ string, _ string, ref string) (LaunchPushProofResult, error) {
		askedRef = ref
		return LaunchPushProofResult{LocalHead: "branchhead", RemoteHead: "mainhead"}, nil
	}
	t.Cleanup(func() { launchPushProofReader = prev })

	ssh := &containerSSHStub{}
	result, _, _ := handleRelease(context.Background(), nil, "", ssh,
		WorkflowInput{Service: "appdev", ReleaseVersion: "v1.0.0"}, lab.stateDir, runtime.Info{InContainer: true})
	if askedRef != "" || len(ssh.commands) != 0 {
		t.Errorf("HQ release ran legacy preflight: ref=%q SSH=%v", askedRef, ssh.commands)
	}
	if result == nil || result.IsError || !strings.Contains(extractText(result), "release-person-required") {
		t.Fatalf("expected person handoff, got %+v", result)
	}
}

// A pass learns a merge without changing even a clean checkout: taking main
// in is the agent's git.
func TestHQPass_LearnsAMergeWithoutChangingTheCheckout(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		upset func(*hqLab)
	}{
		{name: "clean checkout", upset: func(*hqLab) {}},
		{name: "work not committed", upset: func(l *hqLab) { l.write(map[string]string{"index.js": "an edit\n"}) }},
		{name: "another branch checked out", upset: func(l *hqLab) { l.git("checkout", "-q", "-b", "elsewhere") }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := newHQLab(t)
			lab.wire()
			lab.write(map[string]string{"index.js": "the app\n"})
			lab.openRecorded()
			squash := lab.hq.merge()
			tt.upset(lab)
			head := lab.git("rev-parse", "HEAD")

			elapseHQBackoff(t, lab.stateDir)
			if report := lab.wire(); len(report) != 1 || !strings.Contains(report[0], "change #1 is merged") {
				t.Fatalf("report = %q", report)
			}
			if lab.git("rev-parse", "HEAD") != head {
				t.Errorf("the checkout must be left exactly as it was, not take %s in", squash)
			}
		})
	}
}

// TestWireHQPair_TheRecipeRepositoryIsNoServicesRepository: HQ answers a
// repository named `group` with the application's recipe repository, so zcp
// never asks HQ for it on a pair's behalf — not for a dev half named so, nor
// for a recipe naming it — and says the one thing to do.
func TestWireHQPair_TheRecipeRepositoryIsNoServicesRepository(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		hostname   string
		repoName   string
		wantRemedy string
	}{
		{name: "a dev half named group", hostname: "group", repoName: "group", wantRemedy: `Rename the service "group"`},
		{name: "a recipe naming group", hostname: "appdev", repoName: "group", wantRemedy: "Fix the recipe"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := newHQLab(t)
			if err := workflow.WriteServiceMeta(lab.stateDir, &workflow.ServiceMeta{
				Hostname: tt.hostname, Mode: topology.PlanModeStandard, Stages: []topology.StageRef{{Hostname: tt.hostname + "stage"}},
				BootstrapSession: "test", BootstrappedAt: "2026-10-02",
			}); err != nil {
				t.Fatal(err)
			}
			m, _ := workflow.FindServiceMeta(lab.stateDir, tt.hostname)
			hqc, _ := openHQ(lab.hq.client(), lab.rt)

			outcome := rewireHQPair(t.Context(), lab.hq.client(), lab.ssh, lab.rt, lab.stateDir, hqc, m, tt.repoName)

			if outcome.wired || !strings.Contains(outcome.remedy, tt.wantRemedy) || !strings.Contains(outcome.line, "recipe repository") {
				t.Errorf("outcome = %+v, want a refusal whose remedy says %q", outcome, tt.wantRemedy)
			}
			if lab.hq.repos[labApp+"/group"] {
				t.Error("HQ was asked for the recipe repository on a pair's behalf")
			}
			if meta, _ := workflow.FindServiceMeta(lab.stateDir, tt.hostname); meta.HQ != nil {
				t.Errorf("the pair was recorded wired: %+v", meta.HQ)
			}
		})
	}
}

// developStart starts develop on appdev through zerops_workflow, as the agent
// does, and answers every text block of its result.
func (l *hqLab) developStart() string {
	l.t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, l.mock, l.hq.client(), labMate, nil,
		workflow.NewEngine(l.stateDir, workflow.EnvContainer, nil), nil, l.stateDir, "", nil, l.ssh, l.rt, "")
	result := callTool(l.t, srv, "zerops_workflow", map[string]any{
		"action": "start", "workflow": "develop", "intent": "fix the login", "scope": []string{"appdev"},
	})
	var text strings.Builder
	for _, content := range result.Content {
		if block, ok := content.(*mcp.TextContent); ok {
			text.WriteString(block.Text + "\n")
		}
	}
	return text.String()
}

// TestDevelopStart_AMainThatIsOnlyZcpsSeedTakesHQsMain: a checkout wired
// before branches of the agent's own kept zcp's empty seed as `main`, the
// work on the Mate's branch, so `git merge --ff-only origin/main` failed on
// it. Develop's start puts that `main` on HQ's — within the backoff of the
// pass before it too — and the agent's branch and its commit stay as they are.
func TestDevelopStart_AMainThatIsOnlyZcpsSeedTakesHQsMain(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.wire()
	lab.hq.landOnMain("appdev", map[string]string{"app.js": "landed\n"})
	lab.git("checkout", "-q", "-b", "mate/"+labMate)
	lab.write(map[string]string{"work.txt": "the agent's work\n"})
	lab.commit("the agent's work")
	work := lab.git("rev-parse", "HEAD")
	lab.git("update-ref", "refs/heads/main",
		lab.git("-c", "user.name=zcp", "-c", "user.email=zcp@example.invalid", "commit-tree", lab.git("mktree"), "-m", "zcp init"))

	text := lab.developStart()

	if got, want := lab.git("rev-parse", "main"), lab.remoteHead("main"); got != want {
		t.Errorf("main is %s, want HQ's main %s", got, want)
	}
	if got := lab.git("branch", "--show-current"); got != "mate/"+labMate {
		t.Errorf("the checkout is on %q, want the agent's branch kept", got)
	}
	if got := lab.git("rev-parse", "HEAD"); got != work {
		t.Errorf("the agent's branch moved: %s → %s", work, got)
	}
	if !strings.Contains(text, "zcp's empty seed") {
		t.Errorf("develop's start does not say main was put on HQ's:\n%s", text)
	}
}

// witness: internal/tools/hq_wiring.go | []string{hqPairSecrets(ctx, sshDeployer, m), hqPairOrigin → []string{hqPairOrigin
// witness: internal/tools/hq_wiring.go | "Git already tracks "+ → ""+
func TestDevelopStart_HWSecrets_AServiceThatStandsGetsTheRuleAndHearsWhatItLeaves(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.write(map[string]string{"api/.env": "KEY=1\n", "index.js": "x\n"})
	lab.commit("the app with its .env")
	lab.wire()
	if err := os.RemoveAll(filepath.Join(lab.pair, ".git", "hooks")); err != nil {
		t.Fatal(err)
	}
	lab.write(map[string]string{".env": "KEY=1\n", ".env.production": "KEY=1\n", "index.js": "y\n"})

	text := lab.developStart()
	if again := lab.developStart(); strings.Contains(again, "Git already tracks") {
		t.Errorf("the next start says it again:\n%s", again)
	}

	lab.git("add", "-A")
	lab.git("commit", "-m", "all of it")
	if got := lab.git("diff", "--name-only", "HEAD~1", "HEAD"); got != ".env.production\nindex.js" {
		t.Errorf("the commit took %q, want no .env", got)
	}
	for _, want := range []string{"Git already tracks api/.env", "takes the untracked .env.production"} {
		if !strings.Contains(text, want) {
			t.Errorf("develop's start does not say %q:\n%s", want, text)
		}
	}
}

// TestDevelopStart_AMainWithCommitsOfItsOwnIsLeftWithItsStepNamed: a `main`
// carrying commits HQ's does not is never moved — main moves only by a
// merge, and nothing of the agent's is discarded — and develop's start names
// the one step that keeps them and puts main on HQ's.
func TestDevelopStart_AMainWithCommitsOfItsOwnIsLeftWithItsStepNamed(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.wire()
	lab.write(map[string]string{"own.txt": "committed on main\n"})
	lab.commit("on main")
	own := lab.git("rev-parse", "main")

	text := lab.developStart()

	if got := lab.git("rev-parse", "main"); got != own {
		t.Errorf("main moved: %s → %s", own, got)
	}
	for _, step := range []string{"`zcp git appdev branch <name> main`", "`zcp git appdev checkout main && zcp git appdev fetch origin && zcp git appdev reset --keep origin/main`"} {
		if !strings.Contains(text, step) {
			t.Errorf("develop's start does not name %q:\n%s", step, text)
		}
	}
}

// TestDevelopStart_AFirstHistoryOnHQsUnwrittenRootIsPushedAsItIs: a pair
// holding a history of its own when ZCP wires it — an existing repository
// brought in — keeps it as `main` exactly as it is: HQ's unwritten root is
// never joined into it, no commit is made on it (the owner, 2026-10-27: clean
// history, no merge commits). Develop's start says to push it as it is on a
// branch of the agent's own and open its change, which HQ makes `main` —
// never to carry it onto that root.
func TestDevelopStart_AFirstHistoryOnHQsUnwrittenRootIsPushedAsItIs(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.write(map[string]string{"index.js": "the imported app\n"})
	lab.commit("the imported history")
	own := lab.git("rev-parse", "HEAD")

	lab.wire()

	if got := lab.git("rev-parse", "main"); got != own {
		t.Errorf("main is %s, want the pair's own history %s as it is:\n%s", got, own, lab.git("log", "--oneline", "--graph", "--all"))
	}
	if got := lab.git("symbolic-ref", "HEAD"); got != "refs/heads/main" {
		t.Errorf("HEAD is %s, want refs/heads/main", got)
	}
	text := lab.developStart()
	for _, want := range []string{
		"first history",
		"holds only its initial commit",
		"in its dev service appdev",
		"`zcp git appdev checkout -b <branch> main && zcp git appdev push origin <branch>`",
		`zerops_workflow action="open-change" branch="<branch>"`,
		"HQ makes it",
		"Never merge or rebase it onto that initial commit",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("develop's start does not say %q:\n%s", want, text)
		}
	}
	// The pass's own line for the pair (the git-push start guidance beside it
	// names a reset for a main that merely fell behind).
	line := text
	if i := strings.Index(line, "is this repository's first history"); i >= 0 {
		line = line[i:]
		if j := strings.Index(line, "onto that initial commit"); j >= 0 {
			line = line[:j]
		}
	}
	for _, never := range []string{"cherry-pick", "reset --keep origin/main", "own shell"} {
		if strings.Contains(line, never) {
			t.Errorf("develop's start carries the first history onto HQ's root (%q):\n%s", never, line)
		}
	}
}

// TestDevelopStart_SaysHowEachRepositorysCodeIsKept: develop's start reads
// from HQ how each wired pair's repository's code is kept and records it, so
// status names it (origin.mode). A repository kept on GitHub is worked on as
// every other, through its checkout's origin, which is its repository in HQ —
// never GitHub, never a second remote — and its change is opened after the
// push: HQ alone pushes to GitHub, opens its pull request there, and the
// person merges it in Mate. A repository HQ alone keeps is worked on as
// before.
func TestDevelopStart_SaysHowEachRepositorysCodeIsKept(t *testing.T) {
	t.Parallel()
	const github = "https://github.com/acme/app"
	for _, tc := range []struct {
		name     string
		origin   *hq.RepoOrigin
		archived bool
		record   workflow.HQOrigin
		want     []string
		never    []string
	}{
		{
			name: "kept on GitHub", origin: &hq.RepoOrigin{URL: github, Mode: hq.OriginOnGitHub},
			record: workflow.HQOrigin{Mode: hq.OriginOnGitHub, URL: github},
			want: []string{
				"origin.mode=github", "origin=" + github,
				"appdev: its code is on GitHub at " + github + ", which HQ mirrors, and its checkout's origin is its repository in HQ",
				"never point origin at GitHub and never add GitHub as a remote",
				"`zcp git appdev fetch origin`", "`zcp git appdev push origin <branch>`", `action="open-change"`,
				"HQ alone puts that branch on GitHub and opens its pull request there", "merges the accepted work in Mate",
				"Never push to GitHub — HQ alone does, and `zcp git` refuses it",
			},
			never: []string{"remote add", "set-url origin", "--fill", "own shell", "never over ssh", "its checkout's origin is GitHub"},
		},
		{
			name: "kept on GitHub, archived there", origin: &hq.RepoOrigin{URL: github, Mode: hq.OriginOnGitHub}, archived: true,
			record: workflow.HQOrigin{Mode: hq.OriginOnGitHub, URL: github},
			want: []string{
				"appdev: its code is on GitHub at " + github + ", but its GitHub connection has stopped: the repository is archived on GitHub; a person unarchives it there, or disconnects it in Mate. Merging waits.",
				"never push to GitHub",
			},
			never: []string{"which HQ mirrors,", "HQ alone puts that branch on GitHub"},
		},
		{
			name: "followed", origin: &hq.RepoOrigin{URL: github, Mode: hq.OriginFollowed},
			record: workflow.HQOrigin{Mode: hq.OriginFollowed, URL: github},
			want:   []string{"origin.mode=follow", "origin=" + github},
			never:  []string{"set-url origin"},
		},
		{
			name:   "in HQ alone",
			record: workflow.HQOrigin{Mode: workflow.HQOriginNone},
			want:   []string{"origin.mode=none"},
			never:  []string{"set-url origin", "origin=https"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lab := newHQLab(t)
			lab.wire()
			lab.mock.WithServices([]platform.ServiceStack{
				{ID: "svc-appdev", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
				{ID: "svc-appstage", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
			})
			if tc.origin != nil {
				lab.hq.keepOn(*tc.origin)
			}
			if tc.archived {
				lab.hq.mu.Lock()
				lab.hq.archived["appdev"] = true
				lab.hq.mu.Unlock()
			}
			lab.snapshotMate(t.Context())

			text := lab.developStart()

			if got := lab.meta().HQ.Origin; got == nil || *got != tc.record {
				t.Errorf("the pair's record of how its code is kept = %+v, want %+v", got, tc.record)
			}
			for _, want := range tc.want {
				if !strings.Contains(text, want) {
					t.Errorf("develop's start lacks %q:\n%s", want, text)
				}
			}
			for _, never := range tc.never {
				if strings.Contains(text, never) {
					t.Errorf("develop's start says %q:\n%s", never, text)
				}
			}
		})
	}
}

// witness: internal/tools/hq_origin_kept.go | case hq.GitHubUnknown: → case hq.GitHubStand(-1):
func TestDevelopStart_HWMirrorStatus_AnUnreadRemoteNeverPromisesMirroring(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	writeHQWiredPairMeta(t, stateDir)
	const url = "https://example.org/code"
	if err := workflow.UpdateServiceMeta(stateDir, "appdev", func(m *workflow.ServiceMeta) error {
		m.HQ.Origin = &workflow.HQOrigin{Mode: hq.OriginOnGitHub, URL: url}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	failed := func(string) ([]hq.AppRepo, error) { return nil, context.DeadlineExceeded }
	for _, tc := range []struct {
		name, app, main string
		remotes         func(string) ([]hq.AppRepo, error)
		want            string
	}{
		{"timeout", labApp, "", failed, "mirror status is unknown"},
		{"no reader", labApp, "", nil, "mirror status is unknown"},
		{"stopped", labApp, hq.OriginMainStopped, failed, "its GitHub connection has stopped"},
		{"stopped elsewhere", "other", hq.OriginMainStopped, failed, "mirror status is unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			state := hq.HeardMateRead(hq.MateFacts{AppID: &tc.app, Repos: []hq.MateRepo{
				{Name: "appdev", Origin: &hq.RepoOrigin{URL: url, Mode: hq.OriginOnGitHub, Main: tc.main}},
			}})
			got := strings.Join(hqKeptOnGitHub(stateDir, state, tc.remotes), "\n")
			if !strings.Contains(got, tc.want) || !strings.Contains(got, "push your branch to origin") ||
				strings.Contains(got, "which HQ mirrors") || strings.Contains(got, "HQ alone puts that branch") {
				t.Errorf("want %q and a push to origin without a mirror promise, got %q", tc.want, got)
			}
		})
	}
}

// TestMateStart_MovesACheckoutOffGitHub_DevelopStartTellsItOnce: a zcp update
// restarts the container, and the Mate's own start — whose lines reach only
// its log — moves the checkout an older zcp pointed at GitHub before any
// develop start runs. The move is kept on the pair's record, so the next
// develop start, finding origin on HQ already, still tells the agent what
// becomes of a branch its container pushed to GitHub — once: the start
// after says nothing of it.
//
// witness: internal/tools/hq_origin_kept.go | if moved != nil { → if moved != nil && false {
func TestMateStart_MovesACheckoutOffGitHub_DevelopStartTellsItOnce(t *testing.T) {
	t.Parallel()
	const github = "https://github.com/acme/app"
	lab := newHQLab(t)
	lab.wire()
	hqOrigin := lab.git("remote", "get-url", "origin")
	lab.mock.WithServices([]platform.ServiceStack{
		{ID: "svc-appdev", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		{ID: "svc-appstage", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
	})
	lab.hq.keepOn(hq.RepoOrigin{URL: github, Mode: hq.OriginOnGitHub})
	lab.git("remote", "set-url", "origin", github)

	logged := strings.Join(lab.mateStart(), "\n")

	if got := lab.git("remote", "get-url", "origin"); got != hqOrigin {
		t.Fatalf("the Mate's start left origin at %q, want its repository in HQ %q", got, hqOrigin)
	}
	if strings.Contains(logged, "no longer GitHub") {
		t.Errorf("the Mate's start said the move to its log alone, where no agent reads it:\n%s", logged)
	}
	want := workflow.HQOriginMoved{From: github, To: hqOrigin}
	if got := lab.meta().HQ.OriginMoved; got == nil || *got != want {
		t.Fatalf("the pair's record of the move = %+v, want %+v kept for develop's start", got, want)
	}

	said := lab.developStart()

	for _, want := range []string{
		"appdev: its checkout's origin is its repository in HQ now (" + hqOrigin + "), no longer GitHub",
		"A branch you pushed to GitHub yourself is continued under its name: take GitHub's tip of it (`zcp git appdev checkout <branch> && zcp git appdev fetch " + github + " <branch> && zcp git appdev merge FETCH_HEAD`), push it to origin (`zcp git appdev push origin <branch>`) and open its draft with open-change",
	} {
		if !strings.Contains(said, want) {
			t.Errorf("develop's start lacks %q:\n%s", want, said)
		}
	}
	if n := strings.Count(said, "no longer GitHub"); n != 1 {
		t.Errorf("develop's start says the move %d times, want once:\n%s", n, said)
	}
	if got := lab.meta().HQ.OriginMoved; got != nil {
		t.Errorf("the move is still on the pair's record once told: %+v", got)
	}
	if again := lab.developStart(); strings.Contains(again, "no longer GitHub") {
		t.Errorf("the next develop start says the move again:\n%s", again)
	}
}

// TestStatus_SaysWhatTheCheckoutsOriginIsNow: status names the wired pair's
// checkout's origin as it is now, read from the checkout, beside how HQ says
// its code is kept. While it is not its repository in HQ — a checkout an
// older zcp pointed at GitHub — status says the move is pending and where
// develop's start points it; once moved, and for a checkout never pointed
// away, it says none.
func TestStatus_SaysWhatTheCheckoutsOriginIsNow(t *testing.T) {
	t.Parallel()
	const github = "https://github.com/acme/app"
	for _, tc := range []struct {
		name string
		keep hq.RepoOrigin
		// onGitHub is a checkout an older zcp pointed at GitHub.
		onGitHub bool
		started  bool
		want     func(hqOrigin string) []string
		never    []string
	}{
		{
			name: "kept on GitHub, pointed there by an older zcp", keep: hq.RepoOrigin{URL: github, Mode: hq.OriginOnGitHub}, onGitHub: true,
			want: func(hqOrigin string) []string {
				return []string{"origin.mode=github", "checkoutOrigin=" + github + " (pending: develop's start points it at " + hqOrigin + ")"}
			},
		},
		{
			name: "kept on GitHub once develop's start moved origin", keep: hq.RepoOrigin{URL: github, Mode: hq.OriginOnGitHub}, onGitHub: true, started: true,
			want:  func(hqOrigin string) []string { return []string{"origin.mode=github", "checkoutOrigin=" + hqOrigin} },
			never: []string{"(pending: develop's start points it at"},
		},
		{
			name: "kept on GitHub, HQ the origin", keep: hq.RepoOrigin{URL: github, Mode: hq.OriginOnGitHub},
			want:  func(hqOrigin string) []string { return []string{"origin.mode=github", "checkoutOrigin=" + hqOrigin} },
			never: []string{"(pending: develop's start points it at"},
		},
		{
			name: "followed, HQ the origin", keep: hq.RepoOrigin{URL: github, Mode: hq.OriginFollowed},
			want:  func(hqOrigin string) []string { return []string{"origin.mode=follow", "checkoutOrigin=" + hqOrigin} },
			never: []string{"(pending: develop's start points it at"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lab := newHQLab(t)
			lab.wire()
			hqOrigin := lab.git("remote", "get-url", "origin")
			lab.mock.WithServices([]platform.ServiceStack{
				{ID: "svc-appdev", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
				{ID: "svc-appstage", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
			})
			if err := workflow.UpsertServiceMeta(lab.stateDir, "appdev", func(meta *workflow.ServiceMeta, _ bool) error {
				meta.HQ.Origin = nil
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			lab.hq.keepOn(tc.keep)
			lab.snapshotMate(t.Context())
			if tc.onGitHub {
				lab.git("remote", "set-url", "origin", github)
			}
			if tc.started {
				lab.developStart()
			}

			text := lab.status()

			for _, want := range tc.want(hqOrigin) {
				if !strings.Contains(text, want) {
					t.Errorf("status lacks %q:\n%s", want, text)
				}
			}
			for _, never := range tc.never {
				if strings.Contains(text, never) {
					t.Errorf("status says %q:\n%s", never, text)
				}
			}
		})
	}
}

// TestStatus_AWiredPairNotReadYetAsksHQHowItsCodeIsKept: status names how a
// wired pair's code is kept from HQ's answer to the Mate's state. While HQ
// does not answer, status says the way is unknown and does not change the
// pair record.
func TestStatus_AWiredPairNotReadYetAsksHQHowItsCodeIsKept(t *testing.T) {
	t.Parallel()
	const github = "https://github.com/acme/app"
	// witness: internal/tools/hq_origin_kept.go | origin.Mode = workflow.HQOriginStopped → origin.Mode = ""
	t.Run("stopped", func(t *testing.T) {
		dir := t.TempDir()
		if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "appdev", HQ: &workflow.HQRepoRef{Repo: "app", AppID: "app"}}); err != nil {
			t.Fatal(err)
		}
		app := "app"
		state := hq.NewMateState(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "app", Origin: &hq.RepoOrigin{URL: github, Mode: hq.OriginOnGitHub, Main: hq.OriginMainStopped}}}})
		services := []workflow.ServiceSnapshot{{Hostname: "appdev", HQRepo: "app", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true}}
		attachHQStateOrigins(services, dir, &state, nil)
		stopped := workflow.RenderStatus(workflow.Response{Envelope: workflow.StateEnvelope{Services: services}})
		if !strings.Contains(stopped, "origin.mode=stopped") || !strings.Contains(stopped, "historicalOrigin="+github) || strings.Contains(stopped, "origin="+github) {
			t.Errorf("status presents a stopped address as current: %s", stopped)
		}
	})
	type kept struct {
		name    string
		down    bool
		refused bool
		files   bool
		want    string
	}
	status := func(t *testing.T, tc kept) {
		t.Helper()
		lab := newHQLab(t)
		lab.wire()
		lab.mock.WithServices([]platform.ServiceStack{
			{ID: "svc-appdev", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
			{ID: "svc-appstage", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		})
		if err := workflow.UpsertServiceMeta(lab.stateDir, "appdev", func(meta *workflow.ServiceMeta, _ bool) error {
			meta.HQ.Origin = nil
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		lab.hq.keepOn(hq.RepoOrigin{URL: github, Mode: hq.OriginOnGitHub})
		if tc.refused {
			lab.hq.refuseMirror("appdev")
		}
		if tc.files {
			lab.hq.mu.Lock()
			lab.hq.connections = map[string]*hq.Connection{"appdev": connectionSays("content_refused", "Files refused", "Mate could not take in the files.", "")}
			lab.hq.mu.Unlock()
		}
		if tc.down {
			lab.hq.answerMate(nil)
		} else {
			lab.snapshotMate(t.Context())
		}
		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
		RegisterWorkflow(srv, lab.mock, lab.hq.client(), labMate, nil,
			workflow.NewEngine(lab.stateDir, workflow.EnvContainer, nil), nil, lab.stateDir, "", nil, lab.ssh, lab.rt, "")

		text := getTextContent(t, callTool(t, srv, "zerops_workflow", map[string]any{"action": "status"}))

		if !strings.Contains(text, tc.want) {
			t.Errorf("status lacks %q:\n%s", tc.want, text)
		}
		if got := lab.meta().HQ.Origin; got != nil {
			t.Errorf("status changed the pair record: %+v", got)
		}
	}
	for _, tc := range []kept{
		{name: "HQ answers", want: "origin.mode=github"},
		{name: "GitHub refuses the push", refused: true, want: "origin.mode=stopped"},
		{name: "HQ does not answer", down: true, want: "origin.mode=unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status(t, tc)
		})
	}
	// A fetch from GitHub still answers: only merging waits.
	// witness: internal/tools/hq_origin_kept.go | gitHub.Stands == hq.GitHubStopped && !gitHub.Fetches() → gitHub.Stands == hq.GitHubStopped
	t.Run("HQ refuses GitHub's files", func(t *testing.T) {
		t.Parallel()
		status(t, kept{files: true, want: "origin.mode=github"})
	})
}

// TestDevelopStart_HWStartStopped_NamesTheStoppedConnection: develop's start names how
// a wired pair's code is kept as status does, so a connection HQ cannot reach
// never reads as one the agent may count on, neither in a session's briefing
// nor in a dev pool's.
//
// witness: internal/tools/workflow_develop.go | attachBriefingOrigins(ctx, envelope.Services, engine.StateDir(), rt, read) → _ = read
// witness: internal/tools/workflow_develop_dev_pool.go | attachBriefingOrigins(ctx, envelope.Services, engine.StateDir(), rt, read) → _ = read
// witness: internal/tools/hq_origin_kept.go | attachHQStateOrigins(services, stateDir, state, mateRepoLists(ctx, rt)) → attachHQStateOrigins(services, stateDir, state, nil)
func TestDevelopStart_HWStartStopped_NamesTheStoppedConnection(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	const github = "https://github.com/acme/app"
	stopped := func(t *testing.T, main string) *hqLab {
		t.Helper()
		lab := newHQLab(t)
		lab.wire()
		lab.mock.WithServices([]platform.ServiceStack{
			devPoolTestService("appdev", "nodejs@22", "USER"), devPoolTestService("appstage", "nodejs@22", "USER"),
		})
		if err := workflow.UpsertServiceMeta(lab.stateDir, "appdev", func(meta *workflow.ServiceMeta, _ bool) error {
			meta.HQ.Origin = &workflow.HQOrigin{Mode: hq.OriginOnGitHub, URL: github}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		lab.hq.keepOn(hq.RepoOrigin{URL: github, Mode: hq.OriginOnGitHub, Main: main})
		if main != hq.OriginMainStopped {
			lab.hq.refuseMirror("appdev")
		}
		lab.snapshotMate(t.Context())
		return lab
	}
	check := func(t *testing.T, text string) {
		t.Helper()
		if !strings.Contains(text, "origin.mode=stopped") || strings.Contains(text, "origin.mode=github") {
			t.Errorf("the briefing presents a stopped connection as standing:\n%s", text)
		}
	}
	t.Run("a session", func(t *testing.T) {
		t.Parallel()
		check(t, stopped(t, hq.OriginMainStopped).developStart())
	})
	t.Run("a session, the push refused", func(t *testing.T) {
		t.Parallel()
		check(t, stopped(t, "copied").developStart())
	})
	t.Run("a dev pool", func(t *testing.T) {
		t.Parallel()
		lab := stopped(t, hq.OriginMainStopped)
		engine := workflow.NewEngine(lab.stateDir, workflow.EnvContainer, nil)
		check(t, getTextContent(t, renderDevPoolBriefing(t.Context(), engine, lab.mock, "p", lab.rt, []string{"webpool"})))
	})
}

// TestRepositoryPass_ARewiredPairKeptOnGitHubHasNoSecondRemote: a pair kept on
// GitHub, its checkout pointed there by an older zcp, whose git-push that zcp
// left broken is wired again; the wiring keeps the origin it replaces as a
// remote of its own, which here is the GitHub repository HQ mirrors. The
// pass drops it: origin is its repository in HQ, never a second remote
// naming GitHub — and the agent is told of that move as of any other.
func TestRepositoryPass_ARewiredPairKeptOnGitHubHasNoSecondRemote(t *testing.T) {
	t.Parallel()
	const github = "https://github.com/acme/app"
	lab := newHQLab(t)
	lab.wire()
	hqOrigin := lab.git("remote", "get-url", "origin")
	lab.hq.keepOn(hq.RepoOrigin{URL: github, Mode: hq.OriginOnGitHub})
	lab.snapshotMate(t.Context())
	lab.git("remote", "set-url", "origin", github)
	if err := workflow.UpsertServiceMeta(lab.stateDir, "appdev", func(meta *workflow.ServiceMeta, _ bool) error {
		meta.GitPushState = topology.GitPushBroken
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	said := lab.developStart()

	if got := lab.meta().GitPushState; got != topology.GitPushConfigured {
		t.Fatalf("the pair was not wired again: git-push %q", got)
	}
	if got := lab.git("remote", "get-url", "origin"); got != hqOrigin {
		t.Errorf("origin = %q, want its repository in HQ %q", got, hqOrigin)
	}
	if got := lab.git("remote"); got != "origin" {
		t.Errorf("remotes = %q, want origin alone", got)
	}
	if want := "its checkout's origin is its repository in HQ now (" + hqOrigin + "), no longer GitHub"; !strings.Contains(said, want) {
		t.Errorf("develop's start lacks %q:\n%s", want, said)
	}
}

// TestStatus_NamesNoCredentialOfTheCheckoutsOrigin: a checkout whose origin a
// person set with a token in it — the habit `gh` and personal tokens teach —
// is named in status without the token.
func TestStatus_NamesNoCredentialOfTheCheckoutsOrigin(t *testing.T) {
	t.Parallel()
	const secret = "ghp_theSecretToken"
	lab := newHQLab(t)
	lab.wire()
	lab.mock.WithServices([]platform.ServiceStack{
		{ID: "svc-appdev", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		{ID: "svc-appstage", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
	})
	lab.git("remote", "set-url", "origin", "https://x-access-token:"+secret+"@github.com/acme/app")

	text := lab.status()

	if strings.Contains(text, secret) {
		t.Errorf("status names the token:\n%s", text)
	}
	if want := "checkoutOrigin=https://github.com/acme/app"; !strings.Contains(text, want) {
		t.Errorf("status lacks %q:\n%s", want, text)
	}
}

// deadlineSSH is the lab's SSH, recording the time the checkout's origin read
// was given and whether the repository's own read began before it ended.
type deadlineSSH struct {
	*labSSH
	once    sync.Once
	started chan struct{}
	mu      sync.Mutex
	bound   time.Duration
	bounded bool
}

func (s *deadlineSSH) ExecSSH(ctx context.Context, hostname, command string) ([]byte, error) {
	if strings.Contains(command, "git remote get-url origin") {
		deadline, ok := ctx.Deadline()
		s.mu.Lock()
		s.bounded, s.bound = ok, time.Until(deadline)
		s.mu.Unlock()
		s.once.Do(func() { close(s.started) })
	} else {
		<-s.started
	}
	return s.labSSH.ExecSSH(ctx, hostname, command)
}

func (s *deadlineSSH) ExecSSHStdin(ctx context.Context, hostname, command string, _ []byte) ([]byte, error) {
	return s.ExecSSH(ctx, hostname, command)
}

// TestStatus_TheCheckoutsOriginIsReadBoundedBesideTheRepository: status reads
// a wired pair's checkout's origin within a short bound, beside the read of
// its repository rather than after it, so a dev service that does not answer
// costs status no more than it did before.
func TestStatus_TheCheckoutsOriginIsReadBoundedBesideTheRepository(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.wire()
	lab.mock.WithServices([]platform.ServiceStack{
		{ID: "svc-appdev", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		{ID: "svc-appstage", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
	})
	ssh := &deadlineSSH{labSSH: lab.ssh, started: make(chan struct{})}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, lab.mock, lab.hq.client(), labMate, nil,
		workflow.NewEngine(lab.stateDir, workflow.EnvContainer, nil), nil, lab.stateDir, "", nil, ssh, lab.rt, "")

	client := lab.hq.http
	transport := client.Transport.(*http.Transport).Clone()
	transport.DisableKeepAlives = true
	client.Transport = transport
	var result *mcp.CallToolResult
	synctest.Test(t, func(t *testing.T) {
		result = callTool(t, srv, "zerops_workflow", map[string]any{"action": "status"})
	})
	text := getTextContent(t, result)

	if !strings.Contains(text, "checkoutOrigin=") {
		t.Fatalf("status names no checkout origin:\n%s", text)
	}
	ssh.mu.Lock()
	defer ssh.mu.Unlock()
	if !ssh.bounded || ssh.bound > 10*time.Second {
		t.Errorf("the origin read is bounded=%v by %s, want at most 10s", ssh.bounded, ssh.bound)
	}
}

// TestReconcileHQRepositories_OutsideAMate_GivesNoPairANewRepository pins that
// being a Mate, not holding a key or an HQ origin, makes HQ the authority
// (docs/spec-mate.md, "A Mate is HQ's by what it is"): a container whose
// ZCP_MATE_ENABLED is off never takes the Mate's wiring — it asks HQ's Mate
// API nothing and gives no pair an HQ record — even linked to an HQ (live
// 2026-10-24: a session with the flag unset still created an HQ repository and
// rewrote origin). Its repositories take the plain-project door instead
// (TestReconcileHQRepositories_PlainProject_*).
func TestReconcileHQRepositories_OutsideAMate_GivesNoPairANewRepository(t *testing.T) {
	lab := newHQLab(t)
	lab.rt.MateEnabled = false

	lab.wire()

	for _, call := range lab.hq.calls {
		if strings.Contains(call, "/api/mate/") {
			t.Errorf("outside a Mate the pass asked HQ's Mate API: %v", lab.hq.calls)
		}
	}
	if meta := lab.meta(); meta.HQ != nil {
		t.Errorf("outside a Mate the pair was given an HQ record: %+v", meta.HQ)
	}
}

// witness: internal/tools/hq_origin_kept.go | 		if read { → 		if !read {
func TestDevelopStart_HKStopped_OnlyAConfirmedMirrorCanPromiseDelivery(t *testing.T) {
	t.Parallel()
	const url = "https://github.com/example/app"
	for _, unread := range []bool{true, false} {
		dir := t.TempDir()
		if err := workflow.UpsertServiceMeta(dir, "appdev", func(m *workflow.ServiceMeta, _ bool) error {
			m.Hostname = "appdev"
			m.HQ = &workflow.HQRepoRef{AppID: "a1", Repo: "app", Origin: &workflow.HQOrigin{Mode: hq.OriginOnGitHub, URL: url}, OriginMoved: &workflow.HQOriginMoved{From: url, To: "https://hq.invalid/app.git"}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		remotes := func(string) ([]hq.AppRepo, error) {
			if unread {
				return nil, context.DeadlineExceeded
			}
			return []hq.AppRepo{{Name: "app", Remote: &hq.RepoRemote{Via: hq.RemoteViaApp, URL: url, InvalidSince: "2026-12-29T10:00:00Z", GitHubState: hq.GitHubGone}}}, nil
		}
		lines := hqKeptOnGitHub(dir, hq.MateRead{}, remotes)
		got := strings.Join(lines, " ")
		want := "its GitHub connection has stopped"
		if unread {
			want = "unknown"
		}
		if !strings.Contains(got, want) || !strings.Contains(got, "push your branch to origin") || strings.Contains(got, "HQ mirrors") || strings.Contains(got, "fetch "+url) || strings.Contains(got, "pull request") {
			t.Errorf("want %s and only HQ pushes: %s", want, got)
		}
	}
}
