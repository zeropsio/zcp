// Tests for: ops/lease_sync.go — a sync pushes the branch a lease committed
// on and fast-forwards every other lease of the branch's group, over a
// scripted ssh fake (docs/spec-workflows.md §8 DP-24). The real-git twins are
// in lease_sync_unix_test.go, but for a unit's own case: T1 reads no file with
// a build tag.
package ops

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/ops/devservertest"
	"github.com/zeropsio/zcp/internal/platform"
)

const (
	syncBranch = "feat-x"
	syncRepo   = "https://github.com/acme/app"
	// syncFrom is the commit the members are on before a sync; syncTo the one
	// the source pushes.
	syncFrom = "1111111111111111111111111111111111111111"
	syncTo   = "2222222222222222222222222222222222222222"
	syncOwn  = "3333333333333333333333333333333333333333"
)

// syncRecord is a lease record of the sync tests' repository.
func syncRecord(pool, svcID string, number int64, branch, acquiredAt string) leaseRecord {
	return leaseRecord{
		PoolHostname: pool, PoolServiceID: svcID, ContainerID: "c-" + pool, ContainerNumber: number,
		ContainerHostname: nodeHostnameOf(pool, number), Lease: pool + "-lease-0123456789abcdef",
		Branch: branch, Repo: syncRepo, AcquiredAt: acquiredAt,
	}
}

func nodeHostnameOf(pool string, number int64) string {
	return "node-id-" + strconv.FormatInt(number, 10) + ".runtime." + pool + ".zerops"
}

// syncRemote answers a sync's commands per container: each lease's
// uncommitted files, the source's push, each member's fetch and
// fast-forward, and each member's dev servers. A member without an answer of
// its own fast-forwards from syncFrom to syncTo; one without a dev-server
// answer has no zcp-devsup.
type syncRemote struct {
	mu    sync.Mutex
	dirty map[string]string
	push  *syncAnswer
	// pushes, when set, answer the source's pushes in turn before push does.
	pushes []syncAnswer
	member map[string]syncAnswer
	// members, when set for a host, answer its fast-forwards in turn before
	// member does.
	members map[string][]syncAnswer
	devsup  map[string]string
	delay   time.Duration
	calls   []sshCall
}

// syncAnswer is what a scripted remote command answers: its output and, for a
// command that failed, the error ssh returns.
type syncAnswer struct {
	out string
	err error
}

func (r *syncRemote) ExecSSH(_ context.Context, host, command string) ([]byte, error) {
	r.mu.Lock()
	r.calls = append(r.calls, sshCall{hostname: host, command: command})
	delay := r.delay
	r.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	switch {
	case strings.Contains(command, "status --porcelain"):
		return []byte(r.dirty[host]), nil
	case strings.Contains(command, "rev-list --count --branches"):
		return []byte("1\n"), nil
	case strings.Contains(command, "push --porcelain"):
		r.mu.Lock()
		if len(r.pushes) > 0 {
			a := r.pushes[0]
			r.pushes = r.pushes[1:]
			r.mu.Unlock()
			return []byte(a.out), a.err
		}
		r.mu.Unlock()
		if r.push == nil {
			return []byte(syncPushed(syncBranch, syncTo)), nil
		}
		return []byte(r.push.out), r.push.err
	case strings.Contains(command, "merge --ff-only"):
		r.mu.Lock()
		if seq := r.members[host]; len(seq) > 0 {
			a := seq[0]
			r.members[host] = seq[1:]
			r.mu.Unlock()
			return []byte(a.out), a.err
		}
		r.mu.Unlock()
		if a, ok := r.member[host]; ok {
			return []byte(a.out), a.err
		}
		return []byte(syncMemberFastForwarded(syncFrom, syncTo)), nil
	case strings.Contains(command, "@@zcp-devsup status"):
		if out, ok := r.devsup[host]; ok {
			return []byte(out), nil
		}
		return []byte("@@zcp-devsup version 127\n@@zcp-devsup listen 0\n@@zcp-devsup declaration 1\n"), nil
	}
	return nil, nil
}

// ExecSSHStdin answers one command as ExecSSH does; the input is not read.
func (r *syncRemote) ExecSSHStdin(ctx context.Context, host, command string, _ []byte) ([]byte, error) {
	return r.ExecSSH(ctx, host, command)
}

// sent are the commands sent to host, in order.
func (r *syncRemote) sent(host string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, c := range r.calls {
		if c.hostname == host {
			out = append(out, c.command)
		}
	}
	return out
}

func (r *syncRemote) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.calls))
	for _, c := range r.calls {
		out = append(out, c.command)
	}
	return out
}

// syncPushed is the source's push script answering a fast-forward push.
func syncPushed(branch, commit string) string {
	ref := "refs/heads/" + branch
	return "@@zcp-sync commit " + commit + "\nTo " + syncRepo + "\n \t" + ref + ":" + ref + "\t1111111..2222222\nDone\n"
}

// syncMemberFastForwarded is a member's script answering a fast-forward.
func syncMemberFastForwarded(from, to string) string {
	return "@@zcp-sync from " + from + "\n@@zcp-sync origin " + to + "\n@@zcp-sync to " + to + "\n"
}

// newSyncFixture holds two leases of syncBranch: hqpool-3, acquired first, and
// webpool-7; extra records join them.
func newSyncFixture(t *testing.T, branch string, extra ...leaseRecord) (*groupFixture, *syncRemote) {
	t.Helper()
	gf := newGroupFixture(t)
	remote := &syncRemote{dirty: map[string]string{}, member: map[string]syncAnswer{}, members: map[string][]syncAnswer{}, devsup: map[string]string{}}
	gf.deps.SSH = remote
	recs := append([]leaseRecord{
		syncRecord(groupHQPool, "svc-hq", 3, branch, "2026-10-24T10:00:00Z"),
		syncRecord(groupWebPool, "svc-web", 7, branch, "2026-10-24T10:00:01Z"),
	}, extra...)
	for _, r := range recs {
		if err := writeLeaseRecord(gf.stateDir, r); err != nil {
			t.Fatal(err)
		}
	}
	holdSyncLeases(t, gf, recs)
	return gf, remote
}

