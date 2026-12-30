package ops

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// PreviewService is a service of the project that carries a preview's mark
// (docs/spec-mate.md §2.8e).
type PreviewService struct {
	Service platform.ServiceStack
	Mark    topology.PreviewMark
}

// ReadPreviewServices names the marked services among services, the project's
// whole list as one direct read gives it. It names none if any candidate's
// mark could not be read.
func ReadPreviewServices(ctx context.Context, client platform.Client, services []platform.ServiceStack) ([]PreviewService, error) {
	marked, readErr := ReadPreviewMarks(ctx, client, services)
	if readErr != nil {
		return nil, readErr
	}
	return marked, nil
}

// ReadPreviewSubdomains reads part's previews to open (enable) or close. Beside
// an error it still returns every one whose mark was read, because closing a
// part must close each known preview of it.
func ReadPreviewSubdomains(ctx context.Context, client platform.Client, projectID, part string, enable bool) ([]PreviewService, error) {
	services, err := ListProjectServicesDirect(ctx, client, projectID)
	if err != nil {
		return nil, err
	}
	previews, err := ReadPreviewMarks(ctx, client, services)
	var targets []PreviewService
	for _, preview := range previews {
		svc := preview.Service
		if preview.Mark.Part != part || enable && (!svc.HasDeployedCode() || !slices.ContainsFunc(svc.Ports, IsHTTPPort)) {
			continue
		}
		targets = append(targets, preview)
	}
	return targets, err
}

