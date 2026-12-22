package tools

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A wired pair's dev service reaches HQ only through the relay (`zcp git
// <host>`, ops.RelayedSSH), which answers HQ with the Mate's project key over
// the session: it holds no credential of its own. Its origin is the pair's
// repository at HQ's address — a copy of the HQ the Mate links to, stale the
// moment the Mate moves to another HQ. The repository pass moves it, but
// runs only when an agent bootstraps, adopts or starts develop; the Mate's
// own service does at its start (KeepMateDevGit).

// devGitDeps is what the Mate's dev git and Preview observers reach: the
// platform, HQ, dev services, the container and its state.
type devGitDeps struct {
	client     platform.Client
	logFetcher platform.LogFetcher
	httpClient ops.HTTPDoer
	ssh        ops.SSHDeployer
	// swarm reaches a dev pool's orchestrator.
	swarm ops.SwarmFactory
	// mounter mounts and unmounts a lease of a pool that sleeps and wakes
	// (leaseDeps); nil mounts nothing.
	mounter  ops.Mounter
	rt       runtime.Info
	stateDir string
	// release returns a merged or dropped change's copies (DP-34); nil
	// releases none.
	release leaseBranchRelease
}

// devGitSSHWithin bounds each command the Mate's service runs on a dev
// service: one that does not answer must not hold the service, or the pair's
// lock, for an SSH session's own bound of minutes.
const devGitSSHWithin = 15 * time.Second

// devGitLookEvery is how often an unsettled start checks hqAttemptDue.
const devGitLookEvery = 10 * time.Second

// devGitRetryClock starts armed and keeps the same channel across stops and resets.
type devGitRetryClock struct {
	C   <-chan time.Time
	arm func(bool)
}

// KeepMateDevGit keeps every wired pair's dev service on this Mate's HQ
// (keepMateDevGit) for as long as ctx lasts. It releases terminal changes'
// copies on each read of the Mate's state ShareMateState hands it, the
// start's first. The Mate's own service runs it beside the server it
// supervises. env is the container's live env store as it is at each call —
// the unit's own environment carries neither the key nor the project — and a
// container that is no Mate returns at once. Each line said goes to log.
func KeepMateDevGit(ctx context.Context, env func() func(string) string, stateRead <-chan hq.MateRead, log func(string)) {
	rt := runtime.DetectFrom(env())
	if !rt.InContainer || !rt.MateEnabled {
		return
	}
	ticker := time.NewTicker(devGitLookEvery)
	defer ticker.Stop()
	clock := devGitRetryClock{C: ticker.C, arm: func(on bool) {
		if on {
			ticker.Reset(devGitLookEvery)
		} else {
			ticker.Stop()
		}
	}}
	keepMateDevGit(ctx, liveDevGitDeps(env, log), time.Now(), clock, stateRead, log)
}

// liveDevGitDeps is devGitDeps from the container's live env store: the
// platform client under the project's key, bound to the organisation that
// owns the project, built again only when the key changes. No key, or a
// client that cannot be built, skips the look; a build that failed is tried
// again at the next look, and said once per key. It may be called from any
// goroutine.
func liveDevGitDeps(env func() func(string) string, log func(string)) func(context.Context) (devGitDeps, bool) {
	var (
		mu               sync.Mutex
		key, orgID, said string
		client           platform.Client
	)
	httpClient := httpc.Within(hqCallTimeout)
	logFetcher := platform.NewLogFetcher()
	sshDeployer := platform.NewSystemSSHDeployer()
	mounter := platform.NewSystemMounter()
	swarm := ops.NewSwarmFactory(httpc.Within(ops.LeaseCallTimeout))
	stateDir := runtime.ContainerStateDir
	return func(ctx context.Context) (devGitDeps, bool) {
		mu.Lock()
		defer mu.Unlock()
		lookup := env()
		rt := runtime.DetectFrom(lookup)
		current := lookup(hq.EnvKey)
		if current == "" {
			return devGitDeps{}, false
		}
		if current != key {
			readCtx, cancel := context.WithTimeout(ctx, platform.DefaultAPITimeout)
			built, err := platform.NewProjectClient(readCtx, current, mate.ResolveAPIHost(lookup("ZCP_API_HOST")), rt.ProjectID)
			cancel()
			var bound string
			if err == nil {
				bound, err = built.OrgID(ctx)
			}
			if err != nil {
				if said != current {
					said = current
					log(fmt.Sprintf("the dev services' git waits for the platform client: %v", err))
				}
				return devGitDeps{}, false
			}
			key, client, orgID = current, built, bound
		}
		rt.OrgID = orgID
		release := leaseBranchReleaseFor(client, rt.ProjectID, stateDir, mounter, sshDeployer, rt)
		return devGitDeps{client: client, logFetcher: logFetcher, httpClient: httpClient, ssh: sshDeployer, swarm: swarm, mounter: mounter, rt: rt, stateDir: stateDir,
			release: release}, true
	}
}

