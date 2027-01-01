package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/devservertest"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// handoverRig is a Mate with Draft #7 on branch feature of repository code,
// its dev pair apidev on the Draft's pushed head, and an HQ whose change
// routes answer is given and whose writes the rig records.
type handoverRig struct {
	d     devGitDeps
	srv   *mcp.Server
	mu    sync.Mutex
	edits []hq.ChangeEdit
	// open is HQ's answer to the read of the Draft's open change; "" is the
	// recorded ready one.
	open string
	// pushedYaml is the zerops.yaml HQ's git holds at the pushed head, "" for
	// a git without that commit.
	pushedYaml string
}

func newHandoverRig(t *testing.T, answer func(req *http.Request) (*http.Response, error)) *handoverRig {
	t.Helper()
	rig := &handoverRig{d: previewTestDeps(t)}
	writeDraftState(t, &rig.d)
	rig.d.ssh = &leaseStubSSH{fn: draftCheckout{}.checkout}
	ready := recordedOpenChange(t, "draft.ready")
	rig.d.httpClient = handoverHQ{rig: rig, checkLogDoer: func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodPatch:
			var edit hq.ChangeEdit
			if err := json.NewDecoder(req.Body).Decode(&edit); err != nil {
				return nil, fmt.Errorf("decode edit: %w", err)
			}
			rig.mu.Lock()
			rig.edits = append(rig.edits, edit)
			rig.mu.Unlock()
		case req.Method+" "+req.URL.Path == "GET /api/mate/changes":
			return previewTestAnswer(`{"change":` + cmp.Or(rig.open, ready) + `}`), nil
		}
		return answer(req)
	}}
	rig.srv = mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	engine := workflow.NewEngine(rig.d.stateDir, workflow.EnvContainer, nil)
	RegisterWorkflow(rig.srv, rig.d.client, rig.d.httpClient, rig.d.rt.ProjectID, nil, engine, nil, rig.d.stateDir, "zcp", nil, rig.d.ssh, rig.d.rt, "")
	return rig
}

// handoverHQ is the rig's HQ: its git holds the pushed head once the rig names
// that commit's zerops.yaml.
type handoverHQ struct {
	checkLogDoer
	rig *handoverRig
}

func (h handoverHQ) RunGit(ctx context.Context, dir string, env []string, stdin io.Reader, args []string) (stdout, stderr []byte, err error) {
	last := args[len(args)-1]
	switch {
	case h.rig.pushedYaml == "":
	case last == hqtest.PreviewHead:
		return nil, nil, nil
	case last == "zerops.yaml" && slices.Contains(args, "ls-tree"):
		return []byte("100644 blob b\tzerops.yaml\x00"), nil, nil
	case last == hqtest.PreviewHead+":zerops.yaml":
		return []byte(h.rig.pushedYaml), nil, nil
	}
	return h.checkLogDoer.RunGit(ctx, dir, env, stdin, args)
}

func (r *handoverRig) call(t *testing.T, input map[string]any) (string, bool) {
	t.Helper()
	result := callTool(t, r.srv, "zerops_workflow", input)
	return getTextContent(t, result), result.IsError
}

// callSilent is call while HQ does not answer: the wait for HQ passes in the
// bubble's time.
func (r *handoverRig) callSilent(t *testing.T, input map[string]any) (body string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) { body, _ = r.call(t, input) })
	return body
}

func (r *handoverRig) written() []hq.ChangeEdit {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.edits
}

func refusalCode(t *testing.T, body string) string {
	t.Helper()
	var wire ErrorWire
	if err := json.Unmarshal([]byte(body), &wire); err != nil {
		t.Fatalf("refusal %s: %v", body, err)
	}
	return wire.Code
}

// witness: internal/tools/hq_change_description.go | if !input.Handover.Bool() { → if false {
func TestDescribeChange_HCWorkNote_KeepsTheDraftWorking(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
		return previewTestAnswer(hqtest.Change(t, "edit.working")), nil
	})
	body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count."})
	edits := rig.written()
	if failed || len(edits) != 1 || edits[0].Handover || edits[0].Parts != nil ||
		len(edits[0].ExpectedHeads) != 1 || edits[0].ExpectedHeads["code"] != hqtest.PreviewHead ||
		edits[0].Body == nil || *edits[0].Body != "Adds the item count." {
		t.Fatalf("working note = %s, edits = %+v, want the body pinned to code's pushed head", body, edits)
	}
	if !strings.Contains(body, "stays working") || strings.Contains(body, "handed over") {
		t.Errorf("working note words = %s, want the Draft kept working", body)
	}
	t.Logf("working note sent %+v and said %s", edits[0], body)
}

