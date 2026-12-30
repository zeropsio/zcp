package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/zeropsio/zerops-go/apiError"
	"github.com/zeropsio/zerops-go/dto/input/body"
	"github.com/zeropsio/zerops-go/dto/input/path"
	"github.com/zeropsio/zerops-go/dto/output"
	"github.com/zeropsio/zerops-go/sdkBase"
	"github.com/zeropsio/zerops-go/types"
	"github.com/zeropsio/zerops-go/types/uuid"
)

// ---------------------------------------------------------------------------
// Service environment
// ---------------------------------------------------------------------------

func (z *ZeropsClient) GetServiceEnv(ctx context.Context, serviceID string) ([]ServiceEnvVar, error) {
	pathParam := path.ServiceStackId{Id: uuid.ServiceStackId(serviceID)}
	resp, err := z.handler.GetServiceStackEnv(ctx, pathParam)
	if err != nil {
		return nil, mapSDKError(err, "service")
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapSDKError(err, "service")
	}

	envs := make([]ServiceEnvVar, 0, len(out.Items))
	for _, e := range out.Items {
		envs = append(envs, ServiceEnvVar{
			ID:         e.Id.TypedString().String(),
			Key:        e.Key.String(),
			Content:    string(e.Content),
			Type:       ServiceEnvType(e.Type),
			Sensitive:  bool(e.Sensitive),
			LastUpdate: e.LastUpdate.Native(),
		})
	}
	return envs, nil
}

// userDataPostBody is the hand-rolled POST /service-stack/{id}/user-data
// wire body. zerops-go v1.0.31's body.UserDataPost has Sensitive too, but its
// handler surfaces a refusal unscrubbed, and a refusal can echo the secret;
// so CreateServiceEnvVar keeps this hand-rolled body (sensitive required by
// the platform's 2026-08 model on every write) and scrubs, sending it directly on the SDK's own authorized transport (sdkBase.Post)
// instead of going through the SDK's generated per-endpoint handler. No
// omitempty on Sensitive: false must land on the wire, never be silently
// dropped.
type userDataPostBody struct {
	Key       string `json:"key"`
	Content   string `json:"content"`
	Sensitive bool   `json:"sensitive"`
}

// userDataErrorResponse decodes the platform's {"error": {...}} envelope on
// a non-2xx service userData write. Hand-decoded (mirrors
// zerops_delegation.go's ListOwnTokenDelegations) so a malformed/absent
// error body maps to a generic PlatformError WITHOUT ever surfacing the raw
// response bytes — a submitted credential could be echoed back verbatim by
// a broken/proxied error response.
type userDataErrorResponse struct {
	Error apiError.Error `json:"error"`
}

func (z *ZeropsClient) CreateServiceEnvVar(ctx context.Context, serviceID, key, content string, sensitive bool) (*Process, error) {
	u := "/api/rest/public/service-stack/" + serviceID + "/user-data"
	reqBody := userDataPostBody{Key: key, Content: content, Sensitive: sensitive}
	sdkResp := sdkBase.Post(ctx, z.env, u, reqBody)
	if sdkResp.Err != nil {
		return nil, fmt.Errorf("create service env var %q: %w", key, mapWriteError(sdkResp.Err, "service", "create variable "+key+" in service "+serviceID, "service "+serviceID))
	}

	status := sdkResp.HttpResponse.StatusCode
	decoder := json.NewDecoder(sdkResp.ResponseData)
	if status < http.StatusMultipleChoices {
		var out output.Process
		if err := decoder.Decode(&out); err != nil {
			return nil, withCause(NewPlatformError(ErrAPIError,
				fmt.Sprintf("service env write: malformed %d response", status),
				"Retry; if it persists the platform API changed — report it"), err)
		}
		proc := mapProcess(out)
		return &proc, nil
	}

	var apiErrResp userDataErrorResponse
	if err := decoder.Decode(&apiErrResp); err != nil {
		return nil, withCause(NewPlatformError(ErrAPIError,
			fmt.Sprintf("service env write: malformed %d response", status),
			"Retry; if it persists the platform API changed — report it"), err)
	}
	apiErrResp.Error.HttpStatusCode = status
	if sensitive {
		scrubAPIError(&apiErrResp.Error, content)
	}
	return nil, fmt.Errorf("create service env var %q: %w", key, mapWriteError(apiErrResp.Error, "service", "create variable "+key+" in service "+serviceID, "service "+serviceID))
}