// holdSyncLeases lists each record's container on its pool's orchestrator,
// reserved by the record's lease — a sync reads whose each container is
// before it reaches it over ssh (DP-2). A pool the group fixture lacks gets a
// service and an orchestrator of its own.
func holdSyncLeases(t *testing.T, gf *groupFixture, recs []leaseRecord) {
	t.Helper()
	mock, ok := gf.deps.Client.(*platform.Mock)
	if !ok {
		t.Fatal("holdSyncLeases: the fixture's client is not a *platform.Mock")
	}
	services, err := mock.ListServicesDirect(context.Background(), "p1")
	if err != nil {
		t.Fatal(err)
	}
	orchs := map[string]*poolOrch{groupHQPool: gf.hq, groupWebPool: gf.web}
	for _, r := range recs {
		o, known := orchs[r.PoolHostname]
		if !known {
			o = newPoolOrch(r.PoolHostname, r.PoolServiceID, r.ContainerNumber)
			orchs[r.PoolHostname] = o
			services = append(services, poolService(r.PoolServiceID, r.PoolHostname))
			mock.WithServiceEnv(r.PoolServiceID, []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: r.PoolHostname + "-token", Sensitive: true}})
		}
		o.put(platform.SwarmContainer{
			ID: r.ContainerID, Number: r.ContainerNumber, Hostname: r.ContainerHostname,
			Status: platform.SwarmContainerActive, LockState: leaseLockReserved,
		}, r.Lease)
	}
	mock.WithServices(services)
	gf.deps.Swarm = func(baseURL, _ string) SwarmAPI {
		for pool, o := range orchs {
			if orchestratorURL(pool) == baseURL {
				return o
			}
		}
		return nil
	}
}

func syncMemberOf(t *testing.T, v LeaseSyncView, alias string) LeaseSyncMember {
	t.Helper()
	for _, m := range v.Members {
		if m.Alias == alias {
			return m
		}
	}
	t.Fatalf("sync members %+v lack %s", v.Members, alias)
	return LeaseSyncMember{}
}

// TestLeaseSync_PushesThenFastForwardsEveryOtherLease: a sync of a clean
// source pushes its branch and fast-forwards every other lease of the group —
// never the source itself — and names the branch, the source, the commit
// origin now has and each member's commits before and after.
func TestLeaseSync_PushesThenFastForwardsEveryOtherLease(t *testing.T) {
	t.Parallel()
	gf, remote := newSyncFixture(t, syncBranch, syncRecord("apipool", "svc-api", 2, syncBranch, "2026-10-24T10:00:02Z"))

	v, err := LeaseSync(context.Background(), gf.deps, "hqpool-3")
	if err != nil {
		t.Fatalf("LeaseSync: %v", err)
	}
	if v.Branch != syncBranch || v.Source != "hqpool-3" || v.Commit != syncTo {
		t.Errorf("sync = branch %q source %q commit %q, want %s from hqpool-3 at %s", v.Branch, v.Source, v.Commit, syncBranch, syncTo)
	}
	if v.Push.Outcome != LeaseSyncPushed {
		t.Errorf("push outcome = %q, want %q", v.Push.Outcome, LeaseSyncPushed)
	}
	if len(v.Members) != 2 || v.Members[0].Alias != "webpool-7" || v.Members[1].Alias != "apipool-2" {
		t.Fatalf("members = %+v, want webpool-7 then apipool-2 (earliest acquired first, the source left out)", v.Members)
	}
	for _, m := range v.Members {
		if m.Outcome != LeaseSyncFastForwarded || m.From != syncFrom || m.To != syncTo {
			t.Errorf("member = %+v, want fast-forwarded %s..%s", m, syncFrom, syncTo)
		}
	}
	for _, c := range remote.sent("hqpool-3") {
		if strings.Contains(c, "merge --ff-only") {
			t.Errorf("the source was sent a fast-forward: %s", c)
		}
	}
	for _, host := range []string{"webpool-7", "apipool-2"} {
		for _, c := range remote.sent(host) {
			if strings.Contains(c, "push") {
				t.Errorf("member %s was sent a push: %s", host, c)
			}
		}
	}
}

// TestLeaseSync_SourceUncommitted_RefusedNamingFiles: zcp commits nothing
// (GF-2), so a source with uncommitted or untracked files is refused naming
// them, with the commit to make; nothing is pushed and no member is touched.
func TestLeaseSync_SourceUncommitted_RefusedNamingFiles(t *testing.T) {
	t.Parallel()
	gf, remote := newSyncFixture(t, syncBranch)
	remote.dirty["hqpool-3"] = " M app.txt\n?? notes.txt\n"

	_, err := LeaseSync(context.Background(), gf.deps, "hqpool-3")
	var pe *platform.PlatformError
	if !errors.As(err, &pe) || pe.Code != platform.ErrPrerequisiteMissing {
		t.Fatalf("err = %v, want a PREREQUISITE_MISSING refusal", err)
	}
	for _, want := range []string{"hqpool-3", "app.txt", "notes.txt"} {
		if !strings.Contains(pe.Message, want) {
			t.Errorf("refusal %q lacks %q", pe.Message, want)
		}
	}
	for _, want := range []string{"Commit", "zcp does not commit", "zerops_lease action=sync lease=hqpool-3"} {
		if !strings.Contains(pe.Suggestion, want) {
			t.Errorf("suggestion %q lacks %q", pe.Suggestion, want)
		}
	}
	for _, c := range remote.all() {
		if strings.Contains(c, "push") || strings.Contains(c, "merge --ff-only") || strings.Contains(c, "fetch") {
			t.Errorf("a refused sync ran %s", c)
		}
	}
	if got := remote.sent("webpool-7"); len(got) != 0 {
		t.Errorf("a refused sync reached a member: %v", got)
	}
}

// TestLeaseSync_BranchMain_Refused: main changes through review, never by a
// lease push — a lease of main (an empty branch is main) is refused before
// zcp reaches any container.
func TestLeaseSync_BranchMain_Refused(t *testing.T) {
	t.Parallel()
	for _, branch := range []string{"main", ""} {
		t.Run("branch "+strings.TrimSpace(branch+" "), func(t *testing.T) {
			t.Parallel()
			gf, remote := newSyncFixture(t, branch)
			_, err := LeaseSync(context.Background(), gf.deps, "hqpool-3")
			var pe *platform.PlatformError
			if !errors.As(err, &pe) || pe.Code != platform.ErrInvalidParameter {
				t.Fatalf("err = %v, want an INVALID_PARAMETER refusal", err)
			}
			if !strings.Contains(pe.Message, "main") || !strings.Contains(pe.Message, "hqpool-3") {
				t.Errorf("refusal %q should name the lease and main", pe.Message)
			}
			if !strings.Contains(pe.Suggestion, "zerops_lease action=acquire") {
				t.Errorf("suggestion %q should name the acquire of a branch of its own", pe.Suggestion)
			}
			if got := remote.all(); len(got) != 0 {
				t.Errorf("a sync of main reached a container: %v", got)
			}
		})
	}
}

