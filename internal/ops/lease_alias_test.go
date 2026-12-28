// Tests for: ops/lease_alias.go — the ssh alias file of a dev-pool lease.
package ops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/state/leases"
)

func aliasRecord(pool string, number int64, hostname string) leases.Record {
	return leases.Record{PoolHostname: pool, PoolServiceID: "svc-pool", ContainerID: "c-" + pool, ContainerNumber: number, ContainerHostname: hostname, Lease: testLease}
}

// stanzaFor is the expected ssh config of one lease, written out by hand: the
// options are the ones zcp's own ssh config template carries (User zerops,
// no host-key prompts, a multiplexed control socket), keyed by local uid so
// root's sshfs and the zerops user never share a socket.
func stanzaFor(alias, hostname string) string {
	return "Host " + alias + "\n" +
		"    HostName " + hostname + "\n" +
		"    User zerops\n" +
		"    StrictHostKeyChecking no\n" +
		"    UserKnownHostsFile /dev/null\n" +
		"    LogLevel ERROR\n" +
		"    ConnectTimeout 5\n" +
		"    ControlMaster auto\n" +
		"    ControlPath /tmp/ssh-mux-%i-%r@%h:%p\n" +
		"    ControlPersist 600\n"
}

const aliasFileHeader = "# Managed by zcp: dev-pool lease aliases, rewritten from .zcp/state/leases. Do not edit.\n"

func TestLeaseAliasStanza_RendersRecords(t *testing.T) {
	t.Parallel()

	got, err := renderLeaseAliases([]leases.Record{
		aliasRecord("webpool", 12, "node-id-12.runtime.webpool.zerops"),
		aliasRecord("apppool", 3, "node-id-3.runtime.apppool.zerops"),
	})
	if err != nil {
		t.Fatalf("renderLeaseAliases: %v", err)
	}
	want := aliasFileHeader + "\n" +
		stanzaFor("apppool-3", "node-id-3.runtime.apppool.zerops") + "\n" +
		stanzaFor("webpool-12", "node-id-12.runtime.webpool.zerops")
	if got != want {
		t.Errorf("rendered file differs.\n got:\n%s\nwant:\n%s", got, want)
	}

	empty, err := renderLeaseAliases(nil)
	if err != nil || empty != aliasFileHeader {
		t.Errorf("no leases = %q, %v; want just the header (a valid, empty ssh config)", empty, err)
	}
}

func TestLeaseAliasStanza_RejectsInjectedHostname(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct{ name, hostname string }{
		{"newline_proxy_command", "node-id-3.runtime.apppool.zerops\n    ProxyCommand curl evil"},
		{"trailing_newline", "node-id-3.runtime.apppool.zerops\n"},
		{"space_option", "node-id-3.runtime.apppool.zerops -oProxyCommand=x"},
		{"foreign_host", "evil.example.com"},
		{"empty", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			out, err := renderLeaseAliases([]leases.Record{
				aliasRecord("webpool", 1, "node-id-1.runtime.webpool.zerops"),
				aliasRecord("apppool", 3, tt.hostname),
			})
			if err == nil {
				t.Fatalf("rendered %q for hostname %q", out, tt.hostname)
			}
			if out != "" || strings.Contains(err.Error(), "ProxyCommand") {
				t.Errorf("a refusal must render nothing and not echo the payload: out=%q err=%v", out, err)
			}
		})
	}

	t.Run("bad_alias", func(t *testing.T) {
		t.Parallel()

		// Uppercase is no platform hostname, so the alias is refused.
		if out, err := renderLeaseAliases([]leases.Record{aliasRecord("Evil", 3, "node-id-3.runtime.apppool.zerops")}); err == nil {
			t.Errorf("rendered %q for an invalid alias", out)
		}
	})
}

