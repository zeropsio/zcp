package tools

import (
	"fmt"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// OriginAnsweredResult is the answer to the Mate's origin tell: the ask of
// where Repo's code is kept, asked about URL, and whether this tell ended it
// (false: no ask of it was open, a tell repeated after it ended).
type OriginAnsweredResult struct {
	Repo  string `json:"repo"`
	URL   string `json:"url"`
	Ended bool   `json:"ended"`
}

// OriginAnsweredRefusalError is a tell zcp does not apply: an address on GitHub,
// whose ask HQ's record ends (awaitOriginAnswer), or an open ask of the
// repository that names another address.
type OriginAnsweredRefusalError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (r *OriginAnsweredRefusalError) Error() string { return r.Message }

// Origin tell refusal codes (docs/mate-contract.md, The origin tell).
const (
	originAnsweredOnGitHub   = "on_github"
	originAnsweredAskDiffers = "ask_differs"
)

// OriginAnswered applies the Mate's tell that the person answered its card
// for an origin ask outside GitHub: the card's answer is the only record of
// it, since HQ follows GitHub alone and records no origin elsewhere, so it
// ends zcp's open ask of repo (workflow.EndHQOriginAsk) and keeps the address
// let go of, which releases a plan held by the ask (awaitOriginAnswer) or by
// its task naming the address (originNamedFirst). No open ask is no error:
// the same tell again answers ended false. repo may be a wired pair's
// hostname, as the ask took it.
func OriginAnswered(stateDir, rawURL, repo string) (OriginAnsweredResult, error) {
	if repo == "" {
		return OriginAnsweredResult{}, platform.NewPlatformError(platform.ErrInvalidParameter, "repo names no repository", "Pass the repository the ask named.")
	}
	w, err := ops.NewOriginWithdrawal(rawURL, repo)
	if err != nil {
		return OriginAnsweredResult{}, err
	}
	w.Repo, _ = originRepository(stateDir, w.Repo)
	result := OriginAnsweredResult{Repo: w.Repo, URL: w.URL}
	if ops.IsGitHubRepository(w.URL) {
		return result, &OriginAnsweredRefusalError{Code: originAnsweredOnGitHub,
			Message: fmt.Sprintf("%s is on GitHub: HQ's record of the person's pick ends the ask of %s, never the card's answer", w.URL, w.Repo)}
	}
	ask, open, err := workflow.ReadHQOriginAsk(stateDir, w.Repo)
	if err != nil {
		return result, err
	}
	if !open {
		return result, nil
	}
	if !topology.SameRepoURL(ask.URL, w.URL) {
		return result, &OriginAnsweredRefusalError{Code: originAnsweredAskDiffers,
			Message: fmt.Sprintf("the open ask of %s names %s, not %s: it stays open", w.Repo, ask.URL, w.URL)}
	}
	if err := workflow.EndHQOriginAsk(stateDir, ask.Repo); err != nil {
		return result, err
	}
	if err := workflow.RecordHQOriginAnswered(stateDir, ask); err != nil {
		return result, err
	}
	result.Ended = true
	return result, nil
}