// TestLeaseSync_NeverForcePushes: the source's push is a plain push of the
// branch to the same branch on origin — never --force, a force flag of any
// kind, a + refspec, a delete or a mirror — and a member's step only fetches
// and fast-forwards: no reset, rebase or checkout.
func TestLeaseSync_NeverForcePushes(t *testing.T) {
	t.Parallel()
	gf, remote := newSyncFixture(t, syncBranch)
	if _, err := LeaseSync(context.Background(), gf.deps, "hqpool-3"); err != nil {
		t.Fatalf("LeaseSync: %v", err)
	}
	var push string
	for _, c := range remote.sent("hqpool-3") {
		if strings.Contains(c, "push --porcelain") {
			push = c
		}
	}
	if push == "" {
		t.Fatalf("no push reached the source; sent %v", remote.sent("hqpool-3"))
	}
	if !strings.Contains(push, "origin 'refs/heads/feat-x:refs/heads/feat-x'") {
		t.Errorf("push %q should push refs/heads/feat-x to the same branch on origin", push)
	}
	if !strings.Contains(push, "--no-follow-tags") {
		t.Errorf("push %q sends the tags its commits carry too", push)
	}
	forced := regexp.MustCompile(`--force|--mirror|--delete|--prune| -f\b|'\+|\s\+refs`)
	if m := forced.FindString(push); m != "" {
		t.Errorf("push carries %q: %s", m, push)
	}
	var member string
	for _, c := range remote.sent("webpool-7") {
		if strings.Contains(c, "merge --ff-only") {
			member = c
		}
	}
	if member == "" {
		t.Fatalf("no fast-forward reached webpool-7; sent %v", remote.sent("webpool-7"))
	}
	if m := regexp.MustCompile(`git -C '/var/www' (reset|rebase|checkout|switch|restore|commit|push|stash|clean)\b|--force`).FindString(member); m != "" {
		t.Errorf("a member's step carries %q: %s", m, member)
	}
}

// TestLeaseSync_ReadOnlyGitCallsTakeNoOptionalLocks: every git call of a sync
// that only reads a checkout runs with GIT_OPTIONAL_LOCKS=0 (DP-4), so it
// writes nothing there; only the push, the fetch, the fast-forward and the
// upstream it sets write.
func TestLeaseSync_ReadOnlyGitCallsTakeNoOptionalLocks(t *testing.T) {
	t.Parallel()
	gf, remote := newSyncFixture(t, syncBranch)
	if _, err := LeaseSync(context.Background(), gf.deps, "hqpool-3"); err != nil {
		t.Fatalf("LeaseSync: %v", err)
	}
	call := regexp.MustCompile(`(GIT_OPTIONAL_LOCKS=0 )?git -C '/var/www' ([a-z-]+)`)
	writes := map[string]bool{"push": true, "fetch": true, "merge": true, "branch": true}
	seen := 0
	for _, c := range remote.all() {
		for _, m := range call.FindAllStringSubmatch(c, -1) {
			seen++
			if !writes[m[2]] && m[1] == "" {
				t.Errorf("read-only git %s runs without GIT_OPTIONAL_LOCKS=0: %s", m[2], c)
			}
			if writes[m[2]] && m[1] != "" {
				t.Errorf("git %s writes yet claims to read only: %s", m[2], c)
			}
		}
	}
	if seen == 0 {
		t.Fatal("a sync ran no git call in /var/www")
	}
}

// TestLeaseSync_MemberWithOwnCommits_LeftUntouched: a member whose branch has
// commits origin's lacks is never rebased or merged (zcp rewrites no history):
// it is left as it is, its own commits counted, with how to integrate them.
func TestLeaseSync_MemberWithOwnCommits_LeftUntouched(t *testing.T) {
	t.Parallel()
	gf, remote := newSyncFixture(t, syncBranch)
	remote.member["webpool-7"] = syncAnswer{out: "@@zcp-sync from " + syncOwn + "\n@@zcp-sync origin " + syncTo + "\n@@zcp-sync own 2\n"}

	v, err := LeaseSync(context.Background(), gf.deps, "hqpool-3")
	if err != nil {
		t.Fatalf("LeaseSync: %v", err)
	}
	m := syncMemberOf(t, v, "webpool-7")
	if m.Outcome != LeaseSyncHasOwnCommits || m.OwnCommits != 2 || m.From != syncOwn || m.To != "" {
		t.Errorf("member = %+v, want has-own-commits (2) left at %s", m, syncOwn)
	}
	for _, want := range []string{"2 commit(s)", "origin/" + syncBranch, "zerops_lease action=sync lease=webpool-7"} {
		if !strings.Contains(m.Note, want) {
			t.Errorf("note %q lacks %q", m.Note, want)
		}
	}
	for _, c := range remote.sent("webpool-7") {
		if strings.Contains(c, "@@zcp-devsup declaration") {
			t.Errorf("a member left as it was had its dev servers read: %s", c)
		}
	}
}

// TestLeaseSync_LocalChangesInTheWay_LeftUntouched: git refuses a
// fast-forward that would overwrite a local change, so the member is left as
// it is, named with the files the release guard's own read finds there.
func TestLeaseSync_LocalChangesInTheWay_LeftUntouched(t *testing.T) {
	t.Parallel()
	gf, remote := newSyncFixture(t, syncBranch)
	remote.member["webpool-7"] = syncAnswer{out: "@@zcp-sync from " + syncFrom + "\n@@zcp-sync origin " + syncTo + "\n" +
		"error: Your local changes to the following files would be overwritten by merge:\n\tapp.txt\nPlease commit your changes or stash them before you merge.\nAborting\n@@zcp-sync blocked 1\n"}
	remote.dirty["webpool-7"] = " M app.txt\n"

	v, err := LeaseSync(context.Background(), gf.deps, "hqpool-3")
	if err != nil {
		t.Fatalf("LeaseSync: %v", err)
	}
	m := syncMemberOf(t, v, "webpool-7")
	if m.Outcome != LeaseSyncLocalChangesInTheWay || m.From != syncFrom || m.To != "" {
		t.Errorf("member = %+v, want local-changes-in-the-way left at %s", m, syncFrom)
	}
	for _, want := range []string{"1 uncommitted or untracked file(s)", "app.txt", "zerops_lease action=sync lease=hqpool-3"} {
		if !strings.Contains(m.Note, want) {
			t.Errorf("note %q lacks %q", m.Note, want)
		}
	}
	read := false
	for _, c := range remote.sent("webpool-7") {
		if c == leaseCheckoutFilesCommand() {
			read = true
		}
	}
	if !read {
		t.Errorf("the checkout's files were not read; sent %v", remote.sent("webpool-7"))
	}
}

