package tools

import (
	"context"
	"fmt"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// OriginInput is zerops_origin's input. It has no token field: the person
// gives the origin's token to HQ themselves.
type OriginInput struct {
	Action string `json:"action"         jsonschema:"request, or withdraw: take back an ask no longer needed (re-planned, repository retired, asked by mistake)"`
	URL    string `json:"url,omitempty"  jsonschema:"The repository's https address as the person gave it (withdraw: as it was asked), without a token"`
	Repo   string `json:"repo,omitempty" jsonschema:"The HQ repository where the code will live. Use the plan's repository (for one part, its name, such as app) or the dev service's hostname in a project without a pool. For withdraw, name the asked repository or omit repo to withdraw every ask of the address."`
	Why    string `json:"why,omitempty"  jsonschema:"request: one line, why finished work would go back there"`
	Ref    string `json:"ref,omitempty"  jsonschema:"request: the branch or tag the person named, such as develop; omit for the default branch. A url of a branch page (…/tree/develop) gives it too."`
}

type originRequested struct {
	Origin ops.OriginRequest `json:"origin"`
}

type originConnected struct {
	Origin ops.OriginRequest `json:"origin"`
	// Repo is the repository in HQ whose origin it is: Origin.Repo, or another
	// repository of the application already holding it.
	Repo string `json:"repo"`
}

// originWithdrawn is an ask the agent took back (action="withdraw"): Mate
// closes the card of every ask naming Origin.URL — of Origin.Repo alone when
// it names one.
type originWithdrawn struct {
	Origin ops.OriginWithdrawal `json:"origin"`
}

type originAnswer struct {
	Requested *originRequested `json:"requested,omitempty"`
	Connected *originConnected `json:"connected,omitempty"`
	Withdrawn *originWithdrawn `json:"withdrawn,omitempty"`
	// Asked is an ask of the address already open for another repository:
	// one address comes into one repository, so nothing is asked. Its Repo
	// is the repository that open ask names, not one holding the origin.
	Asked *originConnected `json:"asked,omitempty"`
	// Answered is an address outside GitHub, kept in Mate for this repository:
	// the one answer it has, so nothing is asked.
	Answered    *originRequested `json:"answered,omitempty"`
	NextActions string           `json:"nextActions"`
}

// RegisterOrigin registers zerops_origin: a Mate's agent asks the person
// where the code of a repository it came from is kept (docs/spec-mate.md
// §5.10) — on GitHub, which HQ mounts through its GitHub App and mirrors
// both ways, or in Mate, the repository only followed. Either way HQ's git
// is the checkout's origin. Like zerops_env action="request" it writes
// nothing; Mate draws the card and the person picks in HQ.
func RegisterOrigin(srv *mcp.Server, httpClient hq.Doer, projectID, stateDir string) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "zerops_origin",
		Description: "Before a repository's code comes in, ask where it is kept, on GitHub or in Mate; outside GitHub it is recorded, not asked. Use the plan's HQ repository (one part: its name) or the dev hostname without a pool. Mate sends their pick. Never ask for a token. action=withdraw closes the card, not in chat.",
		Annotations: &mcp.ToolAnnotations{Title: "Ask where a repository's code is kept", ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in OriginInput) (*mcp.CallToolResult, any, error) {
		if in.Action == originActionWithdraw {
			return originWithdraw(in, stateDir), nil, nil
		}
		if in.Action != "request" {
			return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("Invalid action %q", in.Action), "Use action=\"request\", or action=\"withdraw\" to take back an ask no longer needed.")), nil, nil
		}
		req, err := ops.NewOriginRequest(in.URL, in.Ref, in.Repo, in.Why)
		if err != nil {
			return convertError(err), nil, nil
		}
		identity := liveHQIdentity()
		client, err := hq.Open(httpClient, identity)
		if err != nil {
			return convertError(causedError(err, platform.ErrPrerequisiteMissing, fmt.Sprintf("HQ could not be addressed, so nothing was asked: %v", err), "")), nil, nil
		}
		if client.ProjectID() != projectID {
			return convertError(platform.NewPlatformError(platform.ErrPrerequisiteMissing, "This Mate's key belongs to another project, so nothing was asked.", "")), nil, nil
		}
		state, err := identity.ReadMate(hq.MatePartApp, hq.MatePartRepos).State()
		var answer originAnswer
		if err == nil {
			answer, err = originAnswerOf(req, state, client, appRepoLists(ctx, client), stateDir)
		}
		if err != nil {
			return convertError(causedError(err, platform.ErrAPIError, fmt.Sprintf("The Mate's state could not be read, so whether %s already has an origin is unknown and nothing was asked: %v. Ask again later.", req.Repo, err), "")), nil, nil
		}
		if err := keepOriginAsk(stateDir, answer); err != nil {
			return convertError(causedError(err, platform.ErrAPIError, fmt.Sprintf("Nothing was asked: the ask could not be recorded, and an ask zcp does not hold would let the repository's first commit land before the code comes in: %v. Ask again.", err), "")), nil, nil
		}
		return jsonResult(answer), nil, nil
	})
}

// originActionWithdraw takes back an ask the agent no longer needs.
const originActionWithdraw = "withdraw"

