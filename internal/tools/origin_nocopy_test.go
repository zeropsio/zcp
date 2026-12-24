package tools

import (
	"encoding/json"
	"strings"
	"testing"
)

// OR-NOCOPY — Code an origin ask brings in other than by connecting goes in
// as its own history: kept in Mate from GitHub, HQ brings it in as main
// itself and the words forbid a branch of the agent's own or a copy; from
// elsewhere it goes in as a branch of its own, and its words forbid copying
// its files into a new commit.
// witness: internal/tools/origin.go | and never copy its files into a new commit → and copy its files into a new commit
func TestOriginRequest_ORNoCopy_HistoryNeverCopiedAsFiles(t *testing.T) {
	ask := func(url string) string {
		t.Helper()
		srv, _, _ := originHQIn(t, originPartState(t), `[]`)
		result := callTool(t, srv, "zerops_origin", map[string]any{
			"action": "request", "url": url, "repo": "appdev", "why": "bring its code in",
		})
		text := getTextContent(t, result)
		if result.IsError {
			t.Fatalf("want a request, got a refusal: %s", text)
		}
		var answer originAnswer
		if err := json.Unmarshal([]byte(text), &answer); err != nil {
			t.Fatalf("answer is not JSON: %v\n%s", err, text)
		}
		return answer.NextActions
	}
	github := ask("https://github.com/acme/notes")
	for _, want := range []string{"Recorded, HQ brings the code in as main itself", "never push that code as a branch of its own or copy its files in"} {
		if !strings.Contains(github, want) {
			t.Errorf("GitHub nextActions lacks %q: %s", want, github)
		}
	}
	elsewhere := ask("https://gitlab.com/acme/notes")
	for _, want := range []string{"never copy its files into a new commit: a copy drops that history", "its history goes in exactly as it is, as a branch of its own"} {
		if !strings.Contains(elsewhere, want) {
			t.Errorf("nextActions outside GitHub lacks %q: %s", want, elsewhere)
		}
	}
}