// witness: internal/tools/hq_change_description.go | text: strings.TrimSpace(change.Body), → text: "",
// witness: internal/tools/hq_change_description.go | Replaced:       over.replaced, → Replaced:       strings.ToUpper(over.replaced),
// witness: internal/tools/hq_change_description.go | linesWithout(held.text, text)}, nil → linesWithout(held.text, text)}, err
// witness: internal/tools/hq_change_description.go | && !isPictureLine(line) && → &&
// witness: internal/tools/hq_change_description.go | words.text, words.heads = strings.TrimSpace(change.Revision.HeldBody), nil → words.heads = nil
// witness: internal/tools/hq_change_description.go | if !w.held || maps.Equal(w.heads, heads) { → if true {
// witness: internal/tools/hq_change_description.go | words.text, words.title, words.heads = c.Description.Text, → _, words.title, words.heads = c.Description.Text,
// witness: internal/tools/hq_change_description.go | if c.Description.Try != nil { → if true { words.try = nil }; if false {
// witness: internal/tools/hq_change_description.go | Heads: ask.Heads, Try: &try} → Heads: ask.Heads}
// witness: internal/tools/hq_change_description.go | if len(given) == 0 && len(w.try) > 0 { → if false {
// witness: internal/tools/hq_change_try.go | held := descriptionTry(answer) → held := descriptionTry(hq.Change{Revision: answer.Revision})
// witness: internal/tools/hq_change_description.go | pictureLine.MatchString(strings.TrimSpace(line)) → strings.HasPrefix(strings.TrimSpace(line), "<img ")
func TestDescribeChange_HCWordsHeld_ADescriptionTheAgentDoesNotGiveOrDropsIsNeverLostSilently(t *testing.T) {
	t.Parallel()
	const held = "Adds the item count.\n\nThe Pay button makes a real write.\n<img src=\"/a/1\" width=\"720\">"
	for _, tc := range []struct {
		name, held, description  string
		earlier                  string        // words HQ holds for an earlier state of the work
		unsent                   string        // words this Mate kept because HQ did not take them
		unsentTry                *[]hq.TryItem // the pages kept with them, nil from an older zcp
		lost                     bool          // HQ did not answer the first describe, which gives two pages
		unread                   bool
		accepted                 bool // HQ holds an accepted version and no Draft after it
		wantTry                  int  // HQ holds one page
		wantBody, wantReplaced   string
		wantRefusal, wantMessage string
	}{
		{name: "none given keeps the change's own", held: held, wantBody: held, wantTry: 1},
		{name: "none given on an accepted change", held: held, accepted: true, wantBody: held, wantTry: 1},
		{name: "none given and newer words HQ did not take", held: held, unsent: "Sorted, too.", wantBody: "Sorted, too.", wantTry: 1},
		{name: "none given and newer words with their own pages", held: held, unsent: "Sorted, too.", unsentTry: &[]hq.TryItem{{}, {}}, wantBody: "Sorted, too.", wantTry: 2},
		{name: "none given and newer words without a page", held: held, unsent: "Sorted, too.", unsentTry: &[]hq.TryItem{}, wantBody: "Sorted, too."},
		{name: "none given after a describe HQ did not answer", held: held, lost: true, wantBody: "Sorted, too.", wantTry: 2},
		{name: "none given and none held", wantRefusal: platform.ErrInvalidParameter, wantMessage: "pushed to or got a working note since"},
		{name: "none given and an unreadable change", unread: true, wantRefusal: platform.ErrUnknown, wantMessage: "was not read"},
		{name: "a new one names what it leaves out", held: held, description: "Adds the item count.\nSorted.",
			wantBody: "Adds the item count.\nSorted.", wantReplaced: "The Pay button makes a real write."},
		{name: "a new one names what it leaves out of the words before the push", earlier: held, description: "Adds the item count.",
			wantBody: "Adds the item count.", wantReplaced: "The Pay button makes a real write."},
		{name: "a new one names the words beside a picture it leaves out", held: "Adds the item count.\n<img src=\"/a/1\" width=\"720\"> The Pay button makes a real write.", description: "Adds the item count.",
			wantBody: "Adds the item count.", wantReplaced: "<img src=\"/a/1\" width=\"720\"> The Pay button makes a real write."},
		{name: "none given and words from before the push", earlier: held, wantRefusal: platform.ErrInvalidParameter, wantMessage: "The Pay button makes a real write."},
		{name: "a new one over an unreadable change", unread: true, description: "Sorted.", wantBody: "Sorted."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var silent atomic.Bool
			editAnswer := hqtest.Change(t, "edit.working")
			rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
				if silent.Load() {
					return nil, errors.New("HQ did not answer")
				}
				return previewTestAnswer(editAnswer), nil
			})
			var change map[string]any
			if err := json.Unmarshal([]byte(recordedOpenChange(t, "draft.ready")), &change); err != nil {
				t.Fatal(err)
			}
			change["body"] = tc.held
			if tc.unsent != "" {
				number := int(change["number"].(float64))
				if err := workflow.UpsertHQChange(rig.d.stateDir, "app", number, func(c *workflow.HQChange, _ bool) error {
					c.Repos, c.Branch, c.Description = []string{"code"}, "feature", &workflow.ChangeDescription{Text: tc.unsent, Change: number, Heads: map[string]string{"code": hqtest.PreviewHead}, Try: tc.unsentTry}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			raw, err := json.Marshal(change)
			if err != nil {
				t.Fatal(err)
			}
			rig.open = withRevisionTry(t, string(raw), `[{"repo":"code","setup":"web","path":"/count"}]`)
			if tc.earlier != "" {
				if err := json.Unmarshal([]byte(rig.open), &change); err != nil {
					t.Fatal(err)
				}
				change["revision"].(map[string]any)["heldBody"] = tc.earlier
				if raw, err = json.Marshal(change); err != nil {
					t.Fatal(err)
				}
				rig.open = string(raw)
			}
			if tc.accepted {
				if err := json.Unmarshal([]byte(rig.open), &change); err != nil {
					t.Fatal(err)
				}
				change["acceptedVersion"] = map[string]any{"number": 1, "repos": change["repos"], "try": change["revision"].(map[string]any)["try"]}
				delete(change, "revision")
				if raw, err = json.Marshal(change); err != nil {
					t.Fatal(err)
				}
				rig.open = withStanding(t, string(raw), "change.mergeable")
				editAnswer = rig.open
			}
			if tc.unread {
				rig.open = "7"
			}
			input := map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature"}
			if tc.lost {
				silent.Store(true)
				first := maps.Clone(input)
				first["description"] = "Sorted, too."
				first["try"] = []map[string]any{{"setup": "web", "path": "/a", "caption": "A"}, {"setup": "web", "path": "/b", "caption": "B"}}
				if body := rig.callSilent(t, first); !strings.Contains(body, "The words are kept") {
					t.Fatalf("a describe HQ did not answer = %s, want the words kept", body)
				}
				silent.Store(false)
				rig.mu.Lock()
				rig.edits = nil
				rig.mu.Unlock()
			}
			if tc.description != "" {
				input["description"] = tc.description
			}
			body, failed := rig.call(t, input)
			edits := rig.written()
			if tc.wantRefusal != "" {
				if !failed || refusalCode(t, body) != tc.wantRefusal || !strings.Contains(body, tc.wantMessage) || len(edits) != 0 {
					t.Fatalf("describe = %s, edits %+v; want %s saying %q and nothing written", body, edits, tc.wantRefusal, tc.wantMessage)
				}
				return
			}
			var answer changeDescriptionResult
			if err := json.Unmarshal([]byte(body), &answer); err != nil || failed || len(edits) != 1 {
				t.Fatalf("describe = %s, edits %+v, want one write", body, edits)
			}
			if edits[0].Body == nil || *edits[0].Body != tc.wantBody || answer.Replaced != tc.wantReplaced {
				t.Errorf("wrote %+v and replaced %q, want %q and %q", edits[0], answer.Replaced, tc.wantBody, tc.wantReplaced)
			}
			if edits[0].Try == nil || len(*edits[0].Try) != tc.wantTry {
				t.Errorf("wrote the Try %v, want %d pages", edits[0].Try, tc.wantTry)
			}
			if tc.accepted && (len(answer.Try) != 1 || answer.Try[0].Path != "/count" || !strings.Contains(answer.Message, "Try: /count on web")) {
				t.Errorf("accepted description returned %v and %q, want the page /count on web", answer.Try, answer.Message)
			}
		})
	}
}

