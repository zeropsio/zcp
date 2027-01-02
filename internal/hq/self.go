package hq

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/zeropsio/zcp/internal/topology"
)

// MateFacts are the Mate as HQ answers it, as plain values: its record, its
// birth, written by the client that set it up, and the application HQ holds
// it in with its changes there. A state built from them (NewMateState) holds
// every fact as read; a state HQ answered may hold some unread.
type MateFacts struct {
	Rev       int64  `json:"rev"`
	ProjectID string `json:"projectId"`
	// OwnerUserID is the Zerops user id of the Mate's owner, "" for none; HQ
	// sends it with the chief and startCandidates parts.
	OwnerUserID string `json:"ownerUserId"`
	Name        string `json:"name"`
	Face        string `json:"face"`
	// StandupRequestedBy is the person who asked for the stand-up, or nil.
	StandupRequestedBy *string `json:"standupRequestedBy"`
	// AppID is the application HQ holds the Mate in, nil for none.
	AppID *string `json:"appId"`
	// AppName is that application's name, nil while HQ names it nothing.
	AppName *string `json:"appName"`
	// Changes are, in each of that application's repositories, the Mate's
	// changes, newest first: every open one and up to ten settled ones.
	Changes []MateChange `json:"changes"`
	// InventoryBranches is HQ's answer for the repository and branch names the Mate reported.
	InventoryBranches []InventoryBranch `json:"inventoryBranches,omitempty"`
	// StartCandidates is keyed by repository name, newest acceptance first.
	StartCandidates map[string][]StartCandidate `json:"startCandidates"`
	NewWorkStart    string                      `json:"newWorkStart"`
	// NewDraft is whether HQ admits a new Draft of this Mate now:
	// NewDraftAdmitted, "mate_has_no_owner" or "too_many_open"; "" for a
	// Mate in no application.
	NewDraft string `json:"newDraft,omitempty"`
	// PreviewBuilds is the actionable list, oldest first, in HQ's answer.
	PreviewBuilds []PreviewBuild `json:"previewBuilds"`
	// Problems are HQ's unresolved application findings, independent of changes.
	// nil for a Mate in no application.
	Problems []Problem `json:"problems,omitempty"`
	// MergeLimited says the application HQ holds the Mate in limits who
	// merges, and with it who releases, to some of its people; who they are
	// HQ does not say, so the person the Mate works for may not be one of
	// them. false where nothing is limited.
	MergeLimited bool `json:"mergeLimited,omitempty"`
	// Production is how the application's production is run — ProductionZerops,
	// ProductionGit or ProductionOutside — "" while it has none; a kind a
	// later HQ adds is read as said, and zcp says nothing of what it does not
	// know. It is absent when there is none; Mates tells an application without one from a Mate in no
	// application.
	Production string `json:"production,omitempty"`
	// Stage is the application's Stage this Mate lives in: a Stage born with
	// its own Mate, whose project is the Mate's. nil for a Mate in a project
	// of its own.
	Stage *MateStage `json:"stage,omitempty"`
	// FrontDoor is the hostname of the application's front door, the part
	// people open, as HQ last read it from the recipe's main (mate-hq
	// spec/mate-link.md); "" while the recipe names none.
	FrontDoor string `json:"frontDoor,omitempty"`
	// Mates is how many Mates the application holds, this one included: at
	// least 1, and 0 for a Mate in no application.
	// The three word zcp's guidance and decide nothing.
	Mates int `json:"mates,omitempty"`
	// Repos are the application's repositories in HQ, by name, none for a Mate
	// in no application.
	Repos []MateRepo `json:"repos"`
	// Chief is the Chief this Mate answers to: itself if it is a registered
	// Chief, otherwise its owner's usable Chief; nil while it has none.
	Chief *Chief `json:"chief"`
}

// MateStage is the Stage a Mate lives in, as HQ holds it: its environment's
// name, the branch it deploys (Source, "main" or another branch) and its After
// merge rule (AfterMergeEveryPush, AfterMergeManual; a value a later HQ adds is
// read as said).
type MateStage struct {
	Name       string `json:"name"`
	Source     string `json:"source"`
	AfterMerge string `json:"afterMerge"`
}

