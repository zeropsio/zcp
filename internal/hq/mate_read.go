package hq

import (
	"errors"
	"fmt"
	"slices"
)

// MatePart is one optional part of the Mate state a read asks HQ to include.
type MatePart string

const (
	MatePartApp               MatePart = "app"
	MatePartRepos             MatePart = "repos"
	MatePartChanges           MatePart = "changes"
	MatePartPreviewBuilds     MatePart = "previewBuilds"
	MatePartInventoryBranches MatePart = "inventoryBranches"
	MatePartProblems          MatePart = "problems"
	MatePartChief             MatePart = "chief"
	MatePartStartCandidates   MatePart = "startCandidates"
)

func everyMatePart() []MatePart {
	return []MatePart{
		MatePartApp,
		MatePartRepos,
		MatePartChanges,
		MatePartPreviewBuilds,
		MatePartInventoryBranches,
		MatePartProblems,
		MatePartChief,
		MatePartStartCandidates,
	}
}

func mateParts(parts []MatePart) map[MatePart]bool {
	asked := make(map[MatePart]bool, len(parts))
	for _, part := range parts {
		asked[part] = true
	}
	return asked
}

// MateReadKind is whether HQ answered the read of the Mate's state.
type MateReadKind uint8

const (
	MateUnreadable MateReadKind = iota
	MateHeard
)

// MateRead is HQ's answer to one read of the Mate's state, or why there is
// none: HQ unavailable (an UnavailableError cause), its refusal, or an answer
// zcp cannot decode.
type MateRead struct {
	Kind  MateReadKind
	Cause error

	state MateState
	// patched is a whole read with deliveries applied after it (Delivered).
	patched bool
	// wakes are the wakes delivered with the read: the ones the state
	// file's deliveries named before HQ was asked and the caller had not
	// acted on (ReadMateAfter). A patch carries none: a wake delivery asks
	// a whole read, and a wake travels with that one read (Delivered).
	wakes []MateWake
}

// Wakes are the wakes delivered with the read, the latest last: each was
// delivered before HQ answered, so the read tells what its change is, and a
// wake is acted on once, against the read that carries it (docs/spec-mate.md
// §2.8e Sleep and wake).
func (r MateRead) Wakes() []MateWake { return r.wakes }

// HeardMateRead carries a state HQ answered whole, as facts gives it.
func HeardMateRead(facts MateFacts) MateRead {
	return MateRead{Kind: MateHeard, state: NewMateState(facts)}
}

// HeardState carries state, as HQ answered it, as a heard read.
func HeardState(state MateState) MateRead {
	return MateRead{Kind: MateHeard, state: state}
}

// ReadMate asks HQ for the Mate's state now; ErrNoIdentity without a source.
func (id Identity) ReadMate(parts ...MatePart) MateRead {
	if id.State == nil {
		return MateRead{Cause: ErrNoIdentity}
	}
	return id.State.Read(parts...)
}

func (c Client) ReadMate(parts ...MatePart) MateRead { return c.id.ReadMate(parts...) }

// ReadMateAfter is HQ's answer asked after names, a read of the state file
// (MateStateSource.Named, its one maker), carrying the wakes names'
// deliveries carry that acted does not name (MateStateNamed.WakesAfter):
// every wake the read carries was delivered before HQ answered, so the read
// lists its change, and the wakes are the ones the caller read, never a
// second read of the file that could fail or differ. ErrNoIdentity without
// a source.
func (id Identity) ReadMateAfter(names MateStateNamed, acted map[string]bool, parts ...MatePart) MateRead {
	read := id.ReadMate(parts...)
	read.wakes = names.WakesAfter(acted)
	return read
}

// TakingWakesOf is r carrying, before its own, the wakes of earlier, a read
// r replaces before anyone took it: a wake is acted on once, so it travels on
// with the read that replaced the one handed with it.
func (r MateRead) TakingWakesOf(earlier MateRead) MateRead {
	wakes := slices.Clone(earlier.wakes)
	for _, w := range r.wakes {
		if !slices.ContainsFunc(wakes, func(k MateWake) bool { return k.Delivery == w.Delivery }) {
			wakes = append(wakes, w)
		}
	}
	r.wakes = wakes
	return r
}

