package tools

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

const (
	leaseActionAcquire = "acquire"
	leaseActionStatus  = "status"
	leaseActionRelease = "release"
	leaseActionRollout = "rollout"
	leaseActionSync    = "sync"
	leaseActionPark    = "park"
	leaseActionUnpark  = "unpark"
)

// leaseSavesShown is how many returned copies' saved files a status lists.
const leaseSavesShown = 10

// LeaseInput is the input type for zerops_lease.
type LeaseInput struct {
	Action string `json:"action"`
	Pool   string `json:"pool,omitempty"`
	// Pools is a group acquire: one lease per pool on the branch (DP-17).
	Pools   []string            `json:"pools,omitempty"`
	Branch  string              `json:"branch,omitempty"`
	From    string              `json:"from,omitempty"`
	Base    json.RawMessage     `json:"base,omitempty"`
	Ask     *leaseStartAskInput `json:"ask,omitempty"`
	Combine []int               `json:"combine,omitempty"`
	Place   *leasePlaceInput    `json:"place,omitempty"`
	Repo    string              `json:"repo,omitempty"`
	Lease   string              `json:"lease,omitempty"`
	Discard string              `json:"discard,omitempty"`
	Force   *FlexBool           `json:"force,omitempty"`
}

type leaseStartAskInput struct {
	Likely json.RawMessage `json:"likely"`
	Reason string          `json:"reason"`
	Work   string          `json:"work"`
}

// leasePlaceInput is the agent's placement of new work: grouping
// same-draft:N, separate or unrelated; needs none or change:N.
type leasePlaceInput struct {
	Grouping string `json:"grouping"`
	Needs    string `json:"needs"`
	Work     string `json:"work"`
}

// leaseStartWorkMax bounds the new work's name a start question shows.
const leaseStartWorkMax = 80

// leaseInputSchema is explicit because force is a FlexBool (an agent that
// stringifies booleans must not be bounced by the schema).
func leaseInputSchema() *jsonschema.Schema {
	main := func() *jsonschema.Schema { return &jsonschema.Schema{Type: "string", Enum: []any{"main"}} }
	return objectSchema(map[string]*jsonschema.Schema{
		"action": {Type: "string", Description: "acquire, status, release, rollout, sync, park or unpark."},
		"pool":   {Type: "string", Description: "Pool service hostname. acquire (or pools), rollout: required. status: optional (default every pool)."},
		"pools":  {Type: "array", Items: &jsonschema.Schema{Type: "string"}, Description: "acquire: one lease per pool on the branch, all or none."},
		"branch": {Type: "string", Description: "acquire: required, the branch of your own the lease holds, never main; place, base, from, ask and combine only say where it starts (new work beside an open Draft of this Mate states place). release: every lease of it, all or none; beside lease, the branch that one must hold."},
		"from":   {Type: "string", Description: "acquire: a current Accepted commit in the Mate's repository, or an origin branch outside HQ. Prefer base for the person's choice."},
		"base": {Description: "acquire, beside branch: where branch starts, the person's choice of main or an Accepted version.", AnyOf: []*jsonschema.Schema{
			main(), objectSchema(map[string]*jsonschema.Schema{"change": {Type: "integer"}, "version": {Type: "integer"}}, "change", "version"),
		}},
		"ask": objectSchema(map[string]*jsonschema.Schema{
			"likely": {AnyOf: []*jsonschema.Schema{main(), {Type: "integer"}}, Description: "Use main with nothing-in-common, or the number of the listed change with same-files."},
			"reason": {Type: "string", Enum: []any{"same-files", "nothing-in-common"}},
			"work":   {Type: "string", Description: "The new work's name in a few words, as its change will likely be titled."},
		}, "likely", "reason", "work"),
		"combine": {Type: "array", Items: &jsonschema.Schema{Type: "integer"}, Description: "acquire: combine these open changes of this Mate, each with its current work accepted, on a new branch from main; work that needs an unaccepted Draft states place instead."},
		"place": described("acquire: where new work goes while this Mate has an open Draft in the repository, before its first edit; the answer starts it, adds it to a Draft, or is the person's card.", objectSchema(map[string]*jsonschema.Schema{
			"grouping": {Type: "string", Description: "same-draft:N when the person judges the work together with open Draft N, separate for a Draft of its own, unrelated when it shares nothing with any open Draft."},
			"needs":    {Type: "string", Description: "change:N when the work needs code of change N, else none."},
			"work":     {Type: "string", Description: "The new work's name in a few words, as its change will likely be titled."},
		}, "grouping", "needs", "work")),
		"repo":    {Type: "string", Description: "acquire: https clone URL; default the pool's recorded repository. release: the branch's, if several."},
		"lease":   {Type: "string", Description: "release, sync, park, unpark: the lease alias <pool>-<number> from acquire or status (not a secret)."},
		"force":   flexBoolSchema("release: discard unsaved work only with the refusal's mark and the person's agreement."),
		"discard": {Type: "string", Description: "With force=true, pass the mark from the release refusal once the person agrees to lose the work it names."},
	}, "action")
}

// described gives schema s its description.
func described(description string, s *jsonschema.Schema) *jsonschema.Schema {
	s.Description = description
	return s
}

func leaseStartInput(input LeaseInput) (ops.LeaseStartRequest, error) {
	request := ops.LeaseStartRequest{Combine: input.Combine}
	refuse := func(message string) (ops.LeaseStartRequest, error) {
		return ops.LeaseStartRequest{}, platform.NewPlatformError(platform.ErrInvalidParameter, message,
			"Use the choices in the acquire answer.")
	}
	switch {
	case len(input.Base) != 0:
		if input.Ask != nil || input.Combine != nil {
			return refuse("Choose one of base, place, ask or combine.")
		}
		request.Base = &topology.ChangeVersion{}
		if string(input.Base) != `"main"` {
			var base struct {
				Change  int `json:"change"`
				Version int `json:"version"`
			}
			if err := json.Unmarshal(input.Base, &base); err != nil || base.Change <= 0 || base.Version <= 0 {
				return refuse("Base is main or a change and its Accepted version.")
			}
			request.Base.Number, request.Base.Version = base.Change, base.Version
		}
		if input.Place != nil {
			place, refusal := leasePlaceOf(*input.Place)
			if refusal != "" {
				return refuse(refusal)
			}
			// Beside main alone: whether a change's version is still its newest
			// is what the placement checks and a base does not.
			if place.Grouping == ops.PlaceSameDraft || place.Needs != 0 || request.Base.Number != 0 {
				return refuse("Base stands beside place only where both start from main: base=\"main\" and a place that needs none and joins no Draft. State one of them.")
			}
		}
	case input.Place != nil:
		if input.Ask != nil || input.Combine != nil {
			return refuse("Choose one of base, place, ask or combine.")
		}
		place, refusal := leasePlaceOf(*input.Place)
		if refusal != "" {
			return refuse(refusal)
		}
		request.Place = &place
	case input.Ask != nil:
		if input.Combine != nil {
			return refuse("Choose one of base, ask or combine.")
		}
		ask := ops.LeaseStartAsk{Work: strings.TrimSpace(input.Ask.Work), Reason: input.Ask.Reason}
		if string(input.Ask.Likely) != `"main"` {
			if err := json.Unmarshal(input.Ask.Likely, &ask.Likely); err != nil || ask.Likely <= 0 {
				return refuse("Likely is main or one change number.")
			}
		}
		if ask.Reason != ops.StartSameFiles && ask.Reason != ops.StartNothingInCommon {
			return refuse("Ask needs reason same-files or nothing-in-common.")
		}
		if (ask.Likely == 0 && ask.Reason == ops.StartSameFiles) || (ask.Likely != 0 && ask.Reason == ops.StartNothingInCommon) {
			return refuse("Pair likely main with nothing-in-common, or a listed change number with same-files.")
		}
		if n := utf8.RuneCountInString(ask.Work); n == 0 || n > leaseStartWorkMax || strings.ContainsAny(ask.Work, "\r\n") {
			return refuse("Ask needs work: the new work's name in a few words, on one line.")
		}
		request.Ask = &ask
	}
	return request, nil
}

