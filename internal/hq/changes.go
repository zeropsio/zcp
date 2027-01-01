package hq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zeropsio/zcp/internal/topology"
)

// A change is HQ's record of the Mate's work toward `main` in its
// application, bound to a branch — one of the agent's own, or `mate/<project
// id>/<number>` when none is named — and touching each repository an opening
// on that branch joined it to, the branch the same in each. HQ keeps an open
// change per branch, beside the Mate's default change, at most five off task
// in the application. A Mate pushes any branch but `main`, a tag, or another
// Mate's open change's, so a branch may be pushed before or after its change
// is opened.

// Doer sends one HTTP request.
type Doer interface {
	Do(req *http.Request) (*http.Response, error)
}

// Client speaks HQ's Mate API as the project whose key it was opened with:
// `Authorization: Project <key>` on every call, always within the application
// HQ holds the Mate in.
type Client struct {
	call hqClient
	id   Identity
}

// Open is a client of the HQ id names, presenting id's key; ErrNoIdentity
// when id lacks the key, the project or HQ's origin.
func Open(doer Doer, id Identity) (Client, error) {
	if err := id.check(); err != nil {
		return Client{}, err
	}
	if client, ok := doer.(*http.Client); ok {
		doer = isolatedClient(client)
	}
	return Client{call: hqClient{http: doer, address: id.Origin}, id: id}, nil
}

// Redirects could carry the wire number and key to another origin.
// A custom Doer owns its redirect policy.
func isolatedClient(client *http.Client) *http.Client {
	isolated := *client
	isolated.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &isolated
}

// Once is this client sending each call once: a 503 is UnavailableError at
// once rather than waited out, for a caller that handles an unavailable answer.
func (c Client) Once() Client {
	c.call.once = true
	return c
}

// Bounded is this client ending each try of a call that has no connection
// within connect, TLS included, or no answer within answer, as an
// UnavailableError carrying a NoAnswerError — for a caller that fails fast
// rather than leave a call to the Doer's own, longer, timeouts. The connect
// bound reads the connection from net/http's trace.
func (c Client) Bounded(connect, answer time.Duration) Client {
	c.call.connect, c.call.answer = connect, answer
	return c
}

// Repo is a repository HQ keeps for an application, served at
// `/git/<orgId>/<appId>/<name>.git`.
type Repo struct {
	AppID string `json:"appId"`
	Name  string `json:"name"`
}

// EnsureRepo is the repository name in the Mate's application, made if new:
// its `main` then begins with HQ's commit of an empty tree.
func (c Client) EnsureRepo(ctx context.Context, name string) (Repo, error) {
	var repo Repo
	err := c.call.json(ctx, http.MethodPost, "/api/mate/repos", c.authorization(), map[string]string{"name": name}, &repo)
	return repo, err
}

// RepoExists reports whether HQ keeps the repository repo of the application
// appID, without making it: git's own first ask of a clone, as the Mate —
// found, or not found. Any other answer is an error, never "absent".
func (c Client) RepoExists(ctx context.Context, appID, repo string) (bool, error) {
	repoURL, err := c.RepoURL(appID, repo)
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, repoURL+"/info/refs?service=git-upload-pack", nil)
	if err != nil {
		return false, fmt.Errorf("hq git %s: %w", repo, err)
	}
	setWire(req)
	req.Header.Set("Authorization", c.authorization())
	resp, err := c.call.http.Do(req)
	if err != nil {
		return false, &UnavailableError{Err: fmt.Errorf("hq git %s: %w", repo, err)}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, answerLimit))
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	case http.StatusServiceUnavailable:
		return false, &UnavailableError{Err: fmt.Errorf("hq git %s: HQ is not active", repo)}
	}
	return false, fmt.Errorf("hq git %s: HQ answered %d", repo, resp.StatusCode)
}

// authorization is the key as every call and zcp's own git presents it. The
// header is the only place it travels: never a URL, a log line or a file.
func (c Client) authorization() string { return "Project " + c.id.Key }

// Address is the HQ's own address, without a trailing slash.
func (c Client) Address() string { return strings.TrimRight(c.id.Origin, "/") }

// ProjectID is the Mate's own project: HQ's id of the Mate.
func (c Client) ProjectID() string { return c.id.ProjectID }

// OrgID is the Zerops organisation the Mate's repository addresses name; ""
// where the container has none (RepoURL then reports ErrNoOrganisation).
func (c Client) OrgID() string { return c.id.OrgID }

// RepoURL is where git reaches the repository repo of the application appID.
func (c Client) RepoURL(appID, repo string) (string, error) {
	return RepoURLAt(c.Address(), c.id.OrgID, appID, repo)
}