// Every state of the words this Mate kept against every state of HQ's own.
// witness: internal/tools/hq_change_description.go | words.text, words.title, words.heads = c.Description.Text, c.Description.Title, c.Description.Heads → words.text, words.title = c.Description.Text, c.Description.Title
// witness: internal/tools/hq_change_description.go | Heads: ask.Heads, Try: &try} → Heads: map[string]string{target.Repo: workcopy.head}, Try: &try}
// witness: internal/tools/hq_change_description.go | return ask, checked, over.refusedAt(target.Branch, ask.Heads) → return ask, checked, nil
// witness: internal/tools/hq_change_description.go | Title: cmp.Or(title, over.title), → Title: title,
func TestDescribeChange_HCWordsCommit_WordsAreWrittenOnlyAtTheCommitsTheyWereWrittenFor(t *testing.T) {
	t.Parallel()
	const kept, held, earlier = "Sorts the list.", "Adds the count.", "Adds a list."
	moved := strings.Repeat("b", 40)
	type heads map[string]string
	before := heads{"code": hqtest.PreviewHead, "web": hqtest.PreviewHead}
	codeMoved, webMoved := heads{"code": moved, "web": hqtest.PreviewHead}, heads{"code": hqtest.PreviewHead, "web": moved}
	const atPins, atOther, heldBack, none = "words at these commits", "words at other commits", "words from before", "no words"
	for _, tc := range []struct {
		name string
		now  heads // the commits the bare describe pins; the kept words are written at before
		// keeps is how the kept words got there: "lost" by a describe HQ did
		// not answer, "older" by a zcp that kept one commit, "" for none.
		keeps string
		hq    string
		// later are the change's heads once HQ's words are read.
		later         heads
		writes, quote string
	}{
		{name: "nothing kept", now: before, hq: atPins, writes: held},
		{name: "nothing kept", now: before, hq: atOther, quote: held},
		{name: "nothing kept", now: before, hq: heldBack, quote: earlier},
		{name: "nothing kept", now: before, hq: none, quote: "none was written"},
		{name: "nothing kept, moved between the reads", now: before, hq: atPins, later: webMoved, quote: held},
		{name: "kept at these commits", now: before, keeps: "lost", hq: atPins, writes: kept},
		{name: "kept at these commits", now: before, keeps: "lost", hq: atOther, writes: kept},
		{name: "kept at these commits", now: before, keeps: "lost", hq: heldBack, writes: kept},
		{name: "kept at these commits", now: before, keeps: "lost", hq: none, writes: kept},
		{name: "kept, then a commit", now: codeMoved, keeps: "lost", hq: atPins, quote: kept},
		{name: "kept, then a commit", now: codeMoved, keeps: "lost", hq: atOther, quote: kept},
		{name: "kept, then a commit", now: codeMoved, keeps: "lost", hq: heldBack, quote: kept},
		{name: "kept, then a commit", now: codeMoved, keeps: "lost", hq: none, quote: kept},
		{name: "kept, then a commit in another repository", now: webMoved, keeps: "lost", hq: atPins, quote: kept},
		{name: "kept, then a commit in another repository", now: webMoved, keeps: "lost", hq: atOther, quote: kept},
		{name: "kept, then a commit in another repository", now: webMoved, keeps: "lost", hq: heldBack, quote: kept},
		{name: "kept, then a commit in another repository", now: webMoved, keeps: "lost", hq: none, quote: kept},
		{name: "kept by an older zcp", now: before, keeps: "older", hq: atPins, quote: kept},
		{name: "kept by an older zcp", now: before, keeps: "older", hq: none, quote: kept},
	} {
		t.Run(tc.name+" and HQ holds "+tc.hq, func(t *testing.T) {
			t.Parallel()
			var silent atomic.Bool
			rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
				if silent.Load() {
					return nil, errors.New("HQ did not answer")
				}
				return previewTestAnswer(hqtest.Change(t, "edit.working")), nil
			})
			standsAt := func(open, state heads, body, heldBody string) {
				t.Helper()
				repos := func(at heads) string {
					return fmt.Sprintf(`"repos":[{"repo":"code","head":%q},{"repo":"web","head":%q}]`, at["code"], at["web"])
				}
				rig.d.rt.HQ.HTTP.(*stateAnswerHQ).set(strings.Replace(hqtest.DraftState("code"),
					`"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"}]`, repos(state), 1))
				rig.open = fmt.Sprintf(`{"number":7,"branch":"feature","state":"open",%s,"body":%q,"revision":{"heads":{"code":%q,"web":%q},"text":"r1","state":"working","heldBody":%q}}`,
					repos(open), body, open["code"], open["web"], heldBody)
			}
			input := map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature"}
			switch tc.keeps {
			case "lost":
				silent.Store(true)
				standsAt(before, before, held, "")
				first := maps.Clone(input)
				first["description"], first["title"] = kept, "Sorted"
				if answer := rig.callSilent(t, first); !strings.Contains(answer, "The words are kept") {
					t.Fatalf("a describe HQ did not answer = %s, want the words kept", answer)
				}
				silent.Store(false)
				rig.mu.Lock()
				rig.edits = nil
				rig.mu.Unlock()
			case "older":
				if err := workflow.UpsertHQChange(rig.d.stateDir, "app", 7, func(c *workflow.HQChange, _ bool) error {
					c.Repos, c.Branch, c.Description = []string{"code"}, "feature", &workflow.ChangeDescription{Text: kept, Change: 7}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			open, state, body, heldBody := tc.now, tc.now, held, ""
			switch tc.hq {
			case atOther:
				open = heads{"code": strings.Repeat("c", 40), "web": tc.now["web"]}
			case heldBack:
				body, heldBody = "", earlier
			case none:
				body = ""
			}
			if tc.later != nil {
				state = tc.later
			}
			standsAt(open, state, body, heldBody)
			rig.d.ssh.(*leaseStubSSH).fn = draftCheckout{head: tc.now["code"]}.checkout

			answer, failed := rig.call(t, input)
			edits := rig.written()
			if tc.quote != "" {
				if !failed || refusalCode(t, answer) != platform.ErrInvalidParameter || !strings.Contains(answer, tc.quote) || len(edits) != 0 {
					t.Fatalf("describe = %s, wrote %+v; want a refusal saying %q and nothing written", answer, edits, tc.quote)
				}
				return
			}
			if failed || len(edits) != 1 || edits[0].Body == nil || *edits[0].Body != tc.writes || !maps.Equal(edits[0].ExpectedHeads, tc.now) {
				t.Fatalf("describe = %s, wrote %+v; want %q at %v", answer, edits, tc.writes, tc.now)
			}
			if sent := edits[0].Title; tc.writes == kept && (sent == nil || *sent != "Sorted") {
				t.Errorf("wrote the title %v, want the one kept with the words", sent)
			}
		})
	}
}

// An open-change that finds the branch's change open and brings a description
// names the lines that one leaves out, as describe-change does.
// witness: internal/tools/hq_change_description.go | if openedPick == nil || !openedPick.Created { → if openedPick == nil {
// witness: internal/tools/hq_change_open.go | , Created: opened.Created} → , Created: true}
func TestOpenChange_HCWordsHeldOpen_AnOpenOverAnOpenChangeNamesTheWordsItReplaces(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for _, handed := range []bool{false, true} {
		t.Run(fmt.Sprintf("handed=%t", handed), func(t *testing.T) {
			t.Parallel()
			lab := newHQLab(t)
			lab.wire()
			lab.pushFromMain("fix-login", map[string]string{"login.js": "the fix\n"})
			open := func(words string) (changeOpenResult, changeDescriptionResult) {
				t.Helper()
				res, _, err := handleOpenChange(t.Context(), lab.hq.client(), ops.LeaseDeps{SSH: lab.ssh, StateDir: lab.stateDir, GitRelay: lab.gitRelay}, lab.rt, serverWork{},
					WorkflowInput{Service: "appdev", Branch: "fix-login", Title: "Fix the login", Description: words})
				if err != nil {
					t.Fatal(err)
				}
				var answer struct {
					changeOpenResult
					Description changeDescriptionResult `json:"description"`
				}
				text := resultText(t, res)
				if err := json.Unmarshal([]byte(text), &answer); err != nil || res.IsError || !answer.Description.Described {
					t.Fatalf("open-change with a description = %s", text)
				}
				return answer.changeOpenResult, answer.Description
			}
			first, described := open("Fixes the login.\n\nThe reset mail goes to real people.")
			if !first.Created || described.Replaced != "" {
				t.Fatalf("the first open = %+v, %+v, want it created and nothing replaced", first, described)
			}
			if handed {
				lab.hq.mu.Lock()
				lab.hq.handed[fmt.Sprintf("appdev#%d", first.PullRequest)] = true
				lab.hq.mu.Unlock()
				lab.snapshotMate(t.Context())
			}
			again, described := open("Fixes the login.")
			if again.Created || again.PullRequest != first.PullRequest || described.Replaced != "The reset mail goes to real people." {
				t.Errorf("the open over it = %+v, replaced %q, want #%d and the line it leaves out", again, described.Replaced, first.PullRequest)
			}
		})
	}
}

// A call that takes new pictures and gives no words drops the ones the kept
// words end with.
// witness: internal/tools/hq_change_description.go | if shoots { → if !shoots {
// witness: internal/tools/hq_change_description.go | return held, held.refusedAt(target.Branch, pins) → _ = pins; return held, nil
// witness: internal/tools/hq_change_description.go | || isPictureLine(lines[len(lines)-1])) { → ) {
func TestDescribeChange_HCWordsHeldShoot_NewPicturesReplaceTheOldOnes(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, nil)
	var change map[string]any
	if err := json.Unmarshal([]byte(recordedOpenChange(t, "draft.ready")), &change); err != nil {
		t.Fatal(err)
	}
	change["body"] = "Adds the count.\n\n![the list](shot-1)\n\nIt sorts.\n\n<img alt=\"a\" src=\"/a/1\">\n\n![b](shot-2)\n"
	raw, err := json.Marshal(change)
	if err != nil {
		t.Fatal(err)
	}
	rig.open = string(raw)
	hqc, linked := openHQ(rig.d.httpClient, rig.d.rt)
	if !linked {
		t.Fatal("the rig's Mate is not linked")
	}
	over, err := wordsOverHeld(t.Context(), hqc, rig.d.stateDir, changeTarget{AppID: "app", Repo: "code", Branch: "feature"}, hqtest.PreviewHead, "", true)
	if want := "Adds the count.\n\n![the list](shot-1)\n\nIt sorts."; err != nil || over.text != want {
		t.Errorf("kept words = %q, %v, want %q", over.text, err, want)
	}

	change["revision"].(map[string]any)["heldBody"], change["body"] = change["body"], ""
	if raw, err = json.Marshal(change); err != nil {
		t.Fatal(err)
	}
	rig.open = string(raw)
	_, err = wordsOverHeld(t.Context(), hqc, rig.d.stateDir, changeTarget{AppID: "app", Repo: "code", Branch: "feature"}, hqtest.PreviewHead, "", true)
	if err == nil || !strings.HasSuffix(strings.TrimSpace(strings.SplitN(err.Error(), "It sorts.", 2)[0]), "![the list](shot-1)") || strings.Contains(err.Error(), "shot-2") {
		t.Errorf("words from before the push are quoted as %v, want them without the pictures at their end", err)
	}
}

// A working note written for one revision never lands on a newer one HQ
// holds (head_moved), and one that changed nothing on a handed-over Draft
// says the Draft is still offered.
// witness: internal/tools/hq_change_description.go | edit.ExpectedHeads = ask.Heads → _ = ask.Heads
// witness: internal/tools/hq_change_description.go | if draft := standing.Draft; draft != nil && draft.Kind == hq.DraftReady { → if false {
func TestDescribeChange_HCWorkNotePin_PinsTheNoteAndReadsTheStanding(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
		return previewTestAnswer(withStanding(t, hqtest.Change(t, "edit.working"), "draft.ready")), nil
	})
	body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count."})
	edits := rig.written()
	if failed || len(edits) != 1 || edits[0].Handover || edits[0].ExpectedHeads["code"] != hqtest.PreviewHead {
		t.Fatalf("working note = %s, edits = %+v, want a note pinned to code's pushed head", body, edits)
	}
	if strings.Contains(body, "stays working") || !strings.Contains(body, "handover stands") {
		t.Errorf("unchanged note on a ready Draft = %s, want the handover standing", body)
	}
}

