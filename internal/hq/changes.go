package hq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/topology"
)

// A change is HQ's record of the Mate's work toward `main` in one
// repository of its application, bound to a branch — one of the agent's own,
// or `mate/<project id>/<number>` when none is named. HQ keeps an open change
// per branch, beside the Mate's default change, at most five off task in a
// repository. A Mate pushes any branch but `main`, a tag, or
// another Mate's open change's, so a branch may be pushed before or after its
// change is opened.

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
func Open(httpClient Doer, id Identity) (Client, error) {
	if err := id.check(); err != nil {
		return Client{}, err
	}
	return Client{call: hqClient{http: httpClient, address: id.Origin}, id: id}, nil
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
var ErrNoOrganisation = errors.New("hq repository address needs the Zerops organisation, and this container has none")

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

// ChangeURL is a change's own address at HQ, which HQ leads into the client:
// what zcp hands a person (hqChanges.ts changeUrl).
func (c Client) ChangeURL(appID, repo string, number int) string {
	return c.Address() + "/changes/" + url.PathEscape(appID) + "/" + url.PathEscape(repo) + "/" + strconv.Itoa(number)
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

func ChangeIsOpen(state string) bool {
	return state == ChangeOpen
}

// Change is a change as HQ records it (hqChanges.ts HqChange). Head is the
// commit its branch was last pushed to, nil until the first push lands; once
// merged, MergedSha is the squash on `main` and LandedHead the head it
// squashed. LandedWith is as MateChange has it.
type Change struct {
	StateRev      int64  `json:"-"`
	AppID         string `json:"appId"`
	Repo          string `json:"repo"`
	Number        int    `json:"number"`
	MateProjectID string `json:"mateProjectId"`
	Title         string `json:"title"`
	// Branch is the change's branch by its short name: one its Mate named,
	// or `mate/<project id>/<number>` of the Mate that opened it naming none.
	Branch          string           `json:"branch"`
	Body            string           `json:"body"`
	State           string           `json:"state"`
	Head            *string          `json:"head"`
	MergedSha       *string          `json:"mergedSha"`
	LandedHead      *string          `json:"landedHead"`
	LandedWith      int              `json:"landedWith,omitempty"`
	Holds           []ChangeHolding  `json:"holds,omitempty"`
	OpenedAt        string           `json:"openedAt"`
	MergedAt        *string          `json:"mergedAt"`
	ClosedAt        *string          `json:"closedAt"`
	UpdatedAt       string           `json:"updatedAt"`
	Mergeability    string           `json:"mergeability"`
	Behind          bool             `json:"behind"`
	Revision        *ChangeRevision  `json:"revision,omitempty"`
	Standing        ChangeStanding   `json:"standing"`
	AcceptedVersion *AcceptedVersion `json:"acceptedVersion,omitempty"`
	PreviewBuild    *PreviewBuild    `json:"previewBuild,omitempty"`
	ChecksGivenUp   *ChecksGivenUp   `json:"checksGivenUp,omitempty"`
	PullRequest     *struct {
		Checks string `json:"checks,omitempty"`
	} `json:"pullRequest,omitempty"`
}

// ChangeHolding is one other open change whose working head is contained here.
type ChangeHolding struct {
	Number   int    `json:"number"`
	Admitted string `json:"admitted"`
}

// ChangeRevision pins the draft state to its head.
type ChangeRevision struct {
	Head  string `json:"head"`
	State string `json:"state"`
}

// ChangeStanding is HQ's answer for the current reader. The private draft
// and an accepted change can each have a standing at the same time.
type ChangeStanding struct {
	Draft  *StandingSide `json:"draft"`
	Change *StandingSide `json:"change"`
}

type StandingSide struct {
	Kind    string   `json:"kind"`
	Reason  string   `json:"reason,omitempty"`
	Note    string   `json:"note,omitempty"`
	Notes   []string `json:"notes,omitempty"`
	Wait    string   `json:"wait,omitempty"`
	RetryAt string   `json:"retryAt,omitempty"`
}

// The change-side standing kinds and note zcp acts on
// (zeropsio/mate-hq:spec/protocol.md, Change standing).
const (
	StandingConflict  = "conflict"
	StandingNotMerged = "not-merged"
	StandingMergeable = "mergeable"
	NoteMainMoved     = "main moved"
)

const RevisionReady = "ready"

const (
	DraftWorking     = "working"
	DraftAccepting   = "accepting"
	DraftReady       = "ready"
	DraftFailed      = "failed"
	DraftBlocked     = "blocked"
	DraftRuleStopped = "rule-stopped"
)

type AcceptedVersion struct {
	Number int    `json:"number"`
	Head   string `json:"head"`
}

// OpenedChange is HQ's answer to opening a change: the Mate's open change in
// the repository, and whether this call opened it.
type OpenedChange struct {
	Change   Change `json:"change"`
	Created  bool   `json:"created"`
	StateRev int64  `json:"-"`
}

// OpenChange is the Mate's open change on branch in repo, or the next number
// opened with title on branch — a branch of the Mate's own, which HQ binds
// the change to; "" is the Mate's default change, which HQ names. An open
// change keeps its title and branch. EditChange can retitle it.
// HQ refuses a branch another Mate's open change holds (409,
// reason "branch_taken"), one it keeps for itself — `main`, a full ref, its
// mate/ namespace (409, reason "protected_ref") — one its git does not take
// (400, reason "invalid_ref"), and a change past as many as it keeps a Mate
// open in the repository (409, reason "too_many_open").
func (c Client) OpenChange(ctx context.Context, repo, title, branch string) (OpenedChange, error) {
	return c.OpenChangeWithTask(ctx, repo, title, branch, "")
}

// OpenChangeWithTask names the task on the opening write. HQ validates
// the task and owns the link, including when the write reuses an open change.
func (c Client) OpenChangeWithTask(ctx context.Context, repo, title, branch, task string) (OpenedChange, error) {
	return c.OpenChangeWithLease(ctx, repo, title, branch, task, nil)
}

// OpenChangeWithLease declares the accepted version a new leased branch was cut from.
func (c Client) OpenChangeWithLease(ctx context.Context, repo, title, branch, task string, base *topology.ChangeVersion) (OpenedChange, error) {
	var opened OpenedChange
	body := struct {
		Repo   string                  `json:"repo"`
		Title  string                  `json:"title"`
		Branch string                  `json:"branch,omitempty"`
		Task   string                  `json:"task,omitempty"`
		Base   *topology.ChangeVersion `json:"base,omitempty"`
	}{repo, title, branch, task, base}
	err := c.call.jsonWithRevision(ctx, http.MethodPost, "/api/mate/changes", c.authorization(),
		body, &opened, &opened.StateRev)
	return opened, err
}

// OpenChangeOnBranch reads HQ's current open change for this Mate, repository
// and branch. A nil change is HQ's explicit answer that none is open.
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
	ID      string              `json:"id"`
	Repo    string              `json:"repo"`
	Number  int                 `json:"number"`
	Head    string              `json:"head"`
	Main    string              `json:"main,omitempty"`
	Origin  PreviewBuildOrigin  `json:"origin"`
	Trigger PreviewBuildTrigger `json:"trigger,omitempty"`
	Version int                 `json:"version,omitempty"`
	State   PreviewBuildState   `json:"state"`
	TakeID  string              `json:"takeId,omitempty"`
	Wait    string              `json:"wait,omitempty"`
	Reason  string              `json:"reason,omitempty"`
	RetryAt string              `json:"retryAt,omitempty"`
	Steps   []PreviewBuildStep  `json:"steps,omitempty"`
	Parts   []PreviewBuildPart  `json:"parts,omitempty"`
	At      string              `json:"at"`
}

type PreviewBuildOrigin string

const (
	PreviewBuildAccept  PreviewBuildOrigin = "accept"
	PreviewBuildRebuild PreviewBuildOrigin = "rebuild"
	PreviewBuildWork    PreviewBuildOrigin = "work"
)

type PreviewBuildTrigger string

const (
	PreviewTriggerFirstVersion PreviewBuildTrigger = "first_version"
	PreviewTriggerSetupFiles   PreviewBuildTrigger = "setup_files"
	PreviewTriggerPartsChanged PreviewBuildTrigger = "parts_changed"
	PreviewTriggerPairMissing  PreviewBuildTrigger = "pair_missing"
	PreviewTriggerAsked        PreviewBuildTrigger = "asked"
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

// PreviewStage identifies a service in the complete set supplied at Take.
type PreviewStage struct {
	Part  string `json:"part"`
	Setup string `json:"setup"`
	Stage string `json:"stage"`
}

type PreviewBuildTake struct {
	Head     string                `json:"head"`
	Main     string                `json:"main"`
	Stages   []PreviewStage        `json:"stages"`
	Snapshot *PreviewBuildSnapshot `json:"snapshot,omitempty"`
}

type PreviewBuildStep struct {
	Part  string `json:"part"`
	Phase string `json:"phase"`
	State string `json:"state"`
}

type PreviewBuildProgress struct {
	TakeID   string             `json:"takeId"`
	Sequence int                `json:"sequence"`
	Steps    []PreviewBuildStep `json:"steps"`
	Wait     string             `json:"wait,omitempty"`
	Reason   string             `json:"reason,omitempty"`
	RetryAt  string             `json:"retryAt,omitempty"`
	Holder   string             `json:"holder,omitempty"`
}

type PreviewBuildFinish struct {
	TakeID    string                `json:"takeId"`
	Head      string                `json:"head"`
	Outcome   PreviewBuildState     `json:"outcome"`
	BuiltTree string                `json:"builtTree,omitempty"`
	Parts     []PreviewBuildPart    `json:"parts"`
	Snapshot  *PreviewBuildSnapshot `json:"snapshot,omitempty"`
	Reason    string                `json:"reason,omitempty"`
}

type PreviewBuildPart struct {
	PreviewStage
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

// PreviewBuildSnapshot carries only service identities and opaque digests.
type PreviewBuildSnapshot struct {
	Services       []PreviewBuildService `json:"services"`
	VaultDigest    string                `json:"vaultDigest"`
	LockfileDigest string                `json:"lockfileDigest,omitempty"`
}

type PreviewBuildService struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Version string `json:"version,omitempty"`
}

type PreviewBuildReceipt struct {
	BuildID string            `json:"buildId"`
	TakeID  string            `json:"takeId,omitempty"`
	State   PreviewBuildState `json:"state"`
	Version int               `json:"version,omitempty"`
}

type WorkBuildRequest struct {
	RequestID string              `json:"requestId"`
	Head      string              `json:"head"`
	Trigger   PreviewBuildTrigger `json:"trigger"`
}

// RequestWorkBuild queues the Mate's own pushed draft. Transport retries
// replay the serialized request and therefore keep the same request ID.
func (c Client) RequestWorkBuild(ctx context.Context, repo string, number int, request WorkBuildRequest) (PreviewBuildReceipt, error) {
	var answer PreviewBuildReceipt
	err := c.call.json(ctx, http.MethodPost, changePath(repo, number)+"/preview-build", c.authorization(), request, &answer)
	return answer, err
}

type PreviewBuildProgressReceipt struct {
	BuildID  string            `json:"buildId"`
	State    PreviewBuildState `json:"state"`
	Sequence int               `json:"sequence"`
}

func previewBuildPath(id, op string) string {
	return "/api/mate/preview-builds/" + url.PathEscape(id) + "/" + op
}

// TakePreviewBuild sends one request. The caller uses the link to reconcile
// a take that might have been recorded.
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

// ChangeEdit sets an open change's title or description.
type ChangeEdit struct {
	Title        *string `json:"title,omitempty"`
	Body         *string `json:"body,omitempty"`
	ExpectedHead string  `json:"expectedHead,omitempty"`
}

// EditChange retitles or describes the Mate's open change number in repo.
func (c Client) EditChange(ctx context.Context, repo string, number int, edit ChangeEdit) (Change, error) {
	var change Change
	err := c.call.jsonWithRevision(ctx, http.MethodPatch, changePath(repo, number), c.authorization(), edit, &change, &change.StateRev)
	return change, err
}

// changePath is the Mate's change number in repo, as its API names it.
func changePath(repo string, number int) string {
	return "/api/mate/changes/" + url.PathEscape(repo) + "/" + strconv.Itoa(number)
}

// Attachment is a picture HQ keeps for a change's description: its id, and
// the path HQ serves it at, which a description shows after HQ's address.
type Attachment struct {
	ID       string `json:"id"`
	Path     string `json:"path"`
	StateRev int64  `json:"-"`
}

// Attach keeps png, a PNG of at most 20 MiB, for the Mate's open change
// number in repo.
func (c Client) Attach(ctx context.Context, repo string, number int, png []byte) (Attachment, error) {
	var kept Attachment
	err := c.call.sendWithRevision(ctx, http.MethodPost, changePath(repo, number)+"/attachments", c.authorization(), "image/png", png, &kept, &kept.StateRev)
	return kept, err
}

// CloseChange closes the Mate's own open change number in repo without
// merging it: its branch stays, and HQ shows the change closed by its Mate in
// the change's conversation. HQ refuses a change that is not the Mate's own
// (403) and one no longer open (409, reason "change_not_open").
func (c Client) CloseChange(ctx context.Context, repo string, number int) (Change, error) {
	var change Change
	err := c.call.jsonWithRevision(ctx, http.MethodPost, changePath(repo, number)+"/close", c.authorization(), struct{}{}, &change, &change.StateRev)
	return change, err
}

// SeedChange asks HQ to land the Mate's own open change number in repo as
// the first change into an empty repository: HQ's Core lands it, with no
// person, and answers it merged. HQ refuses every other change `409
// conflict` with its reason, leaving it open (mate-hq spec/protocol.md,
// "A Mate's ask to land").
func (c Client) SeedChange(ctx context.Context, repo string, number int) (Change, error) {
	var change Change
	err := c.call.jsonWithRevision(ctx, http.MethodPost, changePath(repo, number)+"/land", c.authorization(), nil, &change, &change.StateRev)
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
