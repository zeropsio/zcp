// Tests for: tools/hq_dev_git.go — a Mate's start and every new Git
// credential HQ sends keep each wired dev service's git on this Mate's HQ.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// mateStart is the Mate's start as it reaches the pair's dev service.
func (l *hqLab) mateStart() []string {
	l.t.Helper()
	l.snapshotMate(l.t.Context())
	lines, _ := startDevGit(l.t.Context(), l.hq.client(), l.ssh, l.rt, l.stateDir, lazySelf(func() hq.MateRead {
		return hqIdentity(l.rt).ReadMate(hq.MatePartRepos)
	}))
	return lines
}

// devGitDeps is the lab's Mate as its service reaches it.
func (l *hqLab) devGitDeps(ctx context.Context) (devGitDeps, bool) {
	l.snapshotMate(ctx)
	return devGitDeps{client: l.mock, httpClient: l.hq.client(), ssh: l.ssh, rt: l.rt, stateDir: l.stateDir}, true
}

// TestMateService_AStartThatDidNotSettleIsTakenAgainOnlyOnceItsWaitIsOver: HQ
// does not say how the pair's code is kept at the Mate's start, so the start
// is taken again — not at every look, which would reach the dev service every
// few seconds while it stays stopped, but once the wait after it is over.
func TestMateService_AStartThatDidNotSettleIsTakenAgainOnlyOnceItsWaitIsOver(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.wire()
	if err := workflow.UpdateServiceMeta(lab.stateDir, "appdev", func(m *workflow.ServiceMeta) error {
		m.HQ.Origin = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	started := time.Date(2026, 10, 26, 20, 0, 0, 0, time.UTC)
	ticks := make(chan time.Time, 2)
	ticks <- started.Add(devGitLookEvery)
	ticks <- started.Add(hqWaitBackoff)
	close(ticks)
	var sessions []int
	deps := func(ctx context.Context) (devGitDeps, bool) {
		lab.ssh.mu.Lock()
		sessions = append(sessions, len(lab.ssh.commands))
		lab.ssh.mu.Unlock()
		d, ok := lab.devGitDeps(ctx)
		if len(sessions) == 1 {
			lab.hq.answerMate(nil)
		}
		return d, ok
	}

	stateRead := make(chan hq.MateRead, 1)
	stateRead <- hqIdentity(lab.rt).ReadMate(hq.MatePartRepos, hq.MatePartChanges, hq.MatePartInventoryBranches)
	keepMateDevGit(t.Context(), deps, started, devGitRetryClock{ticks, func(bool) {}}, stateRead, func(string) {})

	if sessions[2] != sessions[1] {
		t.Errorf("a look within the wait reached the dev service %d time(s)", sessions[2]-sessions[1])
	}
	if lab.meta().HQ.Origin == nil {
		t.Error("the start taken again once the wait was over did not record how the code is kept")
	}
}

// witness: internal/tools/hq_dev_git.go | clock.arm(!idle) → clock.arm(true)
func TestMateService_SettledGitStopsItsClockUntilAStateChangeNeedsARetry(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.wire()
	ticks := make(chan time.Time)
	receipts := make(chan bool, 2)
	stateRead := make(chan hq.MateRead, 1)
	stateRead <- hqIdentity(lab.rt).ReadMate(hq.MatePartRepos, hq.MatePartChanges, hq.MatePartInventoryBranches)
	clock := devGitRetryClock{ticks, func(armed bool) {
		if len(receipts) == 0 {
			// A read handed after the start names an origin connected while the dev service is down.
			lab.hq.keepOn(hq.RepoOrigin{URL: "https://github.com/acme/app", Mode: hq.OriginOnGitHub})
			lab.snapshotMate(t.Context())
			stateRead <- hqIdentity(lab.rt).ReadMate(hq.MatePartRepos, hq.MatePartChanges, hq.MatePartInventoryBranches)
		}
		receipts <- armed
	}}
	firstLook := true
	deps := func(ctx context.Context) (devGitDeps, bool) {
		if firstLook {
			firstLook = false
			return lab.devGitDeps(ctx)
		}
		d, ok := lab.devGitDeps(ctx)
		d.ssh = &unansweringSSH{}
		close(ticks)
		return d, ok
	}

	keepMateDevGit(t.Context(), deps, time.Now(), clock, stateRead, func(string) {})
	close(receipts)
	for _, step := range []struct {
		after string
		armed bool
	}{{"the wired pair settled", false}, {"the changed wiring could not reach the dev service", true}} {
		if got, ok := <-receipts; !ok || got != step.armed {
			t.Fatalf("after %s: retry clock armed = %t (receipt = %t), want %t", step.after, got, ok, step.armed)
		}
	}
}

// TestMateService_HWRefused_NoClockAsksForARefusedMate: HQ refuses a project it
// holds no Mate of (403 not_a_mate). The start waits for the next read of the
// Mate's state, which its link's opening hands over, and settles by it; no
// clock asks HQ meanwhile.
// witness: internal/tools/hq_dev_git.go | refused = hqRefused(read.Err()) → refused = false
func TestMateService_HWRefused_NoClockAsksForARefusedMate(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.wire()
	if err := workflow.UpdateServiceMeta(lab.stateDir, "appdev", func(m *workflow.ServiceMeta) error {
		m.HQ.Origin = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	read := func() hq.MateRead {
		return hqIdentity(lab.rt).ReadMate(hq.MatePartRepos, hq.MatePartChanges, hq.MatePartInventoryBranches)
	}
	stateRead := make(chan hq.MateRead, 1)
	answered := read()
	if err := answered.Err(); err != nil {
		t.Fatal(err)
	}
	stateRead <- hq.MateRead{Kind: hq.MateUnreadable, Cause: &hq.RefusedError{Status: http.StatusForbidden, Code: "not_a_mate"}}
	ticks := make(chan time.Time)
	var armed []bool
	clock := devGitRetryClock{ticks, func(on bool) { armed = append(armed, on) }}
	looks, atRefusal := 0, 0
	deps := func(ctx context.Context) (devGitDeps, bool) {
		if looks++; looks == 1 {
			stateRead <- answered
		} else {
			atRefusal = len(armed)
			close(ticks)
		}
		return lab.devGitDeps(ctx)
	}

	keepMateDevGit(t.Context(), deps, time.Now(), clock, stateRead, func(string) {})

	if atRefusal != 1 || len(armed) != 1 || armed[0] {
		t.Errorf("the retry clock was armed %v (%d of them at the refusal), want it stopped once, there", armed, atRefusal)
	}
	if lab.meta().HQ.Origin == nil {
		t.Error("the read after the refusal did not settle the start")
	}
}

// TestRepositoryPass_APairARefusedPushMarkedKeepsItsBackoffAfterANewCredential:
// a new credential takes a configured pair outside the pass's backoff, since
// renewing it is one write. A pair a refused push marked is wired again
// instead — asking HQ for its repository — so it keeps the backoff: passes
// that agent tool calls drive in a burst ask HQ once.
func TestRepositoryPass_APairARefusedPushMarkedKeepsItsBackoffAfterANewCredential(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.wire()
	degradeGitPushStateToBroken(lab.stateDir, "appdev", lab.hq.url+"/git/"+labOrg+"/"+labApp+"/appdev.git")
	lab.relink("sent-on-the-next-link")
	lab.hq.answerWith(http.StatusBadGateway, "bad_gateway", 100, func(r *http.Request) bool { return r.URL.Path == "/api/mate/repos" })
	elapseHQBackoff(t, lab.stateDir)

	lab.wire()
	first := lab.hq.callCount("POST /api/mate/repos")
	lab.wire()

	if got := lab.hq.callCount("POST /api/mate/repos"); got != first {
		t.Errorf("a pass inside the backoff asked HQ for the repository again: %d calls, want %d", got, first)
	}
}

// TestDevService_ARemoteThatIsNotItsHQRepositoryIsNeverMoved: a record naming
// a remote that is not on the Mate's HQ — a GitHub repository an adopt found,
// another git host — is the person's, and its origin stays.
func TestDevService_ARemoteThatIsNotItsHQRepositoryIsNeverMoved(t *testing.T) {
	t.Parallel()
	for _, remote := range []string{
		"https://github.com/acme/app.git",
		"https://git.example.invalid/git/another-app/appdev.git",
	} {
		t.Run(remote, func(t *testing.T) {
			t.Parallel()
			lab := newHQLab(t)
			lab.wire()
			lab.git("remote", "set-url", "origin", remote)
			if err := workflow.UpdateServiceMeta(lab.stateDir, "appdev", func(m *workflow.ServiceMeta) error {
				m.RemoteURL = remote
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			degradeGitPushStateToBroken(lab.stateDir, "appdev", remote)

			lab.mateStart()
			lab.developStart()

			if got := lab.git("remote", "get-url", "origin"); got != remote {
				t.Errorf("origin = %q, want %q kept", got, remote)
			}
			if got := lab.meta().RemoteURL; got != remote {
				t.Errorf("the record's remote = %q, want %q kept", got, remote)
			}
		})
	}
}

// HW-OLDSTORE — A pair record from before the change ledger, its change, branch and words still on it, is read at the Mate's start and at develop's: the pair stays wired to its repository in HQ and its checkout stays on that repository. Breaks: a Mate whose stored records are old starts with its dev services wired to nothing.
// witness: internal/workflow/service_meta.go | if err := json.Unmarshal(data, &meta); err != nil { → dec := json.NewDecoder(strings.NewReader(string(data))); dec.DisallowUnknownFields(); if err := dec.Decode(&meta); err != nil {
func TestMateStart_HWOldStore(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.wire()
	origin, wired := lab.git("remote", "get-url", "origin"), lab.meta()
	path := filepath.Join(lab.stateDir, "services", "appdev.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	pair, ok := record["hq"].(map[string]any)
	if !ok {
		t.Fatalf("the wired pair's record holds no hq: %s", data)
	}
	pair["change"], pair["branch"] = 7, "fix-login"
	pair["changeDescription"] = map[string]any{"text": "the words", "change": 7}
	if data, err = json.Marshal(record); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	lab.mateStart()
	lab.developStart()

	if got := lab.git("remote", "get-url", "origin"); got != origin {
		t.Errorf("origin = %q after a start on an old record, want %q kept", got, origin)
	}
	if got := lab.meta(); got.HQ == nil || got.HQ.AppID != wired.HQ.AppID || got.HQ.Repo != wired.HQ.Repo || got.RemoteURL != wired.RemoteURL {
		t.Errorf("the pair is recorded at %+v, %q after a start on an old record, want %+v, %q", got.HQ, got.RemoteURL, wired.HQ, wired.RemoteURL)
	}
}

// unansweringSSH stands in for a dev service that never answers: it records
// how long each command was given and fails it.
type unansweringSSH struct {
	ops.SSHDeployer
	mu     sync.Mutex
	within []time.Duration
}

func (d *unansweringSSH) ExecSSH(ctx context.Context, _, _ string) ([]byte, error) {
	deadline, ok := ctx.Deadline()
	d.mu.Lock()
	defer d.mu.Unlock()
	if !ok {
		d.within = append(d.within, -1)
	} else {
		d.within = append(d.within, time.Until(deadline))
	}
	return nil, errors.New("the dev service does not answer")
}

// TestMateService_EveryCommandOnADevServiceIsBounded: a dev service that
// does not answer holds the Mate's service — and the pair's lock — for
// devGitSSHWithin at most, never for an SSH session's own long bound, so the
// credential keeps following for every other pair.
func TestMateService_EveryCommandOnADevServiceIsBounded(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.wire()
	ssh := &unansweringSSH{}
	ticks := make(chan time.Time)
	close(ticks)
	deps := func(ctx context.Context) (devGitDeps, bool) {
		d, ok := lab.devGitDeps(ctx)
		d.ssh = ssh
		return d, ok
	}

	client := lab.hq.http
	transport := client.Transport.(*http.Transport).Clone()
	transport.DisableKeepAlives = true
	client.Transport = transport
	synctest.Test(t, func(t *testing.T) {
		stateRead := make(chan hq.MateRead, 1)
		stateRead <- hqIdentity(lab.rt).ReadMate(hq.MatePartRepos, hq.MatePartChanges, hq.MatePartInventoryBranches)
		keepMateDevGit(t.Context(), deps, time.Time{}, devGitRetryClock{ticks, func(bool) {}}, stateRead, func(string) {})
	})

	if len(ssh.within) == 0 {
		t.Fatal("the start ran no command on the dev service")
	}
	for _, within := range ssh.within {
		if within < 0 || within > devGitSSHWithin {
			t.Errorf("a command was given %v, want at most %v", within, devGitSSHWithin)
		}
	}
}

// A refused return saves the copy's files again or takes its save over, so the
// folder or its time is another one on every pass.
//
// non-parallel: the lease record is found through the process environment.
// witness: internal/tools/hq_dev_git.go | reason, _, _ := strings.Cut(line, ops.KeptIn) → reason := line
func TestMateService_MCKeptOnce_ARefusalIsSaidOncePerReason(t *testing.T) {
	const branch = "feature"
	dir := t.TempDir()
	t.Setenv("ZCP_MATE_ENABLED", "1")
	t.Setenv(mate.EnvStatusFile, filepath.Join(dir, "status.json"))
	writeHQLeaseRecord(t, dir, "webpool", 1, leaseReleaseHQRepo, branch)
	app, head := "app-1", hqtest.PreviewHead
	read := hq.HeardMateRead(hq.MateFacts{Rev: 2, ProjectID: "p1", AppID: &app, Repos: []hq.MateRepo{}, Changes: []hq.MateChange{},
		InventoryBranches: []hq.InventoryBranch{{Repo: "appdev", Branch: branch, State: hq.ChangeMerged, Head: &head}}})
	raw, err := json.Marshal(hq.MateFacts{Rev: 2, ProjectID: "p1", AppID: &app, Repos: []hq.MateRepo{}, Changes: []hq.MateChange{},
		InventoryBranches: []hq.InventoryBranch{{Repo: "appdev", Branch: branch, State: hq.ChangeMerged, Head: &head}}})
	if err != nil {
		t.Fatal(err)
	}
	reasons := []string{"the pool is busy", "the pool is busy", "the pool is full"}
	passes := 0
	d := devGitDeps{stateDir: dir, rt: runtime.Info{InContainer: true, MateEnabled: true, ProjectID: "p1",
		HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "p1", Key: "test-key",
			StatePath: filepath.Join(dir, "hq-state.json"), HTTP: hqtest.StateHQ(string(raw), nil)}},
		release: func(context.Context, string, string, string, func([]ops.LeaseTargetInfo) bool) (ops.LeaseChange, error) {
			passes++
			return ops.LeaseChange{}, fmt.Errorf("%s (%s /kept/save-%d until %d at the latest)", reasons[passes-1], ops.KeptIn, passes, passes)
		}}
	ticks, stateRead := make(chan time.Time), make(chan hq.MateRead)
	go func() {
		for range reasons {
			stateRead <- read
		}
		close(ticks)
	}()
	var said []string
	keepMateDevGit(t.Context(), func(context.Context) (devGitDeps, bool) { return d, true }, time.Time{},
		devGitRetryClock{C: ticks, arm: func(bool) {}}, stateRead, func(line string) {
			if strings.Contains(line, "the pool is") {
				said = append(said, line)
			}
		})
	if passes != 3 || len(said) != 2 || !strings.Contains(said[0], "/kept/save-1") || !strings.Contains(said[1], reasons[2]) {
		t.Fatalf("%d passes said %q, want each reason once with its folder", passes, said)
	}
}
