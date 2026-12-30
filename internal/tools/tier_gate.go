package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

type tierGate struct {
	hqc                                 hq.Client
	report                              hq.ServiceNeeds
	client                              platform.Client
	rt                                  runtime.Info
	project, stateDir, yaml             string
	live                                map[string]*platform.ServiceStack
	services, utilities, parts, waiting []string
	allowed                             map[string]string
}

func tierLive(services []platform.ServiceStack) map[string]*platform.ServiceStack {
	live := make(map[string]*platform.ServiceStack, len(services))
	for i := range services {
		live[services[i].Name] = &services[i]
	}
	return live
}

func (g *tierGate) check(ctx context.Context, src standupSource, read hq.MateRead) error {
	if len(g.live) == 0 {
		return errors.New("Zerops listed no services in the Mate's project")
	}
	if src.head == "" {
		return errors.New("HQ did not name the recipe commit")
	}
	g.yaml = src.tierYAML
	g.report = hq.ServiceNeeds{Application: src.appID, Recipe: src.head}
	managed, utilities, err := tierServices(g.yaml)
	if err != nil {
		return err
	}
	g.services, g.utilities = slices.Concat(managed, utilities), utilities
	for _, p := range src.tier.Pairs {
		g.parts = append(g.parts, pooledServicesToImport(p, g.live)...)
	}
	missing := slices.DeleteFunc(slices.Clone(g.services), func(host string) bool { return g.live[host] != nil })
	if len(g.parts) == 0 && len(missing) > 0 {
		deploy, err := g.needsDeploy(ctx, src.tier, read)
		if err != nil {
			return err
		}
		if !deploy {
			missing = nil
		}
	}
	g.report.Needs = slices.Concat(missing, g.parts)
	slices.Sort(g.report.Needs)
	g.report.Needs = slices.Compact(g.report.Needs)
	g.allowed = map[string]string{}
	if len(g.report.Needs) > 0 {
		asks, err := g.hqc.Services(ctx, g.report)
		if err != nil {
			return fmt.Errorf("ask HQ about missing services: %w", err)
		}
		for _, ask := range asks {
			if ask.Answer == "create" {
				g.allowed[ask.Hostname] = ask.ID
			} else {
				g.waiting = append(g.waiting, ask.Hostname)
			}
		}
	}
	return g.record(ctx)
}

func (g *tierGate) needsDeploy(ctx context.Context, tier workflow.MateTier, read hq.MateRead) (bool, error) {
	for _, pair := range tier.Pairs {
		for _, stage := range pair.Stages {
			svc := g.live[stage.Hostname]
			if svc == nil {
				continue
			}
			if !svc.HasDeployedCode() {
				return true, nil
			}
			repo, err := read.Repo(pair.RepoName)
			if err != nil {
				return false, err
			}
			if repo == nil {
				return false, fmt.Errorf("HQ did not name the repository %s", pair.RepoName)
			}
			target := repo.Stage()
			if target == "" {
				continue
			}
			running, err := ops.RunningVersion(ctx, g.client, g.project, svc)
			if err != nil {
				return false, err
			}
			if !topology.VersionBuiltFrom(running.Name, target) {
				return true, nil
			}
		}
	}
	return false, nil
}

func (g *tierGate) leaves(p workflow.MateTierPair) bool {
	return p.DevPool && slices.ContainsFunc(pairHosts(p), func(name string) bool { return slices.Contains(g.waiting, name) })
}

func (g *tierGate) permitsPart() bool {
	return slices.ContainsFunc(g.parts, func(host string) bool { return g.allowed[host] != "" })
}

func (g *tierGate) addProject(ctx context.Context) ([]string, error) {
	client := gaining(g.client, g.stateDir, slices.Collect(maps.Keys(g.live)))
	keys, err := ops.AddTierProjectVariables(ctx, client, g.project, g.yaml)
	var lines []string
	if len(keys) > 0 {
		lines = append(lines, "added project variables "+strings.Join(keys, ", "))
	}
	return lines, err
}

func (g *tierGate) create(ctx context.Context) ([]string, error) {
	if len(g.allowed) == 0 {
		return nil, nil
	}
	lines, err := g.addProject(ctx)
	if err != nil {
		return lines, err
	}
	var hosts []string
	for _, host := range g.services {
		if g.allowed[host] != "" {
			hosts = append(hosts, host)
		}
	}
	created, err := g.addTierServices(ctx, hosts)
	if len(created) == 0 {
		return lines, err
	}
	lines = append(lines, "created "+strings.Join(created, ", ")+" from the tier")
	if err != nil {
		return lines, err
	}
	if err := g.relist(ctx); err != nil {
		return lines, err
	}
	for _, host := range created {
		if g.live[host] == nil {
			return lines, fmt.Errorf("Zerops accepted %s but does not list it yet", host)
		}
	}
	return lines, nil
}

func (g *tierGate) failed(ctx context.Context, host string, cause error) error {
	why := []rune(platform.WordsOf(cause))
	report := g.report
	report.Failed = []hq.ServiceFailure{{Ask: g.allowed[host], Why: string(why[:min(len(why), 500)])}}
	if _, err := g.hqc.Services(ctx, report); err != nil {
		return fmt.Errorf("report the failed creation of %s: %w", host, err)
	}
	delete(g.allowed, host)
	g.waiting = append(g.waiting, host)
	return g.record(ctx)
}

func mainWaitWords(hosts []string) string {
	return fmt.Sprintf("Main's preview keeps its previous version until the person allows %s under Needs you. Leave creation and repair for main to Mate.", strings.Join(hosts, ", "))
}

const awaitedServicesFile = "awaited-services.json"

// Only HQ decides what the Mate may create.
func awaitedServices(stateDir string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(stateDir, hqStateDir, awaitedServicesFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var hosts []string
	if err == nil {
		err = json.Unmarshal(data, &hosts)
	}
	if err != nil {
		return nil, fmt.Errorf("read awaited services: %w", err)
	}
	return hosts, nil
}

func clearServiceWait(ctx context.Context, d devGitDeps) mainsEnd {
	g := tierGate{stateDir: d.stateDir, rt: d.rt}
	if err := g.record(ctx); err != nil {
		return mainsEnd{lines: []string{err.Error()}}
	}
	return mainsEnd{}
}

func (g *tierGate) record(ctx context.Context) error {
	path := filepath.Join(g.stateDir, hqStateDir, awaitedServicesFile)
	slices.Sort(g.waiting)
	hosts := slices.Concat(g.waiting, slices.Collect(maps.Keys(g.allowed)))
	slices.Sort(hosts)
	if previous, err := awaitedServices(g.stateDir); err == nil && slices.Equal(previous, hosts) {
		return nil
	}
	if len(hosts) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("clear awaited services: %w", err)
		}
	} else if err := writeAwaitedServices(path, hosts); err != nil {
		return err
	}
	if g.rt.MateEnabled {
		publishServiceWait(ctx, g.stateDir)
	}
	return nil
}

func writeAwaitedServices(path string, hosts []string) error {
	data, err := json.Marshal(hosts)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "awaited-*.tmp")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Close()); err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("record awaited services: %w", err)
	}
	return nil
}
