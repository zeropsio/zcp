package tools

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/topology"
)

// The agent's place reads as grouping, needs and work, and nothing else is
// read as one. Base main beside a place that starts from main is the start; any
// other base beside a place, and a place beside ask or combine, is refused.
// witness: internal/tools/lease.go | place.Needs != 0 || request.Base.Number != 0 → place.Needs != 0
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
	onDraft := &leasePlaceInput{Grouping: "separate", Needs: "change:3", Work: "x"}
	into := &leasePlaceInput{Grouping: "same-draft:3", Needs: "none", Work: "x"}
	for _, tc := range []struct {
		base  string
		place *leasePlaceInput
		want  *topology.ChangeVersion
	}{
		{`"main"`, place, &topology.ChangeVersion{}},
		{`{"change":3,"version":2}`, onDraft, nil},
		{`"main"`, onDraft, nil},
		{`{"change":3,"version":2}`, place, nil},
		{`"main"`, into, nil},
	} {
		request, err := leaseStartInput(LeaseInput{Place: tc.place, Base: json.RawMessage(tc.base)})
		if (err != nil) != (tc.want == nil) || request.Place != nil || !reflect.DeepEqual(request.Base, tc.want) {
			t.Errorf("base %s beside place %+v = %+v, %v; want base %+v", tc.base, *tc.place, request, err, tc.want)
		}
	}
	if _, err := leaseStartInput(LeaseInput{Place: place, Combine: []int{3}}); err == nil {
		t.Error("place beside combine was read")
	}
	if request, err := leaseStartInput(LeaseInput{Place: place}); err != nil || request.Place == nil || request.Place.Grouping != ops.PlaceSeparate {
		t.Errorf("place alone = %+v, %v", request, err)
	}
}

// The placed answers: into names the Draft, its branch and the added scope;
// the card carries its why and places for the new card and its candidates
// for the old one; a card waiting on a Draft hands it over first and tells
// the person to accept it first; whatever the card asks for, a Draft in it
// that holds a person's Accept says the added work ends that Accept, and into works on
// that Draft's branch in one call. Into any other Draft names the place again,
// so a Merge the person pressed since the card is asked about.
// witness: internal/tools/lease.go | if p.Place == placeInto && p.Branch != "" && p.Branch == offer.Branch { → if false {
// witness: internal/tools/lease.go | if p.EndsAccept { → if true {
// witness: internal/tools/lease.go | if p.EndsAccept { → if false {
// witness: internal/tools/lease.go | case p.Place == placeOn && p.Version == 0: → case false:
// witness: internal/tools/lease.go | case hq.AcceptAlone: → case "none":
func TestLeaseStart_LPPlaceAnswers_IntoAndCards(t *testing.T) {
	t.Parallel()
	into := resultText(t, leaseStartOffer(&ops.LeaseStartOffer{Into: &ops.LeaseStartInto{Number: 3, Branch: "cake"}}))
	for _, want := range []string{`"into":3`, "Adding this to #3.", `handoverScope=\"added\"`, `same-draft:3`} {
		if !strings.Contains(into, want) {
			t.Errorf("into answer %s lacks %s", into, want)
		}
	}
	needs := resultText(t, leaseStartOffer(&ops.LeaseStartOffer{Repo: "web", Ask: &ops.LeaseStartAsk{Reason: ops.StartNothingInCommon, Work: "Order page"},
		Why: ops.PlaceWhyNeeds, Places: []ops.LeaseStartPlace{{Place: "into", Change: 3, Branch: "cake"}, {Place: "on", Change: 3}}}))
	for _, want := range []string{`"why":"needs"`, `{"place":"on","change":3}`, "hand it over now", "accept #3 first", "End your turn", `acquire branch=\"cake\" with place={\"grouping\":\"same-draft:3\",\"needs\":\"none\",\"work\":\"Order page\"}`} {
		if !strings.Contains(needs, want) {
			t.Errorf("needs card %s lacks %s", needs, want)
		}
	}
	merge := resultText(t, leaseStartOffer(&ops.LeaseStartOffer{Repo: "web", Ask: &ops.LeaseStartAsk{Reason: ops.StartNothingInCommon, Work: "Order page"},
		Why: ops.PlaceWhySameFiles, Places: []ops.LeaseStartPlace{{Place: "into", Change: 3, Branch: "cake", EndsAccept: true}, {Place: "main", Without: []int{3}}}}))
	for _, want := range []string{`"why":"set-to-merge"`, "ends that acceptance", `acquire branch=\"cake\" with no place`, `handoverScope=\"added\"`} {
		if !strings.Contains(merge, want) {
			t.Errorf("set-to-merge card %s lacks %s", merge, want)
		}
	}
	for wish, goes := range map[string]string{
		"change": "#3 holds a person's acceptance, and its merge waits for a person. Adding",
		"merge":  "#3 holds a person's acceptance and merges by itself once its build passes. Adding",
		"live":   "#3 holds a person's acceptance and merges by itself once its build passes. Adding",
		"":       "#3 holds a person's acceptance. Adding",
	} {
		if said := placedCardActions(&ops.LeaseStartOffer{Places: []ops.LeaseStartPlace{{Place: "into", Change: 3, Branch: "cake", EndsAccept: true, AcceptWish: wish}}}); !strings.Contains(said, goes) {
			t.Errorf("wish %q says %q, want %q", wish, said, goes)
		}
	}
	own := resultText(t, leaseStartOffer(&ops.LeaseStartOffer{Repo: "web", Branch: "cake", Ask: &ops.LeaseStartAsk{Reason: ops.StartNothingInCommon, Work: "Order page"},
		Why: ops.PlaceWhySetToMerge, Places: []ops.LeaseStartPlace{{Place: "into", Change: 3, Branch: "cake", EndsAccept: true}, {Place: "main", Without: []int{3}}}}))
	if strings.Contains(own, `"branch":"cake"`) || !strings.Contains(own, `acquire a new branch, never \"cake\", which is #3's`) {
		t.Errorf("card asked for on #3's own branch %s sends its other answers there", own)
	}
	if waits := resultText(t, leaseStartOffer(&ops.LeaseStartOffer{Repo: "web", Ask: &ops.LeaseStartAsk{Work: "x"}, Waits: "It waits."})); !strings.Contains(waits, `"nextActions":"It waits. `) {
		t.Errorf("card %s does not say what waits", waits)
	}
	mixed := resultText(t, leaseStartOffer(&ops.LeaseStartOffer{Repo: "web", Ask: &ops.LeaseStartAsk{Reason: ops.StartNothingInCommon, Work: "Order page"},
		Why: ops.PlaceWhySameFiles, Places: []ops.LeaseStartPlace{{Place: "into", Change: 3, Branch: "cake", EndsAccept: true}, {Place: "into", Change: 4, Branch: "pie"}}}))
	for _, want := range []string{`"why":"same-files"`, "#3 holds a person's acceptance", `acquire branch=\"cake\" with no place`, `acquire branch=\"pie\" with place={\"grouping\":\"same-draft:4\"`} {
		if !strings.Contains(mixed, want) {
			t.Errorf("card with one Draft that holds an Accept %s lacks %s", mixed, want)
		}
	}
	card := resultText(t, leaseStartOffer(&ops.LeaseStartOffer{Repo: "web",
		Ask: &ops.LeaseStartAsk{Likely: 0, Reason: ops.StartSameFiles, Work: "Cake sizes"}, Why: ops.PlaceWhySameFiles,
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
