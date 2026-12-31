package tools

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A repository the organisation's GitHub app connects is mirrored by HQ
// itself (mate-hq protocol, GitHub "Main" and "Change branches"): HQ pushes
// `main` to GitHub's default branch while GitHub is behind, pushes each open
// change's head to its branch there, opens its pull request once it is
// described, and squash-merges it there when the person merges it in Mate.
// HQ alone pushes to GitHub: the checkout's origin is the repository in HQ
// (hqPairOrigin), and `zcp git` answers GitHub for reads only
// (docs/spec-mate.md §6.8).
// Manual sync can leave GitHub's default branch and HQ's `main` with
// commits the other lacks. HQ then moves neither (divergedSince). The
// realignment command is offered once per divergence when the checkout can
// move (protocol "Realignment").

// realignBranch is the stem of the branch the realignment's change is cut on;
// realignBranchOf names one divergence's.
const realignBranch = "realign-github"

// realignBranchOf is the realignment's branch for the divergence HQ dates
// since: the stem with that moment's digits to the second. HQ makes a change's
// branch on GitHub and never pushes one it did not make there, so a fixed name
// a closed change of an earlier divergence, or of another Mate on the same
// GitHub repository, left behind would hold every later realignment off
// GitHub, its Merge refused as "changed on GitHub". One name per divergence
// cannot meet such a branch, and the same divergence said again names the
// same branch. A since with no digits keeps the stem.
func realignBranchOf(since string) string {
	var stamp strings.Builder
	for _, r := range since {
		if stamp.Len() == len("20060102150405") {
			break
		}
		if r >= '0' && r <= '9' {
			stamp.WriteRune(r)
		}
	}
	if stamp.Len() == 0 {
		return realignBranch
	}
	return realignBranch + "-" + stamp.String()
}

// hqMirrorPass is the GitHub mirror's turn of a repository pass, after its
// changes': for each repository of the application HQ holds the Mate in that
// the pass turns to (hqChangeRepos) or that has a told record
// (workflow.HQToldRepos), what the agent was not told yet of its
// mirror (workflow.TellHQRepo) — that HQ mirrors it to GitHub now, and the
// command to realign divergent branches — each said once, and forgotten
// once it no longer holds. The Mate's state names a repository's origin
// `github` when the organisation's app connects its remote, so the
// application's repositories with their remotes (GET /api/apps/:appId/repos)
// are read only while the state names one so or the agent was told one is
// mirrored, which a stopped mirror's line then corrects; a read HQ does not
// answer says nothing, and the next pass reads again. read reads a plain pair's
// checkout, once per repository, for words that would switch its branch
// (repoRoute.readingCopy). again is develop's start, which says a standing
// divergence with its realignment again (tellMirror).
func hqMirrorPass(ctx context.Context, stateDir string, hqc hq.Client, state hq.MateState, read copyReader, again bool) []string {
	appID, err := state.App()
	if err != nil || appID == nil {
		return nil
	}
	app := *appID
	// Unread, no mirror is said or forgotten: an unread list is not one
	// without the mirror, and the next pass reads again.
	stateRepos, err := state.Repos()
	if err != nil {
		return nil
	}
	origins := map[string]*hq.RepoOrigin{}
	for _, r := range stateRepos {
		if r.Origin != nil && r.Origin.Mode == hq.OriginOnGitHub {
			origins[r.Name] = r.Origin
		}
	}
	// The listed repositories, and every one told mirrored even after it
	// left the list: a mirror that stops is said whatever names it now.
	repos := hqChangeRepos(stateDir, app, hqChanges(stateDir))
	for _, repo := range workflow.HQToldRepos(stateDir, app) {
		if !slices.Contains(repos, repo) {
			repos = append(repos, repo)
		}
	}
	var listing []string
	for _, repo := range repos {
		// Named github, or told mirrored or stopped: its remote says which it
		// is now, and a mirror that stopped is said once.
		if origins[repo] != nil || workflow.ReadHQRepoTold(stateDir, app, repo).Stands() {
			listing = append(listing, repo)
		}
	}
	if len(listing) == 0 {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, hqCallTimeout)
	listed, err := hqc.Once().AppRepos(callCtx, app)
	cancel()
	if err != nil {
		return nil
	}
	remotes := make(map[string]hq.AppRepo, len(listed))
	for _, r := range listed {
		remotes[r.Name] = r
	}
	var lines []string
	for _, repo := range listing {
		// A repository HQ no longer lists has no remote.
		remote := remotes[repo]
		route := repoDevHost(stateDir, app, repo).readingCopy(read, repo)
		for _, line := range tellMirror(stateDir, hqc, app, repo, remote, origins[repo], mergeGuidanceOf(hq.HeardState(state)), route, again) {
			lines = append(lines, fmt.Sprintf("repository %q: %s", repo, line))
		}
	}
	return lines
}

