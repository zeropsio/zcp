package ops

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/pool_account_limit.go | if !atMaximum || !u.listed || u.max <= 0 || u.held >= u.max { → if true {
// witness: internal/ops/pool_account_limit.go | func (l accountLimit) unverified() bool { return l.verified != nil && !*l.verified } → func (l accountLimit) unverified() bool { return false }
func TestLease_LPAccountLimit_APoolHeldBelowItsMaximumNamesTheAccount(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		held     int64
		verified *bool
		mate     bool
		want     []string
		banned   []string
	}{
		{name: "an unverified account names the top-up", held: 3, verified: accountVerified(false),
			want:   []string{"not verified yet", "allows 3 containers per service until a top-up", "maximum is 10", "A top-up verifies"},
			banned: []string{"zerops_scale", "raise the pool's maxContainers ("}},
		{name: "a verified account names the account's limit", held: 3, verified: accountVerified(true),
			want: []string{"at 3 containers though its maximum is 10", "the Zerops account's own limit", "on request"}, banned: []string{"not verified"}},
		{name: "an unread verification names the account's limit", held: 3,
			want: []string{"at 3 containers though its maximum is 10", "the Zerops account's own limit"}, banned: []string{"not verified"}},
		{name: "in a Mate the person's words say it too", held: 3, verified: accountVerified(false), mate: true,
			want: []string{"not verified yet", "allows 3 containers per service until a top-up"}},
		{name: "a pool at its own maximum names no account limit", held: 10, verified: accountVerified(false),
			banned: []string{"not verified", "account"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fx := newLeaseFixture(t)
			mock := fx.deps.Client.(*platform.Mock)
			mock.WithProject(&platform.Project{ID: "p1", Name: "proj", ClientID: "org1"})
			if tt.verified != nil {
				mock.WithAccountVerified("org1", *tt.verified)
			}
			fx.deps.MateEnabled, fx.deps.Env = tt.mate, mateLiveEnv
			fx.deps.HQAddress = func() string { return "https://hq.example.test" }
			fx.swarm.containers = reservedRange(tt.held)
			fx.swarm.limits = platform.SwarmPool{MaximumContainerCount: 10}
			fx.swarm.acquireErr = allReserved(causeAtMaximum)

			_, err := LeaseAcquire(context.Background(), fx.deps, testPoolHost, testRepo, "feature")
			var pe *platform.PlatformError
			if !errors.As(err, &pe) {
				t.Fatalf("err = %v, want a *PlatformError", err)
			}
			said := pe.Message + " " + pe.Suggestion
			for _, want := range tt.want {
				if !strings.Contains(said, want) {
					t.Errorf("refusal lacks %q:\n%s", want, said)
				}
			}
			for _, banned := range tt.banned {
				if strings.Contains(said, banned) {
					t.Errorf("refusal carries %q:\n%s", banned, said)
				}
			}
		})
	}
}

func accountVerified(v bool) *bool { return &v }
