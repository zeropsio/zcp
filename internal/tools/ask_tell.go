package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/held"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// AskDeps is what the Mate server's questions and tells about its open asks
// are answered from.
type AskDeps struct {
	Client   platform.Client
	HTTP     ops.HTTPDoer
	RT       runtime.Info
	StateDir string
}

// AskedValue names an ask of the Mate's for a value: Key of Service, of the
// project's Shared vault for "". Environment is the project of the stage or
// production a secret was asked for, "" for the Mate's own. Replace marks an
// ask for a new value over a held one.
type AskedValue struct {
	Key, Service, Environment string
	Replace                   bool
}

func (a AskedValue) request() *ops.EnvRequestResult {
	if a.Service == "" {
		return &ops.EnvRequestResult{Key: a.Key, Scope: ops.EnvRequestScopeShared, Environment: a.Environment}
	}
	return &ops.EnvRequestResult{Key: a.Key, Scope: ops.EnvRequestScopeService, ServiceHostname: a.Service, Environment: a.Environment}
}

// AskHeldResult answers whether the asked value is there, never the value.
// LeftEmpty is one of a stage or production nobody is asked for since a person
// said it stays empty. Recipe is one not there yet that nobody is asked for:
// main's recipe gives it, and HQ writes it with the next Update or release.
type AskHeldResult struct {
	Held      bool `json:"held"`
	LeftEmpty bool `json:"leftEmpty,omitempty"`
	Recipe    bool `json:"recipe,omitempty"`
}

// AskHeld answers the Mate server's question whether an open ask's value has
// been set meanwhile, by whomever (docs/mate-contract.md, The value asks). An
// ask to replace a held value of the Mate's own is met once the vault holds one
// written since. What did not answer is an error, never "not held".
func AskHeld(ctx context.Context, deps AskDeps, asked AskedValue) (AskHeldResult, error) {
	if asked.Environment != "" {
		app := observedApp{doer: deps.HTTP, projectID: deps.RT.ProjectID, rt: deps.RT, stateDir: deps.StateDir}
		name := held.Name{Service: asked.Service, Key: asked.Key}
		answers, err := app.ValuesHeld(ctx, asked.Environment, []held.Name{name})
		if err != nil {
			return AskHeldResult{}, err
		}
		there := answers[name]
		if !there.Known() || there.NoService() {
			return AskHeldResult{}, errors.New(held.Unread("the environment"))
		}
		return AskHeldResult{Held: !there.Lacks(), LeftEmpty: there.LeftEmpty(), Recipe: there.RecipeBrings()}, nil
	}
	now, err := ops.EnvRequest(ctx, deps.Client, deps.RT.ProjectID, ops.EnvRequestInput{
		Hostname: asked.Service, Project: asked.Service == "", Key: asked.Key, Label: "Asked value", Why: "whether it is set",
	})
	if err != nil {
		return AskHeldResult{}, err
	}
	if !asked.Replace {
		return AskHeldResult{Held: now.AlreadySet}, nil
	}
	ask, found, err := ops.ReadVaultAsk(deps.StateDir, now)
	if err != nil {
		return AskHeldResult{}, err
	}
	return AskHeldResult{Held: found && now.AlreadySet && ask.AnsweredBy(now)}, nil
}

// AskDeclinedResult answers the Mate server's tell of a decline: whether the ask
// of the declined card took it (false: none is open, a tell repeated, or the
// agent asked anew since the card opened).
type AskDeclinedResult struct {
	Key      string `json:"key"`
	Declined bool   `json:"declined"`
}

// AskDeclined applies the Mate server's tell that the person declined the ask
// for a value whose card opened at the time opened (docs/mate-contract.md, The value asks):
// a repeat asks nobody until the agent asks again on purpose. No Draft handed
// over after it brings a declined value of the Mate's own to another
// environment (declinedValues).
func AskDeclined(stateDir string, asked AskedValue, opened time.Time) (AskDeclinedResult, error) {
	if strings.ContainsAny(asked.Service, "/\\\x00") {
		return AskDeclinedResult{}, errors.New("the service is no hostname")
	}
	if asked.Environment != "" && !ops.IsEnvironmentID(asked.Environment) {
		return AskDeclinedResult{}, errors.New("the environment is no project id")
	}
	declined, err := ops.DeclineVaultAsk(stateDir, asked.request(), opened)
	if err != nil {
		return AskDeclinedResult{}, fmt.Errorf("the decline of %s: %w", asked.Key, err)
	}
	return AskDeclinedResult{Key: asked.Key, Declined: declined}, nil
}
