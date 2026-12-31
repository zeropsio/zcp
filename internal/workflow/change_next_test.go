package workflow

import (
	"slices"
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
		{"a removed app's install", &hq.ChangeNext{Who: hq.NextWho{Group: "structure-writers"}, Move: "install"}, "next: the organisation's Owner or an Admin installs the GitHub app again"},
		{"an account's acceptance", &hq.ChangeNext{Who: hq.NextWho{Group: "structure-writers"}, Move: "accept-installation"}, "next: the organisation's Owner or an Admin accepts the GitHub account in Mate"},
		{"a suspended app", &hq.ChangeNext{Who: hq.NextWho{Group: "structure-writers"}, Move: "resume-installation"}, "next: the organisation's Owner or an Admin resumes the GitHub app on GitHub"},
		{"a check", &hq.ChangeNext{Who: people("ann"), Move: "check"}, "next: its author has the connection checked again"},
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

// witness: internal/workflow/hq_changes_status.go | if words := NextWords(next, authorID); words != "" { → if words := NextWords(next, authorID); words != "" && (standing.Change == nil || standing.Change.Reason != hq.StandingDiverged) {
func TestChangeStandingLabels_HCDiverged_NameWhomHQNames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		reason string
		next   hq.ChangeNext
		want   string
	}{
		{hq.StandingDiverged, hq.ChangeNext{Move: hq.NextDescribe, Who: hq.NextWho{Mate: true, Group: "mate"}}, "next: this Mate finishes it"},
		{hq.StandingDiverged, hq.ChangeNext{Move: hq.NextReview, Who: hq.NextWho{People: []string{"ann"}}}, "next: the person its card in Mate names reviews it"},
		{hq.StandingDiverged, hq.ChangeNext{Move: "wait-mate"}, "next: nobody until this Mate is updated or connected again"},
		{"", hq.ChangeNext{Move: "wait-github"}, "next: nobody until its branch is on GitHub"},
	} {
		standing := hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingSending, Reason: tc.reason}}
		if got := ChangeStandingLabels(standing, 1, "", &tc.next, nil); !slices.Contains(got, tc.want) {
			t.Errorf("reason %q, next %+v: labels %q lack %q", tc.reason, tc.next, got, tc.want)
		}
	}
}
