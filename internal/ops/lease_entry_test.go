package ops

import "context"

// The single-result entry points the cases call: production asks for the
// LeaseChange (LeaseAcquireStart, LeaseAcquireForMate, LeaseReleaseChange,
// LeaseReleaseGroupChange), the cases mostly for the views alone.

// LeaseAcquire leases a container of the pool and puts its /var/www on the
// branch of repo (DP-6): a group acquire of the one pool (LeaseAcquireGroup),
// so a branch zcp already holds on the pool returns that lease, reused. It
// always asks for a clean, started container with no expiry
// (leaseTtlSeconds 0): an expiring lease frees the container silently and
// unreset — a clean acquire resets only a container marked dirty, which ssh
// writes never mark — so the lease ends only by an explicit release, which
// resets it. An empty repo is the pool's recorded repository
// (LeaseDeps.PoolRepository); with neither, or with a repo or branch that
// is not usable, the acquire refuses before it takes a container. A checkout
// that fails hands the container straight back.
func LeaseAcquire(ctx context.Context, d LeaseDeps, pool, repo, branch string) (LeaseView, error) {
	views, err := LeaseAcquireGroup(ctx, d, []string{pool}, repo, branch)
	if err != nil {
		return LeaseView{}, err
	}
	return views[0], nil
}

// LeaseRelease is LeaseReleaseChange's one lease.
func LeaseRelease(ctx context.Context, d LeaseDeps, alias string, force bool) (LeaseView, error) {
	change, err := LeaseReleaseChange(ctx, d, alias, LeaseReleaseBy{}, force)
	if err != nil {
		return LeaseView{}, err
	}
	return change.Leases[0], nil
}

// LeaseAcquireGroup leases one container per pool, every one on branch of one
// repository, and lists them in the pools' order. A pool zcp already holds
// the branch on keeps that lease (reused, never a second container); the rest
// are leased as LeaseAcquire leases one. Every pool, the branch and the
// repository are checked before any container is reserved; the missing
// members are reserved at once; a branch new to origin is cut for every member
// from one main commit — the base a lease of the repository recorded, else
// what the first new member's checkout cut from. If any member fails, every container this call
// reserved is handed back, the leases held before it stay, and the refusal
// says where each container went. repo empty is the pools' recorded
// repository, which every pool that records one must agree on.
func LeaseAcquireGroup(ctx context.Context, d LeaseDeps, pools []string, repo, branch string) ([]LeaseView, error) {
	change, err := LeaseAcquireGroupChange(ctx, d, pools, repo, branch)
	return change.Leases, err
}

// LeaseReleaseGroup releases every lease zcp holds of one repository and
// branch — the group's leases in that repository (DP-17) — all or none unless
// forced (docs/spec-workflows.md
// §8 DP-23). It first reads whose each container is (readLeaseOwnership,
// DP-2): a lease that is no longer zcp's is dropped as lost, never read and
// never released, and holds nothing back; one the orchestrator does not
// answer about refuses the branch unless forced, and is not released even
// then. Unless force is set it reads every lease first,
// changing nothing, and refuses the whole branch when any one holds work a
// release would lose or cannot be read, naming each lease's own state;
// nothing is released, no record dropped. Then each lease goes through the one lease's release step
// (releaseGuarded: a reset, or the container deleted when it cannot be reset,
// DP-15; a lease of a pool that is gone dropped as lost, DP-20). A lease the
// orchestrator will not release stays held and recorded and its view carries
// the failure, while the others go: the result is per lease, earliest acquired
// first, and the same call again releases what is left. repo empty is the one
// repository zcp leases the branch for.
func LeaseReleaseGroup(ctx context.Context, d LeaseDeps, repo, branch string, force bool) ([]LeaseView, error) {
	change, err := LeaseReleaseGroupChange(ctx, d, repo, branch, force, nil)
	return change.Leases, err
}
