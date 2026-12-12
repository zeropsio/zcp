package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// The hand-over check's owner. The Mate's agent ends its MCP server when its
// turn ends (SIGINT), so a check that outlasts the describe call cannot run
// in that server. The describe call that finds a build to check hands the
// whole describe to `zcp describe-check`, zcp's own binary in a session of its
// own (as startHeldWarmClone): it runs the describe again, builds, writes the
// checks entry and the call's answer, and ends. It lives in the Mate's unit,
// so a Mate update or restart stops it (SIGTERM), and it writes the check
// unfinished. The call waits describeCheckWait for its answer; a later end is
// told to the Mate by its server (docs/spec-mate.md §2.8a.6).

const (
	// stageCheckBound is the longest a check's owner runs; past it the check
	// is written unfinished.
	stageCheckBound = 45 * time.Minute
	// describeCheckGrace is how long past describeCheckWait the call reads
	// for an answer its owner decided to give within the wait.
	describeCheckGrace = 10 * time.Second
	checkAnswerPoll    = time.Second
	checkFilesKept     = 24 * time.Hour
)

// StageCheckRequest is what the describe call hands its check's owner.
type StageCheckRequest struct {
	Input         WorkflowInput `json:"input"`
	App           string        `json:"app"`
	Repo          string        `json:"repo"`
	Number        int           `json:"number"`
	Head          string        `json:"head"`
	CallStartedAt string        `json:"callStartedAt"`
	// OrgID and ProjectName are the describing server's: the owner's
	// container environment carries neither (runtime.Info), and the change's
	// repository address needs the organisation.
	OrgID       string `json:"orgId,omitempty"`
	ProjectName string `json:"projectName,omitempty"`
}

// runtimeFor is rt completed with what only the describing server knew.
func (req StageCheckRequest) runtimeFor(rt runtime.Info) runtime.Info {
	if rt.OrgID == "" {
		rt.OrgID = req.OrgID
	}
	if rt.ProjectName == "" {
		rt.ProjectName = req.ProjectName
	}
	return rt
}

// checkAnswer is the owner's answer to the call that handed it the check;
// told says the owner gave it within the call's wait.
type checkAnswer struct {
	CallStartedAt string `json:"callStartedAt"`
	Told          bool   `json:"told"`
	Text          string `json:"text"`
	IsError       bool   `json:"isError"`
}

// checkFile is one of a Draft revision's check files beside the status file.
func checkFile(statusPath, app, repo string, number int, head, suffix string) string {
	if len(head) > 12 {
		head = head[:12]
	}
	safe := func(s string) string {
		return strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
				return r
			}
			return '_'
		}, s)
	}
	return filepath.Join(filepath.Dir(statusPath), "checks", fmt.Sprintf("%s-%s-%d-%s%s", safe(app), safe(repo), number, safe(head), suffix))
}

// stageCheckOwnerCall marks the describe that owns its check; told is
// decided once, when the check ends.
type stageCheckOwnerCall struct {
	started time.Time
	once    sync.Once
	told    bool
}

func (o *stageCheckOwnerCall) tell() bool {
	o.once.Do(func() { o.told = time.Now().Before(o.started.Add(describeCheckWait)) })
	return o.told
}

type stageCheckOwnerKey struct{}

// describeCallStart is when the describe's call started, and its check's
// owner when this describe is that owner (nil otherwise).
func describeCallStart(ctx context.Context) (time.Time, *stageCheckOwnerCall) {
	if o, ok := ctx.Value(stageCheckOwnerKey{}).(*stageCheckOwnerCall); ok {
		return o.started, o
	}
	return time.Now(), nil
}

