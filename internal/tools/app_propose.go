package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// A Mate acts on its application's stage and production only by proposing
// (docs/spec-mate.md §2.11): its token reaches neither, so the person
// approves a card and their own client makes the change.

// AppProposeServiceInput is zerops_propose_service's input.
type AppProposeServiceInput struct {
	Action  string `json:"action"  jsonschema:"restart, start or stop."`
	Project string `json:"project" jsonschema:"The environment: its projectId or name from zerops_observe action=environments."`
	Service string `json:"service" jsonschema:"The service's hostname, from zerops_observe action=status."`
	Reason  string `json:"reason"  jsonschema:"Why, in one sentence, for the person deciding."`
}

// AppProposeEnvInput is zerops_propose_env's input: a plain value, or with
// Secret an ask for a secret the person gives on the card — never its value.
type AppProposeEnvInput struct {
	Project  string   `json:"project"            jsonschema:"The environment: its projectId or name from zerops_observe action=environments, or stage or production."`
	Scope    string   `json:"scope"              jsonschema:"project (every app there reads it) or service (one service's own)."`
	Service  string   `json:"service,omitempty"  jsonschema:"The service's hostname when scope is service."`
	Key      string   `json:"key"                jsonschema:"The variable's name as the vault keeps it. With scope service, the name the app reads. With scope project, the name that zerops.yaml run.envVariables references: APP_KEY: ${APP_KEY_SECRET}, never KEY: ${KEY}."`
	Value    string   `json:"value,omitempty"    jsonschema:"A plain value; never with secret, never a secret."`
	Secret   bool     `json:"secret,omitempty"   jsonschema:"true asks the person for a secret (a password, key or signing secret): they type or generate it on the card and it is saved hidden. Pass no value."`
	Withdraw bool     `json:"withdraw,omitempty" jsonschema:"With secret: closes its open card once the person says no in the chat. Same project, scope, service and key as the request; reason may be a word."`
	Restart  []string `json:"restart,omitempty"  jsonschema:"Hostnames of the services that read it, which the card restarts once it is set or saved: name them for a project value; a service's own value restarts that service. Only a running one restarts."`
	Generate string   `json:"generate,omitempty" jsonschema:"With secret, for a random secret (a session, auth or app key): <@generateRandomString(<32>)> (16 to 1024 characters) or <@generateRandomInt(<min>, <max>)>, nothing else. The card makes it in the person's browser at one press. Omit it for a value from outside, such as a provider's API key."`
	Reason   string   `json:"reason"             jsonschema:"Why, in one sentence, for the person deciding. Never a value."`
}

// AppProposeRevealInput is zerops_propose_reveal's input: where a hidden
// value lives and why the person wants it, never the value.
type AppProposeRevealInput struct {
	Environment string `json:"environment"       jsonschema:"stage, production, or mate for this Mate's own project."`
	Project     string `json:"project,omitempty" jsonschema:"Which stage or production, by its projectId or name from zerops_observe action=environments, when there is more than one."`
	Service     string `json:"service,omitempty" jsonschema:"The service's hostname when the value is that service's own; omit for a project value."`
	Key         string `json:"key"               jsonschema:"The variable's name only."`
	Label       string `json:"label"             jsonschema:"What the value is, in the person's words: the card's title after Show, e.g. the shop admin's password. Never the variable's name."`
	Reason      string `json:"reason"            jsonschema:"Why the person wants to see it, in one sentence, for the card. Never a value."`
}

// AppProposeCreateServiceInput is zerops_propose_create_service's input:
// hostnames only — the import is HQ's, read by the card.
type AppProposeCreateServiceInput struct {
	Services []string `json:"services" jsonschema:"Hostnames the production tier of the recipe declares and production lacks (zerops_observe action=status lists what it has)."`
	Reason   string   `json:"reason"   jsonschema:"Why the next release needs them, in one line, for the person deciding."`
}

// AppProposeReleaseInput is zerops_propose_release's input: what goes out is
// HQ's to say, never the agent's.
type AppProposeReleaseInput struct {
	Reason string `json:"reason" jsonschema:"Why now, in a few words, for the person deciding. Never a restatement of the changes: the card lists them."`
}