// originWithdraw answers action="withdraw": the agent no longer needs the
// person's pick of where a repository's code is kept — it re-planned, the
// repository was retired, or it asked by mistake. It ends zcp's record of
// the ask (workflow.EndHQOriginAsk), writes nothing else and asks HQ nothing: Mate closes the card of every ask naming the address — the one
// of repo alone when repo is named — from the answer, so the agent never
// tells the person in chat that a card is outdated (docs/spec-mate.md §5.10).
func originWithdraw(in OriginInput, stateDir string) *mcp.CallToolResult {
	w, err := ops.NewOriginWithdrawal(in.URL, in.Repo)
	if err != nil {
		return convertError(err)
	}
	w.Repo, _ = originRepository(stateDir, w.Repo)
	if err := endOriginAsks(stateDir, w); err != nil {
		return convertError(causedError(err, platform.ErrAPIError, "The ask was not withdrawn: "+err.Error()+". Withdraw it again.", ""))
	}
	which := "every ask naming " + w.URL + " is withdrawn"
	if w.Repo != "" {
		which = fmt.Sprintf("the ask of where %s's code is kept, at %s, is withdrawn", w.Repo, w.URL)
	}
	if !ops.IsGitHubRepository(w.URL) {
		return jsonResult(originAnswer{
			Withdrawn: &originWithdrawn{Origin: w},
			NextActions: "What zcp recorded of " + w.URL + " is taken back: a plan no longer brings its code in, and Mate closes a card still open for it. " +
				"An answer the person gave on a card stays, and its code still comes in. Record it again with action=\"request\" only if its code should come in after all.",
		})
	}
	return jsonResult(originAnswer{
		Withdrawn: &originWithdrawn{Origin: w},
		NextActions: "Nothing was written: " + which + " — Mate closes its card, so there is nothing more to say about it in chat. " +
			"If the person already picked, a message of its own still tells you; ask again with action=\"request\" only if you need their pick after all.",
	})
}

// keepOriginAsk keeps zcp's record of an open ask (workflow.HQOriginAsk) as
// the answer leaves it: written when the person is asked, ended when the
// asked address already is the repository's origin.
func keepOriginAsk(stateDir string, answer originAnswer) error {
	switch {
	case answer.Requested != nil:
		req := answer.Requested.Origin
		return workflow.RecordHQOriginAsk(stateDir, workflow.HQOriginAsk{URL: req.URL, Repo: req.Repo, Ref: req.Ref})
	case answer.Connected != nil:
		return endAnsweredOriginAsk(stateDir, answer.Connected)
	case answer.Answered != nil:
		req := answer.Answered.Origin
		if err := workflow.RecordHQOriginKept(stateDir, workflow.HQOriginAsk{URL: req.URL, Repo: req.Repo, Ref: req.Ref}); err != nil {
			return err
		}
		ask, open, err := workflow.ReadHQOriginAsk(stateDir, req.Repo)
		if err != nil || !open || !topology.SameRepoURL(ask.URL, req.URL) {
			return err
		}
		return workflow.EndHQOriginAsk(stateDir, req.Repo)
	}
	return nil
}

// endAnsweredOriginAsk ends the ask HQ's state shows answered: the address is
// the origin of the repository that ask named, whichever repository asked now.
func endAnsweredOriginAsk(stateDir string, c *originConnected) error {
	ask, open, err := workflow.ReadHQOriginAsk(stateDir, c.Repo)
	if err != nil || !open {
		return err
	}
	if c.Repo == c.Origin.Repo || topology.SameRepoURL(ask.URL, c.Origin.URL) {
		return workflow.EndHQOriginAsk(stateDir, c.Repo)
	}
	return nil
}

// endOriginAsks ends the asks a withdrawal takes back, and what zcp recorded
// without asking: the repository's, or every one naming its address.
func endOriginAsks(stateDir string, w ops.OriginWithdrawal) error {
	if w.Repo != "" {
		// The open ask's branch or tag is kept with the address it names.
		ask, open, err := workflow.ReadHQOriginAsk(stateDir, w.Repo)
		if err != nil {
			return err
		}
		if open && topology.SameRepoURL(ask.URL, w.URL) {
			return letGoOf(stateDir, ask, true)
		}
		return letGoOf(stateDir, workflow.HQOriginAsk{URL: w.URL, Repo: w.Repo}, false)
	}
	asks, err := workflow.HQOriginAsks(stateDir)
	if err != nil {
		return err
	}
	for _, ask := range asks {
		if topology.SameRepoURL(ask.URL, w.URL) {
			if err := letGoOf(stateDir, ask, true); err != nil {
				return err
			}
		}
	}
	kept, err := workflow.HQOriginsKept(stateDir, w.URL)
	if err != nil {
		return err
	}
	for _, k := range kept {
		if !k.Unasked {
			continue
		}
		if err := workflow.RecordHQOriginLetGo(stateDir, workflow.HQOriginAsk{URL: w.URL, Repo: k.Repo}, false); err != nil {
			return err
		}
	}
	return nil
}

// letGoOf ends the ask of ask.Repo and keeps that its address was let go
// of, so a plan whose task names that address is no longer held back by it
// (originNamedFirst). asked: ask is the open ask, its branch or tag exact.
func letGoOf(stateDir string, ask workflow.HQOriginAsk, asked bool) error {
	if asked {
		if err := workflow.EndHQOriginAsk(stateDir, ask.Repo); err != nil {
			return err
		}
	}
	return workflow.RecordHQOriginLetGo(stateDir, ask, asked)
}

// originRepository resolves a pair's hostname to its wired repository. Keep
// the pair for the checkout route when the repository is named before wiring.
func originRepository(stateDir, name string) (string, *workflow.ServiceMeta) {
	if name == "" {
		return "", nil
	}
	pair, _ := workflow.FindServiceMeta(stateDir, name)
	if hqPairWired(pair) {
		return hqRepoNameOf(pair), pair
	}
	return name, pair
}