// ErrNoOrganisation is an address HQ would answer 404: it names the
// organisation, and the caller has none.
var ErrNoOrganisation = errors.New("hq repository address needs the Zerops organization, and this container has none")

// RepoURLAt is where git reaches the repository repo of the application
// appID of the organisation orgID at the HQ whose address is address:
// `/git/<orgId>/<appId>/<repo>.git` (HQ's named difference 3). ErrNoOrganisation
// when orgID is empty — never an address without it.
func RepoURLAt(address, orgID, appID, repo string) (string, error) {
	if orgID == "" {
		return "", ErrNoOrganisation
	}
	return strings.TrimRight(address, "/") + "/git/" + url.PathEscape(orgID) + "/" + url.PathEscape(appID) + "/" + url.PathEscape(repo) + ".git", nil
}

// TierRepoURL is the address HQ serves the repository repoURL names at now,
// when it names one of application appID's repositories (RepoOf): a tier
// written while HQ had another host names the same repository, and every
// reader compares the address this answers, never the one written. Any other
// address is answered canonical, as written.
func (c Client) TierRepoURL(appID, repoURL string) string {
	return TierRepoURLAt(c.Address(), c.id.OrgID, appID, repoURL)
}

// TierRepoURLAt is TierRepoURL for the HQ at address and the organisation
// orgID.
func TierRepoURLAt(address, orgID, appID, repoURL string) string {
	written := topology.CanonicalRepoURL(repoURL)
	app, repo, ok := RepoOf(written, address, appID)
	if !ok || app != appID {
		return written
	}
	now, err := RepoURLAt(address, orgID, appID, repo)
	if err != nil {
		return written
	}
	return topology.CanonicalRepoURL(now)
}

// RepoOf is the application and repository a repository URL names in HQ.
// HQ serves a repository at `<address>/git/<orgID>/<appID>/<repo>`
// (RepoURLAt, what zcp's group recipe writes); a tier written before HQ
// named the organisation carries `<address>/git/<appID>/<repo>`, and still
// names the same repository: the application, never the organisation, is
// what places it in HQ. On another HTTPS host, as a tier written before HQ
// moved names it, the exact `/git/<orgID>/<ownAppID>/<repo>` and
// `/git/<ownAppID>/<repo>` paths name this application's repository too. Only
// that own application match may bypass the current host, port and base path
// checks.
func RepoOf(repoURL, address, ownAppID string) (appID, repo string, ok bool) {
	u, err := url.Parse(topology.CanonicalRepoURL(repoURL))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
		return "", "", false
	}
	hq, err := url.Parse(strings.TrimRight(address, "/"))
	if err != nil || !strings.EqualFold(hq.Scheme, "https") {
		return "", "", false
	}
	rest, under := strings.CutPrefix(u.Path, hq.Path+"/git/")
	onHQ := strings.EqualFold(u.Host, hq.Host) && under
	if !onHQ {
		rest, under = strings.CutPrefix(u.Path, "/git/")
		if !under {
			return "", "", false
		}
	}
	segments := strings.Split(rest, "/")
	if slices.Contains(segments, "") {
		return "", "", false
	}
	switch len(segments) {
	case 3:
		if onHQ || (ownAppID != "" && segments[1] == ownAppID) {
			return segments[1], segments[2], true
		}
	case 2:
		if onHQ || (ownAppID != "" && segments[0] == ownAppID) {
			return segments[0], segments[1], true
		}
	}
	return "", "", false
}

// ChangeURL is a change's own address at HQ, which HQ leads into the client:
// what zcp hands a person (hqChanges.ts changeUrl).
func (c Client) ChangeURL(appID string, number int) string {
	return c.Address() + "/changes/" + url.PathEscape(appID) + "/" + strconv.Itoa(number)
}

// AttachmentURL is where a picture HQ keeps at path is shown from.
func (c Client) AttachmentURL(path string) string { return c.Address() + path }

// The states of a change: open until it is merged into `main`, or closed
// without merging — by a person or its Mate, its work not on `main`, or by HQ
// once another change's landing carried all of it there (LandedWith).
const (
	ChangeOpen   = "open"
	ChangeMerged = "merged"
	ChangeClosed = "closed"
)

// TryItem is one page of a result's Try (spec-mate §2.8g): a page the
// service's .zcp/links.jsonl declares by Page, or a Path for this result,
// with Port only where the service has several HTTP listeners. Never a host.
type TryItem struct {
	Repo    string `json:"repo"`
	Setup   string `json:"setup"`
	Page    string `json:"page,omitempty"`
	Path    string `json:"path,omitempty"`
	Port    int    `json:"port,omitempty"`
	Caption string `json:"caption,omitempty"`
}

func ChangeIsOpen(state string) bool {
	return state == ChangeOpen
}

