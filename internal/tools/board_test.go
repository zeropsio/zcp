package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// boardHQ is a fake HQ for the board tools: it answers every request with
// status and body and records each one.
type boardHQ struct {
	mu       sync.Mutex
	status   int
	body     string
	requests []string
}

func (h *boardHQ) doer() checkLogDoer {
	return func(r *http.Request) (*http.Response, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.requests = append(h.requests, fmt.Sprintf("%s %s %s", r.Method, r.URL.RequestURI(), r.Header.Get("Authorization")))
		return &http.Response{StatusCode: h.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(h.body))}, nil
	}
}

func (h *boardHQ) seen() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.requests...)
}

// boardRuntime is a Mate's container whose HQ answers its state: HQ holds
// it in an application when app is true, in none when false, and its owner
// has a Chief.
func boardRuntime(t *testing.T, app bool) runtime.Info {
	t.Helper()
	var appID any
	if app {
		appID = "app-1"
	}
	raw, err := json.Marshal(map[string]any{
		"rev": 1, "projectId": "mate-1", "appId": appID, "repos": []any{}, "changes": []any{},
		"chief": map[string]any{"projectId": "chief-1"}, "ownerUserId": "u1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return runtime.Info{InContainer: true, MateEnabled: true,
		HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "mate-1", Key: "unit-key",
			StatePath: filepath.Join(t.TempDir(), "state.json"), HTTP: hqtest.StateHQ(string(raw), nil)}}
}

// callBoard calls one board tool with args on a server RegisterBoard alone
// registers.
func callBoard(t *testing.T, rt runtime.Info, h *boardHQ, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	RegisterBoard(srv, h.doer(), rt)
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil || result == nil || result.StructuredContent != nil {
		t.Fatalf("call %s: %+v, %v", name, result, err)
	}
	return result
}

// witness: internal/ops/board_proposal.go | case textUnits(brief) > BoardBriefMax: → case textUnits(brief) > BoardBriefMax+1:
// witness: internal/ops/board_proposal.go | return len(utf16.Encode([]rune(s))) → return len([]rune(s)) + len(utf16.Encode(nil))
func TestBoardPropose_BD1_AnswersTheCheckedProposalAndWritesNothing(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", 8000)
	for _, tc := range []struct {
		name         string
		title, brief string
		want         string // the proposal's title and brief as answered, "" for a refusal
	}{
		{name: "trimmed", title: "  Fix the invoice total rounding  ", brief: "\nThe invoice total rounds each line first.\n", want: "Fix the invoice total rounding|The invoice total rounds each line first."},
		{name: "a brief of 8000 characters", title: "Rounding", brief: long, want: "Rounding|" + long},
		{name: "a title over two lines", title: "Fix\nrounding", brief: "b"},
		{name: "a title of 121 characters", title: strings.Repeat("t", 121), brief: "b"},
		{name: "no brief", title: "Rounding", brief: "  "},
		{name: "a brief of 8001 characters", title: "Rounding", brief: long + "é"},
		{name: "a brief of 7999 characters and an emoji", title: "Rounding", brief: long[:len(long)-2] + "🙂"},
		{name: "a brief of 7998 characters and an emoji", title: "Rounding", brief: long[:len(long)-4] + "🙂", want: "Rounding|" + long[:len(long)-4] + "🙂"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := &boardHQ{status: http.StatusOK, body: `{}`}
			result := callBoard(t, boardRuntime(t, true), h, "zerops_board_propose", map[string]any{"title": tc.title, "brief": tc.brief})
			if n := len(h.seen()); n != 0 {
				t.Errorf("the proposal asked HQ %d times, want none", n)
			}
			if tc.want == "" {
				if !result.IsError {
					t.Errorf("proposed outside the bounds: %s", extractText(result))
				}
				return
			}
			var answer boardProposeAnswer
			if result.IsError || json.Unmarshal([]byte(extractText(result)), &answer) != nil {
				t.Fatalf("answer: %s", extractText(result))
			}
			if got := answer.Proposed.Board.Title + "|" + answer.Proposed.Board.Brief; got != tc.want || !strings.Contains(answer.NextActions, "Nothing was written") {
				t.Errorf("answer = %q, %q; want %q", got, answer.NextActions, tc.want)
			}
		})
	}
}