// leasePlaceNeedsNone is a place's needs for work that needs no change.
const leasePlaceNeedsNone = "none"

// leasePlaceOf reads the agent's placement (LP-PLACE-INPUT); refusal is the
// words refusing one it cannot read, "" for none.
func leasePlaceOf(in leasePlaceInput) (place ops.LeasePlace, refusal string) {
	place = ops.LeasePlace{Work: strings.TrimSpace(in.Work)}
	numberOf := func(s, prefix string) (int, bool) {
		rest, ok := strings.CutPrefix(s, prefix)
		n, err := strconv.Atoi(rest)
		return n, ok && err == nil && n > 0
	}
	switch g := strings.TrimSpace(in.Grouping); g {
	case ops.PlaceSeparate, ops.PlaceUnrelated:
		place.Grouping = g
	default:
		n, ok := numberOf(g, ops.PlaceSameDraft+":")
		if !ok {
			return place, "Place grouping is same-draft:N, separate or unrelated."
		}
		place.Grouping, place.Into = ops.PlaceSameDraft, n
	}
	switch needs := strings.TrimSpace(in.Needs); needs {
	case leasePlaceNeedsNone:
	default:
		n, ok := numberOf(needs, "change:")
		if !ok {
			return place, "Place needs is none or change:N."
		}
		place.Needs = n
	}
	if n := utf8.RuneCountInString(place.Work); n == 0 || n > leaseStartWorkMax || strings.ContainsAny(place.Work, "\r\n") {
		return place, "Place needs work: the new work's name in a few words, on one line."
	}
	return place, ""
}

type leaseStartCandidate struct {
	Number       int     `json:"number"`
	Version      int     `json:"version"`
	Title        string  `json:"title"`
	AuthorUserID *string `json:"authorUserId"`
	AcceptedAt   string  `json:"acceptedAt"`
	// Files and FilesCut answer the agent alone: the card carries neither.
	Files    []string `json:"files,omitempty"`
	FilesCut bool     `json:"filesCut,omitempty"`
}

// startFilesShown is how many paths of a candidate its answer lists.
const startFilesShown = 40

type leaseStartChoices struct {
	Repo       string                `json:"repo"`
	Candidates []leaseStartCandidate `json:"candidates"`
}

func leaseStartOffer(offer *ops.LeaseStartOffer) *mcp.CallToolResult {
	if offer.Into != nil {
		return leaseIntoAnswer(*offer.Into)
	}
	choices := leaseStartChoices{Repo: offer.Repo, Candidates: make([]leaseStartCandidate, 0, len(offer.Candidates))}
	toAgent := offer.Ask == nil
	for _, c := range offer.Candidates {
		choice := leaseStartCandidate{Number: c.Number, Version: c.AcceptedVersion, Title: c.Title, AuthorUserID: c.AuthorUserID, AcceptedAt: c.AcceptedAt}
		if toAgent {
			shown := min(len(c.Files), startFilesShown)
			choice.Files, choice.FilesCut = c.Files[:shown], c.FilesTruncated || shown < len(c.Files)
		}
		choices.Candidates = append(choices.Candidates, choice)
	}
	if offer.Ask == nil {
		return jsonResult(map[string]any{
			"candidates":  map[string]leaseStartChoices{"start": choices},
			"nextActions": `If the person named the starting base, acquire again with base="main" or base={"change":number,"version":version}. Otherwise acquire again with ask and name the new work in a few words as work. A candidate's files are the paths it changes: filesCut means there are more, and no files that they were not counted. For a listed change that touches the same files, give its number as likely and same-files as reason: the person is asked. For unrelated work, give main as likely and nothing-in-common as reason: the lease starts from main without asking anyone.`,
		})
	}
	likely := json.RawMessage(`"main"`)
	if offer.Ask.Likely != 0 {
		likely = strconv.AppendInt(nil, int64(offer.Ask.Likely), 10)
	}
	question := struct {
		ID         string                `json:"id"`
		Repo       string                `json:"repo"`
		Work       string                `json:"work"`
		Candidates []leaseStartCandidate `json:"candidates"`
		Likely     json.RawMessage       `json:"likely"`
		Reason     string                `json:"reason"`
		// Why and Places are the placed card's (LP-PLACE-ANSWERS): an older
		// card draws the candidates and main alone.
		Why    string            `json:"why,omitempty"`
		Places []leaseStartPlace `json:"places,omitempty"`
		// Branch is the new branch the work starts on, which z3 reads as optional.
		Branch string `json:"branch,omitempty"`
	}{ID: rand.Text(), Repo: choices.Repo, Work: offer.Ask.Work, Candidates: choices.Candidates, Likely: likely, Reason: offer.Ask.Reason, Branch: offer.Branch}
	if _, taken := offeredDraftOn(offer); taken {
		question.Branch = ""
	}
	if len(offer.Places) > 0 {
		question.Why = offer.Why
		if intoEndsMerge(offer.Places) {
			question.Why = ops.PlaceWhySetToMerge
		}
		for _, p := range offer.Places {
			question.Places = append(question.Places, leaseStartPlace{Place: p.Place, Change: p.Change, Version: p.Version, Without: p.Without})
		}
	}
	return jsonResult(map[string]any{
		"requested":   map[string]any{"start": question},
		"nextActions": joinNext(offer.Waits, placedCardActions(offer)),
	})
}

// intoEndsMerge is whether every Draft the card offers to add to holds a person's
// Accept, which z3's card says under each such row for the whole card's why. A
// card that mixes them leaves it to the sentence beside it (placedCardActions).
func intoEndsMerge(places []ops.LeaseStartPlace) bool {
	into := false
	for _, p := range places {
		if p.Place == placeInto {
			if !p.EndsAccept {
				return false
			}
			into = true
		}
	}
	return into
}

// offeredDraftOn is the Draft the card offers to add to whose own branch the
// acquire named: no other answer may start there, since a branch that exists
// keeps its start.
func offeredDraftOn(offer *ops.LeaseStartOffer) (ops.LeaseStartPlace, bool) {
	for _, p := range offer.Places {
		if p.Place == placeInto && p.Branch != "" && p.Branch == offer.Branch {
			return p, true
		}
	}
	return ops.LeaseStartPlace{}, false
}

// acceptGoes says what follows the Accept a Draft holds, "" while HQ does not say.
func acceptGoes(wish string) string {
	switch wish {
	case "":
		return ""
	case hq.AcceptAlone:
		return ", and its merge waits for a person"
	}
	return " and merges by itself once its build passes"
}

