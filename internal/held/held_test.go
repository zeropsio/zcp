// Tests for: internal/held/held.go. HQ's answers read by the copy of its own recorded cases (held_SENTENCES.md).
package held

import (
	"encoding/json"
	"os"
	"testing"
)

// witness: internal/held/held.go | func (a Answer) Known() bool { return a.state != "" } → func (a Answer) Known() bool { return true }
// witness: internal/held/held.go | return a.state == stateMissing && a.by == byPerson } → return a.state == stateMissing }
// witness: internal/held/held.go | return a.LeftEmpty() && a.by == byRecipe } → return a.LeftEmpty() }
// witness: internal/held/held.go | empty: in.Empty, as: in.As, noService: in.NoService → as: in.As
func TestAnswer_HDCases_HQsRecordedAnswersReadWhole(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("testdata/answers.json")
	if err != nil {
		t.Fatal(err)
	}
	var recorded struct {
		Places []struct {
			Place string `json:"place"`
			Asks  []struct {
				Service string          `json:"service"`
				Key     string          `json:"key"`
				Answer  json.RawMessage `json:"answer"`
			} `json:"asks"`
		} `json:"places"`
	}
	if err := json.Unmarshal(raw, &recorded); err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, place := range recorded.Places {
		for _, ask := range place.Asks {
			var a Answer
			var said struct {
				State     string `json:"state"`
				By        string `json:"by"`
				As        string `json:"as"`
				Shared    bool   `json:"shared"`
				Empty     bool   `json:"empty"`
				NoService bool   `json:"noService"`
			}
			if err := json.Unmarshal(ask.Answer, &a); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(ask.Answer, &said); err != nil {
				t.Fatal(err)
			}
			seen[said.State+" "+said.By]++
			for what, is := range map[string][2]bool{
				"known":                {a.Known(), said.State != "not_known"},
				"held":                 {a.Held(), said.State == "held"},
				"left empty":           {a.LeftEmpty(), said.State == "left_empty"},
				"the recipe's empty":   {a.LeftEmptyByRecipe(), said.State == "left_empty" && said.By == "recipe"},
				"asked of a person":    {a.AsksPerson(), said.State == "missing" && said.By == "person"},
				"brought by HQ":        {a.RecipeBrings(), said.State == "missing" && said.By == "recipe"},
				"lacking":              {a.Lacks(), said.State == "missing"},
				"of a zerops.yaml":     {a.FromZeropsYAML(), said.State == "held" && said.By == "recipe"},
				"Shared":               {a.Shared(), said.Shared},
				"without its service":  {a.NoService(), said.NoService},
				"empty":                {a.StandsEmpty(), said.Empty && said.State != "not_known"},
				"under the other name": {a.As() == said.As, true},
			} {
				if is[0] != is[1] {
					t.Errorf("%s, %s %s: %s = %t, want %t", place.Place, ask.Service, ask.Key, what, is[0], is[1])
				}
			}
		}
	}
	for _, answer := range []string{"not_known ", "held person", "held platform", "held reference", "held recipe", "left_empty person", "left_empty recipe", "missing person", "missing recipe", "missing platform"} {
		if seen[answer] == 0 {
			t.Errorf("no recorded case answers %q", answer)
		}
	}
}

// witness: internal/held/held.go | case stateHeld, stateLeftEmpty, stateMissing: → case stateHeld, stateLeftEmpty, stateMissing, "borrowed":
func TestAnswer_HDLater_AWordOfALaterHQIsNotKnown(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{`{"state":"borrowed","by":"person"}`, `{"state":"missing","by":"robot"}`, `{"state":"missing"}`, `{}`} {
		a := Answer{state: stateMissing, by: byPerson}
		if err := json.Unmarshal([]byte(raw), &a); err != nil || a != (Answer{}) {
			t.Errorf("%s = %+v, %v; want not known, which asks nobody", raw, a, err)
		}
	}
	if (Answers{}[Name{Key: "API_KEY"}]).Known() || Answers(nil)[Name{Key: "API_KEY"}].Known() {
		t.Error("a name nobody answered is known")
	}
}
