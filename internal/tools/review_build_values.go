package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// previewValues reads the values of a build's parts (docs/spec-mate.md §2.8e
// What a change affects): the run and build lists of each part's stage and
// pool setups in the zerops.yaml of the commit its copy runs — a repository
// the build covers at its head merged onto its main, any other at its main —
// and its own vault values, the service variables of its main's preview and
// of its pool. Each zerops.yaml is read once per repository and commits, each
// service's variables once.
type previewValues struct {
	d    devGitDeps
	app  string
	yaml map[hq.BuildRepo]string
	// vault is each service's own variables by hostname, read through
	// services, the project's list read once.
	vault    map[string][]platform.ServiceEnvVar
	services []platform.ServiceStack
	// pools names each part's pool, every repository's of the application,
	// and poolSetups the setup that pool deploys: a pair migrated onto a
	// pool keeps its dev setup's name (PrimarySetupName).
	pools, poolSetups map[string]string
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
		pools: pools, poolSetups: setups}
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

// serviceVault is hostname's own variables; none for a service the project
// does not hold.
func (p *previewValues) serviceVault(ctx context.Context, hostname string) ([]platform.ServiceEnvVar, error) {
	if rows, ok := p.vault[hostname]; ok || hostname == "" {
		return rows, nil
	}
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
	var rows []platform.ServiceEnvVar
	if i := slices.IndexFunc(p.services, func(svc platform.ServiceStack) bool { return svc.Name == hostname }); i >= 0 {
		read, err := ops.FetchServiceUserEnvs(ctx, p.d.client, p.services[i].ID)
		if err != nil {
			return nil, fmt.Errorf("read the variables of %s: %w", hostname, err)
		}
		rows = read
	}
	p.vault[hostname] = rows
	return rows, nil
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
	return values, nil
}

// affected is the build's part set out of every part of the application
// (all), read where each part's copy runs (mainOf: an uncovered
// repository's main): affectedBy with the repositories the build covers
// (repos) as the touched ones.
func (p *previewValues) affected(ctx context.Context, all []hq.PreviewPart, repos []hq.BuildRepo, stated []hq.PartRef, mainOf func(repo string) string) (out []hq.PreviewPart, unread []string, err error) {
	touched := make([]string, 0, len(repos))
	for _, r := range repos {
		touched = append(touched, r.Repo)
	}
	return p.affectedBy(ctx, all, touched, stated, func(ctx context.Context, part hq.PreviewPart) (ops.PartValues, error) {
		return p.read(ctx, part, repos, mainOf)
	})
}

// affectedBy is a change's part set out of every part of the application
// (all), a build's and a Draft's alike: its changed parts
// (ops.Affecting.Changed over touched and stated) and every part pointing
// into the set, each with its role and calls, each part's values as read
// gives them. A part alone in its application points at no other, so
// nothing is read for it. A part outside the changed set whose values cannot
// be read points at nothing, and unread says so in a line naming it: another
// repository between its merge and its stand-up, or one failed read, never
// holds the change. A changed part that cannot be read does.
func (p *previewValues) affectedBy(ctx context.Context, all []hq.PreviewPart, touched []string, stated []hq.PartRef, read func(context.Context, hq.PreviewPart) (ops.PartValues, error)) (out []hq.PreviewPart, unread []string, err error) {
	in := ops.Affecting{Touched: touched, Stated: stated}
	byPart := map[string]hq.PreviewPart{}
	for _, part := range all {
		byPart[part.Part] = part
		values := ops.PartValues{Repo: part.Repo, Part: part.Part}
		if len(all) > 1 {
			read, err := read(ctx, part)
			switch {
			case err == nil:
				values = read
			case in.Changed(hq.PartRef{Repo: part.Repo, Part: part.Part}):
				return nil, nil, err
			default:
				unread = append(unread, fmt.Sprintf("part %s of repository %s is not wired as a caller: its values could not be read (%v)", part.Part, part.Repo, err))
			}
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
	}
	return out, unread, nil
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

// runKeys is the names setup's run.envVariables gives at from, which beat a
// vault value of the same name.
func (p *previewValues) runKeys(ctx context.Context, from hq.BuildRepo, setup string) (map[string]bool, error) {
	body, err := p.zeropsYaml(ctx, from)
	if err != nil {
		return nil, err
	}
	// No file, or a setup it lacks, names none: the part fails at its submit.
	run, _, _ := ops.SetupLists(body, setup)
	keys := make(map[string]bool, len(run))
	for name := range run {
		keys[name] = true
	}
	return keys, nil
}
