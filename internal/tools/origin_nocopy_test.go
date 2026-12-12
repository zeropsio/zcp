package tools

import (
	"encoding/json"
	"strings"
	"testing"
)

// OR-NOCOPY — Code an origin ask brings in other than by connecting goes in
// as its own history, and its words forbid copying its files into a new
// commit.
// witness: internal/tools/origin.go | and never copy its files into a new commit → and copy its files into a new commit
func TestOriginRequest_ORNoCopy_HistoryNeverCopiedAsFiles(t *testing.T) {
	srv, _ := originHQ(t, `[]`)
	result := callTool(t, srv, "zerops_origin", map[string]any{
		"action": "request", "url": "https://github.com/acme/notes", "repo": "appdev", "why": "bring its code in",
	})
	text := getTextContent(t, result)
	if result.IsError {
		t.Fatalf("want a request, got a refusal: %s", text)
	}
	var answer originAnswer
	if err := json.Unmarshal([]byte(text), &answer); err != nil {
		t.Fatalf("answer is not JSON: %v\n%s", err, text)
	}
	const want = "never copy its files into a new commit: a copy drops that history"
	if !strings.Contains(answer.NextActions, want) {
		t.Errorf("nextActions lacks %q: %s", want, answer.NextActions)
	}
	if !strings.Contains(answer.NextActions, "its history goes in exactly as it is, as a branch of its own") {
		t.Errorf("nextActions lacks the own-branch import: %s", answer.NextActions)
	}
}
