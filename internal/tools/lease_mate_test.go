package tools

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/topology"
)

// A turn serving a Mate's message takes the likely start in place of the
// person's card, says which, and sends back a question it cannot settle.
// witness: internal/tools/lease.go | if p.Place == placeMain { → if p.Place == placeOn {
// witness: internal/tools/lease.go | if offer.Why == ops.PlaceWhySetToMerge { → if false {
// witness: internal/tools/lease.go | say = served + " Say in your answer: " → say = served + " Say to the person: "
func TestMateServedStart_LAMatePrincipal_TakesTheLikelyStart(t *testing.T) {
	t.Parallel()
	ask := &ops.LeaseStartAsk{Work: "Cake sizes", Reason: ops.StartSameFiles}
	main := ops.LeaseStartRequest{Base: &topology.ChangeVersion{}}
	cases := []struct {
		name  string
		offer *ops.LeaseStartOffer
		want  ops.LeaseStartRequest
		words string
		ok    bool
	}{
		{"same files: a Draft of its own from main", &ops.LeaseStartOffer{Ask: ask, Why: ops.PlaceWhySameFiles,
			Places: []ops.LeaseStartPlace{{Place: "into", Change: 7}, {Place: "main", Without: []int{7}}}}, main, "a new Draft from main", true},
		{"needs: into the Draft the work names", &ops.LeaseStartOffer{Ask: ask, Why: ops.PlaceWhyNeeds,
			Places: []ops.LeaseStartPlace{{Place: "into", Change: 3, Branch: "cake"}, {Place: "on", Change: 3}}},
			ops.LeaseStartRequest{Place: &ops.LeasePlace{Grouping: ops.PlaceSameDraft, Into: 3, Work: "Cake sizes"}}, "added to #3", true},
		{"it holds an Accept: asked back, even beside main", &ops.LeaseStartOffer{Ask: ask, Why: ops.PlaceWhySetToMerge,
			Places: []ops.LeaseStartPlace{{Place: "into", Change: 3, Branch: "cake"}, {Place: "main", Without: []int{3}}}}, ops.LeaseStartRequest{}, "", false},
		{"ask: the likely Accepted version", &ops.LeaseStartOffer{Ask: &ops.LeaseStartAsk{Work: "x", Likely: 5, Reason: ops.StartSameFiles},
			Candidates: []hq.StartCandidate{{Number: 5, AcceptedVersion: 2}}},
			ops.LeaseStartRequest{Base: &topology.ChangeVersion{Number: 5, Version: 2}}, "a new Draft on #5's Accepted version 2", true},
		{"ask likely main", &ops.LeaseStartOffer{Ask: &ops.LeaseStartAsk{Work: "x", Reason: ops.StartNothingInCommon}}, main, "a new Draft from main", true},
		{"no ask: no card to replace", &ops.LeaseStartOffer{}, ops.LeaseStartRequest{}, "", false},
	}
	for _, c := range cases {
		got, words, ok := mateServedStart(c.offer)
		if ok != c.ok || words != c.words || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %+v %q %v, want %+v %q %v", c.name, got, words, ok, c.want, c.words, c.ok)
		}
	}
	said := mateTookWords("a new Draft from main")
	for _, want := range []string{"no card asked a person", "a new Draft from main", "Say in your answer which start you took", "ask in your answer"} {
		if !strings.Contains(said, want) {
			t.Errorf("took words %q lack %q", said, want)
		}
	}
	if mateTookWords("") != "" {
		t.Error("a person's turn got the Mate's words")
	}
	q := resultText(t, mateStartQuestion(cases[2].offer))
	if !strings.Contains(q, "Nothing was acquired") || !strings.Contains(q, "into #3") || strings.Contains(q, "requested") {
		t.Errorf("question = %s", q)
	}
	needs := cases[1].offer
	var asked ops.LeaseStartRequest
	intoChange, intoTook, into, err := mateServedAcquire(needs, func(start ops.LeaseStartRequest) (ops.LeaseAcquireOutcome, error) {
		asked = start
		return ops.LeaseAcquireOutcome{Offer: &ops.LeaseStartOffer{Into: &ops.LeaseStartInto{Number: 3, Branch: "cake"}}}, nil
	})
	intoText := resultText(t, into)
	if intoChange.Offer != nil || intoTook != "" {
		t.Errorf("into answered a change %+v, took %q", intoChange, intoTook)
	}
	if err != nil || !reflect.DeepEqual(asked, cases[1].want) || !strings.Contains(intoText, "no card asked a person") ||
		!strings.Contains(intoText, "Say in your answer: Adding this to #3.") || strings.Contains(intoText, "Say to the person") {
		t.Errorf("into: asked %+v, answer %s, err %v", asked, intoText, err)
	}
	took, words, none, err := mateServedAcquire(cases[0].offer, func(ops.LeaseStartRequest) (ops.LeaseAcquireOutcome, error) {
		return ops.LeaseAcquireOutcome{LeaseChange: ops.LeaseChange{}, Placed: "A new Draft from main."}, nil
	})
	if err != nil || none != nil || words != "a new Draft from main" || took.Placed == "" {
		t.Errorf("main: change %+v, words %q, answer %v, err %v", took, words, none, err)
	}
	againChange, _, again, _ := mateServedAcquire(cases[0].offer, func(ops.LeaseStartRequest) (ops.LeaseAcquireOutcome, error) {
		return ops.LeaseAcquireOutcome{Offer: &ops.LeaseStartOffer{Ask: ask, Why: ops.PlaceWhySetToMerge, Places: []ops.LeaseStartPlace{{Place: "into", Change: 3}}}}, nil
	})
	if againChange.Offer != nil || again == nil || !strings.Contains(resultText(t, again), "Nothing was acquired") {
		t.Error("a second card was not sent back as the question")
	}
	card := resultText(t, leaseStartOffer(&ops.LeaseStartOffer{Repo: "web", Ask: ask, Branch: "cake-sizes"}))
	if !strings.Contains(card, `"branch":"cake-sizes"`) {
		t.Errorf("card %s lacks its branch", card)
	}
}

