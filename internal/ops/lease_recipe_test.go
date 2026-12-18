package ops

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/lease_group.go | 	return refuseRecipeLease(d, repo, branch) → 	return nil
func TestLeaseAcquire_LPRecipeRead_TheRecipeRepositoryIsReadNeverLeased(t *testing.T) {
	t.Parallel()
	fx := newLeaseFixture(t)
	fx.deps.SSH, fx.deps.HQGit = &leaseSSH{}, &leaseSSH{}
	fx.deps.HQAddress = func() string { return leaseHQURL }
	fx.swarm.acquired = acquiredAs(3)
	group := leaseHQURL + "/git/o1/a1/group"

	_, err := LeaseAcquire(context.Background(), fx.deps, testPoolHost, group, "status-part")
	var pe *platform.PlatformError
	if !errors.As(err, &pe) || pe.Code != platform.ErrInvalidParameter {
		t.Fatalf("acquire of the recipe repository = %v, want it refused", err)
	}
	for _, want := range []string{"describe-change", "credential.helper=!zcp hq git-credential' '" + group + "' group", "git -C group fetch -q origin", "git -C group diff origin/main...origin/status-part"} {
		if !strings.Contains(pe.Suggestion, want) {
			t.Errorf("suggestion %q lacks %q", pe.Suggestion, want)
		}
	}
	if len(fx.swarm.acquireReqs) != 0 {
		t.Errorf("acquire calls = %d, want no container reserved", len(fx.swarm.acquireReqs))
	}
	if records, err := readLeaseRecords(fx.stateDir); err != nil || len(records) != 0 {
		t.Errorf("records = %+v (%v), want none", records, err)
	}
}

// witness: internal/ops/lease_group.go | 	clean, err := validateLeaseRepo(repo) → 	clean, err := repo, error(nil)
func TestLeaseAcquire_LPRecipeEcho_ARefusalNeverEchoesACredentialOrQuery(t *testing.T) {
	t.Parallel()
	for _, repo := range []string{
		"https://mate:the-secret-token@hq.example.invalid/git/o1/a1/group.git",
		"https://hq.example.invalid/git/o1/a1/group.git?the-secret-token;touch%20x",
	} {
		t.Run(repo, func(t *testing.T) {
			t.Parallel()
			fx := newLeaseFixture(t)
			fx.deps.HQAddress = func() string { return leaseHQURL }

			_, err := LeaseAcquire(context.Background(), fx.deps, testPoolHost, repo, "status-part")
			var pe *platform.PlatformError
			if !errors.As(err, &pe) {
				t.Fatalf("acquire = %v, want it refused", err)
			}
			if strings.Contains(pe.Message+pe.Suggestion, "the-secret-token") {
				t.Errorf("refusal %q / %q echoes what repo carried", pe.Message, pe.Suggestion)
			}
			if len(fx.swarm.acquireReqs) != 0 {
				t.Errorf("acquire calls = %d, want none", len(fx.swarm.acquireReqs))
			}
		})
	}
}
