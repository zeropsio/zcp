package tools

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// MirrorInput is zerops_mirror's input. It has no token or address field: the
// person picks the GitHub account and repository in Mate's card, and HQ
// connects it or sends the change there.
type MirrorInput struct {
	Action      string `json:"action"                jsonschema:"request: connect the repository to GitHub for good; send: one change as one pull request on GitHub, once, nothing connected; withdraw: take back an ask no longer needed (re-planned, asked by mistake), with change for a send"`
	Repo        string `json:"repo"                  jsonschema:"The repository in HQ, by its name in the application (hqRepo in status)"`
	Change      int    `json:"change,omitempty"      jsonschema:"send, withdraw of a send: the number of your open change whose head HQ sends"`
	Branch      string `json:"branch,omitempty"      jsonschema:"send: the branch on GitHub the pull request is opened from, new there (e.g. fix/checkout-total)"`
	Title       string `json:"title,omitempty"       jsonschema:"send: the pull request's title, public text: written for the GitHub repository's readers, with no private notes, internal addresses or Mate's change number"`
	Description string `json:"description,omitempty" jsonschema:"send: the pull request's body in Markdown, public text: follow the repository's own pull request template where it has one (.github/pull_request_template.md), with no private notes, internal addresses or Mate's change number"`
	Repository  string `json:"repository,omitempty"  jsonschema:"send: the GitHub repository as owner/name when the person named one; the card preselects it and they can pick another"`
	Why         string `json:"why,omitempty"         jsonschema:"request, send: one short line the card shows, why the code goes to GitHub"`
}

type mirrorRequested struct {
	Mirror *ops.MirrorRequest `json:"mirror,omitempty"`
	Send   *ops.GitHubSend    `json:"send,omitempty"`
}

type mirrorConnected struct {
	Mirror ops.MirrorConnection `json:"mirror"`
}

// mirrorWithdrawn is an ask the agent took back (action="withdraw"): Mate
// closes the card of the ask naming Mirror.Repo, or Send's repository and
// change.
type mirrorWithdrawn struct {
	Mirror *ops.MirrorWithdrawal     `json:"mirror,omitempty"`
	Send   *ops.GitHubSendWithdrawal `json:"send,omitempty"`
}

type mirrorAnswer struct {
	Requested   *mirrorRequested `json:"requested,omitempty"`
	Connected   *mirrorConnected `json:"connected,omitempty"`
	Withdrawn   *mirrorWithdrawn `json:"withdrawn,omitempty"`
	NextActions string           `json:"nextActions"`
}

// mirrorActionWithdraw takes back an ask the agent no longer needs;
// mirrorActionSend asks to send one change to GitHub once.
const (
	mirrorActionWithdraw = "withdraw"
	mirrorActionSend     = "send"
)

// How HQ says the main of a repository stands on GitHub (RepoOrigin.Main).
const (
	mainCopied  = "copied"
	mainRefused = "refused"
)

