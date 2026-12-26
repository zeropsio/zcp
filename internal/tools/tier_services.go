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
	"time"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/platform/watch"
	"github.com/zeropsio/zcp/internal/topology"
)

// A service a merged Draft brought (draftValues), managed or built from a public
// repository, is in main's AI Agent tier, which a new Mate is made from. A Mate made before the merge gets it
// from here, before main's code that reads it is deployed in its project
// (docs/spec-mate.md §2.8e). It is given only the services the tier gained
// since this Mate last took it: one its agent or a person deleted here since
// is theirs to bring back.

// tierServicesFile keeps, beside the other records of HQ's state, the managed
// services of the tier this Mate last took.
const tierServicesFile = "tier-services.json"

// tierUtilitiesFile keeps the services built from a public repository the same
// way. A Mate that took a tier before zcp kept it holds the first file alone,
// and creates none of those that tier lists.
const tierUtilitiesFile = "tier-utilities.json"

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

// takenHosts is the record at path; kept is false where there is none.
func takenHosts(path string) (hosts []string, kept bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &hosts)
	}
	if err != nil {
		return nil, false, fmt.Errorf("read the services this Mate took from the recipe (%s): %w", path, err)
	}
	return hosts, true, nil
}

// addTierToProject gives the project the tier's variables it lacks, then the
// services it gained (addTierServices), and names both. The variables come
// first: a service reads them only as it starts, and one built from a public
// repository may need them; a variable naming a service not there yet is read
// by the stages, which are deployed or restarted after both.
func addTierToProject(ctx context.Context, client platform.Client, projectID, stateDir, bearerOn, tierYAML string) (keys, created []string, err error) {
	keys, err = ops.AddTierProjectVariables(ctx, client, projectID, tierYAML)
	if err != nil {
		return keys, nil, err
	}
	created, err = addTierServices(ctx, client, projectID, stateDir, bearerOn, tierYAML)
	return keys, created, err
}

// addTierServices creates the services the tier gained since this Mate
// last took it and the project lacks, waits until they run, and names them.
// The stand-up and the pass over main's previews may do so at once: a service
// the other one created is waited for like its own.
// The first tier a Mate takes is the one it was made from, or the one it stood
// at when zcp began to keep this record: it creates none. A Mate that saw its
// application without a recipe has a record already (standsOnNoTier).
func addTierServices(ctx context.Context, client platform.Client, projectID, stateDir, bearerOn, tierYAML string) ([]string, error) {
	managed, utilities, err := tierServices(tierYAML)
	if err != nil {
		return nil, err
	}
	path, utilitiesPath := filepath.Join(stateDir, hqStateDir, tierServicesFile), filepath.Join(stateDir, hqStateDir, tierUtilitiesFile)
	take := func() error {
		return errors.Join(writeHosts(utilitiesPath, utilities), writeHosts(path, managed))
	}
	taken, kept, err := takenHosts(path)
	if err != nil {
		return nil, err
	}
	if !kept {
		return nil, take()
	}
	takenUtilities, kept, err := takenHosts(utilitiesPath)
	if err != nil {
		return nil, err
	}
	if !kept {
		takenUtilities = utilities
	}
	listed := slices.Concat(managed, utilities)
	if taken = slices.Concat(taken, takenUtilities); kept && slices.Equal(listed, taken) {
		return nil, nil
	}
	live, err := ops.ListProjectServicesDirect(ctx, client, projectID)
	if err != nil {
		return nil, fmt.Errorf("read the project's services: %w", err)
	}
	lacks := func() []string {
		return slices.DeleteFunc(slices.Clone(listed), func(host string) bool {
			return slices.Contains(taken, host) || slices.ContainsFunc(live, func(svc platform.ServiceStack) bool { return svc.Name == host })
		})
	}
	var created []string
	for gained := lacks(); len(gained) > 0; {
		processes, refused := importTierServices(ctx, client, projectID, bearerOn, tierYAML, gained)
		if refused == nil {
			if err := waitTierImport(ctx, client, processes); err != nil {
				return nil, fmt.Errorf("create %s: %w", strings.Join(gained, ", "), err)
			}
			created = gained
			break
		}
		if live, err = ops.ListProjectServicesDirect(ctx, client, projectID); err != nil {
			return nil, fmt.Errorf("read the project's services: %w", err)
		}
		left := lacks()
		if len(left) == len(gained) {
			return nil, fmt.Errorf("create %s: %w", strings.Join(gained, ", "), refused)
		}
		gained = left
	}
	// Until each runs the tier is not taken, so main's code that reads it waits.
	for start := time.Now(); ; {
		// Zerops takes a service it failed to create off the list again.
		gone := slices.DeleteFunc(lacks(), func(host string) bool { return slices.Contains(created, host) })
		if len(gone) > 0 {
			return nil, fmt.Errorf("%s was being created beside this run and is not there any more: the next try creates it", strings.Join(gone, ", "))
		}
		building, err := firstBuilds(ctx, client, projectID, live, utilities)
		if err != nil {
			return nil, err
		}
		i := slices.IndexFunc(live, func(svc platform.ServiceStack) bool {
			ended := slices.Contains(utilities, svc.Name) && svc.Status.Is(platform.ServiceStatusReadyToDeploy) && len(building[svc.Name]) == 0
			return slices.Contains(listed, svc.Name) && !slices.Contains(taken, svc.Name) && !ended && svc.Status.Settling()
		})
		if i < 0 {
			return created, take()
		}
		if time.Since(start) > tierServiceWait {
			return nil, fmt.Errorf("%s does not run yet (%s)", live[i].Name, live[i].Status)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(watch.LookPause(time.Since(start))):
		}
		look, err := ops.ListProjectServicesDirect(ctx, client, projectID)
		switch {
		case err == nil:
			live = look
		case ctx.Err() != nil || platform.ClassOf(err) != platform.ClassUnreachable:
			return nil, fmt.Errorf("read the project's services: %w", err)
		}
	}
}