// keepMateDevGit keeps every wired pair's dev service on this Mate's HQ for
// as long as ctx lasts. The first read from stateRead is the start's; an
// unsettled start runs again on a later read or on hqAttemptDue's backoff.
// Once settled, its retry clock stops until a read leaves work outstanding;
// HQ's refusal stops it too (docs/spec-mate.md §0 rule 4), until a later read.
// Missing dependencies leave the start unsettled. Lease settlement follows
// each read. Each new line from a look goes to log.
func keepMateDevGit(ctx context.Context, deps func(context.Context) (devGitDeps, bool), started time.Time, clock devGitRetryClock, stateRead <-chan hq.MateRead, log func(string)) {
	var (
		settled bool
		// refused: HQ refused this Mate at the last start's read. Its link
		// opening replaces the state file, which hands over the next read.
		refused bool
		retry   hqPairState
	)
	sayNew := func(said map[string]bool, lines []string) map[string]bool {
		saying := make(map[string]bool, len(lines))
		for _, line := range lines {
			if !said[line] {
				log(line)
			}
			saying[line] = true
		}
		return saying
	}
	var saidStart, saidCompletion map[string]bool
	start := func(d devGitDeps, self func() hq.MateRead, at time.Time) {
		if settled || !hqAttemptDue(retry, at) {
			return
		}
		refused = false
		var lines []string
		lines, settled = startDevGit(ctx, d.httpClient, d.ssh, d.rt, d.stateDir, func() hq.MateRead {
			read := self()
			refused = hqRefused(read.Err())
			return read
		})
		retry = nextHQAttempt(retry, at, "", false)
		saidStart = sayNew(saidStart, lines)
	}
	complete := func(d devGitDeps, self func() hq.MateRead) {
		saidCompletion = sayNew(saidCompletion, followLeaseSettlement(ctx, d, self))
	}
	// Every reader of one look shares one read of the Mate's state: the one
	// handed over, or else one asked of HQ when first needed.
	look := func(handed func() hq.MateRead, turn func(devGitDeps, func() hq.MateRead)) {
		wasIdle := settled || refused
		if d, ok := deps(ctx); ok {
			if d.ssh != nil {
				d.ssh = boundedSSH{SSHDeployer: d.ssh}
			}
			self := handed
			if self == nil {
				self = lazySelf(func() hq.MateRead {
					return hqIdentity(d.rt).ReadMate(hq.MatePartRepos, hq.MatePartChanges, hq.MatePartInventoryBranches)
				})
			}
			turn(d, self)
		} else {
			settled, refused = false, false
		}
		if idle := settled || refused; idle != wasIdle {
			clock.arm(!idle)
		}
	}
	// The first read is the start's; reads that ended are the loop's to see.
	select {
	case <-ctx.Done():
		return
	case read, open := <-stateRead:
		if open {
			look(func() hq.MateRead { return read }, func(d devGitDeps, self func() hq.MateRead) {
				start(d, self, started)
				complete(d, self)
			})
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case at, open := <-clock.C:
			if !open {
				return
			}
			look(nil, func(d devGitDeps, self func() hq.MateRead) {
				start(d, self, at)
			})
		case read, open := <-stateRead:
			if !open {
				stateRead = nil
				continue
			}
			look(func() hq.MateRead { return read }, func(d devGitDeps, self func() hq.MateRead) {
				complete(d, self)
				if !settled || devGitStateChanged(self(), d.stateDir) {
					settled, retry = false, hqPairState{}
					start(d, self, time.Now())
				}
			})
		}
	}
}

// hqRefused reports whether err is HQ's refusal of this Mate, which asking
// again does not change; HQ not answering is none.
func hqRefused(err error) bool {
	var refused *hq.RefusedError
	return errors.As(err, &refused) && refused.Class() == platform.ClassRefused
}

