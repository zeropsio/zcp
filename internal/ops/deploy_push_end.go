package ops

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
)

// After zcli says it is deploying it still asks Zerops for the build
// (zcli v1.1.3 src/cmd/servicePush.go:199, PutAppVersionBuildAndDeploy), a
// call that can fail, and then follows the build's process. Its exit is the
// owner's word only until Zerops shows this deploy's build: PollBuild waits for
// it beside the build (readPushEnd) and stops the wait as soon as the build
// appears, so no ssh call stays open for the build's length (BW-PUSH-END).

// pushWord is how the detached zcli ended: seen is false when its exit was
// not read (the wait stopped, the session dropped, its run directory gone).
type pushWord struct {
	seen  bool
	rc    int
	words string
}

// pushEndMark precedes zcli's exit status in pushEndCommand's output.
const pushEndMark = "ZCP_PUSH_RC="

// pushEndWords is how many of zcli's last lines a failed push names.
const pushEndWords = 30

// pushEndCommand waits for the exit of the push detached into pushDir and
// prints it after pushEndMark, then zcli's last lines when it failed. A run
// directory gone (swept, or the push stopped) ends it with no mark.
func pushEndCommand(pushDir string) string {
	q := shellQuote(pushDir)
	return fmt.Sprintf(`until [ -e %[1]s/rc ]; do [ -d %[1]s ] || exit 0; sleep 1; done; rc=$(cat %[1]s/rc); echo "%[2]s$rc"; [ "$rc" = 0 ] || tail -n %[3]d %[1]s/log`,
		q, pushEndMark, pushEndWords)
}

// readPushEnd waits on hostname for the end of the push in pushDir, until ctx
// ends.
func readPushEnd(ctx context.Context, sshDeployer SSHDeployer, hostname, pushDir string) pushWord {
	out, _ := sshDeployer.ExecSSH(ctx, hostname, pushEndCommand(pushDir))
	return parsePushEnd(string(out))
}

// parsePushEnd reads pushEndCommand's output.
func parsePushEnd(out string) pushWord {
	_, rest, found := strings.Cut(out, pushEndMark)
	if !found {
		return pushWord{}
	}
	line, words, _ := strings.Cut(rest, "\n")
	rc, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		return pushWord{}
	}
	return pushWord{seen: true, rc: rc, words: strings.TrimSpace(words)}
}

// PushEndedError is a deploy whose zcli push ended with a non-zero exit
// before Zerops showed its build: zcli's words name the failure.
type PushEndedError struct {
	ServiceID string
	ExitCode  int
	Words     string
}

// Class is a failure whatever zcli's words are: a timeout they tell is zcli's,
// not a read of Zerops the wait could make again.
func (e *PushEndedError) Class() platform.ErrorClass { return platform.ClassFailed }

func (e *PushEndedError) Error() string {
	words := e.Words
	if words == "" {
		words = "(zcli printed nothing)"
	}
	return fmt.Sprintf("zcli push ended with exit %d before Zerops showed a build of service %s; zcli said:\n%s", e.ExitCode, e.ServiceID, words)
}
