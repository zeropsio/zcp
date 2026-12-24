package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/workflow"
)

// describeWithTry describes the Draft with try, HQ answering the edit with
// its own answer plus extra; it returns the edit HQ received and the result.
func describeWithTry(t *testing.T, try []TryPage, extra func(hq.ChangeEdit) string) (hq.ChangeEdit, string, bool) {
	t.Helper()
	d := previewTestDeps(t)
	writeDraftState(t, &d)
	deps := runningDraftLease(t, d.stateDir, d.rt.HQ.Origin, true)
	deps.GitRelay = func(context.Context, string, ...string) ([]byte, error) {
		return []byte(hqtest.PreviewHead + "\trefs/heads/feature\n"), nil
	}
	var edit hq.ChangeEdit
	doer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
		switch req.Method + " " + req.URL.Path {
		case "GET /api/mate/changes":
			return previewTestAnswer(`{"change":` + recordedOpenChange(t, "draft.ready") + `}`), nil
		case "PATCH /api/mate/changes/7":
			if err := json.NewDecoder(req.Body).Decode(&edit); err != nil {
				return nil, fmt.Errorf("decode description: %w", err)
			}
			return previewTestAnswer(withRevisionTry(t, hqtest.Change(t, "edit.working"), extra(edit))), nil
		}
		t.Errorf("unexpected %s %s", req.Method, req.URL.String())
		return nil, fmt.Errorf("unexpected request %s", req.Method)
	})
	input := WorkflowInput{Action: actionDescribeChange, Service: "devpool-3", Description: "Adds the mortgage page.", Try: try}
	result, _, err := handleDescribeChange(t.Context(), doer, deps, d.rt, serverWork{}, input)
	if err != nil || result == nil {
		t.Fatalf("describe result = %v, %v", result, err)
	}
	return edit, resultText(t, result), result.IsError
}

// echoTry is an HQ that keeps the Try it was sent, as H2 answers it in the
// revision.
func echoTry(edit hq.ChangeEdit) string {
	if edit.Try == nil {
		return "[]"
	}
	held, err := json.Marshal(*edit.Try)
	if err != nil {
		return "[]"
	}
	return string(held)
}

