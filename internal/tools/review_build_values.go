package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/ops/inventory"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/preprocess"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// previewValues reads the values of a build's parts (docs/spec-mate.md §2.8e
// What a change affects): the run and build lists of each part's stage and
// pool setups in the zerops.yaml of the commit its copy runs — a repository
// the build covers at its head merged onto its main, any other at its main —
// and its own vault values, the service variables of its main's preview and
// of its pool. A part whose main's preview comes with the merge (standsIn)
// has the variables its entry in the recipe repository gives that service
// (bornTier). Each zerops.yaml is read once per repository and commits, each service's
// variables once.
type previewValues struct {
	d   devGitDeps
	app string
	// recipe is the recipe repository at its main, with the change's head of
	// it where the change covers it; standsIn are the parts the project runs
	// no main's preview of, which the build stands one in for.
	recipe   hq.BuildRepo
	standsIn map[string]bool
	yaml     map[hq.BuildRepo]string
	// vault is each service's own variables by hostname, read through
	// services, the project's list read once.
	vault    map[string][]platform.ServiceEnvVar
	services []platform.ServiceStack
	// tiers is the AI Agent tier by the recipe repository's commit (agentTier).
	tiers map[string]string
	// pools names each part's pool, every repository's of the application,
	// and poolSetups the setup that pool deploys: a pair migrated onto a
	// pool keeps its dev setup's name (PrimarySetupName).
	pools, poolSetups map[string]string
	// parts are the main's previews of the application's pairs, and project
	// the project's variables (projectVars).
	parts   []string
	project []inventory.ProjectEnvVar
	// subdomainHost is the project's, which a part's address is written with.
	subdomainHost string
}

func newPreviewValues(d devGitDeps, app string, metas []*workflow.ServiceMeta) *previewValues {
	pools, setups := map[string]string{}, map[string]string{}
	for _, meta := range metas {
		if meta.DevIsPool() && meta.HQ != nil && meta.HQ.AppID == app && len(meta.Stages) > 0 {
			part := meta.Stages[0].Hostname
			pools[part], setups[part] = meta.Hostname, cmp.Or(meta.PrimarySetupName, meta.Hostname)
		}
	}
	return &previewValues{d: d, app: app, yaml: map[hq.BuildRepo]string{}, vault: map[string][]platform.ServiceEnvVar{},
		tiers: map[string]string{}, standsIn: map[string]bool{}, pools: pools, poolSetups: setups, parts: appParts(metas, app)}
}

// zeropsYaml is the zerops.yaml of r's repository at r.Main, with r.Head
// merged onto it when r names a head. A head that does not merge (a conflict,
// or a history that shares no commit with main), or a tree
// with no Zerops configuration, holds no values: the run fails its parts with
// that reason, so the take goes on.
func (p *previewValues) zeropsYaml(ctx context.Context, r hq.BuildRepo) (string, error) {
	if body, ok := p.yaml[r]; ok {
		return body, nil
	}
	source := ops.NewHQDeploySource(p.d.httpClient, hqIdentity(p.d.rt))
	if r.Head != "" {
		source = ops.NewHQPreviewDeploySource(p.d.httpClient, hqIdentity(p.d.rt), r.Main, r.Head)
	}
	opened, err := source.Open(ctx, p.app+"/"+r.Repo, r.Main)
	var conflict *ops.MergeConflictError
	var unconfigured *ops.MissingDeployConfigError
	var unrelated *ops.UnrelatedHistoryError
	if errors.As(err, &conflict) || errors.As(err, &unconfigured) || errors.As(err, &unrelated) {
		p.yaml[r] = ""
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("open %s: %w", r.Repo, err)
	}
	_ = opened.Archive.Close()
	p.yaml[r] = opened.ZeropsYaml
	return opened.ZeropsYaml, nil
}

// zeropsDoc is zeropsYaml parsed, with its text; nil for none.
func (p *previewValues) zeropsDoc(ctx context.Context, r hq.BuildRepo) (*ops.ZeropsYmlDoc, string, error) {
	body, err := p.zeropsYaml(ctx, r)
	if err != nil || body == "" {
		return nil, "", err
	}
	doc, err := ops.ParseZeropsYmlContent([]byte(body), "")
	if err != nil {
		return nil, body, fmt.Errorf("read %s at %s: %w", r.Repo, shortCommit(cmp.Or(r.Head, r.Main)), err)
	}
	return doc, body, nil
}

