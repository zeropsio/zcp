package ops

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/zeropsio/zcp/internal/devsup"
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
	place      LeasePlace
	// want: "into:N", "main", "on:N@v", "card" (same files), "card:<why>", or "refused".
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

// keptDraft is ownDraft with the person's Accept kept for its repair.
func keptDraft(n int, kind string) hq.MateChange {
	c := ownDraft(n, kind)
	c.AcceptKept = true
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
	case d.Into != nil:
		return fmt.Sprintf("into:%d", d.Into.Number)
	case d.Ask && d.Why != PlaceWhySameFiles:
		return "card:" + d.Why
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
			d, err := decidePlace(tc.candidates, setting, tc.place, tc.own)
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
// a Draft that holds a person's Accept is the person's card (into it, or main), and another
// Mate's or a teammate's Draft is never added to.
// witness: internal/ops/lease_place.go | if !ok { → if !ok && false {
// witness: internal/ops/lease_place.go | if c.ProtectsAcceptance() { → if false {
// witness: internal/hq/self.go | return c.AcceptKept || c.Standing.Draft != nil → return c.Standing.Draft != nil
// witness: internal/ops/lease_place.go | Lacks: lackedBy(c, place.Needs, own) → Lacks: 0
// witness: internal/ops/lease_place.go | mine && needed.OnMain() → mine && !needed.OnMain()
// witness: internal/ops/lease_place.go | c.Base != nil && c.Base.Number == needs → false
// witness: internal/ops/lease_place.go | slices.Contains(c.Combines, needs) → false
func TestLeaseStart_LPPlaceInto_AddsOnlyToOwnOpenDrafts(t *testing.T) {
	t.Parallel()
	same := LeasePlace{Grouping: PlaceSameDraft, Into: 3, Work: "Cake filter"}
	runPlaceCases(t, []placeCase{
		{name: "row 1 follow-up on an open Draft", own: []hq.MateChange{ownDraft(3, hq.DraftReady)}, place: same, want: "into:3"},
		{name: "row 5 Draft accepting", own: []hq.MateChange{ownDraft(3, hq.DraftAccepting)}, place: same, want: "card:set-to-merge"},
		{name: "row 5 Draft whose failed build kept the Accept", own: []hq.MateChange{keptDraft(3, hq.DraftFailed)}, place: same, want: "card:set-to-merge"},
		{name: "row 5 its repair on the way, the Accept kept", own: []hq.MateChange{keptDraft(3, hq.DraftWorking)}, place: same, want: "card:set-to-merge"},
		{name: "row 1 a failed Draft whose Accept ended", own: []hq.MateChange{ownDraft(3, hq.DraftFailed)}, place: same, want: "into:3"},
		{name: "row 11 teammate's Draft", own: []hq.MateChange{ownDraft(4, "")}, candidates: []hq.StartCandidate{{Number: 3, AcceptedVersion: 1}}, place: same, want: "refused", said: "never added"},
		{name: "merged Draft", own: []hq.MateChange{{Number: 3, State: hq.ChangeMerged}}, place: same, want: "refused"},
	})
	if got := IntoDraftWords(LeaseStartInto{Number: 3}); got != "Adding this to #3." {
		t.Fatalf("into words = %q", got)
	}
	onFive := ownDraft(3, hq.DraftReady)
	onFive.Base = &hq.ChangeBase{Number: 5, Version: 1}
	combined := ownDraft(3, hq.DraftReady)
	combined.Combines = []int{5}
	for _, tc := range []struct {
		name  string
		draft hq.MateChange
		needs hq.MateChange
		lacks int
	}{
		{"the needed Draft is another", ownDraft(3, hq.DraftReady), ownDraft(5, hq.DraftReady), 5},
		{"the Draft starts on it", onFive, ownDraft(5, hq.DraftReady), 0},
		{"the Draft starts on a teammate's", onFive, ownDraft(6, hq.DraftReady), 0},
		{"the Draft combines it", combined, ownDraft(5, hq.DraftReady), 0},
		{"main holds it", ownDraft(3, hq.DraftReady), hq.MateChange{Number: 5, State: hq.ChangeMerged}, 0},
	} {
		d, err := decidePlace(nil, hq.NewWorkAsk, LeasePlace{Grouping: PlaceSameDraft, Into: 3, Needs: 5, Work: "Cake filter"}, []hq.MateChange{tc.draft, tc.needs})
		if err != nil || d.Into == nil || d.Into.Lacks != tc.lacks {
			t.Fatalf("%s: placed %+v, %v; want into #3 lacking %d", tc.name, d.Into, err, tc.lacks)
		}
		if said := IntoDraftWords(*d.Into); strings.Contains(said, "#5") != (tc.lacks != 0) {
			t.Errorf("%s: said %q", tc.name, said)
		}
	}
	accepting := ownDraft(3, hq.DraftAccepting)
	accepting.AcceptWish = hq.AcceptAlone
	d, _ := decidePlace(nil, hq.NewWorkAsk, same, []hq.MateChange{accepting})
	want := []LeaseStartPlace{{Place: "into", Change: 3, Branch: "work-3", EndsAccept: true, AcceptWish: hq.AcceptAlone}, {Place: "main", Without: []int{3}}}
	if !reflect.DeepEqual(d.Places, want) {
		t.Fatalf("set-to-merge card = %+v, want %+v", d.Places, want)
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
// witness: internal/ops/lease_place.go | EndsAccept: c.ProtectsAcceptance(), → EndsAccept: false,
func TestLeaseStart_LPPlaceSeparate_AsksThePersonOnTheirOpenDraftsFiles(t *testing.T) {
	t.Parallel()
	separate := LeasePlace{Grouping: PlaceSeparate, Work: "Cake sizes"}
	runPlaceCases(t, []placeCase{
		{name: "row 4 open Draft asks", own: []hq.MateChange{ownDraft(7, "")}, place: separate, want: "card"},
		{name: "row 4 setting main", setting: hq.NewWorkMain, own: []hq.MateChange{ownDraft(7, "")}, place: separate, want: "main", said: "will not show #7's work"},
		{name: "no open Draft", place: separate, want: "main"},
	})
	d, _ := decidePlace([]hq.StartCandidate{{Number: 2, AcceptedVersion: 3}}, hq.NewWorkAsk, separate, []hq.MateChange{ownDraft(7, "")})
	want := []LeaseStartPlace{{Place: "into", Change: 7, Branch: "work-7"}, {Place: "on", Change: 2, Version: 3}, {Place: "main", Without: []int{7}}}
	if !reflect.DeepEqual(d.Places, want) {
		t.Fatalf("card places = %+v, want %+v", d.Places, want)
	}
	if d, _ := decidePlace(nil, hq.NewWorkAsk, separate, []hq.MateChange{ownDraft(3, hq.DraftAccepting), ownDraft(7, "")}); !d.Places[0].EndsAccept || d.Places[1].EndsAccept {
		t.Fatalf("card places = %+v, want #3 alone ending an Accept", d.Places)
	}
}

// Rows 3, 6, 7, 11 and 13: work that needs a change starts on its Accepted
// version only while that version holds its current work; otherwise the
// person's card offers into it or on it once accepted; a change on main
// (merged, or landed with another) starts from main; a multi-repository
// change and a teammate's unaccepted Draft are refused.
// witness: internal/ops/lease_place.go | if ready { → if ready || i >= 0 {
// witness: internal/ops/lease_place.go | open Draft in one code repository, tell → open Draft, tell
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
		{name: "row 3 unaccepted Draft asks", own: []hq.MateChange{unaccepted}, place: needs3, want: "card:needs"},
		{name: "row 6 Accepted at the needed revision", own: []hq.MateChange{accepted}, candidates: []hq.StartCandidate{{Number: 3, AcceptedVersion: 1}}, place: needs3, want: "on:3@1", said: "#3's Accepted version 1"},
		{name: "row 6 setting main never drops the need", setting: hq.NewWorkMain, own: []hq.MateChange{accepted}, candidates: []hq.StartCandidate{{Number: 3, AcceptedVersion: 1}}, place: needs3, want: "on:3@1"},
		{name: "row 6 newer revision than accepted", own: []hq.MateChange{newer}, candidates: []hq.StartCandidate{{Number: 3, AcceptedVersion: 1, NewerThanAccepted: true}}, place: needs3, want: "card:needs"},
		{name: "row 7 merged", own: []hq.MateChange{{Number: 3, State: hq.ChangeMerged}}, place: needs3, want: "main", said: "since it landed"},
		{name: "row 7 landed with another", own: []hq.MateChange{{Number: 3, State: hq.ChangeClosed, LandedWith: 5}}, place: needs3, want: "main", said: "since it landed"},
		{name: "closed", own: []hq.MateChange{{Number: 3, State: hq.ChangeClosed}}, place: needs3, want: "refused", said: "was closed"},
		{name: "row 11 teammate's Accepted version", candidates: []hq.StartCandidate{{Number: 3, AcceptedVersion: 2}}, place: needs3, want: "on:3@2"},
		{name: "row 11 teammate's unaccepted Draft", place: needs3, want: "refused"},
		{name: "row 13 several repositories", own: []hq.MateChange{multi}, place: needs3, want: "refused", said: "several code repositories"},
	})
	// HQ names no working Draft of a teammate, so the refusal says both.
	_, err := decidePlace(nil, hq.NewWorkAsk, needs3, nil)
	var refused *platform.PlatformError
	if !errors.As(err, &refused) || !strings.Contains(refused.Suggestion, "in one code repository, tell the person it needs accepting first") || !strings.Contains(refused.Suggestion, "on one that spans several no Draft starts, so start the work once #3 has merged") {
		t.Errorf("a teammate's Draft is refused with %+v, want accepting first only for one code repository", refused)
	}
	d, _ := decidePlace(nil, hq.NewWorkAsk, needs3, []hq.MateChange{unaccepted})
	want := []LeaseStartPlace{{Place: "into", Change: 3, Branch: "work-3"}, {Place: "on", Change: 3}}
	if !reflect.DeepEqual(d.Places, want) {
		t.Fatalf("needs card = %+v, want %+v", d.Places, want)
	}
}