const (
	// AfterMergeEveryPush: each move of the Stage's source deploys it.
	AfterMergeEveryPush = "every-push"
	// AfterMergeManual: nothing deploys by itself; a person's Update does.
	AfterMergeManual = "manual"
)

const (
	NewWorkAsk    = "ask"
	NewWorkNewest = "newest"
	NewWorkMain   = "main"
)

// StartCandidate is an open change's Accepted version that the owner can read.
type StartCandidate struct {
	Number          int     `json:"number"`
	Title           string  `json:"title"`
	AuthorUserID    *string `json:"authorUserId"`
	MateProjectID   string  `json:"mateProjectId"`
	AcceptedVersion int     `json:"acceptedVersion"`
	AcceptedHead    string  `json:"acceptedHead"`
	AcceptedAt      string  `json:"acceptedAt"`
	Own             bool    `json:"own"`
	MergesByItself  bool    `json:"mergesByItself"`
	// NewerThanAccepted is a candidate whose Draft has a handed-over
	// revision past its Accepted version: building on the version misses
	// that newer work.
	NewerThanAccepted bool `json:"newerThanAccepted,omitempty"`
	// Files are the paths the version changes, nil where HQ counted none;
	// FilesTruncated is a version that changes more than Files names.
	Files          []string `json:"files,omitempty"`
	FilesTruncated bool     `json:"filesTruncated,omitempty"`
}

// ReleaseOffer is the release a Mate may ask its person for
// (docs/spec-mate.md §2.11, release.offer): Head pins what waits, so an ask
// made at one head is known stale once HQ answers another, and Suggestion is
// the version HQ would release it as. zcp passes both on as HQ gave them.
type ReleaseOffer struct {
	Head       string `json:"head"`
	Suggestion string `json:"suggestion"`
}

// Chief is the project of the Chief a Mate answers to, one person's Chief
// registered in HQ; a Mate compares it with its own project
// (docs/spec-mate.md §3.11).
type Chief struct {
	ProjectID string `json:"projectId"`
}

type FirstWord string

const (
	FirstThere  FirstWord = "there"
	FirstComing FirstWord = "coming"
	FirstAsked  FirstWord = "asked"
	FirstUnborn FirstWord = "unborn"
	FirstDraft  FirstWord = "draft"
	FirstFree   FirstWord = "free"
)

// MateRepo is one of the application's repositories in HQ, with the origin
// connected to it, nil while none is.
type MateRepo struct {
	Name     string      `json:"name"`
	MainHead *string     `json:"mainHead"`
	Origin   *RepoOrigin `json:"origin"`
	First    *FirstWord  `json:"first,omitempty"`
	// FirstVersion is HQ's verdict. Nil means HQ's answer supplied no verdict.
	FirstVersion *bool `json:"firstVersion,omitempty"`
	// StageHead is the commit HQ names for the repository's main's preview
	// (docs/spec-mate.md §2.8e Main's preview); read it through Stage.
	StageHead StageHead `json:"stageHead,omitzero"`
	// Landing is HQ's word that the repository's main waits for a change to
	// land whole: its merge runs, or reached some of its repositories and not all. No
	// delivery moves it, so ask it of a read made for the question.
	Landing bool `json:"landing,omitempty"`
}

// Stage is the commit the repository's main's preview runs as HQ names it: its
// stageHead, or its main while the preview follows it; "" leaves a born main's
// preview as it runs (its Mate holds its stage and HQ pins no commit, or a
// change is still landing over several repositories).
func (r MateRepo) Stage() string {
	switch {
	case r.StageHead.Named && r.StageHead.Commit != nil:
		return *r.StageHead.Commit
	case !r.StageHead.Named && r.MainHead != nil:
		return *r.MainHead
	}
	return ""
}

// StageHead is HQ's `stageHead` of a repository: Named false where the answer
// carries none (the preview follows main), Commit nil where it carries null.
type StageHead struct {
	Named  bool
	Commit *string
}

