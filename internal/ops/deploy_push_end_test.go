package ops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// version is the deploy's app version at sequence 3 in status, with a build
// process once it is past its upload.
func pushEndVersion(status string) []platform.AppVersionEvent {
	v := platform.AppVersionEvent{ID: "av-3", ServiceStackID: "svc-1", Status: platform.ReadVersionStatus(status), Sequence: 3}
	if status != platform.AppVersionStatusUploading.String() {
		v.Build = &platform.BuildInfo{}
	}
	return []platform.AppVersionEvent{{ID: "av-2", ServiceStackID: "svc-1", Status: platform.AppVersionStatusActive.Status(), Sequence: 2}, v}
}

// TestPollBuild_BWPushEnd_ANonZeroPushExitBeforeTheBuildIsTheDeploysNamedFailure:
// zcli's exit is read beside the build until the build appears; a non-zero
// one while the deploy's version is still uploading ends the wait at once as
// the deploy's failure in zcli's words, not a 15 min wait on "waiting".
// witness: internal/ops/deploy_push_end.go | { return platform.ClassFailed } → { return platform.ClassUnreachable }
// witness: internal/ops/progress.go | 		} else if w := word.Load(); w != nil && w.seen && w.rc != 0 { → 		} else if w := word.Load(); w != nil && w.seen && w.rc < 0 {
func TestPollBuild_BWPushEnd_ANonZeroPushExitBeforeTheBuildIsTheDeploysNamedFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mock := platform.NewMock().WithPushes(make(chan struct{})).
			WithServiceAppVersions("svc-1", pushEndVersion(platform.AppVersionStatusUploading.String()))
		start := time.Now()
		pushEnd := func(context.Context) pushWord {
			time.Sleep(3 * time.Second)
			return parsePushEnd("ZCP_PUSH_RC=1\nDeploying service\nError: the app version build could not be started: context deadline exceeded\n")
		}
		_, err := pollBuildFollowing(t.Context(), mock, &DeployResult{TargetServiceID: "svc-1", buildFrom: 3, pushEnd: pushEnd}, nil, waitConfig{timeout: buildWait.timeout})
		var ended *PushEndedError
		if !errors.As(err, &ended) || ended.ExitCode != 1 || !strings.Contains(ended.Error(), "could not be started") {
			t.Fatalf("err = %v, want the push's exit 1 with zcli's words", err)
		}
		if waited := time.Since(start); waited > 10*time.Second {
			t.Errorf("named after %s, want at zcli's exit (3 s)", waited)
		}
	})
}

// TestDeploySSH_BWCommitPush_ReadsTheExitOfACommitsDetachedPush: a commit's
// push is detached as a working tree's is, so zcli's exit is read beside the
// build and a push that got none started ends the deploy at once.
// witness: internal/ops/deploy_ssh.go | int(uploadBudgetCap/time.Second), detachedPush(pushDir, pushArgs)) → int(uploadBudgetCap/time.Second), pushArgs)
func TestDeploySSH_BWCommitPush_ReadsTheExitOfACommitsDetachedPush(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mock := platform.NewMock().WithPushes(make(chan struct{})).
			WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "builder"}, {ID: "svc-2", Name: "app"}})
		ssh := &mockSSHDeployer{results: []sshResult{
			{output: []byte("f0115ba1234567\n")},                    // resolve
			{output: []byte(validCommitZeropsYaml)},                 // git show
			{output: []byte("/tmp/zcp-extract-1\n")},                // mktemp -d
			{output: []byte("")},                                    // extract
			{output: []byte("0123456789abcdef\nZCP:BRANCH:main\n")}, // HEAD read
			{output: []byte(zcliDeployingLine + "\n")},              // push
			{output: []byte("")},                                    // cleanup
			{output: []byte("ZCP_PUSH_RC=1\nError: the app version build could not be started\n")},
		}}
		result, err := DeploySSH(t.Context(), mock, "proj-1", ssh, testAuthInfo(), "builder", "app", "", "", "abc123")
		if err != nil {
			t.Fatal(err)
		}
		if push := ssh.calls[5].command; !strings.Contains(push, "/pid") {
			t.Errorf("push = %q, want zcli detached with its pid kept", push)
		}
		_, err = PollBuild(t.Context(), mock, result, nil)
		var ended *PushEndedError
		if !errors.As(err, &ended) || ended.ExitCode != 1 {
			t.Fatalf("err = %v, want the push's exit 1 with zcli's words", err)
		}
	})
}

// TestPollBuild_BWPushCancel_TheBuildAppearingStopsThePushWait: once Zerops
// shows the deploy's build, the wait on zcli's exit is stopped and the build
// alone is followed to its end; zcli's later word changes nothing.
// witness: internal/ops/progress.go | 			stopEnd(build.Status.String()) → 			_ = stopEnd
func TestPollBuild_BWPushCancel_TheBuildAppearingStopsThePushWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		pushes := make(chan struct{})
		mock := platform.NewMock().WithPushes(pushes).
			WithServiceAppVersions("svc-1", pushEndVersion(platform.AppVersionStatusUploading.String()))
		var stoppedAt, builtAt time.Time
		pushEnd := func(ctx context.Context) pushWord {
			select {
			case <-ctx.Done():
				stoppedAt = time.Now()
				return pushWord{}
			case <-time.After(time.Hour):
				return pushWord{seen: true, rc: 1, words: "late"}
			}
		}
		go func() {
			time.Sleep(2 * time.Second)
			mock.WithServiceAppVersions("svc-1", pushEndVersion(platform.BuildStatusBuilding.String()))
			builtAt = time.Now()
			pushes <- struct{}{}
			time.Sleep(5 * time.Minute)
			mock.WithServiceAppVersions("svc-1", pushEndVersion(platform.AppVersionStatusActive.String()))
			pushes <- struct{}{}
		}()
		build, err := pollBuildFollowing(t.Context(), mock, &DeployResult{TargetServiceID: "svc-1", buildFrom: 3, pushEnd: pushEnd}, nil, waitConfig{timeout: buildWait.timeout})
		if err != nil || build == nil || !build.Status.Is(platform.AppVersionStatusActive) {
			t.Fatalf("build %+v, err %v; want av-3 ACTIVE", build, err)
		}
		synctest.Wait()
		if stoppedAt.IsZero() || !stoppedAt.Equal(builtAt) {
			t.Errorf("push wait stopped at %v, want when the build appeared (%v)", stoppedAt, builtAt)
		}
	})
}
