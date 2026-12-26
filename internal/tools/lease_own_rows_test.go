package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/tools/lease_own_rows.go | if !inMate || deps.Client → if deps.Client
// witness: internal/tools/lease_own_rows.go | return !v.Caller → return v.Alias != ""
// witness: internal/tools/lease_own_rows.go | base == "postgresql" || base == "mariadb" → base == "postgresql"
// witness: internal/tools/lease_own_rows.go | base == "postgresql" || base == "mariadb" → base != ""
func TestLeaseOwnRows_LAOWNROWS_AMateWithADatabaseHearsWhichRowsItsTestsMayDelete(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, serviceType string
		caller, outside   bool
		want              bool
	}{
		{name: "PostgreSQL", serviceType: "postgresql:single@18", want: true},
		{name: "MariaDB", serviceType: "mariadb:ha@11", want: true},
		{name: "no database with tables", serviceType: "valkey:single@8"},
		{name: "a caller's copy, whose code this work does not change", serviceType: "postgresql:single@18", caller: true},
		{name: "outside a Mate", serviceType: "postgresql:single@18", outside: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "s", Name: "db", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: tt.serviceType}}})
			next := leaseOwnRowsNext(t.Context(), ops.LeaseDeps{Client: client, ProjectID: "p"}, !tt.outside,
				[]ops.LeaseView{{Pool: "webpool", Alias: "web-1", Caller: tt.caller}})
			if got := strings.Contains(next, "delete only those, never by table, time or value"); got != tt.want {
				t.Errorf("said = %t, want %t: %q", got, tt.want, next)
			}
		})
	}
}
