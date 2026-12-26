package tools

import (
	"context"
	"slices"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// ownRowsNext tells an agent which rows its tests may delete. An agent takes
// every row of a table its own migration made for its own, and clears the
// person's with them.
const ownRowsNext = "The app's database is the one everybody uses: a table your migration makes fills with the person's own entries as soon as the app is open, while you still test. " +
	"Note the ids your test writes and delete only those, never by table, time or value."

// leaseOwnRowsNext is ownRowsNext in a Mate whose project runs a PostgreSQL or
// MariaDB, for a copy whose code this work changes; "" elsewhere.
func leaseOwnRowsNext(ctx context.Context, deps ops.LeaseDeps, inMate bool, views []ops.LeaseView) string {
	if !inMate || deps.Client == nil || !slices.ContainsFunc(views, func(v ops.LeaseView) bool { return !v.Caller }) {
		return ""
	}
	services, err := ops.ListProjectServicesDirect(ctx, deps.Client, deps.ProjectID)
	if err != nil || !slices.ContainsFunc(services, func(s platform.ServiceStack) bool {
		base := topology.CanonicalBaseName(s.ServiceStackTypeInfo.ServiceStackTypeVersionName)
		return base == "postgresql" || base == "mariadb"
	}) {
		return ""
	}
	return ownRowsNext
}
