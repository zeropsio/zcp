package hq

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

// AppRepo is one of an application's repositories as HQ lists them
// (GET /api/apps/:appId/repos, which a Mate reads with its project key for
// its own application): its name and the remote connected to it, nil while
// HQ alone keeps the code.
type AppRepo struct {
	Name   string      `json:"name"`
	Remote *RepoRemote `json:"remote"`
	// Main names the branch HQ's `main` stands for: GitHub's default branch in
	// a repository that follows one, "main" in every other.
	Main RepoMain `json:"main"`
	// Connection is how HQ says the repository's connection stands, nil from an
	// HQ that does not say.
	Connection *Connection `json:"connection"`
}

// Connection is HQ's one answer on a repository's connection to GitHub: how it
// stands, in HQ's words, and whose turn it is, nil where HQ names nobody.
type Connection struct {
	Stands         Says    `json:"stands"`
	Turn           *string `json:"turn"`
	GitHubAppID    *string `json:"githubAppId"`
	InstallationID *string `json:"installationId"`
	Account        *string `json:"account"`
}

// Says is a state as HQ says it: Word is what code decides by, Label and Line
// are what a person or an agent reads.
type Says struct {
	Word   string  `json:"word"`
	Label  string  `json:"label"`
	Line   string  `json:"line"`
	Tone   string  `json:"tone"`
	Moving bool    `json:"moving"`
	Since  *string `json:"since"`
	Seen   *string `json:"seen"`
}

// TurnStructureWriters is the turn of the organisation's Owners and Admins.
const TurnStructureWriters = "structure-writers"

// connectionStops is each word HQ says of a connection, and whether merging
// waits while it stands.
var connectionStops = map[string]bool{
	"app_forgotten": true, "not_installed": true, "not_accepted": true, "out_of_reach": true, "archived": true,
	"suspended": true, "unsealed": true, "replaced": true, "refused": true, "content_refused": true,
	// GitHub's branch rules refuse HQ's own push of main; a pull request still merges there.
	"main_refused": false,
	"mate_only":    false, "brought_in": false, "connecting": false, "both_moved": false, "held_for_release": false,
	"silent": false, "own_trouble": false, "copying": false, "catching_up": false, "in_step": false,
	"token": false, "token_refused": false, "token_expired": false,
}

// Stop is the word of a connection whose merging waits, "" for any other, and
// whether HQ's answer settles it: no answer, an unclear one and a word this
// zcp does not know leave open whether a stop said before still stands.
func (c *Connection) Stop() (word string, settled bool) {
	if c == nil {
		return "", false
	}
	stops, known := connectionStops[c.Stands.Word]
	if !stops {
		return "", known
	}
	return c.Stands.Word, true
}

// RepoMain is a repository's main as HQ lists it.
type RepoMain struct {
	Branch string `json:"branch"`
}

// RepoRemote is a repository's connected remote, as HQ lists it: its https
// address, which never carries a credential; how HQ reaches it (Via); and,
// for one the organisation's GitHub app mirrors, since when GitHub's default
// branch and HQ's `main` have diverged — neither holding the other, so HQ's
// follow moves neither — "" while they are in step.
type RepoRemote struct {
	URL           string `json:"url"`
	Via           string `json:"via"`
	DivergedSince string `json:"divergedSince,omitempty"`
	// InvalidSince is when HQ found the remote unusable (its GitHub app was
	// forgotten, say), "" while it is valid.
	InvalidSince string `json:"invalidSince,omitempty"`
	// GitHubState is GitHub's last answer about an app remote's repository:
	// present, archived or gone (deleted, moved or out of the app's reach);
	// "" when HQ names none.
	GitHubState string `json:"githubState,omitempty"`
}

// The GitHub states HQ names an app remote's repository by that keep it
// invalid until GitHub finds it present again.
const (
	GitHubArchived = "archived"
	GitHubGone     = "gone"
)

// Mirrored is whether HQ mirrors the repository to GitHub now: its remote
// goes through the organisation's GitHub app and HQ has not found it
// unusable. The one answer every reader of a mirror asks.
func (r *RepoRemote) Mirrored() bool {
	return r != nil && r.Via == RemoteViaApp && r.InvalidSince == ""
}

// The ways HQ reaches a repository's remote. Through the organisation's
// GitHub app HQ mirrors the repository: it pushes `main` to GitHub's default
// branch, each open change to its branch there, and opens each described
// change's pull request (mate-hq protocol, GitHub). Through a person's token
// it only follows it.
const (
	RemoteViaApp   = "app"
	RemoteViaToken = "token"
)

// appReposMaxPages bounds how many pages of an application's repositories a
// read follows: HQ answers up to 1000 a page.
const appReposMaxPages = 10

// errAppReposCut is a list whose last page never came. A repository missing
// from it may stand on a page nobody read, so it is no list at all.
var errAppReposCut = errors.New("HQ's list of the application's repositories did not end")

// AppRepos is every repository of the application appID with its remote,
// read page by page as HQ answers them.
func (c Client) AppRepos(ctx context.Context, appID string) ([]AppRepo, error) {
	var repos []AppRepo
	after := ""
	for range appReposMaxPages {
		path := "/api/apps/" + url.PathEscape(appID) + "/repos"
		if after != "" {
			path += "?after=" + url.QueryEscape(after)
		}
		var page struct {
			Repos []AppRepo `json:"repos"`
			Next  string    `json:"next"`
		}
		if err := c.call.json(ctx, http.MethodGet, path, c.authorization(), nil, &page); err != nil {
			return nil, fmt.Errorf("application repositories: %w", err)
		}
		repos = append(repos, page.Repos...)
		if page.Next == "" {
			return repos, nil
		}
		if page.Next == after {
			break
		}
		after = page.Next
	}
	return nil, errAppReposCut
}
