package hq

import (
	"errors"
	"fmt"
	"strings"
)

// MateState is the Mate as HQ answered one read of it. Its facts are read
// one by one through its accessors, each answering the fact or why it was
// not read; an unread fact never reads as none.
type MateState struct {
	facts         MateFacts
	asked         map[MatePart]bool
	unread        map[string]error
	unreadChanges []unreadChange
}

// NewMateState is a state whose every fact was read, as facts gives them.
func NewMateState(facts MateFacts) MateState {
	return MateState{facts: facts, asked: mateParts(everyMatePart())}
}

// ProjectID is the Mate's project; a heard state always carries it.
func (s MateState) ProjectID() string { return s.facts.ProjectID }

// Chief is the Chief the Mate answers to, nil while it has none.
func (s MateState) Chief() (*Chief, error) {
	if err := s.FactError("chief"); err != nil {
		return nil, err
	}
	return s.facts.Chief, nil
}

// Owner is the Zerops user id of the Mate's owner, "" for none; read with the chief part.
func (s MateState) Owner() (string, error) { return factOf(s, "ownerUserId", s.facts.OwnerUserID) }

func matePartOfFact(fact string) (MatePart, bool) {
	switch fact {
	case "appName", "mergeLimited", "production", "stage", "frontDoor", "mates":
		return MatePartApp, true
	case "repos":
		return MatePartRepos, true
	case "changes":
		return MatePartChanges, true
	case "previewBuilds":
		return MatePartPreviewBuilds, true
	case "inventoryBranches":
		return MatePartInventoryBranches, true
	case "problems":
		return MatePartProblems, true
	case "chief", "ownerUserId":
		return MatePartChief, true
	case "startCandidates", "newWorkStart", "newDraft":
		return MatePartStartCandidates, true
	default:
		return "", false
	}
}

func (s MateState) partError(part MatePart) error {
	if !s.asked[part] {
		return fmt.Errorf("the Mate's %s was not read: the read did not ask %s", part, part)
	}
	return nil
}

// FactError is why part was not read, nil when it was.
func (s MateState) FactError(part string) error {
	if matePart, ok := matePartOfFact(part); ok {
		if err := s.partError(matePart); err != nil {
			return err
		}
	}
	if err := s.unread[part]; err != nil {
		return fmt.Errorf("the Mate's %s was not read: %w", part, err)
	}
	return nil
}

// factOf is value when part was read, else why not.
func factOf[T any](s MateState, part string, value T) (T, error) {
	if err := s.FactError(part); err != nil {
		var zero T
		return zero, err
	}
	return value, nil
}

// App is the application HQ holds the Mate in, nil for none.
func (s MateState) App() (*string, error) { return factOf(s, "appId", s.facts.AppID) }

// AppName is that application's name, nil while HQ names it nothing.
func (s MateState) AppName() (*string, error) { return factOf(s, "appName", s.facts.AppName) }

func (s MateState) Name() (string, error) { return factOf(s, "name", s.facts.Name) }

// OwnName is the Mate's name without its application's, which Name has in
// front ("<application> - <Mate>"). Outside an application it is Name.
func (s MateState) OwnName() (string, error) {
	name, err := s.Name()
	if err != nil {
		return "", err
	}
	app, err := s.AppName()
	if err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if app != nil {
		name = strings.TrimPrefix(name, *app+" - ")
	}
	return name, nil
}

func (s MateState) Face() (string, error) { return factOf(s, "face", s.facts.Face) }

// StandupRequestedBy is the person who asked for the stand-up, or nil.
func (s MateState) StandupRequestedBy() (*string, error) {
	return factOf(s, "standupRequestedBy", s.facts.StandupRequestedBy)
}

// Repos are the application's repositories in HQ.
func (s MateState) Repos() ([]MateRepo, error) { return factOf(s, "repos", s.facts.Repos) }

