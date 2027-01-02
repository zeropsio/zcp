package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
)

// The connect-to-GitHub card's own words said "in the card above" while Mate
// drew the card under them.
//
// witness: internal/tools/mirror.go | in the card — and nothing → in the card above — and nothing
// witness: internal/tools/mate_messages.go | that puts a new card here." + ops.CardPlace → that puts a new card here."
func TestCardTools_CPOnce_EveryCardsResultLeavesItsPlaceToMate(t *testing.T) {
	t.Parallel()
	mirror, err := mirrorAnswerOf(ops.MirrorRequest{Repo: "app"}, []hq.AppRepo{{Name: "app"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	send, err := sendAnswerOf(ops.GitHubSend{Repo: "app", Change: 4}, []hq.AppRepo{{Name: "app"}}, nil, sendChangeOf())
	if err != nil {
		t.Fatal(err)
	}
	board := func(args map[string]any) string {
		return extractText(callBoard(t, boardRuntime(t, true), &boardHQ{}, "zerops_board_propose", args))
	}
	step := map[string]any{"title": "Round once", "brief": "Round the total once."}
	said := map[string]string{
		"a proposal":              ops.ProposalNote,
		"a value to show":         ops.RevealNote,
		"an MCP server":           ops.McpProposeNote,
		"a value to add":          requestedWords(&ops.EnvRequestResult{}, ""),
		"a value already asked":   alreadyAskedWords(&ops.EnvRequestResult{}, "", ""),
		"where work starts":       placedCardActions(&ops.LeaseStartOffer{}),
		"where a Draft continues": placedCardActions(&ops.LeaseStartOffer{Places: []ops.LeaseStartPlace{{Place: placeInto, Change: 4, EndsAccept: true}}}),
		"an ask to be sent":       waitingNote("Ada"),
		"a repository to connect": mirror.NextActions,
		"a change to send once":   send.NextActions,
		"a task for the board":    board(step),
		"a plan for the board":    board(map[string]any{"tasks": []any{map[string]any{"key": "a", "title": "A", "brief": "A."}, map[string]any{"key": "b", "title": "B", "brief": "B.", "needs": []any{"a"}}}}),
	}
	for card, words := range said {
		if strings.Count(words, ops.CardPlace) != 1 || strings.Contains(words, "card above") || strings.Contains(words, "card below") {
			t.Errorf("%s says of its card's place: %s", card, words)
		}
	}
}
