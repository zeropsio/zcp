package ops

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// ReviewStageSetup reads the candidate's HTTP probe path and wires it into
// readiness when the stage already serves a public route. The platform keeps
// the old version serving until readiness succeeds.
func ReviewStageSetup(body, setup string, port int, public bool) (string, string, error) {
	var raw struct {
		Zerops []map[string]any `yaml:"zerops"`
		Other  map[string]any   `yaml:",inline"`
	}
	if err := yaml.Unmarshal([]byte(body), &raw); err != nil {
		return "", "", fmt.Errorf("read stage setup: %w", err)
	}
	resolved := resolveExtends(raw.Zerops)
	for i, entry := range resolved {
		if entry["setup"] != setup {
			continue
		}
		deploy, _ := entry["deploy"].(map[string]any)
		check, _ := deploy["readinessCheck"].(map[string]any)
		get, _ := check["httpGet"].(map[string]any)
		if get == nil {
			run, _ := entry["run"].(map[string]any)
			health, _ := run["healthCheck"].(map[string]any)
			get, _ = health["httpGet"].(map[string]any)
		}
		path, _ := get["path"].(string)
		path = strings.TrimSpace(path)
		if !public {
			// Preserve the application's readiness and inherited settings
			// while keeping its old version alive.
			entry = raw.Zerops[i]
			deploy, _ := entry["deploy"].(map[string]any)
			if deploy == nil {
				deploy = make(map[string]any)
			}
			deploy["temporaryShutdown"] = false
			entry["deploy"] = deploy
			raw.Zerops[i] = entry
			encoded, err := yaml.Marshal(raw)
			if err != nil {
				return "", "", fmt.Errorf("write stage setup: %w", err)
			}
			return string(encoded), path, nil
		}
		if port <= 0 {
			return "", "", fmt.Errorf("setup %s has no HTTP port for its readiness check", setup)
		}
		if deploy == nil {
			deploy = make(map[string]any)
		}
		if check == nil {
			check = make(map[string]any)
		}
		if path == "" {
			path = "/"
		}
		check["httpGet"] = map[string]any{"path": path, "port": port}
		delete(check, "exec")
		deploy["readinessCheck"] = check
		deploy["temporaryShutdown"] = false
		entry["deploy"] = deploy
		raw.Zerops[i] = entry
		encoded, err := yaml.Marshal(raw)
		if err != nil {
			return "", "", fmt.Errorf("write stage setup: %w", err)
		}
		return string(encoded), path, nil
	}
	return "", "", fmt.Errorf("setup %s is not in the version's zerops.yaml", setup)
}

// ReviewReadiness is the HTTP readiness check a stage setup deploys with; a
// setup without one has no port.
type ReviewReadiness struct {
	Path string
	Port int
}

// ReviewReadinessOf reads the check from a setup ReviewStageSetup prepared.
func ReviewReadinessOf(body, setup string) ReviewReadiness {
	var raw struct {
		Zerops []map[string]any `yaml:"zerops"`
	}
	if err := yaml.Unmarshal([]byte(body), &raw); err != nil {
		return ReviewReadiness{}
	}
	for _, entry := range resolveExtends(raw.Zerops) {
		if entry["setup"] != setup {
			continue
		}
		deploy, _ := entry["deploy"].(map[string]any)
		check, _ := deploy["readinessCheck"].(map[string]any)
		get, _ := check["httpGet"].(map[string]any)
		path, _ := get["path"].(string)
		port, _ := get["port"].(int)
		return ReviewReadiness{Path: strings.TrimSpace(path), Port: port}
	}
	return ReviewReadiness{}
}
