package tools

import (
	"context"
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
// witness: internal/ops/lease_group.go | head == settledHead && checkedOut == branch && !dirty → checkedOut == branch && !dirty && head != ""
func TestLeaseRelease_LRSettled_ReleasesOnlyTheAnsweredHead(t *testing.T) {
	const repo, branch, alias = "appdev", "feature", "webpool-1"
	app, head := "app-1", hqtest.PreviewHead
	for _, tc := range []struct {
		name, answer, checkoutHead, checkoutBranch string
		stale, disconnected, dirty, release        bool
	}{
		{name: "merged beyond recent changes", answer: hq.ChangeMerged, release: true},
		{name: "closed", answer: hq.ChangeClosed, release: true},
		{name: "later head", answer: hq.ChangeMerged, checkoutHead: "ffffffffffffffffffffffffffffffffffffffff"},
		{name: "same head on another branch", answer: hq.ChangeMerged, checkoutBranch: "next"},
		{name: "accepted and open", answer: hq.ChangeOpen},
		{name: "explicit unknown", answer: hq.InventoryBranchUnknown},
		{name: "no answer despite recent merge"},
		{name: "state heard before disconnection", answer: hq.ChangeMerged, stale: true},
		{name: "link down before confirmation", answer: hq.ChangeMerged, disconnected: true},
		{name: "unsaved work at the merged head", answer: hq.ChangeMerged, dirty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("ZCP_MATE_ENABLED", "1")
			t.Setenv(mate.EnvStatusFile, filepath.Join(dir, "status.json"))
			writeHQLeaseRecord(t, dir, "webpool", 1, leaseReleaseHQRepo, branch)
			state := hq.MateState{Rev: 12, AppID: &app}
			if tc.answer == "" {
				state.Changes = []hq.MateChange{{Repo: repo, Branch: branch, Head: &head, State: hq.ChangeMerged}}
			} else {
				answer := hq.InventoryBranch{Repo: repo, Branch: branch, State: tc.answer}
				if tc.answer != hq.InventoryBranchUnknown {
					answer.Head = &head
				}
				state.InventoryBranches = []hq.InventoryBranch{answer}
			}
			link := hq.MateLinkLinked
			if tc.stale {
				link = hq.MateLinkNotLinked
			}
			frame := hq.HeardMateRead(state, link)
			if tc.disconnected {
				link = hq.MateLinkNotLinked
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
			lines, waiting := releaseSettledLeases(t.Context(), dir, frame, func() hq.MateRead {
				return hq.HeardMateRead(state, link)
			}, release, func(int, string) bool { return false })
			records := leaseRecordsLeft(t, dir)
			if waiting || (len(records) == 0) != tc.release || (!tc.release && !slices.Equal(records, []string{alias})) {
				t.Fatalf("held = %v, waiting = %t, lines = %q, want released: %t", records, waiting, lines, tc.release)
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
