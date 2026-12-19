package ops

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// placeCase is one row of the synthesis' table (T1): own changes, the
// Accepted versions on offer, the setting and the agent's place, and what
// zcp makes of it.
type placeCase struct {
	name       string
	own        []hq.MateChange
	candidates []hq.StartCandidate
	setting    string
	newDraft   string
	place      LeasePlace
	// want: "into:N", "into:N!merge", "wait:N", "main", "on:N@v", "card", or "refused".
	want string
	said string
}

func placeHead(n int) *string { h := fmt.Sprintf("%040d", n); return &h }

func ownDraft(n int, kind string) hq.MateChange {
	c := hq.MateChange{Number: n, Branch: fmt.Sprintf("work-%d", n), State: hq.ChangeOpen, Repos: []hq.ChangeRepo{{Repo: "web", Head: placeHead(n)}}}
	if kind != "" {
		c.Standing.Draft = &hq.StandingSide{Kind: kind}
	}
	return c
}

func placeOutcome(d placeDecision, err error) string {
	switch {
	case err != nil:
		var pe *platform.PlatformError
		if errors.As(err, &pe) && pe.Code == platform.ErrInvalidParameter {
			return "refused"
		}
		return "error: " + err.Error()
	case d.Into != nil && d.Into.SetToMerge:
		return fmt.Sprintf("into:%d!merge", d.Into.Number)
	case d.Into != nil:
		return fmt.Sprintf("into:%d", d.Into.Number)
	case d.Wait != nil:
		return fmt.Sprintf("wait:%d", d.Wait.Number)
	case d.Ask:
		return "card"
	case d.Start != nil && d.Start.Base != nil:
		return fmt.Sprintf("on:%d@%d", d.Start.Base.Number, d.Start.Base.Version)
	case d.Start != nil:
		return "main"
	}
	return "nothing"
}

func runPlaceCases(t *testing.T, cases []placeCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			setting := tc.setting
			if setting == "" {
				setting = hq.NewWorkAsk
			}
			d, err := decidePlace(tc.candidates, setting, tc.place, tc.own, tc.newDraft)
			if got := placeOutcome(d, err); got != tc.want {
				t.Fatalf("place %+v = %s (%v), want %s", tc.place, got, err, tc.want)
			}
			if tc.said != "" && !strings.Contains(d.Said+fmt.Sprint(err), tc.said) {
				t.Fatalf("place %+v said %q / %v, want it to say %q", tc.place, d.Said, err, tc.said)
			}
		})
	}
}

// Rows 1, 5 and 11: work the person judges with an open Draft goes into it,
// a Draft set to merge says the added work ends that wish, and another
// Mate's or a teammate's Draft is never added to.
// witness: internal/ops/lease_place.go | if !ok { → if false {
func TestLeaseStart_LPPlaceInto_AddsOnlyToOwnOpenDrafts(t *testing.T) {
	t.Parallel()
	same := LeasePlace{Grouping: PlaceSameDraft, Into: 3, Work: "Cake filter"}
	runPlaceCases(t, []placeCase{
		{name: "row 1 follow-up on an open Draft", own: []hq.MateChange{ownDraft(3, hq.DraftReady)}, place: same, want: "into:3"},
		{name: "row 5 Draft accepting", own: []hq.MateChange{ownDraft(3, hq.DraftAccepting)}, place: same, want: "into:3!merge"},
		{name: "row 5 Draft whose failed build kept the Accept", own: []hq.MateChange{ownDraft(3, hq.DraftFailed)}, place: same, want: "into:3!merge"},
		{name: "row 11 teammate's Draft", own: []hq.MateChange{ownDraft(4, "")}, candidates: []hq.StartCandidate{{Number: 3, AcceptedVersion: 1}}, place: same, want: "refused", said: "never added"},
		{name: "merged Draft", own: []hq.MateChange{{Number: 3, State: hq.ChangeMerged}}, place: same, want: "refused"},
	})
	if got := IntoDraftWords(LeaseStartInto{Number: 3, SetToMerge: true}); !strings.HasPrefix(got, "Adding this to #3.") || !strings.Contains(got, "ends that wish") {
		t.Fatalf("set-to-merge words = %q", got)
	}
}