// unnamedStop is a told stop HQ's answer on the connection gives no reason for.
const unnamedStop = "unknown"

// tellMirror is what the agent is told now of repo's remote. HQ's answer on the
// connection comes first (hq.Connection.Stop): a stop is said once for each
// reason, also to an agent never told of the mirror, and while it stands nothing
// is said mirrored. An answer that does not settle it keeps a stop as told, and
// one that ends it says the mirror anew. Where that answer names no stop, origin
// does, the repository's in the Mate's state: one it reports is said once as
// unnamedStop, and ends with it. Where no stop was told and HQ gives no
// such answer, the remote decides: that HQ mirrors
// it to GitHub, when it is mirrored (RepoRemote.Mirrored) and the agent was
// not told so of that GitHub repository; that HQ no longer mirrors it, when
// the agent was told it does and it is not; that GitHub and HQ diverged, when
// the agent still needs its realignment command. A notice that supplies the
// command records it in the same hold. route is where repo's git runs.
// again (develop's start) says a standing divergence with its command once
// more: the agent that starts work there may be one the earlier notice never
// reached, and the person asking to bring the mains in step needs it then.
func tellMirror(stateDir string, hqc hq.Client, app, repo string, listed hq.AppRepo, origin *hq.RepoOrigin, guide mergeGuidance, route repoRoute, again bool) []string {
	now, remote := workflow.HQRepoTold{}, listed.Remote
	stop, settled := listed.Connection.Stop()
	if remote.Mirrored() {
		now = workflow.HQRepoTold{Mirror: gitHubRepoName(remote.URL), DivergedSince: remote.DivergedSince}
	}
	var lines []string
	_ = workflow.TellHQRepo(stateDir, app, repo, func(told *workflow.HQRepoTold) error {
		if now.StopWord = stop; remote != nil && !settled {
			now.StopWord = told.StopWord
			if now.StopWord == "" || now.StopWord == unnamedStop {
				now.StopWord = ""
				if origin.Stopped() {
					now.StopWord = unnamedStop
				}
			}
		}
		if now.StopWord != "" {
			now.Mirror = ""
		}
		switch {
		case now.StopWord != "" && now.StopWord != told.StopWord:
			lines = append(lines, connectionStoppedWords(listed.Connection))
		case now.StopWord != "":
		case now.Mirror == "" && told.StopWord != "":
			lines = append(lines, "The stopped GitHub connection you were told of is over: "+mirrorStop(remote)+". Merging in Mate no longer waits for it. Keep pushing your branch to origin and opening its change, never to GitHub.")
		case now.Mirror != "" && now.Mirror != told.Mirror:
			lines = append(lines, mirroredWords(now.Mirror))
		case now.Mirror == "" && told.Mirror != "":
			lines = append(lines, stoppedWords(told.Mirror, remote))
		}
		if now.DivergedSince != "" && (now.DivergedSince != told.DivergedSince || again) {
			line, offered := divergedWords(hqc, app, repo, route, remote.URL, now.DivergedSince, guide)
			lines = append(lines, line)
			if !offered {
				now.DivergedSince = ""
			}
		}
		if *told == now {
			return workflow.ErrSkipWrite
		}
		*told = now
		return nil
	})
	return lines
}

// mirroredWords is the pass's line for a repository HQ mirrors to GitHub
// now, name its GitHub repository as owner/name.
func mirroredWords(name string) string {
	return fmt.Sprintf("HQ mirrors it to GitHub now (%s), through the organisation's GitHub app, and alone pushes there: "+
		"its checkout's origin stays its repository in HQ, and `zcp git` refuses a push to GitHub. "+
		"Drop any note of your own that says to push to GitHub or to sync it after a merge — HQ pushes `main` to GitHub's default branch itself, "+
		"puts each open change's branch there and opens its pull request, and a merged change reaches GitHub as that pull request, squash-merged there. "+
		"Work still goes on a branch of your own, pushed to origin, its change opened with open-change.", name)
}

// connectionStoppedWords is the pass's line for a connection HQ says stopped:
// HQ's own sentence of the reason, and what the agent does meanwhile.
func connectionStoppedWords(c *hq.Connection) string {
	why, until := "HQ cannot reach it on GitHub now.", "until that is solved"
	if c != nil && c.Stands.Line != "" {
		why = c.Stands.Line
	}
	if c != nil && c.Turn != nil && *c.Turn == hq.TurnStructureWriters {
		until = "for an Owner or Admin to restore access"
	}
	return fmt.Sprintf("Its GitHub connection has stopped. %s Keep working against origin in Mate. Merging waits %s. Never push directly to GitHub.", why, until)
}

