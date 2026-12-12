package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A hand-over check (checkDraftStages) can build for many minutes. Its state
// is the checks section of the status file (mate.Check), which the Mate's
// server relays to the card and, when it ends untold, wakes the Mate with
// (docs/spec-mate.md §1.0a The checks section): so whoever watches the Mate
// sees the check running, with its step and since when, passed, or failed
// with its cause, and the Mate is told its outcome without asking again.

// describeCheckWait is how long describe-change waits for a hand-over check
// before it answers that the check runs on and the Mate will be told.
const describeCheckWait = 3 * time.Minute

// checkStatus writes one hand-over check's entry. A nil one, or one with no
// path, writes nothing.
type checkStatus struct {
	path          string
	app, repo     string
	number        int
	head          string
	callStartedAt string
	self          mate.StandupProcess
	now           func() time.Time

	mu    sync.Mutex
	began bool
}

func newCheckStatus(path, app, repo string, number int, head string, callStarted time.Time) *checkStatus {
	if path == "" {
		return nil
	}
	return &checkStatus{path: path, app: app, repo: repo, number: number, head: head,
		callStartedAt: checkStamp(callStarted), now: time.Now,
		self: mate.StandupProcess{PID: os.Getpid(), Start: workflow.CurrentProcessStartTime()}}
}

func checkStamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z07:00") }

func (s *checkStatus) update(change func(*mate.Check) bool) {
	if err := mate.UpdateCheck(s.path, s.app, s.repo, s.number, s.now(), change); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: check status: %v\n", err)
	}
}

// begin writes the check running, its parts pending: it builds now.
func (s *checkStatus) begin(parts []string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.began = true
	at := checkStamp(s.now())
	entry := mate.Check{Head: s.head, Process: s.self, CallStartedAt: s.callStartedAt, StartedAt: at,
		State: mate.CheckRunning, Since: at, Parts: make([]mate.CheckPart, 0, len(parts))}
	for _, part := range parts {
		entry.Parts = append(entry.Parts, mate.CheckPart{Hostname: part, Phase: reviewPhaseBuild, State: mate.CheckPartPending, At: at})
	}
	s.update(func(c *mate.Check) bool {
		*c = entry
		return true
	})
}

// steps writes each part's latest step of the run's report.
func (s *checkStatus) steps(steps []hq.PreviewBuildStep) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.began {
		return
	}
	at := checkStamp(s.now())
	s.update(func(c *mate.Check) bool {
		if !s.owns(*c) || c.State != mate.CheckRunning {
			return false
		}
		changed := false
		for i := range c.Parts {
			p := &c.Parts[i]
			index := previewLastStep(steps, p.Hostname)
			if index < 0 {
				continue
			}
			phase, state := steps[index].Phase, checkPartState(steps[index].State)
			if p.Phase == phase && p.State == state {
				continue
			}
			p.Phase, p.State, p.At, changed = phase, state, at, true
		}
		return changed
	})
}

func checkPartState(step string) string {
	switch step {
	case previewPassed:
		return mate.CheckPartPassed
	case reviewOutcomeFailed:
		return mate.CheckPartFailed
	}
	return mate.CheckPartRunning
}

// end writes the check's outcome: its state, each failed part's reason, the
// whole answer the agent gets, and whether the call that began it answered
// it (told). A check that built nothing writes nothing.
func (s *checkStatus) end(checked stageCheck, outcome string, told bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.began {
		return
	}
	at := checkStamp(s.now())
	state := mate.CheckUnfinished
	switch {
	case checked.refusal == nil:
		state = mate.CheckPassed
	case checked.refusal.Code == platform.ErrDeployFailed:
		state = mate.CheckFailed
	}
	s.update(func(c *mate.Check) bool {
		if !s.owns(*c) {
			return false
		}
		c.State, c.Since, c.EndedAt, c.Told, c.Outcome = state, at, at, told, outcome
		for i := range c.Parts {
			if reason, failed := checked.failed[c.Parts[i].Hostname]; failed {
				c.Parts[i].State, c.Parts[i].Reason = mate.CheckPartFailed, oneStatusLine(reason)
			}
		}
		return true
	})
}

