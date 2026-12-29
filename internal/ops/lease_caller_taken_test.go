package ops

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// witness: internal/ops/lease.go | 		return LeaseChange{}, nil, ErrCallerCopyTaken → 		return LeaseChange{}, nil, reparkAfterRefusal(ctx, d, rec, wake, ErrCallerCopyTaken)
// witness: internal/ops/lease_group.go | reparkMembers(ctx, d, slices.DeleteFunc(slices.Clone(members), taken), ErrCallerCopyTaken) → reparkMembers(ctx, d, members, ErrCallerCopyTaken)
func TestLeaseRelease_LPTakenRuns_ACopyTheAgentTookOverIsNeverStoppedAgain(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		release func(gf *groupFixture, acquiredAt string) error
	}{
		{name: "a release of the caller's copy", release: func(gf *groupFixture, acquiredAt string) error {
			_, err := LeaseReleaseCaller(context.Background(), gf.deps, "webpool-7", acquiredAt)
			return err
		}},
		{name: "a release of the branch", release: func(gf *groupFixture, _ string) error {
			_, err := LeaseReleaseGroup(context.Background(), gf.deps, "", "feat", false)
			return err
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gf := newGroupFixture(t)
			gf.heldGroup(t)
			// webpool-7 is zcp's copy for a caller, parked.
			rec := gf.records(t)["webpool-7"]
			rec.Caller = true
			if _, err := rewriteLeaseRecord(gf.stateDir, rec); err != nil {
				t.Fatal(err)
			}
			if _, err := LeasePark(context.Background(), gf.deps, "webpool-7"); err != nil {
				t.Fatalf("park webpool-7: %v", err)
			}
			// The release starts it to read it; while it reads, the agent
			// takes the running copy over.
			var takeover sync.Once
			gf.ssh.setHandler(func(host, command string) ([]byte, error) {
				switch {
				case strings.Contains(command, "status --porcelain"):
					if host == "webpool-7" {
						takeover.Do(func() {
							taken, err := loadLeaseRecord(gf.stateDir, "webpool-7")
							if err != nil {
								t.Error(err)
								return
							}
							taken.Caller, taken.TakenOverAt = false, time.Now().UTC().Format(time.RFC3339Nano)
							if _, err := rewriteLeaseRecord(gf.stateDir, taken); err != nil {
								t.Error(err)
							}
						})
					}
					return nil, nil
				case strings.Contains(command, "rev-list --count"):
					return []byte("0\n"), nil
				}
				return nil, nil
			})

			if err := tt.release(gf, rec.AcquiredAt); !errors.Is(err, ErrCallerCopyTaken) {
				t.Fatalf("the release = %v, want it refused: the copy is the agent's now", err)
			}
			if powers, want := gf.web.powerLog(), []string{"STOPPED c-webpool-7", "ACTIVE c-webpool-7"}; !slices.Equal(powers, want) {
				t.Errorf("webpool stops and starts = %v, want %v (park, start for the read, never stopped again)", powers, want)
			}
		})
	}
}