// RegisterMirror registers zerops_mirror: a Mate's agent asks the person to
// connect one of the application's repositories in HQ to GitHub
// (docs/spec-mate.md §5.11), the reverse of zerops_origin, whose code comes
// from GitHub, or to send one change there once as a pull request (§5.12).
// Like zerops_origin it writes nothing; Mate draws a card with the person's
// GitHub accounts and repositories, and the person connects or sends through
// HQ.
func RegisterMirror(srv *mcp.Server, httpClient hq.Doer, projectID string) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "zerops_mirror",
		Description: "When the person wants a repository's code on GitHub and it has no remote, ask them in a card; writes nothing, never ask for a token or address. action=request connects it for good: a GitHub copy, pull requests there; no GitHub repository needs to exist first. action=send sends one change once as one pull request, nothing connected: for \"one pull request\", \"just once\", \"without connecting\". action=withdraw repo (change for a send) closes an unneeded ask — not in chat.",
		Annotations: &mcp.ToolAnnotations{Title: "Ask to connect a repository to GitHub or send a change there", ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in MirrorInput) (*mcp.CallToolResult, any, error) {
		var answer func(read hq.MateRead, repos []hq.AppRepo, repo *hq.MateRepo) (mirrorAnswer, error)
		parts := []hq.MatePart{hq.MatePartRepos}
		var name string
		switch in.Action {
		case mirrorActionWithdraw:
			return mirrorWithdraw(in), nil, nil
		case envActionRequest:
			req, err := ops.NewMirrorRequest(in.Repo, in.Why)
			if err != nil {
				return convertError(err), nil, nil
			}
			name = req.Repo
			answer = func(_ hq.MateRead, repos []hq.AppRepo, repo *hq.MateRepo) (mirrorAnswer, error) {
				return mirrorAnswerOf(req, repos, repo)
			}
		case mirrorActionSend:
			send, err := ops.NewGitHubSend(ops.GitHubSend{Repo: in.Repo, Change: in.Change, Branch: in.Branch, Title: in.Title, Body: in.Description, Repository: in.Repository, Why: in.Why})
			if err != nil {
				return convertError(err), nil, nil
			}
			running, _ := mate.RunningVersion()
			if err := gitHubSendDrawn(running, mate.GitHubSendVersion); err != nil {
				return convertError(err), nil, nil
			}
			name = send.Repo
			parts = append(parts, hq.MatePartChanges)
			answer = func(read hq.MateRead, repos []hq.AppRepo, repo *hq.MateRepo) (mirrorAnswer, error) {
				change, err := read.Change(send.Change)
				if err != nil {
					return mirrorAnswer{}, causedError(err, platform.ErrAPIError, fmt.Sprintf("HQ's record of change #%d could not be read, so nothing was asked: %v. Ask again later.", send.Change, err), "")
				}
				return sendAnswerOf(send, repos, repo, change)
			}
		default:
			return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("Invalid action %q", in.Action), "Use action=\"request\" to connect, action=\"send\" to send one change once, or action=\"withdraw\" to take back an ask no longer needed.")), nil, nil
		}
		identity := liveHQIdentity()
		client, err := hq.Open(httpClient, identity)
		if err != nil {
			return convertError(causedError(err, platform.ErrPrerequisiteMissing, fmt.Sprintf("HQ could not be addressed, so nothing was asked: %v", err), "")), nil, nil
		}
		if client.ProjectID() != projectID {
			return convertError(platform.NewPlatformError(platform.ErrPrerequisiteMissing, "This Mate's key belongs to another project, so nothing was asked.", "")), nil, nil
		}
		ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		once := client.Once()
		read := identity.ReadMate(parts...)
		app, err := read.App()
		if err == nil {
			err = mateRepositoryReadError(read)
		}
		if err != nil {
			return convertError(causedError(err, platform.ErrAPIError, fmt.Sprintf("The Mate's state could not be read, so whether %s already has a remote is unknown and nothing was asked: %v. Ask again later.", name, err), "")), nil, nil
		}
		if app == nil {
			return convertError(platform.NewPlatformError(platform.ErrPrerequisiteMissing, "HQ holds this Mate in no application yet, so it has no repository to connect or send and nothing was asked.", "")), nil, nil
		}
		repos, err := once.AppRepos(ctx, *app)
		if err != nil {
			return convertError(causedError(err, platform.ErrAPIError, fmt.Sprintf("HQ could not be read, so whether %s already has a remote is unknown and nothing was asked: %v. Ask again later.", name, err), "")), nil, nil
		}
		repo, _ := read.Repo(name)
		result, err := answer(read, repos, repo)
		if err != nil {
			return convertError(err), nil, nil
		}
		return jsonResult(result), nil, nil
	})
}

// appRepoOf is the repository name of the application's repositories in HQ.
// A repository the application does not have is refused, naming the ones it
// has.
func appRepoOf(name string, repos []hq.AppRepo) (hq.AppRepo, error) {
	i := slices.IndexFunc(repos, func(r hq.AppRepo) bool { return r.Name == name })
	if i >= 0 {
		return repos[i], nil
	}
	names := make([]string, 0, len(repos))
	for _, r := range repos {
		if r.Name != hq.RecipeRepo {
			names = append(names, r.Name)
		}
	}
	have := "it has none yet"
	if len(names) > 0 {
		have = "name one of " + strings.Join(names, ", ")
	}
	return hq.AppRepo{}, platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("The application in HQ has no repository %q, so nothing was asked", name),
		"repo is a repository of the application in HQ, by its name: "+have+".")
}