// outsideGitHubKept is what kept in Mate, the one answer an ask outside
// GitHub has, sends the agent to: HQ holds none of its code, so with a part
// wired the dev copy takes HQ's main and follows the address
// (originFollowed); with none there is no dev copy and nothing in HQ to
// read, so the agent plans first, reading the stack from the address
// itself, into the repository, whose birth lands the address's history as
// main before anything of Mate's own (landHistory).
func outsideGitHubKept(req ops.OriginRequest, route repoRoute, noPart bool) string {
	if !noPart {
		return "take the code from HQ — " + originFromHQ(route) + " — then " + originFollowed(req, route)
	}
	return fmt.Sprintf("no part of the app exists yet for %[1]q, so plan first: read what the code holds from its address itself — its files as %[2]s serves them on the web, never a clone — never guess its stack or ask the person what it is written in, and send the start with its plan, zerops_workflow action=\"start\" workflow=\"bootstrap\" route=\"classic\" repository=%[1]q code=%[2]q. Its birth brings the address's history in as `main` itself, before anything of Mate's own, and the parts' setups ride on a Draft over it: never push that history yourself. Once the parts are born, %[3]s",
		req.Repo, req.URL, originFollowedOnceIn(req, route))
}

// outsideRefWords is what a branch or tag the person named outside GitHub
// means: with no part the birth lands it as main itself, so no branch of
// the agent's own starts from it; with a part, as for originRefWords.
func outsideRefWords(req ops.OriginRequest, route repoRoute, noPart bool) string {
	switch {
	case !noPart:
		return originRefWords(req, route, false, hq.OriginFollowed)
	case req.Ref == "":
		return ""
	}
	return fmt.Sprintf(" The person named %s: the birth brings that branch or tag in as `main`.", "`"+req.Ref+"`")
}

// originWithdrawWords says how an ask is taken back once the agent no
// longer needs the pick: withdrawn, so Mate closes its card — never said in
// chat to be outdated. Kept in Mate is the person's answer, never a
// withdrawal: HQ's record of the follow ends the ask (awaitOriginAnswer).
func originWithdrawWords(req ops.OriginRequest) string {
	return fmt.Sprintf("Should you no longer need their pick — re-planned, the repository gone, asked by mistake — withdraw it (`zerops_origin action=\"withdraw\" url=%[1]q repo=%[2]q`): Mate closes its card; never say in chat that it is outdated.", req.URL, req.Repo)
}