// devGitStateChanged wakes a settled start only for an application or a
// wired repository's origin that differs from its recorded value.
func devGitStateChanged(read hq.MateRead, stateDir string) bool {
	app, err := read.App()
	if err != nil {
		return false
	}
	state, err := read.State()
	if err != nil {
		return false
	}
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		return false
	}
	for _, m := range metas {
		if !hqPairWired(m) {
			continue
		}
		if app == nil || *app != m.HQ.AppID {
			return true
		}
		if _, err := read.Repo(m.HQ.Repo); err != nil {
			continue
		}
		origin, ok := hqOriginIn(state, m.HQ)
		if ok && (m.HQ.Origin == nil || *m.HQ.Origin != origin) {
			return true
		}
	}
	return false
}

// startDevGit is the Mate's start for every wired pair's dev service: a pair
// wired at an HQ the Mate no longer links to is moved to the current one
// (moveFromRetiredHQ), and origin is its repository in HQ, moved there from
// GitHub where an older zcp pointed it (hqPairOrigin) — a move develop's
// start tells the agent, since nothing said here reaches it. settled is false when a pair could not be brought there —
// HQ or the dev service not answering — so the caller tries again. self is
// the look's read of the Mate's state.
func startDevGit(
	ctx context.Context,
	httpClient ops.HTTPDoer,
	sshDeployer ops.SSHDeployer,
	rt runtime.Info,
	stateDir string,
	self func() hq.MateRead,
) (lines []string, settled bool) {
	hqc, pairs, ok := wiredDevGitPairs(httpClient, sshDeployer, rt, stateDir)
	if !ok {
		return nil, true
	}
	settled = true
	for _, hostname := range pairs {
		line, done := withPairLocked(ctx, stateDir, hostname, func(m *workflow.ServiceMeta) (string, bool) {
			return startPairDevGit(ctx, sshDeployer, stateDir, hqc, self, m)
		})
		settled = settled && done
		if line != "" {
			lines = append(lines, hostname+": "+line)
		}
	}
	return lines, settled
}

// startPairDevGit is one wired pair's turn of startDevGit.
func startPairDevGit(
	ctx context.Context,
	sshDeployer ops.SSHDeployer,
	stateDir string,
	hqc hq.Client,
	self func() hq.MateRead,
	m *workflow.ServiceMeta,
) (string, bool) {
	var said []string
	settled := true
	say := func(line string) {
		if line != "" {
			said = append(said, line)
		}
	}
	line, moved := moveFromRetiredHQ(ctx, sshDeployer, stateDir, hqc, m)
	say(line)
	settled = settled && moved
	// Where origin points is the pass's to keep for a pair set up to push; a
	// pair a refused push marked is wired again by the pass instead.
	if m.GitPushState != topology.GitPushConfigured {
		return strings.Join(said, "; "), settled
	}
	read := self()
	state, err := read.State()
	if err == nil {
		err = mateRepositoryReadError(read)
	}
	if err != nil {
		say(err.Error())
		return strings.Join(said, "; "), false
	}
	recordHQOrigin(stateDir, m, state)
	line = hqPairOrigin(ctx, sshDeployer, stateDir, hqc, m)
	say(line)
	settled = settled && !strings.Contains(line, "could not")
	return strings.Join(said, "; "), settled
}

// wiredDevGitPairs is this Mate's HQ and the hostnames of its wired pairs,
// sorted; false when there is no Mate container to keep them in.
func wiredDevGitPairs(httpClient ops.HTTPDoer, sshDeployer ops.SSHDeployer, rt runtime.Info, stateDir string) (hq.Client, []string, bool) {
	if !rt.InContainer || !rt.MateEnabled || sshDeployer == nil {
		return hq.Client{}, nil, false
	}
	hqc, linked := openHQ(httpClient, rt)
	if !linked {
		return hq.Client{}, nil, false
	}
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		return hq.Client{}, nil, false
	}
	var pairs []string
	for _, m := range metas {
		if hqPairWired(m) {
			pairs = append(pairs, m.Hostname)
		}
	}
	sort.Strings(pairs)
	return hqc, pairs, true
}