// A fast-forward git refuses for another reason (a lock another git holds) is
// no local change: the member fails, with what git said.
func TestLeaseSync_MemberFastForwardFailsOtherwise_NamedWithGitsWords(t *testing.T) {
	t.Parallel()
	gf, remote := newSyncFixture(t, syncBranch)
	remote.member["webpool-7"] = syncAnswer{out: "@@zcp-sync from " + syncFrom + "\n@@zcp-sync origin " + syncTo + "\n" +
		"fatal: Unable to create '/var/www/.git/index.lock': File exists.\n@@zcp-sync blocked 128\n"}
	v, err := LeaseSync(context.Background(), gf.deps, "hqpool-3")
	if err != nil {
		t.Fatalf("LeaseSync: %v", err)
	}
	m := syncMemberOf(t, v, "webpool-7")
	if m.Outcome != LeaseSyncFailed || !strings.Contains(m.Note, "index.lock") {
		t.Errorf("member = %+v, want failed naming git's index.lock", m)
	}
}

// TestLeaseSync_MemberNotFastForwarded_NamedNotFailed: every member zcp could
// not fast-forward is named with why, and never fails the sync — the push
// already happened.
func TestLeaseSync_MemberNotFastForwarded_NamedNotFailed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		answer   func(t *testing.T) syncAnswer
		outcome  string
		code     string
		wantNote []string
	}{
		{
			name: "unreachable",
			answer: func(t *testing.T) syncAnswer {
				t.Helper()
				return syncAnswer{err: sshFailure("ssh: connect to host webpool-7: Connection refused", exitError(t, 255))}
			},
			outcome:  LeaseSyncUnreachable,
			wantNote: []string{"over ssh", "zerops_lease action=status"},
		},
		{
			name:     "on another branch",
			answer:   func(*testing.T) syncAnswer { return syncAnswer{out: "@@zcp-sync head other\n"} },
			outcome:  LeaseSyncOnAnotherBranch,
			wantNote: []string{"other", syncBranch, "zerops_lease action=sync lease=hqpool-3"},
		},
		{
			name: "fetch without a credential",
			answer: func(t *testing.T) syncAnswer {
				t.Helper()
				return syncAnswer{err: sshFailure("fatal: could not read Username for 'https://github.com': terminal prompts disabled", exitError(t, 128))}
			},
			outcome:  LeaseSyncFailed,
			code:     platform.ErrGitTokenMissing,
			wantNote: []string{"GIT_TOKEN", "terminal prompts disabled"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gf, remote := newSyncFixture(t, syncBranch)
			remote.member["webpool-7"] = tt.answer(t)
			v, err := LeaseSync(context.Background(), gf.deps, "hqpool-3")
			if err != nil {
				t.Fatalf("LeaseSync: %v", err)
			}
			if v.Push.Outcome != LeaseSyncPushed {
				t.Errorf("push = %+v, want pushed", v.Push)
			}
			m := syncMemberOf(t, v, "webpool-7")
			if m.Outcome != tt.outcome || m.Code != tt.code {
				t.Errorf("member = %+v, want outcome %q code %q", m, tt.outcome, tt.code)
			}
			for _, want := range tt.wantNote {
				if !strings.Contains(m.Note, want) {
					t.Errorf("note %q lacks %q", m.Note, want)
				}
			}
		})
	}
}

