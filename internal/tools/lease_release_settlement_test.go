package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

type settlementSSH struct {
	guardSSH
	checkout checkoutSSH
}

func (s *settlementSSH) ExecSSH(ctx context.Context, host, command string) ([]byte, error) {
	if strings.Contains(command, "checkout-head:") {
		return s.checkout.ExecSSH(ctx, host, command)
	}
	if strings.Contains(command, "merge-base --is-ancestor") {
		// Every head the cases check out other than the answered one is later.
		return []byte("settled-lacks\n"), nil
	}
	return s.guardSSH.ExecSSH(ctx, host, command)
}

func settlementLeaseDeps(dir string, ssh ops.SSHDeployer) ops.LeaseDeps {
	client := platform.NewMock().
		WithProject(&platform.Project{ID: "p1"}).
		WithServices([]platform.ServiceStack{{ID: "svc-webpool", Name: "webpool", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}}}).
		WithServiceEnv("svc-webpool", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: "test-bearer"}})
	return ops.LeaseDeps{Client: client, ProjectID: "p1", StateDir: dir, SSH: ssh,
		Swarm: func(string, string) ops.SwarmAPI { return mateCopySwarm{} }, Env: func(string) (string, bool) { return "", false }}
}

// non-parallel: terminal release publishes through the process environment.
// witness: internal/ops/lease_checkout.go | return w.view().Any() → return len(w.files) > 0 || w.unpushed > 0
func TestLeaseRelease_LRSettledUnsaved_AMergeKeepsWhatOnlyTheCopyHolds(t *testing.T) {
	const branch, alias = "feature", "webpool-1"
	app, head := "app-1", hqtest.PreviewHead
	for _, tc := range onlyHereWork {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("ZCP_MATE_ENABLED", "1")
			t.Setenv(mate.EnvStatusFile, filepath.Join(dir, "status.json"))
			writeHQLeaseRecord(t, dir, "webpool", 1, leaseReleaseHQRepo, branch)
			state := hq.MateFacts{Rev: 12, AppID: &app,
				InventoryBranches: []hq.InventoryBranch{{Repo: "appdev", Branch: branch, State: hq.ChangeMerged, Head: &head}}}
			frame := hq.HeardMateRead(state)
			ssh := &settlementSSH{checkout: checkoutSSH{head: head, branch: branch, work: "checkout-clean"}}
			ssh.files = map[string]string{alias: tc.read}
			deps := settlementLeaseDeps(dir, ssh)
			release := func(ctx context.Context, repo, branch, head string, confirm func([]ops.LeaseTargetInfo) bool) (ops.LeaseChange, error) {
				return ops.LeaseReleaseGroupAtHead(ctx, deps, repo, branch, head, confirm)
			}
			lines := releaseSettledLeases(t.Context(), dir, frame, func() hq.MateRead { return frame }, release, true)
			if records := leaseRecordsLeft(t, dir); !slices.Equal(records, []string{alias}) {
				t.Fatalf("held = %v, lines = %q, want the copy kept", records, lines)
			}
			if len(lines) != 1 || !strings.Contains(lines[0], alias+" holds "+tc.said) {
				t.Errorf("release lines = %q, want %q", lines, tc.said)
			}
		})
	}
}

