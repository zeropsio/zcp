package hq

import (
	"errors"
	"fmt"
	"strings"
)

// MateReadKind is how far the Mate got in reading its state.
type MateReadKind uint8

const (
	MateAbsent MateReadKind = iota
	MateUnheard
	MateHeard
	MateUnreadable
)

// MateRead preserves the state last heard and the standing of that read.
type MateRead struct {
	Kind    MateReadKind
	Cause   error
	Link    string
	Reason  string
	HeardAt string

	state MateState
}

// HeardMateRead carries a state received from HQ.
func HeardMateRead(state MateState, link string) MateRead {
	return MateRead{Kind: MateHeard, Link: link, state: state}
}

func (id Identity) ReadMate() MateRead {
	if id.State == nil {
		return MateRead{}
	}
	return id.State.Read()
}

func (c Client) ReadMate() MateRead { return c.id.ReadMate() }

// Heard returns the state even when the link is down. Check each fact's
// presence before using it as evidence of absence.
func (r MateRead) Heard() (MateState, bool) { return r.state, r.Kind == MateHeard }

// Current reports whether the last heard state stands on a live link.
func (r MateRead) Current() bool { return r.Kind == MateHeard && r.Link == MateLinkLinked }

func (r MateRead) Err() error {
	switch r.Kind {
	case MateHeard:
		return nil
	case MateUnheard:
		if r.Reason != "" {
			return fmt.Errorf("%w: %s", ErrMateStateUnheard, r.Reason)
		}
		return ErrMateStateUnheard
	case MateUnreadable:
		return fmt.Errorf("the Mate's state is unreadable: %w", r.Cause)
	case MateAbsent:
		return ErrMateStateAbsent
	}
	return fmt.Errorf("unknown Mate read kind %d", r.Kind)
}

// Standing reports a read failure or how long the last heard state has stood.
func (r MateRead) Standing() string {
	if err := r.Err(); err != nil {
		return fmt.Sprintf("The Mate's state was not read (%v).", err)
	}
	if r.Current() {
		return ""
	}
	line := "The Mate's link to HQ is not up"
	if r.Reason != "" {
		line += " (" + r.Reason + ")"
	}
	line += ". This is its last heard state"
	if r.HeardAt != "" {
		line += " from " + r.HeardAt
	}
	return line + "."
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
// requested repository's entries were unread. An empty repo selects them all.
func (r MateRead) Changes(repo string) (changes []MateChange, complete bool) {
	if repo == "" {
		return r.state.Changes, r.known("changes") && len(r.state.unreadChanges) == 0
	}
	for _, change := range r.state.Changes {
		if change.Repo == repo {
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

func (r MateRead) Change(repo string, number int) (*MateChange, bool) {
	if !r.known("changes") {
		return nil, false
	}
	return r.state.Change(repo, number)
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
	repo, branch string
	number       int
	err          error
}

func (c unreadChange) matchesRepo(repo string) bool {
	return repo == "" || c.repo == "" || c.repo == repo
}

// ChangeOn is the latest decoded change on the branch, when the read can
// establish which change is newest. A known nil means the list has no match.
func (s MateState) ChangeOn(repo, branch string) (*MateChange, bool) {
	if s.unread["changes"] != nil {
		return nil, false
	}
	var newest *MateChange
	for i := range s.Changes {
		change := &s.Changes[i]
		if change.Repo == repo && strings.TrimPrefix(change.Branch, "refs/heads/") == branch && (newest == nil || change.Number > newest.Number) {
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

func (s MateState) Change(repo string, number int) (*MateChange, bool) {
	if s.unread["changes"] != nil {
		return nil, false
	}
	for _, entry := range s.unreadChanges {
		if entry.matchesRepo(repo) && (entry.number == 0 || entry.number == number) {
			return nil, false
		}
	}
	for i := range s.Changes {
		change := &s.Changes[i]
		if change.Repo == repo && change.Number == number {
			return change, true
		}
	}
	return nil, true
}
