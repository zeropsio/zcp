package bundle

import (
	"maps"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// What a runtime's build reads of other services is the one order a recipe
// has to keep: a storefront whose build pre-renders from its API must be
// built after that API is up, while what a service reads only once it runs
// waits for nothing. Both the recipe writer (the tier's priorities) and the
// stand-up (the order it deploys a new Mate's halves in) read it here.

// RuntimeLiftPrefix is how a build names one of the runtime's own variables.
const RuntimeLiftPrefix = "RUNTIME_"

// liftedName is a lifted name as a build's command or variable spells it.
var liftedName = regexp.MustCompile(`\b` + RuntimeLiftPrefix + `([A-Za-z0-9_]+)`)

// BuildLifts is the runtime's own variables the build section of any setup of
// a zerops.yaml names lifted. Elsewhere such a name is a variable of its own.
// A body that does not parse lifts none.
func BuildLifts(body string) map[string]bool {
	lifts := map[string]bool{}
	var doc struct {
		Zerops []struct {
			Build yaml.Node `yaml:"build"`
		} `yaml:"zerops"`
	}
	if yaml.Unmarshal([]byte(body), &doc) != nil {
		return lifts
	}
	var walk func(node *yaml.Node)
	walk = func(node *yaml.Node) {
		if node.Kind == yaml.ScalarNode {
			for _, name := range liftedName.FindAllStringSubmatch(node.Value, -1) {
				lifts[name[1]] = true
			}
		}
		for i, child := range node.Content {
			if node.Kind != yaml.MappingNode || i%2 == 1 {
				walk(child)
			}
		}
	}
	for _, setup := range doc.Zerops {
		walk(&setup.Build)
	}
	return lifts
}

// BuildReadValues returns the values a zerops.yaml's build reads for setup
// ("" for every setup): each of its build.envVariables — with those of the
// setups it extends, its own winning a key both set — and for a
// `${RUNTIME_X}` among them the value X has in that setup's run.envVariables
// (inherited the same way), else among serviceEnvs — a runtime variable the
// build lifts. A body that does not parse reads nothing.
func BuildReadValues(body, setup string, serviceEnvs map[string]string) []string {
	if strings.TrimSpace(body) == "" {
		return nil
	}
	var doc struct {
		Zerops []buildReadSetup `yaml:"zerops"`
	}
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		return nil
	}
	bySetup := make(map[string]buildReadSetup, len(doc.Zerops))
	for _, s := range doc.Zerops {
		bySetup[s.Setup] = s
	}
	var values []string
	for _, s := range doc.Zerops {
		if setup != "" && s.Setup != setup {
			continue
		}
		build := inheritedVars(bySetup, s.Setup, func(x buildReadSetup) map[string]any { return x.Build.EnvVariables }, map[string]bool{})
		run := inheritedVars(bySetup, s.Setup, func(x buildReadSetup) map[string]any { return x.Run.EnvVariables }, map[string]bool{})
		for _, value := range sortedStringValues(build) {
			values = append(values, value)
			for _, name := range parseDollarBraceRefs(value) {
				lifted, ok := strings.CutPrefix(name, RuntimeLiftPrefix)
				if !ok {
					continue
				}
				if v, ok := run[lifted].(string); ok {
					values = append(values, v)
				} else if v, ok := serviceEnvs[lifted]; ok {
					values = append(values, v)
				}
			}
		}
	}
	return values
}

// buildReadSetup is one zerops.yaml setup as BuildReadValues reads it.
type buildReadSetup struct {
	Setup   string `yaml:"setup"`
	Extends any    `yaml:"extends"`
	Build   struct {
		EnvVariables map[string]any `yaml:"envVariables"`
	} `yaml:"build"`
	Run struct {
		EnvVariables map[string]any `yaml:"envVariables"`
	} `yaml:"run"`
}

// extended names the setups a setup extends: one, or a list.
func (s buildReadSetup) extended() []string {
	switch v := s.Extends.(type) {
	case string:
		return []string{v}
	case []any:
		names := make([]string, 0, len(v))
		for _, item := range v {
			if name, ok := item.(string); ok {
				names = append(names, name)
			}
		}
		return names
	}
	return nil
}

// inheritedVars is a setup's variables of one block with those of every setup
// it extends, farthest first so the nearer wins; a setup seen twice on the
// way (a circle) adds nothing more.
func inheritedVars(bySetup map[string]buildReadSetup, name string, block func(buildReadSetup) map[string]any, seen map[string]bool) map[string]any {
	s, ok := bySetup[name]
	if !ok || seen[name] {
		return nil
	}
	seen[name] = true
	merged := map[string]any{}
	for _, parent := range s.extended() {
		maps.Copy(merged, inheritedVars(bySetup, parent, block, seen))
	}
	maps.Copy(merged, block(s))
	return merged
}

// ReferencedHosts returns the hostnames among hosts that values reference as
// `${hostname_key}`, following a `${NAME}` that names a project variable into
// its value; sorted, each once. The longest hostname a reference opens with
// is the one it names (`${api_v2_port}` is api-v2's, not api's), and a
// hostname is matched as the platform's interpolator spells it (`my-db` as
// `my_db`).
func ReferencedHosts(values, hosts []string, projectEnvs map[string]string) []string {
	canonical := make(map[string]string, len(hosts))
	ordered := make([]string, 0, len(hosts))
	for _, h := range hosts {
		if h = strings.TrimSpace(h); h != "" {
			c := canonicalRefHost(h)
			if _, seen := canonical[c]; !seen {
				ordered = append(ordered, c)
			}
			canonical[c] = h
		}
	}
	sort.Slice(ordered, func(i, j int) bool {
		if len(ordered[i]) != len(ordered[j]) {
			return len(ordered[i]) > len(ordered[j])
		}
		return ordered[i] < ordered[j]
	})
	found := map[string]bool{}
	visited := map[string]bool{}
	var walk func(value string)
	walk = func(value string) {
		for _, name := range parseDollarBraceRefs(value) {
			if h := longestHostPrefix(name, ordered); h != "" {
				found[canonical[h]] = true
				continue
			}
			if next, ok := projectEnvs[name]; ok && !visited[name] {
				visited[name] = true
				walk(next)
			}
		}
	}
	for _, v := range values {
		walk(v)
	}
	out := make([]string, 0, len(found))
	for h := range found {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

// longestHostPrefix is the hostname (canonical, longest first) a reference
// name opens with, "" when none.
func longestHostPrefix(name string, hosts []string) string {
	for _, h := range hosts {
		if strings.HasPrefix(name, h+"_") && len(name) > len(h)+1 {
			return h
		}
	}
	return ""
}

// sortedStringValues is a variables block's string values, by key.
func sortedStringValues(vars map[string]any) []string {
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	values := make([]string, 0, len(keys))
	for _, k := range keys {
		if s, ok := vars[k].(string); ok {
			values = append(values, s)
		}
	}
	return values
}
