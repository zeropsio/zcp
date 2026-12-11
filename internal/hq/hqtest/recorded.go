package hqtest

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"testing"
)

// The recordings are HQ's answers to a Mate as HQ's own T1 wrote them
// (zeropsio/mate-hq, its testing guide's "Answers for zcp"), copied at the
// commit .mate-hq-ref pins by scripts/sync-hq-recordings and never edited.
// The heads in them are PreviewHead and PreviewMain; every instant is
// 2026-11-28T12:00:00Z.
//
//go:embed recordings/*.json
var recordings embed.FS

// Recording is one recordings file: what wrote it and its answers by name.
type Recording struct {
	Provenance struct {
		Producer string `json:"producer"`
		Command  string `json:"command"`
	} `json:"$provenance"`
	Answers map[string]json.RawMessage `json:"answers"`
}

// RouteAnswer is a recorded answer of one of HQ's routes; a recording's other
// answers are values HQ sends inside one.
type RouteAnswer struct {
	Route  string          `json:"route"`
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

// Recorded reads recordings/<file>.json.
func Recorded(file string) (Recording, error) {
	var recording Recording
	data, err := recordings.ReadFile("recordings/" + file + ".json")
	if err != nil {
		return recording, fmt.Errorf("read HQ's recording %s: %w", file, err)
	}
	if err := json.Unmarshal(data, &recording); err != nil {
		return recording, fmt.Errorf("decode HQ's recording %s: %w", file, err)
	}
	return recording, nil
}

// Route reads the answer name of recordings/<file>.json as a route's answer.
// An answer with no route is not one.
func Route(file, name string) (RouteAnswer, bool, error) {
	recording, err := Recorded(file)
	if err != nil {
		return RouteAnswer{}, false, err
	}
	raw, ok := recording.Answers[name]
	if !ok {
		return RouteAnswer{}, false, fmt.Errorf("HQ's recording %s holds no answer %q", file, name)
	}
	if !routed(raw) {
		return RouteAnswer{Body: raw}, false, nil
	}
	var answer RouteAnswer
	if err := json.Unmarshal(raw, &answer); err != nil {
		return RouteAnswer{}, false, fmt.Errorf("decode HQ's answer %s %s: %w", file, name, err)
	}
	return answer, true, nil
}

// Change is HQ's recorded answer name of the Mate's change routes
// (changes.json): the body a route answered, or the value HQ sends inside one,
// compact.
func Change(tb testing.TB, name string) string { tb.Helper(); return body(tb, "changes", name) }

// Standing is HQ's recorded standing name of the Mate's change (standings.json).
func Standing(tb testing.TB, name string) string { tb.Helper(); return body(tb, "standings", name) }

// Recipe is HQ's recorded answer name of the Mate's stage tier read
// (recipe.json).
func Recipe(tb testing.TB, name string) string { tb.Helper(); return body(tb, "recipe", name) }

func body(tb testing.TB, file, name string) string {
	tb.Helper()
	answer, _, err := Route(file, name)
	if err != nil {
		tb.Fatal(err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, answer.Body); err != nil {
		tb.Fatalf("compact HQ's answer %s %s: %v", file, name, err)
	}
	return compact.String()
}

// routed says whether an answer is a route's: an object naming its route.
func routed(raw json.RawMessage) bool {
	var fields map[string]json.RawMessage
	return json.Unmarshal(raw, &fields) == nil && fields["route"] != nil
}
