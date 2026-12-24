package ops

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// The agent's answer to "should the person judge it together with an open
// Draft": into that Draft, a Draft of its own, or work unrelated to any.
const (
	PlaceSameDraft = "same-draft"
	PlaceSeparate  = "separate"
	PlaceUnrelated = "unrelated"
)

// LeasePlace is the agent's placement of new work before its first edit:
// the grouping (Into names the Draft of same-draft) and the change whose
// work it needs (Needs, zero for none). Work names the new work as its
// change will likely be titled.
type LeasePlace struct {
	Grouping string
	Into     int
	Needs    int
	Work     string
}

// LeaseStartInto is a placement into an open Draft of this Mate: the work
// goes onto that Draft's branch, never onto a new one.
type LeaseStartInto struct {
	Number int
	Branch string
}

// The card's why (LP-PLACE-*): separate work on an open Draft's files, work
// that needs a Draft no Accepted version holds yet, and work into a Draft
// set to merge.
const (
	PlaceWhySameFiles  = "same-files"
	PlaceWhyNeeds      = "needs"
	PlaceWhySetToMerge = "set-to-merge"
)

// ownOpenDrafts are the open code changes of this Mate in the repository
// (no recipe change), lowest number first.
func ownOpenDrafts(own []hq.MateChange) []hq.MateChange {
	var open []hq.MateChange
	for _, c := range own {
		if hq.ChangeIsOpen(c.State) && c.Number > 0 && !c.Recipe() {
			open = append(open, c)
		}
	}
	slices.SortFunc(open, func(a, b hq.MateChange) int { return a.Number - b.Number })
	return open
}

func ownChange(own []hq.MateChange, number int) (hq.MateChange, bool) {
	i := slices.IndexFunc(own, func(c hq.MateChange) bool { return c.Number == number })
	if i < 0 {
		return hq.MateChange{}, false
	}
	return own[i], true
}

// DraftSetToMerge is a Draft whose Accept is open (building) or kept (its
// failed build is the Mate's to repair): new work on it ends that Accept.
func DraftSetToMerge(c hq.MateChange) bool {
	if c.Standing.Draft == nil {
		return false
	}
	switch c.Standing.Draft.Kind {
	case hq.DraftAccepting, hq.DraftFailed:
		return true
	}
	return false
}

func changeNumbers(changes []hq.MateChange) string {
	named := make([]string, 0, len(changes))
	for _, c := range changes {
		named = append(named, fmt.Sprintf("#%d", c.Number))
	}
	switch len(named) {
	case 0:
		return ""
	case 1:
		return named[0]
	}
	return strings.Join(named[:len(named)-1], ", ") + " and " + named[len(named)-1]
}

// refuseUnplaced is an acquire of a new branch with no placement while
// this Mate has an open Draft in the repository: main is never silent.
func refuseUnplaced(open []hq.MateChange) error {
	return platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("Nothing was acquired: this Mate has %s open in this repository, and the call does not say where the new work goes.", changeNumbers(open)),
		fmt.Sprintf("Acquire again with place, not base or ask: for a Draft of its own that needs #%[1]d's code, place={\"grouping\":\"separate\",\"needs\":\"change:%[1]d\",\"work\":\"its name in a few words\"}. grouping is same-draft:%[1]d when the person judges it together with #%[1]d, separate for a Draft of its own, unrelated when it shares nothing with any; needs is change:%[1]d when it needs #%[1]d's code, else none.", open[0].Number))
}