// owns: the entry is this check's, not a later one's of the Draft.
func (s *checkStatus) owns(c mate.Check) bool {
	return c.Head == s.head && c.Process == s.self && c.CallStartedAt == s.callStartedAt
}

// runningCheck is a hand-over check of the Draft a live zcp runs now, if
// any.
func runningCheck(path, app, repo string, number int) (mate.Check, bool) {
	status, err := mate.ReadStatus(path)
	if err != nil {
		return mate.Check{}, false
	}
	for _, c := range status.Checks {
		if c.App == app && c.Repo == repo && c.Number == number && c.State == mate.CheckRunning &&
			workflow.ProcessAlive(c.Process.PID, c.Process.Start) {
			return c, true
		}
	}
	return mate.Check{}, false
}

// checkRunningWords answer a describe-change of a Draft a check runs for.
func checkRunningWords(c mate.Check) string {
	head := c.Head
	if len(head) > 7 {
		head = head[:7]
	}
	return fmt.Sprintf("zcp is still checking Draft #%d at %s, which changes how its stage builds (%s). Nothing is written to HQ until it passes. "+
		"You will be told when the check ends: on a pass zcp writes the description itself, on a failure you get the cause and the last lines of the failed log. "+
		"Tell the person the Draft is being checked; do not describe it again meanwhile.", c.Number, head, checkProgressWords(c))
}

// checkProgressWords name each part's step and how long the check has run.
func checkProgressWords(c mate.Check) string {
	var parts []string
	for _, p := range c.Parts {
		parts = append(parts, fmt.Sprintf("%s: %s %s", p.Hostname, p.Phase, p.State))
	}
	if started, err := time.Parse(time.RFC3339Nano, c.StartedAt); err == nil {
		parts = append(parts, fmt.Sprintf("running for %s", time.Since(started).Round(time.Second)))
	}
	return strings.Join(parts, "; ")
}

// awaitStageCheck runs a describe's hand-over check and the describe's rest
// (finish) and waits up to wait for them. Ended within it, the call answers
// their result itself. Otherwise the call answers early with the check's
// state (early), and the check and finish run on beside the call, detached from it;
// release, the call's hold of the change, is then theirs to let go, and
// their outcome is written untold, for the Mate to be told of.
func awaitStageCheck(ctx context.Context, wait time.Duration, status *checkStatus, check func(context.Context) stageCheck,
	finish func(context.Context, stageCheck) *mcp.CallToolResult, release func(), early func(words string) *mcp.CallToolResult,
) (answer *mcp.CallToolResult, detached bool) {
	var mu sync.Mutex
	waiting := true
	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		ctx := context.WithoutCancel(ctx)
		checked := check(ctx)
		result := finish(ctx, checked)
		mu.Lock()
		told := waiting
		status.end(checked, resultWords(result), told)
		if told {
			done <- result
		}
		mu.Unlock()
		if !told {
			release()
		}
	}()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case result := <-done:
		return result, false
	case <-timer.C:
	}
	mu.Lock()
	defer mu.Unlock()
	select {
	case result := <-done:
		return result, false
	default:
	}
	waiting = false
	words := "zcp is checking the Draft, which changes how its stage builds. You will be told when the check ends."
	if status != nil {
		if c, ok := runningCheck(status.path, status.app, status.repo, status.number); ok {
			words = checkRunningWords(c)
		}
	}
	return early(words), true
}

// resultWords is a tool result's words for the agent, as a wake carries
// them: a refusal's error and suggestion, else the answer's message.
func resultWords(result *mcp.CallToolResult) string {
	if result == nil || len(result.Content) == 0 {
		return ""
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		return ""
	}
	var answer struct {
		Error      string `json:"error"`
		Suggestion string `json:"suggestion"`
		Message    string `json:"message"`
	}
	if err := json.Unmarshal([]byte(text.Text), &answer); err != nil {
		return text.Text
	}
	if answer.Error != "" {
		return strings.TrimSpace(answer.Error + " " + answer.Suggestion)
	}
	return answer.Message
}
