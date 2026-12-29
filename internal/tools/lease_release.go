package tools

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/update"
	"github.com/zeropsio/zcp/internal/workflow"
)

// LeaseDepsFor is what zerops_lease runs its operations on in the container
// rt describes, and so what every release beside the tool runs on — the
// terminal-change pass (DP-34) and `zcp lease release` (DP-35): the lease operations over
// client and swarm, a lease's ssh alias and mount through mounter (nil: no
// host side), git in its container through ssh, each pool's warm container
// (DP-27), the HQ a repository is recognised on, and — inside a Mate — git
// against that HQ relayed (DP-16), a warm clone of a repository there held by
// a zcp process of its own (DP-32).
func LeaseDepsFor(client platform.Client, projectID, stateDir string, swarm ops.SwarmFactory, mounter ops.Mounter, ssh ops.SSHDeployer, rt runtime.Info) ops.LeaseDeps {
	deps := leaseDeps(client, projectID, stateDir, swarm, mounter, ssh)
	deps.HoldWarmClone = startHeldWarmClone
	return leaseDepsIn(deps, rt)
}

// leaseDepsIn is deps in the container rt describes: the HQ a repository is
// recognised on and, inside a Mate, zcp's git against it in a leased
// container run relayed (DP-12, DP-16).
func leaseDepsIn(deps ops.LeaseDeps, rt runtime.Info) ops.LeaseDeps {
	deps.MateEnabled = rt.MateEnabled
	if rt.InContainer && update.IsRelease(rt.ZCPVersion) {
		deps.ZCPRelease = rt.ZCPVersion
	}
	// The HQ a repository is recognised on is the one the container rt
	// presents itself to, read at each acquire, as the wiring reads it for a
	// dev service.
	deps.HQAddress = func() string { return hqAddress(rt) }
	if rt.MateEnabled {
		if deps.StartSource.State == nil {
			deps.StartSource = ops.LeaseStartSource{
				State: func() hq.MateRead { return hqIdentity(rt).ReadMate(hq.MatePartStartCandidates, hq.MatePartChanges) },
				Ref: func(ctx context.Context, remote, ref string) (string, error) {
					return ops.ReadLeaseStartRef(ctx, hqIdentity(rt), remote, ref)
				},
			}
		}
		// Inside a Mate zcp answers a lease's git against HQ with the Mate's
		// project key over the session, as it answers a wired dev service's;
		// the pool stores no HQ credential. An ssh that runs no relayed
		// session leaves that git unanswered, and its checkout says so.
		if relayed, err := hqRelayed(deps.SSH, httpc.Within(hqCallTimeout), rt); err == nil {
			deps.HQGit = relayed
		}
		if rt.InContainer && deps.SettleEnded == nil {
			deps.SettleEnded = acquireSettlement(deps, rt)
		}
		if deps.ConversationsSilent == nil {
			own, _ := os.LookupEnv(servingFileEnv)
			deps.ConversationsSilent = conversationsSilent(deps.StateDir, own)
		}
		if deps.GitRelay == nil {
			deps.GitRelay = originRelay(rt, deps.Client, deps.StateDir)
		}
		if deps.PoolMain.Head == nil {
			deps.PoolMain = poolMainOf(rt)
		}
	}
	return deps
}

