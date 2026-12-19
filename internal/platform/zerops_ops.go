package platform

import (
	"context"

	"github.com/zeropsio/zerops-go/dto/input/path"
	"github.com/zeropsio/zerops-go/dto/input/query"
	"github.com/zeropsio/zerops-go/types"
	"github.com/zeropsio/zerops-go/types/uuid"
)

// ---------------------------------------------------------------------------
// Lifecycle
// ---------------------------------------------------------------------------

func (z *ZeropsClient) StartService(ctx context.Context, serviceID string) (*Process, error) {
	pathParam := path.ServiceStackId{Id: uuid.ServiceStackId(serviceID)}
	resp, err := z.handler.PutServiceStackStart(ctx, pathParam)
	if err != nil {
		return nil, mapWriteError(err, "service", "start service "+serviceID, "service "+serviceID)
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapWriteError(err, "service", "start service "+serviceID, "service "+serviceID)
	}
	proc := mapProcess(out)
	return &proc, nil
}

func (z *ZeropsClient) StopService(ctx context.Context, serviceID string) (*Process, error) {
	pathParam := path.ServiceStackId{Id: uuid.ServiceStackId(serviceID)}
	resp, err := z.handler.PutServiceStackStop(ctx, pathParam)
	if err != nil {
		return nil, mapWriteError(err, "service", "stop service "+serviceID, "service "+serviceID)
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapWriteError(err, "service", "stop service "+serviceID, "service "+serviceID)
	}
	proc := mapProcess(out)
	return &proc, nil
}

func (z *ZeropsClient) RestartService(ctx context.Context, serviceID string) (*Process, error) {
	pathParam := path.ServiceStackId{Id: uuid.ServiceStackId(serviceID)}
	resp, err := z.handler.PutServiceStackRestart(ctx, pathParam)
	if err != nil {
		return nil, mapWriteError(err, "service", "restart service "+serviceID, "service "+serviceID)
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapWriteError(err, "service", "restart service "+serviceID, "service "+serviceID)
	}
	proc := mapProcess(out)
	return &proc, nil
}

func (z *ZeropsClient) ReloadService(ctx context.Context, serviceID string) (*Process, error) {
	pathParam := path.ServiceStackId{Id: uuid.ServiceStackId(serviceID)}
	resp, err := z.handler.PutServiceStackReload(ctx, pathParam)
	if err != nil {
		return nil, mapWriteError(err, "service", "reload service "+serviceID, "service "+serviceID)
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapWriteError(err, "service", "reload service "+serviceID, "service "+serviceID)
	}
	proc := mapProcess(out)
	return &proc, nil
}

// ---------------------------------------------------------------------------
// Export
// ---------------------------------------------------------------------------

func (z *ZeropsClient) GetProjectExport(ctx context.Context, projectID string) (string, error) {
	pathParam := path.ProjectId{Id: uuid.ProjectId(projectID)}
	// reveal=false answers byte-for-byte what no reveal did (2026-12-19,
	// live); reveal=true is refused for a Mate's token.
	resp, err := z.handler.GetProjectExport(ctx, pathParam, query.GetProjectExport{Reveal: types.NewBool(false)})
	if err != nil {
		return "", mapSDKError(err, "project")
	}
	out, err := resp.Output()
	if err != nil {
		return "", mapSDKError(err, "project")
	}
	return out.Yaml.Native(), nil
}

func (z *ZeropsClient) GetServiceStackExport(ctx context.Context, serviceID string) (string, error) {
	pathParam := path.ServiceStackId{Id: uuid.ServiceStackId(serviceID)}
	resp, err := z.handler.GetServiceStackExport(ctx, pathParam, query.GetServiceStackExport{Reveal: types.NewBool(false)})
	if err != nil {
		return "", mapSDKError(err, "service")
	}
	out, err := resp.Output()
	if err != nil {
		return "", mapSDKError(err, "service")
	}
	return out.Yaml.Native(), nil
}

// ---------------------------------------------------------------------------
// Scaling
// ---------------------------------------------------------------------------

func (z *ZeropsClient) SetAutoscaling(ctx context.Context, serviceID string, params AutoscalingParams) (*Process, error) {
	pathParam := path.ServiceStackId{Id: uuid.ServiceStackId(serviceID)}

	autoscalingBody := buildAutoscalingBody(params)
	resp, err := z.handler.PutServiceStackAutoscaling(ctx, pathParam, autoscalingBody)
	if err != nil {
		return nil, mapWriteError(err, "service", "set autoscaling of service "+serviceID, "service "+serviceID)
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapWriteError(err, "service", "set autoscaling of service "+serviceID, "service "+serviceID)
	}
	if out.Process == nil {
		return nil, nil //nolint:nilnil // intentional: nil process means sync (no async process)
	}
	proc := mapProcess(*out.Process)
	return &proc, nil
}