// withRevisionTry is answer with try set in its revision; for try "", the
// revision without try, as an HQ before H2 answers.
func withRevisionTry(t *testing.T, answer, try string) string {
	t.Helper()
	var change map[string]json.RawMessage
	if err := json.Unmarshal([]byte(answer), &change); err != nil {
		t.Fatal(err)
	}
	revision := map[string]json.RawMessage{"heads": json.RawMessage(`{"code":"` + hqtest.PreviewHead + `"}`), "text": json.RawMessage(`"r1"`), "state": json.RawMessage(`"working"`)}
	if raw := change["revision"]; len(raw) > 0 && raw[0] == '{' {
		if err := json.Unmarshal(raw, &revision); err != nil {
			t.Fatal(err)
		}
	}
	revision["try"] = json.RawMessage(try)
	if try == "" {
		delete(revision, "try")
	}
	held, err := json.Marshal(revision)
	if err != nil {
		t.Fatal(err)
	}
	change["revision"] = held
	out, err := json.Marshal(change)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// HC-TRY — describe-change sends the result's Try with its words, each item
// in its repository (the described one where left out), and keeps it in the
// ledger beside them; a describe without try sends [], since a Try ends
// with the description it was given with.
// witness: internal/tools/hq_change_description.go | 	edit.Try = words.Try → 	edit.Try = nil
// witness: internal/tools/hq_change_try.go | 			item.Repo = repo → 			item.Repo = ""
func TestDescribe_HCTry_SendsTheResultsPagesWithItsWords(t *testing.T) {
	t.Parallel()
	edit, body, failed := describeWithTry(t, []TryPage{{Setup: "web", Path: "/hypoteka", Caption: "Mortgage calculator"}, {Repo: "shop", Setup: "admin", Page: "orders"}}, echoTry)
	want := []hq.TryItem{{Repo: "code", Setup: "web", Path: "/hypoteka", Caption: "Mortgage calculator"}, {Repo: "shop", Setup: "admin", Page: "orders"}}
	if failed || edit.Try == nil || fmt.Sprint(*edit.Try) != fmt.Sprint(want) {
		t.Fatalf("describe = %s, sent try %v, want %+v", body, edit.Try, want)
	}
	if !strings.Contains(body, "Try: Mortgage calculator (/hypoteka) on web, orders on admin") {
		t.Errorf("describe answer = %s, want it to say the Try HQ keeps", body)
	}
	edit, body, failed = describeWithTry(t, nil, echoTry)
	if failed || edit.Try == nil || len(*edit.Try) != 0 || strings.Contains(body, "Try") {
		t.Errorf("describe without try = %s, sent %v, want [] (a Try ends with its description) and no Try words", body, edit.Try)
	}
}

// HC-TRY-RECORDED — HQ's own recorded answers: the Try an edit set reads from
// revision.try with its words, and a cleared one says nothing.
// witness: internal/tools/hq_change_try.go | 		held = answer.Revision.Try → 		held = nil
func TestDescribe_HCTryRecorded_ReadsHQsRevisionTry(t *testing.T) {
	t.Parallel()
	read := func(name string) hq.Change {
		var change hq.Change
		if err := json.Unmarshal([]byte(hqtest.Change(t, name)), &change); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return change
	}
	sent := []hq.TryItem{{Repo: "code", Setup: "app", Page: "admin"}}
	held, words := tryAnswer(read("edit.try"), sent, "")
	if len(held) != 2 || !strings.Contains(words, "Try: admin on app") || !strings.Contains(words, "(/hypoteka) on app") {
		t.Errorf("edit.try = %+v, %q; want HQ's two pages and their words", held, words)
	}
	held, words = tryAnswer(read("edit.try-none"), nil, "")
	if held == nil || len(held) != 0 || words != "" {
		t.Errorf("edit.try-none = %#v, %q; want an empty Try and no words", held, words)
	}
}

// HC-TRY-ANSWER — an HQ that answers the edit without try keeps no Try: the
// answer says the card opens each service's usual page.
// witness: internal/tools/hq_change_try.go | 	case held == nil && len(sent) > 0: → 	case held == nil && len(sent) > 9:
func TestDescribe_HCTryAnswer_AnHQKeepingNoTrySaysSo(t *testing.T) {
	t.Parallel()
	_, body, failed := describeWithTry(t, []TryPage{{Setup: "web", Path: "/hypoteka"}}, func(hq.ChangeEdit) string { return "" })
	if failed || !strings.Contains(body, "keeps no Try") {
		t.Errorf("describe answer = %s, want it to say this HQ keeps no Try", body)
	}
}

// HC-TRY-SHAPE — a Try out of the shape zcp owns is refused before anything
// is asked; try on any action but describe-change is refused.
// witness: internal/tools/hq_change_try.go | 		case (key == "") == (path == ""): → 		case key == "" && path == "":
// witness: internal/tools/hq_change_try.go | 		if seen[reads] { → 		if false {
// witness: internal/tools/workflow.go | 	case len(input.Try) > 0: → 	case false:
// witness: internal/tools/hq_change_try.go | 			in = repo → 			in = ""
// witness: internal/tools/hq_change_try.go | 			reads += "|page:" + key → 			reads += ""
// witness: internal/tools/hq_change_try.go | 		case setup == "": → 		case false:
func TestDescribe_HCTryShape_RefusesATryNoCardOpens(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		try  []TryPage
		bad  bool
	}{
		{"a declared page", []TryPage{{Setup: "web", Page: "admin"}}, false},
		{"a path with its caption", []TryPage{{Setup: "web", Path: "/hypoteka?step=2", Caption: "Mortgage"}}, false},
		{"a path on a second listener", []TryPage{{Setup: "web", Path: "/", Port: 8025}}, false},
		{"two captioned paths on one service", []TryPage{{Setup: "web", Path: "/a", Caption: "A"}, {Setup: "web", Path: "/c", Caption: "C"}}, false},
		{"a path HQ judges", []TryPage{{Setup: "web", Path: "/settings#password"}}, false},
		{"page and path", []TryPage{{Setup: "web", Page: "admin", Path: "/app"}}, true},
		{"neither", []TryPage{{Setup: "web"}}, true},
		{"a port beside a declared page", []TryPage{{Setup: "web", Page: "admin", Port: 3000}}, true},
		{"no setup", []TryPage{{Path: "/"}}, true},
		{"two that read alike", []TryPage{{Setup: "web", Path: "/a"}, {Setup: "web", Path: "/c"}}, true},
		{"two declared pages, each by its key", []TryPage{{Setup: "web", Page: "admin"}, {Setup: "web", Page: "orders"}}, false},
		{"the described repository named and left out", []TryPage{{Setup: "web", Path: "/a"}, {Repo: "code", Setup: "web", Path: "/c"}}, true},
		{"another repository's service", []TryPage{{Setup: "web", Path: "/a"}, {Repo: "shop", Setup: "web", Path: "/c"}}, false},
	} {
		if got := tryRefusal(tc.try, "code"); (got != nil) != tc.bad {
			t.Errorf("%s: refusal = %v, want refused: %t", tc.name, got, tc.bad)
		}
	}
	for _, input := range []WorkflowInput{
		{Action: "list", Try: []TryPage{{Setup: "web", Path: "/"}}},
		{Action: "open-change", Try: []TryPage{{Setup: "web", Path: "/"}}},
		{Action: "open-change", Description: "Adds a page.", Try: []TryPage{{Setup: "web", Path: "/"}}},
	} {
		if got := describeOnlyRefusal(input); got == nil || !strings.Contains(got.Suggestion, "describe it with try") {
			t.Errorf("try on %s = %v, want refused to describe-change", input.Action, got)
		}
	}
}