// placedCardActions tells the agent what to say beside the card and how each
// answer acquires in one call (LP-PLACE-ANSWERS): a card that says adding work
// to a Draft ends its Accept asks nothing again; any other Draft's into is
// placed again, which asks when the person accepted it since the card
// (LP-PLACE-HELD). A card waiting on a Draft's Accept hands that Draft over first.
func placedCardActions(offer *ops.LeaseStartOffer) string {
	answers := `When the answer is main, acquire with base="main". For change:<number>@<version>, acquire with base={"change":number,"version":version}; the version is the one in the answer, which can be newer than the one listed.`
	if p, taken := offeredDraftOn(offer); taken {
		answers += fmt.Sprintf(" For either, acquire a new branch, never %q, which is #%d's.", p.Branch, p.Change)
	}
	var first, into string
	work := "its name in a few words"
	if offer.Ask != nil && offer.Ask.Work != "" {
		work = offer.Ask.Work
	}
	for _, p := range offer.Places {
		switch {
		case p.Place == placeInto:
			if p.EndsAccept {
				into += fmt.Sprintf(" For into:%d, work on #%d's branch %q (the lease that holds it, or acquire branch=%q with no place).", p.Change, p.Change, p.Branch, p.Branch)
				first += fmt.Sprintf("#%d holds a person's acceptance%s. Adding this work to it ends that acceptance, and the person accepts #%d again. ", p.Change, acceptGoes(p.AcceptWish), p.Change)
				continue
			}
			into += fmt.Sprintf(" For into:%d, acquire branch=%q with place={\"grouping\":\"same-draft:%d\",\"needs\":\"none\",\"work\":%q} first, also when a lease holds that branch: it asks again if #%d was accepted since this card.", p.Change, p.Branch, p.Change, work, p.Change)
		case p.Place == placeOn && p.Version == 0:
			first += fmt.Sprintf("This work needs #%d's code, which no Accepted version holds yet. Finish #%d and hand it over now if it is not handed over (%s), so the person can accept it: accept #%d first and this work starts as its own Draft on it, or it goes into #%d. ", p.Change, p.Change, workflow.HandoverCall(fmt.Sprintf("<the copy that holds #%d>", p.Change), p.Branch, ""), p.Change, p.Change)
		}
	}
	if into != "" {
		into += " Hand work added to a Draft over with " + workflow.HandoverAddedCall("<the copy you worked in>", "", "") + "."
	}
	if first == "" {
		return "Say one sentence that you asked where to start in the card, then end your turn. " + answers + into + ops.CardPlace
	}
	return first + "Say that in one sentence; the card asks where the work goes. End your turn. " + answers + into + ops.CardPlace
}

// The places of a placed card (ops.LeaseStartPlace).
const (
	placeInto = "into"
	placeOn   = "on"
	placeMain = "main"
)

// newDraftFromMain names the start a Mate-served acquire takes most often.
const newDraftFromMain = "a new Draft from main"

// leaseStartPlace is one row of the placed card, as z3 draws it.
type leaseStartPlace struct {
	Place   string `json:"place"`
	Change  int    `json:"change,omitempty"`
	Version int    `json:"version,omitempty"`
	Without []int  `json:"without,omitempty"`
}

// leaseIntoAnswer places work into an open Draft of this Mate: it goes on
// that Draft's branch, and its handover says it is added work
// (LP-PLACE-ANSWERS).
func leaseIntoAnswer(into ops.LeaseStartInto) *mcp.CallToolResult {
	return leaseIntoAnswerSaid(into, "")
}

// leaseIntoAnswerSaid is leaseIntoAnswer in a turn serving a Mate's message,
// where served (mateTookWords) says the start was taken without a card and
// the placement is said in the answer (LA-MATE-PRINCIPAL).
func leaseIntoAnswerSaid(into ops.LeaseStartInto, served string) *mcp.CallToolResult {
	say := "Say to the person: "
	if served != "" {
		say = served + " Say in your answer: "
	}
	return jsonResult(map[string]any{
		"placed": map[string]any{"into": into.Number, "branch": into.Branch},
		"nextActions": fmt.Sprintf("%s%s Nothing was acquired on a new branch: work in the lease that holds %q, or acquire branch=%q with place grouping=\"same-draft:%d\". Hand the work over with %s.",
			say, ops.IntoDraftWords(into), into.Branch, into.Branch, into.Number, workflow.HandoverAddedCall("<that lease>", into.Branch, "")),
	})
}

// leaseDeps wires the lease operations: with a mounter (container mode) a
// lease gets its ssh alias and mount (ops.NewLeaseHost); without one the host
// side does nothing. The HQ a repository is recognised on is the container's
// (registerLease sets it from the runtime). A pool's repository is read from
// its ServiceMeta (poolRepository). Each pool keeps ops.LeaseWarmTarget warm
// containers (DP-27).
func leaseDeps(client platform.Client, projectID, stateDir string, swarm ops.SwarmFactory, mounter ops.Mounter, ssh ops.SSHDeployer) ops.LeaseDeps {
	deps := ops.LeaseDeps{Client: client, ProjectID: projectID, StateDir: stateDir, Swarm: swarm, SSH: ssh,
		PoolRepository: poolRepository(stateDir),
		PoolParts:      poolParts(stateDir),
		Warm:           &ops.LeaseWarm{Target: ops.LeaseWarmTarget}}
	if mounter != nil {
		deps.Host = ops.NewLeaseHost(mounter)
	}
	return deps
}

// poolRepository reads the repository a pool's leases are of from the record
// keyed by the pool's hostname, its one store (the stand-up and the HQ wiring
// write it): its RemoteURL, and whether it is wired in HQ. The acquire has
// already resolved the hostname as a pool service, so the record is that
// pool's whether or not it names its DevPool. "" for a pool no record is
// keyed by, or one whose record cannot be read.
func poolRepository(stateDir string) func(pool string) (string, bool) {
	return func(pool string) (string, bool) {
		m, err := workflow.ReadServiceMeta(stateDir, pool)
		if err != nil || m == nil {
			return "", false
		}
		return m.RemoteURL, hqPairWired(m)
	}
}

// poolParts answers which part each dev pool serves, from zcp's pairs: a pool
// pair's dev half → the hostname of its stage, its part's main's preview. A
// Draft's overlay is wired by it (docs/spec-mate.md §2.8e Wiring); pairs that
// cannot be read answer none.
func poolParts(stateDir string) ops.PoolPartsFunc {
	return func() map[string]ops.PoolServes {
		metas, err := workflow.ListServiceMetas(stateDir)
		if err != nil {
			return nil
		}
		parts := map[string]ops.PoolServes{}
		for _, meta := range metas {
			if meta != nil && meta.DevIsPool() && len(meta.Stages) > 0 && meta.Stages[0].Hostname != "" {
				parts[meta.Hostname] = ops.PoolServes{Part: meta.Stages[0].Hostname, Setup: meta.PrimarySetupName, StageSetup: meta.Stages[0].SetupName}
			}
		}
		return parts
	}
}

// leaseToolResult is what zerops_lease returns. It never carries the lease
// string itself.
type leaseToolResult struct {
	Action string          `json:"action"`
	Leases []ops.LeaseView `json:"leases"`
	// Rewired are the other leases of the branch an acquire or a release
	// handed the recomputed sibling overlay (DP-26).
	Rewired []ops.LeaseRewire `json:"rewired,omitempty"`
	// UnreadPools are the pools a status of every pool could not read, each
	// with why; their leases are listed from zcp's records, unverified.
	UnreadPools []ops.LeasePoolUnread `json:"unreadPools,omitempty"`
	// Warm is each pool's warm containers on a status (DP-27).
	Warm []ops.LeasePoolWarm `json:"warm,omitempty"`
	// PoolNotices are what a status says of a pool as a whole: one zcp
	// leases from whose maxContainers runs past its preview ports (PS-17a).
	PoolNotices []ops.LeasePoolNotice `json:"poolNotices,omitempty"`
	// Placed is the placement's one sentence for the person (LP-PLACE-ANSWERS).
	Placed      string                  `json:"placed,omitempty"`
	NextActions string                  `json:"nextActions,omitempty"`
	Envelope    *workflow.StateEnvelope `json:"envelope,omitempty"`
	// Pages are, inside a Mate, the pages line of each lease's part as its
	// checkout describes them (docs/spec-mate.md §2.8g).
	Pages []string `json:"pages,omitempty"`
	// Start is the end of the start this acquire waited for (startEnd).
	Start json.RawMessage `json:"start,omitempty"`
}