// IsZero is an answer that carries none, which marshals to nothing.
func (h StageHead) IsZero() bool { return !h.Named }

// UnmarshalJSON reads a commit or null as named.
func (h *StageHead) UnmarshalJSON(raw []byte) error {
	h.Named, h.Commit = true, nil
	if string(raw) == "null" {
		return nil
	}
	var commit string
	if err := json.Unmarshal(raw, &commit); err != nil {
		return fmt.Errorf("stageHead: %w", err)
	}
	h.Commit = &commit
	return nil
}

// MarshalJSON writes the commit, or null.
func (h StageHead) MarshalJSON() ([]byte, error) { return json.Marshal(h.Commit) }

// RepoOrigin is the origin connected to a repository in HQ — the repository
// HQ follows or mirrors, never a checkout's `origin` remote, which is HQ: its
// https address as HQ stores it, which never carries a credential, and which
// way the person keeps the code.
type RepoOrigin struct {
	URL string `json:"url"`
	// Mode is OriginOnGitHub or OriginFollowed.
	Mode string `json:"mode"`
	// Main is how HQ's `main` stands on GitHub.
	Main string `json:"main,omitempty"`
}

// OriginMainStopped is Main while HQ's hold on the repository on GitHub is lost:
// it is archived or gone, or its GitHub app was removed, suspended, replaced
// or never finished being set up.
const OriginMainStopped = "stopped"

// Lost is whether HQ lost its hold on the origin on GitHub: URL is then the last
// address, which another repository may hold by now. How the repository stands
// with GitHub, and whether merging waits for it, only AppRepo.GitHub answers: a
// connection also stops while HQ still holds its address.
func (o *RepoOrigin) Lost() bool {
	return o != nil && o.Mode == OriginOnGitHub && o.Main == OriginMainStopped
}

// How an application's production is run: a Zerops project or a Git
// production, each of which HQ releases to, or outside Mate, where Mate
// releases nothing and cannot tell what a merge publishes.
const (
	ProductionZerops  = "zerops"
	ProductionGit     = "git"
	ProductionOutside = "outside"
)

// The ways a person keeps a repository's code: on GitHub, connected through
// the organisation's GitHub app, which HQ mirrors both ways and alone pushes
// to; or in Mate, GitHub only followed as a fetch-only upstream. Either way
// the checkout's origin is the repository in HQ.
const (
	OriginOnGitHub = "github"
	OriginFollowed = "follow"
)

// InventoryBranch is the newest change of this Mate on a reported branch.
// A branch with no such change reads InventoryBranchUnknown with a nil head.
type InventoryBranch struct {
	Repo   string  `json:"repo"`
	Branch string  `json:"branch"`
	State  string  `json:"state"`
	Head   *string `json:"head"`
}

// InventoryBranchUnknown means HQ has no change of the Mate on that reported branch.
const InventoryBranchUnknown = "unknown"

// SettledHead is the exact head HQ says merged or closed.
func (b *InventoryBranch) SettledHead() (string, bool) {
	if b == nil || (b.State != ChangeMerged && b.State != ChangeClosed) || b.Head == nil || !topology.IsCommitID(*b.Head) {
		return "", false
	}
	return *b.Head, true
}