// originRelay reads a branch's ref on the origin of a copy in a Mate. HQ is
// the origin of a copy recorded there, so HQ itself is asked, with one git and
// the Mate's key: through the copy (ops.ZcpGitRelay) each read is a zcp
// process, the pool's lease check, a wake and an ssh session, which a turn's
// where waited for and lost. Any other read or copy goes through the copy.
func originRelay(rt runtime.Info, client platform.Client, stateDir string) ops.GitRelay {
	return func(ctx context.Context, alias string, args ...string) ([]byte, error) {
		if len(args) != 3 || args[0] != "ls-remote" || args[1] != "origin" {
			return ops.ZcpGitRelay(ctx, alias, args...)
		}
		placed := copyRepository(stateDir, alias)
		if placed == nil {
			return ops.ZcpGitRelay(ctx, alias, args...)
		}
		id := hqIdentity(rt)
		if id.OrgID == "" && client != nil {
			// A command's container does not say its organisation; its key does.
			orgID, err := client.OrgID(ctx)
			if err != nil {
				return nil, fmt.Errorf("read the project's organization: %w", err)
			}
			id.OrgID = orgID
		}
		remote, err := hq.RepoURLAt(id.Origin, id.OrgID, placed.AppID, placed.Repo)
		if err != nil {
			return nil, err
		}
		head, err := ops.ReadLeaseStartRef(ctx, id, remote, args[2])
		if err != nil || head == "" {
			return nil, err
		}
		return []byte(head + "\t" + args[2] + "\n"), nil
	}
}

// copyRepository is the repository in HQ that zcp's record of the copy host,
// a lease or a pair's dev service, names; nil for none.
func copyRepository(stateDir, host string) *hq.RepoRef {
	if lease, ok := leaseOf(stateDir, host); ok {
		return lease.HQ
	}
	meta, err := workflow.FindServiceMeta(stateDir, host)
	if err != nil || meta == nil || meta.HQ == nil {
		return nil
	}
	return &hq.RepoRef{AppID: meta.HQ.AppID, Repo: meta.HQ.Repo}
}

// poolMainOf is main as the Mate's HQ in rt holds it, which an acquire
// compares a pool's variables with (DP-45): main's head, the zerops file at
// it, and the source a pool's rebuild builds from.
func poolMainOf(rt runtime.Info) ops.PoolMain {
	doer := httpc.Within(hqCallTimeout)
	return ops.PoolMain{
		Head: func(ctx context.Context, repoURL string) (string, error) {
			return ops.ReadLeaseStartRef(ctx, hqIdentity(rt), repoURL, "refs/heads/"+hqBase)
		},
		ZeropsYaml: func(ctx context.Context, app, repo, commit string) (string, error) {
			hqc, err := hq.Open(doer, hqIdentity(rt))
			if err != nil {
				return "", err
			}
			scratch, err := hqc.OpenScratch(ctx, app, repo)
			if err != nil {
				return "", err
			}
			defer scratch.Close()
			if err := scratch.FetchCommits(ctx, commit); err != nil {
				return "", fmt.Errorf("fetch %s from HQ: %w", commit, err)
			}
			held, err := readSetupFiles(ctx, scratch, commit)
			return held.zeropsYaml, err
		},
		Source: ops.NewHQDeploySource(doer, hqIdentity(rt)),
	}
}

// ReleaseLeaseBranch is the tool's release of a branch, unforced: every lease
// zcp holds of branch of repo (repo empty: the one repository zcp leases the
// branch for), all or none, refused while any holds work a release would lose
// (ops.LeaseUnsavedError) — the path the tool and `zcp lease release` share.
func ReleaseLeaseBranch(ctx context.Context, deps ops.LeaseDeps, repo, branch string) (ops.LeaseChange, error) {
	return releaseLeaseBranch(ctx, deps, repo, branch, ops.LeaseDiscard{}, nil)
}

// releaseLeaseBranch is zerops_lease action=release branch=<branch>: the
// group's release (ops.LeaseReleaseGroupChange), git's stderr from an ssh
// failure put into the refusal (withLeaseSSHStderr), a refusal for unsaved
// work kept as it is so its typed reader still finds it.
func releaseLeaseBranch(ctx context.Context, deps ops.LeaseDeps, repo, branch string, discard ops.LeaseDiscard, takenAt func(alias string) string) (ops.LeaseChange, error) {
	change, err := ops.LeaseReleaseGroupChange(ctx, deps, repo, branch, discard, takenAt)
	return change, leaseBranchReleaseError(err)
}

func leaseBranchReleaseError(err error) error {
	var unsaved *ops.LeaseUnsavedError
	if err != nil && !errors.As(err, &unsaved) {
		return withLeaseSSHStderr(err)
	}
	return err
}
