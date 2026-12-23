package ops

import (
	"context"
	"sync"

	"github.com/zeropsio/zcp/internal/platform"
)

// StartedProcess is a process a call started at Zerops and has not seen end.
type StartedProcess struct {
	ProcessID string `json:"processId"`
	Action    string `json:"action,omitempty"`
}

// handBack is a call whose caller asked for the process ids instead of the
// end: tell gets them once, as soon as they are known.
type handBack struct {
	mu   sync.Mutex
	told bool
	tell func([]StartedProcess)
}

type handBackKey struct{}

// WithHandBack marks a call that hands its processes back
// (docs/spec-workflows.md §3.6): tell gets the processes of the call's action
// once, and the call goes on to its end.
func WithHandBack(ctx context.Context, tell func([]StartedProcess)) context.Context {
	return context.WithValue(ctx, handBackKey{}, &handBack{tell: tell})
}

// HandsBack reports whether the call hands its processes back (WithHandBack).
func HandsBack(ctx context.Context) bool {
	return ctx.Value(handBackKey{}) != nil
}

// TellStarted names the processes of the call's action to a call that hands
// them back. The first processes named are the answer; every other call, and
// a later one, does nothing.
func TellStarted(ctx context.Context, processes ...StartedProcess) {
	h, ok := ctx.Value(handBackKey{}).(*handBack)
	if !ok || len(processes) == 0 {
		return
	}
	h.mu.Lock()
	first := !h.told
	h.told = true
	h.mu.Unlock()
	if first {
		h.tell(processes)
	}
}

// tellBuildStarted is TellStarted for a build: a deploy sees its app version,
// so the process is the one of the project's processes that drives it. A
// process not listed yet is looked for again at the wait's next read.
func tellBuildStarted(ctx context.Context, client platform.Client, build *platform.AppVersionEvent) {
	h, ok := ctx.Value(handBackKey{}).(*handBack)
	if !ok {
		return
	}
	h.mu.Lock()
	told := h.told
	h.mu.Unlock()
	if told {
		return
	}
	processes, err := client.GetProjectProcessesDirect(ctx, build.ProjectID)
	if err != nil {
		return
	}
	for _, p := range processes {
		if p.AppVersion != nil && p.AppVersion.ID == build.ID {
			TellStarted(ctx, StartedProcess{ProcessID: p.ID, Action: p.ActionName})
			return
		}
	}
}