// MateChange is one of the Mate's own changes, as it reads its outcome.
type MateChange struct {
	Number int `json:"number"`
	// Repos are the repositories the change touches, each once, in its merge
	// order (zeropsio/mate-hq:spec/protocol.md, Changes): a code change
	// starts in the repository it was opened in and touches another once an
	// opening there joins it; a recipe change touches the recipe repository
	// alone.
	Repos []ChangeRepo `json:"repos"`
	// Title is the change's title.
	Title string `json:"title"`
	// AuthorUserID is the person the change is for, nil for none.
	AuthorUserID *string `json:"authorUserId"`
	State        string  `json:"state"`
	// LandedWith is, on a change HQ closed because another change's landing
	// on `main` carried every commit of it, that change's number — any
	// Mate's: all of this one's work is on `main` through that squash, with
	// no MergedSha or LandedHead of its own. 0 on every other change.
	LandedWith int             `json:"landedWith,omitempty"`
	Holds      []ChangeHolding `json:"holds,omitempty"`
	// Branch is the branch the change is bound to, by its short name, the
	// same in every repository it touches: one its Mate named, or
	// `mate/<project id>/<number>` of the Mate that opened it.
	Branch string `json:"branch"`
	// Handed is a change a person handed this Mate from a Mate that is gone:
	// the Mate's own now, on the branch it was on.
	Handed bool `json:"handed,omitempty"`
	// DraftReason is why an open change waits on its Mate as HQ names it —
	// DraftPushedByPerson for a person's own push through HQ's Git that left
	// its head undescribed — "" for none.
	DraftReason string `json:"draftReason,omitempty"`
	// DraftBy is the person whose push DraftReason names.
	DraftBy  string          `json:"draftBy,omitempty"`
	Revision *ChangeRevision `json:"revision,omitempty"`
	Standing ChangeStanding  `json:"standing"`
	// AcceptedVersion is the latest Accepted version's number, 0 before
	// Accept.
	AcceptedVersion int `json:"acceptedVersion,omitempty"`
	// AcceptKept is a person's Accept that HQ keeps for the Mate's repair of what stopped it (a failed build, a clash
	// with main): the repair handed over lands under it.
	AcceptKept bool `json:"acceptKept,omitempty"`
	// AcceptWish is how far that Accept, or the one whose build is open, goes: AcceptAlone builds and leaves the merge
	// to a person, any other wish merges by itself once the build passes. "" while no Accept stands.
	AcceptWish string `json:"acceptWish,omitempty"`
	// PreviewBuild is HQ's latest build of the working heads on an open change.
	PreviewBuild *PreviewBuild `json:"previewBuild,omitempty"`
	// Previews is whether the open change's previews run (PreviewsRun) or are
	// stopped (PreviewsStop); "" on a settled change (docs/spec-mate.md §2.8e).
	Previews      string         `json:"previews,omitempty"`
	ChecksGivenUp *ChecksGivenUp `json:"checksGivenUp,omitempty"`
	// UpdatedAt is when HQ last changed its record of the change, RFC 3339.
	UpdatedAt string `json:"updatedAt,omitempty"`
	// Verdict is Core's refusal to land the change at its head, as Core last
	// judged it — a recipe change Core lands by itself:
	// recipe_changes_environments,
	// files_past_bound, or a git failure's kind; "" while Core refused
	// nothing.
	Verdict string `json:"verdict,omitempty"`
	// Unbuilt are, beside the verdict recipe_setup_not_on_main, the services
	// the change's tiers build with a setup main of their repository does not
	// declare yet.
	Unbuilt []RecipeBuild `json:"unbuilt,omitempty"`
	// Next is HQ's next move on the change, nil for none: for a recipe
	// change, whether Core still judges it, it waits for a setup, its Mate
	// repairs it, or a person merges it.
	Next *ChangeNext `json:"next"`
	// NewerThanAccepted, StartPlace and Combines are HQ's placement facts of
	// an own open change: a handed-over revision past the Accepted version,
	// where work needing this change can start (StartPlace*), and the open
	// changes its Mate declared it combines.
	NewerThanAccepted bool   `json:"newerThanAccepted,omitempty"`
	StartPlace        string `json:"startPlace,omitempty"`
	Combines          []int  `json:"combines,omitempty"`
	// Base is the change whose Accepted version an own open change declares it
	// starts on, nil for main: HQ keeps such a change in one code
	// repository, beside which it may bring its part of the recipe repository.
	Base *ChangeBase `json:"base,omitempty"`
	// Problems and RecipeValidation are HQ's findings for this head. zcp reports them without judging validity itself.
	Problems         []Problem         `json:"problems,omitempty"`
	RecipeValidation *RecipeValidation `json:"recipeValidation,omitempty"`
	// GitHubSends are HQ's newest send of this change per code repository and
	// GitHub repository (docs/spec-mate.md §5.12); absent for none.
	GitHubSends []GitHubSend `json:"githubSends,omitempty"`
}

