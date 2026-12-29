package tools

import (
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
)

// PS-STOPPED — A call whose push HQ refuses for good says what makes the push
// pass before it says to send the call again; after any other failure it says
// to send it again alone.
// witness: internal/tools/hq_push_stop.go | 	if !stopped { → 	if !stopped || true {
// witness: internal/tools/draft_includes.go | 		afterPushStop(err.Error(), "Send the same call again.")) → 		"Send the same call again.")
// witness: internal/tools/pooled_part.go | afterPushStop(err.Error(), "Send the same plan again; it continues from here.") → "Send the same plan again; it continues from here."
// witness: internal/tools/draft_tier_repair.go | 			afterPushStop(cause, → 			afterPushStop("",
func TestPushStop_PSStopped_TheWayComesBeforeTheSameCall(t *testing.T) {
	t.Parallel()
	const lead = "Owner or Admin raises the limit"
	full := errors.New("git push: ! [remote rejected] feat -> feat (storage_limit used_bytes=5261334938 proposed_bytes=5583457484 limit_bytes=5368709120)")
	cut := errors.New("git push: fatal: the remote end hung up unexpectedly")
	for _, tc := range []struct {
		name, again string
		say         func(error) string
	}{
		{"a hand-over's included changes", "send the same call again", func(err error) string { return suggestionOf(t, includesUnread("push feat", err)) }},
		{"a plan's repository", "send the same plan again", func(err error) string { return suggestionOf(t, pooledHQError("Could not push seed #1", err)) }},
		{"the recipe's repair", "tries again at this turn", func(err error) string { return failedRepair(t, err) }},
	} {
		way, again, found := strings.Cut(strings.ToLower(tc.say(full)), "then ")
		if !found || !strings.Contains(way, strings.ToLower(lead)) || !strings.Contains(again, tc.again) {
			t.Errorf("%s: a full repository says %q, then %q", tc.name, way, again)
		}
		if said := tc.say(cut); strings.Contains(said, lead) || !strings.Contains(strings.ToLower(said), tc.again) {
			t.Errorf("%s: a cut connection says %q", tc.name, said)
		}
	}
}

func suggestionOf(t *testing.T, err error) string {
	t.Helper()
	var refusal *platform.PlatformError
	if !errors.As(err, &refusal) {
		t.Fatalf("%v is no refusal", err)
	}
	return refusal.Suggestion
}

// failedRepair is what a later turn says of a repair of the recipe repository
// that failed on err.
func failedRepair(t *testing.T, err error) string {
	t.Helper()
	const head = "b2"
	dir := t.TempDir()
	state := clashedDraftNext(hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}}, &hq.ChangeNext{}, "a1", head, false)
	changes, readErr := state.Changes(hq.RecipeRepo)
	if readErr != nil || len(changes) != 1 {
		t.Fatalf("the clashed change: %v, %v", changes, readErr)
	}
	recordTierRepair(dir, changes[0].Number, head, err.Error())
	return strings.Join(tierRepairFailures(&state, dir), "\n")
}
