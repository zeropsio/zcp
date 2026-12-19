package platform

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"

	"github.com/zeropsio/zerops-go/dto/input/body"
	"github.com/zeropsio/zerops-go/dto/input/path"
	"github.com/zeropsio/zerops-go/dto/input/query"
	"github.com/zeropsio/zerops-go/dto/output"
	"github.com/zeropsio/zerops-go/types"
	"github.com/zeropsio/zerops-go/types/uuid"
)

// ActiveServiceTypeVersions returns only service-stack versions the platform
// currently marks ACTIVE. The public JSON schema is a broader syntax contract
// and may retain disabled concrete versions, so runtime catalog consumers fold
// this read-only availability set over the schema before recommending types.
func (z *ZeropsClient) ActiveServiceTypeVersions(ctx context.Context) ([]string, error) {
	filter := body.EsFilter{
		Search: body.EsFilterSearch{},
		Sort:   body.EsFilterSort{},
		Limit:  types.NewIntNull(500),
	}

	resp, err := z.handler.PostServiceStackTypeSearch(ctx, filter)
	if err != nil {
		return nil, mapSDKError(err, "service-stack-type")
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapSDKError(err, "service-stack-type")
	}

	var versions []string
	for _, item := range out.Items {
		for _, version := range item.ServiceStackTypeVersionList {
			if version.Status.String() != "ACTIVE" {
				continue
			}
			if name := strings.TrimSpace(version.Name.String()); name != "" {
				versions = append(versions, name)
			}
		}
	}
	return versions, nil
}

// ---------------------------------------------------------------------------
// Import / Delete
// ---------------------------------------------------------------------------

func (z *ZeropsClient) ImportServices(ctx context.Context, projectID, yamlContent string) (*ImportResult, error) {
	pathParam := path.ProjectId{Id: uuid.ProjectId(projectID)}
	importBody := body.ServiceStackImport{
		Yaml: types.Text(yamlContent),
	}
	resp, err := z.importing.PostProjectServiceStackImport(ctx, pathParam, importBody)
	if err != nil {
		return nil, mapWriteError(err, "service", "import services into project "+projectID, "project "+projectID)
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapWriteError(err, "service", "import services into project "+projectID, "project "+projectID)
	}

	result := &ImportResult{
		ProjectID:   out.ProjectId.TypedString().String(),
		ProjectName: out.ProjectName.String(),
	}
	for _, stack := range out.ServiceStacks {
		imported := ImportedServiceStack{
			ID:   stack.Id.TypedString().String(),
			Name: stack.Name.String(),
		}
		if stack.Error != nil {
			imported.Error = &APIError{
				Code:    stack.Error.Code.String(),
				Message: stack.Error.Message.String(),
				Meta:    decodeAPIMetaJSON(stack.Error.Meta.Native()),
			}
		}
		for _, proc := range stack.Processes {
			imported.Processes = append(imported.Processes, mapProcess(proc))
		}
		result.ServiceStacks = append(result.ServiceStacks, imported)
	}
	return result, nil
}

func (z *ZeropsClient) DeleteService(ctx context.Context, serviceID string) (*Process, error) {
	pathParam := path.ServiceStackId{Id: uuid.ServiceStackId(serviceID)}
	resp, err := z.handler.DeleteServiceStack(ctx, pathParam)
	if err != nil {
		return nil, mapWriteError(err, "service", "delete service "+serviceID, "service "+serviceID)
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapWriteError(err, "service", "delete service "+serviceID, "service "+serviceID)
	}
	proc := mapProcess(out)
	return &proc, nil
}

// ---------------------------------------------------------------------------
// Process
// ---------------------------------------------------------------------------

// GetProcess reads one process by id — the read every process poll ends on.
// Hand-rolled on the SDK's authorized transport for the same reason as
// GetProjectProcessesDirect: the typed decode drops the DTO's `error`
// subfield, which is where a failed import's reason lives when PublicMeta
// carries none, so the model reading zerops_import's results was told FAILED
// and nothing else.
func (z *ZeropsClient) GetProcess(ctx context.Context, processID string) (*Process, error) {
	raw, err := z.directGet(ctx, "/api/rest/public/process/"+url.PathEscape(processID), "process")
	if err != nil {
		return nil, err
	}
	var out output.Process
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, withCause(NewPlatformError(ErrAPIError,
			"process: malformed response",
			"Retry; if it persists the platform API changed — report it"), err)
	}
	var rawErr struct {
		Error *processErrorCode `json:"error"`
	}
	_ = json.Unmarshal(raw, &rawErr) // best-effort, as in GetProjectProcessesDirect
	proc := mapProcess(out)
	foldProcessError(&proc, rawErr.Error)
	return &proc, nil
}

func (z *ZeropsClient) CancelProcess(ctx context.Context, processID string) (*Process, error) {
	pathParam := path.ProcessId{Id: uuid.ProcessId(processID)}
	resp, err := z.handler.PutProcessCancel(ctx, pathParam)
	if err != nil {
		return nil, mapWriteError(err, "process", "cancel process "+processID, "process "+processID)
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapWriteError(err, "process", "cancel process "+processID, "process "+processID)
	}
	proc := mapProcess(out)
	return &proc, nil
}

// ---------------------------------------------------------------------------
// Subdomain
// ---------------------------------------------------------------------------

