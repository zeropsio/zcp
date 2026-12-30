package hq

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/held"
)

// ObservationRequest is the closed read surface shared with HQ's
// wire/observation.ts. No authority, arbitrary path or URL comes from the model.
type ObservationRequest struct {
	Action    string `json:"action,omitempty"    jsonschema:"environments (default), status, variables (keys only, never a value), deployments, processes, process, versions, version, logs, build_logs"`
	ProjectID string `json:"projectId,omitempty" jsonschema:"Target project ID from environments; required for platform reads; optional for deployments"`
	ServiceID string `json:"serviceId,omitempty" jsonschema:"Service ID from status; required for versions and logs"`
	ProcessID string `json:"processId,omitempty" jsonschema:"Exact process ID; required for process"`
	VersionID string `json:"versionId,omitempty" jsonschema:"Exact version ID; required for version and build_logs"`
	Limit     int    `json:"limit,omitempty"     jsonschema:"Maximum records: 1 to 100; default 100"`
	// Values asks HQ whether each name holds a value there and who fills it (package held).
	Values []held.Name `json:"values,omitempty" jsonschema:"variables only: 1 to 100 names to answer: held, left_empty, missing or not_known, and who fills each. Key, and the service hostname for a service's own"`
	From   *string     `json:"from,omitempty"   jsonschema:"Logs/build_logs only: native record ID or ISO timestamp; 1 to 256 printable ASCII characters"`
	Till   *string     `json:"till,omitempty"   jsonschema:"Logs/build_logs only: native record ID or ISO timestamp; 1 to 256 printable ASCII characters"`
}

const (
	observeActionEnvironments = "environments"
	observeActionStatus       = "status"
	observeActionVariables    = "variables"
	observeActionDeployments  = "deployments"
	observeActionProcesses    = "processes"
	observeActionProcess      = "process"
	observeActionVersions     = "versions"
	observeActionVersion      = "version"
	observeActionLogs         = "logs"
	observeActionBuildLogs    = "build_logs"
)

// Normalize validates once for both the tool and direct Go callers. HQ still
// validates ownership and current native permissions on every HTTP request.
func (in ObservationRequest) Normalize() (ObservationRequest, error) {
	if in.Action == "" {
		in.Action = observeActionEnvironments
	}
	switch in.Action {
	case observeActionEnvironments, observeActionStatus, observeActionVariables, observeActionDeployments, observeActionProcesses, observeActionProcess, observeActionVersions, observeActionVersion, observeActionLogs, observeActionBuildLogs:
	default:
		return in, errors.New("unknown observation action")
	}
	id := regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	for _, field := range []struct {
		name, value string
		required    bool
	}{
		{"projectId", in.ProjectID, in.Action != observeActionEnvironments && in.Action != observeActionDeployments},
		{"serviceId", in.ServiceID, in.Action == observeActionVersions || in.Action == observeActionLogs},
		{"processId", in.ProcessID, in.Action == observeActionProcess},
		{"versionId", in.VersionID, in.Action == observeActionVersion || in.Action == observeActionBuildLogs},
	} {
		if field.required && field.value == "" || field.value != "" && !id.MatchString(field.value) {
			return in, fmt.Errorf("a valid %s is required for this observation", field.name)
		}
	}
	if in.Limit == 0 {
		in.Limit = 100
	}
	if in.Limit < 1 || in.Limit > 100 {
		return in, errors.New("observation limit must be 1 to 100")
	}
	if len(in.Values) > 0 && in.Action != observeActionVariables {
		return in, errors.New("observation values is only supported for variables")
	}
	if len(in.Values) > ObserveValuesLimit {
		return in, fmt.Errorf("observation values must be at most %d names", ObserveValuesLimit)
	}
	for _, field := range []struct {
		name  string
		value *string
	}{
		{"from", in.From},
		{"till", in.Till},
	} {
		if field.value == nil {
			continue
		}
		if in.Action != observeActionLogs && in.Action != observeActionBuildLogs {
			return in, fmt.Errorf("observation %s is only supported for logs and build_logs", field.name)
		}
		if len(*field.value) < 1 || len(*field.value) > 256 || strings.IndexFunc(*field.value, func(r rune) bool { return r < ' ' || r > '~' }) != -1 {
			return in, fmt.Errorf("observation %s must be 1 to 256 printable ASCII characters", field.name)
		}
	}
	return in, nil
}

// ObserveValuesLimit is the most names one variables observation answers.
const ObserveValuesLimit = 100

// observeValuesBytes is the most of them by their JSON: HQ refuses a body
// over 8 KiB (zeropsio/mate-hq:internal/observe), whose other members are
// under 1 KiB.
const observeValuesBytes = 7 << 10