// non-parallel: terminal release publishes through the process environment.
// witness: internal/tools/hq_lease_completion.go | lease.AcquiredAfter(change.UpdatedAt) → false
// witness: internal/tools/hq_lease_completion.go | return !lease.CutBranch → return false
// witness: internal/tools/hq_lease_completion.go | 	if err != nil || answer != nil { → 	if true {
// witness: internal/ops/lease_group.go | return m.lost == "" && m.guard.lost == "" && !m.settled → return m.lost == "" && m.guard.lost == "" && false
func TestLeaseRelease_LRSettled_ReleasesOnlyTheAnsweredHead(t *testing.T) {
	const repo, branch, alias = "appdev", "feature", "webpool-1"
	app, head := "app-1", hqtest.PreviewHead
	for _, tc := range []struct {
		name, answer, checkoutHead, checkoutBranch string
		// settledAt is when HQ's change on the branch settled; the copy was
		// taken at 10:00.
		settledAt string
		// unreported is the state of HQ's change on a branch its inventory
		// answer does not name; "none" for no change either.
		unreported string
		// tracked: the branch was on origin when the copy was taken.
		tracked                               bool
		hqDown, downAtConfirm, dirty, release bool
	}{
		{name: "merged beyond recent changes", answer: hq.ChangeMerged, release: true},
		{name: "closed", answer: hq.ChangeClosed, release: true},
		{name: "taken before its change merged", answer: hq.ChangeMerged, settledAt: "2026-10-25T10:00:00.5Z", release: true},
		{name: "taken after its change merged", answer: hq.ChangeMerged, settledAt: "2026-10-25T09:59:59.5Z"},
		{name: "taken after its change closed", answer: hq.ChangeClosed, settledAt: "2026-10-25T09:59:59.5Z"},
		{name: "of a branch already there, merged beyond recent changes", answer: hq.ChangeMerged, tracked: true},
		{name: "of a branch already there, before its change merged", answer: hq.ChangeMerged, tracked: true, settledAt: "2026-10-25T10:00:00.5Z", release: true},
		{name: "later head", answer: hq.ChangeMerged, checkoutHead: "ffffffffffffffffffffffffffffffffffffffff"},
		{name: "same head on another branch", answer: hq.ChangeMerged, checkoutBranch: "next"},
		{name: "accepted and open", answer: hq.ChangeOpen},
		{name: "explicit unknown", answer: hq.InventoryBranchUnknown},
		{name: "never reported, merged", unreported: hq.ChangeMerged, release: true},
		{name: "never reported, merged before it was taken", unreported: hq.ChangeMerged, settledAt: "2026-10-25T09:59:59.5Z"},
		{name: "never reported, open", unreported: hq.ChangeOpen},
		{name: "never reported, no change", unreported: "none"},
		{name: "HQ unavailable", answer: hq.ChangeMerged, hqDown: true},
		{name: "HQ unavailable at confirmation", answer: hq.ChangeMerged, downAtConfirm: true},
		{name: "unsaved work at the merged head", answer: hq.ChangeMerged, dirty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("ZCP_MATE_ENABLED", "1")
			t.Setenv(mate.EnvStatusFile, filepath.Join(dir, "status.json"))
			writeHQLeaseRecord(t, dir, "webpool", 1, leaseReleaseHQRepo, branch)
			if tc.tracked {
				path := filepath.Join(dir, "leases", alias+".json")
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(strings.Replace(string(raw), `"base":`, `"noBase":`, 1)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			state := hq.MateFacts{Rev: 12, AppID: &app}
			switch tc.unreported {
			case "none":
			case hq.ChangeMerged, hq.ChangeOpen:
				tc.answer = tc.unreported
				state.Changes = []hq.MateChange{{Branch: branch, State: tc.unreported, UpdatedAt: "2026-10-25T10:00:00.5Z", Repos: []hq.ChangeRepo{{Repo: repo, Head: &head}}}}
			default:
				answer := hq.InventoryBranch{Repo: repo, Branch: branch, State: tc.answer}
				if tc.answer != hq.InventoryBranchUnknown {
					answer.Head = &head
				}
				state.InventoryBranches = []hq.InventoryBranch{answer}
			}
			if tc.settledAt != "" {
				state.Changes = []hq.MateChange{{Branch: branch, State: tc.answer, UpdatedAt: tc.settledAt, Repos: []hq.ChangeRepo{{Repo: repo, Head: &head}}}}
			}
			unavailable := hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}
			frame, current := hq.HeardMateRead(state), hq.HeardMateRead(state)
			if tc.hqDown {
				frame = unavailable
			}
			if tc.downAtConfirm {
				current = unavailable
			}
			checkout := checkoutSSH{head: head, branch: branch, work: "checkout-clean"}
			if tc.checkoutHead != "" {
				checkout.head = tc.checkoutHead
			}
			if tc.checkoutBranch != "" {
				checkout.branch = tc.checkoutBranch
			}
			ssh := &settlementSSH{checkout: checkout}
			if tc.dirty {
				ssh.files = map[string]string{alias: "?? local.txt\n"}
			}
			deps := settlementLeaseDeps(dir, ssh)
			release := func(ctx context.Context, repo, branch, head string, confirm func([]ops.LeaseTargetInfo) bool) (ops.LeaseChange, error) {
				return ops.LeaseReleaseGroupAtHead(ctx, deps, repo, branch, head, confirm)
			}
			lines := releaseSettledLeases(t.Context(), dir, frame, func() hq.MateRead {
				return current
			}, release, true)
			records := leaseRecordsLeft(t, dir)
			if (len(records) == 0) != tc.release || (!tc.release && !slices.Equal(records, []string{alias})) {
				t.Fatalf("held = %v, lines = %q, want released: %t", records, lines, tc.release)
			}
			if tc.release && (len(lines) != 1 || !strings.Contains(lines[0], tc.answer+" at "+head[:12])) {
				t.Errorf("release lines = %q, want the answered state and head", lines)
			}
			if tc.dirty && (len(lines) != 1 || !strings.Contains(lines[0], "local.txt")) {
				t.Errorf("release lines = %q, want the unsaved file", lines)
			}
		})
	}
}

