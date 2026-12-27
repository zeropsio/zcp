package workflow

import (
	"fmt"
	"sort"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// FlowOffering represents a workflow available to the agent.
type FlowOffering struct {
	Workflow string `json:"workflow"`
	Priority int    `json:"priority"`
	Hint     string `json:"hint,omitempty"`
}

// RouterInput contains the environmental signals used for routing decisions.
// Routing is fact-based: no project state classification, just service facts.
type RouterInput struct {
	ServiceMetas      []*ServiceMeta
	ActiveSessions    []SessionEntry
	Mate              bool
	LiveServices      []string
	LiveServiceStacks map[string]platform.ServiceStack // hostname → the service as listed; used by offerings that need deploy state (export)
	UnmanagedRuntimes []string                         // runtime hostnames without complete ServiceMeta
	WorkSession       *WorkSession                     // current-PID session, nil when none; used for deploy-history derivation
	Environment       Environment                      // container / local — gates env-scoped offerings (e.g. export is container-only)
}

// Route takes environmental signals and returns available workflows.
// Returns factual data — no recommendations, no intent matching.
// The LLM decides what to do based on the facts.
func Route(input RouterInput) []FlowOffering {
	// Filter stale metas: only keep metas whose hostname is in LiveServices.
	metas := filterStaleMetas(input.ServiceMetas, input.LiveServices)

	// Separate complete and incomplete metas.
	var completeMetas []*ServiceMeta
	var incompleteMetas []*ServiceMeta
	for _, m := range metas {
		if m.IsComplete() {
			completeMetas = append(completeMetas, m)
		} else {
			incompleteMetas = append(incompleteMetas, m)
		}
	}

	var offerings []FlowOffering

	// 1. Incomplete bootstrap → offer resume alongside other offerings (not exclusive).
	if len(incompleteMetas) > 0 {
		offerings = append(offerings, FlowOffering{
			Workflow: "bootstrap",
			Priority: 1,
			Hint:     resumeHint(input.Mate, input.ActiveSessions, incompleteMetas),
		})
	}

	// Use completeMetas for strategy-based offerings below.
	metas = completeMetas

	// 2. Unmanaged runtimes exist → adoption as priority 1.
	if len(input.UnmanagedRuntimes) > 0 {
		offerings = append(offerings, FlowOffering{
			Workflow: "bootstrap",
			Priority: 1,
			Hint: fmt.Sprintf(`zerops_workflow action="start" workflow="bootstrap" — adopt: %s`,
				strings.Join(input.UnmanagedRuntimes, ", ")),
		})
	}

	// 3. Bootstrapped metas exist → strategy-based deploy.
	if len(metas) > 0 {
		offerings = append(offerings, strategyOfferings(metas, input.LiveServiceStacks, input.WorkSession, input.Environment, input.Mate)...)
		// Offer adding new services only when nothing needs adoption.
		if len(input.UnmanagedRuntimes) == 0 {
			offerings = append(offerings, FlowOffering{
				Workflow: "bootstrap",
				Priority: 3,
				Hint:     `zerops_workflow action="start" workflow="bootstrap"`,
			})
		}
	}

	// 4. Nothing at all → create first services.
	if len(metas) == 0 && len(input.UnmanagedRuntimes) == 0 && (!input.Mate || len(incompleteMetas) == 0) {
		offerings = append(offerings, FlowOffering{
			Workflow: "bootstrap",
			Priority: 1,
			Hint:     resumeHint(input.Mate, input.ActiveSessions, nil),
		})
	}

	offerings = appendUtilities(offerings)

	sort.Slice(offerings, func(i, j int) bool {
		return offerings[i].Priority < offerings[j].Priority
	})

	return offerings
}

// ResumableSessions excludes sessions running in another process. The caller
// classifies the registry before passing it to the Mate router.
func ResumableSessions(alive, dead []SessionEntry, currentPID int) []SessionEntry {
	result := append([]SessionEntry(nil), dead...)
	for _, s := range alive {
		if s.PID == currentPID {
			result = append(result, s)
		}
	}
	return result
}

// resumeHint ties Mate sessions to incomplete metas, or lists interrupted
// sessions after the start hint when there are no metas.
func resumeHint(mate bool, sessions []SessionEntry, incomplete []*ServiceMeta) string {
	const start = `zerops_workflow action="start" workflow="bootstrap"`
	if !mate {
		for _, s := range sessions {
			if s.Workflow == WorkflowBootstrap {
				return fmt.Sprintf(`zerops_workflow action="resume" sessionId="%s"`, s.SessionID)
			}
		}
		return start
	}

	owners := make(map[string]bool, len(incomplete))
	for _, meta := range incomplete {
		owners[meta.BootstrapSession] = true
	}
	var candidates []string
	for _, s := range sessions {
		if s.Workflow != WorkflowBootstrap {
			continue
		}
		if len(incomplete) > 0 && !owners[s.SessionID] {
			continue
		}
		candidates = append(candidates, fmt.Sprintf(`zerops_workflow action="resume" sessionId=%q (intent=%q, created=%q)`, s.SessionID, s.Intent, s.CreatedAt))
	}
	if len(candidates) == 0 {
		return start
	}
	lead := "Incomplete bootstrap sessions:"
	if len(incomplete) == 0 {
		lead = start + "\nInterrupted bootstrap sessions:"
	}
	return lead + "\nOnly the conversation that began a session should resume it:\n" + strings.Join(candidates, "\n")
}

// filterStaleMetas returns only metas whose Hostname appears in liveServices.
// If liveServices is empty, returns all metas (no filtering).
//
// Local-env metas (Mode = local-stage / local-only) are always retained —
// their Hostname is the Zerops project name, which is never a platform
// service hostname and would otherwise always be filtered out. Stage
// linkage for local-stage is separately checked via Stages.
func filterStaleMetas(metas []*ServiceMeta, liveServices []string) []*ServiceMeta {
	if len(liveServices) == 0 {
		return metas
	}
	live := make(map[string]bool, len(liveServices))
	for _, h := range liveServices {
		live[h] = true
	}
	var result []*ServiceMeta
	for _, m := range metas {
		if m.Mode == topology.PlanModeLocalStage || m.Mode == topology.PlanModeLocalOnly {
			result = append(result, m)
			continue
		}
		if live[m.Hostname] {
			result = append(result, m)
		}
	}
	return result
}

// strategyOfferings creates offerings based on the dominant close-deploy mode across metas.
// Deploy is always offered (close mode is resolved within the flow, not before).
// live + ws are threaded for deploy-state derivation (see DeriveDeployed);
// both may be nil/empty — derivation degrades gracefully. env gates env-scoped
// offerings (export is container-only in Release A; local export is deferred).
//
// Reads meta.GitPushState for the ladder-aware hint (L1 pairs deliver
// via git push; spec-git-delivery-target §2) — close-mode no longer
// carries delivery mechanism, only done-ness ownership.
func strategyOfferings(metas []*ServiceMeta, live map[string]platform.ServiceStack, ws *WorkSession, env Environment, mate bool) []FlowOffering {
	// Always offer deploy — ladder-aware hint when any pair delivers via
	// git push (L1: GitPushState=configured makes push the terminal act).
	developHint := `zerops_workflow action="start" workflow="develop" intent="<what this task changes>"`
	anyRepoDelivery := false
	for _, m := range metas {
		if m != nil && m.GitPushState == topology.GitPushConfigured && !m.CodeInHQ() {
			anyRepoDelivery = true
			break
		}
	}
	if anyRepoDelivery {
		developHint += ` — REQUIRED before pushing code to a git remote (handles auth, GIT_TOKEN, push)`
	}
	offerings := []FlowOffering{{
		Workflow: "develop", Priority: 1, Hint: developHint,
	}}

	// Close-mode configuration — offer the central deploy-config entry
	// point whenever any bootstrapped service exists. The deploy-strategy
	// decomposition (Phase 5) split the legacy action=strategy into three
	// orthogonal actions: close-mode (what fires at workflow close),
	// git-push-setup (capability provisioning), build-integration
	// (ZCP-managed CI). The router offering surfaces close-mode as the
	// primary entry — the other two actions are reachable via the chained
	// guidance in close-mode's response or via independent calls.
	if len(metas) > 0 {
		hint := `zerops_workflow action="close-mode" — set per-pair close-mode (auto/manual).`
		// A Mate refuses both calls: HQ gives its repositories.
		if !mate {
			hint += ` Delivery is separate: to deliver via git push run action="git-push-setup" (provisions GIT_TOKEN + remote URL; works under either close-mode), and action="build-integration" to wire a ZCP-managed CI integration (webhook|actions).`
		}
		offerings = append(offerings, FlowOffering{Workflow: "close-mode", Priority: 2, Hint: hint})
	}

	// Export — container-env only in Release A. The atom assumes SSHFS
	// + GIT_TOKEN on the container; a local-native export variant is
	// deferred to a follow-up plan. Offer whenever any bootstrapped
	// service has landed a first deploy. Deploy state comes from
	// DeriveDeployed (session history + platform status — no persistent
	// meta flag; see plan A.3).
	if env == EnvContainer {
		for _, m := range metas {
			for _, h := range m.Hostnames() {
				var svc *platform.ServiceStack
				if s, ok := live[h]; ok {
					svc = &s
				}
				if DeriveDeployed(h, svc, m, ws) {
					offerings = append(offerings, FlowOffering{
						Workflow: "export", Priority: 3,
						Hint: `zerops_workflow workflow="export" — turn a deployed service into a re-importable single-repo bundle (zerops-project-import.yaml + zerops.yaml + buildFromGit). Multi-call narrowing: probe → classify envs → publish.`,
					})
					goto afterExport
				}
			}
		}
	afterExport:
	}

	return offerings
}

// appendUtilities adds scale at priority 5 if not already present.
// (The v2 recipe offering died with the workflow="recipe" hard block —
// advertising a start the dispatcher rejects was tell/check drift;
// recipe AUTHORING lives behind the ZCP_AUTHORING gate as the
// zerops_recipe tool, and recipe CONSUMPTION is bootstrap's recipe
// route, both surfaced elsewhere.)
func appendUtilities(offerings []FlowOffering) []FlowOffering {
	has := make(map[string]bool, len(offerings))
	for _, o := range offerings {
		has[o.Workflow] = true
	}
	utils := []struct {
		name     string
		priority int
		hint     string
	}{
		{"scale", 5, `zerops_scale serviceHostname="..." — direct tool, no workflow needed`},
	}
	for _, u := range utils {
		if !has[u.name] {
			offerings = append(offerings, FlowOffering{
				Workflow: u.name,
				Priority: u.priority,
				Hint:     u.hint,
			})
		}
	}
	return offerings
}