// newDraftRefusal is HQ's no to a new Draft of this Mate, "" admitted or
// unread (an older HQ).
func newDraftRefusal(newDraft string, open []hq.MateChange) error {
	switch newDraft {
	case "", hq.NewDraftAdmitted:
		return nil
	case "too_many_open":
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("Nothing was acquired: HQ takes no new Draft of this Mate now, as it already has as many open as it may (%s in this repository).", changeNumbers(open)),
			"Add the work to an open Draft (place same-draft:N), or tell the person a Draft has to be merged or stopped first.")
	case "mate_has_no_owner":
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"Nothing was acquired: HQ takes no new Draft of this Mate, as no person owns the Mate.",
			"Tell the person the Mate needs an owner in Mate before it opens new work.")
	}
	return platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("Nothing was acquired: HQ takes no new Draft of this Mate now (%s).", newDraft),
		"Add the work to an open Draft (place same-draft:N), or tell the person why no new Draft opens.")
}

// placeDecision is decidePlace's answer: a start (Start, with Said, its one
// sentence), the person's card (Ask, with Why and Places), or work into an
// open Draft that starts nothing (Into).
type placeDecision struct {
	leaseStartDecision
	Said   string
	Into   *LeaseStartInto
	Why    string
	Places []LeaseStartPlace
}

// LeaseStartPlace is one row of the person's start card: into an open
// Draft (on its Branch), on a change's Accepted version (no Version: on the
// version the person's Accept of the change makes), or a new Draft from main
// without the listed changes' work.
type LeaseStartPlace struct {
	Place   string
	Change  int
	Version int
	Without []int
	Branch  string
	// SetToMerge is an into whose Draft is set to merge (DraftSetToMerge):
	// the added work ends that merge wish, which the card says.
	SetToMerge bool
}

// placeInto is the row that adds the work to open Draft c.
func placeInto(c hq.MateChange) LeaseStartPlace {
	return LeaseStartPlace{Place: "into", Change: c.Number, Branch: c.Branch, SetToMerge: DraftSetToMerge(c)}
}

// decidePlace turns the agent's placement into a place (lease_SENTENCES.md
// LP-PLACE-*). own is this Mate's changes in the repository, candidates the
// Accepted versions work can start on, setting the person's default and
// newDraft HQ's admission of a new Draft.
func decidePlace(candidates []hq.StartCandidate, setting string, place LeasePlace, own []hq.MateChange, newDraft string) (placeDecision, error) {
	open := ownOpenDrafts(own)
	switch place.Grouping {
	case PlaceSameDraft:
		c, ok := ownChange(open, place.Into)
		if !ok {
			return placeDecision{}, platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("Nothing was acquired: #%d is not an open Draft of this Mate in this repository, and work is never added to another Mate's or a teammate's Draft.", place.Into),
				"Place it separate: with needs change:N it starts on that change's Accepted version, otherwise from main.")
		}
		if DraftSetToMerge(c) {
			return setToMergeCard(c, open, newDraft), nil
		}
		return placeDecision{Into: &LeaseStartInto{Number: c.Number, Branch: c.Branch}}, nil
	case PlaceUnrelated:
		if place.Needs != 0 {
			return placeDecision{}, platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("Unrelated work needs nothing of #%d.", place.Needs), "Place work that needs a change's code separate with needs change:N.")
		}
		if err := newDraftRefusal(newDraft, open); err != nil {
			return placeDecision{}, err
		}
		d := placeDecision{leaseStartDecision: startOn(candidates, nil)}
		if len(open) > 0 {
			d.Said = fmt.Sprintf("A new Draft from main, because this work has nothing in common with %s.", changeNumbers(open))
		} else {
			d.Said = "A new Draft from main."
		}
		return d, nil
	case PlaceSeparate:
	default:
		return placeDecision{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			"Place needs grouping same-draft:N, separate or unrelated.", "Acquire again with a valid place.")
	}
	if err := newDraftRefusal(newDraft, open); err != nil {
		return placeDecision{}, err
	}
	if place.Needs != 0 {
		return placeOnNeeded(candidates, place.Needs, own)
	}
	// Separate work that needs nothing: on the files of an open Draft it is
	// a Draft of its own only on the person's word.
	if len(open) == 0 {
		return placeDecision{leaseStartDecision: startOn(candidates, nil), Said: "A new Draft from main."}, nil
	}
	without := make([]int, 0, len(open))
	for _, c := range open {
		without = append(without, c.Number)
	}
	if setting == hq.NewWorkMain {
		return placeDecision{leaseStartDecision: startOn(candidates, nil),
			Said: fmt.Sprintf("A new Draft from main, as the person's setting says: it will not show %s's work.", changeNumbers(open))}, nil
	}
	d := placeDecision{leaseStartDecision: leaseStartDecision{Ask: true}, Why: PlaceWhySameFiles}
	for _, c := range open {
		d.Places = append(d.Places, placeInto(c))
	}
	for _, c := range candidates {
		d.Places = append(d.Places, LeaseStartPlace{Place: "on", Change: c.Number, Version: c.AcceptedVersion})
	}
	d.Places = append(d.Places, LeaseStartPlace{Place: "main", Without: without})
	return d, nil
}

