package tools

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// handleAdoptLocal links one Zerops runtime service as the stage of a
// local-only project. Used to resolve the "multiple runtimes detected"
// ambiguity surfaced by auto-adopt (plan §7.3) — user picks which runtime
// becomes this project's deploy target, we upgrade Mode from local-only
// to local-stage and stamp FirstDeployedAt if the runtime is already
// ACTIVE on the platform.
//
// Refuses in container env (container bootstrap is explicit — adopt-local
// is a local-only concept). Refuses if the meta is already local-stage
// (user would have to explicit-delete their state to relink). Refuses if
// the target hostname isn't a live runtime service (typo, managed
// service, or stale reference).
func handleAdoptLocal(ctx context.Context, client platform.Client, projectID, stateDir string, input WorkflowInput, rt runtime.Info) (*mcp.CallToolResult, any, error) {
	if rt.InContainer {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"action=\"adopt-local\" is for local env — use workflow=\"bootstrap\" in container env",
			""), WithRecoveryStatus()), nil, nil
	}
	if input.TargetService == "" {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"targetService is required for action=\"adopt-local\"",
			"Pass targetService=<runtime-hostname> — the Zerops runtime to link as stage for this local project"), WithRecoveryStatus()), nil, nil
	}

	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("read metas: %v", err),
			""), WithRecoveryStatus()), nil, nil
	}
	if len(metas) == 0 {
		return convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			"No local project meta exists. Auto-adopt runs on server start — restart ZCP, or the API call failed during startup.",
			""), WithRecoveryStatus()), nil, nil
	}

	// Find the (single) local meta. Local projects have exactly one meta
	// keyed by project name. Container metas are not our concern here.
	var local *workflow.ServiceMeta
	for _, m := range metas {
		if m.Mode == topology.PlanModeLocalOnly || m.Mode == topology.PlanModeLocalStage {
			local = m
			break
		}
	}
	if local == nil {
		return convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			"No local-env meta found",
			"action=\"adopt-local\" only applies to local env"), WithRecoveryStatus()), nil, nil
	}
	if local.Mode == topology.PlanModeLocalStage {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("Stage already linked: project %q → %s", local.Hostname, local.FirstStage().Hostname),
			"To re-link, edit .zcp/state/services/ manually or delete the local meta and restart ZCP"), WithRecoveryStatus()), nil, nil
	}

	// Confirm the target hostname is a live runtime service. The direct read:
	// its active app version names its source, which tells a stage imported
	// without code from one holding a deploy.
	services, err := ops.ListProjectServicesDirect(ctx, client, projectID)
	if err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("list services: %v", err),
			""), WithRecoveryStatus()), nil, nil
	}
	var target *platform.ServiceStack
	for i, s := range services {
		if s.Name != input.TargetService {
			continue
		}
		if s.IsSystem() {
			continue
		}
		typeName := s.ServiceStackTypeInfo.ServiceStackTypeVersionName
		if topology.IsPoolOrSandboxType(typeName) {
			return convertError(platform.NewPlatformError(
				platform.ErrInvalidParameter,
				fmt.Sprintf("%q is %s (%s), not an app runtime — can't be a deploy target", s.Name, poolOrSandboxLabel(typeName), typeName),
				"Pass an app runtime service hostname; a Swarm pool or Zerops Box is infrastructure an app uses"), WithRecoveryStatus()), nil, nil
		}
		if topology.IsManagedService(typeName) {
			return convertError(platform.NewPlatformError(
				platform.ErrInvalidParameter,
				fmt.Sprintf("%q is a managed service (%s), not a runtime — can't be a deploy target", s.Name, typeName),
				"Pass a runtime service hostname (e.g. an app container, not a db/cache/storage)"), WithRecoveryStatus()), nil, nil
		}
		target = &services[i]
		break
	}
	if target == nil {
		return convertError(platform.NewPlatformError(
			platform.ErrServiceNotFound,
			fmt.Sprintf("runtime service %q not found in project", input.TargetService),
			""), WithRecoveryStatus()), nil, nil
	}

	// Upgrade meta: local-only → local-stage, link target. Locked RMW so a
	// concurrent orthogonal-field update on this meta can't be lost (XCUT-1).
	if err := workflow.UpdateServiceMeta(stateDir, local.Hostname, func(m *workflow.ServiceMeta) error {
		m.Mode = topology.PlanModeLocalStage
		m.Stages = []topology.StageRef{{Hostname: target.Name}}
		// Newly-linked stage means develop-strategy-review will prompt the
		// agent post-deploy. Already unset coming in (per Phase-9 parity)
		// but write defensively in case an upgrade path leaves it stale.
		m.CloseDeployMode = topology.CloseModeUnset
		m.CloseDeployModeConfirmed = false
		if target.Status.Is(platform.ServiceStatusActive) && target.HasDeployedCode() && m.FirstDeployedAt == "" {
			m.FirstDeployedAt = time.Now().UTC().Format(time.RFC3339)
		}
		return nil
	}); err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("write meta: %v", err),
			""), WithRecoveryStatus()), nil, nil
	}

	// Gate A — run cascade. On hit, writeBackCache persists
	// StageSetupName onto the meta. On total miss, surface a structured
	// requiresSetupInput blocker — adoption is agent-driven so the agent
	// receives the recovery shape directly; LocalAutoAdopt silently
	// swallows the same miss because no agent is listening at boot.
	_, cascadeErr := workflow.ResolveCanonicalSetup(ctx, client, workflow.ResolveCanonicalSetupInput{
		StateDir:       stateDir,
		ServiceID:      target.ID,
		TargetHostname: target.Name,
		Mode:           topology.ModeStage,
	})
	var blocker *workflow.ErrRequiresSetupInput
	if errors.As(cascadeErr, &blocker) {
		return jsonResult(buildRequiresSetupInputResponse(target.Name, blocker)), nil, nil
	}

	return jsonResult(adoptLocalResponse{
		Status:    "linked",
		Project:   local.Hostname,
		Stage:     target.Name,
		Mode:      topology.PlanModeLocalStage,
		CloseMode: topology.CloseModeUnset,
	}), nil, nil
}

// G11: response carries no `next` hint. CloseDeployMode is unset on
// purpose; the develop-strategy-review atom (deployStates=deployed,
// closeDeployModes=[unset]) fires on the next `zerops_workflow
// action="status"` and surfaces the per-service close-mode prompt with
// full envelope context.
type adoptLocalResponse struct {
	Status    string                   `json:"status"`
	Project   string                   `json:"project"`
	Stage     string                   `json:"stage"`
	Mode      topology.Mode            `json:"mode"`
	CloseMode topology.CloseDeployMode `json:"closeMode"`
}

// poolOrSandboxLabel names the kind of a pool or Box type for refusal prose.
func poolOrSandboxLabel(typeName string) string {
	if topology.IsPoolType(typeName) {
		return "a Swarm pool"
	}
	return "a Zerops Box"
}
