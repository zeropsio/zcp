package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/platform/watch"
	"github.com/zeropsio/zcp/internal/topology"
)

// tierServiceWait bounds the wait for a service another run or an earlier try
// created.
const tierServiceWait = 5 * time.Minute

// tierServices are the managed services a tier lists, a code volume left out:
// zcp sets up none (docs/spec-mate.md §2.8a.4a), and its utilities, the services
// the platform builds from a public repository.
func tierServices(tierYAML string) (managed, utilities []string, err error) {
	var doc struct {
		Services []struct {
			Hostname     string `yaml:"hostname"`
			Type         string `yaml:"type"`
			BuildFromGit any    `yaml:"buildFromGit"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(tierYAML), &doc); err != nil {
		return nil, nil, fmt.Errorf("read the tier: %w", err)
	}
	managed, utilities = []string{}, []string{}
	for _, svc := range doc.Services {
		build, _ := svc.BuildFromGit.(string)
		switch host := strings.TrimSpace(svc.Hostname); {
		case topology.IsPublicGitHost(build):
			utilities = append(utilities, host)
		case svc.BuildFromGit == nil && topology.IsManagedService(svc.Type) && !topology.IsLocalStorageType(svc.Type):
			managed = append(managed, host)
		}
	}
	slices.Sort(managed)
	slices.Sort(utilities)
	return managed, utilities, nil
}

// Each import spends only the permission for its own hostname.
func (g *tierGate) addTierServices(ctx context.Context, hosts []string) ([]string, error) {
	var created []string
	var lost error
	for _, host := range hosts {
		if g.live[host] != nil {
			delete(g.allowed, host)
			continue
		}
		processes, err := importTierServices(ctx, g.client, g.project, bearerService(g.rt), g.yaml, []string{host})
		if err != nil {
			// Another run may have created it, or Zerops may have lost the answer.
			if readErr := g.relist(ctx); readErr != nil {
				return created, readErr
			}
			if _, present := g.live[host]; present {
				delete(g.allowed, host)
				continue
			}
		} else {
			var failed bool
			failed, err = waitTierImport(ctx, g.client, processes)
			if err == nil {
				delete(g.allowed, host)
				created = append(created, host)
				continue
			}
			if !failed {
				lost = errors.Join(lost, err)
				continue
			}
		}
		if unanswered(err) {
			lost = errors.Join(lost, fmt.Errorf("create %s: %w", host, err))
			continue
		}
		if err := g.failed(ctx, host, err); err != nil {
			return created, err
		}
	}
	return created, errors.Join(lost, g.record(ctx))
}

func (g *tierGate) relist(ctx context.Context) error {
	live, err := ops.ListProjectServicesDirect(ctx, g.client, g.project)
	if err != nil {
		return fmt.Errorf("read the project's services: %w", err)
	}
	if len(live) == 0 {
		return errors.New("Zerops listed no services in the Mate's project")
	}
	g.live = tierLive(live)
	return nil
}

// An import beside this run can still be building when its name first appears.
func (g *tierGate) waitServices(ctx context.Context) error {
	seen := slices.DeleteFunc(slices.Clone(g.services), func(host string) bool { return g.live[host] == nil })
	for start := time.Now(); ; {
		building, err := firstBuilds(ctx, g.client, g.project, g.live, g.utilities)
		if err != nil {
			return err
		}
		var pending string
		for _, host := range g.services {
			svc := g.live[host]
			if svc == nil {
				continue
			}
			ended := slices.Contains(g.utilities, host) && svc.Status.Is(platform.ServiceStatusReadyToDeploy) && len(building[svc.Name]) == 0
			if !ended && svc.Status.Settling() {
				pending = host
				break
			}
		}
		if pending == "" {
			return nil
		}
		if time.Since(start) > tierServiceWait {
			return fmt.Errorf("%s does not run yet (%s)", pending, g.live[pending].Status)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(watch.LookPause(time.Since(start))):
		}
		if err := g.relist(ctx); err != nil {
			if ctx.Err() != nil || platform.ClassOf(err) != platform.ClassUnreachable {
				return err
			}
		} else if i := slices.IndexFunc(seen, func(host string) bool { return g.live[host] == nil }); i >= 0 {
			return fmt.Errorf("%s disappeared while being created", seen[i])
		}
	}
}

// firstBuilds is what still runs on each of utilities that is ready to deploy:
// a service has that status through its first build and after one that failed.
func firstBuilds(ctx context.Context, client platform.Client, projectID string, live map[string]*platform.ServiceStack, utilities []string) (map[string][]ops.LiveOp, error) {
	hosts := map[string]string{}
	for _, svc := range live {
		if slices.Contains(utilities, svc.Name) && svc.Status.Is(platform.ServiceStatusReadyToDeploy) {
			hosts[svc.ID] = svc.Name
		}
	}
	if len(hosts) == 0 {
		return map[string][]ops.LiveOp{}, nil
	}
	building, err := ops.ProjectActivity(ctx, client, projectID, hosts)
	if err != nil {
		return nil, fmt.Errorf("read what runs in the project: %w", err)
	}
	return building, nil
}

// importTierServices imports hosts as the tier writes them and names the
// processes that create them.
func importTierServices(ctx context.Context, client platform.Client, projectID, bearerOn, tierYAML string, hosts []string) (processes []string, err error) {
	content, err := ops.TierServicesImport(tierYAML, hosts)
	if err != nil {
		return nil, err
	}
	result, err := ops.Import(ctx, client, projectID, content, "", bearerOn)
	if err != nil {
		return nil, err
	}
	for _, p := range result.Processes {
		processes = append(processes, p.ProcessID)
	}
	return processes, nil
}

// waitTierImport waits until the import's processes ended.
func waitTierImport(ctx context.Context, client platform.Client, processes []string) (bool, error) {
	if len(processes) == 0 {
		return false, nil
	}
	waited, err := ops.WaitProcesses(ctx, client, processes, nil)
	if err != nil {
		return false, err
	}
	if waited.TimedOut {
		return false, context.DeadlineExceeded
	}
	for _, p := range waited.Processes {
		if ops.ProcessOutcomeOf(p.Status) == ops.ProcessFailed {
			if p.FailReason != nil && *p.FailReason != "" {
				return true, fmt.Errorf("process %s: %s", p.ProcessID, *p.FailReason)
			}
			return true, fmt.Errorf("process %s ended %s", p.ProcessID, p.Status)
		}
	}
	return false, nil
}