// Change is a change as HQ records it (hqChanges.ts HqChange): what it is in
// each repository it touches (Repos, as in the Mate's state; its head there
// nil until the first push lands, its landing there once merged), and its
// description, standing and versions across all of them. LandedWith is as
// MateChange has it.
type Change struct {
	AppID         string       `json:"appId"`
	Number        int          `json:"number"`
	Repos         []ChangeRepo `json:"repos"`
	MateProjectID string       `json:"mateProjectId"`
	Title         string       `json:"title"`
	// AuthorUserID is the person the change is for, nil for none.
	AuthorUserID *string `json:"authorUserId"`
	// Branch is the change's branch by its short name, the same in every
	// repository it touches: one its Mate named, or `mate/<project
	// id>/<number>` of the Mate that opened it naming none.
	Branch          string           `json:"branch"`
	Body            string           `json:"body"`
	State           string           `json:"state"`
	LandedWith      int              `json:"landedWith,omitempty"`
	Holds           []ChangeHolding  `json:"holds,omitempty"`
	OpenedAt        string           `json:"openedAt"`
	MergedAt        *string          `json:"mergedAt"`
	ClosedAt        *string          `json:"closedAt"`
	UpdatedAt       string           `json:"updatedAt"`
	Revision        *ChangeRevision  `json:"revision,omitempty"`
	Standing        ChangeStanding   `json:"standing"`
	AcceptedVersion *AcceptedVersion `json:"acceptedVersion,omitempty"`
	PreviewBuild    *PreviewBuild    `json:"previewBuild,omitempty"`
	ChecksGivenUp   *ChecksGivenUp   `json:"checksGivenUp,omitempty"`
	// Handover is HQ's acknowledgement of a handover the edit answered:
	// absent on any other answer.
	Handover *Handover `json:"handover,omitempty"`
	// Verdict, Problems and RecipeValidation are as MateChange has them:
	// Core's refusal to land a recipe change at its head, and HQ's findings
	// for that head. Next is as MateChange has it.
	Next             *ChangeNext       `json:"next"`
	Verdict          string            `json:"verdict,omitempty"`
	Problems         []Problem         `json:"problems,omitempty"`
	RecipeValidation *RecipeValidation `json:"recipeValidation,omitempty"`
	// Combines answers the change's declared combination: the open changes
	// of its Mate it builds on together (zeropsio/mate-hq:spec/changes.md,
	// Declaring a combination); absent when it declares none.
	Combines []int `json:"combines,omitempty"`
}

// In is what c is in repo, and whether c touches it.
func (c Change) In(repo string) (ChangeRepo, bool) {
	for _, r := range c.Repos {
		if r.Repo == repo {
			return r, true
		}
	}
	return ChangeRepo{}, false
}

// RepoNames are the repositories c touches, in its merge order.
func (c Change) RepoNames() []string { return changeRepoNames(c.Repos) }

// Heads is each repository c's branch holds a head in, with that head.
func (c Change) Heads() map[string]string { return changeHeads(c.Repos) }

// ChangeHolding is one other open change whose working head is contained here.
type ChangeHolding struct {
	Number   int    `json:"number"`
	Admitted string `json:"admitted"`
}

// ChangeRevision pins the draft state to its heads: by repository, each
// repository of the change whose branch holds a head, and that head.
type ChangeRevision struct {
	Heads map[string]string `json:"heads"`
	// Text is HQ's opaque description revision, the expectedText of a
	// revision-guarded write.
	Text  string `json:"text"`
	State string `json:"state"`
	// Try is the result's pages the revision carries, [] for none.
	Try []TryItem `json:"try"`
	// HeldBody is the description the change holds while the revision is
	// working and Body is empty, in its own Mate's read only: words for an
	// earlier state of the work.
	HeldBody string `json:"heldBody,omitempty"`
}

// ChangeStanding is HQ's answer for the current reader. The private draft
// and an accepted change can each have a standing at the same time.
type ChangeStanding struct {
	Draft  *StandingSide `json:"draft"`
	Change *StandingSide `json:"change"`
}

// SetupCarrier is, on a change whose merge waits for a setup, the open change
// HQ names as carrying that setup (the side's `with`); 0 where HQ names none.
func (s ChangeStanding) SetupCarrier() int {
	if side := s.Change; side != nil && side.Kind == StandingMergeWaits && side.Reason == "setup" && side.With != nil {
		return *side.With
	}
	return 0
}

// ChangeNext is HQ's next move on a change (zeropsio/mate-hq:spec/changes.md,
// Change standing, `next`): who acts and the move; nil for none. HQ decides
// it; zcp acts on its Mate's moves and words the rest (workflow.NextWords).
type ChangeNext struct {
	Who  NextWho `json:"who"`
	Move string  `json:"move"`
	Why  string  `json:"why,omitempty"`
}