// startStageCheck hands req's check to `zcp describe-check`.
func startStageCheck(statusPath string, req StageCheckRequest) error {
	dir := filepath.Dir(checkFile(statusPath, req.App, req.Repo, req.Number, req.Head, ""))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("check dir: %w", err)
	}
	dropOldCheckFiles(dir, time.Now())
	_ = os.Remove(checkFile(statusPath, req.App, req.Repo, req.Number, req.Head, ".answer.json"))
	data, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("check request: %w", err)
	}
	requestPath := checkFile(statusPath, req.App, req.Repo, req.Number, req.Head, ".request.json")
	if err := os.WriteFile(requestPath, data, 0o600); err != nil {
		return fmt.Errorf("check request: %w", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find zcp's own binary: %w", err)
	}
	logFile, err := os.OpenFile(checkFile(statusPath, req.App, req.Repo, req.Number, req.Head, ".log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("check log: %w", err)
	}
	//nolint:noctx // the check outlives this process by design, so no context of its binds it
	cmd := exec.Command(exe, "describe-check", "--request", requestPath)
	cmd.SysProcAttr = heldWarmCloneProcAttr()
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return fmt.Errorf("start zcp describe-check: %w", err)
	}
	go func() {
		_ = cmd.Wait()
		_ = logFile.Close()
	}()
	return nil
}

