package hqtest

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"
)

// The recordings are HQ's answers to a Mate as HQ's own T1 wrote them
// (zeropsio/mate-hq, its testing guide's "Answers for zcp") and its list of
// the codes and reasons it refuses with (refusals.json), copied at the
// commit .mate-hq-ref pins by scripts/sync-hq-recordings and never edited.
// The heads in them are PreviewHead and PreviewMain; every instant is
// 2026-11-28T12:00:00Z.
//
//go:embed recordings/*.json
var recordings embed.FS

// recording is one recordings file: its answers by name.
type recording struct {
	Answers map[string]json.RawMessage `json:"answers"`
}

// routeAnswer is a recorded answer of one of HQ's routes; a recording's other
// answers are values HQ sends inside one.
type routeAnswer struct {
	Route  string          `json:"route"`
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

// recorded reads recordings/<file>.json.
func recorded(file string) (recording, error) {
	var read recording
	data, err := recordings.ReadFile("recordings/" + file + ".json")
	if err != nil {
		return read, fmt.Errorf("read HQ's recording %s: %w", file, err)
	}
	if err := json.Unmarshal(data, &read); err != nil {
		return read, fmt.Errorf("decode HQ's recording %s: %w", file, err)
	}
	return read, nil
}

// route reads the answer name of recordings/<file>.json: a route's answer, or
// a value HQ sends inside one as its body.
func route(file, name string) (routeAnswer, error) {
	read, err := recorded(file)
	if err != nil {
		return routeAnswer{}, err
	}
	raw, ok := read.Answers[name]
	if !ok {
		return routeAnswer{}, fmt.Errorf("HQ's recording %s holds no answer %q", file, name)
	}
	if !routed(raw) {
		return routeAnswer{Body: raw}, nil
	}
	var answer routeAnswer
	if err := json.Unmarshal(raw, &answer); err != nil {
		return routeAnswer{}, fmt.Errorf("decode HQ's answer %s %s: %w", file, name, err)
	}
	return answer, nil
}

// Change is HQ's recorded answer name of the Mate's change routes
// (changes.json): the body a route answered, or the value HQ sends inside one,
// compact.
func Change(tb testing.TB, name string) string { tb.Helper(); return body(tb, "changes", name) }

// Standing is HQ's recorded standing name of the Mate's change (standings.json).
func Standing(tb testing.TB, name string) string { tb.Helper(); return body(tb, "standings", name) }

// Standings is the name of every standing HQ recorded.
func Standings(tb testing.TB) []string {
	tb.Helper()
	read, err := recorded("standings")
	if err != nil {
		tb.Fatal(err)
	}
	return slices.Sorted(maps.Keys(read.Answers))
}

// Recipe is HQ's recorded answer name of the Mate's stage tier read
// (recipe.json).
func Recipe(tb testing.TB, name string) string { tb.Helper(); return body(tb, "recipe", name) }

// Refusals is every code HQ refuses with and the reasons it sends it with, ""
// for the code alone (refusals.json).
func Refusals(tb testing.TB) map[string][]string {
	tb.Helper()
	var read struct {
		Refusals map[string][]string `json:"refusals"`
	}
	data, err := recordings.ReadFile("recordings/refusals.json")
	if err != nil {
		tb.Fatal(err)
	}
	if err := json.Unmarshal(data, &read); err != nil || len(read.Refusals) == 0 {
		tb.Fatalf("decode HQ's list of refusals: %d codes: %v", len(read.Refusals), err)
	}
	return read.Refusals
}

func body(tb testing.TB, file, name string) string {
	tb.Helper()
	answer, err := route(file, name)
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