const (
	WhyChecksFailed = "checks_failed"
	WhyBuildFailed  = "build_failed"
)

// The moves of ChangeNext zcp acts on or words.
const (
	// NextDescribe is the Mate's: push its repair and describe the change.
	NextDescribe = "describe"
	// NextMergeMain is the Mate's: merge main into the branch, resolve, push.
	NextMergeMain = "merge-main"
	// NextAccept and NextAcceptMerge are a person's: accept the Draft, or
	// accept it and merge it once its Preview passed.
	NextAccept      = "accept"
	NextAcceptMerge = "accept-merge"
	// NextMerge is a person's Merge of an accepted change.
	NextMerge = "merge"
	// NextReview is a person's look at the change; with no one acting, nobody
	// in the organisation may merge it.
	NextReview = "review"
	// NextWaitCore waits for Core to judge the change's head and land it by
	// itself or name who acts.
	NextWaitCore = "wait-core"
	// NextWaitBase waits for the change this one stands on or lands with.
	NextWaitBase = "wait-base"
	// NextWaitBuild waits for an open build of the change.
	NextWaitBuild = "wait-build"
	// NextWaitSetup waits for the setup a recipe change's tiers build to reach
	// its repository's main, or the change `with` names that carries it.
	NextWaitSetup = "wait-setup"
)

// NextWho is who acts on a ChangeNext: the change's Mate, a group HQ names
// ("mergers", "structure-writers"), the people it names, or none for a wait.
type NextWho struct {
	Mate   bool
	Group  string
	People []string
}

// UnmarshalJSON reads `who`: "mate", another group's name, an array of
// Zerops user IDs, or null.
func (w *NextWho) UnmarshalJSON(data []byte) error {
	*w = NextWho{}
	if string(data) == "null" {
		return nil
	}
	if len(data) > 0 && data[0] == '[' {
		return json.Unmarshal(data, &w.People)
	}
	var group string
	if err := json.Unmarshal(data, &group); err != nil {
		return err
	}
	w.Mate, w.Group = group == "mate", group
	return nil
}

// MarshalJSON writes `who` as HQ does.
func (w NextWho) MarshalJSON() ([]byte, error) {
	switch {
	case w.People != nil:
		return json.Marshal(w.People)
	case w.Group != "":
		return json.Marshal(w.Group)
	}
	return []byte("null"), nil
}

// Mates is whether next is move by the change's Mate.
func (n *ChangeNext) Mates(move string) bool { return n != nil && n.Who.Mate && n.Move == move }

// Accepts is whether next is a person's Accept.
func (n *ChangeNext) Accepts() bool {
	return n != nil && !n.Who.Mate && (n.Move == NextAccept || n.Move == NextAcceptMerge)
}

// Waits is whether next is move with no one acting.
func (n *ChangeNext) Waits(move string) bool {
	return n != nil && !n.Who.Mate && n.Who.Group == "" && len(n.Who.People) == 0 && n.Move == move
}

// HoldsBranch is whether HQ waits for something a push to the branch would
// undo: the change that combines this one, or an open build.
func (n *ChangeNext) HoldsBranch() bool {
	return n.Waits(NextWaitBase) || n.Waits(NextWaitBuild)
}

type StandingSide struct {
	Kind    string   `json:"kind"`
	Reason  string   `json:"reason,omitempty"`
	Note    string   `json:"note,omitempty"`
	Notes   []string `json:"notes,omitempty"`
	Wait    string   `json:"wait,omitempty"`
	RetryAt string   `json:"retryAt,omitempty"`
	// With is, on a merge-waits side for setup, the open change whose landing
	// lets the recipe change land; nil where HQ names none (zeropsio/mate-hq:
	// spec/changes.md, Change standing).
	With *int `json:"with,omitempty"`
	// Notice is HQ's receipt of the conflict notice HQ keeps on a conflict or
	// not-merged side, or on a ready Draft, when it finds the clash, or of the failed Preview build's
	// notice on a failed side: "waiting" or "taken", "" where none is kept
	// (zeropsio/mate-hq:spec/changes.md, Change standing). A clash is repaired
	// only while it carries one: a clash HQ did not tell the Mate is its
	// people's to review.
	Notice string `json:"notice,omitempty"`
}

// ClashTold is whether side is a clash with main HQ told the Mate to bring
// main into: a conflict side, or one whose Merge stopped (HQ keeps the
// conflict notice there whatever stopped it) or whose branch GitHub has yet to
// get or has its own commits on, or a handed-over Draft,
// carrying the kept conflict notice. A failed Preview's notice on a failed side tells no clash.
func (s *StandingSide) ClashTold() bool {
	return s != nil && s.Notice != "" && (s.Kind == StandingConflict || s.Kind == StandingNotMerged || s.Kind == StandingSending || s.Kind == DraftReady)
}