// withStanding is a recorded change answer with HQ's recorded standing name.
func withStanding(t *testing.T, answer, standing string) string {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(answer), &fields); err != nil {
		t.Fatal(err)
	}
	target := fields
	if inner, ok := fields["change"]; ok {
		if err := json.Unmarshal(inner, &target); err != nil {
			t.Fatal(err)
		}
	}
	target["standing"] = json.RawMessage(hqtest.Standing(t, standing))
	if _, ok := fields["change"]; ok {
		data, err := json.Marshal(target)
		if err != nil {
			t.Fatal(err)
		}
		fields["change"] = data
	}
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A repository joined to the change whose branch stands at main holds no head
// in HQ's revision, so the handover pins the repositories with a head alone
// and needs no copy of the other.
// witness: internal/tools/hq_change_description.go | pins := make(map[string]string, len(held)) → pins := map[string]string{"web": ""}
func TestDescribeChange_HCHandoverAtMain_PinsOnlyTheReposWithAHead(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
		return previewTestAnswer(hqtest.Change(t, "edit.handover")), nil
	})
	joined := strings.Replace(hqtest.DraftState("code"), `"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"}]`,
		`"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"},{"repo":"web","head":null}]`, 1)
	rig.d.rt.HQ.HTTP.(*stateAnswerHQ).set(joined)
	body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true})
	edits := rig.written()
	if failed || len(edits) != 1 || len(edits[0].ExpectedHeads) != 1 || edits[0].ExpectedHeads["code"] != hqtest.PreviewHead {
		t.Fatalf("handover with web at main = %s, edits = %+v, want code's head alone", body, edits)
	}
}

// witness: internal/tools/hq_change_description.go | case r.Handover != nil, handedOver && current != nil: → case false:
// witness: internal/hq/changes.go | if edit.Handover && change.Handover == nil { → if false {
func TestDescribeChange_HCHandover_SendsTheHeadsAndReadsTheAcknowledgement(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, recording, code string
	}{
		{name: "acknowledged", recording: "edit.handover"},
		{name: "unacknowledged", recording: "edit.working", code: platform.ErrAPIError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
				return previewTestAnswer(hqtest.Change(t, tc.recording)), nil
			})
			body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true})
			edits := rig.written()
			if len(edits) != 1 || !edits[0].Handover || edits[0].Parts != nil || edits[0].ExpectedHeads["code"] != hqtest.PreviewHead || len(edits[0].ExpectedHeads) != 1 {
				t.Fatalf("handover sent %+v, want handover at code's pushed head stating no parts", edits)
			}
			if tc.code != "" {
				if !failed || refusalCode(t, body) != tc.code || !strings.Contains(body, "not handed over") {
					t.Errorf("unacknowledged handover = %s, want %s naming it not handed over", body, tc.code)
				}
				return
			}
			var answer changeDescriptionResult
			if err := json.Unmarshal([]byte(body), &answer); err != nil || failed || answer.Handover == nil || answer.Handover.Heads["code"] != hqtest.PreviewHead {
				t.Fatalf("handover = %s, want HQ's acknowledgement at code's head", body)
			}
			if !strings.Contains(answer.Message, "handed over at") || strings.Contains(answer.Message, "not handed over") || strings.Contains(answer.Message, "builds") {
				t.Errorf("handover message = %s, want handed over at the pushed head and no build promised", answer.Message)
			}
		})
	}
}

// A repair's handover is HQ's to build: the Accept a failed build kept is
// pressed again in the handover's write, and the answer says the repair
// builds with no person's press; once the failed builds ended that Accept, it
// says the repair waits for the person's. An Acceptance the Draft already had
// before the handover is no press of the handover's.
// witness: internal/tools/hq_change_description.go | result.pressed = handoverPressOf(ask.Scope, before, answer, lost) → result.pressed = handoverPressOf(ask.Scope, before, hq.Change{}, lost)
// witness: internal/tools/hq_change_description.go | && (before == nil || draftKind(before.Standing) != hq.DraftAccepting) → && true
// witness: internal/tools/hq_change_description.go | case r.pressed == pressedAfterFailure && r.Handover != nil: → case false:
// witness: internal/tools/hq_change_description.go | case scope == hq.ScopeAdded && before != nil && before.ProtectsAcceptance(): → case false:
// witness: internal/tools/hq_change_description.go | result.scope = ask.Scope → result.scope = hq.ScopeRepair
func TestDescribeChange_RPRepair_TheRepairsHandoverSaysItBuildsAgain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, before, answer string
		added, kept          bool
		want, never          []string
	}{
		{name: "a kept acceptance builds the repair", before: "draft.failed", answer: "draft.accepting.building",
			want: []string{"handed over at", "HQ accepted it again in this handover", "builds with no person's press"}, never: []string{"Tell the author", "waits for the person's"}},
		{name: "an ended acceptance waits for the person", before: "draft.failed", answer: "draft.ready.after-failure",
			want: []string{"handed over at", "No acceptance stands on it since its failed build, so this repair waits for the person's", "tell the author"}, never: []string{"accepted it again"}},
		{name: "added work after the acceptance ended is no repair", before: "draft.failed", answer: "draft.ready.after-failure", added: true,
			want: []string{"so this added work waits for the person's", "tell the author"}, never: []string{"repair", "accepted it again", "This added work ended the acceptance"}},
		{name: "added work ends a kept acceptance", before: "draft.failed", answer: "draft.ready.after-failure", added: true, kept: true,
			want: []string{"This added work ended the acceptance"}, never: []string{"failed build", "accepted it again"}},
		{name: "an acceptance from before the handover", before: "draft.accepting.building", answer: "draft.accepting.building",
			never: []string{"accepted it again", "waits for the person's"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
				return previewTestAnswer(withStanding(t, hqtest.Change(t, "edit.handover"), tc.answer)), nil
			})
			state := hqtest.DraftState("code")
			rig.d.rt.HQ.HTTP.(*stateAnswerHQ).set(strings.Replace(state, `"previewBuild":null`, `"standing":`+hqtest.Standing(t, tc.before)+`,"acceptKept":`+strconv.FormatBool(tc.kept)+`,"previewBuild":null`, 1))
			scope := hq.ScopeRepair
			if tc.added {
				scope = hq.ScopeAdded
			}
			body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Repairs the item count.", "handover": true, "handoverScope": scope})
			var answer changeDescriptionResult
			if err := json.Unmarshal([]byte(body), &answer); err != nil || failed || answer.Handover == nil {
				t.Fatalf("repair handover = %s, want HQ's acknowledgement", body)
			}
			for _, want := range tc.want {
				if !strings.Contains(answer.Message, want) {
					t.Errorf("message %q lacks %q", answer.Message, want)
				}
			}
			for _, never := range tc.never {
				if strings.Contains(answer.Message, never) {
					t.Errorf("message %q says %q", answer.Message, never)
				}
			}
		})
	}
}

// writePartPairs records the pairs of repository code whose main's previews
// are apistage and webstage.
func writePartPairs(t *testing.T, stateDir string) {
	t.Helper()
	for _, pair := range [][2]string{{"apidev", "apistage"}, {"webdev", "webstage"}} {
		meta := &workflow.ServiceMeta{Hostname: pair[0], PrimarySetupName: "dev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"},
			Stages: []topology.StageRef{{Hostname: pair[1], SetupName: "prod"}}}
		if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
			t.Fatal(err)
		}
	}
}

// witness: internal/hq/changes.go | `json:"parts,omitzero"` → `json:"parts,omitempty"`
func TestDescribeChange_HCNoParts_OnlyAnExplicitEmptySelectionSendsAnEmptyArray(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, parts string
		present     bool
	}{
		{"omitted", "", false},
		{"explicitly empty", "[]", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
				return previewTestAnswer(hqtest.Change(t, "edit.handover")), nil
			})
			writePartPairs(t, rig.d.stateDir)
			input := map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Updates the guide.", "handover": true}
			if tc.parts != "" {
				input["parts"] = tc.parts
			}
			body, failed := rig.call(t, input)
			edits := rig.written()
			if failed || len(edits) != 1 || !edits[0].Handover {
				t.Fatalf("handover = %s, edits %+v", body, edits)
			}
			if got := edits[0].Parts; len(got) != 0 || (got != nil) != tc.present {
				t.Errorf("parts = %#v, want zero entries with field present = %t", got, tc.present)
			}
		})
	}
}