// originAnswerOf answers a checked request from the Mate's state in HQ:
// connected when the asked address already is the origin of the asked
// repository, or of another one of the application; answered for an address
// outside GitHub, which is kept in Mate and nowhere else; else asked. An error
// when the state's application or repositories were not read: whether the
// address already is an origin is then unknown. remotes reads the
// application's repositories with their remotes now (nil: unread), for a
// realignment the connected repository needs (connectedGitHub).
func originAnswerOf(req ops.OriginRequest, state hq.MateState, hqc hq.Client, remotes func(app string) ([]hq.AppRepo, error), stateDir string) (originAnswer, error) {
	app, err := state.App()
	if err != nil {
		return originAnswer{}, err
	}
	repos, err := state.Repos()
	if err != nil {
		return originAnswer{}, err
	}
	repo, pair := originRepository(stateDir, req.Repo)
	req.Repo = repo
	appID := ""
	if app != nil {
		appID = *app
	}
	route := repoDevHost(stateDir, appID, repo)
	// No part wired to the repository and no checkout of it: there is no dev
	// copy to take its code into yet, so the code HQ holds is read from HQ.
	noPart := pair == nil && route.host == "" && !route.leased()
	if route.host == "" && !route.leased() {
		switch {
		case pair == nil:
			route.host = repo
		case pair.DevIsPool():
			route.pool = pair.Hostname
		default:
			route.host = pair.Hostname
		}
	}
	holder, origin := originHolder(req, repos)
	if holder != "" && !origin.Lost() {
		connected := &originConnected{Origin: req, Repo: holder}
		now, works := connectedGitHub(hqc, remotes, appID, holder, &origin, route, mergeGuidanceOf(hq.HeardState(state)))
		if !works && req.Ref != "" {
			// Work cut from main would stand in for the branch asked for.
			of := ""
			if holder != req.Repo {
				of = fmt.Sprintf(", not of %s: never bring the same code into a second repository", req.Repo)
			}
			return originAnswer{Connected: connected,
				NextActions: fmt.Sprintf("Nothing was asked: %s is already the origin of %s in HQ%s. Never ask for a token. %q cannot be fetched from GitHub now, so start no work from another branch in its place.%s Ask for %q again once its GitHub connection works: only then can it be fetched from there.",
					req.URL, holder, of, req.Ref, now, req.Ref)}, nil
		}
		if holder == req.Repo {
			return originAnswer{Connected: connected,
				NextActions: fmt.Sprintf("Nothing was asked: %s is already the origin of %s in HQ. %sTake its code first, and never ask for a token: %s. %s%s",
					req.URL, holder, originNoPartWords(holder, noPart, true), originFromHQ(route), originKept(req, origin.Mode, route, mergeGuidanceOf(hq.HeardState(state)))+originRefWords(req, route, origin.Mode != hq.OriginOnGitHub, origin.Mode), now)}, nil
		}
		return originAnswer{Connected: connected,
			NextActions: fmt.Sprintf("Nothing was asked: %s is already the origin of %s in HQ, not of %s. Its code lives in %s: work there, and plan your parts into repository %q — never bring the same code into a second repository, and never ask for a token: %s.",
				req.URL, holder, req.Repo, holder, holder, originFromHolder(holder, appID, stateDir)) + originRefWords(req, repoDevHost(stateDir, appID, holder), true, origin.Mode)}, nil
	}
	asked, err := workflow.OtherHQOriginAsk(stateDir, req.Repo, req.URL)
	if err != nil {
		return originAnswer{}, err
	}
	if asked.Repo != "" {
		owner, _ := state.Repo(asked.Repo)
		if owner != nil && owner.Origin.Lost() && topology.SameRepoURL(owner.Origin.URL, asked.URL) {
			return originAnswer{Asked: &originConnected{Origin: req, Repo: asked.Repo},
				NextActions: fmt.Sprintf("The request to reconnect %[1]s, for repository %[2]q, is open. To use the address for another repository, withdraw it (`zerops_origin action=\"withdraw\" url=%[1]q repo=%[2]q`) and ask again.", asked.URL, asked.Repo)}, nil
		}
		return originAnswer{Asked: &originConnected{Origin: req, Repo: asked.Repo},
			NextActions: fmt.Sprintf("Nothing was asked: an ask of where the code at %[1]s is kept, for repository %[2]q, is open, and one address comes into one repository. Plan your parts into repository %[2]q and wait for that answer, which a message of its own brings — never ask for the same code in %[3]q, which would bring one history into two repositories.%[4]s Should that ask be answered already, asked in another conversation, or %[2]q be the wrong repository for it, withdraw it (`zerops_origin action=\"withdraw\" url=%[1]q repo=%[2]q`) and ask again.",
				asked.URL, asked.Repo, req.Repo, originAskedRefWords(asked, req))}, nil
	}
	if origin.Lost() {
		return originAnswerStopped(req, gitHubOf(remotes, appID, holder, &origin).Say()), nil
	}
	if !ops.IsGitHubRepository(req.URL) {
		return originAnswerOutside(req, repos, route, noPart, stateDir)
	}
	return originAnswer{
		Requested: &originRequested{Origin: req},
		NextActions: fmt.Sprintf("Now waiting on the person: Mate asks where the code of %[2]s is kept — on GitHub at %[1]s, or in Mate, only following it. Tell them in one sentence why, and nothing about how they pick. Never ask for a token in the chat. A message of its own tells you what they picked. %[8]sEither way take the code from HQ first: %[3]s. %[4]s Which they picked, that message says; kept on GitHub, send this same request again before you work on it — its answer says how to take the code and, should GitHub's and HQ's `main` differ, the one change that brings them back in step. %[5]s %[6]s %[7]s End your turn.",
			req.URL, req.Repo, originFromHQ(route), originMainFromGitHub, "Kept on GitHub: "+originOnGitHubFrom(route, mergeGuidanceOf(hq.HeardState(state)), originGitHubStart(req)), originInMate(req, route, true),
			originWithdrawWords(req)+originRefWords(req, route, false, ""), originNoPartWords(req.Repo, noPart, false)) + originStoppedElsewhere(req, repos) + ops.CardPlace,
	}, nil
}

// originStoppedElsewhere names the other repository whose stopped connection
// still has the address: HQ keeps one GitHub repository to one connection.
func originStoppedElsewhere(req ops.OriginRequest, repos []hq.MateRepo) string {
	for _, r := range repos {
		if r.Name != req.Repo && r.Origin.Lost() && topology.SameRepoURL(r.Origin.URL, req.URL) {
			return fmt.Sprintf(" HQ still holds the stopped connection of %[1]s to this address. If it is the same GitHub repository, HQ refuses it for %[2]s until a person disconnects it from %[1]s in Mate; to reconnect it there instead, withdraw this ask and send it with repo=%[1]q.", r.Name, req.Repo)
		}
	}
	return ""
}

func originAnswerStopped(req ops.OriginRequest, why string) originAnswer {
	stopped := fmt.Sprintf("HQ cannot reach %s on GitHub now, where the code of %s is kept: %s.", req.URL, req.Repo, why)
	return originAnswer{Requested: &originRequested{Origin: req},
		NextActions: fmt.Sprintf("%s Tell the person so in one sentence, and never ask for a token in the chat. "+
			"A message of its own tells you once HQ reaches it; then send this same request again before you work on the code. Until then HQ takes nothing new from GitHub and puts nothing there, and a plan for %[2]s waits. "+
			"To go on without it, withdraw the ask (`zerops_origin action=\"withdraw\" url=%[3]q repo=%[2]q`) and send the plan: its parts go to the Draft. End your turn.",
			stopped, req.Repo, req.URL) + ops.CardPlace}
}

// gitHubOf is how repo of app stands with GitHub, read now; origin alone answers
// where the list does not read.
func gitHubOf(remotes func(app string) ([]hq.AppRepo, error), app, repo string, origin *hq.RepoOrigin) hq.GitHubAnswer {
	var listed []hq.AppRepo
	if remotes != nil && app != "" {
		listed, _ = remotes(app)
	}
	return hq.GitHubIn(listed, repo, origin)
}

