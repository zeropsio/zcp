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
	// wakes are the state file's wakes when HQ was asked (ReadMateAfter);
	// a patch keeps those of the read it patched (Delivered).
	wakes []MateWake
}

// Wakes are the wakes the state file stood with before HQ was asked, the
// latest last: each was delivered before HQ answered, so the read tells
// what its change is. Every read carries them; which were worked only the
// preview pass knows (docs/spec-mate.md §2.8e Sleep and wake).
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
// (MateStateSource.Named, its one maker), carrying the file's wakes
// (MateStateNamed.Wakes): every wake the read carries was delivered before HQ
// answered, so the read lists its change. ErrNoIdentity without a source.
func (id Identity) ReadMateAfter(names MateStateNamed, parts ...MatePart) MateRead {
	read := id.ReadMate(parts...)
	read.wakes = names.Wakes()
	return read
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
func (r MateRead) NewDraft() (string, error)     { return readOf(r, MateState.NewDraft) }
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

// Owner is the Zerops user id of the Mate's owner, read with the chief part.
func (r MateRead) Owner() (string, error) {
	return readOf(r, MateState.Owner)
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
