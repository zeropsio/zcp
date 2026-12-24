package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
)

// followArg is the argument by which a call asks for the process ids at once.
const followArg = "follow"

// addFollowedTool registers a tool whose action runs on in processes at
// Zerops, in both modes of docs/spec-workflows.md §3.6: a call follows them to
// their end or to a message of the person's, and one with follow=false hands
// their ids back at once (HandedCalls).
func addFollowedTool[In any](srv *mcp.Server, tool *mcp.Tool, handler mcp.ToolHandlerFor[In, any]) {
	schema, _ := tool.InputSchema.(*jsonschema.Schema)
	if schema == nil {
		inferred, err := jsonschema.For[In](nil)
		if err != nil {
			mcp.AddTool(srv, tool, handler) // infers the same schema, and refuses the tool as any other
			return
		}
		schema = inferred
	}
	schema.Properties[followArg] = flexBoolSchema("false: answer at once with the process ids; zerops_process action=wait brings the end. Default true: hold until the end, or until the person writes.")
	tool.InputSchema = schema
	mcp.AddTool(srv, tool, handler)
}

// followOf is the call's follow argument, true when it has none.
func followOf(req mcp.Request) (bool, error) {
	call, ok := req.(*mcp.CallToolRequest)
	if !ok || call.Params == nil {
		return true, nil
	}
	var args map[string]json.RawMessage
	if err := json.Unmarshal(call.Params.Arguments, &args); err != nil || args[followArg] == nil {
		return true, nil //nolint:nilerr // arguments that are no object are the tool's own to refuse
	}
	var follow FlexBool
	if err := json.Unmarshal(args[followArg], &follow); err != nil {
		return false, fmt.Errorf("follow: %w", err)
	}
	return follow.Bool(), nil
}

// handedCall is a call that may hand its processes back and go on without its
// caller. answer is set once done is closed.
type handedCall struct {
	processIDs []string
	done       chan struct{}
	answer     *mcp.CallToolResult
	kept       *keptCall
}

// name gives the call the ids by which a wait finds it.
func (c *handedCall) name(processes []ops.StartedProcess) {
	for _, p := range processes {
		c.processIDs = append(c.processIDs, p.ProcessID)
	}
	c.kept.name(c.processIDs)
}

// over reports whether the call ended.
func (c *handedCall) over() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

type handedCallKey struct{}

// HandedCalls are a server's handed calls by each of their process ids. One
// whose zcp ends before its last steps goes on in another (TakeUp).
type HandedCalls struct {
	// StateDir and ProjectID are where calls are kept and whose they are
	// (keepCall); Finishers go on with a kept call, by its tool.
	StateDir, ProjectID string
	Finishers           map[string]Finisher
	// Go runs what goes on off a caller's path, a call that handed its
	// processes back among it: the server's background work, so its exit waits
	// for the call's last steps too. nil is a goroutine nothing waits for.
	Go        func(func())
	byProcess sync.Map
	// Unread is the file where the Mate's server names a person's message its
	// agent has not read yet (UnreadFile). Empty: nobody says that one waits.
	Unread string
	cut    cutByMessage
	// CodeBase is where a start's checkout is made, "" for /var/www, and
	// start the start this process handed over last (handedStart).
	CodeBase string
	start    atomic.Pointer[handedStart]
}

type handedCallsKey struct{}

// Middleware answers a tool call its processes and runs it on (handBack): with
// follow=false at once, else when the person writes meanwhile. It gives every
// call the server's handed calls, so a later wait on their processes brings
// their results. A middleware inside it sees the whole call, its end included;
// one outside sees the hand-over.
func (h *HandedCalls) Middleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		ctx = context.WithValue(ctx, handedCallsKey{}, h)
		follow, err := followOf(req)
		if err != nil {
			return convertError(err), nil
		}
		if _, call := req.(*mcp.CallToolRequest); follow && (h.Unread == "" || !call) {
			return next(ctx, method, req)
		}
		return h.handBack(ctx, follow, func(ctx context.Context) (mcp.Result, error) { return next(ctx, method, req) })
	}
}

