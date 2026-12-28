package ops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/state/leases"
	"github.com/zeropsio/zcp/internal/topology"
)

// LP-ENDEDPAGE: an agent opened a copy's page while the person's Accept
// released it, and after two minutes read "502, read the server's logs".
// non-parallel: the status file is named in the process environment.
// witness: internal/ops/lease_ended.go | hosts = append(hosts, u.Hostname()) → _ = hosts
// witness: internal/ops/lease_ended.go | hosts := []string{rec.ContainerHostname} → hosts := []string{}
// witness: internal/ops/lease_ended.go | rec.StableNumber == ended.StableNumber || → rec.StableNumber < 0 ||
// witness: internal/ops/lease_ended.go | rec.StableNumber == 0 || → rec.StableNumber < 0 ||
// witness: internal/ops/lease_ended.go |  || ended.StableNumber == 0) → )
// witness: internal/ops/lease_ended.go | 	if err != nil || slices.ContainsFunc(held, → 	if slices.ContainsFunc(held,
func TestEndedCopyPage_LPEndedPage_SaysWhyNobodyAnswersThere(t *testing.T) {
	const published = "https://devpool-1a2b-4002.prg1.zerops.app/orders?tab=open"
	container := func(number int64, stable int, branch, acquiredAt string) leases.Record {
		return leases.Record{
			PoolHostname: testPoolHost, ContainerNumber: number, ContainerHostname: nodeHostname(number),
			StableNumber: stable, Branch: branch, Repo: testRepo, AcquiredAt: acquiredAt,
		}
	}
	for _, tc := range []struct {
		name, page string
		held       []leases.Record
		unplaced   bool // zcp never learned the ended copy's slot
		torn, says bool
	}{
		{name: "its published page", page: published, says: true},
		{name: "its container's own host", page: "http://" + nodeHostname(3) + ":3000/", says: true},
		{name: "another copy of the pool is held", page: published, held: []leases.Record{container(4, 1, "other", "t2")}, says: true},
		{name: "the pool's next container answers there", page: published, held: []leases.Record{container(9, 2, "other", "t2")}},
		{name: "a held copy whose slot zcp does not know", page: published, held: []leases.Record{container(9, 0, "other", "t2")}},
		{name: "its container again, its own slot unknown", page: "http://" + nodeHostname(3) + ":3000/", unplaced: true, held: []leases.Record{container(3, 2, "other", "t2")}},
		{name: "the held copies cannot be read", page: published, torn: true},
		{name: "another page", page: "https://devpool-1a2b-4001.prg1.zerops.app"},
		{name: "no web address", page: "about:blank"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir, statusPath := t.TempDir(), filepath.Join(t.TempDir(), "status.json")
			t.Setenv(mate.EnvStatusFile, statusPath)
			rec := container(3, 2, "feature", "t1")
			if tc.unplaced {
				rec.StableNumber = 0
			}
			if err := writeLeaseRecord(stateDir, rec); err != nil {
				t.Fatal(err)
			}
			if err := mate.UpdateStatus(statusPath, func(s *mate.Status) {
				s.Copies = &mate.CopyStatus{Leases: []mate.LeaseCopyStatus{{
					Alias: rec.Alias(), AcquiredAt: rec.AcquiredAt, DevServers: &[]topology.DevServerState{{Name: "app", URL: published}, {Name: "worker"}},
				}}}
			}); err != nil {
				t.Fatal(err)
			}
			if ended := EndedCopyPage(stateDir, tc.page); ended != nil {
				t.Fatalf("while the copy is held = %v, want nothing said", ended)
			}
			if _, err := dropLeaseRecord(stateDir, rec, LeaseStateReleased, ""); err != nil {
				t.Fatal(err)
			}
			for _, held := range tc.held {
				if err := writeLeaseRecord(stateDir, held); err != nil {
					t.Fatal(err)
				}
			}
			if tc.torn {
				if err := os.WriteFile(filepath.Join(leaseDir(stateDir), "devpool-7.json"), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ended := EndedCopyPage(stateDir, tc.page)
			if !tc.says {
				if ended != nil {
					t.Errorf("= %v, want nothing said", ended)
				}
				return
			}
			if ended == nil || !strings.Contains(ended.Message, "devpool-3 (branch feature) is released already") || !strings.Contains(ended.Suggestion, "action=acquire pool=devpool branch=feature") {
				t.Errorf("= %v, want the copy's end and how to take one again", ended)
			}
		})
	}
}
