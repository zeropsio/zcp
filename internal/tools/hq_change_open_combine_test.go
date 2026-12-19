package tools

import (
	"reflect"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
)

// An open sends the declared combination with only the changes the state
// still reads as this Mate's open ones: a member that merged or landed with
// another meanwhile is on main, and nil stays undeclared.
// witness: internal/tools/hq_change_open.go | if c, err := state.Change(n); err == nil && c != nil && hq.ChangeIsOpen(c.State) && !c.OnMain() { → if c, err := state.Change(n); err == nil && c != nil {
func TestOpenChange_HCOpenCombine_SendsOnlyStillOpenMembers(t *testing.T) {
	t.Parallel()
	state := hq.NewMateState(hq.MateFacts{Changes: []hq.MateChange{
		{Number: 3, State: hq.ChangeOpen},
		{Number: 4, State: hq.ChangeMerged},
		{Number: 5, State: hq.ChangeClosed, LandedWith: 6},
	}})
	if got := stillCombined([]int{3, 4, 5}, state); !reflect.DeepEqual(got, []int{3}) {
		t.Fatalf("combine = %v, want [3]", got)
	}
	if got := stillCombined(nil, state); got != nil {
		t.Fatalf("undeclared combine = %v, want nil", got)
	}
}