// projectServices is the project's services, read once with its subdomain host.
func (p *previewValues) projectServices(ctx context.Context) ([]platform.ServiceStack, error) {
	if p.services == nil {
		services, err := ops.ListProjectServicesDirect(ctx, p.d.client, p.d.rt.ProjectID)
		if err != nil {
			return nil, fmt.Errorf("read services: %w", err)
		}
		p.services = services
		if project, err := p.d.client.GetProject(ctx, p.d.rt.ProjectID); err == nil && project != nil {
			p.subdomainHost = project.SubdomainHost
		}
	}
	return p.services, nil
}

// serviceVault is hostname's own variables; none for a service the project
// does not hold.
func (p *previewValues) serviceVault(ctx context.Context, hostname string) ([]platform.ServiceEnvVar, error) {
	if rows, ok := p.vault[hostname]; ok || hostname == "" {
		return rows, nil
	}
	services, err := p.projectServices(ctx)
	if err != nil {
		return nil, err
	}
	var rows []platform.ServiceEnvVar
	if i := slices.IndexFunc(services, func(svc platform.ServiceStack) bool { return svc.Name == hostname }); i >= 0 {
		read, err := ops.FetchServiceUserEnvs(ctx, p.d.client, services[i].ID)
		if err != nil {
			return nil, fmt.Errorf("read the variables of %s: %w", hostname, err)
		}
		rows = read
	}
	p.vault[hostname] = rows
	return rows, nil
}

// bornTier is the AI Agent tier whose entry a main's preview the project does
// not run yet is born by: the one at a change's head of the recipe repository
// (recipe), else at its main, read giving a commit's; "" where neither has an
// entry for hostname. Stage's and Production's tiers are never read: their
// values are no other environment's.
func bornTier(ctx context.Context, recipe hq.BuildRepo, hostname string, read func(ctx context.Context, commit string) (string, error)) (string, error) {
	for _, commit := range []string{recipe.Head, recipe.Main} {
		if commit == "" {
			continue
		}
		if body, err := read(ctx, commit); err != nil || bundle.TierListsService(body, hostname) {
			return body, err
		}
	}
	return "", nil
}

// bornVariables are the variables hostname is born with (bornTier), a secret
// each environment draws as its tier writes it, and
// whether an entry names it.
func bornVariables(ctx context.Context, hqc hq.Client, app string, recipe hq.BuildRepo, hostname string) (rows []platform.ServiceEnvVar, entry bool, err error) {
	tier, err := bornTier(ctx, recipe, hostname, func(ctx context.Context, commit string) (string, error) { return agentTierAt(ctx, hqc, app, commit) })
	if err != nil || tier == "" {
		return nil, false, err
	}
	pairs, sensitive, err := ops.TierServiceVariablesToAdd(tier, hostname, nil, nil)
	if err != nil {
		return nil, false, err
	}
	for _, pair := range pairs {
		key, value, _ := strings.Cut(pair, "=")
		rows = append(rows, platform.ServiceEnvVar{Key: key, Content: value, Sensitive: sensitive[key]})
	}
	return rows, true, nil
}

// mergeTier is the AI Agent tier by which the change's merge gives part's
// stage its variables: the change's own at head, its head in the recipe
// repository, "" for none; of a part that stands in the one it is born by.
func (p *previewValues) mergeTier(ctx context.Context, part, head string) (string, error) {
	switch {
	case p.standsIn[part]:
		return bornTier(ctx, p.recipe, part, p.agentTier)
	case head == "":
		return "", nil
	}
	return p.agentTier(ctx, head)
}

// of is part's values read at from, each list's names kept apart.
func (p *previewValues) of(ctx context.Context, part hq.PreviewPart, from hq.BuildRepo) (ops.PartValues, error) {
	body, err := p.zeropsYaml(ctx, from)
	if err != nil {
		return ops.PartValues{Repo: part.Repo, Part: part.Part, Values: map[string]string{}}, err
	}
	return p.ofBody(ctx, part, body)
}

