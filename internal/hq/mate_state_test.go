//go:build unix

package hq

import (
	"strings"
	"testing"
)

// witness: internal/hq/mate_state.go | if state.facts.ProjectID == "" || state.facts.ProjectID != projectID { → if state.facts.ProjectID == "" || state.facts.ProjectID != projectID || len(required) != 6 {
func TestMateState_UnknownKey_Decodes(t *testing.T) {
	t.Parallel()
	for _, extra := range []string{`"future":true`, `"future":{"one":1}`} {
		t.Run(extra, func(t *testing.T) {
			t.Parallel()
			body := `{"mate":{"rev":1,"projectId":"p1","appId":null,"repos":[],"changes":[],"chief":null,` + extra + `}}`
			doc, err := decodeMateAnswer([]byte(body), "p1")
			if err != nil {
				t.Fatalf("decode: %v for %s", err, strings.TrimSpace(extra))
			}
			state, err := doc.State()
			if err != nil || state.ProjectID() != "p1" {
				t.Fatalf("state = %+v, error %v for %s", state, err, strings.TrimSpace(extra))
			}
		})
	}
}

// witness: internal/hq/self.go | return c.State == ChangeMerged || c.CarriedBy() > 0 → return c.State == ChangeMerged
func TestClient_Self_Changes_DecodeLandedWith(t *testing.T) {
	t.Parallel()
	const state = `{"mate":{"rev":2,"projectId":"p-mate","appId":"a1","repos":[],"chief":null,"changes":[` +
		`{"repo":"appdev","number":38,"state":"merged","branch":"signup"},` +
		`{"repo":"appdev","number":37,"state":"closed","landedWith":38,"branch":"login"},` +
		`{"repo":"appdev","number":36,"state":"closed","branch":"dropped"},` +
		`{"repo":"appdev","number":35,"state":"open","landedWith":38,"branch":"open"}]}}`
	doc, err := decodeMateAnswer([]byte(state), "p-mate", MatePartChanges)
	if err != nil {
		t.Fatal(err)
	}
	changes, err := doc.Changes("")
	if err != nil || len(changes) != 4 {
		t.Fatalf("changes = %+v, error %v", changes, err)
	}
	for i, want := range []struct {
		carriedBy int
		onMain    bool
	}{{0, true}, {38, true}, {0, false}, {0, false}} {
		c := changes[i]
		if c.CarriedBy() != want.carriedBy || c.OnMain() != want.onMain {
			t.Errorf("#%d: carried by %d, on main %v; want %d, %v", c.Number, c.CarriedBy(), c.OnMain(), want.carriedBy, want.onMain)
		}
	}
}