// gitHubStopped is whether merging in repo of app waits for its connection to
// GitHub to be restored (gitHubOf), false for one whose code is not kept there.
func gitHubStopped(remotes func(app string) ([]hq.AppRepo, error), app, repo string, origin *hq.RepoOrigin) bool {
	return origin != nil && origin.Mode == hq.OriginOnGitHub && gitHubOf(remotes, app, repo, origin).Stands == hq.GitHubStopped
}

// appRepoLists reads an application's repositories with their connections from
// hqc, each application's once.
func appRepoLists(ctx context.Context, hqc hq.Client) func(app string) ([]hq.AppRepo, error) {
	type list struct {
		repos []hq.AppRepo
		err   error
	}
	read := map[string]list{}
	return func(app string) ([]hq.AppRepo, error) {
		l, ok := read[app]
		if !ok {
			callCtx, cancel := context.WithTimeout(ctx, hqCallTimeout)
			defer cancel()
			l.repos, l.err = hqc.Once().AppRepos(callCtx, app)
			read[app] = l
		}
		return l.repos, l.err
	}
}

// mateRepoLists is appRepoLists over the connection the Mate's state is read on
// (hqIdentity), nil where the container names no HQ.
func mateRepoLists(ctx context.Context, rt runtime.Info) func(app string) ([]hq.AppRepo, error) {
	var doer hq.Doer = httpc.ByContext()
	if rt.HQ != nil && rt.HQ.HTTP != nil {
		doer = rt.HQ.HTTP
	}
	hqc, err := hq.Open(doer, hqIdentity(rt))
	if err != nil {
		return nil
	}
	return appRepoLists(ctx, hqc)
}

// outsideHolder is the repository, other than repository, that an address
// outside GitHub kept for these already comes into, nil for none. A person's
// answer cannot be withdrawn, so it holds the address only while its
// repository is among the application's.
func outsideHolder(kept []workflow.HQOriginKept, repos []hq.MateRepo, repository string) *workflow.HQOriginKept {
	for i, k := range kept {
		if k.Repo != repository && (k.Unasked || slices.ContainsFunc(repos, func(r hq.MateRepo) bool { return r.Name == k.Repo })) {
			return &kept[i]
		}
	}
	return nil
}

// originAnswerOutside answers a request for an address outside GitHub: kept
// in Mate for req's repository, or the other repository it already comes into.
func originAnswerOutside(req ops.OriginRequest, repos []hq.MateRepo, route repoRoute, noPart bool, stateDir string) (originAnswer, error) {
	kept, err := workflow.HQOriginsKept(stateDir, req.URL)
	if err != nil {
		return originAnswer{}, err
	}
	if k := outsideHolder(kept, repos, req.Repo); k != nil {
		next := fmt.Sprintf("Nothing was recorded for %[3]q: the code at %[1]s already comes into repository %[2]q, and one address comes into one repository. Plan your parts into %[2]q.", req.URL, k.Repo, req.Repo)
		if k.Unasked {
			next += fmt.Sprintf(" If that is the wrong repository for it and its code is not in yet, withdraw it (`zerops_origin action=\"withdraw\" url=%[1]q repo=%[2]q`) and send this request again.", req.URL, k.Repo)
		}
		return originAnswer{Asked: &originConnected{Origin: req, Repo: k.Repo}, NextActions: next}, nil
	}
	other, open, err := workflow.ReadHQOriginAsk(stateDir, req.Repo)
	if err != nil {
		return originAnswer{}, err
	}
	held := ""
	if open && other.URL != "" && !topology.SameRepoURL(other.URL, req.URL) {
		held = fmt.Sprintf(" First: an ask of where %[1]s is kept is still open for %[2]q and holds its plan. Withdraw it if that code should not come in: `zerops_origin action=\"withdraw\" url=%[1]q repo=%[2]q`.", other.URL, req.Repo)
	}
	return originAnswer{Answered: &originRequested{Origin: req},
		NextActions: fmt.Sprintf("Nothing is asked: outside GitHub there is one answer, so %[1]s is kept in Mate for repository %[2]q: only followed, never pushed to. That is final and no message brings it, so go on with it now, never ask the person about it, and tell them in one sentence that its code comes into Mate. HQ records nothing for an address outside GitHub and holds none of its code, so no Owner or Admin records anything and `zcp repo` never reads it; only a public one can be fetched, and never ask for a token in the chat. If the code is still to come in, %[3]s.%[4]s If the address or the repository is wrong, take it back before its code comes in: `zerops_origin action=\"withdraw\" url=%[1]q repo=%[2]q`.%[5]s",
			req.URL, req.Repo, outsideGitHubKept(req, route, noPart), outsideRefWords(req, route, noPart), held)}, nil
}

// originAskedRefWords tells, when the open ask names another branch or tag
// than req, that its card brings that one: a ref differing is reconciled by
// asking again, never dropped silently.
func originAskedRefWords(asked workflow.HQOriginAsk, req ops.OriginRequest) string {
	if asked.Ref == req.Ref {
		return ""
	}
	name := func(ref string) string {
		if ref == "" {
			return "the default branch"
		}
		return fmt.Sprintf("%q", ref)
	}
	return fmt.Sprintf(" That ask brings %s, not %s you asked for: if you need %s, withdraw it and ask again naming it.", name(asked.Ref), name(req.Ref), name(req.Ref))
}