// witness: internal/tools/board.go | case t.Taker.Kind == hq.TakerPerson && t.Taker.MateProjectID == own: → case t.Taker.Kind == hq.TakerPerson && t.Taker.MateProjectID == "":
// witness: internal/tools/board.go | return "a person, on the Board" → return t.Label
func TestBoardList_BD3_TellsEachOpenTaskAndWhoHasIt(t *testing.T) {
	t.Parallel()
	h := &boardHQ{status: http.StatusOK, body: `{"tasks":[
		{"id":"t1","title":"Fix rounding","state":"queued","label":"","mate":null,"taker":null,"source":{"kind":"conversation","mateProjectId":"mate-1"}},
		{"id":"t2","title":"Sort orders","state":"taken","label":"","mate":{"projectId":"mate-1","name":"Ivo"},"taker":{"kind":"person","userId":"u1","mateProjectId":"mate-1"},"source":{"kind":"conversation","mateProjectId":"mate-2"}},
		{"id":"t3","title":"Login fails","state":"working","label":"web#12","mate":{"projectId":"mate-3","name":"Pool One"},"taker":{"kind":"pool","mateProjectId":"mate-3"},"source":{"kind":"github-issue"}},
		{"id":"t4","title":"Nightly report","state":"working","label":"the nightly schedule","mate":{"projectId":"mate-4","name":"Pool Two"},"taker":{"kind":"pool","mateProjectId":"mate-4"}},
		{"id":"t5","title":"Dark mode","state":"taken","label":"","mate":{"projectId":"mate-5","name":"Ada"},"taker":{"kind":"person","userId":"u2","mateProjectId":"mate-5"},"source":{"kind":"conversation","mateProjectId":"mate-5"}},
		{"id":"t6","title":"Export orders","state":"queued","label":"","mate":null,"taker":null,"source":{"kind":"board","title":"Export orders","putBy":"u3"}}
	]}`}
	result := callBoard(t, boardRuntime(t, true), h, "zerops_board_list", map[string]any{})
	if got := h.seen(); len(got) != 1 || got[0] != "GET /api/mate/tasks Project unit-key" {
		t.Errorf("requests = %q, want one GET /api/mate/tasks under the Mate's key", got)
	}
	var answer boardListAnswer
	if result.IsError || json.Unmarshal([]byte(extractText(result)), &answer) != nil {
		t.Fatalf("answer: %s", extractText(result))
	}
	want := []boardTask{
		{ID: "t1", Title: "Fix rounding", State: "queued", From: "a conversation in this Mate"},
		{ID: "t2", Title: "Sort orders", State: "taken", With: "your owner, in this Mate", From: "a conversation in another Mate"},
		{ID: "t3", Title: "Login fails", State: "working", With: "Pool One, an automated Mate", From: "web#12"},
		{ID: "t4", Title: "Nightly report", State: "working", With: "Pool Two, an automated Mate", From: "the nightly schedule"},
		{ID: "t5", Title: "Dark mode", State: "taken", With: "a person, in Ada", From: "a conversation in another Mate"},
		{ID: "t6", Title: "Export orders", State: "queued", From: "a person, on the Board"},
	}
	if fmt.Sprint(answer.Tasks) != fmt.Sprint(want) || answer.More != 0 {
		t.Errorf("tasks = %+v, more %d; want %+v", answer.Tasks, answer.More, want)
	}
	tasks := make([]string, 0, 130)
	for i := range 130 {
		tasks = append(tasks, fmt.Sprintf(`{"id":"t%d","title":"Task %d","state":"queued"}`, i, i))
	}
	h = &boardHQ{status: http.StatusOK, body: `{"tasks":[` + strings.Join(tasks, ",") + `]}`}
	if err := json.Unmarshal([]byte(extractText(callBoard(t, boardRuntime(t, true), h, "zerops_board_list", map[string]any{}))), &answer); err != nil {
		t.Fatal(err)
	}
	if len(answer.Tasks) != boardListMax || answer.More != 30 {
		t.Errorf("a board of 130 tells %d tasks and %d more, want %d and 30", len(answer.Tasks), answer.More, boardListMax)
	}
}

