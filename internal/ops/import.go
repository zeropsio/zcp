package ops

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// ImportResult is returned after a successful API import.
type ImportResult struct {
	ProjectID   string                `json:"projectId"`
	ProjectName string                `json:"projectName"`
	Processes   []ImportProcessOutput `json:"processes"`
	Warnings    []string              `json:"warnings,omitempty"`
	Summary     string                `json:"summary,omitempty"`
	NextActions string                `json:"nextActions,omitempty"`
	// ProjectEnvsSet lists the keys applied from an inline project.vault or project.envVariables
	// block (Fix B1), sorted for deterministic output. Empty when the import
	// YAML carried no project: block.
	ProjectEnvsSet []string `json:"projectEnvsSet,omitempty"`
}

// ImportProcessOutput represents one process from the import result.
type ImportProcessOutput struct {
	ProcessID  string  `json:"processId"`
	ActionName string  `json:"actionName"`
	Status     string  `json:"status"`
	Service    string  `json:"service"`
	ServiceID  string  `json:"serviceId"`
	FailReason *string `json:"failReason,omitempty"`
}

// Import imports services from YAML into a project.
// Input: content XOR filePath (not both, not neither).
//
// Validation split: the Zerops API is the authoritative validator for every
// platform concept (service types, modes, field names, cross-field rules,
// hostname format). ZCP's pre-flight does only the things the API does NOT
// tell the LLM clearly:
//  1. `envVariables` at service level is deprecated and lands plain, so a
//     secret written there is stored readable — surfaced as a warning that
//     names the secret-shaped keys (serviceEnvVariablesWarnings).
//  2. A 'project:' section — WHITELISTED to `vault` and `envVariables` (Fix B1):
//     project.vault and project.envVariables are applied via the project-env channel (EnvSet)
//     before service creation, then stripped from the YAML sent to the
//     API. Any OTHER project.* field (preprocessor, scaling, name, ...)
//     still hard-rejects with a specific code instead of the generic
//     projectImport error — full project YAML belongs to project creation
//     (zcli or web UI), not zerops_import which operates inside an
//     existing project.
//
// Everything else — field names, hostname format, mode enums, type
// existence — the API catches with structured meta that PlatformError.APIMeta
// now propagates to the LLM (see plans/api-validation-plumbing.md).
//
// override: when true, sets `override: true` on every service so the API
// replaces existing service stacks instead of rejecting with
// serviceStackNameUnavailable.
//
// bearerOn: in a Mate, zcp's own service id, on which the bearer reference of
// each pool the import creates is written (WritePoolBearerReference, DP-3); a
// write that fails is a warning. "" outside a Mate, where nothing is written.
func Import(
	ctx context.Context,
	client platform.Client,
	projectID string,
	content string,
	filePath string,
	override bool,
	bearerOn string,
) (*ImportResult, error) {
	yamlContent, err := resolveInput(content, filePath)
	if err != nil {
		return nil, err
	}

	// Parse YAML into generic map for the ZCP-specific preflights.
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(yamlContent), &doc); err != nil {
		return nil, platform.NewPlatformError(
			platform.ErrInvalidImportYml,
			fmt.Sprintf("invalid YAML: %v", err),
			"Check YAML syntax",
		)
	}
	if err := refuseOpenServices(doc); err != nil {
		return nil, err
	}
	// Read before markServiceSecrets moves envSecrets into vault, so each
	// key is named where the person wrote it.
	redacted := RedactedValues(doc)

	// A service that holds data is never sent for an override: its entry
	// leaves the document (docs/spec-workflows.md §8 DR-4). Decided before the
	// project block below writes anything, so a refusal leaves nothing behind.
	overridden, err := overriddenServices(ctx, client, projectID, doc, override)
	if err != nil {
		return nil, err
	}
	replaced, kept, err := keepDataServices(doc, overridden)
	if err != nil {
		return nil, err
	}

	// Process project: block if present — K12 in the validation-plumbing
	// plan, extended by Fix B1. Whitelist policy: only `envVariables` is
	// supported at import time — it goes through the existing project-env
	// channel (EnvSet), and the project: key is stripped before the YAML goes
	// to the API. Any other project.* field (preprocessor, scaling, name,
	// ...) still rejects with the specific IMPORT_HAS_PROJECT code instead
	// of the generic projectImport error, because the resolution ("remove
	// it, use project creation instead") is unambiguous.
	//
	// The block is only read here; its values are written last, right before
	// the services are sent (IM-PROJECT-LAST).
	values, hasProject, err := takeProjectBlock(doc)
	if err != nil {
		return nil, err
	}

	// With override, every service of the document is marked, so Zerops
	// replaces the one of its name instead of refusing the name.
	if override {
		entries, _ := doc["services"].([]any)
		for _, svc := range entries {
			if entry, ok := svc.(map[string]any); ok {
				entry["override"] = true
			}
		}
	}

	// An app's own values reach Zerops through the import itself, so the
	// name rule is written into them here: envSecrets (deprecated) moves into
	// vault, and a secret-shaped name without a flag of its own goes in
	// sensitive.
	secretsMarked, err := markServiceSecrets(doc)
	if err != nil {
		return nil, err
	}

	memoryRaised := false
	services, _ := doc["services"].([]any)
	for _, raw := range services {
		if entry, ok := raw.(map[string]any); ok && bundle.ApplyRuntimeResourceFloor(entry) {
			memoryRaised = true
		}
	}

	// Serialize any mutations together and keep the preprocessor header,
	// without which every `<@…>` would be stored as literal text.
	if hasProject || override || len(kept) > 0 || secretsMarked || memoryRaised {
		remarshaled, err := yaml.Marshal(doc)
		if err != nil {
			return nil, platform.NewPlatformError(
				platform.ErrInvalidImportYml,
				fmt.Sprintf("render service import: %v", err),
				"Report this as a zcp bug.",
			)
		}
		yamlContent = preprocessorHeader(yamlContent) + string(remarshaled)
	}

	warnings := serviceEnvVariablesWarnings(doc)
	if notice := redactedImportWarning(redacted); notice != "" {
		warnings = append(warnings, notice)
	}

	if len(replaced) > 0 {
		warnings = append(warnings, fmt.Sprintf(
			"The import replaced %s: what ran there and the files written to its containers, /var/www/<hostname>/ included, are gone. Deploy the code again; the service keeps its id, its variables and its subdomain.",
			strings.Join(replaced, ", "),
		))
	}
	if len(kept) > 0 {
		warnings = append(warnings, fmt.Sprintf(
			"The import left %s as it is: an override never replaces a service that holds data. Change its scale with zerops_scale.",
			strings.Join(kept, ", "),
		))
	}

	// Wait for any DELETING services with conflicting hostnames to finish.
	// Race prevention, not validation — API would reject the import with a
	// timing-dependent error and the LLM would have to retry anyway.
	hostnames := extractHostnames(doc)
	if err := waitForDeletingServices(ctx, client, projectID, hostnames); err != nil {
		return nil, err
	}

	projectEnvsSet, err := values.write(ctx, client, projectID)
	if err != nil {
		return nil, err
	}
	written := ""
	if len(projectEnvsSet) > 0 {
		written = "the project's values from this import are already written: " + strings.Join(projectEnvsSet, ", ")
	}

	sent := time.Now()
	result, err := client.ImportServices(ctx, projectID, yamlContent)
	fmt.Fprintf(os.Stderr, "[zcp] import of %s into project %s answered in %d ms (err %v)\n", strings.Join(hostnames, ", "), projectID, time.Since(sent).Milliseconds(), err)
	if platform.IsUncertain(err) {
		// No answer within the request bound (IM-UNANSWERED): the answer says
		// so and nothing else. zcp looks nothing up and sends nothing again;
		// the import may or may not be running.
		return nil, withNote(platform.NewPlatformError(platform.ErrZeropsWriteUncertain,
			fmt.Sprintf("Zerops did not answer the import of %s into project %s within %s (%v). The import may or may not be running.", strings.Join(hostnames, ", "), projectID, platform.DefaultAPITimeout, err),
			"Nothing was sent again. Read the project's services with zerops_discover before any new import."), written)
	}
	if err != nil {
		return nil, withNote(err, written)
	}

	var processes []ImportProcessOutput
	for _, ss := range result.ServiceStacks {
		for _, p := range ss.Processes {
			processes = append(processes, ImportProcessOutput{
				ProcessID:  p.ID,
				ActionName: p.ActionName,
				Status:     p.Status,
				Service:    ss.Name,
				ServiceID:  ss.ID,
				FailReason: p.FailReason,
			})
		}
	}

	out := &ImportResult{
		ProjectID:      result.ProjectID,
		ProjectName:    result.ProjectName,
		Processes:      processes,
		Warnings:       warnings,
		ProjectEnvsSet: projectEnvsSet,
	}
	writeCreatedPoolBearers(ctx, client, bearerOn, doc, out)
	return out, nil
}