// appEnvRestartNote follows a plain value's proposal: a running service keeps
// the environment it started with, so the card restarts what reads it.
func appEnvRestartNote(raw json.RawMessage) string {
	var params ops.OrgEnvSetParams
	if json.Unmarshal(raw, &params) != nil {
		return ""
	}
	note := " Once it is set, the card restarts the running services that read it."
	if len(params.Restart) > 0 {
		names := make([]string, 0, len(params.Restart))
		for _, s := range params.Restart {
			names = append(names, s.Hostname)
		}
		note = fmt.Sprintf(" Once it is set, the card restarts %s.", strings.Join(names, ", "))
	}
	if len(params.NotRunning) > 0 {
		note += fmt.Sprintf(" %s runs nothing now, so nothing restarts it: its next start or release reads the value.", strings.Join(params.NotRunning, ", "))
	}
	return note
}

// withdrawSecret closes the ask for a secret the person refused in the chat.
func withdrawSecret(ctx context.Context, src ops.AppSource, in AppProposeEnvInput) (*mcp.CallToolResult, any, error) {
	closed, err := ops.WithdrawSecretAsk(ctx, src, ops.SecretAskInput{
		Project: in.Project, Scope: in.Scope, Service: in.Service, Key: in.Key,
	})
	if err != nil {
		return appAnswer(nil, err)
	}
	return jsonResult(closed), nil, nil
}

