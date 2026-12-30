package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// generatedEnv is zcp's record that it drew the value a variable holds at
// random (zerops_env set with a <@generateRandomString(<N>)> alone): a secret
// any random value serves, whatever its name says, so each project made from
// the app's recipe draws its own (bundle.ProjectEnvVar.Generated). It holds
// the row the value was written to, never the value: a value anyone writes
// after it is another row, or the row changed since, and is no longer zcp's.
type generatedEnv struct {
	ID      string    `json:"id"`
	Changed time.Time `json:"changed,omitzero"`
}

// generatedEnvsDir holds one record per variable, by its vault and key.
const generatedEnvsDir = "generated-envs"

// generatedEnvPath is the record of key on the service hostname names, on the
// project for "". A key is letters, digits and `_`, a hostname letters and
// digits, so the name is a plain file name.
func generatedEnvPath(stateDir, hostname, key string) string {
	name := "shared." + key + ".json"
	if hostname != "" {
		name = "service." + hostname + "." + key + ".json"
	}
	return filepath.Join(stateDir, generatedEnvsDir, name)
}

// RecordGeneratedEnvs records under stateDir each variable set wrote with a
// value zcp drew. Best-effort for its caller: a variable with no record is
// one a person sets again in every environment.
func RecordGeneratedEnvs(ctx context.Context, client platform.Client, projectID, stateDir string, set *EnvSetResult) error {
	drawn := map[string]bool{}
	for _, env := range set.Stored {
		// A key written twice holds the last value.
		drawn[env.Key] = env.Generated
	}
	maps.DeleteFunc(drawn, func(_ string, generated bool) bool { return !generated })
	if len(drawn) == 0 {
		return nil
	}
	rows := map[string]generatedEnv{}
	if set.ServiceHostname == "" {
		envs, err := client.GetProjectEnv(ctx, projectID)
		if err != nil {
			return fmt.Errorf("read the project's variables: %w", err)
		}
		for _, env := range envs {
			rows[env.Key] = generatedEnv{ID: env.ID, Changed: env.LastUpdate}
		}
	} else {
		svc, err := LookupService(ctx, client, projectID, set.ServiceHostname)
		if err != nil {
			return err
		}
		envs, err := client.GetServiceEnv(ctx, svc.ID)
		if err != nil {
			return fmt.Errorf("read %s's variables: %w", set.ServiceHostname, err)
		}
		for _, env := range envs {
			rows[env.Key] = generatedEnv{ID: env.ID, Changed: env.LastUpdate}
		}
	}
	if err := os.MkdirAll(filepath.Join(stateDir, generatedEnvsDir), 0o755); err != nil {
		return fmt.Errorf("create the generated variables directory: %w", err)
	}
	for key := range drawn {
		row, found := rows[key]
		if !found || row.ID == "" {
			continue
		}
		data, err := json.Marshal(row)
		if err != nil {
			return fmt.Errorf("encode the record of %s: %w", key, err)
		}
		if err := os.WriteFile(generatedEnvPath(stateDir, set.ServiceHostname, key), data, 0o600); err != nil {
			return fmt.Errorf("record %s as generated: %w", key, err)
		}
	}
	return nil
}

// GeneratedEnv reports whether zcp drew the value the row id holds, last
// changed at changed, under key on the service hostname names, on the project
// for "".
func GeneratedEnv(stateDir, hostname, key, id string, changed time.Time) (bool, error) {
	data, err := os.ReadFile(generatedEnvPath(stateDir, hostname, key))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read whether zcp generated %s: %w", key, err)
	}
	// A record cut off by a stop mid-write is none.
	if !json.Valid(data) {
		return false, nil
	}
	var row generatedEnv
	if err := json.Unmarshal(data, &row); err != nil {
		return false, fmt.Errorf("read whether zcp generated %s: %w", key, err)
	}
	return row.ID != "" && row.ID == id && !changed.After(row.Changed), nil
}