// TestLeaseSync_PushRefused_NothingFastForwarded: a push origin refuses —
// origin moved on, or its rules refused the branch — or that cannot reach
// the source refuses the sync naming why, and no member is touched; never a
// retry with force.
// witness: internal/ops/lease_sync.go | 	case onHQ && stopped: → 	case stopped:
// witness: internal/ops/lease_sync.go | (topology.HQNotNow(summary) || topology.HQNotNow(output)) → topology.HQNotNow(output) && false
func TestLeaseSync_PushRefused_NothingFastForwarded(t *testing.T) {
	t.Parallel()
	ref := "refs/heads/" + syncBranch + ":refs/heads/" + syncBranch
	tests := []struct {
		name      string
		repo      string
		answer    func(t *testing.T) syncAnswer
		code      string
		wantMsg   []string
		wantSugg  []string
		notInSugg string
	}{
		{
			name: "origin moved on",
			answer: func(t *testing.T) syncAnswer {
				t.Helper()
				out := "@@zcp-sync commit " + syncTo + "\nTo " + syncRepo + "\n!\t" + ref + "\t[rejected] (fetch first)\nDone\n"
				return syncAnswer{out: out, err: sshFailure(out, exitError(t, 1))}
			},
			code:      platform.ErrGitPushNonFastForward,
			wantMsg:   []string{"hqpool-3", syncBranch, "fetch first"},
			wantSugg:  []string{"origin/" + syncBranch, "zerops_lease action=sync lease=hqpool-3"},
			notInSugg: "force",
		},
		{
			name: "HQ's rule refused the branch",
			repo: leaseHQRepo,
			answer: func(t *testing.T) syncAnswer {
				t.Helper()
				out := "@@zcp-sync commit " + syncTo + "\nTo " + leaseHQRepo + "\n!\t" + ref + "\t[remote rejected] (pre-receive hook declined)\nDone\n"
				return syncAnswer{out: out, err: sshFailure(out, exitError(t, 1))}
			},
			code:     platform.ErrPermissionDenied,
			wantMsg:  []string{"hqpool-3", "pre-receive hook declined"},
			wantSugg: []string{"HQ", "another Mate's open change"},
		},
		{
			name: "HQ has no room for the push now",
			repo: leaseHQRepo,
			answer: func(t *testing.T) syncAnswer {
				t.Helper()
				out := "@@zcp-sync commit " + syncTo + "\nTo " + leaseHQRepo + "\n!\t" + ref + "\t[remote rejected] (repo_unavailable: Git workspace is full, try again in a minute)\nDone\n"
				return syncAnswer{out: out, err: sshFailure(out, exitError(t, 1))}
			},
			code:      platform.ErrSSHDeployFailed,
			wantMsg:   []string{"hqpool-3", "Git workspace is full, try again in a minute"},
			wantSugg:  []string{"sync the same branch", "zerops_lease action=sync lease=hqpool-3"},
			notInSugg: "branch of your own",
		},
		{
			name: "a full repository in HQ",
			repo: leaseHQRepo,
			answer: func(t *testing.T) syncAnswer {
				t.Helper()
				out := "@@zcp-sync commit " + syncTo + "\nTo " + leaseHQRepo + "\n!\t" + ref + "\t[remote rejected] (storage_limit used_bytes=5261334938 proposed_bytes=5583457484 limit_bytes=5368709120)\nDone\n"
				return syncAnswer{out: out, err: sshFailure(out, exitError(t, 1))}
			},
			code:      platform.ErrPermissionDenied,
			wantMsg:   []string{"hqpool-3", syncBranch, "4.9 of 5 GiB", "5.2"},
			wantSugg:  []string{"Owner or Admin", "Change limit", "zerops_lease action=sync lease=hqpool-3"},
			notInSugg: "branch of your own",
		},
		{
			name: "a push that goes over HQ's limit by a few bytes",
			repo: leaseHQRepo,
			answer: func(t *testing.T) syncAnswer {
				t.Helper()
				out := "@@zcp-sync commit " + syncTo + "\nTo " + leaseHQRepo + "\n!\t" + ref + "\t[remote rejected] (storage_limit used_bytes=5368709119 proposed_bytes=5368709121 limit_bytes=5368709120)\nDone\n"
				return syncAnswer{out: out, err: sshFailure(out, exitError(t, 1))}
			},
			code:     platform.ErrPermissionDenied,
			wantMsg:  []string{"4.9 of 5 GiB", "5.1"},
			wantSugg: []string{"Change limit"},
		},
		{
			name: "HQ's storage does not answer",
			repo: leaseHQRepo,
			answer: func(t *testing.T) syncAnswer {
				t.Helper()
				out := "@@zcp-sync commit " + syncTo + "\nTo " + leaseHQRepo + "\n!\t" + ref + "\t[remote rejected] (storage_unavailable)\nDone\n"
				return syncAnswer{out: out, err: sshFailure(out, exitError(t, 1))}
			},
			code:      platform.ErrSSHDeployFailed,
			wantMsg:   []string{"hqpool-3", "HQ cannot take branch", "storage_unavailable"},
			wantSugg:  []string{"sync the same branch", "zerops_lease action=sync lease=hqpool-3"},
			notInSugg: "branch of your own",
		},
		{
			name: "another host's words for a full repository",
			answer: func(t *testing.T) syncAnswer {
				t.Helper()
				out := "@@zcp-sync commit " + syncTo + "\nTo " + syncRepo + "\n!\t" + ref + "\t[remote rejected] (storage_limit used_bytes=5261334938 proposed_bytes=5583457484 limit_bytes=5368709120)\nDone\n"
				return syncAnswer{out: out, err: sshFailure(out, exitError(t, 1))}
			},
			code:      platform.ErrPermissionDenied,
			wantMsg:   []string{"Origin refused branch"},
			wantSugg:  []string{"Origin's own rules"},
			notInSugg: "change limit",
		},
		{
			name: "HQ's box does not answer the push now",
			repo: leaseHQRepo,
			answer: func(t *testing.T) syncAnswer {
				t.Helper()
				out := "@@zcp-sync commit " + syncTo + "\nTo " + leaseHQRepo + "\n!\t" + ref + "\t[remote rejected] (repo_unavailable: The repository's box did not answer, try again in a minute)\nDone\n"
				return syncAnswer{out: out, err: sshFailure(out, exitError(t, 1))}
			},
			code:      platform.ErrSSHDeployFailed,
			wantMsg:   []string{"hqpool-3", "HQ cannot take branch", "did not answer"},
			wantSugg:  []string{"sync the same branch", "zerops_lease action=sync lease=hqpool-3"},
			notInSugg: "branch of your own",
		},
		{
			name: "HQ does not serve the repository before the push",
			repo: leaseHQRepo,
			answer: func(t *testing.T) syncAnswer {
				t.Helper()
				out := "@@zcp-sync commit " + syncTo + "\nremote: repo_unavailable: The repository's box did not answer, try again in a minute\nfatal: unable to access '" + leaseHQRepo + "/': The requested URL returned error: 503\n"
				return syncAnswer{out: out, err: sshFailure(out, exitError(t, 128))}
			},
			code:      platform.ErrSSHDeployFailed,
			wantMsg:   []string{"hqpool-3", "HQ cannot take branch"},
			wantSugg:  []string{"sync the same branch"},
			notInSugg: "url",
		},
		{
			name: "the source does not answer ssh",
			answer: func(t *testing.T) syncAnswer {
				t.Helper()
				return syncAnswer{err: sshFailure("ssh: Could not resolve hostname hqpool-3", exitError(t, 255))}
			},
			code:     platform.ErrSSHDeployFailed,
			wantMsg:  []string{"hqpool-3"},
			wantSugg: []string{"ssh"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gf, remote := newSyncFixture(t, syncBranch)
			if tt.repo != "" {
				gf.deps.HQAddress = func() string { return leaseHQURL }
				for _, alias := range []string{"hqpool-3", "webpool-7"} {
					rec, err := loadLeaseRecord(gf.stateDir, alias)
					if err != nil {
						t.Fatal(err)
					}
					rec.Repo = tt.repo
					if err := writeLeaseRecord(gf.stateDir, rec); err != nil {
						t.Fatal(err)
					}
				}
			}
			a := tt.answer(t)
			remote.push = &a
			_, err := LeaseSync(context.Background(), gf.deps, "hqpool-3")
			var pe *platform.PlatformError
			if !errors.As(err, &pe) || pe.Code != tt.code {
				t.Fatalf("err = %v, want a %s refusal", err, tt.code)
			}
			for _, want := range tt.wantMsg {
				if !strings.Contains(pe.Message, want) {
					t.Errorf("message %q lacks %q", pe.Message, want)
				}
			}
			for _, want := range tt.wantSugg {
				if !strings.Contains(pe.Suggestion, want) {
					t.Errorf("suggestion %q lacks %q", pe.Suggestion, want)
				}
			}
			if tt.notInSugg != "" && strings.Contains(strings.ToLower(pe.Suggestion), tt.notInSugg) {
				t.Errorf("suggestion %q mentions %q", pe.Suggestion, tt.notInSugg)
			}
			if got := remote.sent("webpool-7"); len(got) != 0 {
				t.Errorf("a refused push reached a member: %v", got)
			}
		})
	}
}

