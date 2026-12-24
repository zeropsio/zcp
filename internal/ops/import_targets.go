package ops

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// IdentifyOverrideTargets returns the project's services an import would
// replace: those its document names again and overrides, every one of them
// when all is set (the call's override argument), else each whose own entry
// says `override` — Zerops honours either. Used by tools.RegisterImport for
// the consent of what runs and the diagnosis of what failed
// (docs/spec-workflows.md §8 DR-3).
//
// A document that names no service yields none, so the import itself reports
// what is wrong with it.
func IdentifyOverrideTargets(ctx context.Context, client platform.Client, projectID, content string, all bool) ([]platform.ServiceStack, error) {
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		return nil, platform.NewPlatformError(
			platform.ErrInvalidImportYml,
			fmt.Sprintf("invalid YAML: %v", err),
			"Check YAML syntax",
		)
	}
	return overriddenServices(ctx, client, projectID, doc, all)
}

// overriddenServices is IdentifyOverrideTargets over a read document. The
// project is read only when the document overrides something. A service being
// deleted is none of them: the import waits until it is gone (IM-DELETING).
func overriddenServices(ctx context.Context, client platform.Client, projectID string, doc map[string]any, all bool) ([]platform.ServiceStack, error) {
	servicesList, _ := doc["services"].([]any)
	var hostnames []string
	for _, svc := range servicesList {
		entry, _ := svc.(map[string]any)
		hostname, _ := entry["hostname"].(string)
		if hostname != "" && (all || entryOverrides(entry)) {
			hostnames = append(hostnames, hostname)
		}
	}
	if len(hostnames) == 0 {
		return nil, nil
	}
	services, err := ListProjectServicesDirect(ctx, client, projectID)
	if err != nil {
		return nil, fmt.Errorf("list the services an override replaces: %w", err)
	}
	return slices.DeleteFunc(slices.Clone(services), func(s platform.ServiceStack) bool {
		return !slices.Contains(hostnames, s.Name) || platform.ServiceDeleting(s.Status)
	}), nil
}

// keepDataServices takes the entries of the overridden services that hold data
// out of the document, and returns the names of those an import replaces and
// of those it leaves as they are. A document left with no service is refused.
func keepDataServices(doc map[string]any, overridden []platform.ServiceStack) (replaced, kept []string, err error) {
	for _, s := range overridden {
		if HoldsData(s) {
			kept = append(kept, s.Name)
		} else {
			replaced = append(replaced, s.Name)
		}
	}
	if len(kept) == 0 {
		return replaced, nil, nil
	}
	entries, _ := doc["services"].([]any)
	entries = slices.DeleteFunc(slices.Clone(entries), func(raw any) bool {
		entry, _ := raw.(map[string]any)
		hostname, _ := entry["hostname"].(string)
		return slices.Contains(kept, hostname)
	})
	if len(entries) == 0 {
		return nil, nil, platform.NewPlatformError(
			platform.ErrInvalidUsage,
			fmt.Sprintf("The import was not sent: %s holds data, and an override never replaces such a service", strings.Join(kept, ", ")),
			"Change its scale with zerops_scale. For another type or version, import a new service under another hostname and move the data; the person decides about deleting the old one.",
		)
	}
	doc["services"] = entries
	return replaced, kept, nil
}

// HoldsData is whether a service is a database, a store or a storage that
// Zerops brought up, so what is in it is somebody's. A state not known to be
// before that counts.
func HoldsData(s platform.ServiceStack) bool {
	return topology.IsManagedService(s.ServiceStackTypeInfo.ServiceStackTypeVersionName) &&
		!s.Status.Is(platform.ServiceStatusNew, platform.ServiceStatusReadyToDeploy, platform.ServiceStatusFailed)
}

// EverRan is whether a version of the service was ever active, whatever its
// status reads now: its active one, or one a newer version replaced. Only what
// never ran is replaced without the person (docs/spec-workflows.md §8 DR-2).
func EverRan(ctx context.Context, client platform.Client, s platform.ServiceStack) (bool, error) {
	if s.ActiveAppVersion != nil {
		return true, nil
	}
	versions, err := client.ListServiceAppVersions(ctx, s.ID)
	if err != nil {
		return false, fmt.Errorf("read whether %s ever ran: %w", s.Name, err)
	}
	return slices.ContainsFunc(versions, func(v platform.AppVersionEvent) bool {
		return v.Status.Is(platform.AppVersionStatusActive, platform.BuildStatusBackup)
	}), nil
}

// entryOverrides is whether a service entry asks to replace the service of
// its name. Any value but a plain no counts, so no spelling slips past.
func entryOverrides(entry map[string]any) bool {
	switch v := entry["override"].(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return !strings.EqualFold(strings.TrimSpace(v), "false")
	default:
		return true
	}
}

// zcpTypePrefix is every version of the zcp container's service type.
const zcpTypePrefix = "zcp@"

