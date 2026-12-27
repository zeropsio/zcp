package bundle

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/topology"
)

// preprocessorHeader is prepended verbatim as line 1 of import.yaml
// when any value contains a `<@...>` directive. Platform preprocessor
// skips expansion if this header is missing or not on line 1.
const preprocessorHeader = "#zeropsPreprocessor=on\n"

// autoSecretPreprocessor is the preprocessor directive emitted for
// SecretClassAutoSecret envs — the target project generates a fresh
// random 32-char string on re-import.
const autoSecretPreprocessor = "<@generateRandomString(<32>)>"

// ExternalSecretPlaceholder is the literal value emitted for
// SecretClassExternalSecret envs with a non-empty source value. The
// new project's owner replaces this in the Zerops dashboard (or via
// `zerops_env action=set`) before the runtime depends on the value.
//
// We emit a literal string (not a preprocessor function) because the
// platform's preprocessor `pickRandom(<a>, <b>, ...)` syntax requires
// `<value>` wrapping per docs (zerops-docs/references/import-yaml/
// pre-processor.mdx), and the previous emission
// `<@pickRandom(["REPLACE_ME"])>` was JSON-array form which the
// platform rejects with `yamlPreprocessingError: variable
// [["REPLACE_ME"]] not found`. A literal string surfaces the
// placeholder verbatim to the user — clearer + always-importable.
//
// A maintainer hit this in a real launch 2026-05-16: GIT_TOKEN+ZCP_API_KEY
// classified external-secret → import refused with 8 field errors.
// Workaround was reclassifying to plain-config; permanent fix is
// this constant.
// ExternalSecretPlaceholder is also consumed by the existing-project
// mutation path (internal/tools/launch_existing.go) where CreateProjectEnv
// bypasses the preprocessor — the value lands in the target as-is, so the
// same literal "REPLACE_ME" surfaces verbatim to the operator.
const ExternalSecretPlaceholder = "REPLACE_ME"

// composeProjectVault applies the classification buckets to the project's
// variables snapshot. Returns the project's `vault:` block keyed by env name
// — each value sensitive per newVaultValue, a generated value or a
// placeholder counting as a secret — plus per-env warnings for buckets that
// need explicit user review.
func composeProjectVault(
	envs []ProjectEnvVar,
	classifications map[string]topology.SecretClassification,
) (map[string]vaultValue, []string) {
	out := map[string]vaultValue{}
	var warnings []string

	for _, env := range envs {
		bucket := classifications[env.Key]
		if warning, held := HeldBack("env", env, bucket); held {
			out[env.Key] = newVaultValue(env.Key, ExternalSecretPlaceholder, true)
			warnings = append(warnings, warning)
			continue
		}
		switch bucket {
		case topology.SecretClassInfrastructure, topology.SecretClassExclude:
			// Infrastructure: resolves at re-import via managed refs.
			// Exclude: stale env the user chose to drop — emit nothing.
			continue
		case topology.SecretClassAutoSecret:
			out[env.Key] = newVaultValue(env.Key, autoSecretPreprocessor, true)
		case topology.SecretClassExternalSecret:
			if env.Value == "" {
				out[env.Key] = newVaultValue(env.Key, "", true)
				warnings = append(warnings, fmt.Sprintf(
					"env %q: empty external secret — review before publish (plan §3.4 M4)", env.Key))
			} else {
				out[env.Key] = newVaultValue(env.Key, ExternalSecretPlaceholder, true)
				warnings = append(warnings, fmt.Sprintf(
					"env %q: external-secret bucket — value set to placeholder %q in target yaml; replace in Zerops dashboard (or via `zerops_env action=set`) before the runtime depends on it",
					env.Key, ExternalSecretPlaceholder))
				if isLikelySentinel(env.Value) {
					warnings = append(warnings, fmt.Sprintf(
						"env %q: external secret value matches a known sentinel/test pattern — verify classification (PlainConfig may be more appropriate; plan §3.4 M4)",
						env.Key))
				}
			}
		case topology.SecretClassPlainConfig:
			out[env.Key] = newVaultValue(env.Key, env.Value, false)
		case topology.SecretClassUnset:
			out[env.Key] = newVaultValue(env.Key, env.Value, false)
			warnings = append(warnings, fmt.Sprintf(
				"env %q: not classified — emitted as plain-config; classify before publish (plan §3.4)", env.Key))
		default:
			out[env.Key] = newVaultValue(env.Key, env.Value, false)
			warnings = append(warnings, fmt.Sprintf(
				"env %q: unknown classification %q — emitted as plain-config", env.Key, bucket))
		}
	}

	return out, warnings
}