// ObserveValuesParts splits names, in their order, into what one variables
// observation takes each.
func ObserveValuesParts(names []held.Name) [][]held.Name {
	var parts [][]held.Name
	from, size := 0, 0
	for i, name := range names {
		raw, _ := json.Marshal(name) //nolint:errchkjson // two strings always marshal
		if i > from && (i-from == ObserveValuesLimit || size+len(raw)+1 > observeValuesBytes) {
			parts, from, size = append(parts, names[from:i]), i, 0
		}
		size += len(raw) + 1
	}
	if from < len(names) {
		parts = append(parts, names[from:])
	}
	return parts
}

// The reasons of an observation refusal that a person fixes, never the agent.
const (
	// ReasonNoTargetAccess: the person the Mate reads as has no access to the target.
	ReasonNoTargetAccess = "no_target_access"
	// ReasonNoCredential: HQ holds no deploy token for the target environment.
	ReasonNoCredential = "no_credential"
	// ReasonUnauthorized: Zerops refused the credential HQ read the target with.
	ReasonUnauthorized = "unauthorized"
)

// ObservationClient presents the narrow Observe authority and its current
// native parent proof. HQ checks their source/app/org binding on every read.
type ObservationClient struct {
	doer   Doer
	origin string
	key    string
}

func OpenObservation(doer Doer, id Identity) (ObservationClient, error) {
	if err := id.check(); err != nil {
		return ObservationClient{}, fmt.Errorf("open HQ observation: %w", err)
	}
	origin, err := url.Parse(id.Origin)
	if err != nil || origin.Host == "" || origin.User != nil || origin.RawQuery != "" || origin.Fragment != "" || origin.Path != "" && origin.Path != "/" || origin.Scheme != "https" && origin.Scheme != "http" {
		return ObservationClient{}, fmt.Errorf("open HQ observation: %w", ErrNoIdentity)
	}
	if doer == nil {
		return ObservationClient{}, errors.New("open HQ observation: no HTTP client")
	}
	// As with OpenProject, a custom Doer owns its redirect policy. A shared
	// client's Timeout is its other callers' bound: ObserveBound is the
	// observation's only one.
	if client, ok := doer.(*http.Client); ok {
		isolated := *client
		isolated.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		isolated.Timeout = 0
		doer = &isolated
	}
	return ObservationClient{doer: doer, origin: strings.TrimRight(id.Origin, "/"), key: id.Key}, nil
}

// ObserveOutputLimit bounds HQ facts and the tool's final text, including own metadata.
const ObserveOutputLimit = 512 * 1024

// ObserveBound is how long one observation waits for HQ, which reads the
// target's platform before it answers.
const ObserveBound = 45 * time.Second

// Observe makes one bounded request, rereading the profile's child credential
// immediately before it. Both proofs are required; no retry, cache or /self call.
func (c ObservationClient) Observe(ctx context.Context, in ObservationRequest) (json.RawMessage, error) {
	in, err := in.Normalize()
	if err != nil {
		return nil, fmt.Errorf("HQ observation input: %w", err)
	}
	credential, err := ReadObserveCredential(ObserveCredentialPath())
	if err != nil {
		return nil, fmt.Errorf("HQ observation: %w", err)
	}
	return c.sendObservation(ctx, in, credential)
}