// RegisterAppPropose registers a Mate's proposal tools for its application's
// stage and production, checked against HQ's observation, its reveal of a
// hidden value there or in its own project, and its asks toward a release:
// creating the services production lacks, and the release. A Mate's client
// draws the card, so they are Mate-gated like every mate-shaped effect (§2.0).
func RegisterAppPropose(srv *mcp.Server, httpClient hq.Doer, projectID string, rt runtime.Info, stateDir string) {
	if !rt.InContainer || !rt.MateEnabled {
		return
	}
	src := observedApp{doer: httpClient, projectID: projectID, rt: rt}

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "zerops_propose_service",
		Description: "Propose restarting, starting or stopping a service in your application's stage or production. Runs nothing: the person approves or declines it on a card, and their client does it.",
		Annotations: orgPropose("Propose a service action"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in AppProposeServiceInput) (*mcp.CallToolResult, any, error) {
		kind, ok := orgServiceActions[strings.TrimSpace(in.Action)]
		if !ok {
			return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("%q is not a service action a Mate can propose", in.Action),
				"action is restart, start or stop")), nil, nil
		}
		return appAnswer(ops.ProposeAppAction(ctx, src, uuid.NewString, ops.OrgActionInput{
			Kind: kind, Project: in.Project, Service: in.Service, Reason: in.Reason,
		}))
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "zerops_propose_env",
		Description: "Propose a variable in stage or production, for every app or one service. Plain: once approved, their client sets it and restarts the running services in restart (a service's own: that service). Secret (secret=true, no value): the card asks the person, saves it hidden, restarts likewise; a message says how it ended. Never ask for it in the chat.",
		Annotations: orgPropose("Propose a variable"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in AppProposeEnvInput) (*mcp.CallToolResult, any, error) {
		if in.Withdraw {
			return withdrawSecret(ctx, src, in)
		}
		if err := src.ofDraft(ctx, strings.TrimSpace(in.Service), strings.TrimSpace(in.Key)); err != nil {
			return convertError(err), nil, nil
		}
		if in.Secret {
			ask, err := ops.ProposeSecretAsk(ctx, src, ops.SecretAskInput{
				Project: in.Project, Scope: in.Scope, Service: in.Service, Key: in.Key,
				Value: in.Value, Reason: in.Reason, Restart: in.Restart, Generate: in.Generate,
			})
			if err != nil {
				return appAnswer(nil, err)
			}
			return jsonResult(ask), nil, nil
		}
		if in.Value == "" {
			return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
				"value is required for a plain value",
				"For a secret pass secret=true and no value: the person gives it on the card")), nil, nil
		}
		if in.Generate != "" {
			return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
				"generate goes with secret only",
				"For a random secret pass secret=true and generate, and no value")), nil, nil
		}
		result, err := ops.ProposeAppAction(ctx, src, uuid.NewString, ops.OrgActionInput{
			Kind: ops.ProposalEnvSet, Project: in.Project, Service: in.Service, Reason: in.Reason,
			Scope: in.Scope, Key: in.Key, Value: in.Value, Restart: in.Restart,
		})
		if result != nil {
			result.Note += appEnvRestartNote(result.Proposal.Params)
		}
		return appAnswer(result, err)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "zerops_propose_reveal",
		Description: "Propose showing the person a hidden value you cannot read: a password or key in your application's stage or production, or in this Mate. The card is titled with label, never the key. Shows you nothing: the person reveals it on a card, on their own screen, and you are not told. Never print or paste a secret value.",
		Annotations: orgPropose("Propose a reveal"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in AppProposeRevealInput) (*mcp.CallToolResult, any, error) {
		return appAnswer(ops.ProposeReveal(ctx, src, uuid.NewString, projectID, ops.RevealInput{
			Environment: in.Environment, Project: in.Project, Service: in.Service, Key: in.Key, Label: in.Label, Reason: in.Reason,
		}))
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "zerops_propose_create_service",
		Description: "When merged code needs a service production lacks — a database or cache its production tier declares — propose creating it, before you propose a release. Creates nothing: the person creates it on a card, with their own access.",
		Annotations: orgPropose("Propose creating a service"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in AppProposeCreateServiceInput) (*mcp.CallToolResult, any, error) {
		return appAnswer(ops.ProposeCreateService(ctx, src, src, uuid.NewString, ops.CreateServiceInput{Services: in.Services, Reason: in.Reason}))
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "zerops_propose_release",
		Description: "Only when the person asks to release, or to put what is merged live: proposes it as a card showing what goes out; a person releases with their own access. Never by yourself after a merge: say the change is merged and waits for a release. Releases nothing; says when nothing waits or no production exists yet.",
		Annotations: orgPropose("Propose a release"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in AppProposeReleaseInput) (*mcp.CallToolResult, any, error) {
		offer, application, noProduction, err := src.releaseOffer(ctx)
		if err != nil {
			return convertError(err), nil, nil
		}
		result, err := ops.ProposeRelease(projectID, application, uuid.NewString, offer, noProduction, in.Reason)
		gaps, err := withRecipeGaps(stateDir, noProduction, err)
		// The card is the person's to see, and in an application that limits
		// who merges the release may not be theirs to press.
		if result != nil {
			// What the release creates is production's setup's to say; an
			// unread setup leaves the proposal as it is.
			if tier, err := src.ProductionTier(ctx); err == nil {
				result.Note += ops.ReleaseSetupNote(tier)
			}
			result.Note += gaps + mergeGuidanceOf(hqIdentity(src.rt).ReadMate(hq.MatePartApp)).note()
		}
		return orgAnswer(result, err)
	})
}

// appAnswer renders a proposal, an observation HQ refused or could not make
// in zerops_observe's words, or a plain refusal.
func appAnswer(result *ops.OrgProposalResult, err error) (*mcp.CallToolResult, any, error) {
	var unavailable *hq.UnavailableError
	var refused *hq.RefusedError
	if errors.As(err, &unavailable) || errors.As(err, &refused) || errors.Is(err, hq.ErrNoObserveCredential) || errors.Is(err, hq.ErrObserveCredentialRefused) || errors.Is(err, hq.ErrInvalidObserveCredential) || errors.Is(err, hq.ErrReadObserveCredential) {
		return readFailure(err, "; fix it and propose again."), nil, nil
	}
	return orgAnswer(result, err)
}

// observedApp reads the Mate's application through HQ's observation, each
// read a bounded request (HQ limits a Mate's concurrent observations).
type observedApp struct {
	doer      hq.Doer
	projectID string
	rt        runtime.Info
}

