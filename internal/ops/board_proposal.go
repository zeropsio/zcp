package ops

import (
	"fmt"
	"strings"
	"unicode/utf16"

	"github.com/zeropsio/zcp/internal/platform"
)

// BoardTitleMax and BoardBriefMax are what HQ takes of a task put on the
// application's board (`POST /api/apps/:appId/tasks`, docs/spec-mate.md
// §6.11), so every proposal zcp lets through is one the person's Put on board
// can write as it stands. Both count UTF-16 code units, as Mate's card cuts
// them (a character outside the Basic Multilingual Plane, an emoji, is two),
// which is never more than HQ's count: within them nothing is cut on its way.
const (
	BoardTitleMax = 120
	BoardBriefMax = 8000
)

// BoardProposal is what the agent proposes for its application's board: one
// task (Title and Brief) or a plan of several (Plan). Mate draws a card with it
// in the conversation, and the person's own client puts it on the board when
// they press Put on board. Nothing is written by the proposal itself.
type BoardProposal struct {
	// Title is the task's one line on the board.
	Title string `json:"title,omitempty"`
	// Brief is the whole task, written for whoever takes it, who has not seen
	// this conversation.
	Brief string `json:"brief,omitempty"`
	// Plan is the tasks of a plan in the agent's order (NewBoardPlan).
	Plan []BoardPlanTask `json:"plan,omitempty"`
	// For is the Mate that takes one task on its own application's board;
	// absent, the task goes on the proposing Mate's.
	For *BoardFor `json:"for,omitempty"`
}

// NewBoardProposal checks a proposal and writes nothing: title is one line of
// at most BoardTitleMax characters, brief at most BoardBriefMax, neither
// empty.
func NewBoardProposal(title, brief string) (BoardProposal, error) {
	if err := validateRequestLine("title", title, BoardTitleMax,
		fmt.Sprintf("title: the task in one line of at most %d characters, as the board lists it.", BoardTitleMax)); err != nil {
		return BoardProposal{}, err
	}
	brief = strings.TrimSpace(brief)
	hint := fmt.Sprintf("brief: the whole task in at most %d characters, written for whoever takes it — they have not seen this conversation.", BoardBriefMax)
	switch {
	case brief == "":
		return BoardProposal{}, platform.NewPlatformError(platform.ErrInvalidParameter, "A proposal needs its brief", hint)
	case textUnits(brief) > BoardBriefMax:
		return BoardProposal{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("The brief is longer than %d characters (an emoji counts two)", BoardBriefMax), hint)
	}
	title = strings.TrimSpace(title)
	if textUnits(title) > BoardTitleMax {
		return BoardProposal{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("The title is longer than %d characters (an emoji counts two)", BoardTitleMax),
			fmt.Sprintf("title: the task in one line of at most %d characters, as the board lists it.", BoardTitleMax))
	}
	return BoardProposal{Title: title, Brief: brief}, nil
}

// textUnits counts s in UTF-16 code units, the length Mate's card keeps.
func textUnits(s string) int {
	return len(utf16.Encode([]rune(s)))
}
