package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
)

const (
	// keptCallsDir holds one record per call whose last steps are not done, in
	// the state directory, each beside the lock file its zcp holds.
	keptCallsDir = "kept-calls"
	// keptCallWithin is how old a record may be for its steps still to be the
	// ones its caller asked for.
	keptCallWithin = 24 * time.Hour
	// keptCallTries bounds a call whose steps end every zcp that takes it up. A
	// zcp that ends for another reason during a long build counts too.
	keptCallTries = 10
	// takeUpEvery is how often a running zcp looks for calls whose zcp ended.
	takeUpEvery = time.Minute
)

// keptRecord is a call as another zcp can go on with it: the processes it
// started and what the steps after them need, never a value of a variable.
type keptRecord struct {
	Tool       string          `json:"tool"`
	ProjectID  string          `json:"projectId"`
	ProcessIDs []string        `json:"processIds,omitempty"`
	KeptAt     time.Time       `json:"keptAt"`
	Tries      int             `json:"tries,omitempty"`
	Steps      json.RawMessage `json:"steps"`
}

// keptCall is a record its zcp holds. The lock is the kernel's: it goes with
// the process however that ends, and only then may another zcp take the call
// up (HandedCalls.TakeUp). A nil keptCall keeps nothing.
type keptCall struct {
	path string
	lock *os.File
	// again leaves the record for the next take-up: its Finisher failed at a
	// step that may work later.
	again bool

	mu     sync.Mutex
	record keptRecord
}

// Finisher goes on with a call from its record: it waits for the end of what
// the call started and does the steps after it.
type Finisher func(ctx context.Context, kept *keptCall) *mcp.CallToolResult

// keepCall writes down a call whose process runs, before anything is answered,
// so its last steps are done even when this zcp ends first
// (docs/spec-workflows.md §3.6). Without a state directory, or when the record
// cannot be written, the call goes on unkept. processIDs are the call's, when
// it knows them already.
func keepCall(ctx context.Context, tool string, steps any, processIDs ...string) *keptCall {
	h := handedCallsOf(ctx)
	kept := keepSteps(h.StateDir, h.ProjectID, tool, steps, processIDs...)
	if handed, ok := ctx.Value(handedCallKey{}).(*handedCall); ok && kept != nil {
		handed.kept = kept
	}
	return kept
}

// keepSteps is keepCall for steps zcp takes inside a call or with no call at
// all, as the Mate's service does: no wait of a caller finds them.
func keepSteps(stateDir, projectID, tool string, steps any, processIDs ...string) *keptCall {
	if stateDir == "" {
		return nil
	}
	dir := filepath.Join(stateDir, keptCallsDir)
	var kept *keptCall
	var err error
	// Two services of a batch can be kept in one tick of the clock.
	for at := time.Now().UnixNano(); kept == nil && err == nil; at++ {
		kept, err = holdKeptCall(filepath.Join(dir, fmt.Sprintf("%s-%d-%d.json", tool, os.Getpid(), at)))
	}
	if err == nil {
		kept.record = keptRecord{Tool: tool, ProjectID: projectID, ProcessIDs: processIDs, KeptAt: time.Now().UTC()}
		err = kept.setSteps(steps)
	}
	if err != nil {
		kept.done()
		fmt.Fprintf(os.Stderr, "zcp: %s is not kept for another zcp: %v\n", tool, err)
		return nil
	}
	return kept
}

// holdKeptCall takes the lock of the record at path; nil while a living zcp
// holds it.
func holdKeptCall(path string) (*keptCall, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("kept calls directory: %w", err)
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("kept call lock: %w", err)
	}
	held, err := tryLockFile(f)
	if err != nil || !held {
		_ = f.Close()
		if err != nil {
			return nil, fmt.Errorf("kept call lock: %w", err)
		}
		return nil, nil //nolint:nilnil // held elsewhere: nothing to take, no failure
	}
	return &keptCall{path: path, lock: f}, nil
}

// setSteps writes what the call's last steps need as they now stand.
func (k *keptCall) setSteps(steps any) error {
	if k == nil {
		return nil
	}
	raw, err := json.Marshal(steps)
	if err != nil {
		return fmt.Errorf("kept call steps: %w", err)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.record.Steps = raw
	return k.write()
}

// noteSteps is setSteps for a call under way, which goes on when the record
// cannot be written.
func (k *keptCall) noteSteps(steps any) {
	if err := k.setSteps(steps); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: %v\n", err)
	}
}

// name writes the ids the call hands back, by which a later wait finds it.
func (k *keptCall) name(processIDs []string) {
	if k == nil {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.record.ProcessIDs = processIDs
	if err := k.write(); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: %v\n", err)
	}
}

