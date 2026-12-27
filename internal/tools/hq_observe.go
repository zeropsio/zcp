package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// The observations zcp reads itself as well as relaying them.
const (
	observeEnvironments = "environments"
	observeStatus       = "status"
	observeVariables    = "variables"
	// hqObserveDeployments reads without a projectId too.
	hqObserveDeployments = "deployments"
)

// ObserveInput is HQ's fixed read contract; credentials never enter model input.
type ObserveInput = hq.ObservationRequest

// RegisterObserve needs no SSH. HQ authorizes each request with the profile
// child, current native parent proof and current target permissions.
func RegisterObserve(srv *mcp.Server, httpClient hq.Doer, projectID, stateDir string, rt runtime.Info) {
	// Availability is not authorization. Keep the container flag surface, and
	// allow a standalone profile with an explicitly configured HQ and source.
	if !rt.InContainer || !rt.MateEnabled {
		id := hqIdentity(rt)
		if rt.InContainer || id.Origin == "" || id.ProjectID == "" {
			return
		}
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "zerops_observe",
		Description: "Read stage/production status, processes, versions and complete native logs through HQ with automatic ZCP profile authorization and current target permissions. For failed builds, follow process.versionId to build_logs for build/preparation; active runtime is separate. Log from/till accept record IDs or ISO timestamps. environments includes known changes; absent/changesAsLastRead means unknown, so refresh before merge advice. Errors distinguish input, unavailability and refusal.",
		Annotations: &mcp.ToolAnnotations{Title: "Observe stage and production", ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: boolPtr(false)},
		InputSchema: observeInputSchema(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ObserveInput) (*mcp.CallToolResult, any, error) {
		const again = "; fix it and call zerops_observe again."
		failure := func(code, message string) *mcp.CallToolResult {
			return convertError(platform.NewPlatformError(code, message+again, ""))
		}
		// No projectId where one is needed: the application's only stage or
		// production, else a refusal naming each. Other input is checked first.
		if probe := in; in.ProjectID == "" {
			probe.ProjectID = "P"
			if checked, err := probe.Normalize(); err == nil && checked.Action != observeEnvironments && checked.Action != hqObserveDeployments {
				envs, err := (observedApp{doer: httpClient, projectID: projectID, rt: rt}).Environments(ctx)
				if err != nil {
					return readFailure(err, again), nil, nil
				}
				env, err := ops.OnlyAppEnvironment(envs, checked.Action)
				if err != nil {
					return convertError(err), nil, nil
				}
				in.ProjectID = env.ProjectID
			}
		}
		in, err := in.Normalize()
		if err != nil {
			message := err.Error()
			return failure(platform.ErrInvalidParameter, strings.ToUpper(message[:1])+message[1:]), nil, nil
		}
		id := hqIdentity(rt)
		if id.ProjectID != projectID {
			return failure(platform.ErrPrerequisiteMissing, "Configured HQ source belongs to another project"), nil, nil
		}
		client, err := hq.OpenObservation(httpClient, id)
		if err != nil {
			return failure(platform.ErrPrerequisiteMissing, fmt.Sprintf("HQ could not be addressed: %v", err)), nil, nil
		}

		ctx, cancel := context.WithTimeout(ctx, hq.ObserveBound)
		defer cancel()
		body, err := client.Observe(ctx, in)
		if err != nil {
			return readFailure(err, again), nil, nil
		}
		if in.Action == observeEnvironments {
			// Existing own-project change metadata retains its native authority.
			// This runs only AFTER Observe succeeds; it can never authorize an
			// observation or substitute for the profile credential.
			changes, asLastRead, _, _, _ := statusHQChanges(rt, stateDir, time.Now(), mateStatusRead(rt, false), false)
			var facts map[string]json.RawMessage
			if err = json.Unmarshal(body, &facts); err == nil {
				facts["changes"], err = json.Marshal(changes)
				if err == nil {
					facts["changesAsLastRead"], err = json.Marshal(asLastRead)
				}
				if err == nil {
					body, err = json.Marshal(facts)
				}
			}
		}

		if err != nil {
			return failure(platform.ErrAPIError, fmt.Sprintf("Observation could not be rendered: %v", err)), nil, nil
		}
		if len(body) > hq.ObserveOutputLimit {
			return failure(platform.ErrAPIError, "Observation exceeds the output limit"), nil, nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(body)}}}, nil, nil
	})
}