// handedCallsOf is the calls Middleware gave ctx, or none of its own.
func handedCallsOf(ctx context.Context) *HandedCalls {
	if h, ok := ctx.Value(handedCallsKey{}).(*HandedCalls); ok {
		return h
	}
	return &HandedCalls{}
}

// handedAnswer is the answer of a call that handed its processes back.
type handedAnswer struct {
	// HandedBack is always true: by it a reader tells this answer from the
	// call's own, which comes at the end.
	HandedBack  bool                 `json:"handedBack"`
	Processes   []ops.StartedProcess `json:"processes"`
	Message     string               `json:"message"`
	NextActions string               `json:"nextActions"`
}

// handedAnswerOf words a hand-back its caller asked for, or its person wrote
// into. wait is the call that brings the end.
func handedAnswerOf(processes []ops.StartedProcess, wait string, wrote bool) handedAnswer {
	answer := handedAnswer{
		HandedBack:  true,
		Processes:   processes,
		Message:     "Started, not ended. zcp follows it on and does what the change needs after it.",
		NextActions: wait + " answers its end and this call's result.",
	}
	if wrote {
		answer.Message = "The person wrote while this call ran. " + answer.Message
		answer.NextActions = answerFirst + answer.NextActions
	}
	return answer
}

// waitCallFor is the call that brings the end of processes ids.
func waitCallFor(ids []string) string {
	return fmt.Sprintf(`zerops_process action="wait" processIds=["%s"]`, strings.Join(ids, `","`))
}

// run is Go, or a goroutine nothing waits for.
func (h *HandedCalls) run(f func()) {
	if h.Go == nil {
		go f()
		return
	}
	h.Go(f)
}

// handBack runs call on and answers its processes once they are known: at
// once, or with follow when a message of the person's comes before the end.
// The rest of the call — the wait and what the change needs after it — goes on
// in zcp, and its answer waits for zerops_process action=wait. A call that
// ends first (refused, nothing to do, nobody wrote) answers as any other, and
// one that hands itself over (ops.HandOver) by its own words. A caller gone
// before the hand-back ends the call with it.
func (h *HandedCalls) handBack(ctx context.Context, follow bool, call func(context.Context) (mcp.Result, error)) (mcp.Result, error) {
	handed := &handedCall{done: make(chan struct{})}
	started := make(chan []ops.StartedProcess, 1)
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	unlink := context.AfterFunc(ctx, cancel)
	goOnAlone := func() {
		unlink()
		for _, id := range handed.processIDs {
			h.byProcess.Store(id, handed)
		}
		h.run(func() { <-handed.done })
	}
	runCtx = context.WithValue(runCtx, handedCallKey{}, handed)
	// answered is the one answer before the end: the processes, or own, the
	// call's own words. ended closes at own or at the call's end.
	var mu sync.Mutex
	answered := false
	claim := func() bool {
		mu.Lock()
		defer mu.Unlock()
		first := !answered
		answered = true
		return first
	}
	var own any
	overNow, ended := make(chan struct{}), make(chan struct{})
	end := sync.OnceFunc(func() { close(ended) })
	runCtx = ops.WithHandOver(runCtx, func(processes []ops.StartedProcess) {
		select {
		case <-overNow:
			return // the caller has its answer, and waits on that one's processes
		default:
		}
		handed.name(processes)
		if !follow {
			claim()
			goOnAlone()
		}
		started <- processes
	}, func(answer any, processes []ops.StartedProcess) bool {
		if !claim() {
			return false
		}
		if len(handed.processIDs) == 0 {
			handed.name(processes)
		}
		goOnAlone()
		own = answer
		close(overNow)
		end()
		return true
	})
	var result mcp.Result
	var err error
	go func() {
		defer cancel()
		defer end()
		defer close(handed.done)
		result, err = call(runCtx)
		if answer, ok := result.(*mcp.CallToolResult); ok && err == nil {
			handed.answer = answer
		} else if err != nil {
			handed.answer = convertError(err)
		}
	}()
	var processes []ops.StartedProcess
	select {
	case processes = <-started:
	case <-ended:
	}
	cut := func() bool {
		watchCtx, stop := context.WithCancel(ctx)
		defer stop()
		return h.personWrote(watchCtx, h.watchUnread(watchCtx), handed.processIDs, ended)
	}
	if processes == nil || follow && (!cut() || !claim()) {
		<-ended
		select {
		case <-overNow:
			return jsonResult(own), nil
		default:
			return result, err
		}
	}
	if follow {
		goOnAlone()
	}
	return jsonResult(handedAnswerOf(processes, waitCallFor(handed.processIDs), follow)), nil
}

