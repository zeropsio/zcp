package tools

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/ops/inventory"
	"github.com/zeropsio/zcp/internal/ops/wiring"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// stageCalls are the variables a part's stage is born with so that it reaches
// the parts it calls (docs/spec-mate.md §2.8e, "A stage has its own
// variables"): each one the part's dev pool's setup (pool) in body declares
// that points at a part of names, its own included, and that nothing the stage at has
// reaches yet, neither its setup nor own, the variables its tier entry gives
// it. The pool's setup is the one place such a call is declared, so nobody
// writes it a second time for a stage that does not run yet. A name the stage's
// setup declares in run.envVariables is left out, since the setup's value beats
// the service's, and so is one own holds. The values are as declared; the
// caller wires them for its place.
func stageCalls(body, pool string, at topology.StageRef, names wiring.Names, own map[string]string) map[string]string {
	run, build, err := ops.SetupLists(body, pool)
	if err != nil {
		return nil
	}
	stageRun, stageBuild, err := ops.SetupLists(body, at.SetupName)
	if err != nil {
		return nil
	}
	reached := map[string]bool{}
	reach := func(value string) {
		for _, part := range names.PointsAt(value) {
			reached[part] = true
		}
	}
	for _, list := range []map[string]string{stageRun, stageBuild} {
		for _, value := range list {
			reach(value)
		}
	}
	for name, value := range own {
		if _, declared := stageRun[name]; !declared {
			reach(value)
		}
	}
	calls := map[string]string{}
	for _, list := range []map[string]string{run, build} {
		for name, value := range list {
			_, declared := stageRun[name]
			_, held := own[name]
			_, given := calls[name]
			if declared || held || given {
				continue
			}
			if slices.ContainsFunc(names.PointsAt(value), func(part string) bool { return !reached[part] }) {
				calls[name] = value
			}
		}
	}
	return calls
}

// giveStageCalls gives each stage of the wired pair m the project does not run
// yet its stageCalls, so the tiers carry them and the merge creates the stage
// with them; the composer wires each tier's. metas are the project's pairs.
func giveStageCalls(stages []bundle.GroupStage, m *workflow.ServiceMeta, metas []*workflow.ServiceMeta, live map[string]ops.ServiceInfo, body, pool, subdomainHost string) {
	if !m.DevIsPool() {
		return
	}
	names := wiring.Names{Parts: appParts(metas, m.HQ.AppID), SubdomainHost: subdomainHost}
	for i, stage := range m.Stages {
		if _, running := live[stage.Hostname]; running {
			continue
		}
		calls := stageCalls(body, pool, stage, names, nil)
		for _, name := range slices.Sorted(maps.Keys(calls)) {
			stages[i].ServiceEnvs = append(stages[i].ServiceEnvs, bundle.ProjectEnvVar{Key: name, Value: calls[name]})
		}
	}
}

// mainStageCalls are, by stage, the stageCalls of the plan's parts whose stages
// this birth imports to run main's code at once: main holds every setup, so no
// Draft and no recipe brings their calls, and the first build would run without
// them. Each is written for this project: the public address of a part born
// beside it is spelled out, since that part's own subdomain variable exists only
// after its first deploy. None for a main with no code of its own. A read that
// failed is answered as one: a stage is imported once, so a call it left out
// would stay out.
func (b *pooledBirth) mainStageCalls(ctx context.Context, parts []pooledPlanPart, live map[string]*platform.ServiceStack) (map[string]map[string]string, error) {
	body := b.main.zeropsYaml
	if body == "" {
		return map[string]map[string]string{}, nil
	}
	metas, err := workflow.ListServiceMetas(b.d.batch.stateDir)
	if err != nil {
		return nil, fmt.Errorf("read this Mate's parts: %w", err)
	}
	project, err := b.d.batch.client.GetProject(ctx, b.d.batch.projectID)
	if err != nil {
		return nil, fmt.Errorf("read the project: %w", err)
	}
	services := make([]platform.ServiceStack, 0, len(live))
	for _, hostname := range slices.Sorted(maps.Keys(live)) {
		services = append(services, *live[hostname])
	}
	names := wiring.Names{Parts: appParts(metas, b.appID),
		SubdomainHost: ops.ProjectSubdomainHost(ctx, b.d.batch.client, project.SubdomainHost, services)}
	place := wiring.Place{Rows: map[string]wiring.Row{}}
	for _, p := range parts {
		if !slices.Contains(names.Parts, p.stage) {
			names.Parts = append(names.Parts, p.stage)
		}
		row := wiring.Row{Host: p.stage, Addresses: map[int]string{}}
		for _, port := range ops.SetupHTTPPorts(body, p.part, p.stageType) {
			if address := ops.BuildSubdomainURL(p.stage, names.SubdomainHost, port); address != "" {
				row.Addresses[port] = address
			}
		}
		place.Rows[p.stage] = row
	}
	out := map[string]map[string]string{}
	for _, p := range parts {
		calls := stageCalls(body, p.pool, topology.StageRef{Hostname: p.stage, SetupName: p.part}, names, nil)
		for name, value := range calls {
			calls[name] = names.Wire(value, place)
		}
		out[p.stage] = calls
	}
	return out, nil
}