// observeRefusalWords is HQ's refusal of an observation as the agent acts on
// it: who fixes it and where, for a reason a person fixes.
func observeRefusalWords(refused *hq.RefusedError) string {
	switch {
	case refused.Code == "observation_output_too_large":
		return "HQ refused the observation: its output is too large; reduce limit or narrow from/till and try zerops_observe again. A single record over the output limit cannot be returned."
	case refused.Reason == hq.ReasonNoTargetAccess:
		return "HQ refused this: this Mate reads Stage and Production with its owner's access, and its owner has none to this environment. An Owner or Admin of the organization gives them read access; the owner asks for it in Mate, on this environment in the project's places." + observeAgain
	case refused.Reason == hq.ReasonNoCredential:
		return "HQ holds no deploy key for this environment, so it reads nothing there. Only a person fixes it: someone with at least Basic user access to that environment's Zerops project, or an Owner or Admin of the organization, gives HQ a key in Mate, on this environment in the project." + observeAgain
	case refused.Reason == hq.ReasonUnauthorized:
		return "Zerops refused the deploy key HQ holds for this environment, so HQ reads nothing there. Only a person fixes it: someone with at least Basic user access to that environment's Zerops project, or an Owner or Admin of the organization, renews the key in Mate, on this environment in the project." + observeAgain
	}
	return refused.Words()
}

// Derive from HQ's request tags, but keep optional boundaries and values non-nullable.
// Pointers distinguish an omitted boundary from an explicitly empty string;
// schema inference otherwise also admits null, which HQ's contract rejects.
func observeInputSchema() *jsonschema.Schema {
	const stringType = "string"
	s, err := jsonschema.For[ObserveInput](nil)
	if err != nil {
		return nil
	}
	for name, of := range map[string]string{"from": stringType, "till": stringType, "values": "array"} {
		if property := s.Properties[name]; property != nil {
			property.Type = of
			property.Types = nil
		}
	}
	return s
}

// observeAllow is how a Mate gets its access to Stage and Production: it
// reads them as its owner, whose own visit authorizes it; whoever works on
// the Mate can allow it too (zeropsio/mate-hq:spec/observe.md).
const observeAllow = "its owner opens this Mate in the Mate app, which gives it their access; if this Mate still cannot read them, someone who works on it allows it on the Mate's page. Nothing restarts."

// observeAgain ends the words of a refusal only a person fixes.
const observeAgain = " Tell the person; calling again before that answers the same."

// readFailure distinguishes an unavailable HQ from a refused read or output
// bound; again ends any other failure's words. Neither path retries;
// authorization and input failures remain visible. A refusal only a person
// fixes says who and where, never "fix it and call again".
func readFailure(err error, again string) *mcp.CallToolResult {
	return convertError(observeFailure(err, again))
}

// observeFailure is why a read of Stage or Production failed and who mends it.
func observeFailure(err error, again string) *platform.PlatformError {
	if errors.Is(err, hq.ErrNoObserveCredential) {
		failure := causedError(err, platform.ErrAPIError, "This Mate cannot read Stage and Production: it reads them with its owner's access, which it does not hold. Only a person fixes it: "+observeAllow+observeAgain, "")
		failure.APICode = "observe_authorization_required"
		return failure
	}
	if damaged, unreadable := errors.Is(err, hq.ErrInvalidObserveCredential), errors.Is(err, hq.ErrReadObserveCredential); damaged || unreadable {
		words, code := "This Mate's copy of its access to Stage and Production is damaged, so it reads nothing there.", "observe_authorization_invalid"
		if unreadable {
			words, code = "This Mate could not read its access to Stage and Production from its own files, so it reads nothing there.", "observe_authorization_unreadable"
		}
		failure := causedError(err, platform.ErrAPIError, words+" HQ writes a fresh copy when this Mate next connects to it, so only a person fixes it: someone who works on this Mate restarts it in Mate, which stops the work running in it; where the Mate's page says it cannot read Stage and Production, they allow it there instead, and nothing restarts."+observeAgain, "")
		failure.APICode = code
		return failure
	}
	if errors.Is(err, hq.ErrObserveCredentialRefused) {
		failure := causedError(err, platform.ErrAPIError, "HQ did not accept this Mate's access to Stage and Production; it may have been renewing it, so call once more. If HQ refuses again, only a person fixes it: "+observeAllow, "")
		failure.APICode = "observe_authorization_refused"
		return failure
	}
	var unavailable *hq.UnavailableError
	if errors.As(err, &unavailable) {
		words := "HQ is not serving right now; try again later — nothing to fix on your side."
		if unavailable.Code == "zerops_unavailable" {
			words = "HQ could not read Zerops right now; try again later — nothing to fix on your side."
		}
		failure := causedError(err, platform.ErrAPIError, words, "")
		failure.APICode, failure.Diagnostic = unavailable.Code, unavailable.Error()
		return failure
	}
	var refused *hq.RefusedError
	if errors.As(err, &refused) {
		return causedError(err, platform.ErrAPIError, observeRefusalWords(refused), "")
	}
	return causedError(err, platform.ErrAPIError, err.Error()+again, "")
}