// Repo is the application's repository named name, nil for none.
func (s MateState) Repo(name string) (*MateRepo, error) {
	repos, err := s.Repos()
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
func (s MateState) Changes(repo string) ([]MateChange, error) {
	if err := s.ChangeReadError(repo); err != nil {
		return nil, err
	}
	if repo == "" {
		return s.facts.Changes, nil
	}
	var changes []MateChange
	for _, change := range s.facts.Changes {
		if change.Touches(repo) {
			changes = append(changes, change)
		}
	}
	return changes, nil
}

// ChangesRead are every change that decoded, with why any other entry was
// not read: a list shown beside what it lacks, never one that says a change
// is absent. Nil and the error when the list itself was not read.
func (s MateState) ChangesRead() ([]MateChange, error) {
	if err := s.FactError("changes"); err != nil {
		return nil, err
	}
	return s.facts.Changes, s.ChangeReadError("")
}

// ChangeReadError names unread entries that could belong to repo.
func (s MateState) ChangeReadError(repo string) error {
	if err := s.FactError("changes"); err != nil {
		return err
	}
	var err error
	for _, entry := range s.unreadChanges {
		if entry.matchesRepo(repo) {
			err = errors.Join(err, entry.err)
		}
	}
	return err
}

// ChangeOn is the latest decoded change on the branch that touches repo
// ("": whichever repositories it touches), nil when the list has none, or an
// error when an unread entry could be newer. A branch names one open change
// in the application, so the open one on a branch touches every repository of
// the branch's group that opened it.
func (s MateState) ChangeOn(repo, branch string) (*MateChange, error) {
	if err := s.FactError("changes"); err != nil {
		return nil, err
	}
	var newest *MateChange
	for i := range s.facts.Changes {
		change := &s.facts.Changes[i]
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
	if err := s.FactError("changes"); err != nil {
		return nil, err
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
	for i := range s.facts.Changes {
		change := &s.facts.Changes[i]
		if change.Number == number {
			return change, nil
		}
	}
	return nil, nil //nolint:nilnil // absent is the third outcome of a read, distinct from unreadable
}

func (s MateState) InventoryBranches() ([]InventoryBranch, error) {
	return factOf(s, "inventoryBranches", s.facts.InventoryBranches)
}

// InventoryBranch is HQ's answer for repo's branch, nil when it gave none.
func (s MateState) InventoryBranch(repo, branch string) (*InventoryBranch, error) {
	branches, err := s.InventoryBranches()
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
func (s MateState) StartCandidates(repo string) ([]StartCandidate, error) {
	candidates, err := factOf(s, "startCandidates", s.facts.StartCandidates)
	if err != nil {
		return nil, err
	}
	if candidates == nil {
		return nil, errors.New("the Mate's startCandidates was not read: HQ sent none")
	}
	return candidates[repo], nil
}

func (s MateState) NewWorkStart() (string, error) {
	return factOf(s, "newWorkStart", s.facts.NewWorkStart)
}

// NewDraft is HQ's admission of a new Draft (MateFacts.NewDraft); "" for
// a Mate in no application.
func (s MateState) NewDraft() (string, error) {
	return factOf(s, "newDraft", s.facts.NewDraft)
}

// PreviewBuilds is the actionable list, oldest first.
func (s MateState) PreviewBuilds() ([]PreviewBuild, error) {
	return factOf(s, "previewBuilds", s.facts.PreviewBuilds)
}

// Problems are HQ's unresolved application findings, nil for a Mate
// in no application.
func (s MateState) Problems() ([]Problem, error) { return factOf(s, "problems", s.facts.Problems) }

func (s MateState) MergeLimited() (bool, error) {
	return factOf(s, "mergeLimited", s.facts.MergeLimited)
}

// Production is how the application's production is run, "" while it has none.
func (s MateState) Production() (string, error) {
	return factOf(s, "production", s.facts.Production)
}

// OwnStage is the application's Stage this Mate lives in, nil for a Mate in
// a project of its own.
func (s MateState) OwnStage() (*MateStage, error) { return factOf(s, "stage", s.facts.Stage) }

// FrontDoor is the hostname HQ read as the application's front door, "" for
// none; HQ owns reading front-door.yaml, so zcp never reads the file itself.
func (s MateState) FrontDoor() (string, error) { return factOf(s, "frontDoor", s.facts.FrontDoor) }

// Mates is how many Mates the application holds, 0 for a Mate in none.
func (s MateState) Mates() (int, error) { return factOf(s, "mates", s.facts.Mates) }