// setToMergeCard is work placed into an own Draft whose Accept is open or
// kept: the added work would end that merge wish, so it goes in only on the
// person's word, beside a new Draft from main while HQ admits one (synthesis
// §2.3, line 60).
func setToMergeCard(c hq.MateChange, open []hq.MateChange, newDraft string) placeDecision {
	d := placeDecision{leaseStartDecision: leaseStartDecision{Ask: true}, Why: PlaceWhySetToMerge,
		Places: []LeaseStartPlace{placeInto(c)}}
	if newDraftRefusal(newDraft, open) == nil {
		without := make([]int, 0, len(open))
		for _, o := range open {
			without = append(without, o.Number)
		}
		d.Places = append(d.Places, LeaseStartPlace{Place: "main", Without: without})
	}
	return d
}

// placeOnNeeded starts work that needs change n's code: on n's Accepted
// version while that version holds n's current work, from main once n is on
// main, and otherwise asks the person: into n, or on n once they accept it.
func placeOnNeeded(candidates []hq.StartCandidate, n int, own []hq.MateChange) (placeDecision, error) {
	c, mine := ownChange(own, n)
	if mine && c.OnMain() {
		return placeDecision{leaseStartDecision: startOn(candidates, nil),
			Said: fmt.Sprintf("A new Draft from main, which holds #%d's work since it landed.", n)}, nil
	}
	if mine && !hq.ChangeIsOpen(c.State) {
		return placeDecision{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("Nothing was acquired: #%d was closed, so no work starts on it.", n),
			"Tell the person the work needs #"+fmt.Sprint(n)+"'s code, which no Draft holds now; ask whether to start from main.")
	}
	if mine && c.StartPlace == hq.StartPlaceMultiRepository {
		return placeDecision{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("Nothing was acquired: #%d spans several repositories, so no Draft starts on it.", n),
			fmt.Sprintf("Add the work to #%d (place same-draft:%d), or start it once #%d has merged.", n, n, n))
	}
	i := startCandidate(candidates, n)
	ready := i >= 0 && !candidates[i].NewerThanAccepted && (!mine || (!c.NewerThanAccepted && (c.StartPlace == "" || c.StartPlace == hq.StartPlaceAccepted)))
	if ready {
		d := placeDecision{leaseStartDecision: startOn(candidates, &candidates[i])}
		d.Said = fmt.Sprintf("A new Draft built on #%d's Accepted version %d.", n, candidates[i].AcceptedVersion)
		return d, nil
	}
	if !mine {
		return placeDecision{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("Nothing was acquired: #%d is not this Mate's open Draft, and no Accepted version of it holds its current work.", n),
			fmt.Sprintf("If #%d has merged, its work is on main: acquire again with needs none. If it is a teammate's open Draft, tell the person it needs accepting first; a teammate's Draft is never added to.", n))
	}
	return placeDecision{leaseStartDecision: leaseStartDecision{Ask: true}, Why: PlaceWhyNeeds, Places: []LeaseStartPlace{
		placeInto(c), {Place: "on", Change: n},
	}}, nil
}

