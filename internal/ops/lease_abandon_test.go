// Tests for: ops/lease_checkout.go abandonLease — a checkout that fails hands
// the container back, and the refusal's message and suggestion say the same,
// true thing about where the container went: released, deleted (it could not
// be reset), gone already, or still reserved (docs/spec-workflows.md §8 DP-6,
// DP-15).
package ops

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

func TestAbandonLease_MessageAndSuggestionSayWhereTheContainerWent(t *testing.T) {
	t.Parallel()
	busy := &platform.SwarmError{Status: http.StatusConflict, Code: "containerAction", Message: "container is busy", Reason: "container-busy", Retryable: true}
	tests := []struct {
		name       string
		releaseErr error
		deleteErr  error
		wantKept   bool     // the record survives: the container stays reserved
		wantMsg    []string // in the message
		wantSug    []string // in the suggestion
		bannedBoth []string // in neither
	}{
		{
			name:    "released",
			wantMsg: []string{"released with a reset"}, wantSug: []string{"acquire again"},
			bannedBoth: []string{"stays reserved", "deleted", "force=true"},
		},
		{
			name:       "could not be reset: deleted",
			releaseErr: noPrimarySnapshot(),
			wantMsg:    []string{"could not be reset", "deleted"}, wantSug: []string{"acquire again", "minContainers", "warm container"},
			bannedBoth: []string{"stays reserved", "released with a reset", "force=true", "pre-warm"},
		},
		{
			name:       "the orchestrator no longer held it",
			releaseErr: &platform.SwarmError{Status: http.StatusConflict, Code: "containerAction", Message: "unknown lease", Reason: "unknown-lease"},
			wantMsg:    []string{"no longer held"}, wantSug: []string{"acquire again"},
			bannedBoth: []string{"stays reserved", "released with a reset", "deleted", "force=true"},
		},
		{
			name:       "the release is refused: still reserved",
			releaseErr: busy, wantKept: true,
			wantMsg: []string{"stays reserved"}, wantSug: []string{"zerops_lease action=release lease=devpool-3 branch=feature"},
			bannedBoth: []string{"was released", "released with a reset", "deleted", "dropped", "force=true"},
		},
		{
			name:       "could not be reset and the delete is refused: still reserved",
			releaseErr: noPrimarySnapshot(), deleteErr: busy, wantKept: true,
			wantMsg: []string{"stays reserved", "could not be reset"}, wantSug: []string{"zerops_lease action=release lease=devpool-3 branch=feature"},
			bannedBoth: []string{"was released", "released with a reset", "dropped", "force=true"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fx := newLeaseFixture(t)
			fx.swarm.acquired = acquiredAs(3)
			fx.swarm.releaseErr, fx.swarm.deleteErr = tt.releaseErr, tt.deleteErr
			out := "fatal: repository 'https://github.com/acme/app/' not found"
			fx.deps.SSH = &leaseSSH{fn: func(string, string) ([]byte, error) {
				return []byte(out), sshFailure(out, exitError(t, 128))
			}}

			_, err := LeaseAcquire(context.Background(), fx.deps, testPoolHost, testRepo, "feature")

			var pe *platform.PlatformError
			if !errors.As(err, &pe) {
				t.Fatalf("err = %v, want the checkout's refusal", err)
			}
			for _, want := range tt.wantMsg {
				if !strings.Contains(pe.Message, want) {
					t.Errorf("message %q lacks %q", pe.Message, want)
				}
			}
			for _, want := range tt.wantSug {
				if !strings.Contains(pe.Suggestion, want) {
					t.Errorf("suggestion %q lacks %q", pe.Suggestion, want)
				}
			}
			for _, banned := range tt.bannedBoth {
				if strings.Contains(pe.Message, banned) || strings.Contains(pe.Suggestion, banned) {
					t.Errorf("message %q / suggestion %q say %q, which is not what happened", pe.Message, pe.Suggestion, banned)
				}
			}
			if strings.Contains(pe.Message+pe.Suggestion, testLease) {
				t.Errorf("the refusal leaks the lease")
			}
			_, recErr := os.Stat(filepath.Join(fx.stateDir, "leases", "devpool-3.json"))
			if tt.wantKept != (recErr == nil) {
				t.Errorf("record kept = %v, want %v", recErr == nil, tt.wantKept)
			}
		})
	}
}

