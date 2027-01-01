package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/testexec"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// laptopShell runs a dev's commands in this machine's shell, with the
// checkout at dir in place of /var/www, so real git answers them. The tags of
// the remote named unlisted are not read, as of one that refuses the reader.
// The connection of a tag's push is lost before or after the remote took it,
// as cut says; cut "moved" commits on HEAD before the push instead.
type laptopShell struct{ dir, unlisted, cut string }

func (s laptopShell) ExecSSH(ctx context.Context, host, command string) ([]byte, error) {
	if s.unlisted != "" && strings.Contains(command, "ls-remote --tags '"+s.unlisted+"'") {
		if !strings.Contains(command, "|| true") {
			return nil, &platform.SSHExecError{Hostname: host, Output: "fatal: Authentication failed\n", Err: errors.New("exit status 128")}
		}
		return []byte("fatal: Authentication failed\n"), nil
	}
	lost := s.cut != "" && strings.Contains(command, " push --porcelain ")
	if lost && s.cut == "before" {
		return nil, &platform.SSHExecError{Hostname: host, Err: errors.New("ssh stopped: context deadline exceeded")}
	}
	//nolint:gosec // test-only: zcp's own commands over t.TempDir checkouts
	cmd := exec.CommandContext(ctx, "sh", "-c", strings.ReplaceAll(command, "/var/www", s.dir))
	cmd.Env = append(os.Environ(), "GIT_TOKEN=fake", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if lost && s.cut == "moved" {
		//nolint:gosec // test-only, the directory is the lab's own
		if out, err := exec.CommandContext(ctx, "git", "-C", s.dir, "commit", "-q", "--allow-empty", "-m", "meanwhile").CombinedOutput(); err != nil {
			return out, err
		}
		lost = false
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, &platform.SSHExecError{Hostname: host, Output: string(out), Err: err}
	}
	if lost {
		return nil, &platform.SSHExecError{Hostname: host, Err: errors.New("ssh stopped: context deadline exceeded")}
	}
	return out, nil
}

func (s laptopShell) ExecSSHStdin(ctx context.Context, host, command string, _ []byte) ([]byte, error) {
	return s.ExecSSH(ctx, host, command)
}

// pushByName is a dev whose checkout is on real git beside three
// repositories: the recorded one, a mirror, and a mirror that refuses the
// credential.
type pushByName struct {
	t                         *testing.T
	stateDir, dir             string
	recorded, mirror, refuses string
	unlisted                  string // the remote whose tags are not read
	cut                       string // when a tag push loses its connection
	commit                    string // the commit a release names
}

func newPushByName(t *testing.T, recorded bool, origin string) *pushByName {
	t.Helper()
	lab := &pushByName{t: t, stateDir: t.TempDir(), recorded: gitBareRemoteFixture(t), mirror: gitBareRemoteFixture(t), refuses: gitBareRemoteFixture(t)}
	hook := "#!/bin/sh\necho \"fatal: Authentication failed for 'mirror'\" >&2\nexit 1\n"
	if err := testexec.WriteFile(filepath.Join(lab.refuses, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	lab.dir = gitWorkingRepoFixture(t, lab.recorded, "first")
	runGitFixtureCmd(t, lab.dir, "config", "user.name", "test")
	runGitFixtureCmd(t, lab.dir, "config", "user.email", "t@t.com")
	runGitFixtureCmd(t, lab.dir, "push", "-q", lab.recorded, "main")
	switch origin {
	case "":
		runGitFixtureCmd(t, lab.dir, "remote", "remove", "origin")
	case "mirror":
		runGitFixtureCmd(t, lab.dir, "remote", "set-url", "origin", lab.mirror)
	case "pushes to mirror":
		runGitFixtureCmd(t, lab.dir, "remote", "set-url", "--push", "origin", lab.mirror)
	case "pushes to both":
		runGitFixtureCmd(t, lab.dir, "remote", "set-url", "--push", "origin", lab.recorded)
		runGitFixtureCmd(t, lab.dir, "remote", "set-url", "--push", "--add", "origin", lab.mirror)
	case "sends tags along":
		runGitFixtureCmd(t, lab.dir, "tag", "-a", "v0.9.0", "-m", "never released")
		runGitFixtureCmd(t, lab.dir, "config", "push.followTags", "true")
		runGitFixtureCmd(t, lab.dir, "config", "remote.origin.push", "refs/tags/*:refs/tags/test/*")
	}
	setupDeployedService(t, lab.stateDir, "appdev", "")
	if err := workflow.UpdateServiceMeta(lab.stateDir, "appdev", func(m *workflow.ServiceMeta) error {
		m.GitPushState, m.TrackedRef, m.BuildIntegration = topology.GitPushConfigured, "main", topology.BuildIntegrationWebhook
		if recorded {
			m.RemoteURL = lab.recorded
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ws := workflow.NewWorkSession("proj-1", string(workflow.EnvContainer), "ship it", []string{"appdev"})
	if err := workflow.SaveWorkSession(lab.stateDir, ws); err != nil {
		t.Fatal(err)
	}
	return lab
}

// name says which of the lab's repositories address is.
func (lab *pushByName) name(address string) string {
	switch strings.TrimSpace(address) {
	case "":
		return "none"
	case lab.recorded:
		return "recorded"
	case lab.mirror:
		return "mirror"
	case lab.refuses:
		return "refusing"
	}
	return address
}

func (lab *pushByName) git(dir string, args ...string) string {
	//nolint:gosec // test-only, inputs are t.TempDir paths / literal args
	out, _ := exec.CommandContext(lab.t.Context(), "git", append([]string{"-C", dir}, args...)...).Output()
	return strings.TrimSpace(string(out))
}

// holding names the repositories whose ref is the checkout's HEAD.
func (lab *pushByName) holding(ref string) string {
	head := lab.git(lab.dir, "rev-parse", "HEAD")
	var at []string
	for _, repo := range []string{lab.recorded, lab.mirror, lab.refuses} {
		if lab.git(repo, "rev-parse", "-q", "--verify", ref+"^{commit}") == head {
			at = append(at, lab.name(repo))
		}
	}
	if len(at) == 0 {
		return "none"
	}
	return strings.Join(at, "+")
}

func (lab *pushByName) deploys() int {
	ws, err := workflow.LoadWorkSession(lab.stateDir, os.Getpid())
	if err != nil {
		lab.t.Fatal(err)
	}
	n := 0
	for _, attempts := range ws.Deploys {
		n += len(attempts)
	}
	return n
}

func (lab *pushByName) state() string {
	meta, err := workflow.FindServiceMeta(lab.stateDir, "appdev")
	if err != nil || meta == nil {
		lab.t.Fatalf("read appdev: %v", err)
	}
	return string(meta.GitPushState)
}

func (lab *pushByName) push(remote, branch string) (string, bool) {
	res := handleGitPush(lab.t.Context(), nil, "proj-1", laptopShell{dir: lab.dir}, nil, nil,
		DeploySSHInput{TargetService: "appdev", Strategy: deployStrategyGitPush, RemoteURL: remote, Branch: branch}, lab.stateDir, runtime.Info{InContainer: true})
	return extractText(res), !res.IsError
}

// release releases v1.0.0, of lab.commit where one is named.
func (lab *pushByName) release() (string, bool) {
	commit := lab.commit
	if commit == "" {
		commit = lab.git(lab.dir, "rev-parse", "HEAD")
	}
	res, _, _ := handleRelease(lab.t.Context(), nil, "proj-1", laptopShell{dir: lab.dir, unlisted: lab.unlisted, cut: lab.cut},
		WorkflowInput{Service: "appdev", ReleaseVersion: "v1.0.0", ReleaseCommit: commit}, lab.stateDir, runtime.Info{InContainer: true})
	return extractText(res), !res.IsError
}

// witness: internal/ops/deploy_git_push.go | [ "$urls" = %s ] → [ "$urls" != %s ]
func TestGitPush_LOReset_FirstPushAfterResetReachesOnlyTheRecordedRepository(t *testing.T) {
	for _, tc := range []struct {
		name     string
		multiple bool
	}{
		{"mirror alone", false},
		{"recorded and mirror", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab := newPushByName(t, true, "mirror")
			if tc.multiple {
				runGitFixtureCmd(t, lab.dir, "remote", "set-url", "--push", "origin", lab.recorded)
			}
			runGitFixtureCmd(t, lab.dir, "remote", "set-url", "--push", "--add", "origin", lab.mirror)
			before := lab.git(lab.dir, "remote", "get-url", "--push", "--all", "origin")
			runGitFixtureCmd(t, lab.dir, "commit", "-q", "--allow-empty", "-m", "work")
			said, ok := lab.push("", "main")
			if got := lab.holding("refs/heads/main"); !ok || got != "recorded" {
				t.Errorf("first push reached %s, want only recorded: %s", got, said)
			}
			if lab.git(lab.dir, "remote", "get-url", "origin") != lab.recorded || lab.git(lab.dir, "remote", "get-url", "--push", "--all", "origin") != before {
				t.Error("expected origin to fetch from the recorded repository and keep the separate push address")
			}
		})
	}
}

// witness: internal/ops/deploy_git_push.go | push --no-follow-tags -u origin %s → push -u origin %s
// witness: internal/ops/deploy_git_push.go | push --no-follow-tags %s %s → push %s %s
func TestGitPush_LONoTags_APushOfABranchSendsNoTagAlong(t *testing.T) {
	for name, tc := range map[string]struct{ origin, remote, at string }{
		"by origin":          {"recorded", "", "recorded"},
		"by address":         {"pushes to mirror", "", "recorded"},
		"to another by name": {"recorded", "mirror", "mirror"},
	} {
		t.Run(name, func(t *testing.T) {
			lab := newPushByName(t, true, tc.origin)
			runGitFixtureCmd(t, lab.dir, "config", "push.followTags", "true")
			runGitFixtureCmd(t, lab.dir, "commit", "-q", "--allow-empty", "-m", "work")
			runGitFixtureCmd(t, lab.dir, "tag", "-a", "v0.9.0", "-m", "never released")
			remote := tc.remote
			if remote != "" {
				remote = lab.mirror
			}
			said, ok := lab.push(remote, "main")
			if got := lab.holding("refs/heads/main"); !ok || got != tc.at {
				t.Fatalf("the push reached %s: %s", got, said)
			}
			if got := lab.holding("refs/tags/v0.9.0"); got != "none" {
				t.Errorf("the tag nobody released went to %s", got)
			}
		})
	}
}

// The ways out of a refused push, and of the warning before a first one, name
// the recorded repository by its address where origin is pushed elsewhere:
// "origin" there would replace another repository's work.
//
// witness: internal/tools/deploy_git_push.go | if setOrigin != "" { → if false {
// witness: internal/tools/git_push_remote_state.go | if !originPushesOnlyTo(run, remoteURL) { → if false {
func TestGitPush_LOOffered_TheWaysOutNameTheRecordedRepository(t *testing.T) {
	for _, origin := range []string{"mirror", "pushes to mirror", "recorded"} {
		t.Run(origin, func(t *testing.T) {
			lab := newPushByName(t, true, origin)
			if origin == "mirror" {
				runGitFixtureCmd(t, lab.dir, "remote", "set-url", "--push", "origin", lab.mirror)
			}
			theirs := lab.git(lab.dir, "commit-tree", "-p", "HEAD", "-m", "theirs", "HEAD^{tree}")
			runGitFixtureCmd(t, lab.dir, "push", "-q", lab.recorded, theirs+":refs/heads/main")
			runGitFixtureCmd(t, lab.dir, "commit", "-q", "--allow-empty", "-m", "work")
			to := " " + ops.ShellQuote(lab.recorded) + " main"
			if origin == "recorded" {
				to = " origin main"
			}
			said, ok := lab.push("", "main")
			var refusal struct {
				GitPushRejection GitPushRejectionPayload `json:"gitPushRejection"`
			}
			if err := json.Unmarshal([]byte(said), &refusal); err != nil || ok || len(refusal.GitPushRejection.Next) != 3 {
				t.Fatalf("the push said %s (%v), want a refusal with three ways out", said, err)
			}
			if replace := refusal.GitPushRejection.Next[2].Command; !strings.HasSuffix(replace, to) {
				t.Errorf("the refusal offers %q, want it to end with %q", replace, to)
			}
			run := func(args ...string) (string, error) {
				//nolint:gosec // test-only, over t.TempDir checkouts
				out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", lab.dir}, args...)...).Output()
				return string(out), err
			}
			if warned := gitPushRemoteStateWarning(probeGitPushRemoteState(run, localGitCall, lab.recorded, "main")); !strings.Contains(warned, to) {
				t.Errorf("the warning says %q, want it to name %q", warned, to)
			}
		})
	}
}

// TestGitPush_LOASIDE_APushGoesByTheNameOfItsRepository is the table of which
// repository a push and the release after it reach: what the dev records, what
// its origin is, and what the push names.
//
// witness: internal/tools/deploy_git_push.go | elsewhere := pushesElsewhere(recordedRemote, effectiveRemote) → elsewhere := false
// witness: internal/tools/deploy_git_push.go | if elsewhere || remote != configuredRemote { → if elsewhere {
func TestGitPush_LOASIDE_APushGoesByTheNameOfItsRepository(t *testing.T) {
	// Not parallel: the work session is this process's own.
	const none, recorded, mirror, refusing, pushesToMirror = "none", "recorded", "mirror", "refusing", "pushes to mirror"
	for _, tc := range []struct {
		records bool
		origin  string
		names   string
		// What stands after the push: where its commit went, what origin is,
		// the pair's git-push state, the deploys recorded, and where a release
		// then puts its tag.
		wantAt, wantOrigin, wantState string
		wantDeploys                   int
		wantTag                       string
	}{
		{true, recorded, none, recorded, recorded, "configured", 1, recorded},
		{true, recorded, recorded, recorded, recorded, "configured", 1, recorded},
		{true, recorded, mirror, mirror, recorded, "configured", 0, recorded},
		{true, recorded, refusing, none, recorded, "configured", 0, recorded},
		{true, mirror, none, recorded, recorded, "configured", 1, recorded},
		{true, mirror, recorded, recorded, recorded, "configured", 1, recorded},
		{true, mirror, mirror, mirror, mirror, "configured", 0, recorded},
		{true, mirror, refusing, none, mirror, "configured", 0, recorded},
		{true, none, none, recorded, recorded, "configured", 1, recorded},
		{true, none, recorded, recorded, recorded, "configured", 1, recorded},
		{true, none, mirror, mirror, none, "configured", 0, recorded},
		{true, none, refusing, none, none, "configured", 0, recorded},
		// Origin is read from the recorded repository and pushed to the mirror.
		{true, pushesToMirror, none, recorded, recorded, "configured", 1, recorded},
		{true, pushesToMirror, mirror, mirror, recorded, "configured", 0, recorded},
		// A dev that records no repository has one name for it: the push's own.
		{false, none, mirror, mirror, mirror, "configured", 1, ""},
		{false, none, refusing, none, refusing, "broken", 1, ""},
	} {
		t.Run(fmt.Sprintf("records=%t/origin=%s/names=%s", tc.records, tc.origin, tc.names), func(t *testing.T) {
			origin := tc.origin
			if origin == none {
				origin = ""
			}
			lab := newPushByName(t, tc.records, origin)
			if err := os.WriteFile(filepath.Join(lab.dir, "work.txt"), []byte("work\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runGitFixtureCmd(t, lab.dir, "add", "-A")
			runGitFixtureCmd(t, lab.dir, "commit", "-q", "-m", "work")

			said, _ := lab.push(map[string]string{none: "", recorded: lab.recorded, mirror: lab.mirror, refusing: lab.refuses}[tc.names], "")
			at, live := lab.holding("refs/heads/main"), lab.name(lab.git(lab.dir, "remote", "get-url", "origin"))
			state, deploys := lab.state(), lab.deploys()

			// The person pushes to the recorded repository as any git does, and releases.
			tag := ""
			if tc.records {
				runGitFixtureCmd(t, lab.dir, "push", "-q", lab.recorded, "main")
				var released string
				if released, _ = lab.release(); lab.holding("refs/tags/v1.0.0") != tc.wantTag {
					t.Errorf("the release: %s", released)
				}
				tag = lab.holding("refs/tags/v1.0.0")
			}
			t.Logf("records=%-5t origin=%-8s push=%-8s | at=%-8s origin=%-8s state=%-10s deploys=%d tag=%s", tc.records, tc.origin, tc.names, at, live, state, deploys, tag)
			if at != tc.wantAt || live != tc.wantOrigin || state != tc.wantState || deploys != tc.wantDeploys || tag != tc.wantTag {
				t.Errorf("want at=%s origin=%s state=%s deploys=%d tag=%s; the push said: %s", tc.wantAt, tc.wantOrigin, tc.wantState, tc.wantDeploys, tc.wantTag, said)
			}
		})
	}
}

// witness: internal/tools/workflow_release.go | remote = checkoutPushRemoteFor(ctx, sshDeployer, meta.Hostname, "/var/www", named, meta.RemoteURL) → remote = named
func TestRelease_LOTAG_MirrorRejected_TagGoesToRecordedRemote(t *testing.T) {
	// Not parallel: the work session is this process's own.
	for _, tc := range []struct {
		name  string
		setUp func(lab *pushByName)
		want  string
	}{
		{"after a refused push to a mirror", func(lab *pushByName) { lab.push(lab.refuses, "") }, "recorded"},
		{"origin an earlier zcp left on the mirror", func(lab *pushByName) {
			runGitFixtureCmd(lab.t, lab.dir, "remote", "set-url", "origin", lab.refuses)
		}, "recorded"},
		{"origin pushes to a mirror", func(lab *pushByName) {
			runGitFixtureCmd(lab.t, lab.dir, "remote", "set-url", "--push", "origin", lab.mirror)
		}, "recorded"},
		{"origin pushes to a mirror too", func(lab *pushByName) {
			runGitFixtureCmd(lab.t, lab.dir, "remote", "set-url", "--push", "origin", lab.recorded)
			runGitFixtureCmd(lab.t, lab.dir, "remote", "set-url", "--push", "--add", "origin", lab.mirror)
		}, "recorded"},
		{"the tag an earlier refused release left", func(lab *pushByName) {
			runGitFixtureCmd(lab.t, lab.dir, "tag", "-a", "v1.0.0", "-m", "release v1.0.0")
		}, "recorded"},
		{"the same tag on another commit", func(lab *pushByName) {
			runGitFixtureCmd(lab.t, lab.dir, "tag", "-a", "v1.0.0", "-m", "release v1.0.0")
			runGitFixtureCmd(lab.t, lab.dir, "commit", "-q", "--allow-empty", "-m", "later")
			runGitFixtureCmd(lab.t, lab.dir, "push", "-q", lab.recorded, "main")
		}, "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab := newPushByName(t, true, "recorded")
			tc.setUp(lab)
			said, ok := lab.release()
			if at := lab.holding("refs/tags/v1.0.0"); at != tc.want || ok != (tc.want == "recorded") {
				t.Errorf("the tag is at %s, want %s: %s", at, tc.want, said)
			}
		})
	}
}

// A release whose very tag the recorded repository already holds released
// nothing: it is refused with the next free version, whether the tags there
// are read, read through origin alone, or not read at all, and whatever other
// tag the person's git sends beside it.
//
// witness: internal/tools/workflow_release.go | releaseTagSuggestion(ctx, sshDeployer, rt, meta.Hostname, remote) → releaseTagSuggestion(ctx, sshDeployer, rt, meta.Hostname, meta.RemoteURL)
// witness: internal/tools/workflow_release.go | if ops.GitTagPushUnchanged(string(pushed), version) { → if strings.Contains(string(pushed), "Everything up-to-date") {
func TestRelease_LOTAGTHERE_ATagAlreadyThereIsNoRelease(t *testing.T) {
	// Not parallel: the work session is this process's own.
	for _, tc := range []struct{ name, unlisted, beside, want string }{
		{"the tags are read", "", "", "v1.0.2"},
		{"read through origin alone", "recorded", "", "v1.0.2"},
		{"not read", "origin", "", "v1.0.1"},
		{"not read, another tag sent beside it", "origin", "v0.9.0", "v1.0.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab := newPushByName(t, true, "recorded")
			lab.unlisted = map[string]string{"recorded": lab.recorded, "origin": "origin"}[tc.unlisted]
			for _, tag := range []string{"v1.0.0", "v1.0.1"} {
				runGitFixtureCmd(t, lab.dir, "tag", "-a", tag, "-m", "release "+tag)
				runGitFixtureCmd(t, lab.dir, "push", "-q", lab.recorded, tag)
			}
			if tc.beside != "" {
				runGitFixtureCmd(t, lab.dir, "config", "push.followTags", "true")
				runGitFixtureCmd(t, lab.dir, "tag", "-a", tc.beside, "-m", "release "+tc.beside)
			}
			said, ok := lab.release()
			if ok || !strings.Contains(said, "already exists on the remote") || !strings.Contains(said, tc.want) {
				t.Errorf("the release said %s, want it refused with %s suggested", said, tc.want)
			}
		})
	}
}

// A tag push that lost its connection may have reached the remote: the
// remote's own tag decides what the release says.
//
// witness: internal/tools/workflow_release.go | if commit != proof.LocalHead { → if false {
// witness: internal/tools/workflow_release.go | case readErr == nil && held == proof.LocalHead: → case false:
// witness: internal/tools/workflow_release.go | if ops.GitTagPushRefused(string(pushed), version) { → if true {
// witness: internal/tools/workflow_release.go | if ops.GitTagPushRefused(string(pushed), version) { → if false {
func TestRelease_LOTAGLOST_ALostPushIsReadAtTheRemote(t *testing.T) {
	// Not parallel: the work session is this process's own.
	for _, tc := range []struct{ name, origin, cut, unlisted, commit, want string }{
		{"the remote took the tag", "recorded", "after", "", "", "\"status\":\"released\""},
		{"the remote has no tag", "recorded", "before", "", "", "does not know whether tag v1.0.0"},
		{"the remote is not read", "recorded", "after", "origin", "", "does not know whether tag v1.0.0"},
		{"the remote refuses the tag", "refusing", "", "", "", "Nothing fired"},
		{"HEAD is not the commit named", "recorded", "", "", "1111111", "not releaseCommit 1111111"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab := newPushByName(t, true, "recorded")
			lab.cut, lab.unlisted, lab.commit = tc.cut, tc.unlisted, tc.commit
			if tc.origin == "refusing" {
				hook, err := os.ReadFile(filepath.Join(lab.refuses, "hooks", "pre-receive"))
				if err != nil {
					t.Fatal(err)
				}
				if err := testexec.WriteFile(filepath.Join(lab.recorded, "hooks", "pre-receive"), hook, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			said, _ := lab.release()
			if !strings.Contains(said, tc.want) || (tc.want != "Nothing fired") == strings.Contains(said, "Nothing fired") {
				t.Errorf("the release said %s, want %s", said, tc.want)
			}
		})
	}
}

// The commit a release verified is the one it tags, and the call repeated
// after a lost answer says the tag is there, also once HEAD moved on.
//
// witness: internal/tools/workflow_release.go | BuildGitTagPushCommand("/var/www", remote, version, proof.LocalHead) → BuildGitTagPushCommand("/var/www", remote, version, "HEAD")
func TestRelease_LOTAGMOVED_TheVerifiedCommitIsTheOneTagged(t *testing.T) {
	// Not parallel: the work session is this process's own.
	lab := newPushByName(t, true, "recorded")
	verified := lab.git(lab.dir, "rev-parse", "HEAD")
	lab.cut = "moved"
	said, _ := lab.release()
	if at := lab.git(lab.recorded, "rev-parse", "v1.0.0^{commit}"); at != verified || !strings.Contains(said, "\"status\":\"released\"") {
		t.Fatalf("the tag is on %q, want %q; the release said %s", at, verified, said)
	}
	runGitFixtureCmd(t, lab.dir, "push", "-q", lab.recorded, "main")
	lab.cut, lab.commit = "", verified
	if said, _ := lab.release(); !strings.Contains(said, "already exists") {
		t.Errorf("the repeated release said %s, want the tag that exists", said)
	}
}

// witness: internal/tools/deploy_local_git.go | case current == "" && pushesElsewhere(recorded, effectiveRemote): → case false:
// witness: internal/tools/deploy_local_git.go | case current != "" && recorded != "": → case false:
func TestHandleLocalGitPush_LOASIDELOCAL_APushElsewhereSetsNoOrigin(t *testing.T) {
	// Not parallel: the work session is this process's own.
	for _, tc := range []struct {
		origin, names      string
		wantOrigin, wantAt string
		wantDeploys        int
	}{
		{"", "mirror", "none", "mirror", 0},
		{"", "refusing", "none", "none", 0},
		{"", "recorded", "recorded", "recorded", 1},
		{"mirror", "", "mirror", "mirror", 0},
		{"pushes to mirror", "", "recorded", "mirror", 0},
		{"recorded", "", "recorded", "recorded", 1},
	} {
		t.Run(tc.origin+"-"+tc.names, func(t *testing.T) {
			lab := newPushByName(t, true, tc.origin)
			runGitFixtureCmd(t, lab.dir, "commit", "-q", "--allow-empty", "-m", "work")
			res := handleLocalGitPush(t.Context(), nil, "proj-1", auth.Info{}, DeployLocalInput{
				TargetService: "appdev", WorkingDir: lab.dir, Strategy: deployStrategyGitPush, Branch: "main",
				RemoteURL: map[string]string{"mirror": lab.mirror, "refusing": lab.refuses, "recorded": lab.recorded}[tc.names],
			}, lab.stateDir)
			if at := lab.holding("refs/heads/main"); at != tc.wantAt {
				t.Errorf("pushed to %s, want %s: %s", at, tc.wantAt, extractText(res))
			}
			if origin := lab.name(lab.git(lab.dir, "remote", "get-url", "origin")); origin != tc.wantOrigin || lab.deploys() != tc.wantDeploys {
				t.Errorf("origin=%s deploys=%d, want %s and %d: %s", origin, lab.deploys(), tc.wantOrigin, tc.wantDeploys, extractText(res))
			}
		})
	}
}

// A git-push-setup records another repository while a push to the former one
// runs: the former's refusal says nothing of the new one's credential.
//
// witness: internal/tools/deploy_git_push.go | || pushesElsewhere(m.RemoteURL, refusedBy) { → {
func TestGitPush_LORACED_SetupChangesRemoteDuringRejection_NewRemoteStaysConfigured(t *testing.T) {
	// Not parallel: the work session is this process's own.
	for _, tc := range []struct{ recordedNow, want string }{{"mirror", "configured"}, {"refusing", "broken"}} {
		lab := newPushByName(t, true, "recorded")
		now := map[string]string{"mirror": lab.mirror, "refusing": lab.refuses}[tc.recordedNow]
		if err := workflow.UpdateServiceMeta(lab.stateDir, "appdev", func(m *workflow.ServiceMeta) error {
			m.RemoteURL = now
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		degradeGitPushStateToBroken(lab.stateDir, "appdev", lab.refuses)
		if got := lab.state(); got != tc.want {
			t.Errorf("recorded %s when another push was refused: git-push is %s, want %s", tc.recordedNow, got, tc.want)
		}
	}
}

// A push elsewhere refused because that repository moved on: each way out it
// offers works on that repository, and the recorded one keeps its commits. The
// replacement discards only what the refusal told of: work pushed there since
// stands, even when the checkout fetched it meanwhile. What is told is of the
// commit pushed, whatever branch is checked out.
//
// witness: internal/tools/git_push_rejection.go | branch, remoteHead, remote, pushed) → branch, "$(git rev-parse FETCH_HEAD)", remote, pushed)
// witness: internal/tools/git_push_rejection.go | source, branch := ops.GitPushEnds(ref) → source, branch := ref, ref
// witness: internal/ops/git_push_rejection.go | "--count", source+".."+remoteHead) → "--count", "HEAD.."+remoteHead)
// witness: internal/tools/git_push_rejection.go | remote = ops.ShellQuote(remote) → _ = ops.ShellQuote(remote)
// witness: internal/tools/deploy_git_push.go | workingDir), remote, effectiveRemote, branch) → workingDir), configuredRemote, effectiveRemote, branch)
func TestGitPush_LOASIDEAHEAD_TheWaysOutNameTheRepositoryPushedTo(t *testing.T) {
	// Not parallel: the work session is this process's own.
	for _, tc := range []struct {
		way, branch string
		when        string
		pushedOn    bool // someone pushes there after the refusal, and the checkout fetches it
		elsewhere   bool // another branch is checked out, which has their commit
	}{
		{way: "rebase"},
		{way: "merge"},
		{way: "replace-remote"},
		{way: "replace-remote", when: " after a later push", pushedOn: true},
		{way: "replace-remote", when: " from another branch", elsewhere: true},
		{way: "rebase", when: " of a refspec", branch: "HEAD:main"},
		{way: "merge", when: " of a refspec", branch: "HEAD:main"},
		{way: "replace-remote", when: " of a refspec", branch: "HEAD:main"},
	} {
		way := tc.way
		t.Run(way+tc.when, func(t *testing.T) {
			lab := newPushByName(t, true, "recorded")
			spaced := filepath.Join(t.TempDir(), "the mirror")
			if err := os.Rename(lab.mirror, spaced); err != nil {
				t.Fatal(err)
			}
			lab.mirror = spaced
			theirs, recorded := lab.git(lab.dir, "commit-tree", "-p", "HEAD", "-m", "theirs", "HEAD^{tree}"), lab.git(lab.recorded, "rev-parse", "main")
			runGitFixtureCmd(t, lab.dir, "push", "-q", lab.mirror, theirs+":refs/heads/main")
			runGitFixtureCmd(t, lab.dir, "commit", "-q", "--allow-empty", "-m", "work")
			if tc.elsewhere {
				runGitFixtureCmd(t, lab.dir, "checkout", "-q", "-b", "feature")
				runGitFixtureCmd(t, lab.dir, "merge", "-q", "-m", "take theirs", theirs)
			}
			said, ok := lab.push(lab.mirror, tc.branch)
			var refusal struct {
				GitPushRejection GitPushRejectionPayload `json:"gitPushRejection"`
			}
			if err := json.Unmarshal([]byte(said), &refusal); err != nil || ok || len(refusal.GitPushRejection.Next) != 3 {
				t.Fatalf("the push said %s (%v), want a refusal with three ways out", said, err)
			}
			if told := refusal.GitPushRejection; told.RemoteAhead != 1 || told.LocalAhead != 1 {
				t.Errorf("the refusal counts %d commits there and %d here, want 1 and 1", told.RemoteAhead, told.LocalAhead)
			}
			later := lab.git(lab.dir, "commit-tree", "-p", theirs, "-m", "later", "HEAD^{tree}")
			if tc.pushedOn {
				runGitFixtureCmd(t, lab.dir, "push", "-q", lab.mirror, later+":refs/heads/main")
				runGitFixtureCmd(t, lab.dir, "fetch", "-q", lab.mirror, "main")
			}
			for _, option := range refusal.GitPushRejection.Next {
				if option.Name != way {
					continue
				}
				//nolint:gosec // test-only: the command zcp offers, over t.TempDir checkouts
				cmd := exec.CommandContext(t.Context(), "sh", "-c", "cd "+lab.dir+" && "+strings.ReplaceAll(option.Command, "zcp git appdev ", "git "))
				if out, err := cmd.CombinedOutput(); (err != nil) != tc.pushedOn {
					t.Fatalf("%s: %v: %s", option.Command, err, out)
				}
			}
			switch {
			case tc.pushedOn:
				if now := lab.git(lab.mirror, "rev-parse", "main"); now != later {
					t.Errorf("the mirror is at %s, want the later push %s kept", now, later)
				}
			case way == "replace-remote":
				if there, work := lab.git(lab.mirror, "rev-parse", "main"), lab.git(lab.dir, "rev-parse", "main"); there != work {
					t.Errorf("replaced: the mirror is at %s, want the work %s", there, work)
				}
			case lab.git(lab.dir, "merge-base", "HEAD", theirs) != theirs:
				t.Errorf("%s left the checkout without the mirror's commit", way)
			}
			if now := lab.git(lab.recorded, "rev-parse", "main"); now != recorded {
				t.Errorf("the recorded repository moved from %s to %s", recorded, now)
			}
		})
	}
}

// witness: internal/tools/git_push_rejection.go | ops.ShellQuote(localBranch) → ops.ShellQuote(branch)
func TestGitPushRejection_LOSOURCE_PullsOnThePushedBranch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		source, resolved string
		wantPulls        bool
	}{
		{"topic", "refs/heads/topic", true},
		{"refs/heads/topic", "refs/heads/topic", true},
		{"HEAD", "refs/heads/topic", true},
		{"HEAD", "HEAD", false},
		{"v1", "refs/tags/v1", false},
		{probedCommit, "", false},
	} {
		t.Run(tc.source+"-"+tc.resolved, func(t *testing.T) {
			t.Parallel()
			run := func(args ...string) (string, error) {
				switch {
				case args[0] == "rev-parse" && args[1] == "FETCH_HEAD":
					return probedCommit, nil
				case args[0] == "rev-parse" && args[len(args)-1] == tc.source:
					return tc.resolved, nil
				default:
					return "", nil
				}
			}
			got := classifyGitPushNonFastForward(run, "zcp git app", configuredRemote, "", tc.source+":main").Next
			if !tc.wantPulls {
				if len(got) != 1 || got[0].Name != "replace-remote" {
					t.Fatalf("want only replacement, got %+v", got)
				}
				return
			}
			for i, flag := range []string{"--rebase", "--no-rebase"} {
				want := "zcp git app switch --no-guess --no-overwrite-ignore --no-recurse-submodules -- 'topic' && zcp git app pull --no-recurse-submodules " + flag + " origin 'main'"
				if len(got) <= i || got[i].Command != want {
					t.Errorf("want %q, got %+v", want, got)
				}
			}
		})
	}
}

// The switch to the pushed branch stops at a file git ignores here and that
// branch tracks, and the warning before a first push names the local branch of
// a tracked refspec, as Git resolves it.
//
// witness: internal/tools/git_push_rejection.go | switch --no-guess --no-overwrite-ignore → switch --no-guess
// witness: internal/tools/git_push_remote_state.go | localBranch: pushedLocalBranch(run, ref) → localBranch: strings.Split(ref, ":")[0]
func TestGitPushRejection_LOSWITCH_AnIgnoredFileStaysInTheCheckout(t *testing.T) {
	t.Parallel()
	remote := gitBareRemoteFixture(t)
	dir := gitWorkingRepoFixture(t, remote, "first")
	local := filepath.Join(dir, "local.conf")
	put := func(body string) {
		t.Helper()
		if err := os.WriteFile(local, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runGitFixtureCmd(t, dir, "push", "-q", "origin", "main")
	runGitFixtureCmd(t, dir, "checkout", "-q", "-b", "topic")
	put("tracked")
	runGitFixtureCmd(t, dir, "add", "local.conf")
	runGitFixtureCmd(t, dir, "commit", "-q", "-m", "track it")
	runGitFixtureCmd(t, dir, "checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(dir, ".git", "info", "exclude"), []byte("local.conf\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	put("mine")
	for _, option := range buildGitPushRejectionOptions("git", configuredRemote, "topic:main", "topic", probedCommit, 1)[:2] {
		//nolint:gosec // test-only: the command zcp offers, over t.TempDir checkouts
		out, err := exec.CommandContext(t.Context(), "sh", "-c", "cd "+dir+" && "+option.Command).CombinedOutput()
		if body, readErr := os.ReadFile(local); err == nil || readErr != nil || string(body) != "mine" {
			t.Errorf("%s = %v, %s: local.conf holds %q (%v), want the switch refused and the file kept", option.Name, err, out, body, readErr)
		}
	}
	runGitFixtureCmd(t, dir, "push", "-q", "origin", "topic:main")
	run := func(args ...string) (string, error) {
		//nolint:gosec // test-only, over t.TempDir checkouts
		out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...).Output()
		return string(out), err
	}
	for _, ref := range []string{"refs/heads/main:refs/heads/main", "HEAD:main"} {
		said := gitPushRemoteStateWarning(probeGitPushRemoteState(run, localGitCall, remote, ref))
		if !strings.Contains(said, "-- 'main' && zcp git . pull --no-recurse-submodules --rebase") {
			t.Errorf("the warning for %s says %q, want the switch to main", ref, said)
		}
	}
}

// In a checkout whose git moves submodules along, neither the switch nor the
// pull writes inside one: a file ignored there, which the pushed branch's
// commit of it tracks, stays.
//
// witness: internal/tools/git_push_rejection.go | --no-overwrite-ignore --no-recurse-submodules → --no-overwrite-ignore
// witness: internal/tools/git_push_rejection.go | pull --no-recurse-submodules --rebase → pull --rebase
// witness: internal/tools/git_push_rejection.go | pull --no-recurse-submodules --no-rebase → pull --no-rebase
func TestGitPushRejection_LOSUBMODULE_AFileIgnoredInASubmoduleStays(t *testing.T) {
	t.Parallel()
	for i, way := range []string{"rebase", "merge"} {
		for _, on := range []string{"main", "release"} {
			t.Run(way+" on "+on, func(t *testing.T) {
				t.Parallel()
				sub, remote := gitWorkingRepoFixture(t, gitBareRemoteFixture(t), "first"), gitBareRemoteFixture(t)
				dir := gitWorkingRepoFixture(t, remote, "app")
				git := func(args ...string) { runGitFixtureCmd(t, dir, args...) }
				git("-c", "protocol.file.allow=always", "submodule", "--quiet", "add", sub, "sub")
				git("commit", "-q", "-m", "take the submodule")
				git("branch", "release")
				git("push", "-q", "origin", "main", "release")
				// The remote's release moves on; the local one takes the
				// submodule's commit that tracks local.txt.
				git("checkout", "-q", "-b", "theirs")
				git("commit", "-q", "--allow-empty", "-m", "theirs")
				git("push", "-q", "origin", "theirs:release")
				inside := filepath.Join(dir, "sub")
				if err := os.WriteFile(filepath.Join(inside, "local.txt"), []byte("tracked"), 0o600); err != nil {
					t.Fatal(err)
				}
				runGitFixtureCmd(t, inside, "checkout", "-q", "-b", "tracks")
				runGitFixtureCmd(t, inside, "add", "-f", "local.txt")
				runGitFixtureCmd(t, inside, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "track it")
				git("checkout", "-q", "release")
				git("add", "sub")
				git("commit", "-q", "-m", "move the submodule")
				runGitFixtureCmd(t, inside, "checkout", "-q", "main")
				git("checkout", "-q", on)
				git("config", "submodule.recurse", "true")
				git("config", "user.name", "t")
				git("config", "user.email", "t@example.com")
				exclude := exec.CommandContext(t.Context(), "git", "-C", inside, "rev-parse", "--git-path", "info/exclude")
				at, err := exclude.Output()
				if err != nil {
					t.Fatal(err)
				}
				ignores := strings.TrimSpace(string(at))
				if !filepath.IsAbs(ignores) {
					ignores = filepath.Join(inside, ignores)
				}
				for file, body := range map[string]string{ignores: "local.txt\n", filepath.Join(inside, "local.txt"): "mine"} {
					if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				command := buildGitPushRejectionOptions("git", configuredRemote, "release", "release", probedCommit, 1)[i].Command
				//nolint:gosec // test-only: the command zcp offers, over t.TempDir checkouts
				out, err := exec.CommandContext(t.Context(), "sh", "-c", "cd "+dir+" && "+command).CombinedOutput()
				if body, readErr := os.ReadFile(filepath.Join(inside, "local.txt")); err != nil || readErr != nil || string(body) != "mine" {
					t.Errorf("%s = %v, %s: local.txt holds %q (%v), want mine", command, err, out, body, readErr)
				}
			})
		}
	}
}

// A refusal that could not read the repository's head offers no replacement
// of it: nothing would say which work it discards.
//
// witness: internal/tools/git_push_rejection.go | if remoteHead == "" { → if remoteHead == "" && remote != configuredRemote {
func TestGitPushRejection_LOHEADUNREAD_AnUnreadHeadIsNotReplaced(t *testing.T) {
	t.Parallel()
	run := func(args ...string) (string, error) {
		if args[0] == "fetch" {
			return "", errors.New("fetch failed")
		}
		return "refs/heads/main", nil
	}
	for _, remote := range []string{"https://git.example/other.git", configuredRemote} {
		if got := classifyGitPushNonFastForward(run, localGitCall, remote, "", "main").Next; len(got) != 2 {
			t.Errorf("%s offers %d ways out, want 2: %+v", remote, len(got), got)
		}
	}
}

// witness: internal/tools/git_push_rejection.go | call += " -C " + ops.ShellQuote(dir) → call += ops.ShellQuote(dir)[:0]
// witness: internal/tools/git_push_rejection.go | own = cmp.Or(meta.WorkingDirFor(host), own) → own = cmp.Or(own, meta.WorkingDirFor(host))
func TestGitPushRejection_LOGUARD_TheWaysOutRunZcpsGitInThePushedCheckout(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{Hostname: "api", CodeVolume: &topology.CodeVolume{MountPath: "/var/www/api"}}); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ host, dir, want string }{
		{"app", "/var/www", "zcp git app"},
		{"app", "/var/www/web", "zcp git app -C '/var/www/web'"},
		{"api", "/var/www/api/", "zcp git api"},
	} {
		if got := checkoutGitCall(stateDir, tt.host, tt.dir); got != tt.want {
			t.Errorf("git in %s of %s is %q, want %q", tt.dir, tt.host, got, tt.want)
		}
	}
}