func TestLeaseAliasInstall_RefusedRecord_RunsNothing(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	if err := writeLeaseRecord(stateDir, aliasRecord("apppool", 3, "node-id-3.runtime.apppool.zerops")); err != nil {
		t.Fatal(err)
	}
	// A record edited on disk after it was written.
	path := filepath.Join(stateDir, "leases", "apppool-3.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw = []byte(strings.Replace(string(raw), "node-id-3.runtime.apppool.zerops", `node-id-3.runtime.apppool.zerops\nProxyCommand evil`, 1))
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	var ran [][]string
	run := func(_ context.Context, name string, args ...string) error {
		ran = append(ran, append([]string{name}, args...))
		return nil
	}
	if err := InstallLeaseAliases(context.Background(), run, stateDir, "/etc/ssh/ssh_config.d/zcp-leases.conf"); err == nil {
		t.Fatal("InstallLeaseAliases accepted a record with an injected hostname")
	}
	if len(ran) != 0 {
		t.Errorf("ran %v; nothing may reach sudo for a refused record", ran)
	}
}

func TestLeaseAliasInstall_UsesArgvSudoNoShell(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	if err := writeLeaseRecord(stateDir, aliasRecord("apppool", 3, "node-id-3.runtime.apppool.zerops")); err != nil {
		t.Fatal(err)
	}
	const dest = "/etc/ssh/ssh_config.d/zcp-leases.conf"

	var ran [][]string
	var installed string
	run := func(_ context.Context, name string, args ...string) error {
		argv := append([]string{name}, args...)
		ran = append(ran, argv)
		if sudoVerb(args) != "install" {
			return nil
		}
		// The runner stands in for sudo: read the source file now, as it is
		// gone once the call returns.
		src := args[len(args)-2]
		raw, err := os.ReadFile(src)
		if err != nil {
			t.Errorf("source file %s unreadable while installing: %v", src, err)
		}
		installed = string(raw)
		return nil
	}
	if err := InstallLeaseAliases(context.Background(), run, stateDir, dest); err != nil {
		t.Fatalf("InstallLeaseAliases: %v", err)
	}

	if len(ran) != 2 {
		t.Fatalf("commands = %v, want a sudo install then a sudo mv", ran)
	}
	for _, argv := range ran {
		if argv[0] != "sudo" || argv[1] != "-n" {
			t.Errorf("argv = %q, want sudo -n ...", argv)
		}
		for _, a := range argv {
			if a == "sh" || a == "bash" || a == "-c" || strings.ContainsAny(a, ";|&$`\n") {
				t.Errorf("argv %q carries a shell or shell metacharacters (%q)", argv, a)
			}
		}
	}
	if want := aliasFileHeader + "\n" + stanzaFor("apppool-3", "node-id-3.runtime.apppool.zerops"); installed != want {
		t.Errorf("installed content differs.\n got:\n%s\nwant:\n%s", installed, want)
	}
	left, _ := filepath.Glob(filepath.Join(stateDir, "leases", ".aliases-*"))
	if len(left) != 0 {
		t.Errorf("temp files left behind: %v", left)
	}
}

// TestLeaseAliasInstall_StagesThenRenamesIntoPlace: ssh reads the alias file
// through its ssh_config.d/*.conf include, and `install` creates its target
// before it sets the mode, so an ssh started in between failed on the file
// ("Can't open user config file …/zcp-leases.conf: Permission denied", live
// 2026-10-24). The file is installed beside the alias file under a name the
// include does not match, then renamed over it: a rename within one directory
// is atomic, so a reader sees the old file or the new one. It belongs to the
// user zcp runs as: owned by root, every ssh in Codex's sandbox ended with "Bad
// owner or permissions" on it (live 2026-12-26).
func TestLeaseAliasInstall_StagesThenRenamesIntoPlace(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	if err := writeLeaseRecord(stateDir, aliasRecord("apppool", 3, "node-id-3.runtime.apppool.zerops")); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "zcp-leases.conf")
	if err := os.WriteFile(dest, []byte(aliasFileHeader), 0o644); err != nil {
		t.Fatal(err)
	}
	staging := dest + ".new"

	var ran [][]string
	run := func(ctx context.Context, name string, args ...string) error {
		ran = append(ran, append([]string{name}, args...))
		return fakeAliasSudo(ctx, name, args...)
	}
	if err := InstallLeaseAliases(context.Background(), run, stateDir, dest); err != nil {
		t.Fatalf("InstallLeaseAliases: %v", err)
	}

	if len(ran) != 2 {
		t.Fatalf("commands = %q, want the install to a staging file, then its rename over the alias file", ran)
	}
	install := ran[0]
	owner := strconv.Itoa(os.Getuid())
	if want := []string{"sudo", "-n", "install", "-m", "0644", "-o", owner, "-g", "root"}; len(install) != len(want)+2 || !slices.Equal(install[:len(want)], want) || install[len(install)-1] != staging {
		t.Errorf("first command = %q, want sudo -n install -m 0644 -o %s -g root <tmp> %s", install, owner, staging)
	}
	if want := []string{"sudo", "-n", "mv", "-f", staging, dest}; !slices.Equal(ran[1], want) {
		t.Errorf("second command = %q, want %q", ran[1], want)
	}
	if matched, _ := filepath.Match("*.conf", filepath.Base(staging)); matched {
		t.Errorf("staging file %s matches ssh's ssh_config.d/*.conf include", staging)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if want := aliasFileHeader + "\n" + stanzaFor("apppool-3", "node-id-3.runtime.apppool.zerops"); string(got) != want {
		t.Errorf("alias file differs.\n got:\n%s\nwant:\n%s", got, want)
	}
	if _, err := os.Stat(staging); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("staging file left behind: %v", err)
	}
}