func (a observedApp) observe(ctx context.Context, in hq.ObservationRequest, out any) error {
	id := hqIdentity(a.rt)
	if id.ProjectID != a.projectID {
		return errors.New("the configured HQ source belongs to another project")
	}
	client, err := hq.OpenObservation(a.doer, id)
	if err != nil {
		return fmt.Errorf("HQ could not be addressed: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, hq.ObserveBound)
	defer cancel()
	body, err := client.Observe(ctx, in)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("HQ's observation could not be read: %w", err)
	}
	return nil
}

// observeListLimit is the most records HQ lists in one observation, the
// limit an environments read asks for.
const observeListLimit = 100

func (a observedApp) Environments(ctx context.Context) (ops.AppEnvironments, error) {
	var out struct {
		Environments []struct {
			ProjectID string `json:"projectId"`
			Name      string `json:"name"`
			Kind      string `json:"kind"`
		} `json:"environments"`
		Coverage struct {
			Truncated bool `json:"truncated"`
		} `json:"coverage"`
	}
	if err := a.observe(ctx, hq.ObservationRequest{Action: observeEnvironments}, &out); err != nil {
		return ops.AppEnvironments{}, err
	}
	// HQ's truncated covers its sibling Mates too: only a full environments
	// list can have left an environment out.
	envs := ops.AppEnvironments{List: make([]ops.AppEnvironment, 0, len(out.Environments)), Truncated: out.Coverage.Truncated && len(out.Environments) >= observeListLimit}
	for _, e := range out.Environments {
		envs.List = append(envs.List, ops.AppEnvironment{ProjectID: e.ProjectID, Name: e.Name, Kind: e.Kind})
	}
	return envs, nil
}

func (a observedApp) Services(ctx context.Context, projectID string) ([]platform.ServiceStack, error) {
	var out struct {
		Services []struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			Status        string `json:"status"`
			ActiveVersion *struct {
				ID string `json:"id"`
			} `json:"activeVersion"`
		} `json:"services"`
	}
	if err := a.observe(ctx, hq.ObservationRequest{Action: observeStatus, ProjectID: projectID}, &out); err != nil {
		return nil, err
	}
	services := make([]platform.ServiceStack, 0, len(out.Services))
	for _, s := range out.Services {
		service := platform.ServiceStack{ID: s.ID, Name: s.Name, Status: platform.ReadServiceStatus(s.Status)}
		// The running version: what tells an app, which runs code, from a database or storage.
		if s.ActiveVersion != nil {
			service.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: s.ActiveVersion.ID}
		}
		services = append(services, service)
	}
	return services, nil
}

// errVariablesUnlisted is a place HQ's variables answer does not list: one
// its limit left out, or a service it does not show. It proves nothing about
// the place's names.
var errVariablesUnlisted = errors.New("HQ's variable keys do not list the place")

// placeVariables is one place of HQ's `variables` answer
// (zeropsio/mate-hq:spec/observe.md): the project's own (ServiceID and Name
// nil) or a service's, with its keys and those of them that are empty or that a
// person said stay empty, never a value. An HQ before a list sends none.
type placeVariables struct {
	ServiceID *string  `json:"serviceId"`
	Name      *string  `json:"name"`
	Keys      []string `json:"keys"`
	Empty     []string `json:"empty"`
	LeftEmpty []string `json:"leftEmpty"`
}

func (p placeVariables) held() bundle.HeldKeys {
	return bundle.HeldKeys{Keys: p.Keys, Empty: p.Empty, LeftEmpty: p.LeftEmpty}
}

func (a observedApp) variables(ctx context.Context, projectID string) ([]placeVariables, error) {
	var out struct {
		Variables []placeVariables `json:"variables"`
	}
	if err := a.observe(ctx, hq.ObservationRequest{Action: observeVariables, ProjectID: projectID}, &out); err != nil {
		return nil, err
	}
	return out.Variables, nil
}