// writeCreatedPoolBearers writes, on zcp's service selfID, the bearer
// reference of each pool out created: a pool-typed service of doc with a
// process of its own. A write that fails is a warning
// naming the variable; the pool's leases are refused until zcp's next start
// writes it. selfID "" writes nothing.
func writeCreatedPoolBearers(ctx context.Context, client platform.Client, selfID string, doc map[string]any, out *ImportResult) {
	if selfID == "" {
		return
	}
	services, _ := doc["services"].([]any)
	for _, raw := range services {
		entry, _ := raw.(map[string]any)
		pool, _ := entry["hostname"].(string)
		typ, _ := entry["type"].(string)
		if pool == "" || !topology.IsPoolType(typ) ||
			!slices.ContainsFunc(out.Processes, func(p ImportProcessOutput) bool { return p.Service == pool }) {
			continue
		}
		if _, err := WritePoolBearerReference(ctx, client, selfID, pool); err != nil {
			key, _ := PoolBearerReference(pool)
			out.Warnings = append(out.Warnings, fmt.Sprintf("The pool %s was created, but its bearer reference %s was not written on this zcp service: %s. Its leases are refused until zcp writes it at its next start.", pool, key, platform.WordsOf(err)))
		}
	}
}

// extractHostnames parses service hostnames from the parsed import YAML document.
func extractHostnames(doc map[string]any) []string {
	raw, ok := doc["services"]
	if !ok {
		return nil
	}
	servicesList, ok := raw.([]any)
	if !ok {
		return nil
	}
	var hostnames []string
	for _, svc := range servicesList {
		svcMap, ok := svc.(map[string]any)
		if !ok {
			continue
		}
		if h, ok := svcMap["hostname"].(string); ok && h != "" {
			hostnames = append(hostnames, h)
		}
	}
	return hostnames
}

