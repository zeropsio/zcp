package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops"
)

// Another conversation's return can end between the two questions of a park.
//
// witness: internal/tools/lease.go | if v.State == ops.LeaseStateReleased { → if false {
func TestLeaseParkNext_LRParkEnded_AReturnedCopyIsNotCalledParked(t *testing.T) {
	for _, action := range []string{leaseActionPark, leaseActionUnpark} {
		got := leaseParkNext(action, ops.LeaseView{Alias: "devpool-3", Pool: "devpool", State: ops.LeaseStateReleased})
		if strings.Contains(got, "still yours") || strings.Contains(got, "runs again") || !strings.Contains(got, "was released") || !strings.Contains(got, "action=status") {
			t.Errorf("%s says %q", action, got)
		}
	}
}
