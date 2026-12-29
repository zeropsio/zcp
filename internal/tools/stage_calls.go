package tools

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path"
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
// with them; the composer wires each tier's. metas are the project's pairs, and
// bodies the zerops.yaml files that declare the calls, the first one's first:
// the Draft's being handed over, then main's.
func giveStageCalls(stages []bundle.GroupStage, m *workflow.ServiceMeta, metas []*workflow.ServiceMeta, live map[string]ops.ServiceInfo, bodies []string, pool, subdomainHost string) {
	if !m.DevIsPool() {
		return
	}
	names := wiring.Names{Parts: appParts(metas, m.HQ.AppID), SubdomainHost: subdomainHost}
	for i, stage := range m.Stages {
		if _, running := live[stage.Hostname]; running {
			continue
		}
		calls := map[string]string{}
		for _, body := range bodies {
			maps.Copy(calls, stageCalls(body, pool, stage, names, calls))
		}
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
	names, place, _, err := b.whereParts(ctx, parts, live, body)
	if err != nil {
		return nil, err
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

// whereParts are the names of the application's parts, the plan's included, and
// where each of the plan's is in this project once body, their main, runs
// there. metas are this Mate's pairs.
func (b *pooledBirth) whereParts(ctx context.Context, parts []pooledPlanPart, live map[string]*platform.ServiceStack, body string) (names wiring.Names, place wiring.Place, metas []*workflow.ServiceMeta, err error) {
	if metas, err = workflow.ListServiceMetas(b.d.batch.stateDir); err != nil {
		return names, place, nil, fmt.Errorf("read this Mate's parts: %w", err)
	}
	project, err := b.d.batch.client.GetProject(ctx, b.d.batch.projectID)
	if err != nil {
		return names, place, nil, fmt.Errorf("read the project: %w", err)
	}
	services := make([]platform.ServiceStack, 0, len(live))
	for _, hostname := range slices.Sorted(maps.Keys(live)) {
		services = append(services, *live[hostname])
	}
	names = wiring.Names{Parts: appParts(metas, b.appID),
		SubdomainHost: ops.ProjectSubdomainHost(ctx, b.d.batch.client, project.SubdomainHost, services)}
	place = wiring.Place{Rows: map[string]wiring.Row{}}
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
	return names, place, metas, nil
}

// callNewParts gives each stage of the application that runs already the calls
// of the plan's parts its pool's setup on main declares: it was born before
// them, when they pointed at no part. The stage's code is then built again,
// since a build may read them too; the record of what it gained restarts it
// where that build does not come. A name the stage or the project holds stays
// as it is. It answers what the plan's answer says of it, "" for nothing: the
// parts stand by then, so a call left out is named and never fails the plan.
func (b *pooledBirth) callNewParts(ctx context.Context, parts []pooledPlanPart, setup recipeRepoSetup, repository string) string {
	if b.draft != nil || b.main.zeropsYaml == "" {
		return ""
	}
	unread := func(err error) string {
		return fmt.Sprintf(" Whether a part that ran before calls the new ones is not known (%v): compare what its dev pool's setup in zerops.yaml declares with its stage's variables, and set what is missing with zerops_env.", err)
	}
	live, err := b.d.liveServices(ctx)
	if err != nil {
		return unread(err)
	}
	names, place, metas, err := b.whereParts(ctx, parts, live, b.main.zeropsYaml)
	if err != nil {
		return unread(err)
	}
	shared, err := inventory.FetchProjectEnvs(ctx, b.d.batch.client, b.d.batch.projectID)
	if err != nil {
		return unread(err)
	}
	var said strings.Builder
	for _, m := range metas {
		if m.HQ == nil || m.HQ.AppID != b.appID || !m.DevIsPool() {
			continue
		}
		body := b.main.zeropsYaml
		if m.HQ.Repo != repository {
			held, err := setup(ctx, m.HQ.Repo)
			if err != nil {
				said.WriteString(unread(err))
				continue
			}
			body = held.ZeropsYAML
		}
		for _, stage := range m.Stages {
			svc := live[stage.Hostname]
			if svc == nil || slices.ContainsFunc(parts, func(p pooledPlanPart) bool { return p.stage == stage.Hostname }) {
				continue
			}
			held, err := ops.FetchServiceEnv(ctx, b.d.batch.client, svc.ID)
			if err != nil {
				said.WriteString(unread(err))
				continue
			}
			own := map[string]string{}
			for _, v := range held {
				own[v.Key] = v.Content
			}
			calls := stageCalls(body, cmp.Or(m.PrimarySetupName, m.Hostname), stage, names, own)
			maps.DeleteFunc(calls, func(name, value string) bool {
				return !slices.ContainsFunc(names.PointsAt(value), func(part string) bool { _, planned := place.Rows[part]; return planned }) ||
					slices.ContainsFunc(shared, func(v platform.ProjectEnvVar) bool { return v.Key == name })
			})
			if len(calls) == 0 {
				continue
			}
			pairs := make([]string, 0, len(calls))
			for _, name := range slices.Sorted(maps.Keys(calls)) {
				pairs = append(pairs, name+"="+names.Wire(calls[name], place))
			}
			said.WriteString(b.giveCalls(ctx, svc, stage.SetupName, b.appID+"/"+m.HQ.Repo, pairs))
		}
	}
	return said.String()
}

// giveCalls stores pairs on the stage svc and builds the commit it runs again,
// and answers what the plan's answer says of it: "" when it holds each by now.
func (b *pooledBirth) giveCalls(ctx context.Context, svc *platform.ServiceStack, setup, repository string, pairs []string) string {
	d, client := b.d, b.d.batch.client
	b.progress.say("giving " + svc.Name + " its calls of the new parts")
	stored, err := ops.AddServiceVariables(ctx, gaining(client, d.batch.stateDir, []string{svc.Name}), d.batch.projectID, svc.Name, pairs)
	if err != nil {
		return fmt.Sprintf(" %s does not reach the new parts yet (%v): set %s on it with zerops_env.", svc.Name, err, strings.Join(pairs, ", "))
	}
	if len(stored) == 0 {
		return ""
	}
	named := strings.Join(stored, ", ")
	if !svc.HasDeployedCode() {
		return fmt.Sprintf(" %s has the variables that reach the new parts now: %s.", svc.Name, named)
	}
	commit, err := b.buildAgain(ctx, svc, setup, repository)
	if err != nil || commit == "" {
		why := ""
		if err != nil {
			why = fmt.Sprintf(" (%v)", err)
		}
		return fmt.Sprintf(" %s has the variables that reach the new parts now, %s, and its code is not built with them yet%s: deploy it again.", svc.Name, named, why)
	}
	return fmt.Sprintf(" %s, which ran before the new parts, has the variables that reach them now, %s, and its code is being built again with them.", svc.Name, named)
}

// buildAgain deploys the commit svc runs once more, after any deploy of it under
// way, and answers that commit: "" for a version no commit names and for one a
// person put back over a newer one, whose build would read as main's.
func (b *pooledBirth) buildAgain(ctx context.Context, svc *platform.ServiceStack, setup, repository string) (commit string, err error) {
	d, client := b.d, b.d.batch.client
	if err := ops.PrepareDeploy(ctx, client, d.batch.projectID, svc, true); err != nil {
		return "", fmt.Errorf("prepare the build: %w", err)
	}
	// What it runs is read after that wait, so a newer main is never replaced.
	if svc, err = client.GetService(ctx, svc.ID); err != nil {
		return "", fmt.Errorf("read what it runs: %w", err)
	}
	runs, err := ops.RunningVersion(ctx, client, d.batch.projectID, svc)
	if err != nil {
		return "", fmt.Errorf("read what it runs: %w", err)
	}
	versions, err := client.ListServiceAppVersions(ctx, svc.ID)
	if err != nil {
		return "", fmt.Errorf("read its versions: %w", err)
	}
	newest := true
	for _, v := range versions { // newest first
		if v.ID == runs.ID {
			break
		}
		newest = newest && !v.Status.Is(platform.BuildStatusBackup)
	}
	if !newest {
		return "", nil
	}
	var heads map[string][]string
	if topology.VersionShortCommit(runs.Name) != "" && d.identity != nil {
		heads = mainHeads(d.identity().ReadMate(hq.MatePartRepos))
	}
	if commit = (mateRunsRead{heads: heads}).builtFrom(runs.Name, path.Base(repository), nil); commit == "" {
		return "", nil
	}
	_, err = ops.CommitDeploy(ctx, client, d.source, ops.CommitDeployRequest{
		ServiceID: svc.ID, Hostname: svc.Name, Setup: setup, Repository: repository, Commit: commit,
		Over: &runs.ID,
	})
	return commit, err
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
		if value, moved := sharedAt(row, wire); moved && !given[row.Key] {
			out = append(out, ops.PreviewVaultValue{Key: row.Key, Value: value, Sensitive: row.Sensitive})
		}
	}
	slices.SortFunc(out, func(a, b ops.PreviewVaultValue) int { return cmp.Compare(a.Key, b.Key) })
	return out, nil
}

// sharedAt is the project's variable row at the change's previews, and whether
// it differs there.
func sharedAt(row inventory.ProjectEnvVar, wire func(string) string) (string, bool) {
	if row.IsSystem() || strings.HasPrefix(row.Key, "ZCP_") {
		return row.Content, false
	}
	value := wire(row.Content)
	return value, value != row.Content
}

// sharedInBuild are, by name, the project's variables a preview's build has
// main's value of (ops.WirePreviewSetup), each at the change's previews; a
// secret is not written into a setup.
func (r *previewRun) sharedInBuild(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	if r.values == nil {
		return out, nil
	}
	rows, err := r.values.projectVars(ctx)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if value, moved := sharedAt(row, r.wire); moved && !row.Sensitive {
			out[row.Key] = value
		}
	}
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