func dropOldCheckFiles(dir string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > checkFilesKept {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// ReadStageCheckRequest reads and removes the request the check's owner
// was started with.
func ReadStageCheckRequest(path string) (StageCheckRequest, error) {
	var req StageCheckRequest
	data, err := os.ReadFile(path)
	if err != nil {
		return req, fmt.Errorf("read check request: %w", err)
	}
	_ = os.Remove(path)
	if err := json.Unmarshal(data, &req); err != nil {
		return req, fmt.Errorf("decode check request: %w", err)
	}
	return req, nil
}

// RunStageCheck is `zcp describe-check`: the describe req's call handed
// over, run to its end within stageCheckBound, its answer written for the
// call.
func RunStageCheck(ctx context.Context, httpClient ops.HTTPDoer, deps ops.LeaseDeps, rt runtime.Info, req StageCheckRequest) error {
	started, err := time.Parse(time.RFC3339Nano, req.CallStartedAt)
	if err != nil {
		return fmt.Errorf("describe-check: call start: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, stageCheckBound)
	defer cancel()
	owner := &stageCheckOwnerCall{started: started}
	input := req.Input
	input.ExpectedHead = req.Head
	result, _, err := describeChange(context.WithValue(ctx, stageCheckOwnerKey{}, owner), httpClient, deps, req.runtimeFor(rt), input, nil, nil)
	if err != nil {
		result = convertError(err, WithRecoveryStatus())
	}
	return writeCheckAnswer(mate.StatusFilePath(), req, owner.tell(), result)
}

// StageCheckNotStarted answers the call whose check's owner could not start.
func StageCheckNotStarted(req StageCheckRequest, cause error) error {
	started, err := time.Parse(time.RFC3339Nano, req.CallStartedAt)
	if err != nil {
		return fmt.Errorf("describe-check: call start: %w", err)
	}
	owner := &stageCheckOwnerCall{started: started}
	result := convertError(platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("Draft #%d was not reported ready: zcp could not start its check (%v).", req.Number, cause),
		"Describe the change again in a moment."), WithRecoveryStatus())
	return writeCheckAnswer(mate.StatusFilePath(), req, owner.tell(), result)
}

func writeCheckAnswer(statusPath string, req StageCheckRequest, told bool, result *mcp.CallToolResult) error {
	answer := checkAnswer{CallStartedAt: req.CallStartedAt, Told: told}
	if result != nil {
		answer.IsError = result.IsError
		if len(result.Content) > 0 {
			if text, ok := result.Content[0].(*mcp.TextContent); ok {
				answer.Text = text.Text
			}
		}
	}
	data, err := json.Marshal(answer)
	if err != nil {
		return fmt.Errorf("check answer: %w", err)
	}
	path := checkFile(statusPath, req.App, req.Repo, req.Number, req.Head, ".answer.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("check answer: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("check answer: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("check answer: %w", err)
	}
	return nil
}

// awaitCheckAnswer is the answer the owner gave the call that started at
// callStartedAt within its wait, read until deadline.
func awaitCheckAnswer(ctx context.Context, path, callStartedAt string, deadline time.Time) (*mcp.CallToolResult, bool) {
	for {
		if data, err := os.ReadFile(path); err == nil {
			var answer checkAnswer
			if json.Unmarshal(data, &answer) == nil && answer.CallStartedAt == callStartedAt {
				if !answer.Told {
					return nil, false
				}
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: answer.Text}}, IsError: answer.IsError}, true
			}
		}
		wait := time.Until(deadline)
		if wait <= 0 {
			return nil, false
		}
		select {
		case <-ctx.Done():
			return nil, false
		case <-time.After(min(wait, checkAnswerPoll)):
		}
	}
}

// handTo makes status hand its build, with the describe input, to its
// owner, letting go of the call's hold (letGo) first.
func (s *checkStatus) handTo(input WorkflowInput, rt runtime.Info, letGo func()) {
	if s == nil {
		return
	}
	s.handOff = func() error {
		letGo()
		return startStageCheck(s.path, StageCheckRequest{Input: input, App: s.app, Repo: s.repo,
			Number: s.number, Head: s.head, CallStartedAt: s.callStartedAt, OrgID: rt.OrgID, ProjectName: rt.ProjectName})
	}
}

// endCheck ends a check run in this process: the describe's rest (finish),
// then the entry; owner, when this is the check's owner, decides told, and a
// check its owner's stop cut short is unfinished.
func endCheck(ctx context.Context, owner *stageCheckOwnerCall, status *checkStatus, checked stageCheck,
	finish func(context.Context, stageCheck) *mcp.CallToolResult,
) *mcp.CallToolResult {
	told := true
	if owner != nil {
		if ctx.Err() != nil && checked.refusal != nil && status != nil {
			checked.refusal = stageCheckStopped(status.number)
		}
		told = owner.tell()
	}
	result := finish(ctx, checked)
	status.end(checked, resultWords(result), told)
	return result
}

// handedOffAnswer is the call's answer once its check was handed to its
// owner: the owner's, given within the wait, else that the Mate will be told.
func handedOffAnswer(ctx context.Context, status *checkStatus, callStarted time.Time, early func(string) *mcp.CallToolResult) *mcp.CallToolResult {
	answerPath := checkFile(status.path, status.app, status.repo, status.number, status.head, ".answer.json")
	if answer, ok := awaitCheckAnswer(ctx, answerPath, status.callStartedAt, callStarted.Add(describeCheckWait+describeCheckGrace)); ok {
		return answer
	}
	words := "zcp is checking the Draft, which changes how its stage builds. You will be told when the check ends."
	if c, ok := runningCheck(status.path, status.app, status.repo, status.number); ok {
		words = checkRunningWords(c)
	}
	return early(words)
}

// joinedWords answer a describe of a Draft whose check runs: its outcome
// when it ends within the call's wait at the same head, else the running words.
func joinedWords(ctx context.Context, running mate.Check, head string, callStarted time.Time) string {
	if ended, joined := joinCheck(ctx, mate.StatusFilePath(), running.App, running.Repo, running.Number, head, callStarted.Add(describeCheckWait)); joined {
		return ended.Outcome
	}
	return checkRunningWords(running)
}

// joinCheck waits until deadline for the running check of the Draft at head
// to end. An end it sees is its outcome, then told.
func joinCheck(ctx context.Context, path, app, repo string, number int, head string, deadline time.Time) (mate.Check, bool) {
	for {
		status, err := mate.ReadStatus(path)
		if err != nil {
			return mate.Check{}, false
		}
		var entry mate.Check
		found := false
		for _, c := range status.Checks {
			if c.App == app && c.Repo == repo && c.Number == number {
				entry, found = c, true
			}
		}
		if !found || entry.Head != head {
			return entry, false
		}
		if entry.State != mate.CheckRunning {
			markCheckTold(path, entry)
			return entry, true
		}
		if !workflow.ProcessAlive(entry.Process.PID, entry.Process.Start) {
			return entry, false
		}
		wait := time.Until(deadline)
		if wait <= 0 {
			return entry, false
		}
		select {
		case <-ctx.Done():
			return entry, false
		case <-time.After(min(wait, checkAnswerPoll)):
		}
	}
}

func markCheckTold(path string, ended mate.Check) {
	err := mate.UpdateCheck(path, ended.App, ended.Repo, ended.Number, time.Now(), func(c *mate.Check) bool {
		if c.StartedAt != ended.StartedAt || c.Told {
			return false
		}
		c.Told = true
		return true
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "zcp: check status: %v\n", err)
	}
}
