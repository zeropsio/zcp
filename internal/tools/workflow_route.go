package tools

import (
	"context"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// handleRoute gathers router input from live API + local state and returns flow offerings.
//
// Relocated to its own file by deploy-decomp P5 (tool API split) when
// workflow_strategy.go was deleted along with the legacy action=strategy
// handler. handleRoute is on the route action, not strategy — colocating it
// with the strategy code was incidental.
func handleRoute(ctx context.Context, _ *workflow.Engine, client platform.Client, projectID, stateDir, selfHostname string, rt runtime.Info) (*mcp.CallToolResult, any, error) {
	var liveHostnames []string
	var unmanagedRuntimes []string
	liveStacks := make(map[string]platform.ServiceStack)

	metas, _ := workflow.ListServiceMetas(stateDir)
	// Pair-keyed index (spec-workflows.md §8 E8): both halves of a
	// standard-mode pair resolve to the same *ServiceMeta; an incomplete meta
	// still appears under its hostname so the unmanaged-vs-known distinction
	// below remains correct for orphan cases.
	metaIdx := workflow.ManagedRuntimeIndex(metas)

	if client != nil && projectID != "" {
		// The direct read: its active app version names its source, which
		// is how a runtime imported without code reads as not deployed. A
		// change's preview is never offered for adoption.
		svcs, err := ops.ListProjectServicesDirect(ctx, client, projectID)
		if err == nil {
			svcs, err = passPreviews(ctx, client, rt.MateEnabled, svcs)
		}
		if err == nil {
			for _, s := range svcs {
				if s.IsSystem() || (selfHostname != "" && s.Name == selfHostname) {
					continue
				}
				liveHostnames = append(liveHostnames, s.Name)
				liveStacks[s.Name] = s
				typeName := s.ServiceStackTypeInfo.ServiceStackTypeVersionName
				if !topology.IsManagedService(typeName) && !topology.IsPoolOrSandboxType(typeName) {
					m, ok := metaIdx[s.Name]
					// Adoptable = no meta OR orphan incomplete meta (empty
					// BootstrapSession). Resumable services (incomplete +
					// non-empty BootstrapSession) are owned by a prior
					// session and route through workflow's separate resume
					// offering — including them in unmanagedRuntimes would
					// surface a parallel adopt suggestion the route engine
					// can't fulfill (adopt rejects ZCP-owned slots).
					// Mirrors workflow.adoptableServices semantics
					// (route.go:304-312) + plan §"P3 parity" /
					// codex-review-v2 §B3.
					adoptable := !ok || (!m.IsComplete() && m.BootstrapSession == "")
					if adoptable {
						unmanagedRuntimes = append(unmanagedRuntimes, s.Name)
					}
				}
			}
		}
	}

	sessions, _ := workflow.ListSessions(stateDir)
	if rt.MateEnabled {
		alive, dead := workflow.ClassifySessions(sessions)
		sessions = workflow.ResumableSessions(alive, dead, os.Getpid())
	}
	ws, _ := workflow.CurrentWorkSession(stateDir)
	return jsonResult(workflow.Route(workflow.RouterInput{
		ServiceMetas:      metas,
		ActiveSessions:    sessions,
		Mate:              rt.MateEnabled,
		LiveServices:      liveHostnames,
		LiveServiceStacks: liveStacks,
		UnmanagedRuntimes: unmanagedRuntimes,
		WorkSession:       ws,
		Environment:       workflow.DetectEnvironment(rt),
	})), nil, nil
}