// ReadPreviewMarks reads the variables only of a service whose hostname can be
// a preview's. Its error stands beside every mark that was read.
func ReadPreviewMarks(ctx context.Context, client platform.Client, services []platform.ServiceStack) ([]PreviewService, error) {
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
// part's main's preview, the containers its setup's note says, its mark, its part's own vault
// values wired (PreviewVault) and the subdomain's variable where the setup
// serves HTTP. Nothing else is set: shared storage is mounted by the part's
// own initCommands, and the subdomain itself is enabled after the first
// deploy, before which Zerops refuses it.
func ImportPreviewService(ctx context.Context, client platform.Client, projectID, hostname, serviceType string, mark topology.PreviewMark, vault []PreviewVaultValue, http bool, containers int) error {
	service := map[string]any{
		"hostname":      hostname,
		"type":          serviceType,
		"minContainers": containers,
		"maxContainers": containers,
		"envVariables":  map[string]string{topology.PreviewMarkKey: mark.Encode()},
	}
	// Each value carries its own flag, so the import's name rule never makes
	// a value sensitive that the vault holds plain.
	values := map[string]any{}
	for _, v := range vault {
		values[v.Key] = map[string]any{"value": v.Value, "sensitive": v.Sensitive}
	}
	if len(values) > 0 {
		service["vault"] = values
	}
	if http {
		service["enableSubdomainAccess"] = true
	}
	return importOneService(ctx, client, projectID, service)
}

// PreviewVaultValue is one of a part's own vault values as its preview gets
// it, wired. Shared marks a secret the platform withheld from zcp's key,
// which the preview reads by reference to main's preview's value. Drawn marks
// one drawn for the preview alone, which keeps the first it got.
type PreviewVaultValue struct {
	Key, Value string
	Sensitive  bool
	Shared     bool
	Drawn      bool
}

// PreviewVault is what a part's preview gets of the service variables of its
// main's preview, host, rows as the vault holds them (docs/spec-mate.md
// §2.8e The service): each value wired, except a ZCP_* name, a system
// variable and a key the deployed setup's run.envVariables names
// (setupKeys), which the setup's value beats and Zerops refuses beside it. A
// value the platform withheld (a project-scoped key reads every sensitive
// value masked) is written as a reference to main's preview's, so the
// preview shares its secret. Sorted by key.
func PreviewVault(host string, rows []platform.ServiceEnvVar, setupKeys map[string]bool, wire func(string) string) []PreviewVaultValue {
	var out []PreviewVaultValue
	for _, row := range rows {
		if row.IsSystem() || strings.HasPrefix(row.Key, "ZCP_") || setupKeys[row.Key] {
			continue
		}
		if row.Masked {
			out = append(out, PreviewVaultValue{Key: row.Key, Value: "${" + host + "_" + row.Key + "}", Sensitive: true, Shared: true})
			continue
		}
		out = append(out, PreviewVaultValue{Key: row.Key, Value: wire(row.Content), Sensitive: row.Sensitive})
	}
	slices.SortFunc(out, func(a, b PreviewVaultValue) int { return strings.Compare(a.Key, b.Key) })
	return out
}

// NamePreviewApp puts application app into the mark of the preview service
// serviceID when the mark names none, as an earlier zcp wrote it. Only the
// build of app whose candidate the service runs may call it: until then the
// service can run a former application's version. The mark is replaced in
// place, because a service without one is no preview.
func NamePreviewApp(ctx context.Context, client platform.Client, serviceID, app string) error {
	rows, err := client.GetServiceEnv(ctx, serviceID)
	if err != nil {
		return fmt.Errorf("read the preview's mark: %w", err)
	}
	for _, row := range rows {
		if row.Key != topology.PreviewMarkKey {
			continue
		}
		mark, ok := topology.ParsePreviewMark(row.Content)
		if !ok || mark.App != "" {
			return nil
		}
		mark.App = app
		if _, err := client.UpdateServiceEnvVar(ctx, row.ID, row.Key, mark.Encode(), row.Sensitive); err != nil {
			return fmt.Errorf("name the application in the preview's mark: %w", err)
		}
		return nil
	}
	return nil
}

// ApplyPreviewVault makes the preview service's own variables want, before a
// build of it deploys: a key it lacks is created, one whose value differs —
// or that the platform withholds — is updated in its row, and one want no
// longer names goes; its mark stays. A shared secret's row, which reads masked, is
// kept, and so is a row Zerops refuses to delete: a failed first build leaves
// its zerops.yaml's run.envVariables on a service with no active version to
// tell them by, and the next build brings its own. Every build applies them, so a vault edit
// reaches the change's previews at their next build. Zerops runs a service's
// processes one after another, so the deploy asked next runs with them.
func ApplyPreviewVault(ctx context.Context, client platform.Client, serviceID string, want []PreviewVaultValue) error {
	held, err := FetchServiceUserEnvs(ctx, client, serviceID)
	if err != nil {
		return fmt.Errorf("read the preview's variables: %w", err)
	}
	wanted := make(map[string]PreviewVaultValue, len(want))
	for _, v := range want {
		wanted[v.Key] = v
	}
	written := map[string]bool{}
	for _, row := range held {
		v, keep := wanted[row.Key]
		switch {
		case row.Key == topology.PreviewMarkKey:
			continue
		case keep && !row.Masked && row.Content == v.Value && row.Sensitive == v.Sensitive,
			// A shared secret reads masked on the preview too: its reference
			// never changes, so a masked row of it is kept. One drawn for the
			// preview is kept too: a new one signs everybody out.
			keep && row.Masked && (v.Shared || v.Drawn) && row.Sensitive:
			written[row.Key] = true
			continue
		}
		if keep {
			if _, err := client.UpdateServiceEnvVar(ctx, row.ID, v.Key, v.Value, v.Sensitive); err != nil {
				return fmt.Errorf("write the preview's %s: %w", v.Key, err)
			}
			written[v.Key] = true
			continue
		}
		_, err := client.DeleteUserData(ctx, row.ID)
		if err != nil && !hasAPICode(err, apiCodeUserDataDeleteForbidden) {
			return fmt.Errorf("remove the preview's %s: %w", row.Key, err)
		}
	}
	for _, v := range want {
		if written[v.Key] {
			continue
		}
		if _, err := client.CreateServiceEnvVar(ctx, serviceID, v.Key, v.Value, v.Sensitive); err != nil {
			return fmt.Errorf("write the preview's %s: %w", v.Key, err)
		}
	}
	return nil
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
	result, err := Import(ctx, client, projectID, string(content), "", "")
	if err != nil {
		return fmt.Errorf("import %s: %w", hostname, err)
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
		if err := ProcessEndError(p.Status, p.FailReason); err != nil {
			failed := platform.NewPlatformError(platform.ErrInvalidImportYml,
				fmt.Sprintf("Zerops did not finish the import of %s: %v", hostname, err), "")
			failed.APICode = "importFailed" // Zerops's own answer: a refusal, never a wait
			return failed
		}
	}
	return nil
}

// SetupPorts are the ports a copy of a part serves on, from the setup it runs.
// A static, nginx or PHP runtime keeps the platform's HTTP port 80, whether or
// not its setup declares a port (§2.8a.6): it comes first, and a declared 80
// is not listed again. Any other runtime serves on what it declares, HTTP
// where it says so. A setup that names no run.base runs on serviceType, its
// service's type, "" where none is known.
func SetupPorts(setup ZeropsYmlEntry, serviceType string) []platform.Port {
	var ports []platform.Port
	implicit := IsImplicitWebServerType(cmpOr(strings.TrimSpace(setup.Run.Base), serviceType))
	if implicit {
		ports = append(ports, platform.Port{Port: 80, Protocol: "tcp", Scheme: httpScheme})
	}
	for _, port := range setup.Run.Ports {
		if implicit && port.Port == 80 {
			continue
		}
		declared := platform.Port{Port: port.Port, Protocol: "tcp"}
		if port.HTTPSupport {
			declared.Scheme = httpScheme
		}
		ports = append(ports, declared)
	}
	return ports
}

// SetupHTTPPorts are the HTTP ports setup serves on in body, a zerops.yaml, by
// a service of serviceType (SetupPorts); none for a file that does not parse
// or does not hold it.
func SetupHTTPPorts(body, setup, serviceType string) []int {
	doc, err := ParseZeropsYmlContent([]byte(body), "")
	if err != nil || doc == nil {
		return nil
	}
	entry := doc.FindEntry(setup)
	if entry == nil {
		return nil
	}
	var ports []int
	for _, port := range SetupPorts(*entry, serviceType) {
		if IsHTTPPort(port) {
			ports = append(ports, port.Port)
		}
	}
	return ports
}

// SetupTakesAddress reports whether setup in body, a zerops.yaml, can have a
// public address in a service of serviceType: it serves HTTP (SetupPorts), or
// it still builds the template's page, whose part is not written yet. declared
// is false when body does not hold it.
func SetupTakesAddress(body, setup, serviceType string) (takes, declared bool) {
	doc, err := ParseZeropsYmlContent([]byte(body), "")
	if err != nil || doc == nil {
		return false, false
	}
	entry := doc.FindEntry(setup)
	if entry == nil {
		return false, false
	}
	return entry.deploysPlaceholder() || slices.ContainsFunc(SetupPorts(*entry, serviceType), IsHTTPPort), true
}

// SetupLists is setup's run.envVariables and build.envVariables in body, a
// zerops.yaml, its extends resolved: each list by name, string values only. A
// setup the file does not hold is an error.
func SetupLists(body, setup string) (run, build map[string]string, err error) {
	entry, _, _, err := previewSetupEntry(body, setup)
	if err != nil {
		return nil, nil, err
	}
	lists := [2]map[string]string{{}, {}}
	for i, section := range []string{"run", "build"} {
		block, _ := entry[section].(map[string]any)
		vars, _ := block["envVariables"].(map[string]any)
		for name, value := range vars {
			if text, ok := value.(string); ok {
				lists[i][name] = text
			}
		}
	}
	return lists[0], lists[1], nil
}

// BuildMissesVariable says that setup in body builds without name, a variable
// its service has. A build has the service's own as RUNTIME_<name> only, so it
// misses one its commands or build.envVariables read by the plain name, and one
// nothing in it mentions while it builds a static site, where no app reads it
// and no run.envReplace writes it into the files.
func BuildMissesVariable(body, setup, name string) bool {
	entry, _, _, err := previewSetupEntry(body, setup)
	if err != nil {
		return false
	}
	build, _ := entry["build"].(map[string]any)
	run, _ := entry["run"].(map[string]any)
	vars, _ := build["envVariables"].(map[string]any)
	plain := regexp.MustCompile(`\$(\{` + regexp.QuoteMeta(name) + `[}:|]|` + regexp.QuoteMeta(name) + `\b)`)
	for _, value := range vars {
		if plain.MatchString(fmt.Sprint(value)) {
			return true
		}
	}
	if _, given := vars[name]; given {
		return false
	}
	commands := slices.Concat(yamlStrings(build["prepareCommands"]), yamlStrings(build["buildCommands"]))
	if plain.MatchString(strings.Join(commands, "\n")) {
		return true
	}
	if _, replaced := run["envReplace"]; replaced {
		return false
	}
	base, _ := run["base"].(string)
	return strings.HasPrefix(base[strings.LastIndex(base, "/")+1:], "static")
}

// WirePreviewSetup is body, a zerops.yaml, with setup's run.envVariables and
// build.envVariables each rewritten by wire (docs/spec-mate.md §2.8e
// Wiring), so an address the build bakes in is the preview's too. shared are
// the project's variables the preview has a value of its own for, wired: a
// build reads a project's variable by its plain name, at main's previews, and a
// variable of the service only as RUNTIME_<name>, so each one the build does
// not name itself is given there, and a reference to it is written out. Every
// other byte of meaning stays: the copy lives for the deploy alone. A setup the
// file does not hold is an error.
func WirePreviewSetup(body, setup string, shared map[string]string, wire func(string) string) (string, error) {
	entry, raw, i, err := previewSetupEntry(body, setup)
	if err != nil {
		return "", err
	}
	for _, section := range []string{"run", "build"} {
		block, _ := entry[section].(map[string]any)
		vars, _ := block["envVariables"].(map[string]any)
		for name, value := range vars {
			if text, ok := value.(string); ok {
				vars[name] = wire(text)
			}
		}
	}
	build, _ := entry["build"].(map[string]any)
	if build != nil && len(shared) > 0 {
		build["envVariables"] = buildWithShared(build["envVariables"], shared)
	}
	raw.Zerops[i] = entry
	encoded, err := yaml.Marshal(raw)
	if err != nil {
		return "", fmt.Errorf("write the preview's setup: %w", err)
	}
	return string(encoded), nil
}

// buildWithShared is list, a build's variables, with shared in it.
func buildWithShared(list any, shared map[string]string) map[string]any {
	vars := map[string]any{}
	for name, value := range shared {
		vars[name] = value
	}
	own, _ := list.(map[string]any)
	for name, value := range own {
		text, ok := value.(string)
		if !ok {
			vars[name] = value
			continue
		}
		vars[name] = previewReference.ReplaceAllStringFunc(text, func(ref string) string {
			if value, ok := shared[ref[2:len(ref)-1]]; ok {
				return value
			}
			return ref
		})
	}
	return vars
}

var previewReference = regexp.MustCompile(`\$\{[A-Za-z0-9_]+\}`)

// previewZerops is a zerops.yaml as the preview's copy reads and writes it.
type previewZerops struct {
	Zerops []map[string]any `yaml:"zerops"`
	Other  map[string]any   `yaml:",inline"`
}

// previewSetupEntry is setup's entry in body, its extends resolved, the file
// as written, and the entry's index there.
func previewSetupEntry(body, setup string) (map[string]any, previewZerops, int, error) {
	var raw previewZerops
	if err := yaml.Unmarshal([]byte(body), &raw); err != nil {
		return nil, raw, 0, fmt.Errorf("read the preview's setup: %w", err)
	}
	resolved := bundle.ResolveExtends(raw.Zerops)
	i := slices.IndexFunc(resolved, func(entry map[string]any) bool { return entry["setup"] == setup })
	if i < 0 {
		return nil, raw, 0, fmt.Errorf("setup %s is not in the version's zerops.yaml", setup)
	}
	return resolved[i], raw, i, nil
}