// Row 2: unrelated work starts from main with one sentence naming why there
// are two, whatever the setting.
// witness: internal/ops/lease_place.go | d := placeDecision{leaseStartDecision: startOn(candidates, nil)} → d := placeDecision{leaseStartDecision: startOn(candidates, &candidates[0])}
func TestLeaseStart_LPPlaceUnrelated_StartsFromMainSayingWhy(t *testing.T) {
	t.Parallel()
	unrelated := LeasePlace{Grouping: PlaceUnrelated, Work: "Footer links"}
	runPlaceCases(t, []placeCase{
		{name: "row 2 beside an open Draft", own: []hq.MateChange{ownDraft(3, "")}, place: unrelated, want: "main", said: "nothing in common with #3"},
		{name: "setting newest never picks an unrelated version", setting: hq.NewWorkNewest, candidates: []hq.StartCandidate{{Number: 5, AcceptedVersion: 2}}, place: unrelated, want: "main"},
		{name: "unrelated work needs nothing", place: LeasePlace{Grouping: PlaceUnrelated, Needs: 3, Work: "x"}, want: "refused"},
	})
}

// Row 4: separate work on an open Draft's files is a Draft of its own only on
// the person's word: a card with into, the Accepted versions and main
// without the open Drafts; the setting main says it will not show them.
// witness: internal/ops/lease_place.go | if setting == hq.NewWorkMain { → if true {
func TestLeaseStart_LPPlaceSeparate_AsksThePersonOnTheirOpenDraftsFiles(t *testing.T) {
	t.Parallel()
	separate := LeasePlace{Grouping: PlaceSeparate, Work: "Cake sizes"}
	runPlaceCases(t, []placeCase{
		{name: "row 4 open Draft asks", own: []hq.MateChange{ownDraft(7, "")}, place: separate, want: "card"},
		{name: "row 4 setting main", setting: hq.NewWorkMain, own: []hq.MateChange{ownDraft(7, "")}, place: separate, want: "main", said: "will not show #7's work"},
		{name: "no open Draft", place: separate, want: "main"},
	})
	d, _ := decidePlace([]hq.StartCandidate{{Number: 2, AcceptedVersion: 3}}, hq.NewWorkAsk, separate, []hq.MateChange{ownDraft(7, "")}, "")
	want := []LeaseStartPlace{{Place: "into", Change: 7}, {Place: "on", Change: 2, Version: 3}, {Place: "main", Without: []int{7}}}
	if !reflect.DeepEqual(d.Places, want) {
		t.Fatalf("card places = %+v, want %+v", d.Places, want)
	}
}

// Rows 3, 6, 7, 11 and 13: work that needs a change starts on its Accepted
// version only while that version holds its current work; otherwise it
// waits for the person's Accept, a merged change starts from main, a
// multi-repository change and a teammate's unaccepted Draft are refused.
// witness: internal/ops/lease_place.go | if ready { → if i >= 0 {
func TestLeaseStart_LPPlaceNeeds_StartsOnlyOnTheNeededAcceptedWork(t *testing.T) {
	t.Parallel()
	needs3 := LeasePlace{Grouping: PlaceSeparate, Needs: 3, Work: "Order page"}
	accepted := ownDraft(3, hq.DraftReady)
	accepted.StartPlace = hq.StartPlaceAccepted
	newer := ownDraft(3, hq.DraftReady)
	newer.StartPlace, newer.NewerThanAccepted = hq.StartPlaceAcceptFirst, true
	unaccepted := ownDraft(3, hq.DraftReady)
	unaccepted.StartPlace = hq.StartPlaceAcceptFirst
	multi := ownDraft(3, "")
	multi.StartPlace = hq.StartPlaceMultiRepository
	runPlaceCases(t, []placeCase{
		{name: "row 3 unaccepted Draft waits", own: []hq.MateChange{unaccepted}, place: needs3, want: "wait:3"},
		{name: "row 6 Accepted at the needed revision", own: []hq.MateChange{accepted}, candidates: []hq.StartCandidate{{Number: 3, AcceptedVersion: 1}}, place: needs3, want: "on:3@1", said: "#3's Accepted version 1"},
		{name: "row 6 setting main never drops the need", setting: hq.NewWorkMain, own: []hq.MateChange{accepted}, candidates: []hq.StartCandidate{{Number: 3, AcceptedVersion: 1}}, place: needs3, want: "on:3@1"},
		{name: "row 6 newer revision than accepted", own: []hq.MateChange{newer}, candidates: []hq.StartCandidate{{Number: 3, AcceptedVersion: 1, NewerThanAccepted: true}}, place: needs3, want: "wait:3"},
		{name: "row 7 merged", own: []hq.MateChange{{Number: 3, State: hq.ChangeMerged}}, place: needs3, want: "main", said: "since it merged"},
		{name: "row 11 teammate's Accepted version", candidates: []hq.StartCandidate{{Number: 3, AcceptedVersion: 2}}, place: needs3, want: "on:3@2"},
		{name: "row 11 teammate's unaccepted Draft", place: needs3, want: "refused"},
		{name: "row 13 several repositories", own: []hq.MateChange{multi}, place: needs3, want: "refused", said: "several repositories"},
	})
}