// A held branch keeps its start, and a placement into a Draft is answered as
// on a pushed branch: another Draft's branch is named, the Draft whose branch
// it is says one sentence, and a Draft that holds a person's Accept is the person's card.
// witness: internal/ops/lease_group.go | placed, offer, err := placeOnPushedBranch(source, branch, app, repo, *request) → placed, offer, err := leaseStartDecision{}, (*LeaseStartOffer)(nil), error(nil)
func TestLeaseStart_LPPlaceHeld_HeldBranchAnswersItsPlace(t *testing.T) {
	t.Parallel()
	gf, state := newStartGroup(t)
	gf.deps.StartSource.Ref = func(context.Context, string, string) (string, error) { return groupBase, nil }
	held := ownDraft(3, "")
	held.Branch = startTestBranch
	state.Changes = []hq.MateChange{held, ownDraft(4, "")}
	acquire := func(into int) (LeaseAcquireOutcome, error) {
		return LeaseAcquireStart(t.Context(), gf.deps, []string{groupHQPool}, startTestRepo, startTestBranch, "",
			LeaseStartRequest{Place: &LeasePlace{Grouping: PlaceSameDraft, Into: into, Work: "x"}})
	}
	if got, err := acquire(3); err != nil || got.Offer != nil || got.Placed != "Adding this to #3." {
		t.Fatalf("first acquire into #3 = %+v, %v; want the lease and its sentence", got, err)
	}
	if got, err := acquire(4); err != nil || got.Offer == nil || got.Offer.Into == nil || got.Offer.Into.Number != 4 || got.Offer.Into.Branch != "work-4" {
		t.Fatalf("held branch placed into #4 = %+v, %v; want #4's branch named", got.Offer, err)
	}
	if got, err := acquire(3); err != nil || got.Offer != nil || got.Placed != "Adding this to #3." {
		t.Fatalf("held branch placed into #3 = %+v, %v; want its sentence", got, err)
	}
	state.Changes[0].Standing.Draft = &hq.StandingSide{Kind: hq.DraftAccepting}
	if got, err := acquire(3); err != nil || got.Offer == nil || got.Offer.Why != PlaceWhySetToMerge {
		t.Fatalf("held branch placed into #3 accepted = %+v, %v; want the card", got.Offer, err)
	}
}