// scrubRefusal removes content from the refusal the SDK answered to a write of
// it as a secret. An answer that is no JSON keeps its status line alone, since
// its body cannot be searched field by field.
func scrubRefusal(err error, sensitive bool, content string) error {
	if !sensitive {
		return err
	}
	var refused apiError.Error
	if errors.As(err, &refused) {
		scrubAPIError(&refused, content)
		return refused
	}
	if text := err.Error(); leadingStatus(text) != 0 {
		status, _, _ := strings.Cut(text, ": ")
		return errors.New(status)
	}
	return err
}

// scrubAPIError removes secret from what a well-formed refusal echoed back —
// its code, its message and every string of its meta, map keys included — as
// the Swarm and Box clients scrub theirs (SwarmClient.scrub, scrubBoxError).
// A value sent as a secret is one no caller may see again: zcp's own writes
// (the Mate's HQ credential, a dev's secrets copied to a pool) send values no
// agent ever saw, and the refusal's words reach errors, logs and tool results.
// A server echoing the JSON body it was sent carries the value as JSON
// encoded it, so every form secretForms names is removed (review R4-11); a
// truncated or partial echo is not recognized.
func scrubAPIError(e *apiError.Error, secret string) {
	forms := secretForms(secret)
	if len(forms) == 0 {
		return
	}
	e.ErrorCode = redactForms(e.ErrorCode, forms)
	e.Message = redactForms(e.Message, forms)
	e.Meta = scrubDecodedJSON(e.Meta, forms)
}

// secretForms are the forms secret takes in an echo: as JSON encodes it —
// Go's HTML-safe escaping (`<` as \u003c, the body zcp sends) and plain
// escaping — then as it is, longest first, each once; none for "".
func secretForms(secret string) []string {
	if secret == "" {
		return nil
	}
	forms := []string{secret}
	if raw, err := json.Marshal(secret); err == nil {
		forms = append(forms, string(raw[1:len(raw)-1]))
	}
	var plain bytes.Buffer
	enc := json.NewEncoder(&plain)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(secret); err == nil {
		if raw := bytes.TrimSpace(plain.Bytes()); len(raw) >= 2 {
			forms = append(forms, string(raw[1:len(raw)-1]))
		}
	}
	slices.SortStableFunc(forms, func(a, b string) int { return len(b) - len(a) })
	return slices.Compact(forms)
}

// redactForms is text with every one of forms removed (redactToken).
func redactForms(text string, forms []string) string {
	for _, form := range forms {
		text = redactToken(text, form)
	}
	return text
}

// scrubDecodedJSON is v — a decoded JSON value — with every one of forms
// removed from every string in it.
func scrubDecodedJSON(v any, forms []string) any {
	switch t := v.(type) {
	case string:
		return redactForms(t, forms)
	case []any:
		for i := range t {
			t[i] = scrubDecodedJSON(t[i], forms)
		}
		return t
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[redactForms(k, forms)] = scrubDecodedJSON(x, forms)
		}
		return out
	}
	return v
}

// UpdateServiceEnvVar sends the flag always: a PUT without it stores the value
// plain (docs/spec-zerops-env-lifecycle.md §1).
func (z *ZeropsClient) UpdateServiceEnvVar(ctx context.Context, userDataID, key, content string, sensitive bool) (*Process, error) {
	resp, err := z.handler.PutUserData(ctx, path.UserDataId{Id: uuid.UserDataId(userDataID)}, body.UserDataPut{
		Key:       types.NewString(key),
		Content:   types.NewText(content),
		Sensitive: types.NewBool(sensitive),
	})
	if err != nil {
		return nil, mapWriteError(scrubRefusal(err, sensitive, content), "service", "update variable "+key, "the variables of its service")
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapWriteError(scrubRefusal(err, sensitive, content), "service", "update variable "+key, "the variables of its service")
	}
	proc := mapProcess(out)
	return &proc, nil
}

