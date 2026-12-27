package workflow

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
)

// witness: internal/workflow/change_next.go | authorID != nil && slices.Contains( → authorID != nil || slices.Contains(
// witness: internal/workflow/change_next.go | authorID != nil && next.Move == → next.Move ==
// witness: internal/workflow/change_next.go | who = "whoever may merge it (its card in Mate names them) " → who = "its author "
func TestNextWords_HCNext_NamesWhomHQNames(t *testing.T) {
	t.Parallel()
	ann := "ann"
	people := func(ids ...string) hq.NextWho { return hq.NextWho{People: ids} }
	for _, tc := range []struct {
		name string
		next *hq.ChangeNext
		want string
	}{
		{"settled", nil, ""},
		{"the author's Accept", &hq.ChangeNext{Who: people("ann"), Move: "accept"}, "next: its author accepts it"},
		{"another person's Merge", &hq.ChangeNext{Who: people("bob"), Move: "merge"}, "next: the person its card in Mate names merges it"},
		{"the author's or another's review", &hq.ChangeNext{Who: people("ann", "bob"), Move: "review"}, "next: its author, or another person its card in Mate names reviews it"},
		{"the author's Merge, where they may", &hq.ChangeNext{Who: hq.NextWho{Group: "mergers"}, Move: hq.NextMerge}, "next: its author merges it, or, if they may not, whoever its card in Mate names"},
		{"a merger's review", &hq.ChangeNext{Who: hq.NextWho{Group: "mergers"}, Move: hq.NextReview}, "next: whoever may merge it (its card in Mate names them) reviews it"},
		{"an Admin's reconnect", &hq.ChangeNext{Who: hq.NextWho{Group: "structure-writers"}, Move: "reconnect"}, "next: the organisation's Owner or an Admin reconnects its GitHub repository"},
		{"the Mate's repair", &hq.ChangeNext{Who: hq.NextWho{Mate: true, Group: "mate"}, Move: hq.NextMergeMain}, "next: this Mate brings main in"},
		{"a wait", &hq.ChangeNext{Move: hq.NextWaitCore}, "next: nobody until HQ judges it"},
		{"a review nobody may make", &hq.ChangeNext{Move: hq.NextReview}, "next: nobody in the organisation may merge it"},
		{"a move of a later HQ", &hq.ChangeNext{Who: people("ann"), Move: "sign"}, "next: its author sign"},
	} {
		if got := NextWords(tc.next, &ann); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	want := "next: whoever may merge it (its card in Mate names them) merges it"
	if got := NextWords(&hq.ChangeNext{Who: hq.NextWho{Group: "mergers"}, Move: hq.NextMerge}, nil); got != want {
		t.Errorf("a Merge of a change with no author: %q, want %q", got, want)
	}
}

// witness: internal/workflow/hq_changes_status.go | side.Reason == hq.StandingDiverged { → false {
func TestChangeStandingLabels_HCDiverged_NameNoWaitTheMateEnds(t *testing.T) {
	t.Parallel()
	wait := &hq.ChangeNext{Move: "wait-github"}
	labels := func(reason string) string {
		return strings.Join(ChangeStandingLabels(hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingSending, Reason: reason}}, 1, "", wait, nil), "; ")
	}
	if got := labels(hq.StandingDiverged); strings.Contains(got, "next:") {
		t.Errorf("a diverged branch the Mate takes in waits for nobody: %q", got)
	}
	if got := labels(""); !strings.Contains(got, "next: nobody until its branch is on GitHub") {
		t.Errorf("a branch on its way to GitHub: %q", got)
	}
}
