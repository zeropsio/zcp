package ops

import (
	"fmt"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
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