// witness: internal/tools/board.go | if access := accessRefusal(err); access != "" { → if access := accessRefusal(err); false {
func TestBoardList_BD4_SaysEachFailureAndWhetherToAskAgain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{name: "HQ not answering", status: http.StatusServiceUnavailable, body: `{"code":"unavailable"}`, want: "HQ did not answer, so the board could not be read. Try again"},
		{name: "a refused key", status: http.StatusUnauthorized, body: `{"code":"key_refused"}`, want: "Asking again will not help until that access is back"},
		{name: "a key without its project", status: http.StatusForbidden, body: `{"code":"key_without_project"}`, want: "Asking again will not help until that access is back"},
		{name: "another refusal", status: http.StatusConflict, body: `{"code":"conflict","reason":"other"}`, want: "HQ refused to list the board's tasks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := &boardHQ{status: tc.status, body: tc.body}
			result := callBoard(t, boardRuntime(t, true), h, "zerops_board_list", map[string]any{})
			if !result.IsError || !strings.Contains(extractText(result), tc.want) {
				t.Errorf("answer = %q, want an error saying %q", extractText(result), tc.want)
			}
			if n := len(h.seen()); n != 1 {
				t.Errorf("HQ was asked %d times, want once", n)
			}
		})
	}
}

// witness: internal/tools/board.go | if err != nil || app != nil { → if err != nil || app == nil {
func TestBoard_BD5_AMateInNoApplicationHasNoBoard(t *testing.T) {
	t.Parallel()
	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{"zerops_board_propose", map[string]any{"title": "Rounding", "brief": "The invoice total rounds each line first."}},
		{"zerops_board_list", map[string]any{}},
	} {
		for _, app := range []bool{true, false} {
			h := &boardHQ{status: http.StatusOK, body: `{"tasks":[]}`}
			result := callBoard(t, boardRuntime(t, app), h, call.name, call.args)
			if refused := result.IsError && strings.Contains(extractText(result), "no application"); refused == app {
				t.Errorf("%s in an application = %v: refused = %v: %s", call.name, app, refused, extractText(result))
			}
			if !app && len(h.seen()) != 0 {
				t.Errorf("%s asked HQ in no application: %q", call.name, h.seen())
			}
		}
	}
}

// witness: internal/tools/board.go | if strings.TrimSpace(in.Title) != "" || strings.TrimSpace(in.Brief) != "" { → if false {
func TestBoardPropose_BD6_AnswersThePlanInOrderAndWritesNothing(t *testing.T) {
	t.Parallel()
	plan := []any{
		map[string]any{"key": "schema", "title": " Add the discount column ", "brief": "Add a discount column to orders."},
		map[string]any{"key": "api", "title": "Serve the discount", "brief": "Serve the order's discount.", "needs": []any{"schema"}},
		map[string]any{"key": "page", "title": "Show the discount", "brief": "Show it on the order page.", "needs": []any{"api", "schema"}},
	}
	h := &boardHQ{status: http.StatusOK, body: `{}`}
	result := callBoard(t, boardRuntime(t, true), h, "zerops_board_propose", map[string]any{"tasks": plan})
	var answer struct {
		Proposed struct {
			Board map[string]json.RawMessage `json:"board"`
		} `json:"proposed"`
		NextActions string `json:"nextActions"`
	}
	if result.IsError || json.Unmarshal([]byte(extractText(result)), &answer) != nil {
		t.Fatalf("answer: %s", extractText(result))
	}
	want := `[{"key":"schema","title":"Add the discount column","brief":"Add a discount column to orders.","needs":[]},` +
		`{"key":"api","title":"Serve the discount","brief":"Serve the order's discount.","needs":["schema"]},` +
		`{"key":"page","title":"Show the discount","brief":"Show it on the order page.","needs":["api","schema"]}]`
	if got := string(answer.Proposed.Board["plan"]); got != want || len(answer.Proposed.Board) != 1 || !strings.Contains(answer.NextActions, "Nothing was written") {
		t.Errorf("board = %s, %q; want only plan %s", extractText(result), answer.NextActions, want)
	}
	if n := len(h.seen()); n != 0 {
		t.Errorf("the plan asked HQ %d times, want none", n)
	}
	for _, args := range []map[string]any{
		{"tasks": plan, "title": "Discounts"},
		{"tasks": plan, "brief": "Discounts on orders."},
	} {
		if result := callBoard(t, boardRuntime(t, true), h, "zerops_board_propose", args); !result.IsError || !strings.Contains(extractText(result), "never both") {
			t.Errorf("a plan with a title or brief: %s", extractText(result))
		}
	}
}