// HQ's limit on this Mate's Drafts outside a task never refuses a new
// branch: the task the work may belong to is bound only after the acquire.
// The agent is told what waits, on the start and on the person's card; work
// into an open Draft is told nothing.
// witness: internal/ops/lease_place.go | decision.Said, decision.Waits = placed.Said, waits → decision.Said = placed.Said
// witness: internal/ops/lease_place.go | card.Waits = waits → card.Waits = ""
func TestLeaseStart_LPPlaceNewDraft_StartsPastTheLimitSayingWhatWaits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, newDraft string
		place          LeasePlace
		want           string
		waits          string
	}{
		{"too many open", "too_many_open", LeasePlace{Grouping: PlaceUnrelated, Work: "x"}, "main", "until fewer Drafts outside a task are open"},
		{"no owner", "mate_has_no_owner", LeasePlace{Grouping: PlaceUnrelated, Work: "x"}, "main", "no person owns"},
		{"a reason zcp does not know", "paused", LeasePlace{Grouping: PlaceUnrelated, Work: "x"}, "main", "paused"},
		{"the card says it too", "too_many_open", LeasePlace{Grouping: PlaceSeparate, Work: "x"}, "card", "until fewer Drafts outside a task are open"},
		{"into opens none", "too_many_open", LeasePlace{Grouping: PlaceSameDraft, Into: 3, Work: "x"}, "into", ""},
		{"admitted", hq.NewDraftAdmitted, LeasePlace{Grouping: PlaceUnrelated, Work: "x"}, "main", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gf, state := newStartGroup(t)
			state.Changes, state.NewDraft = []hq.MateChange{ownDraft(3, ""), draftElsewhere("")}, tc.newDraft
			got, err := LeaseAcquireStart(t.Context(), gf.deps, []string{groupHQPool}, startTestRepo, startTestBranch, "", LeaseStartRequest{Place: &tc.place})
			if err != nil {
				t.Fatalf("acquire = %v, want no refusal", err)
			}
			kind, waits := "main", got.Waits
			if got.Offer != nil {
				kind, waits = "card", got.Offer.Waits
				if got.Offer.Into != nil {
					kind = "into"
				}
			}
			if kind != tc.want || (waits == "") != (tc.waits == "") || !strings.Contains(waits, tc.waits) {
				t.Fatalf("acquire = %s saying %q, want %s saying %q", kind, waits, tc.want, tc.waits)
			}
		})
	}
}