// HC-TRY-SETUP — a Try item of the described repository whose setup its
// zerops.yaml does not declare is refused, naming the setups it declares.
// witness: internal/tools/hq_change_try.go | 		if in != "" && in != repo || slices.Contains(setups, setup) { → 		if in != "" && in != repo || slices.Contains(setups, setup) || true {
// witness: internal/tools/hq_change_try.go | 	return doc.SetupNames() → 	return doc.SetupNames()[:0]
func TestDescribe_HCTrySetup_RefusesASetupItsZeropsYamlLacks(t *testing.T) {
	t.Parallel()
	ssh := &stubSSH{output: []byte("@@zcp-file zerops.yaml\nzerops:\n  - setup: app\n    run:\n      base: nodejs@22\n  - setup: appdev\n    run:\n      base: nodejs@22\n")}
	setups := knownSetups(t.Context(), ssh, descriptionCopy{name: "appdev", branch: "feature"}, []TryPage{{Setup: "web", Path: "/"}})
	if !slices.Equal(setups, []string{"app", "appdev"}) {
		t.Fatalf("known setups = %v, want app, appdev", setups)
	}
	got := trySetupRefusal([]TryPage{{Setup: "app", Path: "/a"}, {Setup: "web", Path: "/hypoteka"}}, "code", setups)
	if got == nil || !strings.Contains(got.Message, "try[1]") || !strings.Contains(got.Message, "app, appdev") {
		t.Errorf("refusal = %v, want try[1] refused naming app, appdev", got)
	}
	for _, try := range [][]TryPage{{{Setup: "app", Path: "/"}}, {{Repo: "shop", Setup: "web", Path: "/"}}} {
		if got := trySetupRefusal(try, "code", setups); got != nil {
			t.Errorf("try %+v refused: %v", try, got)
		}
	}
	if got := trySetupRefusal([]TryPage{{Setup: "web", Path: "/"}}, "code", nil); got != nil {
		t.Errorf("unread setups refused: %v", got)
	}
}

// HC-TRY-REFUSED — an edit HQ refuses as invalid is answered with HQ's
// reason and, when a Try went with it, that HQ judges the Try; never the
// same input again.
// witness: internal/tools/hq_change_description.go | 	if errors.As(err, &refused) && refused.Status == http.StatusBadRequest { → 	if false {
// witness: internal/tools/hq_change_description.go | 		if tried { → 		if false {
// witness: internal/tools/hq_change_description.go | caption), or give the description again without try. → caption), or describe without try.
// witness: internal/tools/hq_change_description.go | 	return fmt.Sprintf("try[%d]: %s", *refused.Item, field) → 	return "try: " + field
func TestDescribe_HCTryRefused_RelaysHQsReason(t *testing.T) {
	t.Parallel()
	refused := &hq.RefusedError{Status: 400, Code: "invalid", Reason: "invalid"}
	result := descriptionWriteFailure("", changeRef{Number: 7}, changeDescriptionResult{}, "draft #7", workflow.ChangeDescription{Text: "words"}, "abc1234", "",
		refused, nil, func() workflow.EditStep { return workflow.EditStep{} }, false, true, nil)
	body := resultText(t, result)
	if !result.IsError || !strings.Contains(body, "HQ judges the Try") || !strings.Contains(body, "the description again without try") || strings.Contains(body, "with the same input") {
		t.Errorf("answer = %s, want HQ's refusal of the Try relayed, never the same input", body)
	}
	item := 1
	named := &hq.RefusedError{Status: 400, Code: "invalid", Reason: "try_setup", Item: &item}
	result = descriptionWriteFailure("", changeRef{Number: 7}, changeDescriptionResult{}, "draft #7", workflow.ChangeDescription{Text: "words"}, "abc1234", "",
		named, nil, func() workflow.EditStep { return workflow.EditStep{} }, false, true, nil)
	if body := resultText(t, result); !strings.Contains(body, "try[1]: its setup") {
		t.Errorf("answer = %s, want the item and field HQ names", body)
	}
}