// GitHubSend is one send of a change's commit to a branch of a GitHub
// repository, with the pull request HQ opened from it.
type GitHubSend struct {
	ID         string `json:"id"`
	Change     int    `json:"change"`
	Repo       string `json:"repo"`
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
	Head       string `json:"head"`
	// State is running, GitHubSendDone or failed.
	State       string                 `json:"state"`
	PullRequest *GitHubSendPullRequest `json:"pullRequest,omitempty"`
	Refused     *GitHubSendRefusal     `json:"refused,omitempty"`
	At          string                 `json:"at"`
}

// GitHubSendDone is a send whose pull request stands on GitHub.
const GitHubSendDone = "done"

// GitHubSendPullRequest is the pull request a send opened or kept on GitHub.
type GitHubSendPullRequest struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
}

// GitHubSendRefusal is why a failed send ended, as HQ names it.
type GitHubSendRefusal struct {
	Code   string `json:"code"`
	Reason string `json:"reason,omitempty"`
}

// AcceptAlone is the wish of an Accept that merges nothing by itself (MateChange.AcceptWish).
const AcceptAlone = "change"

// ProtectsAcceptance is whether a person's Accept rides on the change's Draft, its build open or the Accept kept for
// its repair: added work handed over ends that Accept, and the person accepts again.
func (c MateChange) ProtectsAcceptance() bool {
	return c.AcceptKept || c.Standing.Draft != nil && c.Standing.Draft.Kind == DraftAccepting
}

// ChangeBase is the Accepted version a change declares it starts on.
type ChangeBase struct {
	Number  int `json:"number"`
	Version int `json:"version"`
}

// ChangeRepo is what a change is in one repository it touches: its working
// head there (nil until its branch there holds one), the latest frozen
// accepted head there (nil before Accept or where that version does not
// hold the repository), and that repository's landing once it merged. On an
// open change it also carries how it merges into that repository's `main`
// as HQ last judged it, whether it is behind that `main`, and the accepted
// head's GitHub checks verdict (passing, pending, failing; "" while none are
// known; the person-shaped change carries it as its PullRequest's instead).
type ChangeRepo struct {
	Repo         string  `json:"repo"`
	Head         *string `json:"head"`
	AcceptedHead *string `json:"acceptedHead"`
	MergedSha    *string `json:"mergedSha"`
	LandedHead   *string `json:"landedHead"`
	// CorePush is HQ's latest own push on the change's branch in this
	// repository: nil where HQ never moved it.
	CorePush     *CorePush `json:"corePush,omitempty"`
	Mergeability string    `json:"mergeability,omitempty"`
	Behind       bool      `json:"behind,omitempty"`
	Checks       string    `json:"checks,omitempty"`
	PullRequest  *struct {
		Checks string `json:"checks,omitempty"`
	} `json:"pullRequest,omitempty"`
	// GitHubBranch is the change's branch on GitHub in this repository as HQ
	// published it — the Mate's branch or a name of HQ's own; "" before HQ
	// published one.
	GitHubBranch string `json:"githubBranch,omitempty"`
	// MirrorDivergedSince is since when that branch on GitHub holds a head
	// the change's accepted head lacks, "" while it does not.
	MirrorDivergedSince string `json:"mirrorDivergedSince,omitempty"`
}

// In is what c is in repo, and whether c touches it.
func (c MateChange) In(repo string) (ChangeRepo, bool) {
	for _, r := range c.Repos {
		if r.Repo == repo {
			return r, true
		}
	}
	return ChangeRepo{}, false
}

// Touches reports whether c touches repo.
func (c MateChange) Touches(repo string) bool {
	_, ok := c.In(repo)
	return ok
}

// Recipe reports whether c is a recipe change (RecipeChange).
func (c MateChange) Recipe() bool { return RecipeChange(c.Repos) }

