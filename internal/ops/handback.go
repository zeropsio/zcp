package ops

import (
	"context"
	"slices"
	"sync"

	"github.com/zeropsio/zcp/internal/platform"
)

// StartedProcess is a process a call started at Zerops and has not seen end,
// with the status it had when the call named it.
type StartedProcess struct {
	ProcessID string `json:"processId"`
	Action    string `json:"actionName,omitempty"`
	Status    string `json:"status,omitempty"`
	Service   string `json:"service,omitempty"`
	// AppVersionID is the version a build makes; a process that builds none has none.
	AppVersionID string `json:"appVersionId,omitempty"`
}

// handBack is a call that may answer with its process ids instead of the end:
// tell gets them once, as soon as they are known.
type handBack struct {
	mu   sync.Mutex
	told bool
	tell func([]StartedProcess)
	over func(answer any, processes []StartedProcess) bool
}

type handBackKey struct{}

// WithHandBack marks a call that may hand its processes back
// (docs/spec-workflows.md §3.6): tell gets the processes of the call's action
// once, and the call goes on to its end.
func WithHandBack(ctx context.Context, tell func([]StartedProcess)) context.Context {
	return WithHandOver(ctx, tell, nil)
}

// WithHandOver is WithHandBack for a call that may also answer by itself
// before its end (HandOver): over takes that answer and says whether the
// caller gets it.
func WithHandOver(ctx context.Context, tell func([]StartedProcess), over func(answer any, processes []StartedProcess) bool) context.Context {
	return context.WithValue(ctx, handBackKey{}, &handBack{tell: tell, over: over})
}

// HandOver answers the call now with answer, while the call goes on to its
// end, which a wait on processes brings. False when nobody can take it: the
// call then answers its end as any other.
func HandOver(ctx context.Context, answer any, processes ...StartedProcess) bool {
	h, ok := ctx.Value(handBackKey{}).(*handBack)
	return ok && h.over != nil && len(processes) > 0 && h.over(answer, processes)
}

// CanHandOver is whether HandOver has a caller to answer.
func CanHandOver(ctx context.Context) bool {
	h, ok := ctx.Value(handBackKey{}).(*handBack)
	return ok && h.over != nil
}

// TellStarted names the processes of the call's action to a call that may hand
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

// handGroup has the parts of one call that run beside each other named
// together: the call hears of their processes once each part has named its own
// or ended.
type handGroup struct {
	mu    sync.Mutex
	open  int
	named [][]StartedProcess
}

func newHandGroup(parts int) *handGroup {
	return &handGroup{open: parts, named: make([][]StartedProcess, parts)}
}

// part is the ctx of part i of the call ctx, and the func that says it ended.
func (g *handGroup) part(ctx context.Context, i int) (context.Context, func()) {
	if ctx.Value(handBackKey{}) == nil {
		return ctx, func() {}
	}
	var once sync.Once
	tell := func(processes []StartedProcess) {
		once.Do(func() {
			g.mu.Lock()
			g.named[i] = processes
			g.open--
			last := g.open == 0
			g.mu.Unlock()
			if last {
				TellStarted(ctx, slices.Concat(g.named...)...)
			}
		})
	}
	return WithHandBack(ctx, tell), func() { tell(nil) }
}

// tellBuildStarted is TellStarted for a build: a deploy sees its app version,
// so the process is the one of the project's processes that drives it. A
// process not listed yet is looked for again at the wait's next read; one that
// has ended is not handed back, the build's own end is the answer.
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
		if p.AppVersion == nil || p.AppVersion.ID != build.ID {
			continue
		}
		if ProcessOutcomeOf(p.Status).Ended() {
			return
		}
		started := StartedProcess{ProcessID: p.ID, Action: p.ActionName, Status: p.Status, AppVersionID: build.ID}
		for _, s := range p.ServiceStacks {
			if s.ID == build.ServiceStackID {
				started.Service = s.Name
			}
		}
		TellStarted(ctx, started)
		return
	}
}
