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

// Heard returns the state HQ answered. Check each fact's presence before
// using it as evidence of absence.
func (r MateRead) Heard() (MateState, bool) { return r.state, r.Kind == MateHeard }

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

func (r MateRead) known(part string) bool { return r.Kind == MateHeard && r.state.unread[part] == nil }

func (r MateRead) App() (*string, bool) { return r.state.AppID, r.known("appId") }

func (r MateRead) Repos() ([]MateRepo, bool) { return r.state.Repos, r.known("repos") }

func (r MateRead) Repo(name string) (*MateRepo, bool) {
	repos, known := r.Repos()
	for i := range repos {
		if repos[i].Name == name {
			return &repos[i], known
		}
	}
	return nil, known
}

// Changes returns the entries that decoded, including when some of the
// requested repository's entries were unread: those touching repo, every
// one for "".
func (r MateRead) Changes(repo string) (changes []MateChange, complete bool) {
	if repo == "" {
		return r.state.Changes, r.known("changes") && len(r.state.unreadChanges) == 0
	}
	for _, change := range r.state.Changes {
		if change.Touches(repo) {
			changes = append(changes, change)
		}
	}
	return changes, r.ChangeReadError(repo) == nil
}

// ChangeReadError names unread entries that could belong to repo.
func (r MateRead) ChangeReadError(repo string) error {
	if !r.known("changes") {
		return r.FactError("changes")
	}
	var err error
	for _, entry := range r.state.unreadChanges {
		if entry.matchesRepo(repo) {
			err = errors.Join(err, entry.err)
		}
	}
	return err
}

func (r MateRead) ChangeOn(repo, branch string) (*MateChange, bool) {
	if !r.known("changes") {
		return nil, false
	}
	return r.state.ChangeOn(repo, branch)
}

func (r MateRead) Change(number int) (*MateChange, bool) {
	if !r.known("changes") {
		return nil, false
	}
	return r.state.Change(number)
}

func (r MateRead) Chief() (*Chief, bool) { return r.state.Chief, r.Kind == MateHeard }

func (r MateRead) MergeLimited() (bool, bool) { return r.state.MergeLimited, r.known("mergeLimited") }

func (r MateRead) PreviewBuilds() ([]PreviewBuild, bool) {
	return r.state.PreviewBuilds, r.known("previewBuilds")
}

func (r MateRead) Problems() ([]Problem, bool) { return r.state.Problems, r.known("problems") }

func (r MateRead) InventoryBranches() ([]InventoryBranch, bool) {
	return r.state.InventoryBranches, r.known("inventoryBranches")
}

func (r MateRead) InventoryBranch(repo, branch string) (*InventoryBranch, bool) {
	branches, known := r.InventoryBranches()
	for i := range branches {
		if branches[i].Repo == repo && branches[i].Branch == branch {
			return &branches[i], known
		}
	}
	return nil, known
}

func (r MateRead) StartCandidates(repo string) ([]StartCandidate, bool) {
	return r.state.StartCandidates[repo], r.known("startCandidates") && r.state.StartCandidates != nil
}

func (r MateRead) NewWorkStart() (string, bool) {
	return r.state.NewWorkStart, r.known("newWorkStart")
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
// ("": whichever repositories it touches), when the read can establish
// which change is newest. A known nil means the list has no match. A branch
// names one open change in the application, so the open one on a branch
// touches every repository of the branch's group that opened it.
func (s MateState) ChangeOn(repo, branch string) (*MateChange, bool) {
	if s.unread["changes"] != nil {
		return nil, false
	}
	var newest *MateChange
	for i := range s.Changes {
		change := &s.Changes[i]
		if (repo == "" || change.Touches(repo)) && strings.TrimPrefix(change.Branch, "refs/heads/") == branch && (newest == nil || change.Number > newest.Number) {
			newest = change
		}
	}
	for _, entry := range s.unreadChanges {
		if entry.matchesRepo(repo) && (entry.branch == "" || strings.TrimPrefix(entry.branch, "refs/heads/") == branch) &&
			(newest == nil || entry.number == 0 || entry.number >= newest.Number) {
			return nil, false
		}
	}
	return newest, true
}

// Change is the decoded change number: a number names one change in the
// application, whichever repositories it touches.
func (s MateState) Change(number int) (*MateChange, bool) {
	if s.unread["changes"] != nil {
		return nil, false
	}
	for _, entry := range s.unreadChanges {
		if entry.number == 0 || entry.number == number {
			return nil, false
		}
	}
	for i := range s.Changes {
		change := &s.Changes[i]
		if change.Number == number {
			return change, true
		}
	}
	return nil, true
}
