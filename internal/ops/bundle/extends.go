package bundle

import (
	"maps"
	"slices"

	"gopkg.in/yaml.v3"
)

// maxExtendsDepth is how deep the platform follows an extends chain.
const maxExtendsDepth = 25

// ResolveExtends returns zerops.yaml's setups as the platform resolves
// `extends` before it builds (zerops-docs zerops-yaml/specification.mdx
// "extends"): a setup is a copy of its resolved parents — a list of them
// applied in order, later ones over earlier — with its own keys merged on top,
// recursively key by key; lists are replaced whole and a key set to null is
// removed. A parent that is unknown, already on the chain (a cycle) or past
// maxExtendsDepth is skipped: the platform's own validation names that error.
func ResolveExtends(setups []map[string]any) []map[string]any {
	byName := map[string]map[string]any{}
	for _, s := range setups {
		if name, ok := s["setup"].(string); ok && name != "" {
			byName[name] = s
		}
	}
	// path holds the setups being resolved, so a cycle ends.
	var resolve func(s map[string]any, path []string) map[string]any
	resolve = func(s map[string]any, path []string) map[string]any {
		out := map[string]any{}
		name, _ := s["setup"].(string)
		path = append(path, name)
		if len(path) <= maxExtendsDepth {
			for _, parent := range ExtendsNames(s["extends"]) {
				if p, ok := byName[parent]; ok && !slices.Contains(path, parent) {
					out = mergeYAML(out, resolve(p, path))
				}
			}
		}
		out = mergeYAML(out, s)
		delete(out, "extends")
		return out
	}
	resolved := make([]map[string]any, len(setups))
	for i, s := range setups {
		resolved[i] = s
		if s["extends"] != nil {
			resolved[i] = resolve(s, nil)
		}
	}
	return resolved
}

// ExtendsNames names the setups an extends value names: a scalar or a list.
func ExtendsNames(v any) []string {
	switch v := v.(type) {
	case string:
		return []string{v}
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// mergeYAML applies over on top of a copy of base: maps merge key by key, a
// null removes the key, anything else replaces.
func mergeYAML(base, over map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(over))
	maps.Copy(out, base)
	for k, v := range over {
		if v == nil {
			delete(out, k)
			continue
		}
		bm, bok := out[k].(map[string]any)
		om, ook := v.(map[string]any)
		if bok && ook {
			out[k] = mergeYAML(bm, om)
			continue
		}
		out[k] = v
	}
	return out
}

// resolvedSetups is a zerops.yaml's setups in their order, each as the
// platform resolves its extends. None for a body that does not parse.
func resolvedSetups(body string) []map[string]any {
	var doc struct {
		Zerops []map[string]any `yaml:"zerops"`
	}
	if yaml.Unmarshal([]byte(body), &doc) != nil {
		return nil
	}
	return ResolveExtends(doc.Zerops)
}

// resolvedSetup is setup of a zerops.yaml as the platform resolves its
// extends, nil when the body does not parse or does not declare it.
func resolvedSetup(body, setup string) map[string]any {
	var found map[string]any
	for _, entry := range resolvedSetups(body) {
		if name, ok := entry["setup"].(string); ok && name != "" && name == setup {
			found = entry
		}
	}
	return found
}

// blockVars is the variables a resolved setup's block, "build" or "run",
// gives.
func blockVars(entry map[string]any, block string) map[string]any {
	section, _ := entry[block].(map[string]any)
	vars, _ := section["envVariables"].(map[string]any)
	return vars
}
