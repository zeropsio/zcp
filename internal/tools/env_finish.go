package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// keptEnv is the tool of a kept env change's record.
const keptEnv = "zerops_env"

// envSteps is an env change once its process runs: what the restarts of its
// readers and its answer need. It is kept (keepCall), so it holds names and
// never a value; ops.StoredEnv marshals none.
type envSteps struct {
	Input           EnvInput            `json:"input"`
	Keys            []string            `json:"keys"`
	Stored          []ops.StoredEnv     `json:"stored,omitempty"`
	Scope           ops.EnvRequestScope `json:"scope,omitempty"`
	ServiceHostname string              `json:"serviceHostname,omitempty"`
	Process         *platform.Process   `json:"process,omitempty"`
	// SavedMeanwhile are the asked keys a delete left in the vault
	// (deleteSharedValues).
	SavedMeanwhile []string `json:"savedMeanwhile,omitempty"`
	// NeverSaved are the asked keys a delete found no value of.
	NeverSaved []string `json:"neverSaved,omitempty"`
	// AIKey is set when the change stored the organization's AI key.
	AIKey *aiKeySteps `json:"aiKey,omitempty"`
	// Refused is the refusal that stopped the call after Keys were changed.
	Refused *ErrorWire `json:"refused,omitempty"`
	// WithdrawnAsks are the requests a delete closed.
	WithdrawnAsks []ops.WithdrawnAsk `json:"withdrawnAsks,omitempty"`
}

// partWayRefusal is err as envSteps keeps it, nil for none.
func partWayRefusal(err error) *ErrorWire {
	if err == nil {
		return nil
	}
	wire := errorWire(err)
	return &wire
}

type aiKeySteps struct {
	Provider string `json:"provider"`
	KeyName  string `json:"keyName"`
	BaseName string `json:"baseName"`
}

func storedKeys(stored []ops.StoredEnv) []string {
	keys := make([]string, 0, len(stored))
	for _, s := range stored {
		keys = append(keys, s.Key)
	}
	return keys
}

// finishEnvChange follows a change of a vault to its end and restarts what
// reads the changed keys. The change is kept meanwhile when a reader may have
// to be restarted.
func finishEnvChange(ctx context.Context, client platform.Client, projectID, stateDir, selfHostname string, steps envSteps, onProgress ops.ProgressCallback) *mcp.CallToolResult {
	steps.Input.Variables = nil // KEY=VALUE pairs: the values stay out of the record
	if steps.Process != nil && !steps.Input.SkipRestart.Bool() && !steps.Input.Mate.Bool() {
		ctx = context.WithoutCancel(ctx) // a caller gone leaves no reader on the old env
		defer keepCall(ctx, keptEnv, steps, steps.Process.ID).done()
	}
	return settleEnvChange(ctx, client, projectID, stateDir, selfHostname, steps, false, onProgress)
}

// settleEnvChange is finishEnvChange without the record; takenUp is a change
// another zcp began.
func settleEnvChange(ctx context.Context, client platform.Client, projectID, stateDir, selfHostname string, steps envSteps, takenUp bool, onProgress ops.ProgressCallback) *mcp.CallToolResult {
	// `stored[]` names each key written, whether it is masked and whether it
	// replaced one — never a value (ops.StoredEnv marshals none). A plain value
	// echoed back put a secret written plain into the conversation (a person,
	// 2026-10-28: a session secret set with sensitive=false beside a plain
	// URL); an unredacted echo once put the raw PAT there (prod.txt T3).
	resp := envChangeResult{Process: steps.Process, Stored: steps.Stored, Scope: steps.Scope, ServiceHostname: steps.ServiceHostname, WithdrawnAsks: steps.WithdrawnAsks}
	if steps.Process != nil {
		resp.Process, resp.waitCut = pollManageProcess(ctx, client, steps.Process, onProgress)
	}
	since := ""
	switch {
	case !takenUp:
		resp.ShadowWarnings, resp.ShadowUnverified = detectSetShadows(ctx, client, projectID, steps.Input, selfHostname, steps.Stored)
	default:
		since = steps.Process.Created
		if resp.Process.Finished != nil {
			since = *resp.Process.Finished
		}
		if steps.Input.Project.Bool() && len(steps.Stored) > 0 {
			// A shadow is told by comparing values, and the record holds none.
			resp.ShadowUnverified = []string{"the set value itself, which zcp does not keep"}
		}
	}
	applyAutoRestart(ctx, client, projectID, stateDir, selfHostname, steps, since, &resp, onProgress)
	if steps.Refused != nil {
		return refusedPartWay(steps, resp)
	}
	resp.NextActions = joinSentences(savedMeanwhileWords(steps.SavedMeanwhile), withdrawnAskWords(steps.NeverSaved), resp.NextActions)
	if key := steps.AIKey; key != nil {
		return aiKeySettled(*key, resp)
	}
	return processResult(resp, resp.Process, resp.restartLines()...)
}

// refusedPartWay is the answer of a call Zerops refused after it changed
// steps.Keys, whose readers were restarted as after any change (resp).
func refusedPartWay(steps envSteps, resp envChangeResult) *mcp.CallToolResult {
	wire := *steps.Refused
	verb := "stored"
	if steps.Input.Action == envActionDelete {
		verb = "deleted"
	}
	done := fmt.Sprintf("Before this refusal the call %s %s, and that stays", verb, namedKeys(steps.Keys))
	if steps.AIKey == nil {
		done += ": call again without it"
	}
	done += "."
	lines := resp.restartLines()
	if processFailed(resp.Process) {
		done = fmt.Sprintf("Before this refusal the call sent %s and Zerops did not finish it, so read what the vault holds before you call again.", namedKeys(steps.Keys))
		lines = append([]string{processLine(resp.Process)}, lines...)
	}
	wire.Suggestion = joinSentences(wire.Suggestion, done, resp.NextActions)
	if wire.Diagnostic != "" {
		lines = append([]string{wire.Diagnostic}, lines...)
	}
	wire.Diagnostic = strings.Join(lines, "\n")
	return errorResult(wire)
}

// startedAgainSince is the service's newest restart or deploy created since
// then that did not fail: after it the service has the env as it was at
// since, so nothing restarts it again. nil when there is none, or since is "".
func startedAgainSince(ctx context.Context, client platform.Client, projectID, serviceID, since string) (*platform.Process, error) {
	if since == "" {
		return nil, nil //nolint:nilnil // no earlier zcp could have restarted it
	}
	changed, err := time.Parse(time.RFC3339, since)
	if err != nil {
		return nil, fmt.Errorf("when the env changed: %w", err)
	}
	processes, err := client.GetProjectProcessesDirect(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("whether it was restarted already is not known: %w", err)
	}
	var newest *platform.Process
	var at time.Time
	for i, p := range processes {
		created, err := time.Parse(time.RFC3339, p.Created)
		if err != nil || created.Before(changed) || created.Before(at) || processFailed(&processes[i]) || !startsAgain(p, serviceID) {
			continue
		}
		newest, at = &processes[i], created
	}
	return newest, nil
}

// startsAgain is whether p starts the service's containers with its env as it
// then is.
func startsAgain(p platform.Process, serviceID string) bool {
	return slices.Contains([]string{"stack.restart", "stack.start", "stack.deploy", "stack.build"}, p.ActionName) &&
		slices.ContainsFunc(p.ServiceStacks, func(s platform.ServiceStackRef) bool { return s.ID == serviceID })
}