// A source whose checkout is not on the lease's branch is refused naming the
// branch it is on: zcp pushes the lease's branch only. The way back is a git
// command the agent can run, in a Mate and without one.
// witness: internal/ops/lease_sync.go | "`zcp git %s %s`" → "`git -C %s %s`"
func TestLeaseSync_SourceNotOnItsBranch_Refused(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		mate bool
	}{
		{name: "standalone"},
		{name: "a Mate", mate: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gf, remote := newSyncFixture(t, syncBranch)
			gf.deps.MateEnabled = tt.mate
			gf.deps.Env = func(string) (string, bool) { return "bearer", true }
			remote.push = &syncAnswer{out: "@@zcp-sync head other\n"}
			_, err := LeaseSync(context.Background(), gf.deps, "hqpool-3")
			var pe *platform.PlatformError
			if !errors.As(err, &pe) || pe.Code != platform.ErrPrerequisiteMissing {
				t.Fatalf("err = %v, want a PREREQUISITE_MISSING refusal", err)
			}
			for _, want := range []string{"hqpool-3", "other", syncBranch} {
				if !strings.Contains(pe.Message, want) {
					t.Errorf("refusal %q lacks %q", pe.Message, want)
				}
			}
			if call := "zcp git hqpool-3 checkout " + syncBranch; !strings.Contains(pe.Suggestion, call) {
				t.Errorf("suggestion %q lacks %q", pe.Suggestion, call)
			}
			if got := remote.sent("webpool-7"); len(got) != 0 {
				t.Errorf("a refused sync reached a member: %v", got)
			}
		})
	}
}

// A zcp without ssh into its leases cannot read or push one: refused, and a
// lease zcp holds no record of is refused as release refuses it.
func TestLeaseSync_NoSSHOrNoRecord_Refused(t *testing.T) {
	t.Parallel()
	gf, _ := newSyncFixture(t, syncBranch)
	gf.deps.SSH = nil
	_, err := LeaseSync(context.Background(), gf.deps, "hqpool-3")
	var pe *platform.PlatformError
	if !errors.As(err, &pe) || pe.Code != platform.ErrPrerequisiteMissing || !strings.Contains(pe.Message, "ssh") {
		t.Errorf("without ssh: err = %v, want a PREREQUISITE_MISSING refusal naming ssh", err)
	}
	gf, _ = newSyncFixture(t, syncBranch)
	_, err = LeaseSync(context.Background(), gf.deps, "hqpool-9")
	if !errors.As(err, &pe) || pe.Code != platform.ErrInvalidParameter || !strings.Contains(pe.Message, "hqpool-9") {
		t.Errorf("no record: err = %v, want an INVALID_PARAMETER refusal naming hqpool-9", err)
	}
}

// syncDevServers is a member's dev servers: web watches the code through the
// supervisor, api has no watch — its command's own watcher reloads it, as the
// declaration's contract says — worker is stopped, hq belongs to another
// part, and crew-ada is a runtime entry (`ctl run`), which no declaration
// covers.
const syncDevServers = `{"version":"v9.400.0","formats":[1],"capabilities":["env"]}
@@zcp-devsup version 0
{"format":1,"servers":{"web":{"source":"declared","desired":"running","status":"running"},"api":{"source":"declared","desired":"running","status":"running"},"worker":{"source":"declared","desired":"stopped","status":"stopped"},"crew-ada":{"source":"runtime","desired":"running","status":"running","command":"bun run dev","cwd":".","port":4100}}}
@@zcp-devsup status 0
@@zcp-devsup listen 0
{"version":1,"servers":[{"name":"web","port":3000,"command":"npm run dev","watch":{"paths":["src"]}},{"name":"api","port":3001,"command":"vite --host 0.0.0.0"},{"name":"worker","command":"node worker.js"},{"name":"hq","port":8080,"command":"go run .","service":"hqpool"}]}
@@zcp-devsup declaration 0
`

// TestLeaseSync_FastForwardedMember_NamesOnlyServersNothingReloads: a
// declared server reloads by itself — with a watch the supervisor restarts it
// on a change under its paths, without one its command's own watcher (vite,
// --watch) does, as the declaration's contract says — so a fast-forward names
// none of them as keeping the old code, nor suggests restarting one (a
// measured sync named a Vite server that had already served the new file). A
// runtime entry is covered by no declaration: nothing zcp knows of reloads
// it, so it is named with its restart. A member that did not move reads none.
func TestLeaseSync_FastForwardedMember_NamesOnlyServersNothingReloads(t *testing.T) {
	t.Parallel()
	gf, remote := newSyncFixture(t, syncBranch, syncRecord("apipool", "svc-api", 2, syncBranch, "2026-10-24T10:00:02Z"))
	remote.devsup["webpool-7"] = syncDevServers
	remote.devsup["apipool-2"] = syncDevServers
	remote.member["apipool-2"] = syncAnswer{out: "@@zcp-sync from " + syncTo + "\n@@zcp-sync origin " + syncTo + "\n@@zcp-sync up-to-date\n"}

	v, err := LeaseSync(context.Background(), gf.deps, "hqpool-3")
	if err != nil {
		t.Fatalf("LeaseSync: %v", err)
	}
	web := syncMemberOf(t, v, "webpool-7")
	if !slices.Equal(web.UnwatchedServers, []string{"crew-ada"}) {
		t.Errorf("webpool-7 unwatched = %v, want [crew-ada] (web watches, api's own watcher reloads it, worker is stopped, hq is hqpool's)", web.UnwatchedServers)
	}
	for _, name := range []string{"api", "web"} {
		if strings.Contains(web.Note, "name=\""+name+"\"") {
			t.Errorf("note %q names a restart of %s, which reloads by itself", web.Note, name)
		}
	}
	if !strings.Contains(web.Note, `zerops_dev_server action=restart hostname="webpool-7" name="crew-ada"`) {
		t.Errorf("note %q should name crew-ada's restart", web.Note)
	}
	api := syncMemberOf(t, v, "apipool-2")
	if api.Outcome != LeaseSyncUpToDate || api.From != syncTo || api.To != syncTo || len(api.UnwatchedServers) != 0 {
		t.Errorf("apipool-2 = %+v, want up-to-date at %s naming no server", api, syncTo)
	}
	for _, c := range remote.sent("apipool-2") {
		if strings.Contains(c, "@@zcp-devsup declaration") {
			t.Errorf("a member that did not move had its dev servers read: %s", c)
		}
	}
}