// LP-HANDEDBACK: a checkout that fails and hands its container back, but
// cannot save the lease's end, never advises a forced release: another
// conversation may hold the alias by then.
// witness: internal/ops/lease_checkout.go | case errors.As(err, &stays): → case false:
func TestAbandonLease_LPHandedBack_AnUnsavedEndNeedsNoForce(t *testing.T) {
	t.Parallel()
	fx := newLeaseFixture(t)
	fx.swarm.acquired = acquiredAs(3)
	out := "fatal: repository 'https://github.com/acme/app/' not found"
	fx.deps.SSH = &leaseSSH{fn: func(string, string) ([]byte, error) {
		// A file at the folder's name refuses every write into it.
		if err := os.WriteFile(endedLeaseDir(fx.stateDir), nil, 0o600); err != nil {
			t.Error(err)
		}
		return []byte(out), sshFailure(out, exitError(t, 128))
	}}

	_, err := LeaseAcquire(context.Background(), fx.deps, testPoolHost, testRepo, "feature")

	var pe *platform.PlatformError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want the checkout's refusal", err)
	}
	said := pe.Message + " / " + pe.Suggestion
	if strings.Contains(said, "force=true") || strings.Contains(said, "stays reserved") {
		t.Errorf("the refusal %q speaks of a container still held", said)
	}
	if want := "zerops_lease action=release lease=devpool-3 branch=feature"; !strings.Contains(pe.Suggestion, want) {
		t.Errorf("suggestion %q lacks %q", pe.Suggestion, want)
	}
	rec, held, err := readLeaseRecord(fx.stateDir, "devpool-3")
	if !held || err != nil {
		t.Errorf("record held = %v (%v), want it kept", held, err)
	}

	rec.HolderID = "writer-id"
	for name, failure := range map[string]error{"its record stays": &recordStaysError{rec: rec, state: LeaseStateReleased, err: err}, "still held": errors.New("refused")} {
		if _, next := handBackOutcome(rec, LeaseView{}, failure); !strings.Contains(next, mateLeaseReleaseCall) || strings.Contains(next, "force=true") {
			t.Errorf("a Mate's lease, %s: %q, want the Mate's own release call", name, next)
		}
	}
}

// LP-UNFORCEDNEXT: the release a failed checkout advises loses no work its
// container took on since: a later acquire of the branch got the container
// back and somebody edited in it before the call came.
// witness: internal/ops/lease_checkout.go | "Release it before acquiring again: " + rec.releaseCall() → "Release it before acquiring again: " + rec.releaseCall() + " force=true"
func TestLeaseAdvice_LPUnforcedNext_TheAdvisedReleaseLosesNoLaterWork(t *testing.T) {
	t.Parallel()
	fx := newLeaseFixture(t)
	fx.swarm.acquired = acquiredAs(3)
	fx.swarm.releaseErr = &platform.SwarmError{Status: http.StatusConflict, Code: "containerAction", Message: "container is busy", Reason: "container-busy", Retryable: true}
	out := "fatal: repository not found"
	ssh := &leaseSSH{fn: func(string, string) ([]byte, error) { return []byte(out), sshFailure(out, exitError(t, 128)) }}
	fx.deps.SSH = ssh
	_, err := LeaseAcquire(t.Context(), fx.deps, testPoolHost, testRepo, "feature")
	var pe *platform.PlatformError
	if !errors.As(err, &pe) || !strings.Contains(pe.Suggestion, "lease=devpool-3 branch=feature") || strings.Contains(pe.Suggestion, "force=true") {
		t.Fatalf("err = %v, want the refusal naming the release", err)
	}

	fx.swarm.releaseErr = nil
	ssh.setHandler(func(_, command string) ([]byte, error) {
		if strings.Contains(command, "status --porcelain") {
			return []byte(" M app.go\n"), nil
		}
		if strings.Contains(command, "rev-list --count") {
			return []byte("0\n"), nil
		}
		return nil, nil
	})
	before := len(fx.swarm.releases)
	change, err := LeaseReleaseChange(t.Context(), fx.deps, "devpool-3", LeaseReleaseBy{Branch: "feature"}, LeaseDiscard{})
	if err == nil || !strings.Contains(err.Error(), "app.go") || len(fx.swarm.releases) != before {
		t.Errorf("the advised release = %+v, %v with releases %+v; want it refused naming app.go, the container kept", change.Leases, err, fx.swarm.releases)
	}
}