// write replaces the record in one step: a zcp that ends meanwhile leaves the
// record before it or this one, never a part.
func (k *keptCall) write() error {
	raw, err := json.Marshal(k.record)
	if err != nil {
		return fmt.Errorf("kept call: %w", err)
	}
	if err := os.WriteFile(k.path+".new", raw, 0o600); err != nil {
		return fmt.Errorf("kept call: %w", err)
	}
	if err := os.Rename(k.path+".new", k.path); err != nil {
		return fmt.Errorf("kept call: %w", err)
	}
	return nil
}

// steps reads the record's steps into v.
func (k *keptCall) steps(v any) error {
	if err := json.Unmarshal(k.record.Steps, v); err != nil {
		return fmt.Errorf("the record of this %s call does not read: %w", k.record.Tool, err)
	}
	return nil
}

// keptAlone has the next call kept in ctx named by its own processes: the calls
// of a batch run beside each other in one call that hands all of them back.
func keptAlone(ctx context.Context) context.Context {
	if ctx.Value(handedCallKey{}) == nil {
		return ctx
	}
	alone := &handedCall{}
	return ops.WithHandBack(context.WithValue(ctx, handedCallKey{}, alone), func(processes []ops.StartedProcess) {
		alone.name(processes)
		ops.TellStarted(ctx, processes...)
	})
}

func (k *keptCall) finish() {
	if k != nil && k.again {
		k.release()
		return
	}
	k.done()
}

// done drops the record: the call's last steps are over.
func (k *keptCall) done() {
	if k == nil {
		return
	}
	_ = os.Remove(k.path)
	k.release() // Windows removes no open file; whoever locks it now finds no record
	_ = os.Remove(k.path + ".lock")
}

// release lets another zcp take the call up.
func (k *keptCall) release() {
	if k == nil {
		return
	}
	_ = unlockFile(k.lock)
	_ = k.lock.Close()
}

// TakeUpUntil takes up calls whose zcp ended, now and every minute until ctx
// ends: a zcp may end, or give its exit up (exitDrainBound), beside others
// that go on.
func (h *HandedCalls) TakeUpUntil(ctx context.Context) {
	look := time.NewTicker(takeUpEvery)
	defer look.Stop()
	for {
		h.TakeUp(ctx)
		select {
		case <-ctx.Done():
			return
		case <-look.C:
		}
	}
}

// TakeUp goes on with every kept call no living zcp holds, each off the
// caller's path as the call it was, so a wait on its processes brings its
// result here too.
func (h *HandedCalls) TakeUp(ctx context.Context) {
	if h.StateDir == "" {
		return
	}
	dir := filepath.Join(h.StateDir, keptCallsDir)
	records, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "zcp: kept calls: %v\n", err)
		}
		return
	}
	for _, f := range records {
		if strings.HasSuffix(f.Name(), ".json") {
			h.takeUp(ctx, filepath.Join(dir, f.Name()))
		}
	}
}

func (h *HandedCalls) takeUp(ctx context.Context, path string) {
	kept, err := holdKeptCall(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zcp: %v\n", err)
	}
	if kept == nil {
		return
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		kept.done() // its own zcp finished it while this one looked
		return
	}
	if err == nil {
		err = json.Unmarshal(raw, &kept.record)
	}
	record := &kept.record
	finish := h.Finishers[record.Tool]
	switch {
	case err != nil:
		fmt.Fprintf(os.Stderr, "zcp: the kept call %s does not read, dropped: %v\n", filepath.Base(path), err)
		kept.done()
		return
	case record.Tries >= keptCallTries || time.Since(record.KeptAt) > keptCallWithin:
		fmt.Fprintf(os.Stderr, "zcp: the last steps of a %s call of %s are given up after %d tries; its processes: %s\n",
			record.Tool, record.KeptAt.Format(time.RFC3339), record.Tries, strings.Join(record.ProcessIDs, ", "))
		kept.done()
		return
	case record.ProjectID != h.ProjectID || finish == nil:
		kept.release()
		return
	}
	record.Tries++
	if err := kept.write(); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: %v\n", err)
		kept.release()
		return
	}
	fmt.Fprintf(os.Stderr, "zcp: goes on with a %s call of %s whose zcp ended before its last steps; its processes: %s\n",
		record.Tool, record.KeptAt.Format(time.RFC3339), strings.Join(record.ProcessIDs, ", "))
	handed := &handedCall{processIDs: record.ProcessIDs, done: make(chan struct{}), kept: kept}
	for _, id := range handed.processIDs {
		h.byProcess.Store(id, handed)
	}
	h.run(func() {
		defer close(handed.done)
		defer kept.finish()
		// The wait that took the call up is on its processes, and starts none.
		handed.answer = finish(ops.WithHandBack(context.WithoutCancel(ctx), func([]ops.StartedProcess) {}), kept)
		fmt.Fprintf(os.Stderr, "zcp: the %s call of %s is over, failed: %t; its processes: %s\n", record.Tool,
			record.KeptAt.Format(time.RFC3339), handed.answer != nil && handed.answer.IsError, strings.Join(record.ProcessIDs, ", "))
	})
}