func (z *ZeropsClient) EnableSubdomainAccess(ctx context.Context, serviceID string) (*Process, error) {
	pathParam := path.ServiceStackId{Id: uuid.ServiceStackId(serviceID)}
	resp, err := z.handler.PutServiceStackEnableSubdomainAccess(ctx, pathParam)
	if err != nil {
		return nil, mapWriteError(err, "service", "enable the subdomain of service "+serviceID, "service "+serviceID)
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapWriteError(err, "service", "enable the subdomain of service "+serviceID, "service "+serviceID)
	}
	proc := mapProcess(out)
	return &proc, nil
}

func (z *ZeropsClient) DisableSubdomainAccess(ctx context.Context, serviceID string) (*Process, error) {
	pathParam := path.ServiceStackId{Id: uuid.ServiceStackId(serviceID)}
	resp, err := z.handler.PutServiceStackDisableSubdomainAccess(ctx, pathParam)
	if err != nil {
		return nil, mapWriteError(err, "service", "disable the subdomain of service "+serviceID, "service "+serviceID)
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapWriteError(err, "service", "disable the subdomain of service "+serviceID, "service "+serviceID)
	}
	proc := mapProcess(out)
	return &proc, nil
}

// ---------------------------------------------------------------------------
// Logs
// ---------------------------------------------------------------------------

func (z *ZeropsClient) GetProjectLog(ctx context.Context, projectID string) (*LogAccess, error) {
	pathParam := path.ProjectId{Id: uuid.ProjectId(projectID)}
	queryParam := query.GetProjectLog{}

	resp, err := z.handler.GetProjectLog(ctx, pathParam, queryParam)
	if err != nil {
		return nil, mapSDKError(err, "project")
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapSDKError(err, "project")
	}

	urlStr := out.Url.String()
	urlStr = strings.TrimPrefix(urlStr, "GET ")
	if !strings.HasPrefix(urlStr, "http://") && !strings.HasPrefix(urlStr, "https://") {
		urlStr = "https://" + urlStr
	}

	return &LogAccess{URL: urlStr}, nil
}

// ---------------------------------------------------------------------------
// Activity search
// ---------------------------------------------------------------------------

func (z *ZeropsClient) SearchProcesses(ctx context.Context, projectID string, limit int) ([]ProcessEvent, error) {
	clientID, err := z.OrgID(ctx)
	if err != nil {
		return nil, err
	}

	// Scope the search to the target project server-side. Without the
	// projectId term the clientId-only filter spans every project the token
	// can see, and the server-side Limit then bounds the most-recent rows
	// across the whole account — so a busy sibling project can evict the
	// target's rows before the client-side filter below ever runs. The
	// remaining client-side filter is kept as a defensive assert.
	filter := body.EsFilter{
		Search: body.EsFilterSearch{
			body.EsSearchItem{
				Name:     types.NewString("clientId"),
				Operator: types.NewString("eq"),
				Value:    types.NewString(clientID),
			},
			body.EsSearchItem{
				Name:     types.NewString("projectId"),
				Operator: types.NewString("eq"),
				Value:    types.NewString(projectID),
			},
		},
		Sort: body.EsFilterSort{
			body.EsSortItem{
				Name:      types.NewString("created"),
				Ascending: types.NewBoolNull(false),
			},
		},
		Limit: types.NewIntNull(limit),
	}

	resp, err := z.handler.PostProcessSearch(ctx, filter)
	if err != nil {
		return nil, mapSDKError(err, "process")
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapSDKError(err, "process")
	}

	events := make([]ProcessEvent, 0, len(out.Items))
	for _, p := range out.Items {
		pid := p.ProjectId.TypedString().String()
		if pid != projectID {
			continue
		}
		events = append(events, mapEsProcessEvent(p))
	}
	return events, nil
}

func (z *ZeropsClient) SearchAppVersions(ctx context.Context, projectID string, limit int) ([]AppVersionEvent, error) {
	clientID, err := z.OrgID(ctx)
	if err != nil {
		return nil, err
	}

	// Project-scoped server-side (see SearchProcesses): the projectId term
	// keeps the Limit window inside the target project instead of the whole
	// account. The client-side filter below stays as a defensive assert.
	filter := body.EsFilter{
		Search: body.EsFilterSearch{
			body.EsSearchItem{
				Name:     types.NewString("clientId"),
				Operator: types.NewString("eq"),
				Value:    types.NewString(clientID),
			},
			body.EsSearchItem{
				Name:     types.NewString("projectId"),
				Operator: types.NewString("eq"),
				Value:    types.NewString(projectID),
			},
		},
		Sort: body.EsFilterSort{
			body.EsSortItem{
				Name:      types.NewString("created"),
				Ascending: types.NewBoolNull(false),
			},
		},
		Limit: types.NewIntNull(limit),
	}

	resp, err := z.handler.PostAppVersionSearch(ctx, filter)
	if err != nil {
		return nil, mapSDKError(err, "service")
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapSDKError(err, "service")
	}

	events := make([]AppVersionEvent, 0, len(out.Items))
	for _, av := range out.Items {
		pid := av.ProjectId.TypedString().String()
		if pid != projectID {
			continue
		}
		events = append(events, mapEsAppVersionEvent(av))
	}
	return events, nil
}