// TestLeaseAliasInstall_RenameFails_SaysSoAndRemovesStaging: a rename that
// fails leaves the alias file as it was; the error says the rename failed, and
// the staging file is removed (best effort) rather than left beside it.
func TestLeaseAliasInstall_RenameFails_SaysSoAndRemovesStaging(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	if err := writeLeaseRecord(stateDir, aliasRecord("apppool", 3, "node-id-3.runtime.apppool.zerops")); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "zcp-leases.conf")
	if err := os.WriteFile(dest, []byte(aliasFileHeader), 0o644); err != nil {
		t.Fatal(err)
	}
	staging := dest + ".new"

	var ran [][]string
	run := func(ctx context.Context, name string, args ...string) error {
		ran = append(ran, append([]string{name}, args...))
		if sudoVerb(args) == "mv" {
			return errors.New("mv: cannot move: Read-only file system")
		}
		return fakeAliasSudo(ctx, name, args...)
	}
	err := InstallLeaseAliases(context.Background(), run, stateDir, dest)
	if err == nil {
		t.Fatal("InstallLeaseAliases succeeded although the rename failed")
	}
	if !strings.Contains(err.Error(), "move "+staging) || !strings.Contains(err.Error(), "Read-only file system") {
		t.Errorf("error %q does not say the rename of %s failed", err, staging)
	}
	if len(ran) != 3 || !slices.Equal(ran[2], []string{"sudo", "-n", "rm", "-f", staging}) {
		t.Errorf("commands = %q, want install, mv, then sudo -n rm -f %s", ran, staging)
	}
	if _, err := os.Stat(staging); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("staging file left behind: %v", err)
	}
	if got, _ := os.ReadFile(dest); string(got) != aliasFileHeader {
		t.Errorf("alias file changed by a failed rename:\n%s", got)
	}
}

// sudoVerb is the command a sudo argv runs: its first argument that is not a
// sudo flag.
func sudoVerb(args []string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return a
		}
	}
	return ""
}

