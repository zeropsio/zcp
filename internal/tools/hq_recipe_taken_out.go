package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// recipeProductionOfPass reads the services of the application's production
// through HQ's observation (docs/spec-mate.md §10.8) at most once: what a
// part taken out of the app still is there. err is a read that failed, or
// a list of environments that cannot say which production is the one;
// listed is false when HQ lists none.
type recipeProductionOfPass struct {
	app      ops.AppSource
	read     bool
	listed   bool
	services []platform.ServiceStack
	err      error
}

func (p *recipeProductionOfPass) of(ctx context.Context) (services []platform.ServiceStack, listed bool, err error) {
	if !p.read {
		p.read = true
		p.services, p.listed, p.err = readProduction(ctx, p.app)
	}
	return p.services, p.listed, p.err
}

func readProduction(ctx context.Context, app ops.AppSource) ([]platform.ServiceStack, bool, error) {
	envs, err := app.Environments(ctx)
	if err != nil {
		return nil, false, err
	}
	var made []string
	for _, env := range envs.List {
		if env.Kind == ops.AppEnvironmentProduction {
			made = append(made, env.ProjectID)
		}
	}
	switch {
	case len(made) > 1:
		return nil, false, fmt.Errorf("HQ lists %d productions of the application", len(made))
	case len(made) == 0 && envs.Truncated:
		return nil, false, fmt.Errorf("HQ's list of the application's environments was cut short")
	case len(made) == 0:
		return nil, false, nil
	}
	services, err := app.Services(ctx, made[0])
	if err != nil {
		return nil, false, err
	}
	return services, true, nil
}

// takenOutProductionLine says what production runs of a part taken out of
// the app, as HQ's observation reads it now, by the names the group
// environments give its stages (bundle.GroupPromotedHostname): one still
// running waits for the next release, which stops it; one stopped was taken
// out by a release and stays until the person deletes it from production's
// page, which no Mate does; one production does not run is gone. A
// production that was not read is said unread, so the agent never guesses
// it.
func takenOutProductionLine(ctx context.Context, production *recipeProductionOfPass, stages []topology.StageRef) string {
	services, listed, err := production.of(ctx)
	if err != nil {
		return fmt.Sprintf("Production was not read (%v), so nothing is known of the part there: tell the person nothing of production until zerops_observe action=\"status\" reads it.", err)
	}
	if !listed {
		return "HQ lists no production of the application, so the part runs in none."
	}
	byName := make(map[string]platform.ServiceStack, len(services))
	for _, svc := range services {
		byName[svc.Name] = svc
	}
	states := make([]string, 0, len(stages))
	for _, stage := range stages {
		name := bundle.GroupPromotedHostname(stage.Hostname)
		svc, found := byName[name]
		switch {
		case !found || svc.Status.Is(platform.ServiceStatusDeleting, platform.ServiceStatusDeleted, platform.ServiceStatusServiceDeleting, platform.ServiceStatusServiceDeleted):
			states = append(states, fmt.Sprintf("production runs no %q: the part is gone from it", name))
		case svc.Status.Is(platform.ServiceStatusStopped, platform.ServiceStatusStopping, platform.ServiceStatusServiceStopped, platform.ServiceStatusServiceStopping):
			states = append(states, fmt.Sprintf("production's %q is stopped (%s): a release took the part out, and it stays there stopped until the person deletes it from production's page, which no Mate does — no release is still to take it out", name, svc.Status))
		default:
			states = append(states, fmt.Sprintf("production still runs %q (%s): no release has taken the part out yet, and the next release, which takes the merged change, stops it there; deleting it after that is the person's, from production's page", name, svc.Status))
		}
	}
	return "Production, as HQ reads it now: " + strings.Join(states, "; ") + "."
}

// TakenOutPart is what a delete of hostname says, once done, of the part
// hostname is a dev copy of while main took that part out of the app
// (partOffMainOf): what production runs of it (takenOutProductionLine).
// Asked before the delete, while the pair's record and its stages still
// stand; "" for any other service. Nil outside a Mate.
type TakenOutPart func(ctx context.Context, hostname string) string

// NewTakenOutPart is the TakenOutPart of a Mate's container; nil anywhere
// else.
func NewTakenOutPart(client platform.Client, httpClient ops.HTTPDoer, rt runtime.Info, stateDir string) TakenOutPart {
	if !rt.InContainer || !rt.MateEnabled || httpClient == nil || stateDir == "" {
		return nil
	}
	return func(ctx context.Context, hostname string) string {
		m, err := workflow.FindServiceMeta(stateDir, hostname)
		if err != nil || !hqPairWired(m) || !m.DevIsPool() {
			return ""
		}
		hqc, linked := openHQ(httpClient, rt)
		if !linked {
			return ""
		}
		discovered, err := ops.Discover(ctx, client, rt.ProjectID, "", false, false, false)
		if err != nil {
			return ""
		}
		live := make(map[string]ops.ServiceInfo, len(discovered.Services))
		for _, svc := range discovered.Services {
			live[svc.Hostname] = svc
		}
		dev, ok := groupRecipeDevHalf(m, live)
		if !ok {
			return ""
		}
		mains := recipeMainsOfPass{read: recipeMainSetupReader(hqc, m.HQ.AppID, stateDir), setups: map[string]recipeMainRead{}}
		if off, err := partOffMainOf(ctx, mains, m, dev, live); err != nil || off.takenOut == nil {
			return ""
		}
		production := &recipeProductionOfPass{app: observedApp{doer: httpClient, projectID: rt.ProjectID, rt: rt}}
		return fmt.Sprintf("%s was a dev copy of a part main of %q took out of the app. %s", hostname, m.HQ.Repo, takenOutProductionLine(ctx, production, m.Stages))
	}
}
