package ops

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/state/leases"
)

// DefaultLeaseAliasFile is the ssh config zcp keeps the lease aliases in.
// Ubuntu's /etc/ssh/ssh_config includes ssh_config.d/*.conf, so every ssh and
// sshfs of the zerops user resolves them whatever its HOME.
const DefaultLeaseAliasFile = "/etc/ssh/ssh_config.d/zcp-leases.conf"

// leaseAliasFileHeader opens the managed file; a file with no leases is just
// this comment, which is a valid ssh config.
const leaseAliasFileHeader = "# Managed by zcp: dev-pool lease aliases, rewritten from .zcp/state/leases. Do not edit.\n"

// CommandRunner runs one command by argv (never through a shell).
type CommandRunner func(ctx context.Context, name string, args ...string) error

// LeaseHost is the host side of a lease: the ssh alias file and the sshfs
// mount. The zero value does neither (zcp outside a container, where there is
// no sshfs and no sudo), which leaves a lease held but unaliased and unmounted.
type LeaseHost struct {
	// Mounter mounts and checks /var/www/<alias>; nil means no mounts.
	Mounter Mounter
	// Run runs the sudo calls that install the alias file; nil means no alias
	// file.
	Run CommandRunner
	// AliasFile overrides DefaultLeaseAliasFile (tests).
	AliasFile string
	// CodeBase overrides mountBase as the directory of the start's checkouts
	// (tests).
	CodeBase string
}

// StartCheckoutSuffix ends the name of a start's checkout beside the mounts.
// An acquire puts a link to its lease in the checkout's place.
const StartCheckoutSuffix = "-code"

// dropStartLinks removes the start's links to the lease at alias, whose name
// the pool gives to its next lease, of any branch.
func (h LeaseHost) dropStartLinks(alias string) {
	if h.Mounter == nil {
		return
	}
	base := cmp.Or(h.CodeBase, mountBase)
	links, _ := filepath.Glob(filepath.Join(base, "*"+StartCheckoutSuffix))
	for _, link := range links {
		if to, err := os.Readlink(link); err == nil && to == filepath.Join(base, alias) {
			_ = os.Remove(link)
		}
	}
}

// NewLeaseHost is the host side inside a container: sudo through argv, and the
// given mounter.
func NewLeaseHost(m Mounter) LeaseHost {
	return LeaseHost{Mounter: m, Run: platform.RunCommand}
}

func (h LeaseHost) aliasFile() string {
	if h.AliasFile != "" {
		return h.AliasFile
	}
	return DefaultLeaseAliasFile
}

// renderLeaseAliases renders one stanza per record, sorted by alias. The file
// is read by every ssh on the host, so every alias and hostname is checked against the
// strict shapes first and one bad record refuses the whole render: nothing is
// returned for a partial set. The error never echoes the offending hostname.
func renderLeaseAliases(records []leases.Record) (string, error) {
	sorted := slices.Clone(records)
	slices.SortFunc(sorted, func(a, b leases.Record) int { return strings.Compare(a.Alias(), b.Alias()) })
	var b strings.Builder
	b.WriteString(leaseAliasFileHeader)
	for _, r := range sorted {
		if platform.ValidateLeaseAlias(r.Alias()) != nil {
			return "", fmt.Errorf("lease alias %q is not <pool>-<number>", r.Alias())
		}
		if platform.ValidateContainerHostname(r.ContainerHostname) != nil {
			return "", fmt.Errorf("lease %s: its container hostname is not node-id-<n>.runtime.<pool>.zerops", r.Alias())
		}
		b.WriteString("\nHost " + r.Alias() + "\n")
		b.WriteString("    HostName " + r.ContainerHostname + "\n")
		// The options of zcp's own ssh config template. %i keys the control
		// socket by local uid, as a socket belongs to whoever opened it.
		b.WriteString("    User zerops\n")
		b.WriteString("    StrictHostKeyChecking no\n")
		b.WriteString("    UserKnownHostsFile /dev/null\n")
		b.WriteString("    LogLevel ERROR\n")
		// A bounded dial per address, as zcp's own ssh (sshArgs): a new
		// container's reused IPv6 address stays unreachable for up to ~2 min
		// (stale neighbour entry, live 2026-11-16), and sshfs must fall back to
		// IPv4 within its 30 s mount wait.
		b.WriteString("    ConnectTimeout 5\n")
		b.WriteString("    ControlMaster auto\n")
		b.WriteString("    ControlPath /tmp/ssh-mux-%i-%r@%h:%p\n")
		b.WriteString("    ControlPersist 600\n")
	}
	return b.String(), nil
}

// leaseAliasStagingSuffix names the file the alias file is installed to before
// it is renamed into place: `install` creates its target before it sets the
// mode, so a file ssh reads must never be its target, and <dest>.new is not
// matched by ssh's ssh_config.d/*.conf include.
const leaseAliasStagingSuffix = ".new"