// originNoPartWords is, for a repository no part is wired to yet, how its
// code is read before a dev copy exists: zcp reads HQ's main itself, so the
// parts are planned from the code, never from a guess. held: HQ holds the
// code now; else once the person picked. "" where a part exists.
func originNoPartWords(repo string, noPart, held bool) string {
	if !noPart {
		return ""
	}
	when := "Once they picked, HQ holds the code"
	if held {
		when = "HQ holds its code"
	}
	return fmt.Sprintf("%s and no part of the app exists yet, so there is no dev copy to take it into: read it from HQ with `zcp repo %[2]s` (its files) and `zcp repo %[2]s <path>…` (a file or a folder), plan the parts from what it holds with zerops_workflow action=\"start\" workflow=\"bootstrap\" route=\"classic\" — never guess its stack or ask the person what it is written in — and take the code as below in the dev copy bootstrap makes. ", when, repo)
}

// connectedGitHub is what the answer for a repository kept on GitHub adds, read
// now, and whether a fetch from GitHub can be offered: that its connection
// stopped, or the one change that brings GitHub's default branch and HQ's `main`
// back in step when they diverged (divergedWords) — as a `main`
// Mate seeded before the connect and the GitHub repository's own do: the
// agent asks again once the person connected it, and this answer, not a
// later pass, is where it hears so. "" in step or outside GitHub; a read HQ did
// not answer says develop's start tells it.
func connectedGitHub(hqc hq.Client, remotes func(app string) ([]hq.AppRepo, error), app, repo string, origin *hq.RepoOrigin, route repoRoute, guide mergeGuidance) (string, bool) {
	if origin.Mode != hq.OriginOnGitHub || remotes == nil || app == "" {
		return "", true
	}
	listed, err := remotes(app)
	if err != nil {
		return " Whether GitHub's default branch and HQ's `main` are in step did not read: start develop, which says so and how to bring them back in step.", false
	}
	github := hq.GitHubIn(listed, repo, origin)
	switch github.Stands {
	case hq.GitHubStopped, hq.GitHubOff:
		if github.Fetches() {
			return fmt.Sprintf(" Merging waits: %s.", github.Say()), true
		}
		return fmt.Sprintf(" HQ cannot reach it on GitHub now: %s.", github.Say()), false
	case hq.GitHubUnknown:
		return "", false
	case hq.GitHubWorks:
	}
	for _, r := range listed {
		if r.Name == repo && r.Remote.DivergedSince != "" {
			words, _ := divergedWords(hqc, app, repo, route, r.Remote.URL, r.Remote.DivergedSince, guide)
			return " " + words, true
		}
	}
	return "", true
}

// originMainFromGitHub is what connecting a GitHub repository does to its
// repository in HQ: HQ follows GitHub and takes the repository's `main` from
// it in place of the one initial commit HQ made `main` with, so `main` starts
// as GitHub's own and its history gains no commit of HQ's. The agent's own
// setup follows as an ordinary change, pushed to HQ, which HQ merges on
// GitHub by squash.
const originMainFromGitHub = "Connected, HQ takes the repository's `main` from GitHub, so `main` starts as GitHub's `main`: never clone it in and merge it, and never merge HQ's initial commit into its history; " +
	"your own setup goes in after it, as an ordinary change on a branch cut from that `main` — on GitHub a pull request, merged by squash."

// originAsItsOwnBranch is how code HQ takes from no origin comes in: its
// history, put on a branch by onto (a git command's arguments), pushed
// exactly as it is and its change opened from that
// branch — merged, HQ makes that history `main`. It is never merged or
// rebased onto the initial commit HQ made `main` with, which would leave
// `main` holding commits its origin never had.
func originAsItsOwnBranch(route repoRoute, onto ...string) string {
	return fmt.Sprintf("its history goes in exactly as it is, as a branch of its own (%s) "+
		"on which you open a draft with `zerops_workflow action=\"open-change\" branch=\"<branch>\" title=\"<what it brings in>\"`. "+
		"HQ makes that history `main` on merge. Never merge or rebase it onto `main`'s initial commit, or merge that commit into it"+
		", and never copy its files into a new commit: a copy drops that history and leaves `main` sharing none with its origin",
		route.git(append(onto, "push origin <branch>")...))
}

// originGitWhere names the checkout for the origin guidance. Classic
// guidance names its hostname in the git commands.
func originGitWhere(route repoRoute) string {
	if route.leased() {
		return route.where()
	}
	return "in its dev service"
}

// originKept is what the way HQ says the person keeps a connected origin's
// code means for the pair's checkout.
func originKept(req ops.OriginRequest, mode string, route repoRoute, guide mergeGuidance) string {
	switch {
	case !ops.IsGitHubRepository(req.URL):
		return "It is only followed: " + originFollowed(req, route) + "; only a public one can be fetched."
	case mode == hq.OriginOnGitHub:
		return "Kept on GitHub: " + originOnGitHubFrom(route, guide, originGitHubStart(req))
	}
	return originInMate(req, route, false)
}

// originFetchOnto puts the code of remote (an address or a remote's name) on
// a branch of the agent's own: the branch or tag the person named, fetched
// by that name (git resolves either), else the remote's default branch
// (HEAD); its branch is cut from FETCH_HEAD and checked out.
func originFetchOnto(req ops.OriginRequest, remote string) []string {
	if req.Ref != "" {
		return []string{"fetch " + remote + " " + req.Ref, "checkout -b <branch> FETCH_HEAD"}
	}
	return []string{"fetch " + remote + " " + symbolicHeadRef, "checkout -b <branch> FETCH_HEAD"}
}