// draftElsewhere is open Draft #8 in the application's other repository.
func draftElsewhere(kind string) hq.MateChange {
	c := ownDraft(8, kind)
	c.Repos[0].Repo = "api"
	return c
}

// A Draft is the application's: work goes into it from a repository it does
// not touch yet, whose copy starts the Draft's branch from main.
// witness: internal/ops/lease_place.go | if c != nil && !slices.ContainsFunc( → if false && !slices.ContainsFunc(
// witness: internal/ops/lease_place.go | if joined != nil && placed.Into.Number == joined.Number { → if false {
// witness: internal/ops/lease_place.go | return join(*placed.Into) → return join(LeaseStartInto{Number: placed.Into.Number})
// witness: internal/ops/lease_place.go | 		if c.Base != nil { → 		if false {
func TestLeaseStart_LPPlaceSecondRepo_ADraftTakesWorkInARepositoryItDoesNotTouch(t *testing.T) {
	t.Parallel()
	into := func(n int) LeaseStartRequest {
		return LeaseStartRequest{Place: &LeasePlace{Grouping: PlaceSameDraft, Into: n, Work: "x"}}
	}
	acquire := func(t *testing.T, branch, onOrigin string, request LeaseStartRequest, changes ...hq.MateChange) (LeaseAcquireOutcome, error) {
		t.Helper()
		gf, state := newStartGroup(t)
		gf.deps.StartSource.Ref = func(context.Context, string, string) (string, error) { return onOrigin, nil }
		state.Changes = changes
		gf.ssh.setHandler(func(_, command string) ([]byte, error) {
			if strings.Contains(command, "fetch -q --prune --filter=blob:none origin") {
				return leaseCheckoutAnswer(command, leaseBaseMarker+groupBase+"\n"), nil
			}
			return nil, nil
		})
		return LeaseAcquireStart(t.Context(), gf.deps, []string{groupHQPool}, startTestRepo, branch, "", request)
	}
	if got, err := acquire(t, startTestBranch, "", into(8), draftElsewhere("")); err != nil || got.Offer == nil || got.Offer.Into == nil || got.Offer.Into.Branch != "work-8" {
		t.Fatalf("another branch placed into #8 = %+v, %v; want #8's branch named", got.Offer, err)
	}
	if got, err := acquire(t, "work-8", "", into(8), draftElsewhere("")); err != nil || got.Offer != nil || len(got.Leases) != 1 || got.Leases[0].Start == nil || got.Leases[0].Start.Base != nil || got.Placed != "Adding this to #8." {
		t.Fatalf("#8's branch placed into #8 = %+v, %v; want a lease from main and its sentence", got, err)
	}
	needing := into(8)
	needing.Place.Needs = 3
	if got, err := acquire(t, "work-8", "", needing, draftElsewhere(""), ownDraft(3, "")); err != nil || !strings.Contains(got.Placed, "#3") {
		t.Fatalf("#8's branch for work that needs #3 = %+v, %v; want #3 named", got, err)
	}
	if got, err := acquire(t, "work-8", groupBase, into(8), draftElsewhere("")); err != nil || got.Offer != nil || got.Placed != "Adding this to #8." {
		t.Fatalf("#8's pushed branch placed into #8 = %+v, %v; want its sentence", got, err)
	}
	if got, err := acquire(t, "work-8", "", into(8), draftElsewhere(hq.DraftAccepting)); err != nil || got.Offer == nil || got.Offer.Why != PlaceWhySetToMerge {
		t.Fatalf("#8 accepted = %+v, %v; want the card", got.Offer, err)
	}
	// The answer of that card names no place; a Draft here changes nothing.
	if got, err := acquire(t, "work-8", "", LeaseStartRequest{}, draftElsewhere(hq.DraftAccepting), ownDraft(3, "")); err != nil || got.Offer != nil || len(got.Leases) != 1 || got.Placed != "Adding this to #8." {
		t.Fatalf("#8's branch with no place = %+v, %v; want a lease and its sentence", got, err)
	}
	based := draftElsewhere("")
	based.Base = &hq.ChangeBase{Number: 5, Version: 1}
	var pe *platform.PlatformError
	if got, err := acquire(t, "work-8", "", into(8), based); !errors.As(err, &pe) || !strings.Contains(pe.Message, "#8 starts on #5's Accepted version") {
		t.Fatalf("#8 on another change's version = %+v, %v; want told it stays in its repository", got, err)
	}
	merged := draftElsewhere("")
	merged.State = hq.ChangeMerged
	if got, err := acquire(t, "work-8", "", into(8), merged); err == nil {
		t.Fatalf("a merged #8 took work: %+v", got)
	}
}

