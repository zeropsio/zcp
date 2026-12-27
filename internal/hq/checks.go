package hq

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
)

// Check is a GitHub check run as HQ names it.
type Check struct {
	ID         int64   `json:"id"`
	Name       string  `json:"name"`
	Conclusion *string `json:"conclusion"`
	URL        string  `json:"url"`
}

// ChecksAnswer is the failing checks on each accepted head of a change (of a
// merged one, on each merge commit), in its repositories' merge order, and its
// latest failed Preview build.
type ChecksAnswer struct {
	Repos        []ChecksRepo  `json:"repos"`
	PreviewBuild *PreviewBuild `json:"previewBuild,omitempty"`
}

// ChecksRepo is the failing checks on a change's accepted head, or on the
// commit it merged as, in one repository: Head nil before Accept or where the
// latest Accepted version does not hold the repository.
type ChecksRepo struct {
	Repo   string  `json:"repo"`
	Head   *string `json:"head"`
	Checks []Check `json:"checks"`
}

// In is the answer's entry for repo.
func (a ChecksAnswer) In(repo string) (ChecksRepo, bool) {
	for _, r := range a.Repos {
		if r.Repo == repo {
			return r, true
		}
	}
	return ChecksRepo{Repo: repo}, false
}

// Asked are the entries a read asks for: repo's, or each repository's of the
// change where the read names none.
func (a ChecksAnswer) Asked(repo string) []ChecksRepo {
	if repo == "" && len(a.Repos) > 0 {
		return a.Repos
	}
	in, _ := a.In(repo)
	return []ChecksRepo{in}
}

// CheckLogQuery holds only the bounds and pattern the agent supplied.
type CheckLogQuery struct {
	From  *int64
	To    *int64
	Match *string
}

// CheckLogEntry is a numbered line, marked when HQ cut it.
type CheckLogEntry struct {
	N    int    `json:"n"`
	Text string `json:"text"`
	Cut  bool   `json:"cut"`
}

// CheckLogAnswer is HQ's bounded selection from a check's log, run on Head.
type CheckLogAnswer struct {
	Check    Check           `json:"check"`
	Repo     string          `json:"repo"`
	Head     *string         `json:"head"`
	Lines    int             `json:"lines"`
	Whole    bool            `json:"whole"`
	Selected int             `json:"selected"`
	Entries  []CheckLogEntry `json:"entries"`
}

// FailingChecks reads the Mate's open change's failing checks from HQ.
func (c Client) FailingChecks(ctx context.Context, number int) (ChecksAnswer, error) {
	var answer ChecksAnswer
	err := c.call.json(ctx, http.MethodGet, changePath(number)+"/checks", c.authorization(), nil, &answer)
	return answer, err
}

// CheckLog reads one check's log with only the query fields supplied, run on
// repo's accepted head; "" leaves the repository to HQ: the change's first.
func (c Client) CheckLog(ctx context.Context, number int, repo string, check int64, query CheckLogQuery) (CheckLogAnswer, error) {
	values := url.Values{}
	if repo != "" {
		values.Set("repo", repo)
	}
	if query.From != nil {
		values.Set("from", strconv.FormatInt(*query.From, 10))
	}
	if query.To != nil {
		values.Set("to", strconv.FormatInt(*query.To, 10))
	}
	if query.Match != nil {
		values.Set("match", *query.Match)
	}
	path := changePath(number) + "/checks/" + strconv.FormatInt(check, 10) + "/log"
	if len(values) > 0 {
		path += "?" + values.Encode()
	}
	var answer CheckLogAnswer
	err := c.call.json(ctx, http.MethodGet, path, c.authorization(), nil, &answer)
	return answer, err
}