// VariableKeys reads the keys of the place's variables through HQ's
// observation, which answers keys only: the project's own (serviceID "") or
// the service's.
func (a observedApp) VariableKeys(ctx context.Context, projectID, serviceID string) (bundle.HeldKeys, error) {
	places, err := a.variables(ctx, projectID)
	if err != nil {
		return bundle.HeldKeys{}, err
	}
	for _, place := range places {
		if place.ServiceID == nil && serviceID == "" || place.ServiceID != nil && *place.ServiceID == serviceID {
			return place.held(), nil
		}
	}
	return bundle.HeldKeys{}, errVariablesUnlisted
}

// KeysByName are the keys of every place of an environment by the service's
// hostname, "" for the project's own: what a tier's values are matched by.
func (a observedApp) KeysByName(ctx context.Context, projectID string) (map[string]bundle.HeldKeys, error) {
	places, err := a.variables(ctx, projectID)
	if err != nil {
		return nil, err
	}
	keys := make(map[string]bundle.HeldKeys, len(places))
	for _, place := range places {
		name := ""
		if place.Name != nil {
			name = *place.Name
		}
		keys[name] = place.held()
	}
	return keys, nil
}

// keyed is a client of the Mate's HQ under its project key, sending each
// call once: what a proposal reads beside the observation.
func (a observedApp) keyed() (hq.Client, error) {
	client, err := hq.Open(a.doer, hqIdentity(a.rt))
	if err != nil {
		return hq.Client{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("HQ could not be addressed, so nothing was proposed: %v", err), "")
	}
	if client.ProjectID() != a.projectID {
		return hq.Client{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"This Mate's key belongs to another project, so nothing was proposed", "")
	}
	return client.Once(), nil
}

// hqUnread is a read of HQ that did not answer what a proposal is checked
// against: nothing is proposed on a guess.
func hqUnread(what string, err error) error {
	return causedError(err, platform.ErrAPIError,
		fmt.Sprintf("HQ could not be read, so %s is unknown and nothing was proposed: %v", what, err), "Propose again later.")
}

// ProductionTier is the production tier of the application's recipe on main,
// with the recipe head HQ read it at.
func (a observedApp) ProductionTier(ctx context.Context) (ops.ProductionTier, error) {
	client, err := a.keyed()
	if err != nil {
		return ops.ProductionTier{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, hqCallTimeout)
	defer cancel()
	read, err := client.RecipeTier(ctx, hq.RecipeTierProduction)
	var refused *hq.RefusedError
	switch {
	case errors.As(err, &refused) && refused.Reason == "mate_not_in_app":
		return ops.ProductionTier{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"HQ holds this Mate in no application yet, so it has no production to create a service in", "")
	case err != nil:
		return ops.ProductionTier{}, hqUnread("what the production tier declares", err)
	}
	return ops.ProductionTier{Present: read.State == hq.RecipePresent, ImportYAML: read.ImportYAML, Head: read.MainHead}, nil
}

// releaseOffer reads the release HQ says waits for the person, nil
// when nothing waits, the name the ask is made under (the application's,
// else this project's) and whether HQ's facts say the application has no
// production yet (nothingLive; an unread fact says it has one).
func (a observedApp) releaseOffer(ctx context.Context) (*ops.ReleaseOfferParams, string, bool, error) {
	client, err := a.keyed()
	if err != nil {
		return nil, "", false, err
	}
	ctx, cancel := context.WithTimeout(ctx, hqCallTimeout)
	defer cancel()
	o, err := client.ReleaseOffer(ctx)
	if err != nil {
		return nil, "", false, hqUnread("whether anything waits for release", err)
	}
	state, err := client.ReadMate(hq.MatePartApp).State()
	application := a.rt.ProjectName
	noProduction := err == nil && nothingLive(state)
	if err == nil {
		// An unread name labels the ask with this project's.
		if name, nameErr := state.AppName(); nameErr == nil && name != nil && strings.TrimSpace(*name) != "" {
			application = strings.TrimSpace(*name)
		}
	}
	var offer *ops.ReleaseOfferParams
	if o != nil {
		offer = &ops.ReleaseOfferParams{Head: o.Head, Suggestion: o.Suggestion}
	}
	return offer, application, noProduction, nil
}