// witness: internal/tools/hq_change_description.go | edit.Handover, edit.Parts = true, ask.Parts → edit.Handover = true
// witness: internal/tools/hq_change_description.go | 			unknown = append(unknown, name) → 			parts = append(parts, hq.PartRef{Repo: "code", Part: name})
// witness: internal/tools/hq_change_description.go | (name == meta.Hostname || name == stage.SetupName || name == meta.PrimarySetupName) → false
// witness: internal/tools/hq_change_description.go | if len(named) != 1 { → if len(named) == 0 {
// witness: internal/tools/hq_change_description.go | if !slices.Contains(parts, named[0]) { → if true {
// witness: internal/tools/hq_change_description.go | if name = strings.TrimSpace(name); name != "" && !slices.Contains(names, name) { → if name = strings.TrimSpace(name); name != "" {
func TestDescribeChange_HCParts_AHandoverSendsTheStatedPartsAndNothingUnstated(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, parts string
		want        []hq.PartRef
		refused     bool
		says        string
	}{
		{name: "one part stated", parts: "apistage", want: []hq.PartRef{{Repo: "code", Part: "apistage"}}},
		{name: "each stated part once", parts: " webstage, apistage,webstage ", want: []hq.PartRef{{Repo: "code", Part: "webstage"}, {Repo: "code", Part: "apistage"}}},
		{name: "none stated", parts: ""},
		{name: "a part by its dev half", parts: "apidev", want: []hq.PartRef{{Repo: "code", Part: "apistage"}}},
		{name: "a part by its dev half and its preview", parts: "apidev,apistage", want: []hq.PartRef{{Repo: "code", Part: "apistage"}}},
		{name: "a part no pair records", parts: "apistage,dbstage", refused: true, says: "dbstage"},
		{name: "a part no pair records, stated twice", parts: "dbstage,dbstage", refused: true, says: "dbstage"},
		{name: "a setup several parts build with", parts: "prod", refused: true, says: "prod"},
		{name: "a repository of several parts", parts: "code", refused: true, says: "code"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
				return previewTestAnswer(hqtest.Change(t, "edit.handover")), nil
			})
			writePartPairs(t, rig.d.stateDir)
			input := map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true}
			if tc.parts != "" {
				input["parts"] = tc.parts
			}
			body, failed := rig.call(t, input)
			edits := rig.written()
			if tc.refused {
				if !failed || refusalCode(t, body) != platform.ErrInvalidParameter || len(edits) != 0 ||
					!strings.Contains(body, "named "+tc.says+".") || !strings.Contains(body, "apistage, webstage") {
					t.Errorf("an unrecorded part = %s, edits %+v; want INVALID_PARAMETER before HQ is asked, naming it and the parts it may state", body, edits)
				}
				return
			}
			if failed || len(edits) != 1 || !slices.Equal(edits[0].Parts, tc.want) {
				t.Fatalf("handover = %s, edits %+v; want the parts %+v", body, edits, tc.want)
			}
		})
	}
}

// A handover offers only the commit the agent stands on: a copy with
// uncommitted work is refused before HQ is asked, so the person never judges
// a Preview built without what the agent ran. A working note from the same
// copy offers nothing and is sent.
// witness: internal/tools/hq_change_description.go | if addressed.dirty { → if false {
func TestDescribeChange_HCHandoverDirty_RefusesBeforeHQ(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
		return previewTestAnswer(hqtest.Change(t, "edit.working")), nil
	})
	rig.d.ssh = &leaseStubSSH{fn: draftCheckout{dirty: true}.checkout}
	rig.srv = mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	engine := workflow.NewEngine(rig.d.stateDir, workflow.EnvContainer, nil)
	RegisterWorkflow(rig.srv, rig.d.client, rig.d.httpClient, rig.d.rt.ProjectID, nil, engine, nil, rig.d.stateDir, "zcp", nil, rig.d.ssh, rig.d.rt, "")
	body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true})
	if edits := rig.written(); len(edits) != 0 {
		t.Fatalf("dirty handover sent %+v, want nothing sent", edits)
	}
	if !failed || refusalCode(t, body) != platform.ErrPrerequisiteMissing || !strings.Contains(body, "Nothing was handed over") || !strings.Contains(body, "uncommitted work") {
		t.Fatalf("dirty handover = %s, want PREREQUISITE_MISSING naming the uncommitted work", body)
	}
	body, failed = rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count."})
	if edits := rig.written(); failed || len(edits) != 1 || edits[0].Handover {
		t.Fatalf("working note from a dirty copy = %s, edits %+v, want the note sent", body, edits)
	}
}

// hostCheckouts answers each dev service's checkout read from its own copy.
type hostCheckouts struct {
	*leaseStubSSH
	hosts map[string]draftCheckout
}

func (h hostCheckouts) ExecSSH(_ context.Context, host, command string) ([]byte, error) {
	return h.hosts[host].checkout(command)
}

func (h hostCheckouts) ExecSSHStdin(ctx context.Context, host, command string, _ []byte) ([]byte, error) {
	return h.ExecSSH(ctx, host, command)
}

// A dirty copy of another repository the change spans is work the handover
// would not offer as well: refused before HQ is asked, naming that repository.
// witness: internal/tools/hq_change_description.go | if len(dirty) > 0 { → if false {
// witness: internal/tools/hq_change_description.go | copy.head, copy.branch, copy.dirty = head, at, dirty → copy.head, copy.branch, copy.dirty = head, at, dirty && false
func TestDescribeChange_HCHandoverDirtyOther_RefusesAnotherRepositorysDirtyCopy(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(req *http.Request) (*http.Response, error) {
		t.Errorf("a handover with a dirty web copy sent %s %s", req.Method, req.URL.Path)
		return nil, errors.New("unexpected call to HQ")
	})
	two := strings.Replace(hqtest.DraftState("code"), `"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"}]`,
		`"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"},{"repo":"web","head":"`+hqtest.PreviewHead+`"}]`, 1)
	rig.d.rt.HQ.HTTP.(*stateAnswerHQ).set(two)
	if err := workflow.WriteServiceMeta(rig.d.stateDir, &workflow.ServiceMeta{Hostname: "webdev", PrimarySetupName: "dev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "web"}}); err != nil {
		t.Fatal(err)
	}
	rig.d.ssh = hostCheckouts{leaseStubSSH: &leaseStubSSH{}, hosts: map[string]draftCheckout{"apidev": {}, "webdev": {dirty: true}}}
	rig.srv = mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	engine := workflow.NewEngine(rig.d.stateDir, workflow.EnvContainer, nil)
	RegisterWorkflow(rig.srv, rig.d.client, rig.d.httpClient, rig.d.rt.ProjectID, nil, engine, nil, rig.d.stateDir, "zcp", nil, rig.d.ssh, rig.d.rt, "")
	body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true})
	if !failed || refusalCode(t, body) != platform.ErrPrerequisiteMissing || !strings.Contains(body, "in web holds uncommitted work") {
		t.Fatalf("handover with a dirty web copy = %s, want PREREQUISITE_MISSING naming web", body)
	}
}

// A handover always names the addressed copy's commit, also where HQ holds no
// head of that repository yet, so HQ never takes an offer without it.
// witness: internal/tools/hq_change_description.go | held[target.Repo] = cmp.Or(held[target.Repo], addressed.head) → _ = cmp.Or(held[target.Repo], addressed.head)
func TestDescribeChange_HCHandoverAddressed_PinsTheAddressedCommitHQHasNoHeadOf(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
		return previewTestAnswer(hqtest.Change(t, "edit.handover")), nil
	})
	unpushed := strings.Replace(hqtest.DraftState("code"), `"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"}]`,
		`"repos":[{"repo":"code","head":null},{"repo":"web","head":"`+hqtest.PreviewHead+`"}]`, 1)
	rig.d.rt.HQ.HTTP.(*stateAnswerHQ).set(unpushed)
	if err := workflow.WriteServiceMeta(rig.d.stateDir, &workflow.ServiceMeta{Hostname: "webdev", PrimarySetupName: "dev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "web"}}); err != nil {
		t.Fatal(err)
	}
	rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true})
	edits := rig.written()
	if len(edits) != 1 || edits[0].ExpectedHeads["code"] != hqtest.PreviewHead || edits[0].ExpectedHeads["web"] != hqtest.PreviewHead {
		t.Fatalf("handover sent %+v, want code's commit beside web's", edits)
	}
}

