package devsup

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
)

// LiveEnvStorePath is the container's live env store, the platform's
// snapshot of the service's variables, rewritten whenever they change (the
// same file as internal/mate.LiveEnvStorePath). The supervisor's own
// environment is only what run.start gave it, so a variable set on a pool
// after its container started is in the store and nowhere else.
const LiveEnvStorePath = "/etc/zerops-zembed/env.json"

// ReadLiveEnv is the store's non-empty string values; a store that cannot be
// read or parsed is none, and the servers start with the supervisor's own
// environment.
func ReadLiveEnv(path string) map[string]string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var raw map[string]any
	if json.Unmarshal(data, &raw) != nil {
		return nil
	}
	out := make(map[string]string, len(raw))
	for name, v := range raw {
		if s, ok := v.(string); ok && s != "" {
			out[name] = s
		}
	}
	return out
}

// viteAllowedHosts has a Vite dev server (Angular's too) answer the project's
// internal names beside the hosts its config lists. A crewmate, a reviewer or
// another service opens a copy at its own name
// (node-id-N.runtime.<pool>.zerops), which no config can list before the copy
// exists; Vite refuses a name it does not know with a 403.
const viteAllowedHosts = "__VITE_ADDITIONAL_SERVER_ALLOWED_HOSTS=.zerops"

// serverStartEnv is a server's environment at its start: the service's
// variables as the live store holds them now over the supervisor's own boot
// environment, then the server's overlay over both. A value the service or the
// overlay sets for viteAllowedHosts' name stands in its place.
func serverStartEnv(boot []string, live func() map[string]string, overlay map[string]string) []string {
	base := append([]string{viteAllowedHosts}, boot...)
	if live != nil {
		base = withOverlay(base, live())
	}
	return withOverlay(base, overlay)
}

// withOverlay is base with every overlay entry in place of base's own value
// of that name, the overlay's entries last and in name order.
func withOverlay(base []string, env map[string]string) []string {
	if len(env) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(env))
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		if _, ok := env[name]; !ok {
			out = append(out, kv)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(env)) {
		out = append(out, name+"="+env[name])
	}
	return out
}
