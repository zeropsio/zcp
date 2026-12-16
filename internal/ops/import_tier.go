package ops

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/platform"
)

// tierCodeKeys are the keys that give a tier's runtime its build. A Mate's
// part is born by zcp's commit deploy (docs/spec-mate.md §2.8b B-1), and the
// platform cannot clone the application's repositories in HQ, so its pool
// and stage are imported without them, as a new Mate's birth imports a stage.
var tierCodeKeys = []string{"buildFromGit", "zeropsSetup", "startWithoutCode"}

// TierServicesImport is the import of the named services from an
// application's tier as its text reads (docs/spec-mate.md §2.8b B-2): each
// entry as the tier writes it — type, scale, vault, priority — without its
// build, under the tier's preprocessor line. No other service and no project
// block: the project's variables are the project's own. Refuses a hostname
// the tier does not name.
func TierServicesImport(tierYAML string, hostnames []string) (string, error) {
	var doc struct {
		Services []map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(tierYAML), &doc); err != nil {
		return "", fmt.Errorf("read the tier: %w", err)
	}
	var services []map[string]any
	var found []string
	for _, entry := range doc.Services {
		hostname, _ := entry["hostname"].(string)
		hostname = strings.TrimSpace(hostname)
		if !slices.Contains(hostnames, hostname) || slices.Contains(found, hostname) {
			continue
		}
		for _, key := range tierCodeKeys {
			delete(entry, key)
		}
		services = append(services, entry)
		found = append(found, hostname)
	}
	for _, hostname := range hostnames {
		if !slices.Contains(found, hostname) {
			return "", fmt.Errorf("the tier names no service %s", hostname)
		}
	}
	content, err := yaml.Marshal(map[string]any{"services": services})
	if err != nil {
		return "", fmt.Errorf("write the import: %w", err)
	}
	return preprocessorHeader(tierYAML) + string(content), nil
}

// TierProjectVariablesToAdd are the variables of the tier's project block
// (its deprecated `envVariables`, its `envSecrets` and its `vault`, read in
// that order as HQ's birth reads them, each key once, case aside, the first
// kept) the project lacks — has says which keys it holds — each as
// `KEY=value`, in key order, with its sensitivity where the tier marks one,
// an `envSecrets` value sensitive (docs/spec-mate.md §2.8b B-2). A part
// added to the application after the Mate was made may read a variable that
// came into the tier with it; a variable the project holds keeps its own
// value, a generated secret above all. A secret the tier writes empty is a
// value a person sets, never one added as nothing, as HQ's birth writes none:
// a project holding it empty would read it as set.
func TierProjectVariablesToAdd(tierYAML string, has func(key string) bool) (pairs []string, flags map[string]bool, err error) {
	var doc struct {
		Project struct {
			EnvVariables map[string]any `yaml:"envVariables"`
			EnvSecrets   map[string]any `yaml:"envSecrets"`
			Vault        map[string]any `yaml:"vault"`
		} `yaml:"project"`
	}
	if err := yaml.Unmarshal([]byte(tierYAML), &doc); err != nil {
		return nil, nil, fmt.Errorf("read the tier: %w", err)
	}
	flags = map[string]bool{}
	seen := map[string]bool{}
	for _, block := range []struct {
		name      string
		values    map[string]any
		sensitive bool
	}{
		{"project.envVariables", doc.Project.EnvVariables, false},
		{"project.envSecrets", doc.Project.EnvSecrets, true},
		{"project.vault", doc.Project.Vault, false},
	} {
		for _, key := range slices.Sorted(maps.Keys(block.values)) {
			raw := block.values[key]
			key = strings.TrimSpace(key)
			if key == "" || seen[strings.ToUpper(key)] || has(key) {
				continue
			}
			item, err := parseVaultItem(block.name, key, raw)
			if err != nil {
				return nil, nil, err
			}
			seen[strings.ToUpper(key)] = true
			if item.sensitive == nil && block.sensitive {
				item.sensitive = &block.sensitive
			}
			if item.value == "" && item.sensitive != nil && *item.sensitive {
				continue
			}
			pairs = append(pairs, key+"="+item.value)
			if item.sensitive != nil {
				flags[key] = *item.sensitive
			}
		}
	}
	sort.Strings(pairs)
	return pairs, flags, nil
}

// AddTierProjectVariables adds to the project the tier's project variables it
// lacks (TierProjectVariablesToAdd), generated values expanded as an import's
// are, and names the keys it added. It never writes a key the project holds,
// in any case.
func AddTierProjectVariables(ctx context.Context, client platform.Client, projectID, tierYAML string) ([]string, error) {
	existing, err := client.GetProjectEnv(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("read the project's variables: %w", err)
	}
	// The project holds a key in any case, as the platform and HQ's birth
	// compare keys: a case-variant added beside it would be a second variable.
	held := make(map[string]bool, len(existing))
	for _, v := range existing {
		held[strings.ToUpper(v.Key)] = true
	}
	pairs, flags, err := TierProjectVariablesToAdd(tierYAML, func(key string) bool { return held[strings.ToUpper(key)] })
	if err != nil || len(pairs) == 0 {
		return nil, err
	}
	if _, err := EnvSetEach(ctx, client, projectID, "", true, pairs, flags); err != nil {
		return nil, fmt.Errorf("add the tier's project variables: %w", err)
	}
	keys := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		key, _, _ := strings.Cut(pair, "=")
		keys = append(keys, key)
	}
	return keys, nil
}