// A handover HQ never confirmed is not repeated blind: standing is read
// first, so the same input never offers heads that moved meanwhile. A
// working note's words stay kept for the next call.
// witness: internal/tools/hq_change_description.go | case handover && !hqAnswered(err): → case false:
func TestDescribeChange_HCHandoverUnknown_ReadsStandingBeforeAgain(t *testing.T) {
	t.Parallel()
	for _, handover := range []bool{true, false} {
		t.Run(fmt.Sprintf("handover %t", handover), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
					if !handover {
						return previewTestAnswer(`{"number":`), nil
					}
					return nil, errors.New("connection reset")
				})
				body, _ := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": handover})
				if !strings.Contains(body, "for two minutes") {
					t.Errorf("answer = %s, want it to say how long HQ was asked", body)
				}
				if handover {
					if !strings.Contains(body, "whether it was taken is not known") || !strings.Contains(body, "action=status first") || strings.Contains(body, "same input") {
						t.Errorf("unknown handover = %s, want standing read first, never the same input again", body)
					}
					return
				}
				if !strings.Contains(body, `"described":false`) || !strings.Contains(body, `"kept":true`) || !strings.Contains(body, "same input") {
					t.Errorf("unconfirmed note = %s, want its words kept for the same call again", body)
				}
				ledger, err := workflow.ListHQChanges(rig.d.stateDir)
				if err != nil || len(ledger) != 1 || ledger[0].Description == nil || ledger[0].Description.Text != "Adds the item count." {
					t.Errorf("ledger = %+v, %v; want the words kept for the change", ledger, err)
				}
			})
		})
	}
}

// A handover names the copy's commit: a classic copy holding another branch
// at another commit runs work the handover would not offer, so it refuses;
// one whose clean tree is the branch's pushed head runs exactly it.
// witness: internal/tools/hq_change_description.go | if !addressed.servesDraft() { → if false {
func TestHandoverCopyRefusal_HCHandoverOffBranch_OnlyTheCopyThatRunsTheHead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		copy   descriptionCopy
		refuse string
	}{
		{name: "on the branch", copy: descriptionCopy{name: "appdev", branch: "feature"}},
		{name: "another branch at the pushed head", copy: descriptionCopy{name: "appdev", branch: "feature", checkout: "other", atPushed: true}},
		{name: "another branch", copy: descriptionCopy{name: "appdev", branch: "feature", checkout: "other"}, refuse: `holds "other", not "feature"`},
		{name: "dirty", copy: descriptionCopy{name: "appdev", branch: "feature", dirty: true}, refuse: "uncommitted work"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := handoverCopyRefusal(tc.copy)
			var refusal *platform.PlatformError
			switch {
			case tc.refuse == "" && err != nil:
				t.Fatalf("refused %v, want the handover allowed", err)
			case tc.refuse != "" && (!errors.As(err, &refusal) || refusal.Code != platform.ErrPrerequisiteMissing || !strings.Contains(refusal.Message, tc.refuse)):
				t.Fatalf("refusal = %v, want PREREQUISITE_MISSING with %q", err, tc.refuse)
			}
		})
	}
}

// witness: internal/tools/hq_change_description.go | if len(missing) > 0 { → if false {
func TestDescribeChange_HCHandoverCopies_RefusesAHandoverMissingARepository(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(req *http.Request) (*http.Response, error) {
		t.Errorf("a handover missing a repository sent %s %s", req.Method, req.URL.Path)
		return nil, errors.New("unexpected call to HQ")
	})
	two := strings.Replace(hqtest.DraftState("code"), `"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"}]`,
		`"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"},{"repo":"web","head":"`+hqtest.PreviewHead+`"}]`, 1)
	rig.d.rt.HQ.HTTP.(*stateAnswerHQ).set(two)
	body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true})
	if !failed || refusalCode(t, body) != platform.ErrPrerequisiteMissing || !strings.Contains(body, "web") {
		t.Errorf("handover without web's copy = %s, want PREREQUISITE_MISSING naming web", body)
	}
	t.Logf("refused: %s", body)
}

// witness: internal/tools/hq_change_description.go | 			return held[repo], true → 			return "", false
// witness: internal/tools/hq_change_description.go | 	head, ok := heads[hq.RecipeRepo] → 	head, ok := heads[""]
func TestDescribeChange_HCHandoverRecipe_PinsTheRecipeBranchAsHQHoldsIt(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
		return previewTestAnswer(hqtest.Change(t, "edit.handover")), nil
	})
	// The Draft's new parts carry tier entries zcp wrote on the branch of
	// the recipe repository, which no copy holds.
	const tiers = "7a1b2c3d4e5f60718293a4b5c6d7e8f901234567"
	withTiers := strings.Replace(hqtest.DraftState("code"), `"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"}]`,
		`"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"},{"repo":"`+hq.RecipeRepo+`","head":"`+tiers+`"}]`, 1)
	rig.d.rt.HQ.HTTP.(*stateAnswerHQ).set(withTiers)
	body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true})
	edits := rig.written()
	if failed || len(edits) != 1 || edits[0].ExpectedHeads["code"] != hqtest.PreviewHead || edits[0].ExpectedHeads[hq.RecipeRepo] != tiers {
		t.Fatalf("handover = %s, edits %+v, want code's head beside the recipe branch's as HQ holds it", body, edits)
	}
	if !strings.Contains(body, "git -C group diff origin/main...origin/feature") || !strings.Contains(body, "no copy or lease") {
		t.Errorf("handover = %s, want it to say how to read the recipe branch, with no lease of it", body)
	}
}

// witness: internal/tools/hq_change_description.go | if strings.TrimSpace(input.Parts) != "" && !input.Handover.Bool() { → if false {
// witness: internal/tools/workflow.go | 	case input.Parts != "": → 	case false:
func TestDescribeChange_HCHandoverArgs_RefusesPartsOutsideAHandover(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		input map[string]any
	}{
		{"parts without handover", map[string]any{"action": "describe-change", "parts": "apistage"}},
		{"handover on another action", map[string]any{"action": "list", "handover": true}},
		{"parts on another action", map[string]any{"action": "list", "parts": "apistage"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := newHandoverRig(t, func(req *http.Request) (*http.Response, error) {
				t.Errorf("refused input sent %s %s", req.Method, req.URL.Path)
				return nil, errors.New("unexpected call to HQ")
			})
			tc.input["service"], tc.input["branch"], tc.input["description"] = "apidev", "feature", "Adds the item count."
			body, failed := rig.call(t, tc.input)
			if !failed || refusalCode(t, body) != platform.ErrInvalidParameter {
				t.Errorf("%s = %s, want INVALID_PARAMETER", tc.name, body)
			}
		})
	}
}

// witness: internal/tools/hq_change_description.go | append(callerLines, carry.line)), nil, nil → []string{carry.line}), nil, nil
func TestDescribeChange_HCHandoverCallerLines_AFailedHQWriteKeepsTheCallersLines(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
		return previewTestAnswer(hqtest.Change(t, "edit.working")), nil
	})
	// The agent's copy of the api part on the branch, whose files the
	// callers pass cannot read when it looks for the docs part's calls into
	// it: the pass has a line to say.
	writeContractLeaseRecord(t, rig.d.stateDir, "apipool", "svc-apipool", "c-3", 3, "feature", "https://hq.example/git/org-1/app/code", "", &hq.RepoRef{AppID: "app", Repo: "code"})
	for part, repo := range map[string]string{"api": "code", "docs": "docs"} {
		meta := &workflow.ServiceMeta{Hostname: part + "pool", HQ: &workflow.HQRepoRef{AppID: "app", Repo: repo},
			DevPool: &workflow.DevPoolRef{ServiceID: "svc-" + part + "pool"}, Stages: []topology.StageRef{{Hostname: part + "stage", SetupName: part + "stage"}}}
		if err := workflow.WriteServiceMeta(rig.d.stateDir, meta); err != nil {
			t.Fatal(err)
		}
	}
	body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true})
	if len(rig.written()) != 1 || !failed || !strings.Contains(body, "not handed over") {
		t.Fatalf("handover = %s, edits %+v, want HQ asked and its unacknowledged answer refused", body, rig.written())
	}
	if !strings.Contains(body, "The callers of branch feature were not read") {
		t.Errorf("refused handover = %s, want the callers pass's line kept", body)
	}
}