// The change-side standing kinds zcp acts on
// (zeropsio/mate-hq:spec/protocol.md, Change standing).
const (
	StandingConflict  = "conflict"
	StandingNotMerged = "not-merged"
	StandingMainMoved = "main-moved"
	StandingSending   = "sending"
	// StandingRebuildFailed is an accepted change whose Preview, built again
	// with a moved main, failed.
	StandingRebuildFailed = "rebuild-failed"
	// StandingMergeWaits is an automatic Merge's wait; its reason "setup" is
	// Core's landing of a recipe change waiting for a setup to reach main.
	StandingMergeWaits = "merge-waits"
	// StandingDiverged is a sending standing's reason: the change's branch on
	// GitHub holds a head its accepted head lacks, work Mate did not put there.
	StandingDiverged = "diverged"
	// DraftPushedByPerson is an open change's draftReason when a person's own
	// push through HQ's Git, not its Mate's, left its head undescribed: the
	// Mate brings that push into its work and describes it again.
	DraftPushedByPerson = "pushed_by_person"
)

const RevisionReady = "ready"

// DraftNoteAfterFailure is a ready Draft's note when its failed builds gave it
// back to its person (zeropsio/mate-hq:spec/changes.md, A failed build keeps
// the Accept).
const DraftNoteAfterFailure = "after failure"

const (
	DraftWorking     = "working"
	DraftAccepting   = "accepting"
	DraftReady       = "ready"
	DraftFailed      = "failed"
	DraftBlocked     = "blocked"
	DraftRuleStopped = "rule-stopped"
)

// AcceptedVersion is a change's selected Accepted version: its number and,
// in the change's merge order, each repository whose head it froze.
type AcceptedVersion struct {
	Number int            `json:"number"`
	Repos  []AcceptedRepo `json:"repos"`
	// Try is the result's pages the version froze with its description.
	Try []TryItem `json:"try,omitempty"`
}

// AcceptedRepo is one repository an Accepted version froze: its accepted
// head there.
type AcceptedRepo struct {
	Repo string `json:"repo"`
	Head string `json:"head"`
}

// OpenedChange is HQ's answer to opening a change: the Mate's open change on
// the branch, whether this call opened it, and whether this call added the
// repository to the Mate's open change on the branch, which touched other
// repositories until then (Joined).
type OpenedChange struct {
	Change  Change `json:"change"`
	Created bool   `json:"created"`
	Joined  bool   `json:"joined,omitempty"`
}

// OpenChange is the Mate's open change on branch in repo, or the next number
// opened with title on branch — a branch of the Mate's own, which HQ binds
// the change to; "" is the Mate's default change, which HQ names. The Mate's
// open code change on branch that does not touch repo yet joins it (Joined).
// An open change keeps its title and branch. EditChange can retitle it.
// HQ refuses a branch another Mate's open change holds (409,
// reason "branch_taken"), a code repository joining a recipe change
// (409, reason "branch_in_other_repo"), a code repository joining a change
// built on another change's version (409, reason "base_one_repo"), a branch it keeps for
// itself — `main`, a full ref, its mate/ namespace (409, reason
// "protected_ref") — one its git does not take (400, reason "invalid_ref"),
// and a change past as many as it keeps a Mate open in its application
// (409, reason "too_many_open").
func (c Client) OpenChange(ctx context.Context, repo, title, branch string) (OpenedChange, error) {
	return c.OpenChangeWithTask(ctx, repo, title, branch, "")
}

// OpenChangeWithTask names the task on the opening write. HQ validates
// the task and owns the link, including when the write reuses an open change.
func (c Client) OpenChangeWithTask(ctx context.Context, repo, title, branch, task string) (OpenedChange, error) {
	return c.OpenChangeWithLease(ctx, repo, title, branch, task, nil, nil)
}

// OpenChangeWithLease declares the accepted version a new leased branch was
// cut from and the Mate's open changes it combines (none: nil).
func (c Client) OpenChangeWithLease(ctx context.Context, repo, title, branch, task string, base *topology.ChangeVersion, combine []int) (OpenedChange, error) {
	var opened OpenedChange
	body := struct {
		Repo    string                  `json:"repo"`
		Title   string                  `json:"title"`
		Branch  string                  `json:"branch,omitempty"`
		Task    string                  `json:"task,omitempty"`
		Base    *topology.ChangeVersion `json:"base,omitempty"`
		Combine []int                   `json:"combine,omitempty"`
	}{repo, title, branch, task, base, combine}
	err := c.call.json(ctx, http.MethodPost, "/api/mate/changes", c.authorization(), body, &opened)
	return opened, err
}