// An acquire of a new branch that states no place while this Mate has an
// open Draft in the repository is refused before anything is reserved; with
// none open the choices stand as before.
// witness: internal/ops/lease_place.go | if open := ownOpenDrafts(own); len(open) > 0 { → if open := ownOpenDrafts(own); false {
// witness: internal/ops/lease_place.go | \"needs\":\"change:%[1]d\" → \"needs\":\"none\"
func TestLeaseStart_LPPlaceUnplaced_NoSilentMainBesideAnOpenDraft(t *testing.T) {
	t.Parallel()
	gf, state := newStartGroup(t)
	state.Changes = []hq.MateChange{ownDraft(3, "")}
	_, err := LeaseAcquireStart(t.Context(), gf.deps, []string{groupHQPool}, startTestRepo, startTestBranch, "", LeaseStartRequest{})
	var pe *platform.PlatformError
	if !errors.As(err, &pe) || pe.Code != platform.ErrInvalidParameter || !strings.Contains(pe.Message, "#3") || !strings.Contains(pe.Suggestion, "place") {
		t.Fatalf("unplaced acquire beside #3 = %v, want a refusal naming #3 and place", err)
	}
	if !strings.Contains(pe.Suggestion, `"needs":"change:3"`) || !strings.Contains(pe.Suggestion, "same-draft:3") {
		t.Fatalf("unplaced refusal suggestion = %q, want the place to state written out for #3", pe.Suggestion)
	}
	assertStartNothingHeld(t, gf)

	gf, _ = newStartGroup(t)
	got, err := LeaseAcquireStart(t.Context(), gf.deps, []string{groupHQPool}, startTestRepo, startTestBranch, "", LeaseStartRequest{})
	if err != nil || got.Offer == nil || len(got.Offer.Candidates) != 3 {
		t.Fatalf("unplaced acquire with no open Draft = %+v, %v; want the start choices", got.Offer, err)
	}
}

