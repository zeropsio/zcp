package ops

import (
	"reflect"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/state/leases"
)

// witness: internal/ops/lease_lookup.go | HQ:                r.HQ, → HQ:                nil,
func TestLeaseTarget_LPHQRepo_KeepsPlacementAcrossAddressChanges(t *testing.T) {
	const origin = "https://new.hq.example"
	placed := &hq.RepoRef{AppID: "app", Repo: "code"}
	for _, row := range []struct {
		name   string
		remote string
		hq     *hq.RepoRef
		origin string
		want   *hq.RepoRef
	}{
		{name: "recorded", remote: "https://old.hq.example/git/org/app/code.git", hq: placed, origin: origin, want: placed},
		{name: "placed by the release", remote: origin + "/git/org/app/code.git", origin: origin, want: placed},
		{name: "outside HQ", remote: "https://old.hq.example/git/org/app/code.git", origin: origin},
		{name: "no HQ address", remote: origin + "/git/org/app/code.git"},
	} {
		t.Run(row.name, func(t *testing.T) {
			dir := t.TempDir()
			rec := leases.Record{PoolHostname: "webpool", ContainerNumber: 3, Branch: "work", Repo: row.remote, HQ: row.hq}
			if err := writeLeaseRecord(dir, rec); err != nil {
				t.Fatal(err)
			}
			if err := MigrateLeasePlacement(t.Context(), dir, row.origin); err != nil {
				t.Fatal(err)
			}
			target, held, err := LeaseTarget(dir, rec.Alias())
			if err != nil || !held || !reflect.DeepEqual(target.HQ, row.want) {
				t.Errorf("held = %v, HQ = %+v, error = %v, want HQ = %+v", held, target.HQ, err, row.want)
			}
		})
	}
}

func TestLeaseTarget_ResolvesRecordedAliasOnly(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rec := leases.Record{
		PoolHostname:      "webpool",
		PoolServiceID:     "svc-pool",
		ContainerID:       "c-3",
		ContainerNumber:   3,
		ContainerHostname: "node-id-3.runtime.webpool.zerops",
		Lease:             "secret-lease-value",
		Branch:            "feat-x",
		AcquiredAt:        "2026-10-23T12:00:00Z",
	}
	if err := writeLeaseRecord(stateDir, rec); err != nil {
		t.Fatalf("write record: %v", err)
	}

	tests := []struct {
		name   string
		host   string
		wantOK bool
		want   LeaseTargetInfo
	}{
		{name: "recorded alias", host: "webpool-3", wantOK: true, want: LeaseTargetInfo{
			Alias: "webpool-3", Pool: "webpool", PoolServiceID: "svc-pool",
			ContainerHostname: "node-id-3.runtime.webpool.zerops", Branch: "feat-x", AcquiredAt: "2026-10-23T12:00:00Z",
		}},
		{name: "alias shape but no record", host: "webpool-4", wantOK: false},
		{name: "service hostname", host: "appdev", wantOK: false},
		{name: "empty", host: "", wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok, err := LeaseTarget(stateDir, tt.host)
			if err != nil {
				t.Fatalf("LeaseTarget(%q) error: %v", tt.host, err)
			}
			if ok != tt.wantOK {
				t.Fatalf("LeaseTarget(%q) ok = %v, want %v", tt.host, ok, tt.wantOK)
			}
			if ok && !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("LeaseTarget(%q) = %+v, want %+v", tt.host, got, tt.want)
			}
		})
	}
}

func TestLeaseTarget_NoStateDir_NotALease(t *testing.T) {
	t.Parallel()
	_, ok, err := LeaseTarget("", "webpool-3")
	if err != nil || ok {
		t.Fatalf("LeaseTarget with no state dir = ok %v err %v, want not a lease, no error", ok, err)
	}
}