// leasePages reads, inside a Mate, the checkout of each lease into the
// Mate's copies and answers its part's pages line; nil outside a Mate.
func leasePages(ctx context.Context, deps ops.LeaseDeps, rt runtime.Info, aliases ...string) []string {
	if !rt.MateEnabled {
		return nil
	}
	var lines []string
	for _, alias := range aliases {
		if line := copyPagesLine(deps.StateDir, alias, ObserveMateCheckout(ctx, deps.SSH, deps.StateDir, alias)); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// viewAliases are the aliases of views, in their order.
func viewAliases(views []ops.LeaseView) []string {
	aliases := make([]string, 0, len(views))
	for _, v := range views {
		aliases = append(aliases, v.Alias)
	}
	return aliases
}

// leaseRolloutToolResult is what zerops_lease action=rollout returns.
type leaseRolloutToolResult struct {
	Action   string                  `json:"action"`
	Rollout  ops.LeaseRolloutView    `json:"rollout"`
	Envelope *workflow.StateEnvelope `json:"envelope,omitempty"`
}

// RegisterLease registers the zerops_lease tool: acquire, status and release
// of a container of a Swarm pool, park and unpark of a lease (DP-28), and
// rollout of the pool, through the pool's orchestrator, and sync of a lease's
// branch to the branch's other leases (DP-24). swarm
// builds the orchestrator client (tests inject a fake or a stub transport).
// mounter (container mode; nil elsewhere) gives a lease its ssh alias and
// mount; ssh runs git inside the leased container (nil: no checkout, no
// release guard and no sync). Every successful result carries the lifecycle envelope,
// computed after the operation so it lists the new lease set (spec-mate §1.3);
// rt is the runtime that envelope is computed for.
func RegisterLease(srv *mcp.Server, client platform.Client, httpClient ops.HTTPDoer, projectID, stateDir string, swarm ops.SwarmFactory, mounter ops.Mounter, ssh ops.SSHDeployer, rt runtime.Info, opts ...LeaseOption) {
	setup := leaseSetup{deps: leaseDeps(client, projectID, stateDir, swarm, mounter, ssh)}
	// A warm clone of a repository on the Mate's HQ is held by a zcp process
	// of its own, as LeaseDepsFor's (DP-32).
	setup.deps.HoldWarmClone = startHeldWarmClone
	for _, opt := range opts {
		opt(&setup)
	}
	registerLease(srv, setup.deps, httpClient, rt, setup.work)
}

// leaseSetup is what LeaseOptions configure: the lease operations' deps, and
// the server's work an acquire's callers pass runs on.
type leaseSetup struct {
	deps ops.LeaseDeps
	work serverWork
}

// LeaseOption configures RegisterLease.
type LeaseOption func(*leaseSetup)

// WithLeaseBackground runs the work a call starts and returns without
// waiting for — the warm policy's creates and clones (DP-27, DP-32), and an
// acquire's callers pass that follows a running one (DP-44) — through spawn,
// which must run it on a goroutine of its own, so its owner can wait for it
// (server.Server.WaitBackground); stopped closes when the owner stops, and
// that work not yet started gives up then.
func WithLeaseBackground(stopped <-chan struct{}, spawn func(func())) LeaseOption {
	return func(s *leaseSetup) {
		s.work = serverWork{stopped: stopped, spawn: spawn}
		s.deps = s.work.leaseDeps(s.deps)
	}
}

func leaseHandoverStep(ctx context.Context, deps ops.LeaseDeps, httpClient ops.HTTPDoer, rt runtime.Info, leases []ops.LeaseView) string {
	if !rt.MateEnabled || len(leases) == 0 {
		return ""
	}
	lease := leases[0]
	target, err := resolveChangeTarget(deps.StateDir, changeAsk{Service: lease.Alias, Verb: changeVerbDescribe})
	if err != nil || target.Branch == "" || target.Branch == hqBase {
		return "Step: unknown: the lease's change was not read."
	}
	hqc, linked := openHQ(httpClient, rt)
	if !linked {
		return "Step: unknown: HQ was not read."
	}
	workcopy := descriptionCopy{name: lease.Alias, root: ops.LeaseWorkDir, branch: target.Branch, lease: true}
	step, _, _ := readHandoverStep(ctx, deps, hqc, target, workcopy, mateStateAsked(rt))
	return "Step: " + step.Words() + "."
}

func acquireLease(ctx context.Context, deps ops.LeaseDeps, httpClient ops.HTTPDoer, rt runtime.Info, work serverWork, taken *takenLeases, input LeaseInput, envelope func(context.Context, ...ops.LeaseView) *workflow.StateEnvelope) (*mcp.CallToolResult, any, error) {
	pools := input.Pools
	switch {
	case input.Pool != "" && pools != nil:
		return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
			"acquire takes pool or pools, not both", "Pass one pool as pool, or every pool of the branch as pools")), nil, nil
	case input.Pool != "":
		pools = []string{input.Pool}
	case len(pools) == 0:
		return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
			"acquire needs pool", "Pass the pool service's hostname as pool, or several as pools")), nil, nil
	}
	request, err := leaseStartInput(input)
	if err != nil {
		return convertError(err), nil, nil
	}
	var join *startJoin
	if rt.MateEnabled {
		var held *mcp.CallToolResult
		if join, held = joinStart(ctx, deps.StateDir, httpClient, rt, pools, input.Branch); held != nil {
			return held, nil, nil
		}
		if join != nil && join.ahead {
			// The branch stands in HQ with the agent's work: no start is chosen.
			request, input.From = ops.LeaseStartRequest{}, ""
			deps.NewApp = true
		}
		// A first ask can arrive while the Mate stands up: its dev copy
		// waits for the pools the stand-up makes, never builds beside it.
		if err := awaitPooledStandup(ctx, mate.StatusFilePath(), standupWaitBound, standupWaitTick); err != nil {
			return join.refused(convertError(err)), nil, nil
		}
	}
	var idle []ops.IdleTake
	acquire := func(start ops.LeaseStartRequest) (ops.LeaseAcquireOutcome, error) {
		out, err := ops.LeaseAcquireStart(ctx, deps, pools, input.Repo, input.Branch, input.From, start)
		for _, take := range out.Took {
			oweTakenLeases(deps.StateDir, take, input.Branch)
		}
		idle = append(idle, out.Took...)
		return out, err
	}
	change, err := acquire(request)
	if err != nil {
		// The refusal names every pool: it does not identify which token failed.
		return join.refused(convertError(withLeaseSSHStderr(err), WithMatePoolCredential(rt.MateEnabled, pools...))), nil, nil
	}
	took, waits := "", change.Waits
	if change.Offer != nil {
		waits = change.Offer.Waits
	}
	if rt.MateEnabled && mateCardOffer(change.Offer) && answersMateAsk() {
		// No person watches a turn that answers a Mate's ask: it takes
		// the likely start in place of the card (LA-MATE-PRINCIPAL). An
		// offer with no ask is the candidates' list, answered as always.
		var answer *mcp.CallToolResult
		change, took, answer, err = mateServedAcquire(change.Offer, acquire)
		if err != nil {
			return join.refused(convertError(withLeaseSSHStderr(err), WithMatePoolCredential(rt.MateEnabled, pools...))), nil, nil
		}
		if answer != nil {
			return answer, nil, nil
		}
	}
	if change.Offer != nil {
		change.Offer.Branch = input.Branch
		return leaseStartOffer(change.Offer), nil, nil
	}
	taken.take(change.Leases)
	if rt.MateEnabled {
		// A live session sharing a lease can refuse its release (DP-35).
		recordLeaseSessions(deps.StateDir, change.Leases)
	}
	joined, started := "", json.RawMessage(nil)
	if rt.MateEnabled && len(change.Leases) != 0 {
		calls := handedCallsOf(ctx)
		joined, started = join.into(ctx, deps.StateDir, calls.codeBase(), change.Leases[0]), calls.startEnd()
	}
	next := joinNext(joined, takenLeaseWords(deps.StateDir, change.Leases), idleTakeWords(idle), mateTookWords(took), waits, leaseAcquireNext(change.Leases, change.Rewired, rt.MateEnabled), leaseOwnRowsNext(ctx, deps, rt.MateEnabled, change.Leases), leaseContainersNext(ctx, deps, rt.MateEnabled, change.Leases), leaseRewireNext(change.Rewired), leaseHandoverStep(ctx, deps, httpClient, rt, change.Leases),
		strings.Join(acquiredCallers(ctx, draftCallersFor(deps, httpClient, rt), work, change.Leases), " "))
	return jsonResult(leaseToolResult{
		Action: input.Action, Leases: change.Leases, Rewired: change.Rewired, Placed: change.Placed,
		// Stamp the dev servers this acquire read into the envelope (DP-30).
		NextActions: next, Envelope: envelope(ctx, change.Leases...), Start: started,
		Pages: leasePages(ctx, deps, rt, viewAliases(change.Leases)...),
	}), nil, nil
}