// OpenChangeOnBranch reads HQ's current open change for this Mate on branch
// in its application, also one that does not touch repo yet. A nil change
// is HQ's explicit answer that none is open.
func (c Client) OpenChangeOnBranch(ctx context.Context, repo, branch string) (*Change, error) {
	query := url.Values{"repo": {repo}, "branch": {branch}}
	var answer struct {
		Change json.RawMessage `json:"change"`
	}
	if err := c.Once().call.json(ctx, http.MethodGet, "/api/mate/changes?"+query.Encode(), c.authorization(), nil, &answer); err != nil {
		return nil, fmt.Errorf("read open change: %w", err)
	}
	if len(answer.Change) == 0 {
		return nil, errors.New("read open change: HQ did not answer with a change")
	}
	var change *Change
	if err := json.Unmarshal(answer.Change, &change); err != nil {
		return nil, fmt.Errorf("read open change: %w", err)
	}
	return change, nil
}

// PreviewBuild is HQ's build record. A building entry in the Mate's state
// also names its existing TakeID.
type PreviewBuild struct {
	ID      string             `json:"id"`
	Number  int                `json:"number"`
	Repos   []BuildRepo        `json:"repos"`
	Origin  PreviewBuildOrigin `json:"origin"`
	Version int                `json:"version,omitempty"`
	State   PreviewBuildState  `json:"state"`
	TakeID  string             `json:"takeId,omitempty"`
	Wait    string             `json:"wait,omitempty"`
	Reason  string             `json:"reason,omitempty"`
	RetryAt string             `json:"retryAt,omitempty"`
	Steps   []PreviewBuildStep `json:"steps,omitempty"`
	// Selection is the parts the build builds as changed, as the Mate stated
	// them at its handover; absent, every part of each repository it covers.
	Selection []PartRef          `json:"selection,omitzero"`
	Parts     []PreviewBuildPart `json:"parts,omitempty"`
	At        string             `json:"at"`
}

// PartRef names one part: its repository and the hostname of its main's
// preview.
type PartRef struct {
	Repo string `json:"repo"`
	Part string `json:"part"`
}

// BuildRepo is one repository a build covers, in its change's merge order:
// the head HQ queued it at and, once taken, the `main` the build runs
// against. A take names each repository of its build this way, with the
// `main` the Mate read for it.
type BuildRepo struct {
	Repo string `json:"repo"`
	Head string `json:"head"`
	Main string `json:"main,omitempty"`
}

// In is the build's entry for repo, and whether it covers repo.
func (b PreviewBuild) In(repo string) (BuildRepo, bool) {
	for _, r := range b.Repos {
		if r.Repo == repo {
			return r, true
		}
	}
	return BuildRepo{}, false
}

// SameHeads reports whether b and other cover the same repositories at the
// same heads, in the same order.
func (b PreviewBuild) SameHeads(other PreviewBuild) bool {
	return slices.EqualFunc(b.Repos, other.Repos, func(x, y BuildRepo) bool { return x.Repo == y.Repo && x.Head == y.Head })
}

// Heads is each repository the build covers, with its queued head.
func (b PreviewBuild) Heads() map[string]string {
	heads := make(map[string]string, len(b.Repos))
	for _, r := range b.Repos {
		heads[r.Repo] = r.Head
	}
	return heads
}

type PreviewBuildOrigin string

const (
	PreviewBuildAccept  PreviewBuildOrigin = "accept"
	PreviewBuildRebuild PreviewBuildOrigin = "rebuild"
)

type PreviewBuildState string

const (
	PreviewBuildQueued      PreviewBuildState = "queued"
	PreviewBuildBuilding    PreviewBuildState = "building"
	PreviewBuildPassed      PreviewBuildState = "passed"
	PreviewBuildFailed      PreviewBuildState = "failed"
	PreviewBuildStopped     PreviewBuildState = "stopped"
	PreviewBuildUnavailable PreviewBuildState = "unavailable"
	PreviewBuildVoid        PreviewBuildState = "void"
)

// PreviewPart is one part of the complete set supplied at Take
// (docs/spec-mate.md §2.8a.6): the part's repository, the hostname of its
// main's preview, the setup its previews deploy, why it runs (a part the
// change touches, or a caller) and the other parts of the set it calls,
// which order the change's repositories for HQ's Merge.
type PreviewPart struct {
	Repo  string               `json:"repo"`
	Part  string               `json:"part"`
	Setup string               `json:"setup"`
	Role  topology.PreviewRole `json:"role"`
	Calls []string             `json:"calls,omitempty"`
}

type PreviewTakePart struct {
	PreviewPart
	Main string `json:"main,omitempty"`
}