// ImportedZcpServices returns the hostnames of the import YAML's services
// whose type is a zcp container (`zcp@…`). Used by tools.RegisterImport: a
// Mate's project holds one zcp service, the Mate's own (spec-mate §6.6). A
// service whose hostname or type is not a string is none of them, so the
// Import call produces its own structured error for it.
func ImportedZcpServices(content, filePath string) ([]string, error) {
	yamlContent, err := resolveInput(content, filePath)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(yamlContent), &doc); err != nil {
		return nil, platform.NewPlatformError(
			platform.ErrInvalidImportYml,
			fmt.Sprintf("invalid YAML: %v", err),
			"Check YAML syntax",
		)
	}
	servicesList, _ := doc["services"].([]any)
	var out []string
	for _, svc := range servicesList {
		svcMap, _ := svc.(map[string]any)
		hostname, _ := svcMap["hostname"].(string)
		serviceType, _ := svcMap["type"].(string)
		if hostname != "" && strings.HasPrefix(strings.TrimSpace(serviceType), zcpTypePrefix) {
			out = append(out, hostname)
		}
	}
	return out, nil
}

// ImportedGitBuilds lists the hostnames of the import document's runtime
// services that carry buildFromGit, whatever the address — a Mate's own dev
// tool built from its public recipe (bundle.DevOnlyRepository, such as the
// bundled mailpit) excepted. It reads the same generic document ops.Import
// applies, so a sibling service that would not decode into a typed one hides
// none; a buildFromGit that is no string counts as one, and so does a
// service whose type is no string. A document that does not parse yields
// none: the import itself refuses it before it writes anything. It never
// returns the address: one can carry a credential.
func ImportedGitBuilds(content string) []string {
	var doc map[string]any
	if yaml.Unmarshal([]byte(content), &doc) != nil {
		return nil
	}
	servicesList, _ := doc["services"].([]any)
	var out []string
	for i, svc := range servicesList {
		svcMap, _ := svc.(map[string]any)
		build, present := svcMap["buildFromGit"]
		if !present || build == nil {
			continue
		}
		address, isString := build.(string)
		if isString && (strings.TrimSpace(address) == "" || bundle.DevOnlyRepository(address)) {
			continue
		}
		serviceType, _ := svcMap["type"].(string)
		if !topology.IsRuntimeType(strings.TrimSpace(serviceType)) {
			continue
		}
		hostname, _ := svcMap["hostname"].(string)
		if hostname == "" {
			hostname = fmt.Sprintf("service #%d", i+1)
		}
		out = append(out, hostname)
	}
	return out
}

// ResolveImportInput is the import document an import call names, read once:
// its content, or its file's. Every check of the call and the import itself
// read these bytes, so a file changed between them changes none.
func ResolveImportInput(content, filePath string) (string, error) {
	return resolveInput(content, filePath)
}

// boxCapacityMessage is the part of the platform's message a Zerops Box's
// create fails with outside prg1: "Sorry, there is currently not enough
// hardware capacity to run your container." (live: ny1, 2026-10-23 and
// 2026-10-24).
const boxCapacityMessage = "not enough hardware capacity"

// BoxRegionWarnings names the Box region rule for each Zerops Box of the
// import whose create FAILED with the platform's capacity message: a Box can
// be created only in a project in region prg1 (owner-stated platform fact,
// 2026-10-24), and elsewhere the message reads like a passing shortage. The
// failure reason itself stays as the platform gave it. Pure over the import's
// Boxes (ImportedBoxServices) and the polled processes — zcp reads no project
// region for it (spec-workflows.md §8 PS-10).
func BoxRegionWarnings(boxes []string, procs []ImportProcessOutput) []string {
	var out []string
	warned := map[string]bool{}
	for _, p := range procs {
		if !slices.Contains(boxes, p.Service) || warned[p.Service] || ProcessOutcomeOf(p.Status) != ProcessFailed ||
			p.FailReason == nil || !strings.Contains(*p.FailReason, boxCapacityMessage) {
			continue
		}
		warned[p.Service] = true
		out = append(out, fmt.Sprintf("%s is a Zerops Box, and a Box can be created only in a project in region prg1: in any other region its create fails with this %q message. If this project is not in prg1, a retry here fails the same way — import the Box into a project in prg1.",
			p.Service, boxCapacityMessage))
	}
	return out
}

// ImportedBoxServices returns the hostnames of the import YAML's services
// whose type is a Zerops Box (`ubuntu/zbox@1`, or the bare `zbox@1` the
// platform stores as it): zerops_import finishes each one's setup once its
// create finished (docs/spec-workflows.md §8 PS-11). A service whose hostname
// or type is not a string is none of them.
func ImportedBoxServices(content, filePath string) ([]string, error) {
	yamlContent, err := resolveInput(content, filePath)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(yamlContent), &doc); err != nil {
		return nil, platform.NewPlatformError(platform.ErrInvalidImportYml, fmt.Sprintf("invalid YAML: %v", err), "Check YAML syntax")
	}
	servicesList, _ := doc["services"].([]any)
	var out []string
	for _, svc := range servicesList {
		svcMap, _ := svc.(map[string]any)
		hostname, _ := svcMap["hostname"].(string)
		serviceType, _ := svcMap["type"].(string)
		if hostname != "" && topology.IsSandboxType(serviceType) {
			out = append(out, hostname)
		}
	}
	return out, nil
}