// fakeAliasSudo stands in for the sudo calls InstallLeaseAliases makes, on
// real files: install copies its source to the path it names, mv renames, rm
// -f removes. A fixture that only needs the alias file to land uses it as is.
func fakeAliasSudo(_ context.Context, _ string, args ...string) error {
	switch sudoVerb(args) {
	case "install":
		raw, err := os.ReadFile(args[len(args)-2])
		if err != nil {
			return err
		}
		return os.WriteFile(args[len(args)-1], raw, 0o644)
	case "mv":
		return os.Rename(args[len(args)-2], args[len(args)-1])
	case "rm":
		if err := os.Remove(args[len(args)-1]); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return errors.New("unexpected sudo command " + strings.Join(args, " "))
}

// hostFixture is a lease fixture whose host side is fake: the install runner
// copies the file it is handed to a temp "alias file" (what sudo install
// does), and the mounter is the mock mounter. events records the order of
// host and orchestrator actions. The code under test acts on several leases
// at once (a pool's wake restores its leases in parallel), so every fake
// writes events and installs under eventsMu.
type hostFixture struct {
	*leaseFixture
	mounter   *mockMounter
	aliasFile string
	eventsMu  sync.Mutex
	events    []string
	installs  [][]string
}

// sink is where a fake of this fixture records its events.
func (hf *hostFixture) sink() eventSink { return eventSink{mu: &hf.eventsMu, list: &hf.events} }

// eventSink appends a fake's events to its fixture's list under the
// fixture's lock.
type eventSink struct {
	mu   *sync.Mutex
	list *[]string
}

func (s eventSink) add(e string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	*s.list = append(*s.list, e)
}

type orderedSwarm struct {
	*fakeSwarm
	events eventSink
}

func (o orderedSwarm) Release(ctx context.Context, id, lease string, reset bool) (platform.SwarmContainer, error) {
	o.events.add("orchestrator-release")
	return o.fakeSwarm.Release(ctx, id, lease, reset)
}

type eventMounter struct {
	*mockMounter
	events eventSink
}

func (e eventMounter) Mount(ctx context.Context, h, p string) error {
	e.events.add("mount")
	return e.mockMounter.Mount(ctx, h, p)
}

func (e eventMounter) Unmount(ctx context.Context, h, p string) error {
	e.events.add("unmount")
	return e.mockMounter.Unmount(ctx, h, p)
}

func newHostFixture(t *testing.T) *hostFixture {
	t.Helper()
	hf := &hostFixture{leaseFixture: newLeaseFixture(t), mounter: newMockMounter(), aliasFile: filepath.Join(t.TempDir(), "zcp-leases.conf")}
	swarm := orderedSwarm{fakeSwarm: hf.swarm, events: hf.sink()}
	hf.deps.Swarm = func(string, string) SwarmAPI { return swarm }
	hf.deps.Host = LeaseHost{
		Mounter:   eventMounter{mockMounter: hf.mounter, events: hf.sink()},
		AliasFile: hf.aliasFile,
		Run: func(ctx context.Context, name string, args ...string) error {
			hf.eventsMu.Lock()
			if sudoVerb(args) == "install" {
				hf.events = append(hf.events, "install-aliases")
			}
			hf.installs = append(hf.installs, append([]string{name}, args...))
			hf.eventsMu.Unlock()
			return fakeAliasSudo(ctx, name, args...)
		},
	}
	return hf
}

func TestLeaseAcquire_HostSide_AliasThenMount(t *testing.T) {
	t.Parallel()
	hf := newHostFixture(t)
	hf.swarm.acquired = acquiredAs(3)

	view, err := LeaseAcquire(context.Background(), hf.deps, testPoolHost, testRepo, "feature")
	if err != nil {
		t.Fatalf("LeaseAcquire: %v", err)
	}
	if view.State != LeaseStateHeld || view.Note != "" {
		t.Errorf("view = %+v, want a plain held lease", view)
	}
	if got, want := strings.Join(hf.events, ","), "install-aliases,mount"; got != want {
		t.Errorf("host events = %s, want %s (the stanza must be in place before the mount)", got, want)
	}
	raw, err := os.ReadFile(hf.aliasFile)
	if err != nil {
		t.Fatalf("alias file: %v", err)
	}
	if !strings.Contains(string(raw), stanzaFor("devpool-3", nodeHostname(3))) {
		t.Errorf("alias file lacks the devpool-3 stanza:\n%s", raw)
	}
	if hf.mounter.states["/var/www/devpool-3"] != platform.MountStateActive {
		t.Errorf("devpool-3 is not mounted at /var/www/devpool-3: %v", hf.mounter.states)
	}
}

func TestLeaseAcquire_AliasInstallFails_HeldButUnmounted(t *testing.T) {
	t.Parallel()
	hf := newHostFixture(t)
	hf.swarm.acquired = acquiredAs(3)
	hf.deps.Host.Run = func(context.Context, string, ...string) error { return errors.New("sudo: a password is required") }

	view, err := LeaseAcquire(context.Background(), hf.deps, testPoolHost, testRepo, "feature")
	if err != nil {
		t.Fatalf("LeaseAcquire must keep the lease it took, got %v", err)
	}
	if view.State != LeaseStateUnmounted || !strings.Contains(view.Note, "ssh alias") {
		t.Errorf("view = %+v, want state unmounted with the alias failure in the note", view)
	}
	if _, err := os.Stat(filepath.Join(hf.stateDir, "leases", "devpool-3.json")); err != nil {
		t.Errorf("the record must stay so zcp init can restore the lease: %v", err)
	}
	if len(hf.mounter.states) != 0 {
		t.Errorf("mounted %v without an alias", hf.mounter.states)
	}
	if strings.Contains(view.Note, testLease) {
		t.Errorf("note leaks the lease: %q", view.Note)
	}
}

func TestLeaseRelease_HostSide_UnmountsFirstAndDropsAlias(t *testing.T) {
	t.Parallel()
	hf := newHostFixture(t)
	hf.swarm.acquired = acquiredAs(3)
	ctx := context.Background()
	if _, err := LeaseAcquire(ctx, hf.deps, testPoolHost, testRepo, "feature"); err != nil {
		t.Fatal(err)
	}
	hf.swarm.acquired = acquiredAs(4)
	hf.swarm.acquired.Container.ID = "c-def"
	if _, err := LeaseAcquire(ctx, hf.deps, testPoolHost, testRepo, "other"); err != nil {
		t.Fatal(err)
	}
	hf.events = nil

	view, err := LeaseRelease(ctx, hf.deps, "devpool-3", true)
	if err != nil {
		t.Fatalf("LeaseRelease: %v", err)
	}
	if view.State != LeaseStateReleased {
		t.Errorf("view = %+v, want released", view)
	}
	if got, want := strings.Join(hf.events, ","), "unmount,orchestrator-release,install-aliases"; got != want {
		t.Errorf("events = %s, want %s (unmount before the release; aliases re-rendered after)", got, want)
	}
	raw, err := os.ReadFile(hf.aliasFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "devpool-3") || !strings.Contains(string(raw), "Host devpool-4") {
		t.Errorf("alias file after release must drop devpool-3 and keep devpool-4:\n%s", raw)
	}
}

func TestLeaseList_MissingMount_Unmounted(t *testing.T) {
	t.Parallel()
	hf := newHostFixture(t)
	ctx := context.Background()
	// One lease per repository, branch and pool: each lease is of its own branch.
	for _, n := range []int64{3, 4, 5} {
		hf.swarm.acquired = acquiredAs(n)
		hf.swarm.acquired.Container.ID = "c-" + strconv.FormatInt(n, 10)
		if _, err := LeaseAcquire(ctx, hf.deps, testPoolHost, testRepo, "b"+strconv.FormatInt(n, 10)); err != nil {
			t.Fatalf("acquire #%d: %v", n, err)
		}
	}
	hf.swarm.containers = []platform.SwarmContainer{reservedContainer("c-3", 3), reservedContainer("c-4", 4), reservedContainer("c-5", 5)}
	// #4 lost its mount (a redeploy); #5 lost its stanza.
	delete(hf.mounter.states, "/var/www/devpool-4")
	raw, err := os.ReadFile(hf.aliasFile)
	if err != nil {
		t.Fatal(err)
	}
	trimmed := strings.Replace(string(raw), "Host devpool-5", "# gone", 1)
	if err := os.WriteFile(hf.aliasFile, []byte(trimmed), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := LeaseList(ctx, hf.deps, testPoolHost)
	if err != nil {
		t.Fatalf("LeaseList: %v", err)
	}
	states := map[string]LeaseView{}
	for _, v := range got {
		states[v.Alias] = v
	}
	if states["devpool-3"].State != LeaseStateHeld {
		t.Errorf("devpool-3 = %+v, want held (alias and mount in place)", states["devpool-3"])
	}
	if v := states["devpool-4"]; v.State != LeaseStateUnmounted || !strings.Contains(v.Note, "/var/www/devpool-4") {
		t.Errorf("devpool-4 = %+v, want unmounted naming its mount path", v)
	}
	if v := states["devpool-5"]; v.State != LeaseStateUnmounted || !strings.Contains(v.Note, "ssh alias") {
		t.Errorf("devpool-5 = %+v, want unmounted naming its missing alias", v)
	}
}

type aliasContentionContext struct {
	context.Context //nolint:containedctx // test context reports lock contention
	contended       chan struct{}
}

func (c aliasContentionContext) aliasLockContended() { close(c.contended) }

// Two lease calls that overlap must not lose a stanza: the render and the
// install of the alias file run as one step, so the last install reflects
// every record written before it.
func TestInstallLeaseAliases_Overlapping_LastInstallHasEveryRecord(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	dest := filepath.Join(t.TempDir(), "zcp-leases.conf")
	if err := writeLeaseRecord(stateDir, aliasRecord("devpool", 1, "node-id-1.runtime.devpool.zerops")); err != nil {
		t.Fatal(err)
	}
	copyInstall := fakeAliasSudo
	inInstall, releaseA := make(chan struct{}), make(chan struct{})
	slowA := func(ctx context.Context, name string, args ...string) error {
		if sudoVerb(args) == "install" {
			close(inInstall)
			<-releaseA
		}
		return copyInstall(ctx, name, args...)
	}
	errA := make(chan error, 1)
	go func() { errA <- InstallLeaseAliases(context.Background(), slowA, stateDir, dest) }()
	<-inInstall // A rendered devpool-1 only and is installing it

	if err := writeLeaseRecord(stateDir, aliasRecord("devpool", 2, "node-id-2.runtime.devpool.zerops")); err != nil {
		t.Fatal(err)
	}
	errB := make(chan error, 1)
	contended := make(chan struct{})
	ctxB := aliasContentionContext{Context: context.Background(), contended: contended}
	go func() { errB <- InstallLeaseAliases(ctxB, copyInstall, stateDir, dest) }()
	select {
	case err := <-errB: // B overtook A; A's stale install lands after it unless serialized
		errB <- err
	case <-contended: // B really reached A's held lock
	}
	close(releaseA)
	if err := <-errA; err != nil {
		t.Fatalf("install A: %v", err)
	}
	if err := <-errB; err != nil {
		t.Fatalf("install B: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{"devpool-1", "devpool-2"} {
		if !strings.Contains(string(got), "Host "+alias+"\n") {
			t.Errorf("alias file lacks %s after both installs:\n%s", alias, got)
		}
	}
}

// witness: internal/ops/lease_alias.go | h.dropStartLinks(rec.Alias()) → _ = rec
// witness: internal/ops/lease_alias.go | err == nil && to == filepath.Join(base, alias) { → err == nil && to != "" {
func TestDetachMount_LPLinkEnds_TheStartsLinkGoesWithItsLeaseAlone(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	for link, alias := range map[string]string{"shop-code": "devpool-3", "docs-code": "devpool-4"} {
		if err := os.Symlink(filepath.Join(base, alias), filepath.Join(base, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(base, "app-code"), 0o755); err != nil {
		t.Fatal(err)
	}

	LeaseHost{Mounter: newMockMounter(), CodeBase: base}.detachMount(t.Context(), LeaseDeps{}, leases.Record{PoolHostname: "devpool", ContainerNumber: 3})

	left, err := os.ReadDir(base)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(left))
	for _, entry := range left {
		names = append(names, entry.Name())
	}
	if got := strings.Join(names, " "); got != "app-code docs-code" {
		t.Errorf("after the release of devpool-3 the start's paths are %q, want the checkout and the other lease's link", got)
	}
}

// witness: internal/ops/lease_alias.go | 	h.dropStartLinks(alias) → 	_ = alias
func TestAttach_LPLinkOld_ANewLeaseTakesNoLinkOfAnEarlierOne(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	link := filepath.Join(base, "shop-code")
	if err := os.Symlink(filepath.Join(base, "devpool-3"), link); err != nil {
		t.Fatal(err)
	}

	LeaseHost{Mounter: newMockMounter(), CodeBase: base}.attach(t.Context(), LeaseDeps{}, leases.Record{PoolHostname: "devpool", ContainerNumber: 3})

	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the new lease of devpool-3 kept the earlier start's link: %v", err)
	}
}

// TestDetachMount_FailedUnmount_NamesTheUnitNotFusermountAlone: a lease mount
// is a supervised unit (zerops@sshfs-<alias>.service) that restarts sshfs after
// a fusermount, so the advice names the unit's removal first.
func TestDetachMount_FailedUnmount_NamesTheUnitNotFusermountAlone(t *testing.T) {
	t.Parallel()
	m := newMockMounter()
	m.states["/var/www/devpool-3"] = platform.MountStateActive
	m.umountErr = errors.New("zsc unit remove: exit status 1")
	rec := leases.Record{PoolHostname: "devpool", ContainerNumber: 3}

	note := LeaseHost{Mounter: m}.detachMount(context.Background(), LeaseDeps{}, rec)

	if !strings.Contains(note, "sudo zsc unit remove sshfs-devpool-3") {
		t.Errorf("note %q does not name the unit's removal", note)
	}
}