// deletingWait bounds the wait for services of the plan's hostnames that
// Zerops is still deleting: a delete of a service took under a minute live.
const deletingWait = 5 * time.Minute

// waitForDeletingServices waits until no service of hostnames is DELETING.
// It follows each deletion's Zerops process by its id (the project's direct
// process list, lag-free), then reads the services again by a wait's clock
// until none conflicts, all within deletingWait. A wait that stops
// first is ErrAPITimeout naming the services and the processes still
// deleting them.
func waitForDeletingServices(
	ctx context.Context,
	client platform.Client,
	projectID string,
	hostnames []string,
) error {
	if len(hostnames) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, deletingWait)
	defer cancel()
	wantSet := make(map[string]bool, len(hostnames))
	for _, h := range hostnames {
		wantSet[h] = true
	}
	deleting := func(ctx context.Context) (map[string]string, error) {
		services, err := client.ListServicesDirect(ctx, projectID)
		if err != nil {
			return nil, fmt.Errorf("list services for DELETING check: %w", err)
		}
		out := map[string]string{}
		for _, svc := range services {
			if platform.ServiceDeleting(svc.Status) && wantSet[svc.Name] {
				out[svc.ID] = svc.Name
			}
		}
		return out, nil
	}
	first, err := deleting(ctx)
	if err != nil || len(first) == 0 {
		return err
	}
	stillDeleting := func(names []string, cause error) error {
		return platform.NewPlatformError(platform.ErrAPITimeout,
			fmt.Sprintf("Zerops is still deleting service(s) %v the import names: %v", names, cause),
			"Nothing failed. Import again once they are gone, or use a different hostname.")
	}
	if processes, err := client.GetProjectProcessesDirect(ctx, projectID); err == nil {
		for _, p := range processes {
			if !IsProcessLive(p.Status) || !slices.ContainsFunc(p.ServiceStacks, func(ref platform.ServiceStackRef) bool { return first[ref.ID] != "" }) {
				continue
			}
			_, err := FollowProcess(ctx, client, p.ID, nil)
			var running *StillRunningError
			switch {
			case errors.As(err, &running):
				return stillDeleting(slices.Sorted(maps.Values(first)), err)
			case ctx.Err() != nil:
				return ctx.Err()
			}
			// Another read error leaves the services' own status to decide.
		}
	}
	read := func(ctx context.Context) ([]string, bool, error) {
		now, err := deleting(ctx)
		return slices.Sorted(maps.Values(now)), len(now) == 0, err
	}
	names, err := wait[[]string]{timeout: deletingWait, pushes: client.Pushes, read: read}.await(ctx)
	if errors.Is(err, errWaitUp) || errors.Is(err, context.DeadlineExceeded) {
		return stillDeleting(names, fmt.Errorf("they still read DELETING after %s", deletingWait))
	}
	return err
}

