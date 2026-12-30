package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/workflow"
)

// ScaleInput is the input type for zerops_scale.
type ScaleInput struct {
	ServiceHostname   string   `json:"serviceHostname"             jsonschema:"Hostname of the service to scale."`
	CPUMode           *string  `json:"cpuMode,omitempty"           jsonschema:"CPU scaling mode: SHARED or DEDICATED."`
	MinCPU            *int     `json:"minCpu,omitempty"            jsonschema:"Minimum CPU cores (autoscaling lower bound)."`
	MaxCPU            *int     `json:"maxCpu,omitempty"            jsonschema:"Maximum CPU cores (autoscaling upper bound)."`
	StartCPU          *int     `json:"startCpu,omitempty"          jsonschema:"Initial CPU cores on service start."`
	MinRAM            *float64 `json:"minRam,omitempty"            jsonschema:"Minimum RAM in GB (autoscaling lower bound)."`
	MaxRAM            *float64 `json:"maxRam,omitempty"            jsonschema:"Maximum RAM in GB (autoscaling upper bound)."`
	MinDisk           *float64 `json:"minDisk,omitempty"           jsonschema:"Minimum disk size in GB (autoscaling lower bound)."`
	MaxDisk           *float64 `json:"maxDisk,omitempty"           jsonschema:"Maximum disk size in GB (autoscaling upper bound)."`
	MinContainers     *int     `json:"minContainers,omitempty"     jsonschema:"Minimum number of containers (autoscaling lower bound)."`
	MaxContainers     *int     `json:"maxContainers,omitempty"     jsonschema:"Maximum number of containers (autoscaling upper bound)."`
	MinFreeRAMGB      *float64 `json:"minFreeRamGB,omitempty"      jsonschema:"Absolute free RAM threshold in GB. Scale-up triggers when free RAM drops below this. Whichever of minFreeRamGB or minFreeRamPercent provides MORE free memory is used. Default: 0.0625 (64 MB). Prevents OOM and preserves kernel disk cache."` //nolint:tagliatelle // matches Zerops import.yaml naming
	MinFreeRAMPercent *float64 `json:"minFreeRamPercent,omitempty" jsonschema:"Free RAM threshold as percentage of granted RAM (0-100). Scales proportionally — e.g. 5%% of 12 GB = 600 MB buffer. Whichever of minFreeRamGB or minFreeRamPercent provides MORE free memory is used. Default: 0 (disabled)."`
	MinFreeCPUCores   *float64 `json:"minFreeCpuCores,omitempty"   jsonschema:"Free CPU threshold as fraction of one core (0.0-1.0). Value 0.2 means scale-up when less than 20%% of one core is free. DEDICATED CPU mode only — ignored in SHARED mode. Default: 0.1 (10%%)."`
	MinFreeCPUPercent *float64 `json:"minFreeCpuPercent,omitempty" jsonschema:"Free CPU threshold as percentage of total capacity across ALL cores (0-100). DEDICATED CPU mode only — ignored in SHARED mode. Default: 0 (disabled)."`
	// ConfirmDestructive acknowledges that lowering a pool's maxContainers
	// deletes the leased containers a first call named (diagnose-before-
	// destruct, the zerops_import override pattern).
	ConfirmDestructive *DestructiveAck `json:"confirmDestructive,omitempty" jsonschema:"Pool maxContainers lowering over a lease: echo wouldDestroy.operation and .targets from the DIAGNOSIS_REQUIRED refusal."`
}

// poolShrinkOperation names the destructive operation of lowering a pool's
// maxContainers over a lease (DiagnosedDestruction.Operation).
const poolShrinkOperation = "pool-shrink"

// ScaleToolOption configures RegisterScale.
type ScaleToolOption func(*scaleToolConfig)

type scaleToolConfig struct {
	copies   func() ops.LeaseDeps
	stateDir string
	swarm    ops.SwarmFactory
}

// WithPoolOrchestratorsForScale lets zerops_scale ask a pool's orchestrator,
// through swarm, which containers lowering its maxContainers deletes, and
// tell zcp's own leases (records under stateDir) from other holders'.
// Without it zcp cannot check, and every lowering of a pool's maximum needs
// an acknowledgment. The service metas under stateDir also say which services
// are dev runtimes, held at one container (docs/spec-workflows.md §8 O7).
func WithPoolOrchestratorsForScale(stateDir string, swarm ops.SwarmFactory) ScaleToolOption {
	return func(c *scaleToolConfig) { c.stateDir, c.swarm = stateDir, swarm }
}

// GroupRecipeSteer is what a tool that changed a service's scale asks once
// the change landed: the group recipe's steer for that host
// (groupRecipeScalingSteer), "" when there is nothing to say. Nil outside a
// Mate.
type GroupRecipeSteer func(ctx context.Context, host string) string