// Only a file naming a message and ask makes the turn a Mate's; any other is
// its person's.
// The candidates' list an acquire without an ask answers is no card.
// witness: internal/tools/lease.go | return err == nil && named && turn.ask → return err == nil && named && !turn.ask
// witness: internal/tools/mate_messages.go | turn.ask = turn.message != "" && len(lines) > 1 && strings.TrimSpace(lines[1]) == "ask" → turn.ask = turn.message != "" && len(lines) > 1
// witness: internal/tools/lease.go | return offer != nil && offer.Ask != nil && offer.Into == nil → return offer != nil && offer.Into == nil
func TestServesMateMessage_LAMateServing_OnlyANamedMessage(t *testing.T) {
	if mateCardOffer(&ops.LeaseStartOffer{Repo: "web"}) || mateCardOffer(nil) || !mateCardOffer(&ops.LeaseStartOffer{Ask: &ops.LeaseStartAsk{Work: "x"}}) {
		t.Error("only an ask's offer is a card")
	}
	path := filepath.Join(t.TempDir(), "serving")
	t.Setenv(servingFileEnv, path)
	for _, c := range []struct {
		body string
		want bool
	}{{"msg-1\nask\n", true}, {"msg-1\nask\nu-1", true}, {"msg-1\n\nu-1", false}, {"msg-1\nanswer\n", false}, {"msg-1\n", false}, {"", false}, {"\nask", false}} {
		if err := os.WriteFile(path, []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := answersMateAsk(); got != c.want {
			t.Errorf("file %q: serves a Mate = %v, want %v", c.body, got, c.want)
		}
	}
}

// An idle lease's status names who frees it: zcp frees a change's leases only
// in a Mate.
// witness: internal/tools/lease.go | freed = "zcp releases a change's leases → freed = "Zerops releases a change's leases
func TestLeaseStatusNext_LRIdleWords_AnIdleLeaseNamesWhoFreesIt(t *testing.T) {
	t.Parallel()
	idle := []ops.LeaseView{{Alias: "webpool-1", Idle: &ops.LeaseIdle{Since: "2026-12-20T10:00:00Z"}}}
	for _, tt := range []struct {
		mate      bool
		want, not string
	}{
		{mate: true, want: "zcp releases a change's leases", not: "Nothing releases a lease"},
		{mate: false, want: "Nothing releases a lease by itself", not: "zcp releases"},
	} {
		if got := leaseStatusNext(idle, tt.mate); !strings.Contains(got, tt.want) || strings.Contains(got, tt.not) {
			t.Errorf("mate=%v: %q, want %q and not %q", tt.mate, got, tt.want, tt.not)
		}
	}
}
