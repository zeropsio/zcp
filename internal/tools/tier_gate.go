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
		return errors.New("the Mate's project lists no services")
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
			if ask.Answer == hq.ServiceCreate {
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
			return lines, fmt.Errorf("%s was accepted but Zerops does not list it yet", host)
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

// serviceWait is what main waits for: a permission (Waiting) or a creation it has (Creating). Only HQ decides what
// the Mate may create. With both empty HQ has yet to hear that nothing is missing.
type serviceWait struct {
	Waiting  []string `json:"waiting"`
	Creating []string `json:"creating"`
}

// readServiceWait is nil where nothing was asked since HQ last heard that nothing is missing.
func readServiceWait(stateDir string) (*serviceWait, error) {
	data, err := os.ReadFile(filepath.Join(stateDir, hqStateDir, awaitedServicesFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil //nolint:nilnil // nothing asked is the third outcome of a read, distinct from unreadable
	}
	wait := &serviceWait{}
	if err == nil {
		err = json.Unmarshal(data, wait)
	}
	if err != nil {
		return nil, fmt.Errorf("read awaited services: %w", err)
	}
	return wait, nil
}

func awaitedServices(stateDir string) ([]string, error) {
	wait, err := readServiceWait(stateDir)
	if wait == nil || len(wait.Waiting)+len(wait.Creating) == 0 {
		return nil, err
	}
	hosts := slices.Concat(wait.Waiting, wait.Creating)
	slices.Sort(hosts)
	return hosts, nil
}

// awaitedPermissions leaves out what is being created: the person has answered it. HQ reads at most 50.
func awaitedPermissions(stateDir string) ([]string, error) {
	wait, err := readServiceWait(stateDir)
	if wait == nil {
		return nil, err
	}
	return wait.Waiting[:min(len(wait.Waiting), 50)], nil
}

func clearServiceWait(ctx context.Context, d devGitDeps) mainsEnd {
	g := tierGate{stateDir: d.stateDir, rt: d.rt}
	err := g.record(ctx)
	if err == nil {
		err = forgetServiceWait(d.stateDir)
	}
	if err != nil {
		return mainsEnd{lines: []string{err.Error()}}
	}
	return mainsEnd{}
}

// forgetServiceWait keeps what another run began to wait for since.
func forgetServiceWait(stateDir string) error {
	if hosts, err := awaitedServices(stateDir); err != nil || len(hosts) > 0 {
		return err
	}
	if err := os.Remove(filepath.Join(stateDir, hqStateDir, awaitedServicesFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear awaited services: %w", err)
	}
	return nil
}

func (g *tierGate) record(ctx context.Context) error {
	path := filepath.Join(g.stateDir, hqStateDir, awaitedServicesFile)
	slices.Sort(g.waiting)
	wait := serviceWait{Waiting: slices.Clone(g.waiting), Creating: slices.Sorted(maps.Keys(g.allowed))}
	previous, err := readServiceWait(g.stateDir)
	if err == nil {
		if previous == nil {
			if len(wait.Waiting)+len(wait.Creating) == 0 {
				return nil
			}
		} else if slices.Equal(previous.Waiting, wait.Waiting) && slices.Equal(previous.Creating, wait.Creating) {
			return nil
		}
	}
	if err := writeAwaitedServices(path, wait); err != nil {
		return err
	}
	if g.rt.MateEnabled {
		publishServiceWait(ctx, g.stateDir)
	}
	return nil
}

func writeAwaitedServices(path string, wait serviceWait) error {
	data, err := json.Marshal(wait)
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
