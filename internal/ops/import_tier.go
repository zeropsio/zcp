package ops

import (
	"context"
	"fmt"
	"maps"
	"net/url"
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

// publicGitHosts are the hosts an import's buildFromGit can clone from
// without a credential.
var publicGitHosts = map[string]bool{"github.com": true, "gitlab.com": true}

// IsPublicGitHost reports a repository URL on a public git host.
func IsPublicGitHost(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return publicGitHosts[strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")]
}

// TierServicesImport is the import of the named services from an
// application's tier as its text reads (docs/spec-mate.md §2.8b B-2): each
// entry as the tier writes it — type, scale, vault, priority — without its
// build, unless a public repository's, which the platform builds itself, under
// the tier's preprocessor line, or one of its own where the tier has none and
// an entry holds a directive, as HQ's birth writes it: a service a Draft brings
// joins a tier that may have had none. No other service and no project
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
		if build, _ := entry["buildFromGit"].(string); !IsPublicGitHost(build) {
			for _, key := range tierCodeKeys {
				delete(entry, key)
			}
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
	header := preprocessorHeader(tierYAML)
	if header == "" && strings.Contains(string(content), "<@") {
		header = "#zeropsPreprocessor=on\n"
	}
	return header + string(content), nil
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
	pairs, flags, _, err = tierProjectVariables(tierYAML, has)
	return pairs, flags, err
}

// TierProjectVariablesToSet names the secrets the tier's project block writes
// empty and the project lacks: ones a person sets, which no stand-up adds
// (TierProjectVariablesToAdd), so the person is asked for them.
func TierProjectVariablesToSet(tierYAML string, has func(key string) bool) ([]string, error) {
	_, _, unset, err := tierProjectVariables(tierYAML, has)
	return unset, err
}

func tierProjectVariables(tierYAML string, has func(key string) bool) (pairs []string, flags map[string]bool, unset []string, err error) {
	var doc struct {
		Project tierVariables `yaml:"project"`
	}
	if err := yaml.Unmarshal([]byte(tierYAML), &doc); err != nil {
		return nil, nil, nil, fmt.Errorf("read the tier: %w", err)
	}
	return doc.Project.toAdd("project", has)
}

// tierVariables are the variables a tier writes on its project or on one of
// its services.
type tierVariables struct {
	EnvVariables map[string]any `yaml:"envVariables"`
	EnvSecrets   map[string]any `yaml:"envSecrets"`
	Vault        map[string]any `yaml:"vault"`
}

// declares says the tier writes key here, case aside.
func (v tierVariables) declares(key string) bool {
	for _, block := range []map[string]any{v.EnvVariables, v.EnvSecrets, v.Vault} {
		for declared := range block {
			if strings.EqualFold(strings.TrimSpace(declared), key) {
				return true
			}
		}
	}
	return false
}

// toAdd are the variables has names no holder of, by TierProjectVariablesToAdd's rules, unset
// the secrets among them written empty; scope names the entry in an error.
func (v tierVariables) toAdd(scope string, has func(key string) bool) (pairs []string, flags map[string]bool, unset []string, err error) {
	flags = map[string]bool{}
	seen := map[string]bool{}
	for _, block := range []struct {
		name      string
		values    map[string]any
		sensitive bool
	}{
		{scope + ".envVariables", v.EnvVariables, false},
		{scope + ".envSecrets", v.EnvSecrets, true},
		{scope + ".vault", v.Vault, false},
	} {
		for _, key := range slices.Sorted(maps.Keys(block.values)) {
			raw := block.values[key]
			key = strings.TrimSpace(key)
			if key == "" || seen[strings.ToUpper(key)] || has(key) {
				continue
			}
			item, err := parseVaultItem(block.name, key, raw)
			if err != nil {
				return nil, nil, nil, err
			}
			seen[strings.ToUpper(key)] = true
			if item.sensitive == nil && block.sensitive {
				item.sensitive = &block.sensitive
			}
			if item.value == "" && item.sensitive != nil && *item.sensitive {
				unset = append(unset, key)
				continue
			}
			pairs = append(pairs, key+"="+item.value)
			if item.sensitive != nil {
				flags[key] = *item.sensitive
			}
		}
	}
	sort.Strings(pairs)
	sort.Strings(unset)
	return pairs, flags, unset, nil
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
	keys, err := addTierPairs(ctx, client, projectID, "", pairs, flags)
	if err != nil {
		return keys, fmt.Errorf("add the tier's project variables: %w", err)
	}
	return keys, nil
}

// TierServiceVariablesToAdd are the variables a tier brings the service
// hostname, KEY=value sorted by key, flags the sensitivity of those that state
// it. A key the service has any way (own), its zerops.yaml's among them, is
// held, case aside; so is one the project holds (shared) and the tier writes
// on the service alone: the Mate moved it there, and a service's value would
// win over it. An empty secret is a person's to set and none of them.
func TierServiceVariablesToAdd(tierYAML, hostname string, own, shared []string) (pairs []string, flags map[string]bool, err error) {
	var doc struct {
		Project  tierVariables `yaml:"project"`
		Services []struct {
			Hostname      string `yaml:"hostname"`
			tierVariables `yaml:",inline"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(tierYAML), &doc); err != nil {
		return nil, nil, fmt.Errorf("read the tier: %w", err)
	}
	var declared tierVariables
	for _, entry := range doc.Services {
		if strings.TrimSpace(entry.Hostname) == hostname {
			declared = entry.tierVariables
			break
		}
	}
	held := make(map[string]bool, len(own)+len(shared))
	for _, key := range own {
		held[strings.ToUpper(key)] = true
	}
	for _, key := range shared {
		if !doc.Project.declares(key) {
			held[strings.ToUpper(key)] = true
		}
	}
	pairs, flags, _, err = declared.toAdd("services."+hostname, func(key string) bool { return held[strings.ToUpper(key)] })
	return pairs, flags, err
}

// TierServiceAdded is what AddTierServiceVariables did: Added are the keys it
// stored, Waiting those the zerops.yaml of the version the service runs gives.
// Zerops refuses such a key until a version without it runs.
type TierServiceAdded struct{ Added, Waiting []string }

// AddTierServiceVariables adds to the service the variables the tier brings
// it (TierServiceVariablesToAdd), of only alone when it names any. ended is a
// service whose newest version ended without going active: Zerops then takes a
// key that version's zerops.yaml does not give, though the running one's does
// (docs/spec-zerops-env-lifecycle.md §2).
func AddTierServiceVariables(ctx context.Context, client platform.Client, projectID, tierYAML string, svc platform.ServiceStack, only []string, ended bool) (TierServiceAdded, error) {
	var done TierServiceAdded
	// A tier that writes nothing on the service leaves Zerops unasked.
	declared, _, err := TierServiceVariablesToAdd(tierYAML, svc.Name, nil, nil)
	if err != nil || len(declared) == 0 {
		return done, err
	}
	own, err := FetchServiceEnv(ctx, client, svc.ID)
	if err != nil {
		return done, fmt.Errorf("read %s's variables: %w", svc.Name, err)
	}
	shared, err := client.GetProjectEnv(ctx, projectID)
	if err != nil {
		return done, fmt.Errorf("read the project's variables: %w", err)
	}
	ownKeys, sharedKeys := make([]string, 0, len(own)), make([]string, 0, len(shared))
	for _, v := range own {
		ownKeys = append(ownKeys, v.Key)
	}
	for _, v := range shared {
		sharedKeys = append(sharedKeys, v.Key)
	}
	yamls := map[string]bool{}
	if slices.ContainsFunc(declared, func(pair string) bool { return holdsKey(ownKeys, pairKey(pair)) }) {
		layers, err := fetchServiceEnvLayers(ctx, client, svc.ID)
		if err != nil {
			return done, err
		}
		owned := layers.yamlOwned
		if ended {
			owned = layers.mirrored
		}
		for key := range owned {
			yamls[strings.ToUpper(key)] = true
		}
		ownKeys = slices.DeleteFunc(ownKeys, func(key string) bool { return yamls[strings.ToUpper(key)] })
	}
	pairs, flags, err := TierServiceVariablesToAdd(tierYAML, svc.Name, ownKeys, sharedKeys)
	if err != nil {
		return done, err
	}
	var free []string
	for _, pair := range pairs {
		key := pairKey(pair)
		switch {
		case len(only) > 0 && !holdsKey(only, key):
		case yamls[strings.ToUpper(key)]:
			done.Waiting = append(done.Waiting, key)
		default:
			free = append(free, pair)
		}
	}
	if len(free) == 0 {
		return done, nil
	}
	done.Added, err = addTierPairs(ctx, client, projectID, svc.Name, free, flags)
	if err != nil {
		return done, fmt.Errorf("add the tier's variables to %s: %w", svc.Name, err)
	}
	// A build's own version stands in for the running one in the service's
	// variables, so a key the running one gives shows first at its refusal.
	for _, pair := range free {
		if key := pairKey(pair); !holdsKey(done.Added, key) {
			done.Waiting = append(done.Waiting, key)
		}
	}
	return done, nil
}

// pairKey is the key of a KEY=value pair.
func pairKey(pair string) string {
	key, _, _ := strings.Cut(pair, "=")
	return key
}

// holdsKey is whether keys hold key, in any case.
func holdsKey(keys []string, key string) bool {
	return slices.ContainsFunc(keys, func(held string) bool { return strings.EqualFold(held, key) })
}

// AddServiceVariables stores pairs (KEY=value) on the service hostname names
// and waits until Zerops has them, and names the keys it stored: one the
// service holds keeps its value.
func AddServiceVariables(ctx context.Context, client platform.Client, projectID, hostname string, pairs []string) ([]string, error) {
	return addTierPairs(ctx, client, projectID, hostname, pairs, nil)
}

// addTierPairs stores pairs on the service hostname names, on the project for
// "", and waits until Zerops has them: a restart before then starts without
// them. A key saved there since the caller's read keeps its value. It names
// the keys it stored, also when that wait fails.
func addTierPairs(ctx context.Context, client platform.Client, projectID, hostname string, pairs []string, flags map[string]bool) ([]string, error) {
	set, err := envAddEach(ctx, client, projectID, hostname, hostname == "", pairs, flags)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(set.Stored))
	for _, v := range set.Stored {
		keys = append(keys, v.Key)
	}
	if set.Process == nil || set.Process.ID == "" {
		return keys, nil
	}
	stored, err := PollProcess(ctx, client, set.Process.ID, nil)
	if err != nil {
		return keys, fmt.Errorf("follow process %s: %w", set.Process.ID, err)
	}
	if ProcessOutcomeOf(stored.Status) != ProcessFinished {
		return keys, fmt.Errorf("process %s ended %s", stored.ID, stored.Status)
	}
	return keys, nil
}