// appParts are the hostnames of the main's previews of app's pairs.
func appParts(metas []*workflow.ServiceMeta, app string) []string {
	var parts []string
	for _, meta := range metas {
		if meta.HQ != nil && meta.HQ.AppID == app {
			parts = append(parts, meta.StageHostnames()...)
		}
	}
	return parts
}

// calls are the stageCalls of part, whose main's preview the project does not
// run yet, in the zerops.yaml its copy runs (from), wired; tier is the one it is
// born by, "" for an app whose recipe has none yet.
func (p *previewValues) calls(ctx context.Context, part hq.PreviewPart, from hq.BuildRepo, tier, subdomainHost string, wire func(string) string) ([]ops.PreviewVaultValue, error) {
	body, err := p.zeropsYaml(ctx, from)
	if err != nil || body == "" {
		return nil, err
	}
	pairs, _, err := ops.TierServiceVariablesToAdd(tier, part.Part, nil, nil)
	if err != nil {
		return nil, err
	}
	own := map[string]string{}
	for _, pair := range pairs {
		key, value, _ := strings.Cut(pair, "=")
		own[key] = value
	}
	at := topology.StageRef{Hostname: part.Part, SetupName: part.Setup}
	calls := stageCalls(body, p.poolSetups[part.Part], at, wiring.Names{Parts: p.parts, SubdomainHost: subdomainHost}, own)
	var out []ops.PreviewVaultValue
	for _, name := range slices.Sorted(maps.Keys(calls)) {
		out = append(out, ops.PreviewVaultValue{Key: name, Value: wire(calls[name])})
	}
	return out, nil
}

// sharedCalls are the project's variables that point at a part the change's
// previews run, each at that part's preview: a service's own variable beats the
// project's of the same name, whose value stays at main's previews. given are
// the names the preview's setup or service gives already.
func (p *previewValues) sharedCalls(ctx context.Context, given map[string]bool, wire func(string) string) ([]ops.PreviewVaultValue, error) {
	rows, err := p.projectVars(ctx)
	if err != nil {
		return nil, err
	}
	var out []ops.PreviewVaultValue
	for _, row := range rows {
		if row.IsSystem() || given[row.Key] || strings.HasPrefix(row.Key, "ZCP_") {
			continue
		}
		if value := wire(row.Content); value != row.Content {
			out = append(out, ops.PreviewVaultValue{Key: row.Key, Value: value, Sensitive: row.Sensitive})
		}
	}
	slices.SortFunc(out, func(a, b ops.PreviewVaultValue) int { return cmp.Compare(a.Key, b.Key) })
	return out, nil
}

// projectVars are the project's variables, read once.
func (p *previewValues) projectVars(ctx context.Context) ([]inventory.ProjectEnvVar, error) {
	if p.project == nil {
		rows, err := inventory.FetchProjectEnvs(ctx, p.d.client, p.d.rt.ProjectID)
		if err != nil {
			return nil, err
		}
		p.project = append([]inventory.ProjectEnvVar{}, rows...)
	}
	return p.project, nil
}