// RecipeChange reports whether a change touching repos is a recipe change:
// one touching the recipe repository alone (zeropsio/mate-hq:spec/changes.md).
// A code Draft the recipe repository joined, carrying its new parts' tier
// entries, is none.
func RecipeChange(repos []ChangeRepo) bool {
	return len(repos) == 1 && repos[0].Repo == RecipeRepo
}

// RepoNames are the repositories c touches, in its merge order.
func (c MateChange) RepoNames() []string { return changeRepoNames(c.Repos) }

// LandedRepos are the repositories of repos whose landing HQ recorded
// (mergedSha), in merge order: every one of a merged change, and of an open
// or closed change those a Merge or an outside merge landed before it stopped
// (zeropsio/mate-hq:spec/changes.md, Merge).
func LandedRepos(repos []ChangeRepo) []string {
	var landed []string
	for _, r := range repos {
		if r.MergedSha != nil {
			landed = append(landed, r.Repo)
		}
	}
	return landed
}

func changeRepoNames(repos []ChangeRepo) []string {
	names := make([]string, 0, len(repos))
	for _, r := range repos {
		names = append(names, r.Repo)
	}
	return names
}

// Heads is each repository c's branch holds a head in, with that head: the
// change's code as the revision's heads name it.
func (c MateChange) Heads() map[string]string { return changeHeads(c.Repos) }

func changeHeads(repos []ChangeRepo) map[string]string {
	heads := make(map[string]string, len(repos))
	for _, r := range repos {
		if r.Head != nil && *r.Head != "" {
			heads[r.Repo] = *r.Head
		}
	}
	return heads
}

// RecipeBuild is a service a recipe change's tier builds (Host) from an
// application repository (Repo) with a setup (Setup).
type RecipeBuild struct {
	Host  string `json:"host"`
	Repo  string `json:"repo"`
	Setup string `json:"setup"`
}

// ChecksVerdict is one verdict over the GitHub checks verdicts of a change's
// repositories: failing where any fails, else pending where any is pending,
// else passing where any passes; "" while none is known.
func ChecksVerdict(verdicts ...string) string {
	for _, verdict := range []string{ChecksFailing, ChecksPending, ChecksPassing} {
		if slices.Contains(verdicts, verdict) {
			return verdict
		}
	}
	return ""
}

// The GitHub checks verdicts HQ names on an accepted head.
const (
	ChecksPassing = "passing"
	ChecksPending = "pending"
	ChecksFailing = "failing"
)

// HasHead reports whether c's branch holds a head in any repository.
func (c MateChange) HasHead() bool { return len(c.Heads()) > 0 }

// What HQ wants of an open change's previews: running while its current
// revision is its latest Accepted version's, stopped otherwise.
const (
	PreviewsRun  = "run"
	PreviewsStop = "stop"
)

// ChecksGivenUp is HQ's reason for handing off the accepted head's checks.
type ChecksGivenUp struct {
	Reason string `json:"reason"`
}

// CarriedBy is the number of the change whose landing put all of c's work on
// `main` while c closed with no squash of its own (LandedWith); 0 for a
// change merged itself, still open, or closed with its work not on `main`.
func (c MateChange) CarriedBy() int {
	if c.State != ChangeClosed {
		return 0
	}
	return c.LandedWith
}

// OnMain reports whether all of c's work is on `main`: merged, or carried
// there by another change's landing (CarriedBy).
func (c MateChange) OnMain() bool {
	return c.State == ChangeMerged || c.CarriedBy() > 0
}

// Settled reports whether HQ decided the change through Merge or Drop.
func (c MateChange) Settled() bool {
	return c.State == ChangeMerged || c.State == ChangeClosed
}

// Problem is HQ's actionable finding, as given by the owning boundary.
// Location and diagnostic fields contain only HQ's proven, safe evidence.
type Problem struct {
	Code     string           `json:"code"`
	What     string           `json:"what"`
	Where    ProblemWhere     `json:"where"`
	Rule     ProblemRule      `json:"rule"`
	Next     ProblemNext      `json:"next"`
	Evidence *ProblemEvidence `json:"evidence,omitempty"`
}

