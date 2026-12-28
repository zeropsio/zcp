// Tests for: ops/lease_installed.go — whether a copy's install ended well, as
// the copy itself says it (docs/spec-workflows.md §8 DP-14).
package ops

import (
	"cmp"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/state/leases"
	"github.com/zeropsio/zcp/internal/testexec"
)

// heldCopySays makes a held copy answer that it is not installed for why (""
// for an installed one), and its install end with failed. held is what its
// checkout holds, a lock file when nothing is said.
func heldCopySays(gf *groupFixture, why string, failed error, held ...string) {
	holds := strings.Join(held, "")
	container := acquireContainer("", "", failed, "@@zcp-devsup check 2\n@@zcp-devsup started 0\n")
	gf.ssh.setHandler(func(host, command string) ([]byte, error) {
		switch {
		case strings.Contains(command, leaseResumedMarker):
			answer := leaseResumedMarker + "\n"
			if why != "" {
				answer += leaseInstalledMarker + why + "\n"
			}
			return []byte(answer), nil
		case strings.Contains(command, "fetch -q --prune origin"):
			return []byte("@@zcp-lease base " + groupBase + "\n"), nil
		case strings.Contains(command, "@@zcp-devsup declaration"):
			return []byte(cmp.Or(holds, checkoutHolding("npm", "package-lock.json", "", ""))), nil
		}
		return container(host, command)
	})
}

// witness: internal/ops/lease_group.go | if got.uninstalled != "" { → if got.uninstalled == "none" {
// witness: internal/ops/lease_group.go | d.NewApp || m.uninstalled == leaseNotInstalled → d.NewApp
func TestLeaseAcquire_LPDepsAgain_InstallsAHeldCopyWhoseInstallDidNotEndWell(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		why, note, holds  string
		failed            error
		installs, settled bool
	}{
		"zcp ended in the middle of it": {why: leaseNotInstalled, note: "did not end well", installs: true, settled: true},
		"it fails again":                {why: leaseNotInstalled, note: "failed", failed: sshFailure("npm ERR!", exitError(t, 1)), installs: true},
		"the lock files changed since":  {why: leaseLocksChanged, note: "lock files changed", installs: true, settled: true},
		"a new app without a lock file": {why: leaseNotInstalled, note: "did not end well", installs: true, settled: true, holds: "manifest package.json\n" + checkoutHolding("npm", "", "", "")},
		"it ended well":                 {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gf := newGroupFixture(t)
			first, err := LeaseAcquire(context.Background(), gf.deps, groupHQPool, testRepo, "feat")
			if err != nil {
				t.Fatal(err)
			}
			gf.ssh.reset()
			heldCopySays(gf, tt.why, tt.failed, tt.holds)
			again, err := LeaseAcquire(context.Background(), gf.deps, groupHQPool, testRepo, "feat")
			if err != nil {
				t.Fatal(err)
			}
			if again.Alias != first.Alias || !again.Reused || again.AcquiredAt != first.AcquiredAt || gf.hq.acquireCount() != 1 {
				t.Errorf("acquired %+v, want the held %s", again, first.Alias)
			}
			cmds := gf.ssh.commands()
			install, servers := commandIndex(cmds, "npm install"), commandIndex(cmds, "zcp-devsup run")
			if tt.installs != (install >= 0 && servers > install) || tt.installs != (again.Prepare != nil) {
				t.Errorf("install at %d, servers at %d, report %+v; want installed %v", install, servers, again.Prepare, tt.installs)
			}
			if settled := slices.Contains(cmds, leaseInstalledCommand(LeaseWorkDir)); settled != tt.settled {
				t.Errorf("the copy says it is installed: %v, want %v", settled, tt.settled)
			}
			if !strings.Contains(again.Note, tt.note) || (tt.note == "" && again.Note != "") {
				t.Errorf("note = %q, want %q", again.Note, tt.note)
			}
		})
	}
}

// witness: internal/ops/lease_group.go | m.reserved && m.uninstalled == "" → m.reserved
func TestLeaseAcquire_LPDepsKept_ARefusedSiblingLeavesTheHeldCopyHeld(t *testing.T) {
	t.Parallel()
	gf := newGroupFixture(t)
	first, err := LeaseAcquire(context.Background(), gf.deps, groupHQPool, testRepo, "feat")
	if err != nil {
		t.Fatal(err)
	}
	heldCopySays(gf, leaseNotInstalled, nil)
	copySays := gf.ssh.fn
	gf.ssh.setHandler(func(host, command string) ([]byte, error) {
		if host != first.Alias && strings.Contains(command, "fetch -q --prune origin") {
			return nil, errors.New("no route to host")
		}
		return copySays(host, command)
	})
	_, err = LeaseAcquireGroup(context.Background(), gf.deps, []string{groupHQPool, groupWebPool}, testRepo, "feat")
	if err == nil || !strings.Contains(err.Error(), first.Alias+" was held for this branch before this call and stays held") {
		t.Errorf("refusal = %v, want it to say %s stays held", err, first.Alias)
	}
	if _, held := gf.records(t)[first.Alias]; !held || len(gf.hq.releaseLog()) != 0 {
		t.Errorf("the held copy went back: records %v, releases %v", gf.records(t), gf.hq.releaseLog())
	}
}

// witness: internal/ops/lease_checkout.go | leaseClearInstalled, → ":",
func TestLeaseInstalled_LPDepsFact_TheCopySaysWhetherItsInstallEndedWell(t *testing.T) {
	t.Parallel()
	origin, dir := t.TempDir(), t.TempDir()
	lock := func(repo, content string) {
		t.Helper()
		if err := testexec.WriteFile(filepath.Join(repo, "package-lock.json"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(repo string) {
		t.Helper()
		gitIn(t, repo, "add", "-A")
		gitIn(t, repo, "commit", "-qm", "lock")
	}
	gitIn(t, origin, "init", "-q", "-b", "main")
	lock(origin, "1")
	commit(origin)
	run := func(command string) string {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), "sh", "-c", command)
		cmd.Env = append(cmd.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", command, err, out)
		}
		return string(out)
	}
	says := func(when, want string) {
		t.Helper()
		out := run(leaseResumeCommandFrom(dir, origin, "feat", "", "", "", "", leases.Record{}, false))
		if !strings.Contains(out, leaseResumedMarker) || checkoutUninstalled(out) != want {
			t.Errorf("%s: the copy answers %q, want %q", when, out, want)
		}
	}
	ended := func() { t.Helper(); run(leaseInstalledCommand(dir)) }

	run(leaseCheckoutCommand(dir, origin, "feat", "", ""))
	says("the branch is cut and nothing installed", leaseNotInstalled)
	ended()
	says("the install ended well", "")
	run(leasePrepareCommand(dir, "true"))
	says("another install began", leaseNotInstalled)
	ended()
	lock(dir, "2")
	says("the lock file is edited", "")
	commit(dir)
	says("the lock file is committed", leaseLocksChanged)
	gitIn(t, dir, "checkout", "-q", "--detach")
	says("HEAD left the branch", "")
	gitIn(t, dir, "checkout", "-q", "feat")
	ended()
	says("the new lock file is installed", "")
	run("rm " + shellQuote(filepath.Join(dir, leaseInstalledFile)))
	says("an older zcp cut the copy", "")
	if out := run(leaseUnsavedFilesCommandIn(dir)); out != "" {
		t.Errorf("unsaved work = %q, want none", out)
	}
}

func leaseUnsavedFilesCommandIn(dir string) string {
	return strings.ReplaceAll(leaseUnsavedFilesCommand(), shellQuote(LeaseWorkDir), shellQuote(dir))
}