// mirrorAnswerOf answers a checked request from the application's
// repositories in HQ: connected when the asked one is already mirrored, that
// is a valid remote through the organisation's GitHub app whose main HQ says
// is copied or paused (diverged, which the Mate itself repairs), else asked.
// An older HQ says nothing of main, so its valid remote alone answers.
// A repository the application does not have is refused, naming the ones it has.
func mirrorAnswerOf(req ops.MirrorRequest, repos []hq.AppRepo, repo *hq.MateRepo) (mirrorAnswer, error) {
	app, err := appRepoOf(req.Repo, repos)
	if err != nil {
		return mirrorAnswer{}, err
	}
	remote := app.Remote
	var origin *hq.RepoOrigin
	if repo != nil {
		origin = repo.Origin
	}
	github := app.GitHub(origin)
	complete := true
	if origin != nil && origin.Main != "" {
		settled := origin.Main == mainCopied || origin.Main == "paused"
		complete = origin.Mode == hq.OriginOnGitHub && settled && remote != nil && topology.SameRepoURL(origin.URL, remote.URL)
	}
	if github.Stands == hq.GitHubWorks && complete {
		return mirrorAnswer{
			Connected: &mirrorConnected{Mirror: ops.MirrorConnection{Repo: req.Repo, URL: remote.URL}},
			NextActions: fmt.Sprintf("Nothing was asked: %s already has a remote in HQ, %s. If the person asked to connect it, tell them so in one sentence; "+
				"they change or disconnect it in Mate, never through you.", req.Repo, remote.URL),
		}, nil
	}
	if remote != nil {
		standing := ""
		switch {
		case github.Stands == hq.GitHubStopped:
			standing = "the connection has stopped: " + github.Say()
		case github.Stands == hq.GitHubUnknown:
			standing = cmp.Or(github.Why, "HQ cannot tell now whether GitHub still allows access to it")
		case github.Stands != hq.GitHubWorks || origin == nil:
		case origin.Main == "copying":
			standing = "HQ is making the first copy of main there, and the card in Mate says whether a person has to do anything for it"
		case origin.Main == mainRefused:
			standing = "HQ's last push of main there was held back, and the card in Mate says why and what follows"
			if connection := app.Connection; connection != nil && connection.Stands.Line != "" {
				standing = strings.TrimSuffix(connection.Stands.Line, ".")
			}
		}
		if standing != "" {
			return mirrorAnswer{
				Requested: &mirrorRequested{Mirror: &req},
				NextActions: fmt.Sprintf("%[1]s is connected to %[2]s: %[3]s. The ask stays open until main stands on GitHub. "+
					"Tell the person that in one sentence, and ask them for no account, repository or token. HQ alone pushes there: never push to GitHub yourself. "+
					"Should you no longer need it, withdraw it (`zerops_mirror action=\"withdraw\" repo=%[1]q`). End your turn.", req.Repo, remote.URL, standing) + ops.CardPlace,
			}, nil
		}
	}
	return mirrorAnswer{
		Requested: &mirrorRequested{Mirror: &req},
		NextActions: fmt.Sprintf("Now waiting on the person: Mate shows a card where they pick the GitHub account and the repository %[1]s connects to, or have a new private one made there. "+
			"Say one sentence — that you asked them to connect %[1]s to GitHub, in the card — and nothing about how they pick; never ask for a token or a repository address in the chat. "+
			"Once connected, HQ pushes the repository to GitHub itself: never push to GitHub yourself. "+
			"Should you no longer need it — re-planned, asked by mistake — withdraw it (`zerops_mirror action=\"withdraw\" repo=%[1]q`): Mate closes its card; never say in chat that it is outdated. "+
			"End your turn.", req.Repo) + ops.CardPlace,
	}, nil
}