// A placement that opens a new Draft while HQ admits none is refused naming
// why; work into an open Draft still goes.
// witness: internal/ops/lease_place.go | case "", hq.NewDraftAdmitted: → case "", hq.NewDraftAdmitted, "too_many_open":
func TestLeaseStart_LPPlaceNewDraft_RefusesANewDraftHQWouldNotOpen(t *testing.T) {
	t.Parallel()
	runPlaceCases(t, []placeCase{
		{name: "too many open", newDraft: "too_many_open", own: []hq.MateChange{ownDraft(3, "")}, place: LeasePlace{Grouping: PlaceUnrelated, Work: "x"}, want: "refused", said: "as many open"},
		{name: "no owner", newDraft: "mate_has_no_owner", place: LeasePlace{Grouping: PlaceSeparate, Work: "x"}, want: "refused", said: "no person owns"},
		{name: "into still goes", newDraft: "too_many_open", own: []hq.MateChange{ownDraft(3, "")}, place: LeasePlace{Grouping: PlaceSameDraft, Into: 3, Work: "x"}, want: "into:3"},
		{name: "admitted", newDraft: hq.NewDraftAdmitted, place: LeasePlace{Grouping: PlaceUnrelated, Work: "x"}, want: "main"},
	})
}

// An acquire of a new branch that states no place while this Mate has an
// open Draft in the repository is refused before anything is reserved; with
// none open the choices stand as before.
// witness: internal/ops/lease_place.go | if open := ownOpenDrafts(own); len(open) > 0 { → if open := ownOpenDrafts(own); false {
func TestLeaseStart_LPPlaceUnplaced_NoSilentMainBesideAnOpenDraft(t *testing.T) {
	t.Parallel()
	gf, state := newStartGroup(t)
	state.Changes = []hq.MateChange{ownDraft(3, "")}
	_, err := LeaseAcquireStart(t.Context(), gf.deps, []string{groupHQPool}, startTestRepo, startTestBranch, "", LeaseStartRequest{})
	var pe *platform.PlatformError
	if !errors.As(err, &pe) || pe.Code != platform.ErrInvalidParameter || !strings.Contains(pe.Message, "#3") || !strings.Contains(pe.Suggestion, "place") {
		t.Fatalf("unplaced acquire beside #3 = %v, want a refusal naming #3 and place", err)
	}
	assertStartNothingHeld(t, gf)

	gf, _ = newStartGroup(t)
	got, err := LeaseAcquireStart(t.Context(), gf.deps, []string{groupHQPool}, startTestRepo, startTestBranch, "", LeaseStartRequest{})
	if err != nil || got.Offer == nil || len(got.Offer.Candidates) != 3 {
		t.Fatalf("unplaced acquire with no open Draft = %+v, %v; want the start choices", got.Offer, err)
	}
}

// A new branch's placement is kept past its leases until its change opens:
// an opening that finds no lease of the branch reads the kept base and
// combination, and a forgotten placement reads none.
// witness: internal/ops/lease_task.go | if found { → if false {
func TestLeaseStart_LPPlaceKept_OpensWithThePlacementAfterRelease(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	start := &topology.LeaseStart{Base: &topology.ChangeVersion{Number: 3, Version: 1}, Without: []int{}, Combine: []int{4}}
	if err := recordLeasePlacement(dir, &hq.RepoRef{AppID: "app", Repo: "web"}, "order-page", start); err != nil {
		t.Fatal(err)
	}
	opening, err := ReadLeaseOpening(dir, "app", "web", "order-page", "")
	if err != nil || !reflect.DeepEqual(opening.Base, start.Base) || !reflect.DeepEqual(opening.Combine, []int{4}) {
		t.Fatalf("opening after release = %+v, %v; want base #3@1 and combine [4]", opening, err)
	}
	if other, err := ReadLeaseOpening(dir, "app", "web", "other", ""); err != nil || other.Base != nil || other.Combine != nil {
		t.Fatalf("another branch's opening = %+v, %v; want none", other, err)
	}
	if err := ForgetLeasePlacement(dir, "app", "web", "order-page"); err != nil {
		t.Fatal(err)
	}
	if opening, err := ReadLeaseOpening(dir, "app", "web", "order-page", ""); err != nil || opening.Base != nil {
		t.Fatalf("opening after forget = %+v, %v; want none", opening, err)
	}
}
