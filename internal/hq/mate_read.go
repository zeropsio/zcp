package hq

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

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
}

// HeardMateRead carries a state HQ answered.
func HeardMateRead(state MateState) MateRead {
	return MateRead{Kind: MateHeard, state: state}
}

// ReadMate asks HQ for the Mate's state now; ErrNoIdentity without a source.
func (id Identity) ReadMate() MateRead {
	if id.State == nil {
		return MateRead{Cause: ErrNoIdentity}
	}
	return id.State.Read()
}

func (c Client) ReadMate() MateRead { return c.id.ReadMate() }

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
	if err := r.state.unread[part]; err != nil {
		return fmt.Errorf("the Mate's %s was not read: %w", part, err)
	}
	return fmt.Errorf("the Mate's %s was not read", part)
}

// fact is nil when the read was heard and part decoded, else why not.
func (r MateRead) fact(part string) error {
	if r.Kind == MateHeard && r.state.unread[part] == nil {
		return nil
	}
	return r.FactError(part)
}

// App is the application HQ holds the Mate in, nil for none.
func (r MateRead) App() (*string, error) {
	if err := r.fact("appId"); err != nil {
		return nil, err
	}
	return r.state.AppID, nil
}

// Repos are the application's repositories in HQ.
func (r MateRead) Repos() ([]MateRepo, error) {
	if err := r.fact("repos"); err != nil {
		return nil, err
	}
	return r.state.Repos, nil
}

// Repo is the application's repository named name, nil for none.
func (r MateRead) Repo(name string) (*MateRepo, error) {
	repos, err := r.Repos()
	if err != nil {
		return nil, err
	}
	for i := range repos {
		if repos[i].Name == name {
			return &repos[i], nil
		}
	}
	return nil, nil //nolint:nilnil // absent is the third outcome of a read, distinct from unreadable
}

// Changes are the Mate's changes touching repo, every one for "", when every
// entry that could touch repo was read.
func (r MateRead) Changes(repo string) ([]MateChange, error) {
	if err := r.ChangeReadError(repo); err != nil {
		return nil, err
	}
	if repo == "" {
		return r.state.Changes, nil
	}
	var changes []MateChange
	for _, change := range r.state.Changes {
		if change.Touches(repo) {
			changes = append(changes, change)
		}
	}
	return changes, nil
}

// ChangeReadError names unread entries that could belong to repo.
func (r MateRead) ChangeReadError(repo string) error {
	if err := r.fact("changes"); err != nil {
		return err
	}
	var err error
	for _, entry := range r.state.unreadChanges {
		if entry.matchesRepo(repo) {
			err = errors.Join(err, entry.err)
		}
	}
	return err
}

// ChangeOn is MateState.ChangeOn of a heard read.
func (r MateRead) ChangeOn(repo, branch string) (*MateChange, error) {
	if err := r.fact("changes"); err != nil {
		return nil, err
	}
	return r.state.ChangeOn(repo, branch)
}

// Change is MateState.Change of a heard read.
func (r MateRead) Change(number int) (*MateChange, error) {
	if err := r.fact("changes"); err != nil {
		return nil, err
	}
	return r.state.Change(number)
}

// Chief is the Chief the Mate answers to, nil while it has none.
func (r MateRead) Chief() (*Chief, error) {
	if err := r.Err(); err != nil {
		return nil, err
	}
	return r.state.Chief, nil
}

func (r MateRead) MergeLimited() (bool, error) {
	if err := r.fact("mergeLimited"); err != nil {
		return false, err
	}
	return r.state.MergeLimited, nil
}

func (r MateRead) PreviewBuilds() ([]PreviewBuild, error) {
	if err := r.fact("previewBuilds"); err != nil {
		return nil, err
	}
	return r.state.PreviewBuilds, nil
}

func (r MateRead) Problems() ([]Problem, error) {
	if err := r.fact("problems"); err != nil {
		return nil, err
	}
	return r.state.Problems, nil
}

func (r MateRead) InventoryBranches() ([]InventoryBranch, error) {
	if err := r.fact("inventoryBranches"); err != nil {
		return nil, err
	}
	return r.state.InventoryBranches, nil
}

// InventoryBranch is HQ's answer for repo's branch, nil when it gave none.
func (r MateRead) InventoryBranch(repo, branch string) (*InventoryBranch, error) {
	branches, err := r.InventoryBranches()
	if err != nil {
		return nil, err
	}
	for i := range branches {
		if branches[i].Repo == repo && branches[i].Branch == branch {
			return &branches[i], nil
		}
	}
	return nil, nil //nolint:nilnil // absent is the third outcome of a read, distinct from unreadable
}

// StartCandidates are repo's open changes the owner can start from; an
// answer without the fact is an error, never none.
func (r MateRead) StartCandidates(repo string) ([]StartCandidate, error) {
	if err := r.fact("startCandidates"); err != nil {
		return nil, err
	}
	if r.state.StartCandidates == nil {
		return nil, errors.New("the Mate's startCandidates was not read: HQ sent none")
	}
	return r.state.StartCandidates[repo], nil
}

func (r MateRead) NewWorkStart() (string, error) {
	if err := r.fact("newWorkStart"); err != nil {
		return "", err
	}
	return r.state.NewWorkStart, nil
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

// ChangeOn is the latest decoded change on the branch that touches repo
// ("": whichever repositories it touches), nil when the list has none, or an
// error when an unread entry could be newer. A branch names one open change
// in the application, so the open one on a branch touches every repository of
// the branch's group that opened it.
func (s MateState) ChangeOn(repo, branch string) (*MateChange, error) {
	if err := s.unread["changes"]; err != nil {
		return nil, fmt.Errorf("the Mate's changes was not read: %w", err)
	}
	var newest *MateChange
	for i := range s.Changes {
		change := &s.Changes[i]
		if (repo == "" || change.Touches(repo)) && strings.TrimPrefix(change.Branch, "refs/heads/") == branch && (newest == nil || change.Number > newest.Number) {
			newest = change
		}
	}
	var err error
	for _, entry := range s.unreadChanges {
		if entry.matchesRepo(repo) && (entry.branch == "" || strings.TrimPrefix(entry.branch, "refs/heads/") == branch) &&
			(newest == nil || entry.number == 0 || entry.number >= newest.Number) {
			err = errors.Join(err, entry.err)
		}
	}
	if err != nil {
		return nil, err
	}
	return newest, nil
}

// Change is the decoded change number, nil when the list has none, or an
// error when an unread entry could be it: a number names one change in the
// application, whichever repositories it touches.
func (s MateState) Change(number int) (*MateChange, error) {
	if err := s.unread["changes"]; err != nil {
		return nil, fmt.Errorf("the Mate's changes was not read: %w", err)
	}
	var err error
	for _, entry := range s.unreadChanges {
		if entry.number == 0 || entry.number == number {
			err = errors.Join(err, entry.err)
		}
	}
	if err != nil {
		return nil, err
	}
	for i := range s.Changes {
		change := &s.Changes[i]
		if change.Number == number {
			return change, nil
		}
	}
	return nil, nil //nolint:nilnil // absent is the third outcome of a read, distinct from unreadable
}