// registerLease is RegisterLease over deps leaseDeps wired. The warm policy's
// creates and clones run in the background and outlive the call that started
// them (DP-27, DP-32); tests set deps.Warm.Go to wait for them.
func registerLease(srv *mcp.Server, deps ops.LeaseDeps, httpClient ops.HTTPDoer, rt runtime.Info, work serverWork) {
	deps = leaseDepsIn(deps, rt)
	client, projectID, stateDir, swarm := deps.Client, deps.ProjectID, deps.StateDir, deps.Swarm
	taken := newTakenLeases()
	// An acquire that starts a lease's dev servers runs the public-access
	// step zerops_dev_server's start runs, on the lease's pool (§8 O3).
	deps.PublicAccess = leasePublicAccess(client, projectID, stateDir)
	// envelope is the result's lifecycle envelope; read are the views this
	// call read checkouts for, whose activity and unsaved work ride leases[]
	// (the envelope's own lease reader never reads a checkout).
	envelope := func(ctx context.Context, read ...ops.LeaseView) *workflow.StateEnvelope {
		extra := []workflow.EnvelopeOption{workflow.WithLeasesAlwaysRead()}
		if swarm != nil {
			extra = append(extra, workflow.WithLeaseReader(leaseReaderWith(client, projectID, stateDir, swarm, deps.Host, leaseStatusTimeout)))
		}
		if reads := leaseReads(read); len(reads) > 0 {
			extra = append(extra, workflow.WithLeaseActivity(reads))
		}
		return freshEnvelope(ctx, stateDir, client, projectID, rt, extra...)
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name: "zerops_lease",
		Description: "Lease a Swarm pool (swarm@1) container per branch. acquire checks the branch out into /var/www of a clean container <pool>-<number>; " +
			"status lists leases. Release resets or removes a copy. To discard unsaved or unread work, ask first and use force=true with the refusal's discard mark. " +
			"Sync pushes a lease's commits to the branch's other leases; park/unpark stops/starts it, keeping its files; rollout replaces free outdated containers. In-project only.",
		InputSchema: leaseInputSchema(),
		Annotations: &mcp.ToolAnnotations{
			Title:           "Prepare a draft",
			DestructiveHint: boolPtr(true),
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input LeaseInput) (*mcp.CallToolResult, any, error) {
		if stateDir == "" {
			return convertError(platform.NewPlatformError(platform.ErrPrerequisiteMissing,
				"No state directory: leases are recorded under .zcp/state/leases", "Run zcp from the project's working directory")), nil, nil
		}
		if input.Action != leaseActionAcquire && (input.From != "" || len(input.Base) != 0 || input.Ask != nil || input.Combine != nil) {
			return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
				"From, base, ask and combine choose a branch start.", "Pass them with action=acquire.")), nil, nil
		}
		if input.Pools != nil && input.Action != leaseActionAcquire {
			return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
				"pools is for acquire only", "Address one lease by its alias as lease, or one pool as pool")), nil, nil
		}
		switch input.Action {
		case leaseActionAcquire:
			return acquireLease(ctx, deps, httpClient, rt, work, taken, input, envelope)
		case leaseActionStatus:
			status, err := ops.LeaseStatus(ctx, deps, input.Pool)
			if err != nil {
				return convertError(err), nil, nil
			}
			views := status.Leases
			if views == nil {
				views = []ops.LeaseView{}
			}
			kept := ""
			if rt.MateEnabled {
				kept = ops.KeptSaves(stateDir, time.Now(), leaseSavesShown)
			}
			return jsonResult(leaseToolResult{
				Action: input.Action, Leases: views, UnreadPools: status.Unread, Warm: status.Warm, PoolNotices: ops.LeasePoolPreviewNotices(ctx, deps, input.Pool), NextActions: joinNext(takenLeaseWords(stateDir, nil), leaseStatusNext(views, rt.MateEnabled), leaseGroupChanges(stateDir, views, leaseHQState(rt)), kept), Envelope: envelope(ctx, views...),
			}), nil, nil
		case leaseActionRelease:
			// The change on each released branch, as lease status names it
			// (leaseGroupChanges): the Mate's state read once, inside a Mate.
			releasedChanges := func(released []ops.LeaseView) string {
				return leaseReleaseChanges(stateDir, released, leaseHQState(rt))
			}
			discard := ops.LeaseDiscard{Named: input.Discard}
			if f := input.Force.Ptr(); f != nil {
				discard.Asked = *f
			}
			switch {
			case input.Lease == "" && input.Branch != "":
				change, err := releaseLeaseBranch(ctx, deps, input.Repo, input.Branch, discard, taken.acquiredAt)
				if err != nil {
					return convertError(err), nil, nil
				}
				forgetLeaseSessions(stateDir, change.Leases)
				return jsonResult(leaseToolResult{
					Action: input.Action, Leases: append([]ops.LeaseView{}, change.Leases...), Rewired: change.Rewired,
					NextActions: joinNext(leaseEndedNext(change.Ended), leaseReleaseBranchNext(change.Leases, input.Branch, input.Repo), leaseRewireNext(change.Rewired), releasedChanges(change.Leases)), Envelope: envelope(ctx),
				}), nil, nil
			case input.Lease == "":
				return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
					"release needs lease or branch", "Pass the lease alias (<pool>-<number>) as lease, or a branch as branch to release every lease of it; zerops_lease action=status lists them")), nil, nil
			}
			// With lease, branch says which lease the alias must still name.
			by := ops.LeaseReleaseBy{AcquiredAt: taken.acquiredAt(input.Lease), Branch: input.Branch}
			change, err := ops.LeaseReleaseChange(ctx, deps, input.Lease, by, discard)
			if err != nil {
				return convertError(withLeaseSSHStderr(err)), nil, nil
			}
			forgetLeaseSessions(stateDir, change.Leases)
			return jsonResult(leaseToolResult{
				Action: input.Action, Leases: change.Leases, Rewired: change.Rewired, NextActions: joinNext(leaseRewireNext(change.Rewired), releasedChanges(change.Leases)), Envelope: envelope(ctx),
			}), nil, nil
		case leaseActionSync:
			if refusal := leaseSyncInputRefusal(input); refusal != nil {
				return convertError(refusal), nil, nil
			}
			view, err := ops.LeaseSync(ctx, deps, input.Lease)
			if err != nil {
				// A push refused as non-fast-forward names HQ's own push as
				// its cause when it is one: the Mate's state read once.
				err = corePushSyncRefusal(err, stateDir, input.Lease, leaseHQState(rt))
				return convertError(withLeaseSSHStderr(err), WithMatePoolCredential(rt.MateEnabled, leaseSyncSourcePools(rt.MateEnabled, stateDir, input.Lease)...)), nil, nil
			}
			return jsonResult(leaseSyncToolResult{Action: input.Action, Sync: view, NextActions: leaseSyncNext(view, rt.MateEnabled), Envelope: envelope(ctx),
				Pages: leasePages(ctx, deps, rt, syncedAliases(input.Lease, view)...)}), nil, nil
		case leaseActionPark, leaseActionUnpark:
			if refusal := leaseParkInputRefusal(input); refusal != nil {
				return convertError(refusal), nil, nil
			}
			step := ops.LeasePark
			if input.Action == leaseActionUnpark {
				step = ops.LeaseUnpark
			}
			view, err := step(ctx, deps, input.Lease)
			if err != nil {
				return convertError(withLeaseSSHStderr(err)), nil, nil
			}
			return jsonResult(leaseToolResult{
				Action: input.Action, Leases: []ops.LeaseView{view}, NextActions: leaseParkNext(input.Action, view), Envelope: envelope(ctx),
			}), nil, nil
		case leaseActionRollout:
			if input.Pool == "" {
				return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
					"rollout needs pool", "Pass the pool service's hostname as pool")), nil, nil
			}
			view, err := ops.LeaseRollout(ctx, deps, input.Pool)
			if err != nil {
				return convertError(err), nil, nil
			}
			return jsonResult(leaseRolloutToolResult{Action: input.Action, Rollout: view, Envelope: envelope(ctx)}), nil, nil
		default:
			return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("Unknown action %q", input.Action), "action is acquire, status, release, rollout, sync, park or unpark")), nil, nil
		}
	})
}