// witness: internal/tools/hq_change_description.go | 	return callers.passWithin(ctx, handoverCallersBudget, target.AppID, target.Branch, ask) → 	return nil
// witness: internal/tools/hq_change_description.go | 		reportDraftCopies(ctx, deps, mate.StatusFilePath(), target.AppID, target.Branch) → 		_ = mate.StatusFilePath()
func TestDescribeChange_HCHandoverReportsFirst_CallersAndCopiesBeforeHQHearsTheHandover(t *testing.T) {
	statusPath := filepath.Join(t.TempDir(), "status.json")
	t.Setenv(mate.EnvStatusFile, statusPath)
	var atHandover map[string]mate.CopyState
	var callsAtHandover []string
	var rig *handoverRig
	rig = newHandoverRig(t, func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPatch {
			status, err := mate.ReadStatus(statusPath)
			if err != nil {
				return nil, err
			}
			atHandover = map[string]mate.CopyState{}
			for _, lease := range status.Copies.Leases {
				atHandover[lease.Alias] = lease.State
			}
			lease, _, err := ops.LeaseTarget(rig.d.stateDir, "apipool-3")
			if err != nil {
				return nil, err
			}
			callsAtHandover = lease.Calls
		}
		return previewTestAnswer(hqtest.Change(t, "edit.handover")), nil
	})
	// The agent's copy of the api on the branch, last read starting, whose
	// values point at the web app beside it in the repository, and a docs
	// part the callers pass reads the copy's values for.
	writeContractLeaseRecord(t, rig.d.stateDir, "apipool", "svc-apipool", "c-3", 3, "feature", "https://hq.example/git/org-1/app/code", "", &hq.RepoRef{AppID: "app", Repo: "code"})
	for part, repo := range map[string]string{"api": "code", "web": "code", "docs": "docs"} {
		meta := &workflow.ServiceMeta{Hostname: part + "pool", HQ: &workflow.HQRepoRef{AppID: "app", Repo: repo},
			DevPool: &workflow.DevPoolRef{ServiceID: "svc-" + part + "pool"}, Stages: []topology.StageRef{{Hostname: part + "stage", SetupName: part + "stage"}}}
		if err := workflow.WriteServiceMeta(rig.d.stateDir, meta); err != nil {
			t.Fatal(err)
		}
	}
	if err := ops.PublishMateLeases(rig.d.stateDir, statusPath); err != nil {
		t.Fatal(err)
	}
	if err := mate.UpdateStatus(statusPath, func(s *mate.Status) {
		for i := range s.Copies.Leases {
			s.Copies.Leases[i].State = mate.CopyStarting
		}
	}); err != nil {
		t.Fatal(err)
	}
	c := devservertest.NewSupervised(`{"version":1,"previewPortBase":9000,"servers":[{"name":"api","port":3000,"command":"run api","preview":true}]}`)
	c.StableNumber = 3
	c.YAMLFile, c.YAML = "zerops.yaml", "zerops:\n  - setup: apistage\n    run:\n      ports:\n        - port: 3000\n          httpSupport: true\n      envVariables:\n        WEB_URL: http://webstage:3000\n"
	rig.pushedYaml = c.YAML
	// The checkout answers its reads; the copy's container, its supervisor.
	stub, ok := rig.d.ssh.(*leaseStubSSH)
	if !ok {
		t.Fatalf("rig ssh = %T", rig.d.ssh)
	}
	stub.mu.Lock()
	stub.fn = func(command string) ([]byte, error) {
		if strings.Contains(command, "checkout-head:") {
			return draftCheckout{}.checkout(command)
		}
		// The setup called the web app before the branch.
		if strings.Contains(command, "merge-base HEAD") {
			return []byte(c.YAML), nil
		}
		return c.ExecSSH(t.Context(), "apipool-3", command)
	}
	stub.mu.Unlock()

	body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true})
	if failed || len(rig.written()) != 1 {
		t.Fatalf("handover = %s, edits %+v, want it taken", body, rig.written())
	}
	// Only the callers pass reads which parts of the Draft the api calls.
	if !slices.Equal(callsAtHandover, []string{"webstage"}) {
		t.Errorf("the api's copy called %q when HQ heard the handover, want the web app: the callers pass ran first", callsAtHandover)
	}
	if want := map[string]mate.CopyState{"apipool-3": mate.CopyRunning}; !maps.Equal(atHandover, want) {
		t.Errorf("copies when HQ heard the handover = %v, want %v", atHandover, want)
	}
}

// witness: internal/tools/hq_change_description.go | 	ctx, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), describeWriteBound) → 	ctx, cancelWrite := context.WithTimeout(ctx, describeWriteBound)
// witness: internal/tools/hq_change_description.go | 	reportHandoverCopies(ctx, deps, rt, target, ask) → 	reportHandoverCopies(func() context.Context { c, cancel := context.WithCancel(ctx); cancel(); return c }(), deps, rt, target, ask)
func TestDescribeChange_HCHandoverCancelled_HQHearsAHandoverCancelledWhileItsCallersAreLeased(t *testing.T) {
	statusPath := filepath.Join(t.TempDir(), "status.json")
	t.Setenv(mate.EnvStatusFile, statusPath)
	rig := newHandoverRig(t, func(req *http.Request) (*http.Response, error) {
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		return previewTestAnswer(hqtest.Change(t, "edit.handover")), nil
	})
	writeContractLeaseRecord(t, rig.d.stateDir, "apipool", "svc-apipool", "c-3", 3, "feature", "https://hq.example/git/org-1/app/code", "", &hq.RepoRef{AppID: "app", Repo: "code"})
	for part, repo := range map[string]string{"api": "code", "docs": "docs"} {
		meta := &workflow.ServiceMeta{Hostname: part + "pool", HQ: &workflow.HQRepoRef{AppID: "app", Repo: repo},
			DevPool: &workflow.DevPoolRef{ServiceID: "svc-" + part + "pool"}, Stages: []topology.StageRef{{Hostname: part + "stage", SetupName: part + "stage"}}}
		if err := workflow.WriteServiceMeta(rig.d.stateDir, meta); err != nil {
			t.Fatal(err)
		}
	}
	// The agent's copy, last read starting, runs its server by now.
	if err := ops.PublishMateLeases(rig.d.stateDir, statusPath); err != nil {
		t.Fatal(err)
	}
	if err := mate.UpdateStatus(statusPath, func(s *mate.Status) {
		for i := range s.Copies.Leases {
			s.Copies.Leases[i].State = mate.CopyStarting
		}
	}); err != nil {
		t.Fatal(err)
	}
	c := devservertest.NewSupervised(`{"version":1,"previewPortBase":9000,"servers":[{"name":"api","port":3000,"command":"run api","preview":true}]}`)
	c.StableNumber = 3
	// The call is cancelled while the callers pass reads the Draft's copy.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stub, ok := rig.d.ssh.(*leaseStubSSH)
	if !ok {
		t.Fatalf("rig ssh = %T", rig.d.ssh)
	}
	stub.mu.Lock()
	stub.fn = func(command string) ([]byte, error) {
		if strings.Contains(command, "for f in zerops.yaml zerops.yml") {
			cancel()
		}
		if strings.Contains(command, "checkout-head:") || strings.Contains(command, "for f in zerops.yaml zerops.yml") {
			return draftCheckout{}.checkout(command)
		}
		return c.ExecSSH(t.Context(), "apipool-3", command)
	}
	stub.mu.Unlock()

	deps := LeaseDepsFor(rig.d.client, rig.d.rt.ProjectID, rig.d.stateDir, nil, nil, callSSH{rig.d.ssh}, rig.d.rt)
	result, _, err := handleDescribeChange(ctx, rig.d.httpClient, deps, rig.d.rt, serverWork{},
		WorkflowInput{Action: actionDescribeChange, Service: "apidev", Branch: "feature", Description: "Adds the item count.", Handover: true})
	if err != nil || result == nil {
		t.Fatalf("describe = %v, %v", result, err)
	}
	body := getTextContent(t, result)
	if result.IsError || !strings.Contains(body, "handed over at") {
		t.Errorf("cancelled handover = %s, want HQ's acknowledgement all the same", body)
	}
	status, err := mate.ReadStatus(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Copies.Leases) != 1 || status.Copies.Leases[0].State != mate.CopyRunning {
		t.Errorf("copies after the cancelled handover = %+v, want the agent's read running all the same", status.Copies.Leases)
	}
}

// callSSH is ssh that, as a real one, sends nothing for a cancelled call.
type callSSH struct{ ops.SSHDeployer }

func (s callSSH) ExecSSH(ctx context.Context, host, command string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.SSHDeployer.ExecSSH(ctx, host, command)
}