// waitAnswer is the answer of zerops_process action=wait: the processes, and
// the results of the calls that handed them back.
type waitAnswer struct {
	*ops.WaitResult
	Results []json.RawMessage `json:"results,omitempty"`
}

// waitWithHanded adds to a settled wait the result of each call that handed
// back processes, all of which the wait saw end. The call still has its last
// steps to do then, so its result is waited for until ctx ends; a wait that
// ends before it names the processes to wait on again.
func waitWithHanded(ctx context.Context, waited *ops.WaitResult) *mcp.CallToolResult {
	answer := waitAnswer{WaitResult: waited}
	if !waited.Settled {
		return jsonResult(answer.cutBy(ctx))
	}
	ended := make([]string, 0, len(waited.Processes))
	for _, p := range waited.Processes {
		ended = append(ended, p.ProcessID)
	}
	calls := handedCallsOf(ctx)
	calls.TakeUp(ctx)
	var seen []*handedCall
	var goesOn []string
	for _, id := range ended {
		v, _ := calls.byProcess.Load(id)
		handed, ok := v.(*handedCall)
		if !ok || slices.Contains(seen, handed) ||
			slices.ContainsFunc(handed.processIDs, func(id string) bool { return !slices.Contains(ended, id) }) {
			continue
		}
		seen = append(seen, handed)
		select {
		case <-handed.done:
		case <-ctx.Done():
		}
		if !handed.over() {
			goesOn = append(goesOn, handed.processIDs...)
			continue
		}
		if s := calls.start.Load(); s != nil && s.call == handed {
			s.tell()
			answer.Results = append(answer.Results, s.end())
			continue
		}
		answer.Results = append(answer.Results, answerText(handed.answer))
	}
	if len(goesOn) > 0 {
		waited.Settled, waited.TimedOut, waited.Pending = false, true, goesOn
		waited.Message += " zcp still does the last steps of the call that started " + strings.Join(goesOn, ", ") + "; wait again for its result."
	}
	return jsonResult(answer.cutBy(ctx))
}

// asked is every process the wait was on, the ended ones too: the result of a
// call that started several comes only with all of them.
func (a waitAnswer) asked() []string {
	ids := make([]string, 0, len(a.Processes)+len(a.Pending))
	for _, p := range a.Processes {
		ids = append(ids, p.ProcessID)
	}
	for _, id := range a.Pending {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// cutBy has an unsettled wait that ended because the person wrote say so.
func (a waitAnswer) cutBy(ctx context.Context) waitAnswer {
	if a.Settled || !errors.Is(context.Cause(ctx), errPersonWrote) {
		return a
	}
	again := "call this wait again."
	if len(a.Pending) > 0 {
		again = waitCallFor(a.asked()) + " waits on."
	}
	a.Message = "The person wrote during this wait; the work goes on. " + answerFirst + again
	return a
}

// answerText is a tool result's text, as JSON.
func answerText(result *mcp.CallToolResult) json.RawMessage {
	var text string
	if result != nil {
		for _, c := range result.Content {
			if t, ok := c.(*mcp.TextContent); ok {
				text += t.Text
			}
		}
	}
	if json.Valid([]byte(text)) {
		return json.RawMessage(text)
	}
	quoted, err := json.Marshal(text)
	if err != nil {
		return nil
	}
	return quoted
}