// leasePublicAccess is an acquire's public-access step for a lease it took
// and started dev servers in: ensurePublicAccessAt on the lease's pool —
// eligibility, intent and the enable-once stamp as ever — with no readiness
// wait (a dev server may still be compiling; verify probes the preview). It
// answers whether the pool's subdomain serves now, and its warnings as a note.
func leasePublicAccess(client platform.Client, projectID, stateDir string) func(context.Context, string) (bool, string) {
	return func(ctx context.Context, alias string) (bool, string) {
		if client == nil {
			return false, ""
		}
		result := &ops.DeployResult{}
		_ = ensurePublicAccessAt(ctx, client, nil, projectID, stateDir, alias, result, nil, func() string { return "" })
		var note string
		if len(result.Warnings) > 0 {
			note = "the pool's public access: " + strings.Join(result.Warnings, "; ")
		} else if result.PublicAccess != nil && result.PublicAccess.Note != "" {
			note = "the pool's public access: " + result.PublicAccess.Note
		}
		return result.SubdomainAccessEnabled, note
	}
}

// idleTakeWords name the changes whose idle copies the acquire released to
// take their place, for the person and with the call that takes a copy again
// (LA-TOOK); "" for none.
func idleTakeWords(idle []ops.IdleTake) string {
	words := make([]string, 0, len(idle))
	for _, t := range idle {
		words = append(words, fmt.Sprintf("Pool %s was full, so zcp released %s of %s: nobody had used it for %s. Tell the person what was released and how to recover any saved files. zerops_lease action=acquire pool=%s branch=%s takes a copy of it again.",
			t.Pool, strings.Join(t.Aliases(), ", "), t.Work, t.Idle, t.Pool, t.Branch))
		if note := t.RecoveryNote(); note != "" {
			words = append(words, note)
		}
	}
	return strings.Join(words, " ")
}

// leaseAcquireNext is what an acquire's result tells the agent to do next:
// who releases each lease, and that a reused one is the lease already held for
// the branch, not a second container. In a Mate zcp releases a Draft's leases
// (releaseAcceptedCopies, releaseSettledLeases); elsewhere the agent does.
// rewired are the branch's other parts' leases, held before this acquire.
func leaseAcquireNext(views []ops.LeaseView, rewired []ops.LeaseRewire, inMate bool) string {
	aliases := make([]string, 0, len(views))
	var reused []string
	for _, v := range views {
		aliases = append(aliases, v.Alias)
		if v.Reused {
			reused = append(reused, v.Alias)
		}
	}
	var next string
	switch {
	case inMate && len(views) == 1:
		next = fmt.Sprintf("%s is yours: zcp releases it when its Draft's accepting build passes, or when the Draft is merged or dropped. Release it yourself only for work you give up: zerops_lease action=release lease=%s.", views[0].Alias, views[0].Alias)
	case inMate:
		next = fmt.Sprintf("%s are yours: zcp releases them when their Draft's accepting build passes, or when the Draft is merged or dropped. Release one yourself only for work you give up: zerops_lease action=release lease=<alias>.", strings.Join(aliases, ", "))
	case len(views) == 1:
		next = fmt.Sprintf("The container is yours until you release it: zerops_lease action=release lease=%s.", views[0].Alias)
	default:
		next = fmt.Sprintf("The containers are yours until you release them, each by its alias: zerops_lease action=release lease=<alias> for %s.", strings.Join(aliases, ", "))
	}
	// A rewire that failed for the leases just taken names them, no other part.
	beside := slices.ContainsFunc(rewired, func(r ops.LeaseRewire) bool { return !slices.Contains(aliases, r.Alias) })
	if inMate && (len(views) > 1 || beside) {
		next += leasePartsCallNext
	}
	if len(reused) > 0 {
		next += fmt.Sprintf(" %s was already held for this branch (reused): the same container, not a second one.", strings.Join(reused, ", "))
	}
	if views[0].Start != nil && !views[0].Reused {
		next += fmt.Sprintf(" Push this branch to HQ with zcp git %s push origin %s before opening its change.", views[0].Alias, views[0].Branch)
	}
	return next + leaseDevServersNext(views) + leaseDraftNext(views) + leaseParkedNext(views) + " zerops_lease action=status shows every lease."
}

// leasePartsCallNext is where one part's call to another is declared, said when
// a branch holds several: a call written elsewhere works in the copy and fails
// in the Preview or in another Mate.
const leasePartsCallNext = " A part calls another through a value in its own pool setup's run.envVariables that names the other's stage (API_URL: http://<stage>:<port>); zcp points it at this branch's copy. Before you add or change one, read zerops_knowledge uri=\"zerops://atoms/develop-dev-pool-mate\", 'A part that calls another'."

// leaseDraftNext names, for each lease an acquire took that runs no preview
// server yet, the port its dev server starts on and the Draft address the
// supervisor forwards to it (LA-DRAFT-PORT); "" when every such lease has one.
func leaseDraftNext(views []ops.LeaseView) string {
	var next strings.Builder
	for _, v := range views {
		if v.Draft == nil || slices.ContainsFunc(v.DevServers, func(s topology.DevServerState) bool { return s.URL != "" }) {
			continue
		}
		address := fmt.Sprintf("its Draft address (zerops_dev_server action=status hostname=%q names it)", v.Alias)
		if v.Draft.URL != "" {
			address = "its Draft address " + v.Draft.URL
		}
		fmt.Fprintf(&next, " %s runs no preview server yet: start its dev server with zerops_dev_server action=start hostname=%q on the app's own port (3000, 5173, 8000, ...), never %d through %d — those are the pool's Draft forwards, and zcp-devsup forwards %s to the server you start.",
			v.Alias, v.Alias, v.Draft.From, v.Draft.To, address)
	}
	return next.String()
}