// InstallLeaseAliases renders the alias file from the lease records in
// stateDir and installs it at dest with argv sudo calls: `sudo -n install` to
// a staging file beside dest, then `sudo -n mv -f` over dest, a rename within
// one directory, so a reader (any ssh, through its include) sees the old file
// or the new one, never one still being made. The content is written to a
// private file in the lease directory first (sudo is handed paths, never
// content), and only after every stanza passed both validators. The file
// belongs to the user zcp runs as: ssh takes an included file only from root
// or its own user, and in an agent's sandbox (a user namespace, as Codex's)
// root's files show another owner. With no
// records the file is the bare header, which removes every alias.
func InstallLeaseAliases(ctx context.Context, run CommandRunner, stateDir, dest string) error {
	if run == nil {
		return errors.New("no command runner")
	}
	// The records are read under the lock, so the install that lands last
	// rendered every record written before it.
	unlock, err := acquireLeaseAliasLock(ctx, stateDir)
	if err != nil {
		return err
	}
	defer unlock()
	records, err := readLeaseRecords(stateDir)
	if err != nil {
		return err
	}
	content, err := renderLeaseAliases(records)
	if err != nil {
		return fmt.Errorf("render lease aliases: %w", err)
	}
	dir := leaseDir(stateDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".aliases-*.conf")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	defer os.Remove(tmp.Name()) // best effort: sudo copied it already
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %s: %w", tmp.Name(), err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmp.Name(), err)
	}
	staging := dest + leaseAliasStagingSuffix
	owner := strconv.Itoa(os.Getuid())
	if err := run(ctx, "sudo", "-n", "install", "-m", "0644", "-o", owner, "-g", "root", tmp.Name(), staging); err != nil {
		return fmt.Errorf("install %s: %w", staging, err)
	}
	if err := run(ctx, "sudo", "-n", "mv", "-f", staging, dest); err != nil {
		_ = run(ctx, "sudo", "-n", "rm", "-f", staging) // best effort: the include never reads it
		return fmt.Errorf("move %s over %s (it is unchanged): %w", staging, dest, err)
	}
	return nil
}

// LeaseMounts lists, sorted, the aliases of the lease records in stateDir
// that `zcp init` remounts after a redeploy once the orchestrator vouches for
// each: one it lists stopped is parked and left unmounted, since a mount of a
// stopped container hangs whatever reads it (DP-28; LeaseTargetChecked).
func LeaseMounts(stateDir string) ([]string, error) {
	records, err := readLeaseRecords(stateDir)
	if err != nil {
		return nil, err
	}
	mount := make([]string, 0, len(records))
	for _, r := range records {
		mount = append(mount, r.Alias())
	}
	slices.Sort(mount)
	return mount, nil
}

// aliasInstalled reports whether the alias file holds a stanza for alias.
func (h LeaseHost) aliasInstalled(alias string) bool {
	f, err := os.Open(h.aliasFile())
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "Host "+alias {
			return true
		}
	}
	return false
}

// gap says what a held lease still lacks on this host ("" when nothing): its
// ssh alias, or its mount. It reads state and changes nothing.
func (h LeaseHost) gap(ctx context.Context, alias string) string {
	var missing []string
	if h.Run != nil && !h.aliasInstalled(alias) {
		missing = append(missing, "its ssh alias is not installed")
	}
	if h.Mounter != nil {
		state, err := h.Mounter.CheckMount(ctx, filepath.Join(mountBase, alias))
		switch {
		case err != nil:
			missing = append(missing, fmt.Sprintf("its mount status could not be read at %s: %v", filepath.Join(mountBase, alias), err))
		case state != platform.MountStateActive:
			missing = append(missing, "it is not mounted at "+filepath.Join(mountBase, alias))
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return "the lease is held but " + strings.Join(missing, " and ") + "; zcp init restores both after a redeploy"
}

// attach removes the links an earlier lease of the same name left, installs the
// alias file (which now includes rec) and mounts the lease. It returns a note when either step failed, "" when both worked or the
// host does neither.
func (h LeaseHost) attach(ctx context.Context, d LeaseDeps, rec leases.Record) string {
	alias := rec.Alias()
	h.dropStartLinks(alias)
	if h.Run != nil {
		if err := InstallLeaseAliases(ctx, h.Run, d.StateDir, h.aliasFile()); err != nil {
			return fmt.Sprintf("the lease is held but its ssh alias could not be installed: %v", err)
		}
	}
	return h.mountLease(ctx, rec)
}

// mountLease mounts the lease, whose alias is installed. It returns a note
// when the mount failed, "" when it worked or the host mounts nothing.
func (h LeaseHost) mountLease(ctx context.Context, rec leases.Record) string {
	if h.Mounter == nil {
		return ""
	}
	if _, err := MountLease(ctx, h.Mounter, rec.Alias()); err != nil {
		return fmt.Sprintf("the lease is held but %s could not be mounted: %v", filepath.Join(mountBase, rec.Alias()), err)
	}
	return ""
}

// detachMount unmounts the lease before it is released and removes the links to
// it. A failure is a note, not an error: the lease must still be released.
func (h LeaseHost) detachMount(ctx context.Context, d LeaseDeps, rec leases.Record) string {
	h.dropStartLinks(rec.Alias())
	if err := h.unmountLease(ctx, d, rec); err != nil {
		return fmt.Sprintf("the lease could not be unmounted first (%v); remove its mount unit with sudo zsc unit remove sshfs-%s (a fusermount alone is undone: the unit restarts sshfs), then fusermount -uz %s if it is still mounted", err, rec.Alias(), filepath.Join(mountBase, rec.Alias()))
	}
	return ""
}

// unmountLease unmounts the lease; nil when it is not mounted, or the host
// mounts nothing.
func (h LeaseHost) unmountLease(ctx context.Context, d LeaseDeps, rec leases.Record) error {
	if h.Mounter == nil {
		return nil
	}
	if _, err := UnmountService(ctx, d.Client, d.ProjectID, h.Mounter, rec.Alias()); err != nil {
		return fmt.Errorf("unmount %s: %w", filepath.Join(mountBase, rec.Alias()), err)
	}
	return nil
}

// refreshAliases re-renders the alias file from the records that remain.
func (h LeaseHost) refreshAliases(ctx context.Context, d LeaseDeps) string {
	if h.Run == nil {
		return ""
	}
	if err := InstallLeaseAliases(ctx, h.Run, d.StateDir, h.aliasFile()); err != nil {
		return fmt.Sprintf("the ssh alias file could not be refreshed: %v", err)
	}
	return ""
}