// originOnGitHub is how a repository whose code is kept on GitHub is worked
// on in its checkout. Its origin is its
// repository in HQ, which mirrors GitHub both ways — the wiring keeps it
// there (hqPairOrigin), never GitHub, never a second remote; work goes on a
// branch of the agent's own, pushed to origin, and its change is opened
// after the push. HQ alone pushes to GitHub: it puts the change's branch
// there and opens its pull request, the person merges it in Mate — or, in
// an application that limits who merges (limited), someone who may there —
// and `zcp git` refuses a push to GitHub (docs/spec-mate.md §6.8) — so
// neither the agent's own pull request nor its own push there is where the
// work ends.
func originOnGitHub(route repoRoute, guide mergeGuidance) string {
	return originOnGitHubFrom(route, guide, []string{"checkout -b <branch> origin/" + hqBase})
}

// originGitHubStart is where the agent's own branch of a repository kept on
// GitHub starts: the branch or tag the person named, fetched by GitHub's
// address (HQ's mirror holds GitHub's default branch alone), else HQ's main.
func originGitHubStart(req ops.OriginRequest) []string {
	if req.Ref != "" {
		return originFetchOnto(req, req.URL)
	}
	return []string{"checkout -b <branch> origin/" + hqBase}
}

// originOnGitHubFrom is originOnGitHub with the agent's branch cut by start.
func originOnGitHubFrom(route repoRoute, guide mergeGuidance, start []string) string {
	return fmt.Sprintf("the checkout's origin is its repository in HQ, which mirrors GitHub both ways — ZCP keeps it there: never point origin at GitHub and never add GitHub as a remote. "+
		"Work on it %s as on any repository: %s, a branch of your own (%s), commit, %s, and open a draft with `zerops_workflow action=\"open-change\" branch=\"<branch>\" title=\"<what it does>\"`. "+
		"Once the change has an accepted version, HQ alone puts that branch on GitHub and opens its pull request there. %s "+
		"Never push to GitHub — HQ alone does, and `zcp git` refuses it. Never push `main` and never force-push: `main` moves only by a merge, and GitHub's default branch with it.",
		originGitWhere(route), route.git("fetch origin"), route.git(start...), route.git("push origin <branch>"),
		sentenceOf(guide.who()+" merges the accepted work in Mate")+guide.note())
}

// originFollowStarters says whose pick HQ records as a follow.
const originFollowStarters = "Anyone who works on the application may start it for a public repository, or for a private one that a project they work on already holds; any other private one waits for an Owner or Admin of the application."

// originInMate keeps HQ the checkout's origin and follows the repository.
// asking: the answer to an ask the person is put to now, whose follow HQ
// records with the asked branch, so HQ brings that code in as main itself
// and the agent branches from main, never bringing it in as a branch of its
// own. An origin HQ already follows names no branch in HQ's state, so its
// main is said to be the branch HQ follows, no more.
func originInMate(req ops.OriginRequest, route repoRoute, asking bool) string {
	main := "HQ's main is the branch HQ follows. "
	if asking {
		main = "it holds once HQ records the follow. " + originFollowStarters + " Until it is recorded nothing comes in, whatever a message says: where HQ refused the person, tell them, if they ask, that an Owner or Admin of the application answers the same question — never that the code is kept in Mate. Recorded, HQ brings the code in as main itself — the branch the person named, else the default branch — so take it from HQ as above and cut your own branch from main; never push that code as a branch of its own or copy its files in. "
	}
	return "Kept in Mate: " + main + "HQ stays the origin and GitHub is only followed — " + originFollowed(req, route) +
		"; a private one is read with HQ's read token for it, and when HQ holds none, say so."
}

// originFollowed adds the repository as a fetch-only `upstream` beside HQ's
// origin in the checkout. A push to it is refused by git itself. A
// GitHub one is fetched through `zcp git`, which zcp answers for the
// repository's origin with HQ's read token for a private one when HQ holds
// one, and HQ takes its `main` itself; one elsewhere first comes in as a
// branch of its own (originAsItsOwnBranch), its new work merged only once
// `main` shares its history. Its code is fetched by name — the asked branch
// or tag, else the remote's HEAD — and taken from FETCH_HEAD, never from a
// remote-tracking `upstream/main`: an origin's default branch may be master
// or trunk.
func originFollowed(req ops.OriginRequest, route repoRoute) string {
	if ops.IsGitHubRepository(req.URL) {
		return originFollowedOnceIn(req, route)
	}
	where, follow, merge := originFollowGit(req, route)
	// HQ takes `main` from GitHub alone: a repository followed elsewhere
	// first comes in as a branch of its own.
	onto := originFetchOnto(req, "upstream")
	return fmt.Sprintf("%s: %s; "+
		"while `main` still holds only HQ's initial commit, %s; after that, take its new work in on a branch of your own with %s",
		where, follow, originAsItsOwnBranch(route, onto...), merge)
}

// originFollowedOnceIn is originFollowed where `main` already holds the
// repository's history: its new work is only merged in.
func originFollowedOnceIn(req ops.OriginRequest, route repoRoute) string {
	where, follow, merge := originFollowGit(req, route)
	return fmt.Sprintf("%s: %s, and take its new work in on a branch of your own with %s", where, follow, merge)
}

// originFollowGit is where a followed repository's git runs, the commands
// that add it as the fetch-only `upstream`, and those that merge its new work.
func originFollowGit(req ops.OriginRequest, route repoRoute) (where, follow, merge string) {
	ref := req.Ref
	if ref == "" {
		ref = symbolicHeadRef
	}
	return originGitWhere(route),
		route.git("remote add upstream "+req.URL, "remote set-url --push upstream no_push"),
		route.git("fetch upstream "+ref, "merge FETCH_HEAD")
}