// stoppedWords is the pass's line for a repository the agent was told HQ
// mirrors to name on GitHub, whose remote is no mirror now (mirrorStop).
func stoppedWords(name string, remote *hq.RepoRemote) string {
	return fmt.Sprintf("HQ no longer mirrors it to GitHub (%s): %s. Keep pushing your branch to origin and opening its change, never to GitHub.", name, mirrorStop(remote))
}

// mirrorStop is why a remote is no mirror (RepoRemote.Mirrored), as HQ reads
// it, with the one thing a person does about it.
func mirrorStop(remote *hq.RepoRemote) string {
	switch {
	case remote == nil:
		return "its GitHub remote was disconnected; a person reconnects it in Mate"
	case remote.Via != hq.RemoteViaApp:
		return "it now goes through a person's token, which HQ only follows; a person connects it through the organisation's GitHub app in Mate to have it mirrored"
	case remote.GitHubState == hq.GitHubArchived:
		return "the repository is archived on GitHub; a person unarchives it there, or disconnects it in Mate"
	case remote.GitHubState == hq.GitHubGone:
		return "GitHub no longer gives HQ the repository (deleted, moved or out of the GitHub app's reach); a person gives the app access to it again, or disconnects it in Mate"
	default:
		return "HQ cannot use its GitHub remote since " + remote.InvalidSince + "; a person reconnects it in Mate"
	}
}

// divergedWords is the pass's line for a repository whose GitHub default
// branch, at the address github, and HQ's `main` diverged since since, with
// the one change that brings them back in step: a branch from GitHub's tip
// with HQ's `main` merged in, pushed to HQ — so HQ makes its branch on
// GitHub and pushes it, which the realignment reads (a branch HQ did not
// make there it never pushes) — opened as a change and merged in Mate; HQ
// squash-merges its pull request on GitHub and moves `main` onto that
// squash. Its git runs where the repository's git runs (route), every
// command of it through `zcp git` — in a lease by its alias, whose own git
// over ssh holds no credential for GitHub or for HQ's address — and its
// branch is cut only where the checkout may move. It also reports whether
// the line includes the command to cut the branch. The
// checkout's origin is HQ, whose `main` no longer is GitHub's, so GitHub's
// tip is fetched by its address, which zcp answers in a fetch's argv with a
// read token; the fetch and the push of HQ name its address, answered with
// the Mate's credential.
func divergedWords(hqc hq.Client, app, repo string, route repoRoute, github, since string, guide mergeGuidance) (string, bool) {
	address, err := hqc.RepoURL(app, repo)
	if err != nil {
		address = "<its repository's address in HQ>"
	}
	branch := realignBranchOf(since)
	cut, offered := route.mayMove(branch)
	if offered {
		cut = route.git("checkout -b "+branch+" "+gitHubTipRef, "merge --allow-unrelated-histories refs/remotes/hq/main")
	}
	return fmt.Sprintf("GitHub's default branch and HQ's `main` have diverged (since %s): neither holds the other, so HQ's follow moves neither. "+
		"One change brings them back in step — a branch holding both, which %s merges in Mate: HQ squash-merges its pull request on GitHub and moves `main` onto that squash. "+
		"Make it %s: take GitHub's default branch by its address, which zcp answers with a read token (%s), and HQ's `main` (%s), "+
		"then %s — the flag lets git join them where they share no history, as a `main` HQ began and a GitHub repository's own do, and this branch is the one place two histories are ever joined; resolve any conflict so the branch keeps what both sides should, and commit — "+
		"then push it to HQ, never to GitHub (%s: HQ makes its branch on GitHub and pushes it, which the realignment needs), "+
		"open a draft with zerops_workflow action=\"open-change\" branch=%q title=\"Bring HQ and GitHub back in step\" and describe it. "+
		"Never push to GitHub — HQ alone does — and never force-push.",
		since, guide.who(), route.where(),
		route.git("fetch "+github+" +HEAD:"+gitHubTipRef),
		route.git("fetch "+address+" +main:refs/remotes/hq/main"),
		cut, route.git("push "+address+" "+branch), branch) + guide.note(), offered
}

// gitHubTipRef is where the realignment keeps GitHub's default branch as
// fetched by its address: no remote names GitHub in a checkout.
const gitHubTipRef = "refs/remotes/github/default"

// gitHubRepoName is a GitHub repository's address as owner/name, the
// address itself when it names none.
func gitHubRepoName(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return address
	}
	name := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	if name == "" {
		return address
	}
	return name
}