// TestLeaseSync_ReportsEachStepsMilliseconds: the result carries how long the
// source's check, the push, each member and the whole sync took (the input to
// measuring a crossing).
func TestLeaseSync_ReportsEachStepsMilliseconds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		gf, remote := newSyncFixture(t, syncBranch)
		remote.delay = 15 * time.Millisecond
		v, err := LeaseSync(context.Background(), gf.deps, "hqpool-3")
		if err != nil {
			t.Fatalf("LeaseSync: %v", err)
		}
		if v.CheckMillis < 15 || v.Push.Millis < 15 {
			t.Errorf("check %d ms, push %d ms; want each at least the 15 ms its ssh call took", v.CheckMillis, v.Push.Millis)
		}
		m := syncMemberOf(t, v, "webpool-7")
		if m.Millis < 15 {
			t.Errorf("webpool-7 took %d ms, want at least 15", m.Millis)
		}
		if v.Millis < v.CheckMillis+v.Push.Millis+m.Millis {
			t.Errorf("total %d ms is less than its steps (%d + %d + %d)", v.Millis, v.CheckMillis, v.Push.Millis, m.Millis)
		}
	})
}

// syncDevsupRemote is a syncRemote whose leases in containers run zcp-devsup:
// their supervisor's commands and the read of their zerops.yaml go to the
// container, every git command to the script.
type syncDevsupRemote struct {
	*syncRemote
	containers map[string]*devservertest.Container
}

func (r syncDevsupRemote) ExecSSH(ctx context.Context, host, command string) ([]byte, error) {
	if c, ok := r.containers[host]; ok && (strings.Contains(command, "@@zcp-devsup") || strings.Contains(command, "@@zcp-file")) {
		return c.ExecSSH(ctx, host, command)
	}
	return r.syncRemote.ExecSSH(ctx, host, command)
}

// TestLeaseSync_FastForwardChangedDeclaration_SendsOverlayThenReloads: a
// fast-forward is zcp's own change to a lease's checkout, as an acquire's
// checkout is, so when it changes .zcp/dev-servers.json zcp has the lease's
// supervisor take it in the same call — the overlay first, when it
// changed, then a reload, which starts an added server — and says so. The
// servers that started or restarted on the new code are not named as keeping
// the old one; a declaration the fast-forward left alone reloads nothing, and
// one that cannot be read is named, never reloaded.
func TestLeaseSync_FastForwardChangedDeclaration_SendsOverlayThenReloads(t *testing.T) {
	t.Parallel()
	const servers = `"servers":[{"name":"web","port":3000,"command":"pnpm dev"},{"name":"admin","port":4200,"command":"pnpm admin"}]}`
	tests := []struct {
		name          string
		decl          string
		yaml          string // the checkout's zerops.yaml, "" for none naming a part
		changed       bool   // the fast-forward changed the declaration
		wantEnv       map[string]string
		wantReloaded  bool
		wantUnwatched []string
		wantNote      []string
	}{
		{name: "a value pointing at hq and a server added", decl: `{"version":1,` + servers, changed: true,
			yaml:    "zerops:\n  - setup: webpool\n    run:\n      envVariables:\n        HQ_HOST: hqstage\n",
			wantEnv: map[string]string{"HQ_HOST": nodeHostnameOf(groupHQPool, 3)}, wantReloaded: true, wantNote: []string{".zcp/dev-servers.json", "HQ_HOST", "admin"}},
		// web has no watch: its command's own watcher reloads it, so it is
		// never named as keeping the old code.
		{name: "a server added", decl: `{"version":1,` + servers, changed: true,
			wantReloaded: true, wantNote: []string{".zcp/dev-servers.json", "admin"}},
		{name: "the declaration left alone", decl: `{"version":1,` + servers},
		// Which servers watch is unknown while the file cannot be read, so
		// none is named as keeping the old code.
		{name: "a declaration that cannot be read", decl: `{"version":1,"servers":[{"name":"web","port":3000}]}`, changed: true,
			wantNote: []string{".zcp/dev-servers.json", "cannot"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gf, remote := newSyncFixture(t, syncBranch)
			c := devservertest.NewSupervised(tt.decl)
			if tt.yaml != "" {
				c.YAML = tt.yaml
			}
			gf.deps.PoolParts = rewireParts
			delete(c.Servers, "admin") // the supervisor still runs the declaration from before the fast-forward
			if c.Servers["web"] == nil {
				c.Servers["web"] = &devsup.ServerState{Source: devsup.SourceDeclared, Desired: devsup.DesiredRunning, Status: devsup.StatusRunning, Pid: 801}
			}
			gf.deps.SSH = syncDevsupRemote{syncRemote: remote, containers: map[string]*devservertest.Container{"webpool-7": c}}
			if tt.changed {
				remote.member["webpool-7"] = syncAnswer{out: syncMemberFastForwarded(syncFrom, syncTo) + "@@zcp-sync declaration\n"}
			}

			v, err := LeaseSync(context.Background(), gf.deps, "hqpool-3")
			if err != nil {
				t.Fatalf("LeaseSync: %v", err)
			}

			m := syncMemberOf(t, v, "webpool-7")
			if m.Outcome != LeaseSyncFastForwarded || m.Reloaded != tt.wantReloaded {
				t.Errorf("member = %+v, want fast-forwarded, reloaded=%v", m, tt.wantReloaded)
			}
			cmds := c.Sent()
			env, reload := firstSent(cmds, "zcp-devsup ctl 'env'"), firstSent(cmds, "zcp-devsup ctl 'reload'")
			switch {
			case tt.wantReloaded && reload < 0:
				t.Errorf("no reload was sent: %v", cmds)
			case !tt.wantReloaded && reload >= 0:
				t.Errorf("a reload was sent: %v", cmds)
			case tt.wantEnv != nil && (env < 0 || env > reload):
				t.Errorf("ctl env (%d) must come before the reload (%d): %v", env, reload, cmds)
			case tt.wantEnv == nil && env >= 0:
				t.Errorf("ctl env was sent with no overlay change: %v", cmds)
			}
			if tt.wantEnv != nil && !maps.Equal(c.Overlay(), tt.wantEnv) {
				t.Errorf("overlay = %v, want %v", c.Overlay(), tt.wantEnv)
			}
			if tt.wantReloaded && c.Status("admin") != devsup.StatusRunning {
				t.Errorf("admin = %q, want started by the reload", c.Status("admin"))
			}
			if !slices.Equal(m.UnwatchedServers, tt.wantUnwatched) {
				t.Errorf("unwatched = %v, want %v", m.UnwatchedServers, tt.wantUnwatched)
			}
			for _, want := range tt.wantNote {
				if !strings.Contains(m.Note, want) {
					t.Errorf("note %q lacks %q", m.Note, want)
				}
			}
		})
	}
}

