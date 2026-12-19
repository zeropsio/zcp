package tools

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops"
)

// The agent's place reads as grouping, needs and work, and nothing else is
// read as one; a place beside base, ask or combine is refused.
// witness: internal/tools/lease.go | return n, ok && err == nil && n > 0 → return n, ok && err == nil
func TestLeaseStart_LPPlaceInput_ReadsGroupingNeedsAndWork(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   leasePlaceInput
		want ops.LeasePlace
		bad  bool
	}{
		{in: leasePlaceInput{Grouping: "same-draft:3", Needs: "none", Work: " Cake filter "}, want: ops.LeasePlace{Grouping: ops.PlaceSameDraft, Into: 3, Work: "Cake filter"}},
		{in: leasePlaceInput{Grouping: "separate", Needs: "change:3", Work: "Order page"}, want: ops.LeasePlace{Grouping: ops.PlaceSeparate, Needs: 3, Work: "Order page"}},
		{in: leasePlaceInput{Grouping: "unrelated", Needs: "none", Work: "Footer"}, want: ops.LeasePlace{Grouping: ops.PlaceUnrelated, Work: "Footer"}},
		{in: leasePlaceInput{Grouping: "same-draft:0", Needs: "none", Work: "x"}, bad: true},
		{in: leasePlaceInput{Grouping: "together", Needs: "none", Work: "x"}, bad: true},
		{in: leasePlaceInput{Grouping: "separate", Needs: "change:", Work: "x"}, bad: true},
		{in: leasePlaceInput{Grouping: "separate", Needs: "", Work: "x"}, bad: true},
		{in: leasePlaceInput{Grouping: "separate", Needs: "none", Work: "two\nlines"}, bad: true},
		{in: leasePlaceInput{Grouping: "separate", Needs: "none", Work: strings.Repeat("w", leaseStartWorkMax+1)}, bad: true},
	} {
		got, refusal := leasePlaceOf(tc.in)
		if tc.bad != (refusal != "") || (!tc.bad && got != tc.want) {
			t.Errorf("place %+v = %+v, %q; want %+v (refused %v)", tc.in, got, refusal, tc.want, tc.bad)
		}
	}
	place := &leasePlaceInput{Grouping: "separate", Needs: "none", Work: "x"}
	if _, err := leaseStartInput(LeaseInput{Place: place, Base: json.RawMessage(`"main"`)}); err == nil {
		t.Error("place beside base was read")
	}
	if request, err := leaseStartInput(LeaseInput{Place: place}); err != nil || request.Place == nil || request.Place.Grouping != ops.PlaceSeparate {
		t.Errorf("place alone = %+v, %v", request, err)
	}
}

// The placed answers: into names the Draft, its branch and the added scope;
// wait acquires nothing and tells the person to accept first; the card
// carries its places for the new card and its candidates for the old one.
// witness: internal/tools/lease.go | case offer.Wait != nil: → case false:
func TestLeaseStart_LPPlaceAnswers_IntoWaitAndCard(t *testing.T) {
	t.Parallel()
	into := resultText(t, leaseStartOffer(&ops.LeaseStartOffer{Into: &ops.LeaseStartInto{Number: 3, Branch: "cake", SetToMerge: true}}))
	for _, want := range []string{`"into":3`, `"setToMerge":true`, "ends that wish", `handoverScope=\"added\"`, `same-draft:3`} {
		if !strings.Contains(into, want) {
			t.Errorf("into answer %s lacks %s", into, want)
		}
	}
	wait := resultText(t, leaseStartOffer(&ops.LeaseStartOffer{Wait: &ops.LeaseStartWait{Number: 3, Branch: "cake"}}))
	for _, want := range []string{`"waitsFor":3`, "Nothing was acquired", "accept #3 first", "End your turn"} {
		if !strings.Contains(wait, want) {
			t.Errorf("wait answer %s lacks %s", wait, want)
		}
	}
	card := resultText(t, leaseStartOffer(&ops.LeaseStartOffer{Repo: "web",
		Ask:    &ops.LeaseStartAsk{Likely: 0, Reason: ops.StartSameFiles, Work: "Cake sizes"},
		Places: []ops.LeaseStartPlace{{Place: "into", Change: 7}, {Place: "main", Without: []int{7}}}}))
	var answer struct {
		Requested struct {
			Start struct {
				Why    string            `json:"why"`
				Places []leaseStartPlace `json:"places"`
			} `json:"start"`
		} `json:"requested"`
	}
	if err := json.Unmarshal([]byte(card), &answer); err != nil {
		t.Fatal(err)
	}
	want := []leaseStartPlace{{Place: "into", Change: 7}, {Place: "main", Without: []int{7}}}
	if answer.Requested.Start.Why != ops.StartSameFiles || !reflect.DeepEqual(answer.Requested.Start.Places, want) || !strings.Contains(card, "into:") {
		t.Fatalf("card = %s, want why same-files and places %+v", card, want)
	}
}
