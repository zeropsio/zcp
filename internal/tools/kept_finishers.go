package tools

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// KeptCallDeps are the parts the finishers of kept calls work with, those the
// server registered the calls' tools with.
type KeptCallDeps struct {
	Client      platform.Client
	HTTPClient  ops.HTTPDoer
	SSH         ops.SSHDeployer
	LogFetcher  platform.LogFetcher
	ProjectID   string
	StateDir    string
	RtInfo      runtime.Info
	RecipeSteer GroupRecipeSteer
	Box         ops.BoxFactory
}

// KeptCallFinishers go on with every call zcp keeps (keepCall), by its tool:
// each through the same steps its own call takes.
func KeptCallFinishers(d KeptCallDeps) map[string]Finisher {
	finishers := map[string]Finisher{
		keptSwitchOn: switchOnFinisher(d.Client, d.ProjectID, d.StateDir),
		keptDeploySSH: finisherOf(func(ctx context.Context, steps deploySSHSteps) *mcp.CallToolResult {
			steps.Deploy.Resumed()
			return finishDeploySSH(ctx, d, steps, true, nil)
		}),
		keptDeployLocal: finisherOf(func(ctx context.Context, steps deployLocalSteps) *mcp.CallToolResult {
			steps.Deploy.Resumed()
			return finishDeployLocal(ctx, d, steps, true, nil)
		}),
		keptAppVersion: finisherOf(func(ctx context.Context, steps appVersionSteps) *mcp.CallToolResult {
			return finishAppVersion(ctx, d, steps, true)
		}),
		keptGitPush: func(ctx context.Context, kept *keptCall) *mcp.CallToolResult {
			return finisherOf(func(ctx context.Context, steps gitPushSteps) *mcp.CallToolResult {
				return finishGitPush(ctx, d, steps, true, kept, nil)
			})(ctx, kept)
		},
		keptEnv: finisherOf(func(ctx context.Context, steps envSteps) *mcp.CallToolResult {
			return settleEnvChange(ctx, d.Client, d.ProjectID, d.StateDir, d.RtInfo.ServiceName, steps, true, nil)
		}),
		keptDelete: func(ctx context.Context, kept *keptCall) *mcp.CallToolResult {
			return finisherOf(func(ctx context.Context, steps deleteSteps) *mcp.CallToolResult {
				return finishDelete(ctx, d.Client, d.ProjectID, d.StateDir, steps, kept, nil)
			})(ctx, kept)
		},
		keptImport: finisherOf(func(ctx context.Context, steps importSteps) *mcp.CallToolResult {
			box := &ops.BoxDeps{Client: d.Client, ProjectID: d.ProjectID, Box: d.Box}
			return finishImport(ctx, d.Client, d.ProjectID, d.StateDir, d.RtInfo, d.RecipeSteer, box, steps, nil)
		}),
	}
	finishers["zerops_delete"] = finishers[keptDelete]
	return finishers
}

// finisherOf reads a record's steps for finish; steps that do not read are
// the call's error.
func finisherOf[S any](finish func(context.Context, S) *mcp.CallToolResult) Finisher {
	return func(ctx context.Context, kept *keptCall) *mcp.CallToolResult {
		var steps S
		if err := kept.steps(&steps); err != nil {
			return convertError(err)
		}
		return finish(ctx, steps)
	}
}