func (c ObservationClient) sendObservation(ctx context.Context, in ObservationRequest, credential string) (json.RawMessage, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, errors.New("HQ observation: request could not be encoded")
	}
	// WithClientTrace runs this hook before existing hooks. Mask their trace
	// values in place after net/http has written the headers; the wire values
	// and the caller's hooks remain unchanged.
	if trace := httptrace.ContextClientTrace(ctx); trace != nil && trace.WroteHeaderField != nil {
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaderField: func(key string, values []string) {
			if strings.EqualFold(key, "Authorization") || strings.EqualFold(key, "X-Api-Key") {
				for i := range values {
					values[i] = "[redacted]"
				}
			}
		}})
	}
	ctx, cancel := context.WithTimeout(ctx, ObserveBound)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.origin+"/api/mate/observe", bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("HQ observation: request could not be created")
	}
	setWire(req)
	req.Header.Set("Authorization", "Observe "+credential)
	req.Header.Set("X-Api-Key", c.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.doer.Do(req)
	if err != nil {
		// A custom transport error can echo headers; never render its raw error.
		return nil, &UnavailableError{Err: errors.New("HQ observation request did not complete")}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, ObserveOutputLimit+1))
	if err != nil {
		return nil, &UnavailableError{Err: errors.New("HQ observation response could not be read")}
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("HQ refused observe authorization: %w", ErrObserveCredentialRefused)
	}
	if resp.StatusCode != http.StatusOK {
		// Only fixed machine codes survive: exactly those HQ's POST
		// /api/mate/observe answers (zeropsio/mate-hq:spec/protocol.md, its
		// standing and Zerops reads through the door's refusals, its own
		// body and failure answers); any other folds to observation_refused.
		// Arbitrary upstream reason strings may contain credentials. They are
		// not an observation projection.
		var refusal struct {
			Code   string `json:"code"`
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(raw, &refusal)
		code := "observation_refused"
		switch refusal.Code {
		case "observation_refused", "too_many_requests", "observation_unavailable", "observation_output_too_large", "too_large", "invalid",
			"zerops_refused", "zerops_unexpected_answer", "zerops_unanswered", "zerops_unavailable", "unavailable":
			code = refusal.Code
		}
		reason := ""
		switch refusal.Reason {
		case "forbidden", ReasonNoTargetAccess, ReasonUnauthorized, "not_found", "invalid", ReasonNoCredential:
			reason = refusal.Reason
		}
		// A 503 no_credential is no outage: HQ holds no deploy token for the
		// environment until a person keys it, so it is HQ's refusal.
		if (resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusTooManyRequests) && reason != ReasonNoCredential {
			return nil, &UnavailableError{Code: code, Reason: reason}
		}
		return nil, &RefusedError{Status: resp.StatusCode, Code: code, Reason: reason}
	}
	if len(raw) > ObserveOutputLimit {
		return nil, errors.New("HQ observation: response exceeds bounds")
	}
	if err := validateObservation(raw, in); err != nil {
		return nil, fmt.Errorf("HQ observation: %w", err)
	}
	return json.RawMessage(raw), nil
}

// HQ owns the bounded fact DTOs. zcp validates the outer envelope and
// action payload and retains its JSON, fields it does not know included.
func validateObservation(raw []byte, in ObservationRequest) error {
	var out struct {
		Action    string          `json:"action"`
		AppID     string          `json:"appId"`
		ProjectID json.RawMessage `json:"projectId"`
		Coverage  *struct {
			Source     string `json:"source"`
			ObservedAt string `json:"observedAt"`
			Freshness  string `json:"freshness"`
			Scope      string `json:"scope"`
			Truncated  *bool  `json:"truncated"`
			// HQ owns native pagination coverage; retain its values without inference.
			LogWindow json.RawMessage `json:"logWindow"`
		} `json:"coverage"`
		Environments json.RawMessage `json:"environments"`
		SiblingMates json.RawMessage `json:"siblingMates"`
		Services     json.RawMessage `json:"services"`
		Variables    json.RawMessage `json:"variables"`
		Values       json.RawMessage `json:"values"`
		Deployments  json.RawMessage `json:"deployments"`
		Pushes       json.RawMessage `json:"pushes"`
		Processes    json.RawMessage `json:"processes"`
		Versions     json.RawMessage `json:"versions"`
		Entries      json.RawMessage `json:"entries"`
	}
	invalid := errors.New("invalid observe response envelope")
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&out); err != nil {
		return invalid
	}
	if decoder.Decode(new(any)) != io.EOF || out.Action != in.Action || out.AppID == "" || len(out.ProjectID) == 0 || out.Coverage == nil {
		return invalid
	}
	coverage := out.Coverage
	if coverage.Source != "hq" && coverage.Source != "zerops" && coverage.Source != "zerops_logger" || coverage.Freshness != "fresh" || coverage.Scope == "" || coverage.Truncated == nil {
		return invalid
	}
	if _, err := time.Parse(time.RFC3339Nano, coverage.ObservedAt); err != nil {
		return invalid
	}
	var project *string
	if err := json.Unmarshal(out.ProjectID, &project); err != nil || in.ProjectID != "" && (project == nil || *project != in.ProjectID) {
		return invalid
	}
	var payload json.RawMessage
	switch in.Action {
	case observeActionEnvironments:
		payload = out.Environments
	case observeActionStatus:
		payload = out.Services
	case observeActionVariables:
		payload = out.Variables
	case observeActionDeployments:
		payload = out.Deployments
	case observeActionProcesses, observeActionProcess:
		payload = out.Processes
	case observeActionVersions, observeActionVersion:
		payload = out.Versions
	case observeActionLogs, observeActionBuildLogs:
		payload = out.Entries
	}
	if len(payload) == 0 {
		return invalid
	}
	for _, array := range []json.RawMessage{out.Environments, out.SiblingMates, out.Services, out.Variables, out.Values, out.Deployments, out.Pushes, out.Processes, out.Versions, out.Entries} {
		if len(array) == 0 {
			continue
		}
		var records []json.RawMessage
		if json.Unmarshal(array, &records) != nil || records == nil || len(records) > 100 {
			return invalid
		}
	}
	return nil
}
