package ops

import (
	"errors"
	"reflect"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/ops/lease_start_decide.go | case len(candidates) == 1 && candidates[0].Own && candidates[0].MergesByItself: → case len(candidates) == 1 && candidates[0].Own:
func TestLeaseStart_LPStartDecide_UsesTheOwnersDecision(t *testing.T) {
	t.Parallel()
	colleague := hq.StartCandidate{Number: 4, AcceptedVersion: 2, MergesByItself: true, AcceptedHead: "4444444444444444444444444444444444444444"}
	own := hq.StartCandidate{Number: 9, AcceptedVersion: 1, Own: true, AcceptedHead: "9999999999999999999999999999999999999999"}
	automatic := own
	automatic.MergesByItself = true
	older := []hq.StartCandidate{colleague, own}
	base4 := &topology.ChangeVersion{Number: 4, Version: 2}
	base9 := &topology.ChangeVersion{Number: 9, Version: 1}
	for _, tc := range []struct {
		name       string
		candidates []hq.StartCandidate
		setting    string
		request    LeaseStartRequest
		base       *topology.ChangeVersion
		without    []int
		ask        bool
		code       string
	}{
		{name: "no candidates", setting: hq.NewWorkAsk, without: []int{}},
		{name: "colleague even when merging by itself", candidates: []hq.StartCandidate{colleague}, setting: hq.NewWorkAsk, ask: true},
		{name: "several", candidates: older, setting: hq.NewWorkAsk, ask: true},
		{name: "explicit change", candidates: older, setting: hq.NewWorkMain, request: LeaseStartRequest{Base: base9}, base: base9, without: []int{4}},
		{name: "explicit main", candidates: older, setting: hq.NewWorkNewest, request: LeaseStartRequest{Base: &topology.ChangeVersion{}}, without: []int{4, 9}},
		{name: "main default", candidates: older, setting: hq.NewWorkMain, without: []int{4, 9}},
		{name: "newest default", candidates: older, setting: hq.NewWorkNewest, base: base4, without: []int{9}},
		{name: "only own and merging by itself", candidates: []hq.StartCandidate{automatic}, setting: hq.NewWorkAsk, base: base9, without: []int{}},
		{name: "only own with manual merge", candidates: []hq.StartCandidate{own}, setting: hq.NewWorkAsk, ask: true},
		{name: "stale answer", candidates: older, request: LeaseStartRequest{Base: &topology.ChangeVersion{Number: 4, Version: 1}}, code: "base_moved"},
		{name: "unknown likely", candidates: older, request: LeaseStartRequest{Ask: &LeaseStartAsk{Likely: 7}}, code: platform.ErrInvalidParameter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := decideStart(tc.candidates, tc.setting, tc.request, nil)
			if tc.code != "" {
				var refused *platform.PlatformError
				if !errors.As(err, &refused) || refused.Code != tc.code {
					t.Fatalf("decision error = %v, want %s", err, tc.code)
				}
				return
			}
			if err != nil || got.Ask != tc.ask {
				t.Fatalf("ask = %v, error = %v, want ask = %v", got.Ask, err, tc.ask)
			}
			if !tc.ask && !reflect.DeepEqual(got.Start, &topology.LeaseStart{Base: tc.base, Without: tc.without}) {
				t.Fatalf("lease start = %#v, want base = %v and without = %v", got.Start, tc.base, tc.without)
			}
		})
	}
}
