package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/zeropsio/zerops-go/apiError"
	"github.com/zeropsio/zerops-go/dto/input/path"
	"github.com/zeropsio/zerops-go/dto/input/query"
	"github.com/zeropsio/zerops-go/dto/output"
	"github.com/zeropsio/zerops-go/sdkBase"
	"github.com/zeropsio/zerops-go/types"
	"github.com/zeropsio/zerops-go/types/uuid"
)

// directListLimit is a generous page size for the direct (non-ES) list reads.
// The direct endpoints paginate via limit/offset; without an explicit limit
// the server default page size can truncate. A project rarely holds more than
// a few dozen services / live processes, so one page of 1000 covers it.
const directListLimit = 1000

// ListServicesDirect reads the project's service stacks via
// GET /project/{id}/service-stack (SDK GetProjectServiceStack), which shows a
// mutation as soon as Zerops made it; Zerops' service search trails it by
// seconds, and by tens of seconds after a build. Each item maps via
// mapFullServiceStack (the same mapper GetService by-id uses), so the shape
// matches GetService.
func (z *ZeropsClient) ListServicesDirect(ctx context.Context, projectID string) ([]ServiceStack, error) {
	pathParam := path.ProjectId{Id: uuid.ProjectId(projectID)}
	queryParam := query.ListProjectServiceStacks{
		Limit: types.NewIntNull(directListLimit),
	}

	resp, err := z.handler.GetProjectServiceStack(ctx, pathParam, queryParam)
	if err != nil {
		return nil, mapSDKError(err, "service")
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapSDKError(err, "service")
	}

	if int(out.Total) > len(out.List) {
		return nil, NewPlatformError(ErrNetworkError, fmt.Sprintf("list services of project %s: Zerops returned %d of %d", projectID, len(out.List), out.Total), "Read the service list again.")
	}
	services := make([]ServiceStack, 0, len(out.List))
	for _, s := range out.List {
		svc := mapFullServiceStack(s)
		if svc.ProjectID == projectID {
			services = append(services, svc)
		}
	}
	return services, nil
}

// directProcessErrorResponse decodes the platform's {"error": {...}}
// envelope on a non-2xx direct process-list read.
type directProcessErrorResponse struct {
	Error apiError.Error `json:"error"`
}

// GetProjectProcessesDirect reads all of a project's processes via
// GET /project/{id}/process. Returns ALL processes (live + terminal) mapped via
// mapProcess (each carries the embedded appVersion phase); the caller
// (ops.ProjectActivity) filters to live + sorts newest-first.
//
// Read through directGet, not the generated GetProjectProcess handler: the
// handler turns a gateway's non-JSON 5xx page into a bare error, where
// directGet keeps it the platform's side. Each process's `error` comes in
// the SDK's own output.Process and mapProcess folds it.
func (z *ZeropsClient) GetProjectProcessesDirect(ctx context.Context, projectID string) ([]Process, error) {
	raw, err := z.directGet(ctx, fmt.Sprintf("/api/rest/public/project/%s/process?limit=%d", projectID, directListLimit), "process")
	if err != nil {
		return nil, err
	}

	var out output.ProcessList
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, withCause(NewPlatformError(ErrAPIError,
			"project processes: malformed response",
			"Retry; if it persists the platform API changed — report it"), err)
	}

	if out.List == nil {
		return nil, fmt.Errorf("Zerops omitted the process list for project %s", projectID) //nolint:staticcheck // Zerops is a name.
	}
	processes := make([]Process, 0, len(out.List))
	for _, p := range out.List {
		processes = append(processes, mapProcess(p))
	}
	return processes, nil
}

// directGet reads one public-API path on the SDK's authorized transport and
// returns the raw body of a 2xx answer; a non-2xx answer maps to the
// platform's error for entity.
func (z *ZeropsClient) directGet(ctx context.Context, u, entity string) ([]byte, error) {
	sdkResp := sdkBase.Get(ctx, z.env, u)
	if sdkResp.Err != nil {
		return nil, mapSDKError(sdkResp.Err, entity)
	}
	status := sdkResp.HttpResponse.StatusCode
	raw := sdkResp.ResponseData.Bytes()
	if status >= http.StatusMultipleChoices {
		var apiErrResp directProcessErrorResponse
		if err := json.Unmarshal(raw, &apiErrResp); err != nil {
			pe := withCause(NewPlatformError(ErrAPIError,
				fmt.Sprintf("%s: malformed %d response", entity, status),
				"Retry; if it persists the platform API changed — report it"), err)
			// A gateway's page in front of the API: the platform's side.
			pe.serverSide = unnamedAnswer(status)
			return nil, pe
		}
		apiErrResp.Error.HttpStatusCode = status
		return nil, mapSDKError(apiErrResp.Error, entity)
	}
	return raw, nil
}
