package ops

import (
	"fmt"
	"strings"

	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"gopkg.in/yaml.v3"
)

// ReviewStagePortError is a candidate setup that needs HTTP readiness but
// declares no HTTP port of its own.
type ReviewStagePortError struct{ Setup string }

func (e *ReviewStagePortError) Error() string {
	return fmt.Sprintf("setup %s declares no HTTP port in run.ports", e.Setup)
}

// ReviewStage is a candidate's prepared setup: its zerops.yaml, its probe
// path, and the HTTP port it serves on, 0 for a candidate that serves no
// HTTP (a worker, or a setup whose readiness is its own non-HTTP check),
// which is never probed over HTTP nor given a subdomain.
type ReviewStage struct {
	Yaml     string
	Path     string
	HTTPPort int
}

// ReviewStageSetup reads the candidate's HTTP probe path and wires it into
// readiness when the candidate needs a public route: when the caller says it
// must serve one, or when a dynamic candidate's own setup declares an HTTP
// port in run.ports (an httpGet readiness port alone is no public route), whatever the stage it replaces served (a first real setup replaces a
// placeholder that serves nothing). A dynamic candidate owns its port; a
// static or implicit-web runtime keeps the platform port it serves on without
// declaring run.ports. The platform keeps the old version serving until
// readiness succeeds.
func ReviewStageSetup(body, setup string, platformPort int, public, dynamic bool) (ReviewStage, error) {
	var raw struct {
		Zerops []map[string]any `yaml:"zerops"`
		Other  map[string]any   `yaml:",inline"`
	}
	if err := yaml.Unmarshal([]byte(body), &raw); err != nil {
		return ReviewStage{}, fmt.Errorf("read stage setup: %w", err)
	}
	resolved := bundle.ResolveExtends(raw.Zerops)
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
		if !public && dynamic {
			_, public = reviewSetupHTTPPort(entry, nil)
		}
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
				return ReviewStage{}, fmt.Errorf("write stage setup: %w", err)
			}
			return ReviewStage{Yaml: string(encoded), Path: path}, nil
		}
		port := platformPort
		if dynamic {
			var hasPort bool
			port, hasPort = reviewSetupHTTPPort(entry, get)
			if !hasPort {
				return ReviewStage{}, &ReviewStagePortError{Setup: setup}
			}
		}
		if port <= 0 {
			return ReviewStage{}, fmt.Errorf("setup %s has no platform HTTP port for its readiness check", setup)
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
			return ReviewStage{}, fmt.Errorf("write stage setup: %w", err)
		}
		return ReviewStage{Yaml: string(encoded), Path: path, HTTPPort: port}, nil
	}
	return ReviewStage{}, fmt.Errorf("setup %s is not in the version's zerops.yaml", setup)
}

// reviewSetupHTTPPort is the candidate setup's HTTP port: an explicit probe
// port first, otherwise the preferred run.ports entry that declares HTTP
// support. A plain TCP port is not an HTTP surface.
func reviewSetupHTTPPort(entry, get map[string]any) (int, bool) {
	if port, _ := get["port"].(int); port > 0 {
		return port, true
	}
	run, _ := entry["run"].(map[string]any)
	rawPorts, _ := run["ports"].([]any)
	ports := make([]platform.Port, 0, len(rawPorts))
	for _, raw := range rawPorts {
		declared, _ := raw.(map[string]any)
		port, _ := declared["port"].(int)
		httpSupport, _ := declared["httpSupport"].(bool)
		if port > 0 && httpSupport {
			ports = append(ports, platform.Port{Port: port, HTTPSupport: true})
		}
	}
	port, ok := PreferredHTTPPort(ports)
	return port.Port, ok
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
	for _, entry := range bundle.ResolveExtends(raw.Zerops) {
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