// A handover states its scope: added work is sent as scope added and, on a
// Draft that holds a person's Accept, the answer says it ended; a repair is sent
// as repair; a scope off a handover or of another word is refused before HQ
// is asked, as is a handover saying no scope on a Draft that holds a person's Accept. The
// declared combination is sent as stated.
// witness: internal/tools/hq_change_description.go | edit.Scope = ask.Scope → edit.Scope = ""
// witness: internal/tools/hq_change_description.go | if scope != "" || before == nil || !before.ProtectsAcceptance() { → if before == nil || true {
// witness: internal/tools/hq_change_description.go | if scope != hq.ScopeAdded || before == nil || !before.ProtectsAcceptance() { → if true {
func TestDescribeChange_HCScope_SendsTheHandoversScopeAndCombination(t *testing.T) {
	t.Parallel()
	const accepting = `{"projectId":"project","rev":1,"chief":null,"appId":"app","repos":[{"name":"code","mainHead":"` + hqtest.PreviewMain + `"}],"changes":[{"number":7,"repos":[{"repo":"code","head":"` + hqtest.PreviewHead + `"}],"branch":"feature","state":"open","previewBuild":null,"standing":{"draft":{"kind":"accepting"},"change":null}}],"previewBuilds":[]}`
	kept := strings.Replace(accepting, `"standing":{"draft":{"kind":"accepting"}`, `"acceptKept":true,"standing":{"draft":{"kind":"working"}`, 1)
	over := strings.Replace(accepting, `{"kind":"accepting"}`, `{"kind":"failed"}`, 1)
	for _, tc := range []struct {
		name, scope, state string
		handover           bool
		combine            []int
		refused, ended     bool
	}{
		{name: "added", scope: hq.ScopeAdded, handover: true},
		{name: "added on a Draft that holds a person's Accept", scope: hq.ScopeAdded, handover: true, state: accepting, ended: true},
		{name: "repair on a Draft that holds a person's Accept", scope: hq.ScopeRepair, handover: true, state: accepting},
		{name: "combination", handover: true, combine: []int{4}},
		{name: "scope without a handover", scope: hq.ScopeAdded, refused: true},
		{name: "another word", scope: "more", handover: true, refused: true},
		{name: "no scope on a Draft that holds a person's Accept", handover: true, state: accepting, refused: true},
		{name: "added on a repair whose Accept HQ keeps", scope: hq.ScopeAdded, handover: true, state: kept, ended: true},
		{name: "repair whose Accept HQ keeps", scope: hq.ScopeRepair, handover: true, state: kept},
		{name: "no scope on a repair whose Accept HQ keeps", handover: true, state: kept, refused: true},
		{name: "no scope on a failed Draft whose Accept ended", handover: true, state: over},
		{name: "added on a failed Draft whose Accept ended", scope: hq.ScopeAdded, handover: true, state: over},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
				return previewTestAnswer(hqtest.Change(t, "edit.handover")), nil
			})
			if tc.state != "" {
				rig.d.rt.HQ.HTTP.(*stateAnswerHQ).set(tc.state)
			}
			input := map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": tc.handover}
			if tc.scope != "" {
				input["handoverScope"] = tc.scope
			}
			if tc.combine != nil {
				input["combine"] = tc.combine
			}
			body, failed := rig.call(t, input)
			edits := rig.written()
			if tc.refused {
				if !failed || refusalCode(t, body) != platform.ErrInvalidParameter || len(edits) != 0 {
					t.Fatalf("scope %q handover %v = %s, edits %+v; want INVALID_PARAMETER before HQ", tc.scope, tc.handover, body, edits)
				}
				return
			}
			if failed || len(edits) != 1 || edits[0].Scope != tc.scope {
				t.Fatalf("handover = %s, edits %+v; want scope %q sent", body, edits, tc.scope)
			}
			if tc.combine != nil && (edits[0].Combine == nil || !slices.Equal(*edits[0].Combine, tc.combine)) {
				t.Fatalf("combine sent %v, want %v", edits[0].Combine, tc.combine)
			}
			if tc.combine == nil && edits[0].Combine != nil {
				t.Fatalf("combine sent %v undeclared", *edits[0].Combine)
			}
			if got := strings.Contains(body, "ended the acceptance #7 had"); got != tc.ended {
				t.Fatalf("handover = %s; ended Accept said %v, want %v", body, got, tc.ended)
			}
		})
	}
}

// transportFunc is an HTTP transport of one function.
type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// Added work handed over while a build of the change is queued or running is
// refused by HQ, which takes nothing of the hand-over: the agent waits for the
// build's end.
// witness: internal/tools/hq_change_description.go | refused.Reason == reasonBuildOpen { → refused.Reason == "" {
func TestDescribeChange_HCScopeBuild_AddedWorkWaitsForTheOpenBuild(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
		return taskOpenAnswer(http.StatusConflict, hqtest.Change(t, "edit.scope-build-open")), nil
	})
	for _, input := range []map[string]any{
		{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true, "handoverScope": hq.ScopeAdded},
		// HQ answers build_open to an unscoped handover past the described heads too.
		{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true},
	} {
		body, failed := rig.call(t, input)
		if !failed || refusalCode(t, body) != platform.ErrPrerequisiteMissing || !strings.Contains(body, "HQ took nothing of the hand-over") || !strings.Contains(body, "build build-1 is queued") || !strings.Contains(body, "Wait for that build") {
			t.Fatalf("handover %v during a build = %s; want PREREQUISITE_MISSING saying to wait for the build", input["handoverScope"], body)
		}
	}
}

// witness: internal/tools/hq_change_description.go | append(callerLines, carry.line)), nil, nil → callerLines), nil, nil
func TestDescribeChange_HCBuildTiers_ARefusedHandoverSaysWhatTheTiersWereGiven(t *testing.T) {
	t.Parallel()
	lab, client := draftValuesLab(t)
	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("API_SHARED_SECRET")})
	if _, text, failed := lab.openChangeFrom("words", "Show the words"); failed {
		t.Fatal(text)
	}
	lab.snapshotMate(t.Context())
	answered := lab.hq.http.Transport
	lab.hq.http.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPatch {
			return taskOpenAnswer(http.StatusConflict, hqtest.Change(t, "edit.scope-build-open")), nil
		}
		return answered.RoundTrip(req)
	})
	res, _, err := handleDescribeChange(t.Context(), lab.hq.client(), ops.LeaseDeps{SSH: lab.ssh, StateDir: lab.stateDir, GitRelay: lab.gitRelay, Client: client}, lab.rt,
		serverWork{schemas: lab.schemas}, WorkflowInput{Branch: "words", Description: describedWords, Handover: true})
	if err != nil {
		t.Fatal(err)
	}
	if body := resultText(t, res); !res.IsError || !strings.Contains(body, "HQ took nothing of the hand-over") || !strings.Contains(body, "API_SHARED_SECRET") {
		t.Fatalf("handover during a build = %s, want what the tiers were given", body)
	}
}

// HC-CHECKEDCOPIES: a Draft over two repositories is checked in both copies,
// and what the other repository's copy fails names that copy.
// witness: internal/tools/hq_change_description.go | 		copies[repo] = other → 		_ = other
// witness: internal/tools/hq_change_description.go | 		if repo != target.Repo { → 		if repo == target.Repo {
func TestDescribeChange_HCCheckedCopies_TheOtherRepositorysCopyIsCheckedToo(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(req *http.Request) (*http.Response, error) {
		t.Errorf("a handover whose second zerops.yaml is refused sent %s %s", req.Method, req.URL.Path)
		return nil, errors.New("unexpected call to HQ")
	})
	rig.d.rt.HQ.HTTP.(*stateAnswerHQ).set(strings.Replace(hqtest.DraftState("code"), `"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"}]`,
		`"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"},{"repo":"web","head":"`+hqtest.PreviewHead+`"}]`, 1))
	writeContractLeaseRecord(t, rig.d.stateDir, "webpool", "svc-webpool", "c-2", 2, "feature", "https://hq.example/git/org-1/app/web", "", &hq.RepoRef{AppID: "app", Repo: "web"})
	stub, ok := rig.d.ssh.(*leaseStubSSH)
	if !ok {
		t.Fatalf("rig ssh = %T", rig.d.ssh)
	}
	stub.mu.Lock()
	var filesRead atomic.Int32
	stub.fn = func(command string) ([]byte, error) {
		if strings.Contains(command, "checkout-head:") {
			return draftCheckout{}.checkout(command)
		}
		// code's copy, read first, holds no zerops.yaml; web's does.
		if strings.Contains(command, "@@zcp-file") && filesRead.Add(1) == 2 {
			return []byte("@@zcp-file zerops.yaml\nzerops:\n  - setup: web\n    run:\n      envVariables:\n        API_URL: ${API_URL}\n"), nil
		}
		return nil, nil
	}
	stub.mu.Unlock()
	body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true})
	if !failed || refusalCode(t, body) != platform.ErrInvalidZeropsYml || !strings.Contains(body, "In webpool-2, the copy of web: ") || !strings.Contains(body, "API_URL") {
		t.Errorf("handover = %s, want web's zerops.yaml refused, naming its copy", body)
	}
}
