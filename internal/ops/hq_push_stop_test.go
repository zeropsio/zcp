package ops

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/deploy_failure_signals.go | 			logRegex:   topology.HQPushStopPattern, → 			logRegex:   nil,
// witness: internal/ops/lease_sync.go | 	case onHQ && stopped: → 	case onHQ && stopped && false:
func TestHQPushStop_LPHQStopSaid_ASyncAndADeploySayWhatMakesThePushPass(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, said, why, way string }{
		{"no room", " ! [remote rejected] feat -> feat (storage_limit used_bytes=5261334938 proposed_bytes=5583457484 limit_bytes=5368709120)", "4.9 of 5 GiB", "Owner or Admin"},
		{"a file over the limit", "error: remote unpack failed: object of 120.1 MiB exceeds the 100 MiB limit\n ! [remote rejected] feat -> feat (object of 120.1 MiB exceeds the 100 MiB limit)", "120.1 MiB", "out of every commit"},
		{"too much memory", " ! [remote rejected] feat -> feat (push needs 1712.4 MiB of git box memory)", "1712.4 MiB", "a part at a time"},
		{"too large for the address", "error: RPC failed; HTTP 413 curl 22 The requested URL returned error: 413\nfatal: the remote end hung up unexpectedly", "HTTP 413", "a part at a time"},
	} {
		git := &platform.SSHExecError{Hostname: "appdev", Output: tc.said, Err: errors.New("exit status 1")}
		deploy := ClassifyDeployFailure(FailureInput{Phase: PhaseTransport, Strategy: "git-push", TransportErr: git})
		if deploy == nil || !slices.Contains(deploy.Signals, "transport:git-push-stopped") || !strings.Contains(deploy.LikelyCause, tc.why) || !strings.Contains(deploy.SuggestedAction, tc.way) {
			t.Errorf("%s: a deploy says %+v, want %q and %q", tc.name, deploy, tc.why, tc.way)
		}
		var sync *platform.PlatformError
		if err := (LeaseDeps{}).syncPushRefusal(git, "hqpool-3", "feat", true, ""); !errors.As(err, &sync) {
			t.Fatalf("%s: %v is no refusal", tc.name, err)
		}
		if sync.Code != platform.ErrPermissionDenied || !strings.Contains(sync.Message, tc.why) || !strings.Contains(sync.Suggestion, tc.way) || !strings.Contains(sync.Suggestion, LeaseSyncCall("hqpool-3")) {
			t.Errorf("%s: a sync says %+v, want %q and %q", tc.name, sync, tc.why, tc.way)
		}
	}
}