// PreviewBuildTake takes a queued build: each of its repositories with its
// queued head and the `main` the Mate read for it, and the complete part set.
type PreviewBuildTake struct {
	Repos []BuildRepo       `json:"repos"`
	Parts []PreviewTakePart `json:"parts"`
}

// PreviewBuildStep is one step of a taken build: a part's build, deploy or
// health.
type PreviewBuildStep struct {
	Part         string `json:"part"`
	Phase        string `json:"phase"`
	State        string `json:"state"`
	AppVersionID string `json:"appVersionId,omitempty"`
	InsteadOf    string `json:"insteadOf,omitempty"`
}

type PreviewBuildProgress struct {
	TakeID   string             `json:"takeId"`
	Sequence int                `json:"sequence"`
	Steps    []PreviewBuildStep `json:"steps"`
	Wait     string             `json:"wait,omitempty"`
	RetryAt  string             `json:"retryAt,omitempty"`
}

// PreviewBuildFinish ends a taken build: each of its repositories with its
// head and, on a pass, the tree built there.
type PreviewBuildFinish struct {
	TakeID  string             `json:"takeId"`
	Repos   []FinishRepo       `json:"repos"`
	Outcome PreviewBuildState  `json:"outcome"`
	Parts   []PreviewBuildPart `json:"parts"`
	Reason  string             `json:"reason,omitempty"`
}

// FinishRepo is one repository of a finished build: its head, and on a pass
// the tree built from it merged onto its `main`.
type FinishRepo struct {
	Repo      string `json:"repo"`
	Head      string `json:"head"`
	BuiltTree string `json:"builtTree,omitempty"`
}

// PreviewBuildPart is one taken part's result: its preview service once
// made, the commit it was built from and its repository's main once
// submitted, and its public address once it serves one.
type PreviewBuildPart struct {
	PreviewPart
	Service      string             `json:"service,omitempty"`
	Commit       string             `json:"commit,omitempty"`
	Main         string             `json:"main,omitempty"`
	Address      string             `json:"address,omitempty"`
	Outcome      string             `json:"outcome"`
	Phase        string             `json:"phase,omitempty"`
	AppVersionID string             `json:"appVersionId,omitempty"`
	Reason       string             `json:"reason,omitempty"`
	Probe        *PreviewBuildProbe `json:"probe,omitempty"`
}

type PreviewBuildProbe struct {
	URL    string `json:"url"`
	Status *int   `json:"status,omitempty"`
	At     string `json:"at"`
}

type PreviewBuildReceipt struct {
	BuildID string            `json:"buildId"`
	TakeID  string            `json:"takeId,omitempty"`
	State   PreviewBuildState `json:"state"`
	Version int               `json:"version,omitempty"`
}

type PreviewBuildProgressReceipt struct {
	BuildID  string            `json:"buildId"`
	State    PreviewBuildState `json:"state"`
	Sequence int               `json:"sequence"`
	Kept     map[string]string `json:"kept"`
}