// leasePlacementsDir keeps each new branch's placement past its leases'
// release, until its change opens: a reacquire of the pushed branch starts
// no new placement, and its open still carries the base and the combination.
const leasePlacementsDir = "lease-placements"

func leasePlacementPath(stateDir, appID, repo, branch string) string {
	key := sha256.Sum256([]byte(appID + "\x00" + repo + "\x00" + branch))
	return filepath.Join(stateDir, leasePlacementsDir, fmt.Sprintf("%x.json", key[:16]))
}

// recordLeasePlacement keeps start as branch's placement in its HQ
// repository; a nil start or no HQ repository keeps nothing.
func recordLeasePlacement(stateDir string, placement *hq.RepoRef, branch string, start *topology.LeaseStart) error {
	if stateDir == "" || placement == nil || start == nil {
		return nil
	}
	data, err := json.Marshal(start)
	if err != nil {
		return fmt.Errorf("encode the branch's placement: %w", err)
	}
	path := leasePlacementPath(stateDir, placement.AppID, placement.Repo, branch)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create the placement directory: %w", err)
	}
	return atomicWriteFile(path, data)
}

// readLeasePlacement is branch's kept placement; found is false for none.
func readLeasePlacement(stateDir, appID, repo, branch string) (start topology.LeaseStart, found bool, err error) {
	data, err := os.ReadFile(leasePlacementPath(stateDir, appID, repo, branch))
	if errors.Is(err, os.ErrNotExist) {
		return start, false, nil
	}
	if err != nil {
		return start, false, fmt.Errorf("read the branch's placement: %w", err)
	}
	if err := json.Unmarshal(data, &start); err != nil {
		return start, false, fmt.Errorf("decode the branch's placement: %w", err)
	}
	return start, true, nil
}

// ForgetLeasePlacement drops branch's kept placement once HQ holds it in the
// opened change.
func ForgetLeasePlacement(stateDir, appID, repo, branch string) error {
	err := os.Remove(leasePlacementPath(stateDir, appID, repo, branch))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("forget the branch's placement: %w", err)
	}
	return nil
}

// impliedNeedsPlace is the place an unplaced acquire states by naming an
// own open Draft whose current work is not accepted, in combine, ask's likely
// or base: work that needs that Draft, whose card asks the person whatever the
// agent says (nil: it names none such).
func impliedNeedsPlace(candidates []hq.StartCandidate, own []hq.MateChange, branch string, request LeaseStartRequest) *LeasePlace {
	named := slices.Clone(request.Combine)
	work := branch
	if request.Ask != nil {
		named = append(named, request.Ask.Likely)
		work = cmp.Or(request.Ask.Work, branch)
	}
	if request.Base != nil {
		named = append(named, request.Base.Number)
	}
	for _, c := range ownOpenDrafts(own) {
		i := startCandidate(candidates, c.Number)
		accepted := (c.AcceptedVersion != 0 || i >= 0) && !c.NewerThanAccepted && (i < 0 || !candidates[i].NewerThanAccepted)
		if slices.Contains(named, c.Number) && !accepted {
			return &LeasePlace{Grouping: PlaceSeparate, Needs: c.Number, Work: work}
		}
	}
	return nil
}