// witness: internal/tools/board.go | title = titles[need.TaskID] → title = ""
// witness: internal/tools/board.go | if t.State == hq.TaskHeld { → if t.State == "" {
func TestBoardList_BD8_TellsEachTasksNeedsAndTheHeldState(t *testing.T) {
	t.Parallel()
	h := &boardHQ{status: http.StatusOK, body: `{"tasks":[
		{"id":"t1","title":"Add the column","state":"working","mate":{"projectId":"mate-3","name":"Pool One"},"taker":{"kind":"pool","mateProjectId":"mate-3"}},
		{"id":"t2","title":"Serve it","state":"held","mate":{"projectId":"mate-3","name":"Pool One"},"needs":[{"taskId":"t1","state":"waiting"}]},
		{"id":"t3","title":"Show it","state":"held","needs":[{"taskId":"t0","state":"met","title":"Plan the discount"},{"taskId":"t2","state":"waiting"},{"taskId":"t9","state":"broken"}]}
	]}`}
	var answer boardListAnswer
	result := callBoard(t, boardRuntime(t, true), h, "zerops_board_list", map[string]any{})
	if result.IsError || json.Unmarshal([]byte(extractText(result)), &answer) != nil {
		t.Fatalf("answer: %s", extractText(result))
	}
	want := []boardTask{
		{ID: "t1", Title: "Add the column", State: "working", With: "Pool One, an automated Mate"},
		{ID: "t2", Title: "Serve it", State: "held", Needs: []boardNeed{{ID: "t1", Title: "Add the column", State: "waiting"}}},
		{ID: "t3", Title: "Show it", State: "held", Needs: []boardNeed{
			{ID: "t0", Title: "Plan the discount", State: "met"}, {ID: "t2", Title: "Serve it", State: "waiting"}, {ID: "t9", State: "broken"},
		}},
	}
	if fmt.Sprint(answer.Tasks) != fmt.Sprint(want) || !strings.Contains(answer.NextActions, "A held task is on the board too") {
		t.Errorf("tasks = %+v, %q; want %+v and the held task told", answer.Tasks, answer.NextActions, want)
	}
}

// chiefOrg is orgFake with the Chief's own project beside it.
type chiefOrg struct{ orgFake }

func (o chiefOrg) ListProjects(ctx context.Context) ([]platform.Project, error) {
	projects, err := o.orgFake.ListProjects(ctx)
	return append(projects, platform.Project{ID: "pChief", Name: "Chief", Status: "ACTIVE", Tags: []string{"chief"}}), err
}

// callChiefBoard calls the Chief's zerops_board_propose with args.
func callChiefBoard(t *testing.T, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	RegisterChiefBoard(srv, chiefOrg{})
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "zerops_board_propose", Arguments: args})
	if err != nil || result == nil || result.StructuredContent != nil {
		t.Fatalf("call: %+v, %v", result, err)
	}
	return result
}

