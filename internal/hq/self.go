package hq

import "github.com/zeropsio/zcp/internal/topology"

// MateState is the Mate as HQ last sent it: its record, its
// birth, written by the client that set it up, and the application HQ holds
// it in with its changes there.
type MateState struct {
	Rev       int64  `json:"rev"`
	ProjectID string `json:"projectId"`
	Name      string `json:"name"`
	Face      string `json:"face"`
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
	// PreviewBuilds is the actionable list, oldest first, in the last link state.
	PreviewBuilds []PreviewBuild `json:"previewBuilds"`
	// Problems are HQ's unresolved application findings, independent of changes.
	// nil from an HQ that does not send findings.
	Problems []Problem `json:"problems,omitempty"`
	// MergeLimited says the application HQ holds the Mate in limits who
	// merges, and with it who releases, to some of its people; who they are
	// HQ does not say, so the person the Mate works for may not be one of
	// them. false where nothing is limited, and from an older HQ.
	MergeLimited bool `json:"mergeLimited,omitempty"`
	// Production is how the application's production is run — ProductionZerops,
	// ProductionGit or ProductionOutside — "" while it has none; a kind a
	// later HQ adds is read as said, and zcp says nothing of what it does not
	// know. HasStage says the application has a Stage. Each is absent when
	// there is none, so absence alone does not tell an application without
	// one from an older HQ: Mates does.
	Production string `json:"production,omitempty"`
	HasStage   bool   `json:"hasStage,omitempty"`
	// Mates is how many Mates the application holds, this one included: at
	// least 1, always, from an HQ that sends these facts, 0 from an older one.
	// The three word zcp's guidance and decide nothing.
	Mates int `json:"mates,omitempty"`
	// Repos are the application's repositories in HQ, by name. nil from an HQ
	// older than repositories in the Mate's state.
	Repos []MateRepo `json:"repos"`
	// Chief is the Chief this Mate answers to: itself if it is a registered
	// Chief, otherwise its owner's usable Chief; nil while it has none.
	Chief *Chief `json:"chief"`

	unread        map[string]error
	unreadChanges []unreadChange
}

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

// MateRepo is one of the application's repositories in HQ, with the origin
// connected to it, nil while none is.
type MateRepo struct {
	Name     string      `json:"name"`
	MainHead *string     `json:"mainHead"`
	Origin   *RepoOrigin `json:"origin"`
	// FirstVersion is HQ's verdict. Nil means the link has supplied no verdict.
	FirstVersion *bool `json:"firstVersion,omitempty"`
}

// LastPassedBuild holds the Finish results of the open change's last pass,
// retained across subsequent attempts and pushes.
type LastPassedBuild struct {
	BuildID string             `json:"buildId"`
	Head    string             `json:"head"`
	Main    string             `json:"main"`
	Parts   []PreviewBuildPart `json:"parts"`
}

// RepoOrigin is the origin connected to a repository in HQ — the repository
// HQ follows or mirrors, never a checkout's `origin` remote, which is HQ: its
// https address as HQ stores it, which never carries a credential, and which
// way the person keeps the code.
type RepoOrigin struct {
	URL string `json:"url"`
	// Mode is OriginOnGitHub or OriginFollowed; "" from an HQ older than it.
	Mode string `json:"mode,omitempty"`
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
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	// Title is the change's title; nil from an HQ older than titles in the
	// Mate's state.
	Title      *string `json:"title"`
	State      string  `json:"state"`
	Head       *string `json:"head"`
	MergedSha  *string `json:"mergedSha"`
	LandedHead *string `json:"landedHead"`
	// LandedWith is, on a change HQ closed because another change's landing
	// on `main` carried every commit of it, that change's number in the same
	// repository — any Mate's: all of this one's work is on `main` through
	// that squash, with no MergedSha or LandedHead of its own. 0 on every
	// other change, and from an HQ older than it.
	LandedWith int             `json:"landedWith,omitempty"`
	Holds      []ChangeHolding `json:"holds,omitempty"`
	// Branch is the branch the change is bound to, by its short name: one
	// its Mate named, or `mate/<project id>/<number>` of the Mate that opened
	// it.
	Branch string `json:"branch"`
	// Handed is a change a person handed this Mate from a Mate that is gone:
	// the Mate's own now, on the branch it was on.
	Handed   bool            `json:"handed,omitempty"`
	Revision *ChangeRevision `json:"revision,omitempty"`
	Standing ChangeStanding  `json:"standing"`
	// Mergeability is how the change merges into `main` as HQ last judged it
	// (clean, conflict, empty, already_merged, unrelated, unknown); "" from
	// an HQ older than it.
	Mergeability string `json:"mergeability,omitempty"`
	// Checks is the accepted head's GitHub checks verdict (passing, pending, failing);
	// "" while none are known or from an HQ older than it.
	Checks string `json:"checks,omitempty"`
	// AcceptedHead is the latest frozen accepted head, or nil before Accept.
	AcceptedHead    *string `json:"acceptedHead"`
	AcceptedVersion int     `json:"acceptedVersion,omitempty"`
	// PreviewBuild is HQ's latest build of the working head on an open change.
	PreviewBuild  *PreviewBuild    `json:"previewBuild,omitempty"`
	LastPassed    *LastPassedBuild `json:"lastPassed,omitempty"`
	ChecksGivenUp *ChecksGivenUp   `json:"checksGivenUp,omitempty"`
	// UpdatedAt is when HQ last changed its record of the change, RFC 3339;
	// "" from an HQ older than it.
	UpdatedAt string `json:"updatedAt,omitempty"`
	// Verdict is Core's refusal to land the change at its head, as Core last
	// judged it — a recipe change Core lands by itself: head_moved (a push
	// arrived while it judged), recipe_changes_environments,
	// files_past_bound, or a git failure's kind; "" while Core refused
	// nothing, and from an HQ that names none.
	Verdict string `json:"verdict,omitempty"`
	// CorePush is HQ's latest own push on the change's branch: nil on a
	// change whose branch HQ never moved, and from an HQ older than it.
	CorePush *CorePush `json:"corePush,omitempty"`
	// Problems and RecipeValidation are HQ's findings for this head, absent
	// from an older HQ. zcp reports them without judging validity itself.
	Problems         []Problem         `json:"problems,omitempty"`
	RecipeValidation *RecipeValidation `json:"recipeValidation,omitempty"`
}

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

// ProblemEvidence holds HQ's safe handles for inspecting the original operation.
type ProblemEvidence struct {
	ProcessID    string `json:"processId,omitempty"`
	AppVersionID string `json:"appVersionId,omitempty"`
	LogURL       string `json:"logUrl,omitempty"`
}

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

// CorePushAtHead reports whether HQ's own push is the change's head still:
// its branch is at HQ's merge commit, nothing pushed on it since.
func (c MateChange) CorePushAtHead() bool {
	return c.CorePush != nil && c.CorePush.Head != "" && c.Head != nil && *c.Head == c.CorePush.Head
}

// The ways HQ judges a change merges into `main` (hqChanges.ts
// MergeabilityKind) that zcp tells the agent about.
const (
	MergeClean    = "clean"
	MergeConflict = "conflict"
)