// originRefWords is, for an ask naming a branch or tag, what it means for the
// work: it is the code the person asked for, so the agent's own branch starts
// from it, never from main — fetched by the origin's own address, whichever
// way the code is kept: HQ's mirror of a GitHub repository holds its default
// branch alone, and a tag is no remote branch. "" for the default branch.
func originRefWords(req ops.OriginRequest, route repoRoute, steps bool, mode string) string {
	if req.Ref == "" {
		return ""
	}
	ref := "`" + req.Ref + "`"
	if ops.IsGitHubRepository(req.URL) {
		if mode == "" && !steps {
			return fmt.Sprintf(" The person named %s: that branch or tag is the code they asked for. Kept in Mate, HQ brings it in as main itself, so your own branch starts from main; kept on GitHub, your own branch starts from it, never from main, as the steps above cut it. Either way your setup goes in as commits on top of it.", ref)
		}
	}
	if !steps {
		return fmt.Sprintf(" The person named %s: that branch or tag is the code they asked for, so your own branch starts from it, never from main, as the steps above cut it; your setup goes in as commits on top of it.", "`"+req.Ref+"`")
	}
	return fmt.Sprintf(" The person named %[1]s: that branch or tag is the code they asked for, so your own branch starts from it, never from main — fetch it by the repository's address, which zcp answers with HQ's read token for a private one, and cut your branch from what came (%[2]s); your setup goes in as commits on top of it.",
		"`"+req.Ref+"`", route.git(originFetchOnto(req, req.URL)...))
}

// A stopped connection keeps its last address even when another repository takes it.
func originSelects(origin *hq.RepoOrigin, url string) bool {
	return origin != nil && !origin.Lost() && topology.SameRepoURL(origin.URL, url)
}

func originHolder(req ops.OriginRequest, repos []hq.MateRepo) (string, hq.RepoOrigin) {
	holder, held := "", hq.RepoOrigin{}
	for _, repo := range repos {
		if repo.Name == req.Repo && repo.Origin != nil && topology.SameRepoURL(repo.Origin.URL, req.URL) {
			return repo.Name, *repo.Origin
		}
		if holder == "" && originSelects(repo.Origin, req.URL) {
			holder, held = repo.Name, *repo.Origin
		}
	}
	return holder, held
}

// originFromHQ takes the code of the checkout's origin into the checkout
// (originTake).
func originFromHQ(route repoRoute) string { return originTake(route, "fetch origin main") }

// originTake runs fetch — a git fetch's arguments — in the checkout
// through `zcp git` and takes the fetched main in. Taken onto an untouched
// repository, main is the origin's own history and shares nothing with HQ's
// seed, so a checkout holding only the seed — one commit of the empty tree,
// as the wiring cut it — moves onto it (`reset --keep` refuses rather than
// overwrite a file in the way); a checkout with work sharing history with it
// merges it in; work sharing none stays on a branch named after its commit
// and the checkout moves onto main — two unrelated histories are never
// joined. Each read the decision rests on is an assignment chained with &&,
// so a `zcp git` that fails — ssh, a restarting service — stops the chain
// before anything is decided; a merge-base that fails for any reason but "no
// common history" (its status 1) decides nothing either.
func originTake(route repoRoute, fetch string) string {
	git := route.gitCommand
	return fmt.Sprintf("%s: `%s && n=$(%s) && t=$(%s) && "+
		"if [ \"$n\" = 1 ] && [ -z \"$t\" ]; then %s; "+
		"elif %s >/dev/null; then %s; "+
		"elif [ $? = 1 ]; then h=$(%s) && %s && %s; fi` — work of its own sharing no history with that main stays on its branch `own-history-<commit>`; carry what it needs over with %s onto a branch cut from main",
		originGitWhere(route), git(fetch), git("rev-list --count HEAD"), git("ls-tree HEAD"),
		git("reset --keep FETCH_HEAD"),
		git("merge-base HEAD FETCH_HEAD"), git("merge --no-edit FETCH_HEAD"),
		git("rev-parse --short=12 HEAD"), git(`branch -f "own-history-$h"`), git("reset --keep FETCH_HEAD"),
		route.git("cherry-pick <commit>"))
}

// originFromHolder is where holder, the repository in HQ the asked address
// already is the origin of, is worked on: its checkout here takes its code
// from HQ; with none yet, a plan into holder gives it one. Its code is never
// fetched into another repository's checkout, which would put the same code
// into a second repository whose history then parts from it.
func originFromHolder(holder, appID, stateDir string) string {
	route := repoDevHost(stateDir, appID, holder)
	if route.host != "" || route.leased() {
		return originFromHQ(route)
	}
	// A classic pair can have a local checkout before it is wired.
	if _, pair := originRepository(stateDir, holder); pair != nil && !hqPairWired(pair) && !pair.DevIsPool() {
		return originFromHQ(repoRoute{host: pair.Hostname})
	}
	return fmt.Sprintf("it has no checkout in this project yet — send your plan with repository=%q and its dev service takes the code from HQ", holder)
}

// mateRepositoryReadError is the state needed to act on an application repo.
func mateRepositoryReadError(read hq.MateRead) error {
	if _, err := read.App(); err != nil {
		return err
	}
	if _, err := read.Repos(); err != nil {
		return err
	}
	return nil
}