// witness: internal/tools/hq_lease_completion.go | if groupBranch == branch && topology.SameRepoURL(groupRepo, repo) { → if false {
func TestLeaseRelease_LRSettleOthers_AnAcquireLeavesItsOwnBranch(t *testing.T) {
	t.Parallel()
	var released []string
	release := releaseOthers(func(_ context.Context, repo, branch, _ string, _ func([]ops.LeaseTargetInfo) bool) (ops.LeaseChange, error) {
		released = append(released, repo+" "+branch)
		return ops.LeaseChange{}, nil
	}, "https://hq.example/app/api.git", "feature")
	head := hqtest.PreviewHead
	if _, err := release(context.Background(), "https://hq.example/app/api.git", "feature", head, nil); !errors.Is(err, ops.ErrNoLeaseOfBranch) {
		t.Errorf("the acquired branch: err %v, want ErrNoLeaseOfBranch", err)
	}
	for _, other := range [][2]string{{"https://hq.example/app/api.git", "cart"}, {"https://hq.example/app/web.git", "feature"}} {
		if _, err := release(context.Background(), other[0], other[1], head, nil); err != nil {
			t.Errorf("%v: %v", other, err)
		}
	}
	if len(released) != 2 {
		t.Errorf("released %v, want the two other groups", released)
	}
}

// LR-RECORDWORDS: zcp's own release of a settled or accepted branch says of a
// lease whose container went, but whose end could not be saved, that only its
// record stays, naming the call that drops it.
// witness: internal/tools/hq_lease_completion.go | case lease.DropCall() != "": → case false:
func TestLeaseRelease_LRRecordWords_AnUnsavedEndIsNoCopyKept(t *testing.T) {
	const alias, branch = "webpool-1", "feature"
	dir := t.TempDir()
	t.Setenv("ZCP_MATE_ENABLED", "1")
	t.Setenv(mate.EnvStatusFile, filepath.Join(dir, "status.json"))
	writeHQLeaseRecord(t, dir, "webpool", 1, leaseReleaseHQRepo, branch)
	// A file at the folder's name refuses every write into it.
	if err := os.WriteFile(filepath.Join(dir, "leases-ended"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	released, err := ops.LeaseReleaseGroupAccepted(t.Context(), settlementLeaseDeps(dir, &settlementSSH{}), leaseReleaseHQRepo, branch, func([]ops.LeaseTargetInfo) bool { return true })
	if err != nil || len(released.Leases) != 1 || released.Leases[0].DropCall() == "" {
		t.Fatalf("release = %+v, %v, want one lease whose record stays", released, err)
	}
	group := leaseGroupOnHQ{repo: "appdev", branch: branch, leases: []ops.LeaseTargetInfo{{Alias: alias}}}
	for name, words := range map[string]string{
		"accepted": acceptedReleaseWords(7, group, released, nil),
		"settled":  settlementWords(hq.InventoryBranch{State: hq.ChangeMerged}, hqtest.PreviewHead, group, released, nil),
	} {
		if !strings.Contains(words, "zerops_lease action=release lease="+alias+" branch="+branch) || strings.Contains(words, "stay until the change") || strings.Contains(words, "stay held") {
			t.Errorf("%s: %q, want only the record to stay, with the call that drops it", name, words)
		}
	}
}