// NewGroupRecipeSteer is the steer for a Mate's container; nil anywhere else.
func NewGroupRecipeSteer(client platform.Client, httpClient ops.HTTPDoer, rt runtime.Info, stateDir string, schemas *schema.Cache) GroupRecipeSteer {
	if !rt.MateEnabled || httpClient == nil {
		return nil
	}
	return func(ctx context.Context, host string) string {
		return groupRecipeScalingSteer(ctx, client, httpClient, rt, stateDir, host, schemas)
	}
}

// scaleResponse is the scale result and, once it landed, the group recipe's
// steer for the host.
type scaleResponse struct {
	*ops.ScaleResult
	GroupRecipe string `json:"groupRecipe,omitempty"`
}

// RegisterScale registers the zerops_scale tool. steer, when set, is asked
// once a scale change landed (GroupRecipeSteer). Lowering a pool's
// maxContainers is checked against its orchestrator first, and a lowering
// that would delete a leased container — or that cannot be checked — needs
// confirmDestructive (spec-workflows §8 PS-7). In a Mate it refuses a change's
// preview (refuseKeptService).
func RegisterScale(srv *mcp.Server, client platform.Client, projectID string, rt runtime.Info, steer GroupRecipeSteer, opts ...ScaleToolOption) {
	var cfg scaleToolConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	poolDeps := ops.LeaseDeps{Client: client, ProjectID: projectID, StateDir: cfg.stateDir, Swarm: cfg.swarm}
	addFollowedTool(srv, &mcp.Tool{
		Name:        "zerops_scale",
		Description: "Scale a service: adjust CPU, RAM, disk, and container autoscaling (verticalAutoscaling only — does NOT set the PostgreSQL/Valkey `profile`/`profileOverrides`). Blocks until completion (FINISHED/FAILED). Constraints: deployment variant (`:single`/`:ha`) immutable; Docker has no autoscaling; CPU mode changeable once/hour; managed services support vertical only, container count fixed by variant (`:single`=1, `:ha`=3); pool counts (0-10) cap orchestrator leases; Box takes none. See zerops_knowledge query=\"scaling\".",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Scale a service",
			IdempotentHint:  true,
			DestructiveHint: boolPtr(false),
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, input ScaleInput) (*mcp.CallToolResult, any, error) {
		if input.ServiceHostname == "" {
			return convertError(platform.NewPlatformError(
				platform.ErrServiceRequired, "Service hostname is required",
				"Provide serviceHostname parameter")), nil, nil
		}
		if err := refuseKeptService(ctx, client, projectID, "", rt.MateEnabled, input.ServiceHostname, ""); err != nil {
			return convertError(err), nil, nil
		}

		var saves ops.CopySaves
		defer saves.Close()
		var refused *DiagnosedDestruction
		var kept string
		guard := ops.WithPoolShrinkGuard(poolDeps, func(plan ops.PoolShrink) error {
			deps := poolDeps
			if cfg.copies != nil {
				deps = cfg.copies()
			}
			expected := poolShrinkDestruction(ctx, saves.ReadWith(deps), plan, input)
			if err := ValidateDestructiveAck(input.ConfirmDestructive, expected); err != nil {
				refused = &expected
				return err
			}
			var err error
			kept, err = saves.Save(ctx)
			return err
		})
		result, err := ops.Scale(ctx, client, projectID, input.ServiceHostname, ops.ScaleParams{
			CPUMode:           input.CPUMode,
			MinCPU:            input.MinCPU,
			MaxCPU:            input.MaxCPU,
			StartCPU:          input.StartCPU,
			MinRAM:            input.MinRAM,
			MaxRAM:            input.MaxRAM,
			MinDisk:           input.MinDisk,
			MaxDisk:           input.MaxDisk,
			MinContainers:     input.MinContainers,
			MaxContainers:     input.MaxContainers,
			MinFreeRAMGB:      input.MinFreeRAMGB,
			MinFreeRAMPercent: input.MinFreeRAMPercent,
			MinFreeCPUCores:   input.MinFreeCPUCores,
			MinFreeCPUPercent: input.MinFreeCPUPercent,
		}, scaleOptions(cfg.stateDir, input.ServiceHostname, guard)...)
		if err = saves.Sent(ctx, err); err != nil {
			if refused != nil {
				return convertError(err, WithWouldDestroy(refused)), nil, nil
			}
			return convertError(err), nil, nil
		}

		if result.Process != nil {
			onProgress := buildProgressCallback(ctx, req)
			var cut waitCut
			result.Process, cut = pollManageProcess(ctx, client, result.Process, onProgress)
			result.TimedOut, result.Refused = cut.TimedOut, cut.Refused
		}
		resp := scaleResponse{ScaleResult: result}
		switch {
		case result.Refused != "":
			result.NextActions = "Whether the scaling took is not known; verify with zerops_discover."
		case result.TimedOut:
			result.NextActions = "Scaling did not confirm within the poll window — verify with zerops_discover; the change may still be applying."
		default:
			result.NextActions = nextActionScaleSuccess
			// Only a change that landed is read back and is the recipe's
			// business: a failed or canceled process changed nothing.
			if result.Process == nil || ops.ProcessOutcomeOf(result.Process.Status) == ops.ProcessFinished {
				if err := ops.ReadBackScale(ctx, client, result); err != nil {
					result.Message = err.Error()
				}
			}
			if steer != nil && result.Process != nil && ops.ProcessOutcomeOf(result.Process.Status) == ops.ProcessFinished {
				resp.GroupRecipe = steer(ctx, input.ServiceHostname)
			}
		}
		result.NextActions = joinSentences(result.NextActions, kept)
		return processResult(resp, result.Process), nil, nil
	})
}