// sendAnswerOf answers a checked send ask from the application's
// repositories in HQ and the Mate's change of its number (nil for none). The
// commit sent is the change's head in HQ. A repository with a remote through
// the organisation's GitHub app is answered as connected: accepting the change
// opens its pull request there.
func sendAnswerOf(send ops.GitHubSend, repos []hq.AppRepo, repo *hq.MateRepo, change *hq.MateChange) (mirrorAnswer, error) {
	app, err := appRepoOf(send.Repo, repos)
	if err != nil {
		return mirrorAnswer{}, err
	}
	const yours = "change: the number of one of your open changes (zerops_workflow action=\"status\" lists them)."
	if change == nil {
		return mirrorAnswer{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("Change #%d is not one of this Mate's changes in HQ, so nothing was asked", send.Change), yours)
	}
	if !hq.ChangeIsOpen(change.State) {
		return mirrorAnswer{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("Change #%d is %s, so nothing was asked", send.Change, change.State), "Only an open change is sent; "+yours)
	}
	in, touched := change.In(send.Repo)
	if !touched {
		return mirrorAnswer{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("Change #%d does not touch %s, so nothing was asked", send.Change, send.Repo),
			"repo: a repository the change touches, "+strings.Join(change.RepoNames(), ", ")+".")
	}
	if in.Head == nil || !topology.IsCommitID(*in.Head) {
		return mirrorAnswer{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("HQ names no head of change #%d in %s yet, so nothing was asked", send.Change, send.Repo),
			"Push the change's branch to origin, then ask again.")
	}
	if remote := app.Remote; remote != nil && remote.Via == hq.RemoteViaApp {
		standing := ""
		var origin *hq.RepoOrigin
		if repo != nil {
			origin = repo.Origin
		}
		if github := app.GitHub(origin); github.Stands == hq.GitHubStopped {
			standing = " Its connection has stopped now: " + github.Say() + "."
		}
		return mirrorAnswer{
			Connected: &mirrorConnected{Mirror: ops.MirrorConnection{Repo: send.Repo, URL: remote.URL}},
			NextActions: fmt.Sprintf("Nothing was asked: %[1]s is connected to GitHub, %[2]s, and HQ publishes it there itself: accepting change #%[3]d opens its pull request there.%[4]s "+
				"If the person asked for a pull request, tell them so in one sentence. HQ alone pushes to GitHub: never push there yourself and never hand the person git commands.",
				send.Repo, remote.URL, send.Change, standing),
		}, nil
	}
	send.Head = *in.Head
	return mirrorAnswer{
		Requested: &mirrorRequested{Send: &send},
		NextActions: fmt.Sprintf("Now waiting on the person: Mate shows a card that sends change #%[2]d of %[1]s to GitHub as one pull request with one commit: the files of its head as HQ holds it when they press, now %[3]s. "+
			"The change's own commits and messages stay in HQ. If you have commits not pushed to HQ yet, push them now; the card takes them without a new ask. "+
			"Say one sentence — that the card asks them to open the pull request — and hand them no git commands. HQ alone pushes to GitHub: never push there yourself. "+
			"Nothing stays connected: a later version of the change reaches GitHub only through another send, merging the change in Mate does not touch GitHub, and merging the pull request on GitHub does not touch Mate. "+
			"Should you no longer need it, withdraw it (`zerops_mirror action=\"withdraw\" repo=%[1]q change=%[2]d`): Mate closes its card; never say in chat that it is outdated. "+
			"End your turn.", send.Repo, send.Change, shortCommit(send.Head)) + ops.CardPlace,
	}, nil
}

// gitHubSendDrawn refuses a send the Mate that runs version running cannot
// draw a card for (mate.Draws of first, docs/spec-mate.md §5.12): the agent
// tells the person, and nothing is asked.
func gitHubSendDrawn(running, first string) error {
	if mate.Draws(running, first) {
		return nil
	}
	runs := "its version could not be read"
	if running != "" {
		runs = "it runs " + running
	}
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("This Mate cannot show the card that sends a change to GitHub (%s), so nothing was asked", runs),
		"Tell the person in one sentence that sending one change to GitHub as a pull request is not available in this Mate yet. "+
			"If they want the repository kept on GitHub, ask with zerops_mirror action=\"request\". Never push to GitHub yourself and never hand them git commands.")
}

// mirrorWithdraw answers action="withdraw": the agent no longer needs the
// repository connected, or with change the change sent. It writes nothing
// and asks HQ nothing: Mate closes the card of the ask the answer names, so
// the agent never tells the person in chat that a card is outdated
// (docs/spec-mate.md §5.11, §5.12).
func mirrorWithdraw(in MirrorInput) *mcp.CallToolResult {
	if in.Change != 0 {
		w, err := ops.NewGitHubSendWithdrawal(in.Repo, in.Change)
		if err != nil {
			return convertError(err)
		}
		return jsonResult(sendWithdrawn(w))
	}
	w, err := ops.NewMirrorWithdrawal(in.Repo)
	if err != nil {
		return convertError(err)
	}
	return jsonResult(mirrorAnswer{
		Withdrawn: &mirrorWithdrawn{Mirror: &w},
		NextActions: fmt.Sprintf("Nothing was written: the ask to connect %s to GitHub is withdrawn — Mate closes its card, so there is nothing more to say about it in chat. "+
			"Ask again with action=\"request\" only if it should be connected after all.", w.Repo),
	})
}

// sendWithdrawn is the answer to the withdrawal of a send ask.
func sendWithdrawn(w ops.GitHubSendWithdrawal) mirrorAnswer {
	return mirrorAnswer{
		Withdrawn: &mirrorWithdrawn{Send: &w},
		NextActions: fmt.Sprintf("Nothing was written: the ask to send change #%[2]d of %[1]s to GitHub is withdrawn — Mate closes its card, so there is nothing more to say about it in chat. "+
			"Ask again with action=\"send\" only if it should go after all.", w.Repo, w.Change),
	}
}