// witness: internal/tools/board.go | proposal.For = &taker → taker.ProjectID = ""; proposal.For = &taker
// witness: internal/tools/board.go | all = append(all, waitingPeer(u)) → _ = u
// witness: internal/tools/board.go | case len(named) == 1 && named[0].ProjectID == chief: → case false:
func TestBoardPropose_BD10_ATaskForAnotherMateNamesTheMateThatTakesIt(t *testing.T) {
	t.Parallel()
	peers := `{"mates":[
		{"projectId":"p-ada","projectName":"shop-ada","mateName":"Ada","ownerUserId":"u1","ownerName":"Ann"},
		{"projectId":"p-ivo","projectName":"shop-ivo","mateName":"Ivo","ownerUserId":"u2","ownerName":"Ben"},
		{"projectId":"chief-1","projectName":"chief","mateName":"Max","ownerUserId":"u1","ownerName":"Ann"}
	],"unreached":[
		{"projectId":"p-ivo2","projectName":"other-ivo","mateName":"Ivo","ownerUserId":"u3","ownerName":"Cid","reason":"owner_only"},
		{"projectId":"p-kim","projectName":"shop-kim","mateName":"Kim","ownerUserId":"u4","ownerName":"Dan","reason":"owner_only"}
	]}`
	for _, tc := range []struct {
		name   string
		args   map[string]any
		status int
		want   string // the Mate the answer's for names, "" for a refusal
		says   []string
		never  string
		asked  int
	}{
		{name: "by its name", args: map[string]any{"mate": " ada "}, want: "p-ada|Ada", says: []string{"Ada's board for it", "never say that Mate is working on it", "Never start that work yourself"}, asked: 1},
		{name: "by its project id", args: map[string]any{"mate": "p-ivo"}, want: "p-ivo|Ivo", asked: 1},
		{name: "a Mate this one cannot message", args: map[string]any{"mate": "Kim"}, want: "p-kim|Kim", asked: 1},
		{name: "two Mates of one name", args: map[string]any{"mate": "Ivo"}, says: []string{"Several Mates", "nothing was proposed", "projectId p-ivo\\n", "p-ivo2"}, never: "p-ada", asked: 1},
		{name: "no Mate of that name", args: map[string]any{"mate": "Zoe"}, says: []string{"no Mate Zoe", "nothing was proposed", "p-ada", "p-kim"}, never: "chief-1", asked: 1},
		{name: "the owner's Chief", args: map[string]any{"mate": "Max"}, says: []string{"your owner's Chief", "nothing was proposed"}, asked: 1},
		{name: "HQ not answering", args: map[string]any{"mate": "Ada"}, status: http.StatusServiceUnavailable, says: []string{"HQ did not answer, so nothing was proposed. Try again"}, asked: 1},
		{name: "a plan", args: map[string]any{"mate": "Ada", "title": "", "brief": "", "tasks": []map[string]any{{"key": "a", "title": "A", "brief": "a"}, {"key": "b", "title": "B", "brief": "b"}}}, says: []string{"A plan goes on your own application's board"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := &boardHQ{status: http.StatusOK, body: peers}
			if tc.status != 0 {
				h.status, h.body = tc.status, `{"code":"unavailable"}`
			}
			args := map[string]any{"title": "Fix rounding", "brief": "The total rounds each line."}
			maps.Copy(args, tc.args)
			result := callBoard(t, boardRuntime(t, true), h, "zerops_board_propose", args)
			if n := len(h.seen()); n != tc.asked {
				t.Errorf("HQ was asked %d times (%q), want %d", n, h.seen(), tc.asked)
			}
			text := extractText(result)
			for _, words := range tc.says {
				if !strings.Contains(text, words) {
					t.Errorf("answer = %q, want it to say %q", text, words)
				}
			}
			if tc.never != "" && strings.Contains(text, tc.never) {
				t.Errorf("answer = %q, want no %q", text, tc.never)
			}
			if tc.want == "" {
				if !result.IsError {
					t.Errorf("proposed: %s", text)
				}
				return
			}
			var answer boardProposeAnswer
			if result.IsError || json.Unmarshal([]byte(text), &answer) != nil || answer.Proposed.Board.For == nil {
				t.Fatalf("answer names no Mate: %s", text)
			}
			if got := answer.Proposed.Board.For.ProjectID + "|" + answer.Proposed.Board.For.MateName; got != tc.want {
				t.Errorf("the task is for %q, want %q", got, tc.want)
			}
		})
	}
}

// witness: internal/ops/board_for.go | proposal.For = &BoardFor{ProjectID: p.ID, MateName: p.Class.MateName} → proposal.For = &BoardFor{ProjectID: p.Name, MateName: p.Class.MateName}
// witness: internal/ops/org.go | if p.Class.Kind == OrgKindChief { → if false {
func TestBoardPropose_BD9_TheChiefsTaskNamesTheMateThatTakesIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mate, title string
		want              string // the answer's for and title, "" for a refusal
		refusal           string // words the refusal carries
	}{
		{name: "by its name", mate: "rossy", title: "  Fix the rounding  ", want: "pRossy|Rossy|Fix the rounding"},
		{name: "by its project id", mate: "pRossy", title: "Fix the rounding", want: "pRossy|Rossy|Fix the rounding"},
		{name: "the Chief itself", mate: "pChief", title: "Fix the rounding", refusal: "is the Chief"},
		{name: "a project that is no Mate", mate: "pProd", title: "Fix the rounding"},
		{name: "a Mate the person does not reach", mate: "Milo", title: "Fix the rounding"},
		{name: "a title over two lines", mate: "Rossy", title: "Fix\nrounding"},
		{name: "a title of 119 characters and an emoji", mate: "Rossy", title: strings.Repeat("t", 119) + "🙂"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := callChiefBoard(t, map[string]any{"mate": tc.mate, "title": tc.title, "brief": " The total rounds each line. "})
			if tc.want == "" {
				if !result.IsError || !strings.Contains(extractText(result), tc.refusal) {
					t.Errorf("proposed or refused otherwise: %s", extractText(result))
				}
				return
			}
			var answer boardProposeAnswer
			if result.IsError || json.Unmarshal([]byte(extractText(result)), &answer) != nil || answer.Proposed.Board.For == nil {
				t.Fatalf("answer: %s", extractText(result))
			}
			board := answer.Proposed.Board
			if got := board.For.ProjectID + "|" + board.For.MateName + "|" + board.Title; got != tc.want || board.Brief != "The total rounds each line." || board.Plan != nil {
				t.Errorf("answer = %q %+v; want %q", got, board, tc.want)
			}
		})
	}
}