// scaleOptions are guard and, for a dev runtime the service metas under
// stateDir record, the hold at one container (docs/spec-workflows.md §8 O7).
// A meta that cannot be read leaves the scale unguarded: the platform's own
// rules still apply.
func scaleOptions(stateDir, hostname string, guard ops.ScaleOption) []ops.ScaleOption {
	opts := []ops.ScaleOption{guard}
	if stateDir == "" {
		return opts
	}
	if meta, err := workflow.FindServiceMeta(stateDir, hostname); err == nil && meta != nil && meta.IsOneContainerDev(hostname) {
		opts = append(opts, ops.WithDevService())
	}
	return opts
}

// holdDevContainers sets every dev runtime among hosts that the service
// metas under stateDir record to one container (ops.HoldDevAtOneContainer)
// — the moment zcp records a runtime as a dev service — and returns one
// line per service it changed or could not change. Best-effort: a failure
// is reported, never a refusal of the step that recorded the service.
func holdDevContainers(ctx context.Context, client platform.Client, projectID, stateDir string, hosts []string) []string {
	if client == nil || stateDir == "" || len(hosts) == 0 {
		return nil
	}
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		return []string{fmt.Sprintf("zcp could not read its service records to hold the dev services at one container: %v.", err)}
	}
	byHost := workflow.ManagedRuntimeIndex(metas)
	var lines []string
	for _, host := range hosts {
		if meta := byHost[host]; meta == nil || !meta.IsOneContainerDev(host) {
			continue
		}
		hold, err := ops.HoldDevAtOneContainer(ctx, client, projectID, host)
		if err != nil {
			lines = append(lines, fmt.Sprintf("%s keeps its container counts: %v. Set them with zerops_scale serviceHostname=%q minContainers=1 maxContainers=1.", host, err, host))
			continue
		}
		if line := hold.Line(); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// poolShrinkDestruction is what lowering a pool's maxContainers would erase,
// as the diagnose-before-destruct gate states it: the leased containers that
// go (each with whose lease it is), or — when the orchestrator could not be
// asked — the pool itself, since zcp cannot name them. A copy with unsaved work
// is named with its mark (deletedCopies). Retry is the same call with the
// acknowledgment added.
func poolShrinkDestruction(ctx context.Context, deps ops.LeaseDeps, plan ops.PoolShrink, input ScaleInput) DiagnosedDestruction {
	d := DiagnosedDestruction{Operation: poolShrinkOperation}
	if plan.Unread != "" {
		d.Targets = []string{plan.Pool}
		d.Diagnoses = []TargetDiagnosis{{Hostname: plan.Pool, Cause: "zcp cannot check which containers go: " + plan.Unread}}
		d.Then = "zerops_lease action=status lists the pool's leases"
	} else {
		var yours []string
		going := plan.LeasedDeletes()
		leased := make([]string, 0, len(going))
		for _, c := range going {
			leased = append(leased, c.Alias)
			d.Diagnoses = append(d.Diagnoses, TargetDiagnosis{Hostname: c.Alias, Cause: c.Whose()})
			if c.Yours {
				yours = append(yours, "zerops_lease action=release lease="+c.Alias+" branch="+cmp.Or(c.Branch, "main"))
			}
		}
		for _, c := range plan.Deletes {
			d.Loss.Containers = append(d.Loss.Containers, c.Alias)
		}
		d.addCopies(ops.ReadCopies(ctx, deps, leased))
		keep := fmt.Sprintf("keep maxContainers %d or higher, which deletes no lease", plan.LowestSafe)
		if len(yours) > 0 {
			d.Then = fmt.Sprintf("Release the leases of yours you no longer need first (%s; a release refuses while a lease holds unpushed work), or %s", strings.Join(yours, ", "), keep)
		} else {
			d.Then = "Only a lease's holder can release it; " + keep
		}
	}
	args := map[string]any{}
	if raw, err := json.Marshal(input); err == nil {
		_ = json.Unmarshal(raw, &args)
	}
	args["confirmDestructive"] = map[string]any{"operation": poolShrinkOperation, "acknowledgedTargets": append([]string{}, d.Targets...)}
	d.Retry = &RetryCall{Tool: "zerops_scale", Args: args}
	return d
}
