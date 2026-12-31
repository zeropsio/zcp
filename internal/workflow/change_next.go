package workflow

import (
	"fmt"
	"slices"

	"github.com/zeropsio/zcp/internal/hq"
)

// personMoves words each press HQ names for a person (zeropsio/mate-hq:spec/changes.md, Change standing, `next`).
var personMoves = map[string]string{
	hq.NextAccept:         "accepts it",
	hq.NextAcceptMerge:    "accepts and merges it",
	hq.NextMerge:          "merges it",
	hq.NextReview:         "reviews it",
	"rebuild":             "has its Preview built again",
	"try-again":           "lets the rule try it again",
	"disconnect":          "disconnects its GitHub repository, which is gone",
	"unarchive":           "unarchives its repository on GitHub or disconnects it",
	"reconnect":           "reconnects its GitHub repository",
	"install":             "installs the GitHub app again",
	"accept-installation": "accepts the GitHub account in Mate",
	"resume-installation": "resumes the GitHub app on GitHub",
	"check":               "has the connection checked again",
}

// mateMoves words each move HQ names for the change's own Mate.
var mateMoves = map[string]string{
	hq.NextDescribe:  "this Mate finishes it",
	hq.NextMergeMain: "this Mate brings main in",
	"build-preview":  "its Preview is being built",
}

// waitMoves words what a move with no actor waits for.
var waitMoves = map[string]string{
	"wait-build":     "a Preview build ends",
	"wait-mate":      "this Mate is updated or connected again",
	"wait-base":      "the change it stands on or lands with is merged",
	hq.NextWaitSetup: "a setup it needs is on main",
	"wait-checks":    "GitHub's checks pass",
	"wait-review":    "it is reviewed on GitHub",
	"wait-github":    "its branch is on GitHub",
	"wait-merge":     "its merge ends",
	hq.NextWaitCore:  "HQ judges it",
	hq.NextReview:    "nobody in the organisation may merge it",
}

// NextWords say who moves the change on and how, as HQ answered: the same
// step and person its card in Mate shows. The Mate holds no name for a user
// id, so whoever is not the change's author is the one the card names. "" where HQ
// names no move, as on a settled change.
func NextWords(next *hq.ChangeNext, authorID *string) string {
	if next == nil {
		return ""
	}
	move := nextMoveWords(next, authorID)
	if next.Why == "" {
		return move
	}
	if next.Mates(hq.NextDescribe) {
		if words := describeWords(next.Why); words != "" {
			return "next: this Mate " + words
		}
		return unfamiliarDescribe(next.Why)
	}
	if next.Move == hq.NextReview {
		switch next.Why {
		case hq.WhyChecksFailed:
			return move + " because GitHub’s checks failed"
		case "changes_requested":
			return move + " because a reviewer requested changes"
		}
	}
	if next.Why == "repository" && next.Who.Group == "structure-writers" {
		return move
	}
	return fmt.Sprintf("%s (HQ’s reason %q)", move, next.Why)
}

func unfamiliarDescribe(why string) string {
	return fmt.Sprintf("next: this Mate has the describe move for an unfamiliar reason %q", why)
}

func describeWords(why string) string {
	switch why {
	case "unfinished":
		return "finishes its work"
	case "pushed_to":
		return "takes a person’s push through HQ"
	case hq.WhyBuildFailed:
		return "repairs the failed Preview build"
	case hq.WhyChecksFailed:
		return "repairs the failed GitHub checks"
	case "github_ahead":
		return "brings in commits from GitHub"
	case "refused":
		return "repairs the refused setup"
	}
	return ""
}

func nextMoveWords(next *hq.ChangeNext, authorID *string) string {
	who, moves := "", personMoves
	author := authorID != nil && slices.Contains(next.Who.People, *authorID)
	switch {
	case next.Who.Mate:
		moves = mateMoves
	case next.Who.Group == "mergers" && authorID != nil && next.Move == hq.NextMerge:
		// Its author's where they may merge, and HQ reads no roles for a Mate.
		return "next: its author merges it, or, if they may not, whoever its card in Mate names"
	case next.Who.Group == "mergers":
		who = "whoever may merge it (its card in Mate names them) "
	case next.Who.Group == "structure-writers":
		who = "the organisation's Owner or an Admin "
	case next.Who.Group != "":
		who = next.Who.Group + " "
	case len(next.Who.People) == 0:
		moves = waitMoves
		if next.Move != hq.NextReview {
			who = "nobody until "
		}
	case !author:
		who = "the person its card in Mate names "
	case len(next.Who.People) == 1:
		who = "its author "
	default:
		who = "its author, or another person its card in Mate names "
	}
	words, known := moves[next.Move]
	if !known {
		words = next.Move
	}
	return "next: " + who + words
}