func (a PreviewBuildProgressReceipt) Complete() bool {
	if a.Kept == nil {
		return false
	}
	seen := make(map[string]bool)
	for part, id := range a.Kept {
		if part == "" || id == "" || utf8.RuneCountInString(id) > 255 || strings.ContainsRune(id, 0) || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

func previewBuildPath(id, op string) string {
	return "/api/mate/preview-builds/" + url.PathEscape(id) + "/" + op
}

// TakePreviewBuild sends one request. HQ keeps one Take of a build, so a caller
// may send a Take that got no answer again.
func (c Client) TakePreviewBuild(ctx context.Context, id string, take PreviewBuildTake) (PreviewBuildReceipt, error) {
	var answer PreviewBuildReceipt
	err := c.Once().call.json(ctx, http.MethodPost, previewBuildPath(id, "take"), c.authorization(), take, &answer)
	return answer, err
}

func (c Client) ReportPreviewBuild(ctx context.Context, id string, report PreviewBuildProgress) (PreviewBuildProgressReceipt, error) {
	var answer PreviewBuildProgressReceipt
	err := c.Once().call.json(ctx, http.MethodPost, previewBuildPath(id, "progress"), c.authorization(), report, &answer)
	return answer, err
}

func (c Client) FinishPreviewBuild(ctx context.Context, id string, result PreviewBuildFinish) (PreviewBuildReceipt, error) {
	var answer PreviewBuildReceipt
	err := c.Once().call.json(ctx, http.MethodPost, previewBuildPath(id, "finish"), c.authorization(), result, &answer)
	return answer, err
}

// ChangeEdit sets an open change's title or description. ExpectedHeads pins
// a description to the heads it describes, the revision's heads: HQ refuses
// another repository set or head (409, reason "head_moved").
//
// Without Handover the edit is a working write: HQ stores the words and the
// Draft stays working. With Handover the Mate hands the revision over at
// ExpectedHeads, the complete set of the change's heads. A nil Parts
// selects every part of those repositories. An empty list selects none.
type ChangeEdit struct {
	Title *string `json:"title,omitempty"`
	Body  *string `json:"body,omitempty"`
	// Try is the result's pages, part of the description revision: a list
	// replaces HQ's, [] clears it, nil leaves it as HQ holds it.
	Try           *[]TryItem        `json:"try,omitempty"`
	ExpectedHeads map[string]string `json:"expectedHeads,omitempty"`
	Handover      bool              `json:"handover,omitempty"`
	Parts         []PartRef         `json:"parts,omitzero"`
	// Scope says what a handover brings beside the person's Accept:
	// ScopeAdded is work the person never Accepted (it ends a kept Accept),
	// ScopeRepair a repair of a failed Accept; "" sends none.
	Scope string `json:"scope,omitempty"`
	// Combine declares the Mate's open changes this one combines; nil
	// leaves HQ's declaration as it is, an empty list clears it.
	Combine *[]int `json:"combine,omitempty"`
}

// The handover scopes HQ takes (ChangeEdit.Scope).
const (
	ScopeAdded  = "added"
	ScopeRepair = "repair"
)

// The start places HQ names for an own open change (MateChange.StartPlace)
// and its new-Draft admission (MateFacts.NewDraft).
const (
	StartPlaceAccepted        = "accepted"
	StartPlaceAcceptFirst     = "accept_first"
	StartPlaceMultiRepository = "multi_repository"
	NewDraftAdmitted          = "admitted"
)

// Handover is HQ's acknowledgement of a handover: the heads it stands at
// and when HQ took it. A handover queues no build: Accept's build is the
// revision's one check.
type Handover struct {
	Heads map[string]string `json:"heads"`
	At    string            `json:"at"`
}

// ErrHandoverUnacknowledged is an HQ that answered a handover without its
// acknowledgement, so nothing was handed over.
var ErrHandoverUnacknowledged = errors.New("HQ answered the handover without acknowledging it: nothing was handed over")

// EditChange retitles, notes or hands over the Mate's open change number. A
// handover HQ answers without its acknowledgement is ErrHandoverUnacknowledged.
func (c Client) EditChange(ctx context.Context, number int, edit ChangeEdit) (Change, error) {
	var change Change
	if err := c.call.json(ctx, http.MethodPatch, changePath(number), c.authorization(), edit, &change); err != nil {
		return change, err
	}
	if edit.Handover && change.Handover == nil {
		return change, ErrHandoverUnacknowledged
	}
	return change, nil
}

// changePath is the Mate's change number, as its API names it: a number
// names one change in its application, whatever repository it touches.
func changePath(number int) string {
	return "/api/mate/changes/" + strconv.Itoa(number)
}

// Attachment is a picture HQ keeps for a change's description: its id, and
// the path HQ serves it at, which a description shows after HQ's address.
type Attachment struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

// Attach keeps png, a PNG of at most 20 MiB, for the Mate's open change
// number.
func (c Client) Attach(ctx context.Context, number int, png []byte) (Attachment, error) {
	var kept Attachment
	err := c.call.send(ctx, http.MethodPost, changePath(number)+"/attachments", c.authorization(), "image/png", png, &kept)
	return kept, err
}

// CloseChange closes the Mate's own open change number without
// merging it: its branch stays, and HQ shows the change closed by its Mate in
// the change's conversation. HQ refuses a change that is not the Mate's own
// (403) and one no longer open (409, reason "change_not_open").
func (c Client) CloseChange(ctx context.Context, number int) (Change, error) {
	var change Change
	err := c.call.json(ctx, http.MethodPost, changePath(number)+"/close", c.authorization(), struct{}{}, &change)
	return change, err
}

// SeedChange asks HQ to land the Mate's own open change number as
// the first change into an empty repository: HQ's Core lands it, with no
// person, and answers it merged. HQ refuses every other change `409
// conflict` with its reason, leaving it open (mate-hq spec/protocol.md,
// "A Mate's ask to land").
func (c Client) SeedChange(ctx context.Context, number int) (Change, error) {
	var change Change
	err := c.call.json(ctx, http.MethodPost, changePath(number)+"/land", c.authorization(), nil, &change)
	return change, err
}

// ReleaseOffer reads what the person's application can release now.
func (c Client) ReleaseOffer(ctx context.Context) (*ReleaseOffer, error) {
	var answer struct {
		Offer *ReleaseOffer `json:"releaseOffer"`
	}
	if err := c.call.json(ctx, http.MethodGet, "/api/mate/release-offer", c.authorization(), nil, &answer); err != nil {
		return nil, fmt.Errorf("release offer: %w", err)
	}
	return answer.Offer, nil
}