// ProblemWhere names the locations HQ has proved for a finding.
type ProblemWhere struct {
	AppID       string `json:"appId"`
	ProjectID   string `json:"projectId,omitempty"`
	Environment string `json:"environment,omitempty"`
	Service     string `json:"service,omitempty"`
	Tier        string `json:"tier,omitempty"`
	File        string `json:"file,omitempty"`
	Repo        string `json:"repo,omitempty"`
	Change      int    `json:"change,omitempty"`
	Head        string `json:"head,omitempty"`
	ReleaseTag  string `json:"releaseTag,omitempty"`
	OperationID string `json:"operationId,omitempty"`
}

// ProblemRule identifies the authority and rule HQ reports.
type ProblemRule struct {
	Source       string `json:"source"`
	Code         string `json:"code,omitempty"`
	SchemaURL    string `json:"schemaUrl,omitempty"`
	SchemaDigest string `json:"schemaDigest,omitempty"`
	SchemaPath   string `json:"schemaPath,omitempty"`
	InstancePath string `json:"instancePath,omitempty"`
}

// ProblemNext is the actor and recovery action HQ names.
type ProblemNext struct {
	Actor  string `json:"actor"`
	Action string `json:"action"`
	Target string `json:"target,omitempty"`
}

type ProblemEvidence struct {
	ProcessID    string           `json:"processId,omitempty"`
	AppVersionID string           `json:"appVersionId,omitempty"`
	LogURL       string           `json:"logUrl,omitempty"`
	Settings     []ProblemSetting `json:"settings,omitempty"`
}

type ProblemSetting struct {
	Service string          `json:"service"`
	Field   string          `json:"field"`
	To      json.RawMessage `json:"to"`
}

// The states of HQ's published-schema result (RecipeValidation.State).
const (
	RecipeValidationValid       = "valid"
	RecipeValidationInvalid     = "invalid"
	RecipeValidationUnavailable = "unavailable"
)

// RecipeValidation is HQ's published-schema result for one exact group head.
type RecipeValidation struct {
	Head         string    `json:"head"`
	State        string    `json:"state"`
	SchemaURL    string    `json:"schemaUrl,omitempty"`
	SchemaDigest string    `json:"schemaDigest,omitempty"`
	Problems     []Problem `json:"problems"`
}

// CorePush is HQ's own push on a change's branch (protocol.md, "A stacked
// change after a squash"). A squash keeps content, not ancestry: right after
// HQ squashes a change onto `main`, it brings `main` into each open change
// built on that change's branch by one merge commit of its own on the branch
// (authored `Core <core@hq.invalid>`), a fast-forward from the head the
// branch was at. The Mate's checkout still holds that head, so its next push
// is refused as non-fast-forward until it fetches and fast-forwards. HQ's
// push keeps a described change described.
type CorePush struct {
	// At is when HQ pushed, RFC 3339.
	At string `json:"at"`
	// From is the head HQ moved the branch from.
	From string `json:"from"`
	// Head is HQ's merge commit, the branch's head once moved.
	Head string `json:"head"`
	// Landed is the number of the squashed change it brought in.
	Landed int `json:"landed"`
	// Squash is that change's squash on `main`.
	Squash string `json:"squash"`
}

// CorePushAtHead reports whether HQ's own push is the change's head in r
// still: its branch there is at HQ's merge commit, nothing pushed on it
// since.
func (r ChangeRepo) CorePushAtHead() bool {
	return r.CorePush != nil && r.CorePush.Head != "" && r.Head != nil && *r.Head == r.CorePush.Head
}

// The ways HQ judges a change merges into `main` (hqChanges.ts
// MergeabilityKind) that zcp tells the agent about.
const (
	MergeClean    = "clean"
	MergeConflict = "conflict"
	// MergeUnrelated is a head that shares no commit with a main that
	// holds files: HQ never merges it (mate-hq internal/box/server, judge).
	MergeUnrelated = "unrelated"
)