// ofBody is part's values with body the zerops.yaml its copy runs.
func (p *previewValues) ofBody(ctx context.Context, part hq.PreviewPart, body string) (ops.PartValues, error) {
	values := ops.PartValues{Repo: part.Repo, Part: part.Part, Values: map[string]string{}}
	pool := p.pools[part.Part]
	for _, setup := range []string{part.Setup, p.poolSetups[part.Part]} {
		if setup == "" || body == "" {
			continue
		}
		run, build, err := ops.SetupLists(body, setup)
		if err != nil {
			continue
		}
		for name, value := range run {
			values.Values[setup+" run "+name] = value
		}
		for name, value := range build {
			values.Values[setup+" build "+name] = value
		}
	}
	for _, host := range []string{part.Part, pool} {
		rows, err := p.serviceVault(ctx, host)
		if err != nil {
			return values, err
		}
		for _, row := range rows {
			if !row.IsSystem() && !row.Masked && !strings.HasPrefix(row.Key, "ZCP_") {
				values.Values[host+" vault "+row.Key] = row.Content
			}
		}
	}
	born, err := p.mergeTier(ctx, part.Part, "")
	if err != nil {
		return values, err
	}
	pairs, _, err := ops.TierServiceVariablesToAdd(born, part.Part, nil, nil)
	for _, pair := range pairs {
		key, value, _ := strings.Cut(pair, "=")
		values.Values[part.Part+" vault "+key] = value
	}
	return values, err
}

// affected is the build's part set out of every part of the application
// (all), read where each part's copy runs (mainOf: an uncovered
// repository's main): affectedBy with the repositories the build covers
// (repos) as the ones asked touches. A caller whose values could not all be
// read holds the build: the ones left out may point at more of the set.
func (p *previewValues) affected(ctx context.Context, all []hq.PreviewPart, repos []hq.BuildRepo, asked ops.Affecting, mainOf func(repo string) string) (out []hq.PreviewPart, unread []string, err error) {
	asked.Touched = make([]string, 0, len(repos))
	for _, r := range repos {
		asked.Touched = append(asked.Touched, r.Repo)
	}
	out, parts, err := p.affectedBy(ctx, all, asked, func(ctx context.Context, part hq.PreviewPart) (ops.PartValues, error) {
		return p.read(ctx, part, repos, mainOf)
	})
	if err != nil {
		return nil, nil, err
	}
	for _, part := range parts {
		if part.caller {
			return nil, nil, fmt.Errorf("part %s of repository %s calls the change, and its values could not be read: %w", part.part.Part, part.part.Repo, part.err)
		}
		unread = append(unread, part.line())
	}
	return out, unread, nil
}

// affectedBy is a change's part set out of every part of the application
// (all), a build's and a Draft's alike: its changed parts
// (ops.Affecting.Changed of in) and every part pointing
// into the set, each with its role and calls, each part's values as read
// gives them. A part alone in its application points at no other, so
// nothing is read for it. A changed part whose values cannot be read holds the
// change. Any other such part points where the values that were read point,
// and unread names it: another repository between its merge and its stand-up,
// or one failed read, wires nothing.
func (p *previewValues) affectedBy(ctx context.Context, all []hq.PreviewPart, in ops.Affecting, read func(context.Context, hq.PreviewPart) (ops.PartValues, error)) (out []hq.PreviewPart, unread []unreadPart, err error) {
	byPart := map[string]hq.PreviewPart{}
	for _, part := range all {
		byPart[part.Part] = part
		values := ops.PartValues{Repo: part.Repo, Part: part.Part}
		if len(all) > 1 {
			read, err := read(ctx, part)
			if err != nil {
				if in.Changed(hq.PartRef{Repo: part.Repo, Part: part.Part}) {
					return nil, nil, err
				}
				unread = append(unread, unreadPart{part: part, err: err})
			}
			values.Values = read.Values
		}
		in.Parts = append(in.Parts, values)
	}
	in.SubdomainHost = p.subdomainHost
	for _, a := range ops.AffectedParts(in) {
		part := byPart[a.Part]
		part.Role, part.Calls = topology.PreviewCaller, a.Calls
		if a.Changed {
			part.Role = topology.PreviewChanged
		}
		out = append(out, part)
		for i := range unread {
			unread[i].caller = unread[i].caller || unread[i].part.Part == a.Part
		}
	}
	return out, unread, nil
}

// unreadPart is a part outside a change's changed set with values that could not be read.
type unreadPart struct {
	part hq.PreviewPart
	err  error
	// caller: the values that were read already point into the set.
	caller bool
	// adds: the change may add the part (addedParts).
	adds bool
}

func (u unreadPart) line() string {
	return fmt.Sprintf("part %s of repository %s is not wired as a caller: its values could not be read (%v)", u.part.Part, u.part.Repo, u.err)
}