// composeServiceVault renders a runtime's per-service user-set env
// layer (the slim service /env USER layer minus the yaml-baked mirror)
// into the `vault:` block of the runtime's import.yaml entry, applying
// the same classification buckets as project envs — with one critical
// difference: the UNSET / unknown default is SECRET-SAFE. These entries
// are user-set service data (e.g. an API key set via `zerops_env set
// serviceHostname=X`); emitting an unclassified one verbatim would leak
// the secret into the committed bundle, so an unclassified entry collapses
// to the REPLACE_ME placeholder (never the source value). The
// classify-prompt surfaces these keys so the agent can reclassify (e.g.
// plain-config for non-secret config) before publish (GAP0-1/GAP0-2).
func composeServiceVault(
	envs []ProjectEnvVar,
	classifications map[string]topology.SecretClassification,
) (map[string]vaultValue, []string) {
	out := map[string]vaultValue{}
	var warnings []string

	for _, env := range envs {
		if warning, held := HeldBack("service env", env, classifications[env.Key]); held {
			out[env.Key] = newVaultValue(env.Key, ExternalSecretPlaceholder, true)
			warnings = append(warnings, warning)
			continue
		}
		switch classifications[env.Key] {
		case topology.SecretClassInfrastructure, topology.SecretClassExclude:
			// Infrastructure resolves at re-import via the managed service
			// ref; exclude is a stale env the user chose to drop.
			continue
		case topology.SecretClassAutoSecret:
			out[env.Key] = newVaultValue(env.Key, autoSecretPreprocessor, true)
		case topology.SecretClassPlainConfig:
			out[env.Key] = newVaultValue(env.Key, env.Value, false)
		case topology.SecretClassExternalSecret:
			out[env.Key] = newVaultValue(env.Key, ExternalSecretPlaceholder, true)
			warnings = append(warnings, fmt.Sprintf(
				"service env %q: external-secret — emitted as placeholder %q in its vault; set the real value in the target (Zerops dashboard or `zerops_env action=set serviceHostname=…`) before the runtime depends on it",
				env.Key, ExternalSecretPlaceholder))
		case topology.SecretClassUnset:
			// SECRET-safe: an unclassified user-set service env NEVER
			// leaks its source value — it collapses to the placeholder.
			out[env.Key] = newVaultValue(env.Key, ExternalSecretPlaceholder, true)
			warnings = append(warnings, fmt.Sprintf(
				"service env %q: user-set but not classified — emitted as placeholder %q (secret-safe default); classify it (plain-config if it is non-secret config) before publish",
				env.Key, ExternalSecretPlaceholder))
		default:
			// Unknown future bucket: stay secret-safe.
			out[env.Key] = newVaultValue(env.Key, ExternalSecretPlaceholder, true)
			warnings = append(warnings, fmt.Sprintf(
				"service env %q: unknown classification %q — emitted as placeholder %q (secret-safe)",
				env.Key, classifications[env.Key], ExternalSecretPlaceholder))
		}
	}
	return out, warnings
}

// addPreprocessorHeader prepends `#zeropsPreprocessor=on\n` to body when
// any rendered vault value (across the given blocks — the project's and/or a
// service's) carries a `<@...>` directive. Header MUST be line 1 or the
// platform preprocessor skips expansion on import.
func addPreprocessorHeader(body string, vaults ...map[string]vaultValue) string {
	for _, m := range vaults {
		for _, v := range m {
			if usesPreprocessorDirective(v.value) {
				return preprocessorHeader + body
			}
		}
	}
	return body
}

// setupNamesInZeropsYAML parses a zerops.yaml body and returns the names of its
// `zerops:` list `setup:` blocks, in document order. Single parser the strict
// verify (export) and the reconcile-and-adopt (launch) policies both build on.
func setupNamesInZeropsYAML(body string) ([]string, error) {
	if strings.TrimSpace(body) == "" {
		return nil, fmt.Errorf("zerops.yaml body is empty (chain to scaffold-zerops-yaml)")
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		return nil, fmt.Errorf("parse zerops.yaml: %w", err)
	}
	setups, ok := doc["zerops"].([]any)
	if !ok {
		return nil, fmt.Errorf("zerops.yaml missing top-level 'zerops:' list")
	}
	var names []string
	for _, item := range setups {
		if m, ok := item.(map[string]any); ok {
			if name, ok := m["setup"].(string); ok && name != "" {
				names = append(names, name)
			}
		}
	}
	return names, nil
}

// verifyZeropsYAMLSetup confirms the body is a parseable zerops.yaml with a
// `zerops:` list containing an entry whose `setup:` matches the requested name.
// Strict (no adoption) — export is an identity snapshot of the live source, so
// a name mismatch there is a real defect, not a healthy state to straighten.
func verifyZeropsYAMLSetup(body, setupName string) error {
	names, err := setupNamesInZeropsYAML(body)
	if err != nil {
		return err
	}
	if slices.Contains(names, setupName) {
		return nil
	}
	return fmt.Errorf("zerops.yaml does not contain setup %q (chain to scaffold-zerops-yaml or correct the setup name)", setupName)
}