// installingRemote is syncRemote whose webpool-7, once fast-forwarded, says why
// its install is behind, and answers the checkout's read, an install and the
// start of its supervisor.
type installingRemote struct {
	*syncRemote
	behind, holds string
}

func (r *installingRemote) ExecSSH(ctx context.Context, host, command string) ([]byte, error) {
	out, err := r.syncRemote.ExecSSH(ctx, host, command)
	switch {
	case host != "webpool-7", strings.Contains(command, "@@zcp-devsup status"):
	case strings.Contains(command, "merge --ff-only"):
		if r.behind != "" && strings.Contains(command, leaseInstalledRead(syncBranch)) {
			out = append(out, leaseInstalledMarker+r.behind+"\n"...)
		}
	case strings.Contains(command, "@@zcp-devsup declaration"):
		return []byte(r.holds), nil
	default:
		return acquireContainer("", "", nil, "@@zcp-devsup check 2\n@@zcp-devsup started 0\n")(host, command)
	}
	return out, err
}

// witness: internal/ops/lease_sync.go | if why := checkoutUninstalled(string(out)); why != "" { → if why := ""; why != "" {
// witness: internal/ops/lease_sync.go | if !copied.holdFinishing(d.StateDir, repo, branch) { → if false {
// witness: internal/ops/lease_sync.go | d.NewApp = why == leaseNotInstalled → d.NewApp = false
func TestLeaseSync_LPDepsSync_InstallsWhatTheBroughtLockFilesName(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		behind, holds, note string
		busy, installs      bool
	}{
		"other lock files":                {behind: leaseLocksChanged, note: "changed this copy's lock files", installs: true},
		"the same lock files":             {},
		"after an install that failed":    {behind: leaseNotInstalled, note: "did not end well", installs: true},
		"a new app's install that failed": {behind: leaseNotInstalled, holds: "manifest package.json\n" + checkoutHolding("npm", "", "", ""), note: "did not end well", installs: true},
		"another call is installing":      {behind: leaseLocksChanged, busy: true, note: "still installing"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gf, remote := newSyncFixture(t, syncBranch)
			gf.deps.SSH = &installingRemote{syncRemote: remote, behind: tt.behind, holds: cmp.Or(tt.holds, checkoutHolding("npm", "package-lock.json", "", ""))}
			if tt.busy {
				release, err := lockLeaseFileWithin(leaseFinishingLockPath(gf.stateDir, syncRepo, syncBranch, groupWebPool), 0)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}

			v, err := LeaseSync(context.Background(), gf.deps, "hqpool-3")
			if err != nil {
				t.Fatalf("LeaseSync: %v", err)
			}

			m := syncMemberOf(t, v, "webpool-7")
			if m.Outcome != LeaseSyncFastForwarded || (m.Prepare != nil) != tt.installs {
				t.Errorf("webpool-7 = %+v, want fast-forwarded, installed: %v", m, tt.installs)
			}
			if !strings.Contains(m.Note, tt.note) || (tt.note == "") != (m.Note == "") {
				t.Errorf("note %q, want it to say %q", m.Note, tt.note)
			}
			sent := remote.sent("webpool-7")
			install, servers := commandIndex(sent, "npm install"), commandIndex(sent, "zcp-devsup run")
			if tt.installs != (install >= 0 && servers > install) {
				t.Errorf("install at %d, servers at %d; want the servers after the install: %v", install, servers, tt.installs)
			}
		})
	}
}

// LP-SYNC-LOCKNAME — Only a file whose whole name is a lock file's gives way to the
// committed one: a file of the agent's that ends in such a name stops the sync
// as any other does, and what lies under an old set-aside name stays.
// witness: internal/ops/lease_sync.go | shellQuote(":(glob)**/"+name) → shellQuote("*"+name)
// witness: internal/ops/lease_sync.go | `".zcp-aside.$$"` → `".zcp-aside"`
func TestLeaseSyncScript_LPSyncLockname_AFileOfTheAgentsIsNeverWrittenOver(t *testing.T) {
	t.Parallel()
	sc := newSyncClones(t)
	write := func(alias, file, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(sc.dirs[alias], file), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(alias, file string) string {
		body, err := os.ReadFile(filepath.Join(sc.dirs[alias], file))
		if err != nil {
			return err.Error()
		}
		return string(body)
	}
	write("webpool-7", "my-package-lock.json", "the agent's own")
	write("apipool-2", "package-lock.json", "written by the install")
	write("apipool-2", "package-lock.json.zcp-aside", "the agent's own")
	write("hqpool-3", "package-lock.json", "committed")
	sc.commit(t, "hqpool-3", "my-package-lock.json", "committed")

	v := sc.syncFromHQ(t)

	if got := read("webpool-7", "my-package-lock.json"); got != "the agent's own" || sc.head(t, "webpool-7") != sc.mainSHA {
		t.Errorf("webpool-7's my-package-lock.json is %q, want the agent's: %+v", got, v)
	}
	if got := read("apipool-2", "package-lock.json"); got != "committed" {
		t.Errorf("apipool-2's package-lock.json is %q, want the committed one: %+v", got, v)
	}
	if got := read("apipool-2", "package-lock.json.zcp-aside"); got != "the agent's own" {
		t.Errorf("apipool-2's package-lock.json.zcp-aside is %q, want the agent's", got)
	}
}
