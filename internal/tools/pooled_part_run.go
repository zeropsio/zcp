package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// pooledPlanCallBudget is how long a plan's call waits for its parts' birth.
// A birth runs longer (an import, then the first builds of pool and stage,
// two minutes on an empty project): it runs on in zcp, and the call answers
// that it runs, never holding the agent's tool call past this.
const pooledPlanCallBudget = 20 * time.Second

// pooledRuns is the server's one parts' birth that outlives the call that
// started it, until a call of the same plan collects how it ended.
type pooledRuns struct {
	mu     sync.Mutex
	run    *pooledRun
	budget time.Duration
}

// pooledRun is one plan's birth: its key (pooledPlanKey), its own progress
// (the waiting call's notifications, and the status file), and its end.
type pooledRun struct {
	key      string
	started  time.Time
	progress *standupProgress
	done     chan struct{}
	stood    standupResponse
	err      error
}

// pooledPlanKey is the plan as samePooledPlan compares it.
func pooledPlanKey(targets []workflow.BootstrapTarget, repository string) string {
	plan, err := json.Marshal(targets)
	if err != nil {
		return repository + "\x00" + fmt.Sprint(targets)
	}
	return repository + "\x00" + string(plan)
}

// start is the run of the plan key: the one of the same plan, running or
// ended and not yet collected, now notifying this call; else a new run of
// birth on ctx without its cancel, so the call's end does not end it. False
// with the running run of another plan, which this call does not start.
func (r *pooledRuns) start(ctx context.Context, key string, send ops.ProgressCallback, status *standupStatus, birth func(context.Context, *standupProgress) (standupResponse, error)) (*pooledRun, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if run := r.run; run != nil {
		if run.key == key {
			run.progress.attach(send)
			return run, true
		}
		select {
		case <-run.done:
		default:
			return run, false
		}
	}
	progress := newStandupProgress(send)
	progress.status = status
	run := &pooledRun{key: key, started: time.Now(), progress: progress, done: make(chan struct{})}
	r.run = run
	go func() {
		defer close(run.done)
		run.stood, run.err = birth(context.WithoutCancel(ctx), progress)
	}()
	return run, true
}

// wait is how run ended, within the call's budget; ended false while it runs
// on. An ended run is collected: the next plan starts afresh.
func (r *pooledRuns) wait(ctx context.Context, run *pooledRun) (stood standupResponse, ended bool, err error) {
	budget := r.budget
	if budget == 0 {
		budget = pooledPlanCallBudget
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-run.done:
		r.mu.Lock()
		if r.run == run {
			r.run = nil
		}
		r.mu.Unlock()
		return run.stood, true, run.err
	case <-timer.C:
	case <-ctx.Done():
	}
	run.progress.attach(nil)
	return standupResponse{}, false, nil
}

// pooledPlanRunning is the answer of a call whose birth runs on: what it is
// doing now, and that the same plan again waits for it.
type pooledPlanRunning struct {
	State     string `json:"state"`
	StartedAt string `json:"startedAt"`
	Now       string `json:"now,omitempty"`
	Message   string `json:"message"`
}

func pooledPlanRunningResult(run *pooledRun) *mcp.CallToolResult {
	now := run.progress.lastSaid()
	doing := ""
	if now != "" {
		doing = " Now: " + now + "."
	}
	return jsonResult(pooledPlanRunning{
		State: "running", StartedAt: run.started.UTC().Format(time.RFC3339), Now: now,
		Message: fmt.Sprintf("The parts' birth runs on in zcp since %s; nothing failed.%s Send the same plan again: that call waits for this birth and answers how it ended. Nothing is created or built twice.", run.started.UTC().Format(time.RFC3339), doing),
	})
}

// pooledPlanBusy refuses a plan while another plan's birth runs.
func pooledPlanBusy(run *pooledRun) *platform.PlatformError {
	return platform.NewPlatformError(platform.ErrWorkflowActive,
		fmt.Sprintf("Another plan's parts are being born in this project, since %s; this plan was not started.", run.started.UTC().Format(time.RFC3339)),
		"Send that plan again to wait for its end, then this one.")
}
