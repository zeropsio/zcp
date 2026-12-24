package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// A managed service a merged Draft brought (draftValues) is in main's AI Agent
// tier, which a new Mate is made from. A Mate made before the merge gets it
// from here, before main's code that reads it is deployed in its project
// (docs/spec-mate.md §2.8e). It is given only the services the tier gained
// since this Mate last took it: one its agent or a person deleted here since
// is theirs to bring back.

// tierServicesFile keeps, beside the other records of HQ's state, the managed
// services of the tier this Mate last took.
const tierServicesFile = "tier-services.json"

// tierManagedServices are the managed services a tier lists, a code volume
// left out: zcp sets up none (docs/spec-mate.md §2.8a.4a).
func tierManagedServices(tierYAML string) ([]string, error) {
	var doc struct {
		Services []struct {
			Hostname     string `yaml:"hostname"`
			Type         string `yaml:"type"`
			BuildFromGit any    `yaml:"buildFromGit"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(tierYAML), &doc); err != nil {
		return nil, fmt.Errorf("read the tier: %w", err)
	}
	hosts := []string{}
	for _, svc := range doc.Services {
		if svc.BuildFromGit == nil && topology.IsManagedService(svc.Type) && !topology.IsLocalStorageType(svc.Type) {
			hosts = append(hosts, strings.TrimSpace(svc.Hostname))
		}
	}
	slices.Sort(hosts)
	return hosts, nil
}

// addTierServices creates the managed services the tier gained since this Mate
// last took it and the project lacks, waits until they run, and names them.
// The first tier a Mate takes is the one it was made from, or the one it stood
// at when zcp began to keep this record: it creates none. A Mate that saw its
// application without a recipe has a record already (standsOnNoTier).
func addTierServices(ctx context.Context, client platform.Client, projectID, stateDir, bearerOn, tierYAML string) ([]string, error) {
	listed, err := tierManagedServices(tierYAML)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(stateDir, hqStateDir, tierServicesFile)
	var taken []string
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, writeTierServices(path, listed)
	case err != nil:
		return nil, fmt.Errorf("read the services this Mate took from the recipe: %w", err)
	}
	if err := json.Unmarshal(data, &taken); err != nil {
		return nil, fmt.Errorf("read the services this Mate took from the recipe (%s): %w", path, err)
	}
	if slices.Equal(listed, taken) {
		return nil, nil
	}
	live, err := ops.ListProjectServicesDirect(ctx, client, projectID)
	if err != nil {
		return nil, fmt.Errorf("read the project's services: %w", err)
	}
	gained := slices.DeleteFunc(slices.Clone(listed), func(host string) bool {
		return slices.Contains(taken, host) || slices.ContainsFunc(live, func(svc platform.ServiceStack) bool { return svc.Name == host })
	})
	if len(gained) > 0 {
		if err := importTierServices(ctx, client, projectID, bearerOn, tierYAML, gained); err != nil {
			return nil, fmt.Errorf("create %s: %w", strings.Join(gained, ", "), err)
		}
	}
	// One an earlier try created may not run yet: until it does the tier is
	// not taken, so main's code that reads it waits.
	for _, svc := range live {
		if slices.Contains(listed, svc.Name) && !slices.Contains(taken, svc.Name) && svc.Status.Settling() {
			return nil, fmt.Errorf("%s does not run yet (%s)", svc.Name, svc.Status)
		}
	}
	return gained, writeTierServices(path, listed)
}

// standsOnNoTier records that this Mate took no service of the recipe while its
// application has none, so the first tier another Mate's work brings to main
// gives it that tier's services; a Mate that took one keeps its record.
func standsOnNoTier(stateDir string) error {
	path := filepath.Join(stateDir, hqStateDir, tierServicesFile)
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return writeTierServices(path, []string{})
}

// importTierServices imports hosts as the tier writes them and waits until
// each runs.
func importTierServices(ctx context.Context, client platform.Client, projectID, bearerOn, tierYAML string, hosts []string) error {
	content, err := ops.TierServicesImport(tierYAML, hosts)
	if err != nil {
		return err
	}
	result, err := ops.Import(ctx, client, projectID, content, "", false, bearerOn)
	if err != nil {
		return err
	}
	processes := make([]string, 0, len(result.Processes))
	for _, p := range result.Processes {
		processes = append(processes, p.ProcessID)
	}
	if len(processes) == 0 {
		return nil
	}
	waited, err := ops.WaitProcesses(ctx, client, processes, nil)
	if err != nil {
		return err
	}
	if waited.TimedOut {
		return errors.New("still being created when the wait ended")
	}
	for _, p := range waited.Processes {
		if ops.ProcessOutcomeOf(p.Status) == ops.ProcessFailed {
			return fmt.Errorf("process %s ended %s", p.ProcessID, p.Status)
		}
	}
	return nil
}

// writeTierServices records hosts whole: written beside and renamed over, so
// a reader never sees half of it.
func writeTierServices(path string, hosts []string) error {
	data, err := json.Marshal(hosts)
	if err != nil {
		return fmt.Errorf("record the recipe's services: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("record the recipe's services: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("record the recipe's services: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("record the recipe's services: %w", err)
	}
	return nil
}