// leaseDevServersNext names, among the dev servers an acquire read on the
// leases it took (DP-30), the status call for each whose port did not answer
// yet when the acquire ended and the log of each that crashed; "" when every
// one runs or none was read.
func leaseDevServersNext(views []ops.LeaseView) string {
	var starting, crashed []string
	for _, v := range views {
		for _, s := range v.DevServers {
			switch devsup.Status(s.Status) {
			case devsup.StatusStarting:
				starting = append(starting, fmt.Sprintf("zerops_dev_server action=status hostname=%q name=%q", v.Alias, s.Name))
			case devsup.StatusCrashed:
				crashed = append(crashed, fmt.Sprintf("zerops_dev_server action=logs hostname=%q name=%q", v.Alias, s.Name))
			case devsup.StatusRunning, devsup.StatusStopped:
			}
		}
	}
	var next string
	if len(starting) > 0 {
		next += " Dev servers whose port did not answer yet when the acquire ended (still starting) — check each again: " + strings.Join(starting, "; ") + "."
	}
	if len(crashed) > 0 {
		next += " Dev servers that crashed — read why: " + strings.Join(crashed, "; ") + "."
	}
	return next
}

// leaseParkedNext names the parked leases among views and the call that
// starts one (DP-28), "" when none is parked.
func leaseParkedNext(views []ops.LeaseView) string {
	var parked []string
	for _, v := range views {
		if v.State == ops.LeaseStateParked {
			parked = append(parked, v.Alias)
		}
	}
	if len(parked) == 0 {
		return ""
	}
	return fmt.Sprintf(" Parked — its container stopped, its files kept: %s; %s starts one.", strings.Join(parked, ", "), ops.LeaseUnparkCall("<alias>"))
}

// leaseParkInputRefusal refuses a park or unpark that does not name exactly
// one lease by its alias, and nil otherwise.
func leaseParkInputRefusal(input LeaseInput) error {
	switch {
	case input.Lease == "":
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			input.Action+" needs lease", "Pass the lease alias (<pool>-<number>) as lease; zerops_lease action=status lists them")
	case input.Pool != "" || input.Branch != "" || input.Repo != "" || input.Force != nil || input.Discard != "":
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			input.Action+" takes lease alone", "Pass only the lease alias as lease: one lease is parked or unparked at a time")
	}
	return nil
}

// leaseParkNext is what a park or an unpark tells the agent next (DP-28). One
// that found the lease no longer zcp's — the container gone, being deleted,
// free, or another holder's — says the lease ended outside zcp; its note says
// how, and what became of its record, ssh alias and mount (DP-2).
func leaseParkNext(action string, v ops.LeaseView) string {
	if v.State == ops.LeaseStateLost {
		return fmt.Sprintf("%s was not %sed: its lease had ended outside zcp — its note says how, and what zcp did with its record, ssh alias and mount. "+
			"zerops_lease action=acquire pool=%s branch=<your branch> takes a container of your own.", v.Alias, action, v.Pool)
	}
	if v.State == ops.LeaseStateReleased {
		return fmt.Sprintf("%s was not %sed: it was released meanwhile. zerops_lease action=status lists the files zcp saved from it, if any. "+
			"zerops_lease action=acquire pool=%s branch=<your branch> takes a container of your own.", v.Alias, action, v.Pool)
	}
	if action == leaseActionPark {
		return fmt.Sprintf("%s is parked: still yours, its files kept and nothing running. zerops_dev_server, zerops_deploy and zerops_verify refuse it until %s. "+
			"A release still frees it: it starts the container first to check for unsaved work.", v.Alias, ops.LeaseUnparkCall(v.Alias))
	}
	if v.State != ops.LeaseStateHeld {
		return fmt.Sprintf("%s runs again, but not everything came back (its note says what): %s again finishes it.", v.Alias, ops.LeaseUnparkCall(v.Alias))
	}
	return fmt.Sprintf("%s runs again with its files, mounted at /var/www/%s; its supervisor starts the declared dev servers — zerops_dev_server action=status hostname=%q shows them.", v.Alias, v.Alias, v.Alias)
}

// leaseStatusNext is what a status tells the agent of its idle leases (DP-25):
// which they are, that each one's idle says what frees it or what a release
// would lose, what frees a lease by itself, and to ask the person
// before releasing one this conversation did not take — and of its parked
// ones, with the call that starts one (DP-28); "" when none is either.
func leaseStatusNext(views []ops.LeaseView, mate bool) string {
	var idle []string
	for _, v := range views {
		if v.Idle != nil {
			idle = append(idle, v.Alias)
		}
	}
	parked := strings.TrimSpace(leaseParkedNext(views))
	silent := leaseNotAnsweringNext(views)
	if len(idle) == 0 {
		return joinNext(silent, parked)
	}
	freed := "Nothing releases a lease by itself"
	if mate {
		freed = "zcp releases a change's leases once the person has accepted it and it built, or it is merged or dropped, and an idle one whose work is saved elsewhere when an acquire finds its pool full"
	}
	return joinNext(silent, fmt.Sprintf("Idle — nothing has happened in it for a day or more: %s. Each one's idle.next names the release that frees it, or what a release would lose and how to keep it. "+
		"%s: ask the person before releasing one this conversation did not take.", strings.Join(idle, ", "), freed), parked)
}

// leaseNotAnsweringNext names the leases whose container did not answer the
// status read, each with why: a lease that stops answering is reported to the
// person, never waited on (DP-21); "" when every lease read answered.
func leaseNotAnsweringNext(views []ops.LeaseView) string {
	var silent []string
	for _, v := range views {
		if v.NotAnswering != "" {
			silent = append(silent, fmt.Sprintf("%s (%s)", v.Alias, v.NotAnswering))
		}
	}
	if len(silent) == 0 {
		return ""
	}
	return "Leases not answering: " + strings.Join(silent, "; ") + ". Nothing zcp or you run there works meanwhile: tell the person now rather than wait on it or retry in a loop. " +
		"A container at its process limit does not recover by itself while what fills it runs, and restarting its pool restarts every container of it, the other leases' dev servers too."
}

// leaseReleaseBranchNext is what a release of a branch tells the agent when
// a lease of it could not be released: which, and the unforced call that
// releases what is left (a released lease has no record left); "" when every
// lease went.
func leaseReleaseBranchNext(views []ops.LeaseView, branch, repo string) string {
	var failed, dropped []string
	for _, v := range views {
		switch call := v.DropCall(); {
		case call != "":
			dropped = append(dropped, fmt.Sprintf("The container of %s is no longer this lease's, but its record stays: %s drops it.", v.Alias, call))
		case v.Error != "":
			failed = append(failed, v.Alias)
		}
	}
	if len(failed) == 0 {
		return strings.Join(dropped, " ")
	}
	next := fmt.Sprintf("Not released, still held and recorded (each lease's error says why): %s.", strings.Join(failed, ", "))
	if len(dropped) > 0 {
		next += " " + strings.Join(dropped, " ")
	} else if len(failed) < len(views) {
		next += " Every other lease of the branch was released."
	}
	return next + " " + ops.LeaseReleaseBranchCall(branch, repo) + " again releases what is left of the branch."
}

// leaseEndedNext says that a released branch's leases had ended before.
func leaseEndedNext(ended []string) string {
	if len(ended) == 0 {
		return ""
	}
	return "Nothing is left to release: " + strings.Join(ended, "; ") + "."
}