// read is part's values where its copy runs: its repository's head merged
// onto its main where the build covers it (repos), else its main (mainOf).
func (p *previewValues) read(ctx context.Context, part hq.PreviewPart, repos []hq.BuildRepo, mainOf func(repo string) string) (ops.PartValues, error) {
	from, covered := repoOf(repos, part.Repo)
	if !covered {
		from = hq.BuildRepo{Repo: part.Repo, Main: mainOf(part.Repo)}
	}
	if from.Main == "" {
		return ops.PartValues{}, fmt.Errorf("the main of %s is unknown", part.Repo)
	}
	return p.of(ctx, part, from)
}

// brought is what the change's merge brings part's stage, wired: the
// variables tier (mergeTier) writes on it and it lacks
// (ops.TierServiceVariablesToAdd, the rule by which the merge gives them out),
// own its own and setupKeys its setup's. A secret each environment draws anew
// is shared from the part's pool, where the agent set it; a part that stands
// in draws one its pool does not hold, as its birth does.
func (p *previewValues) brought(ctx context.Context, part, tier string, own []platform.ServiceEnvVar, setupKeys map[string]bool, wire func(string) string) ([]ops.PreviewVaultValue, error) {
	project, err := p.projectVars(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the project's variables: %w", err)
	}
	held, shared := slices.Collect(maps.Keys(setupKeys)), make([]string, 0, len(project))
	for _, row := range own {
		held = append(held, row.Key)
	}
	for _, row := range project {
		shared = append(shared, row.Key)
	}
	pairs, sensitive, err := ops.TierServiceVariablesToAdd(tier, part, held, shared)
	if err != nil || len(pairs) == 0 {
		return nil, err
	}
	pool := p.pools[part]
	poolRows, err := p.serviceVault(ctx, pool)
	if err != nil {
		return nil, err
	}
	var out []ops.PreviewVaultValue
	for _, pair := range pairs {
		key, value, _ := strings.Cut(pair, "=")
		if !strings.Contains(value, "<@") {
			out = append(out, ops.PreviewVaultValue{Key: key, Value: wire(value), Sensitive: sensitive[key]})
			continue
		}
		if slices.ContainsFunc(poolRows, func(row platform.ServiceEnvVar) bool { return row.Key == key }) {
			out = append(out, ops.PreviewVaultValue{Key: key, Value: "${" + pool + "_" + key + "}", Sensitive: true, Shared: true})
			continue
		}
		if p.standsIn[part] {
			drawn, err := preprocess.Batch(ctx, []string{key}, map[string]string{key: value})
			if err != nil {
				return nil, fmt.Errorf("draw %s of %s: %w", key, part, err)
			}
			out = append(out, ops.PreviewVaultValue{Key: key, Value: drawn[key], Sensitive: true, Drawn: true})
		}
	}
	return out, nil
}

// agentTier is the AI Agent tier the recipe repository holds at commit, ""
// for none, read once a commit.
func (p *previewValues) agentTier(ctx context.Context, commit string) (string, error) {
	if body, ok := p.tiers[commit]; ok {
		return body, nil
	}
	hqc, ok := openHQ(p.d.httpClient, p.d.rt)
	if !ok {
		return "", errors.New("read the change's environments: this Mate has no HQ to ask")
	}
	body, err := agentTierAt(ctx, hqc, p.app, commit)
	if err != nil {
		return "", err
	}
	p.tiers[commit] = body
	return body, nil
}

// agentTierAt is the AI Agent tier app's recipe repository holds at commit,
// "" for none.
func agentTierAt(ctx context.Context, hqc hq.Client, app, commit string) (string, error) {
	scratch, err := hqc.OpenScratch(ctx, app, hq.RecipeRepo)
	if err != nil {
		return "", fmt.Errorf("read the change's environments: %w", err)
	}
	defer scratch.Close()
	if err := scratch.FetchCommits(ctx, commit); err != nil {
		return "", fmt.Errorf("read the change's environments: %w", err)
	}
	body, _, err := scratch.File(ctx, commit, hq.RecipeTierPaths[hq.RecipeTierMate])
	if err != nil {
		return "", fmt.Errorf("read the change's environments: %w", err)
	}
	return body, nil
}

// runKeys is the names setup's run.envVariables gives at from, which beat a
// vault value of the same name; none for no file or a setup it lacks, whose
// part fails at its submit.
func (p *previewValues) runKeys(ctx context.Context, from hq.BuildRepo, setup string) (map[string]bool, error) {
	body, err := p.zeropsYaml(ctx, from)
	if err != nil {
		return nil, err
	}
	return bundle.SetupRunKeys(body, setup), nil
}