// resolveInput resolves content XOR filePath into YAML content string.
func resolveInput(content, filePath string) (string, error) {
	if content != "" && filePath != "" {
		return "", platform.NewPlatformError(
			platform.ErrInvalidUsage,
			"provide either content or filePath, not both",
			"Use content for inline YAML or filePath for a file",
		)
	}
	if content == "" && filePath == "" {
		return "", platform.NewPlatformError(
			platform.ErrInvalidUsage,
			"provide either content or filePath",
			"Use content for inline YAML or filePath for a file",
		)
	}
	if filePath != "" {
		data, err := os.ReadFile(filePath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", platform.NewPlatformError(
					platform.ErrFileNotFound,
					fmt.Sprintf("file not found: %s", filePath),
					"Check the file path",
				)
			}
			return "", platform.NewPlatformError(
				platform.ErrFileNotFound,
				fmt.Sprintf("read file: %v", err),
				"Check file permissions",
			)
		}
		return string(data), nil
	}
	return content, nil
}

// vaultItem is one value of an import `vault:` block: `KEY: value`, or
// `KEY: {value: …, sensitive: …}` (the import schema's two forms).
type vaultItem struct {
	value     string
	sensitive *bool
}

func parseVaultItem(block, key string, raw any) (vaultItem, error) {
	object, ok := raw.(map[string]any)
	if !ok {
		if raw == nil {
			return vaultItem{}, nil
		}
		return vaultItem{value: fmt.Sprint(raw)}, nil
	}
	value, ok := object["value"]
	if !ok {
		return vaultItem{}, platform.NewPlatformError(
			platform.ErrInvalidImportYml,
			fmt.Sprintf("%s.%s has no value", block, key),
			"Write `KEY: value`, or `KEY: {value: …, sensitive: true}`.",
		)
	}
	item := vaultItem{}
	if value != nil {
		item.value = fmt.Sprint(value)
	}
	if flag, ok := object["sensitive"].(bool); ok {
		item.sensitive = &flag
	}
	return item, nil
}

// serviceEnvVariablesWarnings warns about each service carrying a
// service-level `envVariables` block. The API accepts it and creates its
// values as the service's env, but the import schema marks it deprecated in
// favour of `vault`, and every value lands plain: the schema defines them as
// non-sensitive and zcp's name rule (markServiceSecrets) reads only vault, so
// a secret written there is stored readable. The warning says so and names
// the secret-shaped keys (topology.DefaultSensitiveValue); the block itself
// reaches the API as written (docs/spec-zerops-env-lifecycle.md §8b).
func serviceEnvVariablesWarnings(doc map[string]any) []string {
	services, ok := doc["services"].([]any)
	if !ok {
		return nil
	}
	var warnings []string
	for _, raw := range services {
		svc, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		block, has := svc["envVariables"]
		if !has {
			continue
		}
		hostname, _ := svc["hostname"].(string)
		warning := fmt.Sprintf(
			"service %q: 'envVariables' is deprecated — the import schema says use 'vault'. Its values are still created as the service's env, every one plain (not sensitive). Write the service's own values under 'vault' (a secret as {value: …, sensitive: true}), or runtime config in zerops.yaml run.envVariables.",
			hostname,
		)
		values, _ := block.(map[string]any)
		var secrets []string
		for key, rawValue := range values {
			value := ""
			if rawValue != nil {
				value = fmt.Sprint(rawValue)
			}
			if topology.DefaultSensitiveValue(key, value) {
				secrets = append(secrets, key)
			}
		}
		if len(secrets) > 0 {
			sort.Strings(secrets)
			warning += fmt.Sprintf(
				" Secret-shaped names stored plain here: %s — under 'vault' they are stored sensitive.",
				strings.Join(secrets, ", "),
			)
		}
		warnings = append(warnings, warning)
	}
	return warnings
}

// markServiceSecrets writes the name rule into each service's own values:
// its envSecrets move into its vault, and every vault value whose name says
// secret (topology.DefaultSensitive) and that carries no flag of its own becomes
// `{value, sensitive: true}`. An empty value goes plain, as writtenSensitive
// says. A key in both keeps its vault entry. Reports whether anything changed.
func markServiceSecrets(doc map[string]any) (bool, error) {
	services, ok := doc["services"].([]any)
	if !ok {
		return false, nil
	}
	changed := false
	for _, raw := range services {
		svc, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		vault, _ := svc["vault"].(map[string]any)
		if secrets, ok := svc["envSecrets"].(map[string]any); ok {
			if vault == nil {
				vault = map[string]any{}
			}
			for key, value := range secrets {
				if _, held := vault[key]; !held {
					vault[key] = value
				}
			}
			delete(svc, "envSecrets")
			svc["vault"] = vault
			changed = true
		}
		for key, raw := range vault {
			hostname, _ := svc["hostname"].(string)
			item, err := parseVaultItem("services["+hostname+"].vault", key, raw)
			if err != nil {
				return false, err
			}
			if item.value == "" {
				if item.sensitive != nil && *item.sensitive {
					vault[key] = ""
					changed = true
				}
				continue
			}
			if item.sensitive != nil || !topology.DefaultSensitiveValue(key, item.value) {
				continue
			}
			vault[key] = map[string]any{"value": item.value, "sensitive": true}
			changed = true
		}
	}
	return changed, nil
}