func (z *ZeropsClient) DeleteUserData(ctx context.Context, userDataID string) (*Process, error) {
	pathParam := path.UserDataId{Id: uuid.UserDataId(userDataID)}
	resp, err := z.handler.DeleteUserData(ctx, pathParam)
	if err != nil {
		return nil, mapWriteError(err, "service", "delete variable "+userDataID, "the variables of its service")
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapWriteError(err, "service", "delete variable "+userDataID, "the variables of its service")
	}
	proc := mapProcess(out)
	return &proc, nil
}

// ---------------------------------------------------------------------------
// Project environment
// ---------------------------------------------------------------------------

// GetProjectEnv reads the project's own variables (GET /project/{id}/env),
// which show a write as soon as Zerops made it.
func (z *ZeropsClient) GetProjectEnv(ctx context.Context, projectID string) ([]ProjectEnvVar, error) {
	resp, err := z.handler.GetProjectEnvList(ctx, path.ProjectId{Id: uuid.ProjectId(projectID)})
	if err != nil {
		return nil, mapSDKError(err, "project")
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapSDKError(err, "project")
	}

	envs := make([]ProjectEnvVar, 0, len(out.Items))
	for _, e := range out.Items {
		envs = append(envs, ProjectEnvVar{
			ID:         e.Id.TypedString().String(),
			Key:        e.Key.String(),
			Content:    string(e.Content),
			Type:       ProjectEnvType(e.Type),
			Sensitive:  bool(e.Sensitive),
			Editable:   bool(e.Editable),
			LastUpdate: e.LastUpdate.Native(),
		})
	}
	return envs, nil
}

func (z *ZeropsClient) CreateProjectEnv(ctx context.Context, projectID, key, content string, sensitive bool) (*Process, error) {
	pathParam := path.ProjectId{Id: uuid.ProjectId(projectID)}
	envBody := body.ProjectEnvPost{
		Key:       types.NewString(key),
		Content:   types.NewText(content),
		Sensitive: types.NewBool(sensitive),
	}
	resp, err := z.handler.PostProjectEnv(ctx, pathParam, envBody)
	if err != nil {
		return nil, mapWriteError(scrubRefusal(err, sensitive, content), "project", "create project variable "+key+" in project "+projectID, "project "+projectID)
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapWriteError(scrubRefusal(err, sensitive, content), "project", "create project variable "+key+" in project "+projectID, "project "+projectID)
	}
	proc := mapProcess(out)
	return &proc, nil
}

func (z *ZeropsClient) DeleteProjectEnv(ctx context.Context, envID string) (*Process, error) {
	pathParam := path.ProjectEnvId{Id: uuid.EnvId(envID)}
	resp, err := z.handler.DeleteProjectEnv(ctx, pathParam)
	if err != nil {
		return nil, mapWriteError(err, "project", "delete project variable "+envID, "the project variables")
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapWriteError(err, "project", "delete project variable "+envID, "the project variables")
	}
	proc := mapProcess(out)
	return &proc, nil
}

func (z *ZeropsClient) UpdateProjectEnv(ctx context.Context, envID, key, content string, sensitive bool) (*Process, error) {
	pathParam := path.ProjectEnvId{Id: uuid.EnvId(envID)}
	envBody := body.ProjectEnvPut{
		Key:       types.NewString(key),
		Content:   types.NewText(content),
		Sensitive: types.NewBool(sensitive),
	}
	resp, err := z.handler.PutProjectEnv(ctx, pathParam, envBody)
	if err != nil {
		return nil, mapWriteError(scrubRefusal(err, sensitive, content), "project", "update project variable "+key, "the project variables")
	}
	out, err := resp.Output()
	if err != nil {
		return nil, mapWriteError(scrubRefusal(err, sensitive, content), "project", "update project variable "+key, "the project variables")
	}
	proc := mapProcess(out)
	return &proc, nil
}