// witness: internal/ops/lease_group.go | 	keepLeasePlacement(d.StateDir, placement, branch, fresh) → 	_ = placement
func TestLeaseAcquire_LPPlaceFirst_KeepsThePlacementBeforeThePrepare(t *testing.T) {
	t.Parallel()
	gf, _ := newStartGroup(t)
	var mu sync.Mutex
	reads, kept := 0, 0
	gf.ssh.setHandler(func(_, command string) ([]byte, error) {
		switch {
		case strings.Contains(command, "fetch -q --prune --filter=blob:none origin"):
			return leaseCheckoutAnswer(command, leaseBaseMarker+startTestHead+"\n"), nil
		case strings.Contains(command, devsup.DeclarationPath):
			mu.Lock()
			defer mu.Unlock()
			reads++
			if _, found, _ := readLeasePlacement(gf.stateDir, "app", "web", startTestBranch); found {
				kept++
			}
		}
		return nil, nil
	})
	if _, err := LeaseAcquireStart(t.Context(), gf.deps, []string{groupHQPool, groupWebPool}, startTestRepo, startTestBranch, "",
		LeaseStartRequest{Base: &topology.ChangeVersion{Number: 2, Version: 3}}); err != nil {
		t.Fatalf("LeaseAcquireStart: %v", err)
	}
	if reads == 0 || kept != reads {
		t.Errorf("the placement was kept at %d of %d reads of a copy's declaration, want at each: the prepare runs after them", kept, reads)
	}
}

// A new branch's placement is kept past its leases until its change opens:
// an opening that finds no lease of the branch reads the kept base and
// combination, and a forgotten placement reads none.
// witness: internal/ops/lease_task.go | if found { → if found && false {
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