// preprocessorHeader is the preprocessor line an import YAML opens with, if
// it does — `#zeropsPreprocessor=on` or `#yamlPreprocessor=on`, as written —
// ready to put back in front of a re-serialized document.
func preprocessorHeader(content string) string {
	for line := range strings.SplitSeq(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		compact := strings.ReplaceAll(trimmed, " ", "")
		if strings.EqualFold(compact, "#zeropsPreprocessor=on") || strings.EqualFold(compact, "#yamlPreprocessor=on") {
			return trimmed + "\n"
		}
		return ""
	}
	return ""
}

// projectValues are the values an import's project block sets.
type projectValues struct {
	pairs []string        // KEY=value, in key order
	flags map[string]bool // the keys that say themselves whether they are sensitive
}

// takeProjectBlock takes the project block out of an import's document, and
// writes nothing. Only `vault` and `envVariables` are supported at import time;
// any other project.* field rejects with the specific IMPORT_HAS_PROJECT code.
func takeProjectBlock(doc map[string]any) (projectValues, bool, error) {
	projectBlock, hasProject := doc["project"].(map[string]any)
	if !hasProject {
		return projectValues{}, false, nil
	}
	for key := range projectBlock {
		if key != "envVariables" && key != "vault" {
			return projectValues{}, false, platform.NewPlatformError(
				platform.ErrImportHasProject,
				fmt.Sprintf("import YAML project.%s is not supported at import time — zerops_import operates within the existing project", key),
				"Remove project."+key+" — only project.vault (and the deprecated project.envVariables) is supported inline (applied automatically before services are created). Other project.* fields belong to project creation (zcli or web UI). To set them on the existing project first, use `zerops_env action=\"set\" project=true variables=[\"<KEY>=<value>\"]` (preprocessor directives like `<@generateRandomString(<32>)>` are passed literally and evaluated server-side).",
			)
		}
	}
	values := projectValues{flags: map[string]bool{}}
	keys := map[string]bool{}
	if envVarsRaw, ok := projectBlock["envVariables"].(map[string]any); ok {
		for k, v := range envVarsRaw {
			keys[k] = true
			values.pairs = append(values.pairs, fmt.Sprintf("%s=%v", k, v))
		}
	}
	if vaultRaw, ok := projectBlock["vault"].(map[string]any); ok {
		for k, raw := range vaultRaw {
			item, err := parseVaultItem("project.vault", k, raw)
			if err != nil {
				return projectValues{}, false, err
			}
			if keys[k] {
				return projectValues{}, false, platform.NewPlatformError(platform.ErrInvalidImportYml,
					fmt.Sprintf("import YAML sets %s twice: in project.vault and in project.envVariables", k),
					"Keep it in project.vault only (project.envVariables is deprecated). Nothing was written.")
			}
			values.pairs = append(values.pairs, k+"="+item.value)
			if item.sensitive != nil {
				values.flags[k] = *item.sensitive
			}
		}
	}
	sort.Strings(values.pairs) // deterministic ordering — map iteration is not
	delete(doc, "project")
	return values, true, nil
}

// write sets the values in one pass through the project-env channel, so
// generated ones share one expansion store, and returns their keys.
func (p projectValues) write(ctx context.Context, client platform.Client, projectID string) ([]string, error) {
	if len(p.pairs) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(p.pairs))
	for _, pair := range p.pairs {
		key, _, _ := strings.Cut(pair, "=")
		keys = append(keys, key)
	}
	if sent, err := EnvSetEach(ctx, client, projectID, "", true, p.pairs, p.flags); err != nil {
		err = fmt.Errorf("apply project values from import: %w", err)
		if sent == nil {
			return nil, err
		}
		return nil, withNote(err, "some of the project's values from this import may be written already: "+strings.Join(keys, ", "))
	}
	return keys, nil
}
