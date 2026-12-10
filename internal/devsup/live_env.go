package devsup

import (
	"encoding/json"
	"os"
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