// State returns the state HQ answered, or why there is none. Its facts may
// still be unread one by one: read each through its accessor below, which
// answers the fact or why it was not read, never an unread fact as none.
func (r MateRead) State() (MateState, error) {
	if err := r.Err(); err != nil {
		return MateState{}, err
	}
	return r.state, nil
}

// Err is why HQ gave no state, nil for a heard one; errors.As reaches the
// UnavailableError or RefusedError behind it.
func (r MateRead) Err() error {
	switch r.Kind {
	case MateHeard:
		return nil
	case MateUnreadable:
		if r.Cause == nil {
			return errors.New("the Mate's state was not read from HQ")
		}
		return fmt.Errorf("the Mate's state was not read from HQ: %w", r.Cause)
	}
	return fmt.Errorf("unknown Mate read kind %d", r.Kind)
}

// Standing is the sentence that reports a read HQ did not answer, "" for a
// heard one.
func (r MateRead) Standing() string {
	switch {
	case r.Kind == MateHeard:
		return ""
	case r.Cause == nil:
		return "The Mate's state was not read from HQ."
	}
	return fmt.Sprintf("The Mate's state was not read from HQ (%v).", r.Cause)
}

// FactError explains an unread fact to a caller that needs it before acting.
func (r MateRead) FactError(part string) error {
	if err := r.Err(); err != nil {
		return err
	}
	if err := r.state.FactError(part); err != nil {
		return err
	}
	return fmt.Errorf("the Mate's %s was not read", part)
}

// readOf is get of the heard state, or why HQ gave none.
func readOf[T any](r MateRead, get func(MateState) (T, error)) (T, error) {
	state, err := r.State()
	if err != nil {
		var zero T
		return zero, err
	}
	return get(state)
}

// The accessors below are MateState's of a heard read, or why HQ gave none.

func (r MateRead) App() (*string, error)         { return readOf(r, MateState.App) }
func (r MateRead) Repos() ([]MateRepo, error)    { return readOf(r, MateState.Repos) }
func (r MateRead) MergeLimited() (bool, error)   { return readOf(r, MateState.MergeLimited) }
func (r MateRead) NewWorkStart() (string, error) { return readOf(r, MateState.NewWorkStart) }
func (r MateRead) Problems() ([]Problem, error)  { return readOf(r, MateState.Problems) }

func (r MateRead) PreviewBuilds() ([]PreviewBuild, error) {
	return readOf(r, MateState.PreviewBuilds)
}

func (r MateRead) InventoryBranches() ([]InventoryBranch, error) {
	return readOf(r, MateState.InventoryBranches)
}

func (r MateRead) Repo(name string) (*MateRepo, error) {
	return readOf(r, func(s MateState) (*MateRepo, error) { return s.Repo(name) })
}

func (r MateRead) Changes(repo string) ([]MateChange, error) {
	return readOf(r, func(s MateState) ([]MateChange, error) { return s.Changes(repo) })
}

func (r MateRead) ChangeReadError(repo string) error {
	state, err := r.State()
	if err != nil {
		return err
	}
	return state.ChangeReadError(repo)
}

func (r MateRead) ChangeOn(repo, branch string) (*MateChange, error) {
	return readOf(r, func(s MateState) (*MateChange, error) { return s.ChangeOn(repo, branch) })
}

func (r MateRead) Change(number int) (*MateChange, error) {
	return readOf(r, func(s MateState) (*MateChange, error) { return s.Change(number) })
}

func (r MateRead) InventoryBranch(repo, branch string) (*InventoryBranch, error) {
	return readOf(r, func(s MateState) (*InventoryBranch, error) { return s.InventoryBranch(repo, branch) })
}

func (r MateRead) StartCandidates(repo string) ([]StartCandidate, error) {
	return readOf(r, func(s MateState) ([]StartCandidate, error) { return s.StartCandidates(repo) })
}

// Chief is the Chief the Mate answers to, nil while it has none.
func (r MateRead) Chief() (*Chief, error) {
	return readOf(r, MateState.Chief)
}

type unreadChange struct {
	repos  []string
	branch string
	number int
	err    error
}

func (c unreadChange) matchesRepo(repo string) bool {
	return repo == "" || len(c.repos) == 0 || slices.Contains(c.repos, repo)
}