// reconcileZeropsYAMLSetup is the launch-side policy: it confirms the requested
// setup exists, but when the requested name is ABSENT and the file declares
// EXACTLY ONE setup block it reconciles toward that block (adopted=true) rather
// than aborting the bundle. A single setup is unambiguous — a user with one
// hand-written `setup: production` block while the cascade resolved the legacy
// "prod" default is a healthy, deployable state we straighten toward, never
// reject. Genuine ambiguity (multiple blocks, none matching) and an
// empty/unparseable file still error.
func reconcileZeropsYAMLSetup(body, requested string) (resolved string, adopted bool, err error) {
	names, err := setupNamesInZeropsYAML(body)
	if err != nil {
		return "", false, err
	}
	if slices.Contains(names, requested) {
		return requested, false, nil
	}
	switch len(names) {
	case 0:
		return "", false, fmt.Errorf("zerops.yaml has no named setup blocks (chain to scaffold-zerops-yaml)")
	case 1:
		return names[0], true, nil
	default:
		return "", false, fmt.Errorf("zerops.yaml does not contain setup %q and declares multiple setups %v — pass prodSetupNameOverride to pick one", requested, names)
	}
}

// composeLaunchTags returns the canonical tag set for a launch
// bundle. "env:prod" + "source-project:<sourceID>" + "managed-by:zcp-launch"
// are always emitted; AdditionalTags are appended in order
// (deduplicated).
func composeLaunchTags(sourceProjectID string, additional []string) []string {
	tags := []string{
		"env:prod",
		"source-project:" + sourceProjectID,
		"managed-by:zcp-launch",
	}
	seen := map[string]bool{
		tags[0]: true,
		tags[1]: true,
		tags[2]: true,
	}
	for _, t := range additional {
		if t == "" {
			continue
		}
		if seen[t] {
			continue
		}
		tags = append(tags, t)
		seen[t] = true
	}
	return tags
}

type SourceReview uint8

const (
	SourceUnreviewed SourceReview = iota
	SourceUnchanged
	SourceChanged
)

// CompareSource distinguishes a direct launch or a cleared review from a match.
func (b *LaunchBundle) CompareSource(baseline SourceSnapshot) SourceReview {
	switch baseline {
	case SourceSnapshot{}:
		return SourceUnreviewed
	case b.SourceSnapshot:
		return SourceUnchanged
	default:
		return SourceChanged
	}
}

// Baseline is the snapshot that later launches are compared with. An
// incomplete read gives none, so the next complete one is recorded instead.
func (b *LaunchBundle) Baseline() SourceSnapshot {
	if b.SourceIncomplete {
		return SourceSnapshot{}
	}
	return b.SourceSnapshot
}

// sourceSnapshot records the source before launch applies production choices.
// Sorting copies keeps discovery order out of the comparison and import order intact.
func (in LaunchBundleInputs) sourceSnapshot() (SourceSnapshot, error) {
	var gitLines, yamlLines, services []string
	for _, r := range in.Runtimes {
		gitLines = append(gitLines, r.SourceName+":"+r.GitCommitSHA)
		yamlLines = append(yamlLines, r.SourceName+":"+sha256Hex(r.ZeropsYAMLBody))

		// Commit and file have their own digests. The caller chooses the
		// production name, setup and container counts.
		r.GitCommitSHA, r.ZeropsYAMLBody = "", ""
		r.ProdHostname, r.SetupName, r.SetupProvenance = "", "", ""
		r.MinContainers, r.MaxContainers = 0, 0
		r.RepoURL = topology.CanonicalRepoURL(r.RepoURL)
		r.ServiceEnvs = orderedLaunchEnvs(r.ServiceEnvs)
		row, err := snapshotRow(r)
		if err != nil {
			return SourceSnapshot{}, fmt.Errorf("snapshot runtime %q: %w", r.SourceName, err)
		}
		services = append(services, row)
	}
	for _, m := range in.ManagedServices {
		row, err := snapshotRow(m)
		if err != nil {
			return SourceSnapshot{}, fmt.Errorf("snapshot service %q: %w", m.Hostname, err)
		}
		services = append(services, row)
	}
	project, err := snapshotRow(orderedLaunchEnvs(in.ProjectEnvs))
	if err != nil {
		return SourceSnapshot{}, fmt.Errorf("snapshot project variables: %w", err)
	}
	slices.Sort(gitLines)
	slices.Sort(yamlLines)
	slices.Sort(services)
	return SourceSnapshot{
		GitCommitSHA:      sha256Hex(strings.Join(gitLines, "\n")),
		ZeropsYAMLSHA256:  sha256Hex(strings.Join(yamlLines, "\n")),
		ProjectEnvsDigest: sha256Hex(project),
		ServiceListDigest: sha256Hex(strings.Join(services, "\n")),
	}, nil
}

// snapshotRow is v in full, so a field added to it later is compared too.
func snapshotRow(v any) (string, error) {
	row, err := json.Marshal(v)
	return string(row), err
}

func orderedLaunchEnvs(envs []ProjectEnvVar) []ProjectEnvVar {
	ordered := append([]ProjectEnvVar{}, envs...)
	slices.SortStableFunc(ordered, func(a, b ProjectEnvVar) int { return cmp.Compare(a.Key, b.Key) })
	return ordered
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
