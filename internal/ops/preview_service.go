package ops

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// PreviewService is a service of the project that carries a preview's mark
// (docs/spec-mate.md §2.8e).
type PreviewService struct {
	Service platform.ServiceStack
	Mark    topology.PreviewMark
}

// ReadPreviewServices names the marked services among services, the
// project's whole list as one direct read gives it. Only a service whose
// hostname can be a preview's has its variables read. A read that fails is
// the error, beside every mark read before it: a caller that deletes or
// stops by marks acts on none then.
func ReadPreviewServices(ctx context.Context, client platform.Client, services []platform.ServiceStack) ([]PreviewService, error) {
	var marked []PreviewService
	var errs []error
	for _, svc := range services {
		if !topology.CanBePreviewName(svc.Name) || svc.IsSystem() {
			continue
		}
		envs, err := client.GetServiceEnv(ctx, svc.ID)
		if err != nil {
			errs = append(errs, fmt.Errorf("read the mark of %s: %w", svc.Name, err))
			continue
		}
		for _, env := range envs {
			if env.Key != topology.PreviewMarkKey {
				continue
			}
			if mark, ok := topology.ParsePreviewMark(env.Content); ok {
				marked = append(marked, PreviewService{Service: svc, Mark: mark})
			}
		}
	}
	return marked, errors.Join(errs...)
}

// PreviewHostnames is the set of marked services' hostnames, for readers that
// pass a change's preview by: never a pair, a part or a tier's service.
func PreviewHostnames(previews []PreviewService) map[string]bool {
	names := make(map[string]bool, len(previews))
	for _, p := range previews {
		names[p.Service.Name] = true
	}
	return names
}

// ImportPreviewService imports a change's preview of a part: the type of the
// part's main's preview, one container, its mark, and the subdomain's
// variable where the setup serves HTTP. Nothing else is set: shared storage
// is mounted by the part's own initCommands, and the subdomain itself is
// enabled after the first deploy, before which Zerops refuses it.
func ImportPreviewService(ctx context.Context, client platform.Client, projectID, hostname, serviceType string, mark topology.PreviewMark, http bool) error {
	service := map[string]any{
		"hostname":      hostname,
		"type":          serviceType,
		"minContainers": 1,
		"maxContainers": 1,
		"envVariables":  map[string]string{topology.PreviewMarkKey: mark.Encode()},
	}
	if http {
		service["enableSubdomainAccess"] = true
	}
	return importOneService(ctx, client, projectID, service)
}

// importOneService imports one service zcp makes for a build of its own (a
// change's preview, a stage check) and waits for the import's processes;
// a service Zerops refuses is its own answer, never a wait.
func importOneService(ctx context.Context, client platform.Client, projectID string, service map[string]any) error {
	hostname, _ := service["hostname"].(string)
	content, err := yaml.Marshal(map[string]any{"services": []any{service}})
	if err != nil {
		return fmt.Errorf("write the import of %s: %w", hostname, err)
	}
	result, err := Import(ctx, client, projectID, string(content), "", false, "")
	if err != nil {
		return fmt.Errorf("import %s: %w", hostname, err)
	}
	if len(result.ServiceErrors) > 0 {
		said := make([]string, 0, len(result.ServiceErrors))
		for _, e := range result.ServiceErrors {
			said = append(said, fmt.Sprintf("%s (%s)", e.Message, e.Code))
		}
		refused := platform.NewPlatformError(platform.ErrInvalidImportYml,
			fmt.Sprintf("Zerops refused the import of %s: %s", hostname, strings.Join(said, "; ")), "")
		refused.APICode = result.ServiceErrors[0].Code // Zerops's own answer: a refusal, never a wait
		return refused
	}
	return waitPreviewImport(ctx, client, hostname, result.Processes)
}

// waitPreviewImport waits for the import's own processes to end, on Zerops's
// process events (WaitProcesses), so the preview a caller reads next is the
// one Zerops created, marked: an import Zerops still runs is not "no preview".
// A failed process is Zerops's refusal, with its reason.
func waitPreviewImport(ctx context.Context, client platform.Client, hostname string, processes []ImportProcessOutput) error {
	ids := make([]string, 0, len(processes))
	for _, p := range processes {
		ids = append(ids, p.ProcessID)
	}
	if len(dedupeNonEmpty(ids)) == 0 {
		return nil
	}
	waited, err := WaitProcesses(ctx, client, ids, nil)
	if err != nil {
		return fmt.Errorf("wait for the import of %s: %w", hostname, err)
	}
	if waited.TimedOut {
		return platform.NewPlatformError(platform.ErrAPITimeout,
			fmt.Sprintf("the import of %s was still running in Zerops: %s", hostname, waited.Message), "")
	}
	for _, p := range waited.Processes {
		if p.FailReason != nil || strings.EqualFold(p.Status, "FAILED") {
			reason := p.Status
			if p.FailReason != nil {
				reason = *p.FailReason
			}
			failed := platform.NewPlatformError(platform.ErrInvalidImportYml,
				fmt.Sprintf("Zerops failed the import of %s: %s", hostname, reason), "")
			failed.APICode = "importFailed" // Zerops's own answer: a refusal, never a wait
			return failed
		}
	}
	return nil
}

// PreviewWiring is what a part's preview deploys with in its setup's
// run.envVariables (docs/spec-mate.md §2.8e Wiring): each named variable set
// to its value, and every reference to the part's own main's preview
// (`${<Stage>_…}`) moved to its preview service (`${<Service>_…}`).
type PreviewWiring struct {
	Set            map[string]string
	Stage, Service string
}

// WirePreviewSetup is body, a zerops.yaml, with setup's run.envVariables
// wired. Every other byte of meaning stays: the copy lives for the deploy
// alone. A setup the file does not hold is an error.
func WirePreviewSetup(body, setup string, w PreviewWiring) (string, error) {
	var raw struct {
		Zerops []map[string]any `yaml:"zerops"`
		Other  map[string]any   `yaml:",inline"`
	}
	if err := yaml.Unmarshal([]byte(body), &raw); err != nil {
		return "", fmt.Errorf("read the preview's setup: %w", err)
	}
	resolved := resolveExtends(raw.Zerops)
	i := slices.IndexFunc(resolved, func(entry map[string]any) bool { return entry["setup"] == setup })
	if i < 0 {
		return "", fmt.Errorf("setup %s is not in the version's zerops.yaml", setup)
	}
	entry := resolved[i]
	run, _ := entry["run"].(map[string]any)
	if run == nil {
		run = make(map[string]any)
	}
	vars, _ := run["envVariables"].(map[string]any)
	if vars == nil {
		vars = make(map[string]any)
	}
	if w.Stage != "" && w.Service != "" && w.Stage != w.Service {
		for name, value := range vars {
			if text, ok := value.(string); ok {
				vars[name] = strings.ReplaceAll(text, "${"+w.Stage+"_", "${"+w.Service+"_")
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(w.Set)) {
		vars[name] = w.Set[name]
	}
	if len(vars) > 0 {
		run["envVariables"] = vars
		entry["run"] = run
	}
	raw.Zerops[i] = entry
	encoded, err := yaml.Marshal(raw)
	if err != nil {
		return "", fmt.Errorf("write the preview's setup: %w", err)
	}
	return string(encoded), nil
}