// leaseRewireNext is what the rewire of a branch's other leases tells the
// agent: the note of each lease it could not hand the new overlay, or whose
// servers had not yet restarted under it — each naming the lease and the call
// that sends the overlay again; "" when every one took it.
func leaseRewireNext(rewired []ops.LeaseRewire) string {
	var notes []string
	for _, r := range rewired {
		if r.Note != "" {
			notes = append(notes, r.Note)
		}
	}
	if len(notes) == 0 {
		return ""
	}
	return "Sibling wiring of the branch's other leases needs a look (a release or acquire never waits on it): " + strings.Join(notes, "; ") + "."
}

// joinNext joins the non-empty next-action sentences.
func joinNext(parts ...string) string {
	var kept []string
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, " ")
}

// leaseReads is what a call read of each lease, keyed by alias, for the
// envelope (workflow.WithLeaseActivity): its checkout's activity and unsaved
// work, the dev servers an acquire read, and why its container did not answer;
// a view that carries none of them was not read and is left out.
func leaseReads(views []ops.LeaseView) map[string]workflow.LeaseRead {
	reads := map[string]workflow.LeaseRead{}
	for _, v := range views {
		if v.Activity != nil || v.Unsaved != nil || v.DevServers != nil || v.NotAnswering != "" {
			reads[v.Alias] = workflow.LeaseRead{Activity: v.Activity, Unsaved: v.Unsaved, DevServers: v.DevServers, NotAnswering: v.NotAnswering}
		}
	}
	return reads
}

// withLeaseSSHStderr puts git's stderr from an ssh failure into the error's
// message (withSSHStderr: SSHExecError.Error() drops it). Errors that carry no
// ssh failure pass through.
func withLeaseSSHStderr(err error) error {
	var pe *platform.PlatformError
	var sshErr *platform.SSHExecError
	if !errors.As(err, &pe) || !errors.As(err, &sshErr) {
		return err
	}
	out := *pe
	out.Message = withSSHStderr(pe.Message, sshErr)
	return &out
}

// leaseHQState is lease status's reader of the Mate's own state in HQ, for
// leaseGroupChanges: inside a Mate; nil — never read — outside a Mate.
func leaseHQState(rt runtime.Info) func() hq.MateRead {
	if !rt.MateEnabled {
		return nil
	}
	return mateChangesRead(rt)
}

// mateCardOffer is an offer that draws a person's card: an ask's, not the
// candidates' list an acquire without one answers, nor work into a Draft.
func mateCardOffer(offer *ops.LeaseStartOffer) bool {
	return offer != nil && offer.Ask != nil && offer.Into == nil
}

// answersMateAsk is whether this turn answers another Mate's ask: the
// server writes ZCP_SERVING_FILE before each turn, its second line "ask"
// only then; a turn woken by a Mate's answer, follow-up or notice serves
// its person, who gets the card (MM-SERVING, LA-MATE-PRINCIPAL).
func answersMateAsk() bool {
	turn, named, err := readServingFile(os.LookupEnv(servingFileEnv))
	return err == nil && named && turn.ask
}

// mateServedStart is the start an acquire takes in place of the person's card
// in a run serving a Mate's message (LA-MATE-PRINCIPAL): a new Draft from
// main where the card offers one, else the Draft the work names, else the
// asked likely base. words name it for the answer; false is a card with no
// start to take, whose question goes back in the answer.
func mateServedStart(offer *ops.LeaseStartOffer) (start ops.LeaseStartRequest, words string, ok bool) {
	if offer == nil || offer.Ask == nil {
		return ops.LeaseStartRequest{}, "", false
	}
	if offer.Why == ops.PlaceWhySetToMerge {
		// Work into a Draft that holds a person's Accept ends it, and
		// its card's main names a new Draft its branch never is: the
		// asker chooses.
		return ops.LeaseStartRequest{}, "", false
	}
	if len(offer.Places) > 0 {
		for _, p := range offer.Places {
			if p.Place == placeMain {
				return ops.LeaseStartRequest{Base: &topology.ChangeVersion{}}, newDraftFromMain, true
			}
		}
		for _, p := range offer.Places {
			if p.Place == placeInto {
				return ops.LeaseStartRequest{Place: &ops.LeasePlace{Grouping: ops.PlaceSameDraft, Into: p.Change, Work: offer.Ask.Work}},
					fmt.Sprintf("added to #%d", p.Change), true
			}
		}
		return ops.LeaseStartRequest{}, "", false
	}
	if offer.Ask.Likely == 0 {
		return ops.LeaseStartRequest{Base: &topology.ChangeVersion{}}, newDraftFromMain, true
	}
	for _, c := range offer.Candidates {
		if c.Number == offer.Ask.Likely {
			return ops.LeaseStartRequest{Base: &topology.ChangeVersion{Number: c.Number, Version: c.AcceptedVersion}},
				fmt.Sprintf("a new Draft on #%d's Accepted version %d", c.Number, c.AcceptedVersion), true
		}
	}
	return ops.LeaseStartRequest{}, "", false
}

// mateServedAcquire answers a card's offer in a turn serving a Mate's
// message (LA-MATE-PRINCIPAL): again acquires the likely start; work placed
// into a Draft answers as into, saying it was taken; a start that needs a
// choice sends the question back in the answer. A nil answer is an acquired
// change, with took its start's words.
func mateServedAcquire(offer *ops.LeaseStartOffer, again func(ops.LeaseStartRequest) (ops.LeaseAcquireOutcome, error)) (change ops.LeaseAcquireOutcome, took string, answer *mcp.CallToolResult, err error) {
	start, words, ok := mateServedStart(offer)
	if !ok {
		return ops.LeaseAcquireOutcome{}, "", mateStartQuestion(offer), nil
	}
	change, err = again(start)
	switch {
	case err != nil:
		return ops.LeaseAcquireOutcome{}, "", nil, err
	case change.Offer == nil:
		return change, words, nil, nil
	case change.Offer.Into != nil:
		return ops.LeaseAcquireOutcome{}, "", leaseIntoAnswerSaid(*change.Offer.Into, mateTookWords(words)), nil
	default:
		return ops.LeaseAcquireOutcome{}, "", mateStartQuestion(change.Offer), nil
	}
}

// mateTookWords tell the Mate that answers another Mate where its work
// started, which its answer says (LA-MATE-PRINCIPAL).
func mateTookWords(took string) string {
	if took == "" {
		return ""
	}
	return fmt.Sprintf("This turn serves a Mate's message, so no card asked a person where the work starts: it started as %s, the likely start. Say in your answer which start you took; if another start would change the work, ask in your answer which one the asker wants.", took)
}

// mateStartQuestion is the answer of a run serving a Mate's message where the
// start needs a person's choice: nothing is acquired and no card is drawn;
// the question goes back in the answer (LA-MATE-PRINCIPAL).
func mateStartQuestion(offer *ops.LeaseStartOffer) *mcp.CallToolResult {
	choices := newDraftFromMain
	if offer != nil {
		var named []string
		for _, p := range offer.Places {
			switch p.Place {
			case placeInto:
				named = append(named, fmt.Sprintf("into #%d", p.Change))
			case placeOn:
				named = append(named, fmt.Sprintf("on #%d once it is accepted", p.Change))
			case placeMain:
				named = append(named, newDraftFromMain)
			}
		}
		if len(named) > 0 {
			choices = strings.Join(named, ", ")
		}
	}
	return jsonResult(map[string]any{
		"nextActions": "Nothing was acquired. This turn serves a Mate's message, so no card asks a person, and where this work starts needs a choice (" + choices + "). Ask that question in your answer, and end your turn.",
	})
}
