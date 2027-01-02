package ops

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
)

// MirrorRequest asks the person to connect one of the application's
// repositories in HQ to GitHub (docs/spec-mate.md §5.11): Mate draws a card
// with the person's GitHub accounts and repositories, and the person connects
// it through HQ themselves, so no token or address crosses the conversation.
type MirrorRequest struct {
	// Repo is the name of the repository in HQ to connect.
	Repo string `json:"repo"`
	// Why is the one line the card shows, "" when the agent gives none.
	Why string `json:"why,omitempty"`
}

// MirrorConnection is a repository that already has a remote in HQ: nothing
// is asked of the person.
type MirrorConnection struct {
	Repo string `json:"repo"`
	// URL is the remote's https address as HQ lists it, never with a
	// credential.
	URL string `json:"url"`
}

// MirrorWithdrawal is a mirror ask the agent takes back: the repository the
// withdrawn ask named.
type MirrorWithdrawal struct {
	Repo string `json:"repo"`
}

// GitHubSend asks the person to have HQ send one commit of a change to a
// branch of a GitHub repository and open a pull request from it
// (docs/spec-mate.md §5.12). Mate draws a card with the person's GitHub
// accounts and repositories; nothing stays connected afterwards.
type GitHubSend struct {
	Repo   string `json:"repo"`
	Change int    `json:"change"`
	// Head is the change's head in Repo as HQ names it: the commit HQ sends.
	Head string `json:"head"`
	// Branch is the branch on GitHub the pull request is opened from.
	Branch string `json:"branch"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	// Repository is the GitHub repository the card preselects, owner/name,
	// "" when the agent names none.
	Repository string `json:"repository,omitempty"`
	Why        string `json:"why,omitempty"`
}

// GitHubSendWithdrawal is a send ask the agent takes back.
type GitHubSendWithdrawal struct {
	Repo   string `json:"repo"`
	Change int    `json:"change"`
}

// The bounds HQ puts on a send's pull request (docs/spec-mate.md §5.12).
const (
	GitHubSendTitleMax = 256
	GitHubSendBodyMax  = 20000
)

// gitHubRepositoryRe is a GitHub repository by its owner and name.
var gitHubRepositoryRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9._-]+$`)

// NewGitHubSend checks a send ask and writes nothing; the tool fills Head
// from HQ.
func NewGitHubSend(send GitHubSend) (GitHubSend, error) {
	repo, err := applicationRepo(send.Repo, "The recipe repository is not sent to GitHub", "Use the name of the repository in HQ the change touches (hqRepo in status).")
	if err != nil {
		return GitHubSend{}, err
	}
	if err := sendChange(send.Change); err != nil {
		return GitHubSend{}, err
	}
	branch := strings.TrimSpace(send.Branch)
	if !branchNameOK(branch) {
		return GitHubSend{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("The branch %q is not one git takes, so nothing was asked", branch),
			"branch: the branch on GitHub to open the pull request from, letters, digits and . _ / - only, starting with a letter or digit (e.g. fix/checkout-total).")
	}
	if err := validateRequestLine("title", send.Title, GitHubSendTitleMax,
		"title: the pull request's title, one line for a public page."); err != nil {
		return GitHubSend{}, err
	}
	body := strings.TrimSpace(send.Body)
	if utf8.RuneCountInString(body) > GitHubSendBodyMax {
		return GitHubSend{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("The description is longer than %d characters, so nothing was asked", GitHubSendBodyMax),
			"description: the pull request's body; shorten it.")
	}
	repository := strings.TrimSpace(send.Repository)
	if repository != "" && (!gitHubRepositoryRe.MatchString(repository) || strings.HasSuffix(repository, "/.") || strings.HasSuffix(repository, "/..")) {
		return GitHubSend{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("The repository %q is not a GitHub owner/name, so nothing was asked", repository),
			"repository: the GitHub repository as owner/name (acme/shop), or leave it out and the person picks it in the card.")
	}
	why := strings.TrimSpace(send.Why)
	if why != "" {
		if err := validateRequestLine("why", why, RequestWhyMax,
			"why: why this change goes to GitHub, one line Mate shows whole; or leave it out."); err != nil {
			return GitHubSend{}, err
		}
	}
	return GitHubSend{Repo: repo, Change: send.Change, Branch: branch, Title: strings.TrimSpace(send.Title), Body: body, Repository: repository, Why: why}, nil
}

// NewGitHubSendWithdrawal checks the withdrawal of a send ask and writes
// nothing.
func NewGitHubSendWithdrawal(repo string, change int) (GitHubSendWithdrawal, error) {
	repo, err := applicationRepo(repo, "The recipe repository is not sent to GitHub", "Use the repository the send ask named.")
	if err != nil {
		return GitHubSendWithdrawal{}, err
	}
	if err := sendChange(change); err != nil {
		return GitHubSendWithdrawal{}, err
	}
	return GitHubSendWithdrawal{Repo: repo, Change: change}, nil
}

func sendChange(change int) error {
	if change <= 0 {
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"A send names its change, so nothing was asked",
			"change: the number of your open change to send (zerops_workflow action=\"status\" lists them).")
	}
	return nil
}

// NewMirrorRequest checks a mirror request and writes nothing: repo names a
// repository in HQ, and why, when given, is one line Mate shows whole.
func NewMirrorRequest(repo, why string) (MirrorRequest, error) {
	repo, err := mirrorRepo(repo)
	if err != nil {
		return MirrorRequest{}, err
	}
	if strings.TrimSpace(why) != "" {
		if err := validateRequestLine("why", why, RequestWhyMax,
			"why: why the code should be on GitHub, one line Mate shows whole; or leave it out."); err != nil {
			return MirrorRequest{}, err
		}
	}
	return MirrorRequest{Repo: repo, Why: strings.TrimSpace(why)}, nil
}

// NewMirrorWithdrawal checks a withdrawal and writes nothing.
func NewMirrorWithdrawal(repo string) (MirrorWithdrawal, error) {
	repo, err := mirrorRepo(repo)
	if err != nil {
		return MirrorWithdrawal{}, err
	}
	return MirrorWithdrawal{Repo: repo}, nil
}

// mirrorRepo validates the name of an application repository to connect.
func mirrorRepo(repo string) (string, error) {
	return applicationRepo(repo, "The recipe repository cannot be connected to GitHub", "Use the name of the repository in HQ to connect (hqRepo in status).")
}

// applicationRepo validates the name of an application repository other
// than the recipe one, which recipe says is refused.
func applicationRepo(repo, recipe, hint string) (string, error) {
	repo = strings.TrimSpace(repo)
	if repo == hq.RecipeRepo {
		return "", platform.NewPlatformError(platform.ErrInvalidParameter, recipe, hint)
	}
	if perr := platform.ValidateHostname(repo); perr != nil {
		perr.Suggestion = hint
		return "", perr
	}
	return repo, nil
}