// firstBuilds is what still runs on each of utilities that is ready to deploy:
// a service has that status through its first build and after one that failed.
func firstBuilds(ctx context.Context, client platform.Client, projectID string, live []platform.ServiceStack, utilities []string) (map[string][]ops.LiveOp, error) {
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

// standsOnNoTier records that this Mate took no service of the recipe while its
// application has none, so the first tier another Mate's work brings to main
// gives it that tier's services; a Mate that took one keeps its record.
func standsOnNoTier(stateDir string) error {
	for _, name := range []string{tierUtilitiesFile, tierServicesFile} {
		path := filepath.Join(stateDir, hqStateDir, name)
		_, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			err = writeHosts(path, []string{})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// importTierServices imports hosts as the tier writes them and names the
// processes that create them.
func importTierServices(ctx context.Context, client platform.Client, projectID, bearerOn, tierYAML string, hosts []string) (processes []string, err error) {
	content, err := ops.TierServicesImport(tierYAML, hosts)
	if err != nil {
		return nil, err
	}
	result, err := ops.Import(ctx, client, projectID, content, "", false, bearerOn)
	if err != nil {
		return nil, err
	}
	for _, p := range result.Processes {
		processes = append(processes, p.ProcessID)
	}
	return processes, nil
}

// waitTierImport waits until the import's processes ended.
func waitTierImport(ctx context.Context, client platform.Client, processes []string) error {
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

// writeHosts records hosts whole: written beside and renamed over, so
// a reader never sees half of it.
func writeHosts(path string, hosts []string) error {
	data, err := json.Marshal(hosts)
	if err != nil {
		return fmt.Errorf("record %s: %w", filepath.Base(path), err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("record %s: %w", filepath.Base(path), err)
	}
	// Two runs may write at once, each its own file beside.
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("record %s: %w", filepath.Base(path), err)
	}
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Close()); err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("record %s: %w", filepath.Base(path), err)
	}
	return nil
}
