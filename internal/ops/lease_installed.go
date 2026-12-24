package ops

import (
	"context"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// A copy carries whether what follows its checkout ended well, since the zcp
// that ran it may be gone (docs/spec-workflows.md §8 DP-14).

const (
	// leaseInstalledFile holds the hash of the commit's lock files once the
	// install ended well, and nothing until then. A copy without the file is
	// one an older zcp cut.
	leaseInstalledFile = ".git/zcp-installed"
	// leaseInstallingFile is locked while an install runs, so a second one
	// waits for the one an ended zcp left running.
	leaseInstallingFile = ".git/zcp-installing"

	leaseInstalledMarker = "@@zcp-lease installed "
	leaseNotInstalled    = "not"
	leaseLocksChanged    = "changed"
)

const leaseClearInstalled = ": >" + leaseInstalledFile

// leaseLocksHash prints the hash of the lock files the checked-out commit
// holds. An edit nobody committed does not change it.
func leaseLocksHash() string {
	names := make([]string, 0, len(lockInstalls()))
	for _, name := range slices.Sorted(maps.Keys(lockInstalls())) {
		names = append(names, regexp.QuoteMeta(name))
	}
	return "zcp_tree=$(git -c core.quotePath=false ls-tree -r HEAD) && printf '%s\n' \"$zcp_tree\" | grep -E " +
		shellQuote("[/\t]("+strings.Join(names, "|")+")$") + " | git hash-object --stdin"
}

// leaseBeginInstall opens an install in the work dir.
func leaseBeginInstall() string {
	return "if [ -d .git ]; then if command -v flock >/dev/null 2>&1; then exec 9>" + leaseInstallingFile + " && flock 9; fi; " +
		leaseClearInstalled + "; fi; "
}

// leaseInstalledRead prints what keeps the copy from being installed, and
// nothing for one that is. HEAD off the branch is the agent at work, whose
// lock files are not compared.
func leaseInstalledRead(branch string) string {
	return "{ if [ -f " + leaseInstalledFile + " ]; then if [ ! -s " + leaseInstalledFile + " ]; then echo " + shellQuote(leaseInstalledMarker+leaseNotInstalled) +
		"; elif [ \"$(git symbolic-ref -q HEAD)\" = " + shellQuote("refs/heads/"+branch) + " ] && zcp_now=$(" + leaseLocksHash() + ") && " +
		"[ \"$(cat " + leaseInstalledFile + ")\" != \"$zcp_now\" ]; then echo " + shellQuote(leaseInstalledMarker+leaseLocksChanged) + "; fi\nfi; :; }"
}

func leaseInstalledCommand(workDir string) string {
	return "cd " + shellQuote(workDir) + " && [ -d .git ] && zcp_now=$(" + leaseLocksHash() + ") && printf '%s\n' \"$zcp_now\" >" + leaseInstalledFile
}

// markLeaseInstalled writes the fact. A write that fails leaves the copy not
// installed, so the next acquire does it again.
func markLeaseInstalled(ctx context.Context, ssh SSHDeployer, alias string) {
	ctx, cancel := context.WithTimeout(ctx, containerIdentityTimeout)
	defer cancel()
	_, _ = ssh.ExecSSH(ctx, alias, leaseInstalledCommand(LeaseWorkDir))
}

// checkoutUninstalled is why a held copy needs its install again, "" when it
// does not.
func checkoutUninstalled(out string) string {
	for line := range strings.SplitSeq(out, "\n") {
		if why, ok := strings.CutPrefix(strings.TrimSpace(line), leaseInstalledMarker); ok {
			return why
		}
	}
	return ""
}

func uninstalledNote(why string) string {
	if why == leaseLocksChanged {
		return "this copy's lock files changed since its dependencies were installed, so this acquire installed them and started its dev servers again"
	}
	return "the last install in this copy did not end well (it failed, or zcp stopped meanwhile), so this acquire ran it and started the dev servers again"
}

const leaseInstallingNote = "another acquire is still installing this copy's dependencies: its dev servers start when that ends, so read zerops_lease action=status before you use them"

func leaseFinishingLockPath(stateDir, repo, branch, pool string) string {
	return leaseKeyLockPath(stateDir, repo, branch, pool) + ".finishing"
}

// holdFinishing says this acquire finishes m's copy until the returned
// release, or false while another one does.
func (m *groupMember) holdFinishing(stateDir, repo, branch string) bool {
	if m.finished != nil {
		return true
	}
	release, err := lockLeaseFileWithin(leaseFinishingLockPath(stateDir, repo, branch, m.pool), 0)
	if err != nil {
		return false
	}
	m.finished = release
	return true
}

func releaseFinishing(members []*groupMember) {
	for _, m := range members {
		if m.finished != nil {
			m.finished()
			m.finished = nil
		}
	}
}