// placeNewBranch places a new branch by the agent's placement (decidePlace).
// With none it refuses while this Mate has an open Draft in the repository
// (no silent main), and otherwise leaves the start to decideStart (placed
// false).
func placeNewBranch(read hq.MateRead, candidates []hq.StartCandidate, preference, repo, from string, request LeaseStartRequest) (leaseStartDecision, *LeaseStartOffer, bool, error) {
	own, err := read.Changes(repo)
	if err != nil {
		return leaseStartDecision{}, nil, true, leaseStartUnavailable(err.Error())
	}
	if request.Place == nil {
		if open := ownOpenDrafts(own); len(open) > 0 {
			return leaseStartDecision{}, nil, true, refuseUnplaced(open)
		}
		return leaseStartDecision{}, nil, false, nil
	}
	if from != "" {
		return leaseStartDecision{}, nil, true, platform.NewPlatformError(platform.ErrInvalidParameter,
			"A placed new branch starts where its place says, never from a commit.", "Leave from out and acquire again with place.")
	}
	newDraft, _ := read.NewDraft()
	placed, err := decidePlace(candidates, preference, *request.Place, own, newDraft)
	switch {
	case err != nil:
		return leaseStartDecision{}, nil, true, err
	case placed.Into != nil:
		return leaseStartDecision{}, &LeaseStartOffer{Repo: repo, Into: placed.Into}, true, nil
	case placed.Ask:
		return leaseStartDecision{}, placedCard(repo, candidates, request.Place.Work, placed), true, nil
	}
	decision := placed.leaseStartDecision
	decision.Said = placed.Said
	return decision, nil, true, nil
}

// placeOnPushedBranch is the placement of a branch origin already holds: it
// starts nothing (its start was decided when it was cut, LP-PLACE-KEPT);
// work placed into an open Draft whose branch it is says so, and work placed
// into a Draft on another branch is told that Draft's branch.
func placeOnPushedBranch(source LeaseStartSource, branch, app, repo string, request LeaseStartRequest) (leaseStartDecision, *LeaseStartOffer, error) {
	if request.Place == nil || request.Place.Grouping != PlaceSameDraft {
		return leaseStartDecision{}, nil, nil
	}
	read, candidates, preference, err := readLeaseStartState(source, app, repo)
	if err != nil {
		return leaseStartDecision{}, nil, err
	}
	own, err := read.Changes(repo)
	if err != nil {
		return leaseStartDecision{}, nil, leaseStartUnavailable(err.Error())
	}
	placed, err := decidePlace(candidates, preference, *request.Place, own, "")
	switch {
	case err != nil:
		return leaseStartDecision{}, nil, err
	case placed.Ask:
		return leaseStartDecision{}, placedCard(repo, candidates, request.Place.Work, placed), nil
	}
	if placed.Into.Branch != branch {
		return leaseStartDecision{}, &LeaseStartOffer{Repo: repo, Into: placed.Into}, nil
	}
	return leaseStartDecision{Said: IntoDraftWords(*placed.Into)}, nil, nil
}

// placedCard is the person's card for a placement (decidePlace's Ask). Its
// likely mark, which an older card draws, names a change only where the
// placement does: the Accepted version of the change the work needs.
func placedCard(repo string, candidates []hq.StartCandidate, work string, placed placeDecision) *LeaseStartOffer {
	ask := &LeaseStartAsk{Work: work, Reason: StartNothingInCommon}
	if placed.Why == PlaceWhyNeeds {
		for _, p := range placed.Places {
			if p.Place == "on" && startCandidate(candidates, p.Change) >= 0 {
				ask.Likely, ask.Reason = p.Change, StartSameFiles
			}
		}
	}
	return &LeaseStartOffer{Repo: repo, Candidates: candidates, Ask: ask, Why: placed.Why, Places: placed.Places}
}

// IntoDraftWords is the one sentence of work added to an open Draft.
func IntoDraftWords(into LeaseStartInto) string {
	return fmt.Sprintf("Adding this to #%d.", into.Number)
}

// keepLeasePlacement keeps the start the first fresh lease of branch was cut
// with past its leases (LP-PLACE-KEPT); a write that fails is that lease's
// note.
func keepLeasePlacement(stateDir string, placement *hq.RepoRef, branch string, fresh []*groupMember) {
	for _, m := range fresh {
		if m.rec.Start == nil || m.uninstalled != "" {
			continue
		}
		if err := recordLeasePlacement(stateDir, placement, branch, m.rec.Start); err != nil {
			m.view.Note = joinNotes(m.view.Note, fmt.Sprintf("the branch's placement was not kept past its leases, so an open after they are released starts it from main: %v", err))
		}
		return
	}
}