// withPairLocked runs turn on hostname's record as it is once the pair's
// lock is held. A pair another process runs git on is left to it: turn does
// not run, and the pair is not settled.
func withPairLocked(ctx context.Context, stateDir, hostname string, turn func(*workflow.ServiceMeta) (string, bool)) (string, bool) {
	release, err := workflow.LockPair(ctx, stateDir, hostname, 0)
	if err != nil {
		return "", false
	}
	defer release()
	m, err := workflow.FindServiceMeta(stateDir, hostname)
	if err != nil || !hqPairWired(m) {
		return "", true
	}
	return turn(m)
}

// moveFromRetiredHQ moves a wired pair whose record names its repository on
// another HQ than the one the Mate links to — wired before the Mate moved —
// to the repository's address on the current one: the checkout's origin
// while it still names the retired repository, git's helper, and the record.
// moved is false when the move could not be made; "" and true when there is
// nothing to move. A pair keyed by its dev pool has no checkout of its own —
// the pool's hostname reaches a random container of it, possibly someone's
// lease (docs/spec-workflows.md §8 PS-3) — so only its record follows.
func moveFromRetiredHQ(ctx context.Context, sshDeployer ops.SSHDeployer, stateDir string, hqc hq.Client, m *workflow.ServiceMeta) (string, bool) {
	retired := m.RemoteURL
	if !isRetiredHQRepository(retired, hqc.Address(), m.HQ) {
		return "", true
	}
	current, err := hqc.RepoURL(m.HQ.AppID, m.HQ.Repo)
	if err != nil {
		return fmt.Sprintf("it is wired at %s, an HQ this Mate no longer links to, and its repository on %s cannot be named: %v", retired, hqc.Address(), err), false
	}
	var out []byte
	if !m.DevIsPool() {
		out, err = sshDeployer.ExecSSH(ctx, m.Hostname, ops.BuildGitHQMoveCommand(hqPairWorkingDir(m), retired, current, hqc.Address()))
	}
	if err != nil {
		return fmt.Sprintf("it is wired at %s, an HQ this Mate no longer links to, and its checkout could not be moved to %s (%v) — retrying", retired, current, err), false
	}
	if err := workflow.UpsertServiceMeta(stateDir, m.Hostname, func(meta *workflow.ServiceMeta, existed bool) error {
		if !existed || meta.RemoteURL != retired {
			return workflow.ErrSkipWrite
		}
		meta.RemoteURL = current
		return nil
	}); err != nil {
		return fmt.Sprintf("its checkout is on %s now, but recording it failed (%v) — retrying", current, err), false
	}
	m.RemoteURL = current
	if !strings.Contains(string(out), ops.HQMovedMarker) {
		return "", true
	}
	return fmt.Sprintf("it was wired at %s, an HQ this Mate no longer links to, so its checkout's origin is its repository on the current HQ now (%s)", retired, current), true
}

// isRetiredHQRepository reports whether remote is the repository ref names
// on an HQ other than the one at address: https, a path of
// `/git/[<org>/]<app>/<repo>.git` naming ref's application and repository,
// on another host. Only such an address is a wiring zcp made before the Mate
// moved; any other remote — a GitHub repository an adopt recorded — is the
// person's.
func isRetiredHQRepository(remote, address string, ref *workflow.HQRepoRef) bool {
	if remote == "" || ref == nil || ops.IsHQRemote(remote, address) {
		return false
	}
	u, err := url.Parse(remote)
	if err != nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	segments := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if n := len(segments); n < 3 || n > 4 || segments[0] != "git" {
		return false
	}
	tail := segments[len(segments)-2:]
	return tail[0] == ref.AppID && tail[1] == ref.Repo+".git"
}

// boundedSSH runs each command within devGitSSHWithin.
type boundedSSH struct{ ops.SSHDeployer }

func (b boundedSSH) ExecSSH(ctx context.Context, hostname, command string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, devGitSSHWithin)
	defer cancel()
	return b.SSHDeployer.ExecSSH(ctx, hostname, command)
}

// leaseDeps are the lease dependencies the Mate's service sleeps and wakes a
// dev pool with (docs/spec-mate.md §2.8f).
func (d devGitDeps) leaseDeps() ops.LeaseDeps {
	return LeaseDepsFor(d.client, d.rt.ProjectID, d.stateDir, d.swarm, d.mounter, d.ssh, d.rt)
}
