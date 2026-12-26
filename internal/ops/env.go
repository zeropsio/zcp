package ops

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/zeropsio/zcp/internal/ops/wiring"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/preprocess"
	"github.com/zeropsio/zcp/internal/topology"
)

// apiCodeUserDataDuplicateKey is the Zerops API error for a service userData
// write on a key already owned by yaml run.envVariables (the yaml var owns the
// key; spec §1). Surfaced raw it's cryptic — EnvSet translates it.
const apiCodeUserDataDuplicateKey = "userDataDuplicateKey"

// apiCodeProjectEnvDuplicateKey is the Zerops API error for a create of a
// project variable whose key the project holds, in any case.
const apiCodeProjectEnvDuplicateKey = "projectEnvDuplicateKey"

// apiCodeUserDataDeleteForbidden is the Zerops API error for a DELETE on a
// yaml-baked run.envVariables key's read-only mirror on the slim service
// env (spec-zerops-env-lifecycle.md §1, [LIVE 08-21]: since 2026-08 those
// keys are ALSO present on GET service-stack/{id}/env, not just the
// app-version surface). Surfaced raw it's cryptic — EnvSet/EnvDelete
// translate it to the same "edit zerops.yaml + redeploy" guidance as the
// create-side userDataDuplicateKey.
const apiCodeUserDataDeleteForbidden = "userDataDeleteForbidden"

// apiCodeAppVersionNotFound is the Zerops API error for a read of an app
// version that was deleted.
const apiCodeAppVersionNotFound = "appVersionNotFound"

// yamlOwnedKeyError is the actionable guidance returned when a service-scope
// env write collides with a key owned by zerops.yaml run.envVariables —
// either CreateServiceEnvVar hit userDataDuplicateKey (the key already
// exists as the yaml-baked read-only mirror) or the pre-create
// DeleteUserData hit userDataDeleteForbidden (the existing record IS that
// read-only mirror). Both signals mean the same thing to the caller: the
// value lives in zerops.yaml, not in the service env store.
// service is the hostname when the caller has it, else the service ID.
func yamlOwnedKeyError(key, service string) error {
	return platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("env key %q is owned by %s's zerops.yaml run.envVariables — a yaml-baked key cannot be overridden at service scope. Edit zerops.yaml and redeploy to change its value.", key, service),
		"Either change the value in zerops.yaml and redeploy, or remove the key from run.envVariables to make it settable at service scope.")
}

// hasAPICode reports whether err carries a *platform.PlatformError with the
// given platform APICode (the raw code survives every wrap in the chain).
func hasAPICode(err error, code string) bool {
	var pe *platform.PlatformError
	return errors.As(err, &pe) && pe.APICode == code
}

// credentialValueKeys are ZCP-owned credential env-var names whose VALUE must
// be masked client-side whenever a response would echo it (zerops_discover
// includeEnvValues=true), whatever flag the row carries: a row written
// before the flag persisted at project scope, or written plain by hand,
// reads back verbatim (spec-zerops-env-lifecycle.md §7), and any value dump
// would leak it. Masked regardless of the owning service type. Keys-only
// listing (includeValues=false) is unaffected.
var credentialValueKeys = map[string]bool{
	GitTokenEnvKey:         true,
	"ZCP_API_KEY":          true,
	LaunchTokenEnvKey:      true,
	GiteaTokenEnvKey:       true,
	PoolHQCredentialEnvKey: true,
}

// managedCredentialFieldKeys are env-var KEYS whose VALUE is a generated
// secret on a MANAGED service (database / cache / search / object-storage /
// messaging). They are masked client-side at every presentation surface when
// the OWNING service is a managed service — the agent wires them by
// ${host_var} reference and never needs the literal, so echoing the value
// only risks pasting it into a command/commit. Keyed on the curated field set
// + topology.IsManagedService, never on the platform Sensitive flag (which is
// not authoritative — see credentialValueKeys). Generic enough names
// (password, connectionString) that the managed-type gate is what keeps a
// user runtime var of the same name from being masked.
var managedCredentialFieldKeys = map[string]bool{
	"password":                 true,
	"superUserPassword":        true,
	"zeropsPassword":           true,
	"secretAccessKey":          true,
	"connectionString":         true,
	"connectionTlsString":      true,
	"connectionStringReplicas": true,
	"grpcConnectionString":     true,
	"masterKey":                true,
}

// poolCredentialKeys are a Swarm pool's own env keys that hold its
// orchestrator's tokens: API_TOKEN, the bearer every orchestrator call
// carries, and ADMIN_TOKEN, which takes a container from its holder. The
// platform generates both when it creates the pool.
var poolCredentialKeys = map[string]bool{
	leaseTokenKey: true,
	"ADMIN_TOKEN": true,
}

// boxCredentialPrefix starts every variable a Zerops Box keeps for itself —
// ZBOX_WORKSPACE_API_KEY, the whole authority over the workspace, and
// ZBOX_WORKSPACE_VOLUME_KEY, the key of its encrypted data disk. Box itself
// never delivers a ZBOX_ variable into a sandbox.
const boxCredentialPrefix = "ZBOX_"

// isPoolOrBoxCredential reports a key that holds a Swarm pool's or a Zerops
// Box's own credential on that service — a pool's API_TOKEN or ADMIN_TOKEN, a
// Box's ZBOX_ variables. serviceType is the OWNING service's type version. An
// app wires these by reference (`${<pool>_API_TOKEN}`) and never needs the
// literal, so every presentation site masks them and every zcp write keeps
// them sensitive, whatever flag the platform reports (the flag is not
// authoritative — see credentialValueKeys). Keyed on topology.IsPoolType /
// topology.IsSandboxType, so a runtime's own API_TOKEN stays the agent's
// value.
func isPoolOrBoxCredential(key, serviceType string) bool {
	return IsPoolOrBoxCredential(key, serviceType)
}

// IsPoolOrBoxCredential is isPoolOrBoxCredential for readers outside ops: a
// key holding a Swarm pool's or a Zerops Box's own credential, which nothing
// zcp writes elsewhere — a recipe tier above all — may carry.
func IsPoolOrBoxCredential(key, serviceType string) bool {
	switch {
	case topology.IsPoolType(serviceType):
		return poolCredentialKeys[key]
	case topology.IsSandboxType(serviceType):
		return strings.HasPrefix(key, boxCredentialPrefix)
	}
	return false
}

// SensitiveValueMask is what every presentation site shows in place of a
// value the platform holds with sensitive:true.
const SensitiveValueMask = "<redacted: sensitive>"

// RedactEnvValue masks the value of an env var that must not reach the
// agent, returning (maskedValue, true) when the value must not be echoed and
// (value, false) otherwise. Single owner so every value-echo / presentation
// site masks identically (get/discover renderers, generate-dotenv preview
// diff). The set answer needs none: it carries no value at all (StoredEnv).
//
// Four classes mask, the first match naming the mask:
//   - ZCP-owned credential keys (GIT_TOKEN, ZCP_API_KEY, ZCP_LAUNCH_TOKEN) —
//     regardless of serviceType.
//   - Managed-service credential fields (connectionString, password, …) —
//     only when serviceType is a managed service.
//   - A Swarm pool's API_TOKEN / ADMIN_TOKEN and a Zerops Box's ZBOX_
//     variables — only when serviceType is that pool or Box
//     (isPoolOrBoxCredential).
//   - Any row the platform holds with sensitive:true — a person's own
//     write-only value. The platform reads it back in clear to a full token,
//     so zcp is what keeps it from the model.
//
// serviceType is the owning service's type version (e.g. "postgresql@18").
// Pass "" for project-scope or non-service echo sites: only the ZCP-owned
// and sensitive classes can mask there. Presentation-only — internal value
// paths (ref resolution, shadow detection, the generate-dotenv .env file
// render) pass the raw value untouched.
func RedactEnvValue(key, value, serviceType string, sensitive bool) (string, bool) {
	if credentialValueKeys[key] {
		return "<redacted: ZCP-managed credential>", true
	}
	if managedCredentialFieldKeys[key] && topology.IsManagedService(serviceType) {
		return "<redacted: managed-service credential>", true
	}
	if isPoolOrBoxCredential(key, serviceType) {
		return "<redacted: pool or Box credential>", true
	}
	if sensitive {
		return SensitiveValueMask, true
	}
	return value, false
}

// GitTokenEnvKey is the single owner of the git-push credential env-var name.
// git-push-setup writes it (EnvSetService, sensitive=true) as a SERVICE-scope secret on
// the push source (the F5 relocation off the legacy project-scope key); the
// deploy git-push credential helper and the auth probe read it as $GIT_TOKEN
// inside the push-source container shell; env_generate denylists it from
// generated .env files; build-integration's gh-auth tell derives the
// read-back command from it. Every tell/check that names the key must
// reference this constant so they cannot drift apart.
const GitTokenEnvKey = "GIT_TOKEN"

// PoolHQCredentialEnvKey is the single owner of the retired env-var name a
// pool service held this Mate's HQ credential under. Nothing writes or reads
// it any more — zcp answers a lease's git against HQ with the Mate's project
// key over a relayed session (docs/spec-workflows.md §8 DP-16) — but pools a
// zcp before that wrote it still carry a live credential there. So it stays a
// credential in credentialValueKeys, its value masked at every echo site, and
// out of generated .env files, as GiteaTokenEnvKey stays, until no pool
// carries it.
const PoolHQCredentialEnvKey = "ZCP_HQ_GIT_TOKEN"

// GiteaTokenEnvKey is the single owner of the retired Gitea bot-token env-var
// name. Nothing writes or reads it as a credential any more — a Mate reaches
// its HQ with the project key — but Mates made before HQ still carry the
// variable on their `zcp` service. So it stays a credential in
// credentialValueKeys, its value masked at every echo site, and out of every
// group recipe (hq_recipe_inputs.go), until no Mate carries it.
const GiteaTokenEnvKey = "GITEA_TOKEN"

// LaunchTokenEnvKey is the single owner of the staged launch-token env-var
// name (single-token launch lifecycle). The launch-production mutation
// stages the user's integration token (EnvSetService, sensitive=true) as a
// SERVICE-scope secret on the source push service BEFORE the irreversible
// project create; every later launch-window operation (prod-ops, pipeline
// resume, reset, confirm-production) reads the token from that staged
// secret instead of re-asking for the value, and the GitHub Actions
// repo-secret conveyance reads it over ssh ($ZCP_LAUNCH_TOKEN) so the
// value never re-enters the conversation. confirm-production DELETES the
// env — closing the launch window physically. env_generate denylists it
// from generated .env files; topology's classify-infrastructure allowlist
// keeps it out of export/launch bundles. Every tell/check that names the
// key must reference this constant so they cannot drift apart. The name
// deliberately carries the ZCP_ prefix: the platform REJECTS custom envs
// with a ZEROPS_ prefix ("Custom env variables with 'ZEROPS_' prefix are
// forbidden", live-verified 2026-06-11); the GitHub repo secret keeps its
// own independent name (ZEROPS_TOKEN_PROD).
const LaunchTokenEnvKey = "ZCP_LAUNCH_TOKEN"

// EnvSetResult contains the result of an env set operation.
type EnvSetResult struct {
	Process *platform.Process `json:"process,omitempty"`
	// Stored is the list of keys that were actually written, each with the
	// value it was written with (post-expansion: preprocessor already
	// applied) for zcp's own reads — the shadow check compares it — and the
	// flag it was written with. An answer names the keys only: StoredEnv
	// marshals no value.
	Stored []StoredEnv `json:"stored,omitempty"`
	// Scope and ServiceHostname name the vault the keys went to, as a
	// request's answer names the vault it asks for (EnvRequestResult): Mate
	// closes an open ask for a key the agent stored by those two fields.
	Scope           EnvRequestScope `json:"scope,omitempty"`
	ServiceHostname string          `json:"serviceHostname,omitempty"`
	NextActions     string          `json:"nextActions,omitempty"`
}

// StoredEnv describes one env var as it now lives in the platform.
type StoredEnv struct {
	Key string `json:"key"`
	// Value is what was written, for zcp's own reads only. It never reaches
	// an answer: a value written plain — a secret under an explicit
	// sensitive=false beside a plain key — would otherwise be echoed into the
	// conversation, and the agent reads a plain value back by name when it
	// needs it (zerops_discover includeEnvValues=true).
	Value string `json:"-"`
	// Replaced is true when the key was upserted (existing entry deleted,
	// new entry created). False when the key is newly added.
	Replaced bool `json:"replaced,omitempty"`
	// Sensitive is the flag the value was written with — the caller's,
	// else the default by name (topology.DefaultSensitive), on either scope.
	// Always in the answer, so it says whether the key is masked.
	Sensitive bool `json:"isSensitive"`
	// Generated reports a value zcp drew at random (RecordGeneratedEnvs).
	Generated bool `json:"-"`
}

// EnvDeleteResult contains the result of an env delete operation.
type EnvDeleteResult struct {
	Process     *platform.Process `json:"process,omitempty"`
	NextActions string            `json:"nextActions,omitempty"`
}

// writtenSensitive is the flag the pair p is stored with. An empty value is
// plain whatever its name: there is nothing to hide, and a hidden one could
// not be told from a given one.
func writtenSensitive(p envPair, sensitiveOf func(key, value string) bool) bool {
	return p.Value != "" && sensitiveOf(p.Key, p.Value)
}

// resolveSensitive is the flag one value is written with: the caller's, else
// the default (topology.DefaultSensitiveValue: plain for wiring, else by name).
func resolveSensitive(key, value string, sensitive *bool) bool {
	if sensitive != nil {
		return *sensitive
	}
	return topology.DefaultSensitiveValue(key, value)
}

// EnvSet sets environment variables for a service or project with upsert
// semantics — existing keys are replaced, new ones are created. BOTH scopes
// upsert ONE key at a time (delete-then-create on collision) and never touch
// vars the caller didn't name.
//
// Service-level: per-var via DeleteUserData + CreateServiceEnvVar. The bulk
// env-file PUT is deliberately NOT used — it replaces the entire file and
// silently drops every other user-set var (proven live). Project-level: the
// platform exposes CREATE+DELETE only, so the same delete-then-create runs,
// eliminating projectEnvDuplicateKey errors from the caller's perspective.
//
// sensitive is the flag every key is written with; nil picks it per key by
// name (topology.DefaultSensitive). A Swarm pool's or a Zerops Box's own
// credential (isPoolOrBoxCredential) is written sensitive whatever the flag
// says, and an empty value plain (writtenSensitive). Every write sends it explicitly — the platform's
// update without the flag turns a sensitive value plain
// (spec-zerops-env-lifecycle.md §7), and a replace here is a fresh create.
//
// Values are run through zParser preprocessor expansion before being stored,
// so an agent can write the same <@...> expression a recipe deliverable
// uses and get byte-for-byte identical output. The Stored slice on the
// result lets the caller verify the final values that landed on the
// platform (catches base64:<@...> antipatterns and similar mistakes).
func EnvSet(
	ctx context.Context,
	client platform.Client,
	projectID string,
	hostname string,
	isProject bool,
	variables []string,
	sensitive *bool,
) (*EnvSetResult, error) {
	return envSet(ctx, client, projectID, hostname, isProject, variables, func(key, value string) bool {
		return resolveSensitive(key, value, sensitive)
	}, false)
}

// EnvSetEach is EnvSet with a flag per key: the one in flags, else the name
// rule (topology.DefaultSensitive). All the variables go through one expansion pass,
// so `<@getVar(…)>` reads what another of them generated.
func EnvSetEach(
	ctx context.Context,
	client platform.Client,
	projectID string,
	hostname string,
	isProject bool,
	variables []string,
	flags map[string]bool,
) (*EnvSetResult, error) {
	return envSet(ctx, client, projectID, hostname, isProject, variables, sensitiveEach(flags), false)
}

// envAddEach is EnvSetEach that replaces nothing: a key already held keeps its
// value and is left out of Stored.
func envAddEach(
	ctx context.Context,
	client platform.Client,
	projectID string,
	hostname string,
	isProject bool,
	variables []string,
	flags map[string]bool,
) (*EnvSetResult, error) {
	return envSet(ctx, client, projectID, hostname, isProject, variables, sensitiveEach(flags), true)
}

func sensitiveEach(flags map[string]bool) func(key, value string) bool {
	return func(key, value string) bool {
		if flag, ok := flags[key]; ok {
			return flag
		}
		return topology.DefaultSensitiveValue(key, value)
	}
}

func envSet(
	ctx context.Context,
	client platform.Client,
	projectID string,
	hostname string,
	isProject bool,
	variables []string,
	sensitiveOf func(key, value string) bool,
	addOnly bool,
) (*EnvSetResult, error) {
	if hostname == "" && !isProject {
		return nil, platform.NewPlatformError(platform.ErrInvalidUsage,
			"Provide serviceHostname or set project=true", "")
	}

	pairs, err := parseEnvPairs(variables)
	if err != nil {
		return nil, err
	}

	// Expand Zerops preprocessor expressions (e.g. <@generateRandomString(<32>)>)
	// through zParser — the same library the platform uses at recipe import
	// time. Gives recipe-creation workflows a single source of truth for
	// shared-secret values: the workspace setup and the published deliverable
	// run the exact same expression, so a bug caught at workspace time
	// can't reappear at deploy time. Only the values holding <@…> are
	// expanded, together in the order given; every other value is stored
	// as given.
	if err := expandPairs(ctx, pairs); err != nil {
		return nil, err
	}

	// Reject values where preprocessor output is wrapped in a framework
	// encoding prefix (`base64:{expanded}`). The platform stores this literal,
	// the framework then decodes the suffix, and a 32-char expansion becomes
	// ~24 bytes — the recurring APP_KEY footgun. Caught at zcp instead of
	// at app boot.
	if err := rejectEncodingPrefixedSecrets(pairs, variables); err != nil {
		return nil, err
	}
	if err := rejectContainerHostnames(pairs); err != nil {
		return nil, err
	}

	if isProject {
		if err := refuseOpenProject(pairs); err != nil {
			return nil, err
		}
		res, err := setProjectEnvs(ctx, client, projectID, pairs, sensitiveOf, addOnly)
		if err != nil {
			return nil, err
		}
		res.Scope = EnvRequestScopeShared
		return res, nil
	}

	svc, err := LookupService(ctx, client, projectID, hostname)
	if err != nil {
		return nil, err
	}
	for _, p := range pairs {
		if p.Key != envIsolationKey {
			continue
		}
		if err := refuseOpenService(hostname, svc.ServiceStackTypeInfo.ServiceStackTypeVersionName, p.Value); err != nil {
			return nil, err
		}
	}

	// Per-var upsert — NOT a whole-file replace. The service env-file PUT
	// replaces every userData record, silently dropping vars the caller didn't
	// pass (proven live: set A then B → A gone). So upsert one key at a time:
	// delete-then-create on collision, create otherwise — exactly like
	// setProjectEnvs. Other vars are never read or re-sent, so their values
	// (incl. secrets that read back REDACTED on low-privilege tokens) are
	// never touched. A key owned by yaml run.envVariables now collides on
	// EITHER side of the upsert: create sees userDataDuplicateKey (the key
	// already exists) when the key wasn't in `existing` for some reason, and
	// — since 2026-08 the yaml-baked mirror IS in `existing` — the pre-create
	// delete below sees userDataDeleteForbidden instead. Both translate to
	// the same actionable "edit zerops.yaml + redeploy" message via
	// yamlOwnedKeyError.
	//
	// addOnly reads and deletes nothing: Zerops refuses a create of a held key,
	// so a value saved since the caller's own read stays.
	var existing []platform.ServiceEnvVar
	if !addOnly {
		if existing, err = client.GetServiceEnv(ctx, svc.ID); err != nil {
			return nil, err
		}
	}

	var lastProc *platform.Process
	stored := make([]StoredEnv, 0, len(pairs))
	serviceType := svc.ServiceStackTypeInfo.ServiceStackTypeVersionName
	for _, p := range pairs {
		replaced := false
		if id := findEnvIDByKey(existing, p.Key); id != "" {
			if _, delErr := client.DeleteUserData(ctx, id); delErr != nil {
				if hasAPICode(delErr, apiCodeUserDataDeleteForbidden) {
					return nil, yamlOwnedKeyError(p.Key, hostname)
				}
				return nil, delErr
			}
			replaced = true
		}
		// A pool's or a Box's own credential stays a secret whatever the
		// caller said: a plain copy reads back in clear to every token.
		flag := writtenSensitive(p, sensitiveOf) || isPoolOrBoxCredential(p.Key, serviceType)
		proc, setErr := client.CreateServiceEnvVar(ctx, svc.ID, p.Key, p.Value, flag)
		if addOnly && hasAPICode(setErr, apiCodeUserDataDuplicateKey) {
			continue
		}
		if setErr != nil {
			if hasAPICode(setErr, apiCodeUserDataDuplicateKey) && !replaced {
				return nil, yamlOwnedKeyError(p.Key, hostname)
			}
			if replaced {
				// The old value was already deleted (upsert is delete-then-create);
				// disclose that so the agent knows the key is now absent, not stale.
				return nil, fmt.Errorf("env key %q: write failed after the previous value was already removed — re-run zerops_env set to restore it: %w", p.Key, setErr)
			}
			return nil, setErr
		}
		lastProc = proc
		stored = append(stored, StoredEnv{Key: p.Key, Value: p.Value, Replaced: replaced, Sensitive: flag, Generated: p.generated})
	}
	return &EnvSetResult{Process: lastProc, Stored: stored, Scope: EnvRequestScopeService, ServiceHostname: svc.Name}, nil
}

// setProjectEnvs upserts project-level env vars: a person's key is deleted and
// created again, a new one created, and one Zerops made with the project
// (envIsolation) updated in place, since Zerops refuses to delete it. One it
// does not let anybody change is refused before any pair is written. Returns the last process plus the full list
// of stored pairs so the caller can verify what was written. addOnly is
// envSet's.
func setProjectEnvs(ctx context.Context, client platform.Client, projectID string, pairs []envPair, sensitiveOf func(key, value string) bool, addOnly bool) (*EnvSetResult, error) {
	existingByKey := map[string]platform.ProjectEnvVar{}
	if !addOnly {
		existing, err := client.GetProjectEnv(ctx, projectID)
		if err != nil {
			return nil, err
		}
		for _, e := range existing {
			existingByKey[e.Key] = e
		}
	}
	for _, p := range pairs {
		if held, ok := existingByKey[p.Key]; ok && held.Type == platform.ProjectEnvSystem && !held.Editable {
			return nil, platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("%s is a value Zerops keeps for the project and nobody can change it, so nothing was changed", p.Key),
				"Leave it out, or store the value under another name.")
		}
	}

	var lastProc *platform.Process
	stored := make([]StoredEnv, 0, len(pairs))

	for _, p := range pairs {
		replaced := false
		if held, ok := existingByKey[p.Key]; ok {
			if held.Type == platform.ProjectEnvSystem {
				proc, err := client.UpdateProjectEnv(ctx, held.ID, p.Key, p.Value, held.Sensitive)
				if err != nil {
					return nil, err
				}
				lastProc = proc
				stored = append(stored, StoredEnv{Key: p.Key, Value: p.Value, Replaced: true, Sensitive: held.Sensitive, Generated: p.generated})
				continue
			}
			if _, delErr := client.DeleteProjectEnv(ctx, held.ID); delErr != nil {
				return nil, delErr
			}
			replaced = true
		}
		flag := writtenSensitive(p, sensitiveOf)
		proc, setErr := client.CreateProjectEnv(ctx, projectID, p.Key, p.Value, flag)
		if addOnly && hasAPICode(setErr, apiCodeProjectEnvDuplicateKey) {
			continue
		}
		if setErr != nil {
			if replaced {
				return nil, fmt.Errorf("project env key %q: write failed after the previous value was already removed — re-run zerops_env set to restore it: %w", p.Key, setErr)
			}
			return nil, setErr
		}
		lastProc = proc
		stored = append(stored, StoredEnv{Key: p.Key, Value: p.Value, Replaced: replaced, Sensitive: flag, Generated: p.generated})
	}
	return &EnvSetResult{Process: lastProc, Stored: stored}, nil
}

// EnvSetService writes one service-scope env var on the given service ID —
// the single owner of the SERVICE-scope upsert path, shared by every
// caller regardless of secrecy: GIT_TOKEN (per push-source service, one
// token per repo) and the launch-production staged ZCP_LAUNCH_TOKEN write
// with sensitive:true; the ZCP_AGENT_OAUTH_<SUFFIX> platform flag (ops/
// agent_oauth.go) writes with sensitive:false — it is boolean metadata the
// Zerops GUI's own read path redacts when sensitive (spec-welcome-mode.md
// §4.2), not a secret. Preprocessor expansion + encoding-prefix guard +
// per-key upsert (delete existing, recreate). The platform's 2026-08 model
// requires the sensitive flag on every service userData write, and masks
// sensitive:true content for read-only roles (spec-zerops-env-lifecycle.md
// §7). Value never echoes back.
func EnvSetService(ctx context.Context, client platform.Client, serviceID, key, value string, sensitive bool) (*platform.Process, error) {
	if serviceID == "" {
		return nil, platform.NewPlatformError(platform.ErrInvalidUsage,
			"EnvSetService: serviceID required", "")
	}
	if key == "" {
		return nil, platform.NewPlatformError(platform.ErrInvalidUsage,
			"EnvSetService: key required", "")
	}
	if value == "" {
		return nil, platform.NewPlatformError(platform.ErrInvalidUsage,
			"EnvSetService: value required", "")
	}

	pairs := []envPair{{Key: key, Value: value}}
	if err := expandPairs(ctx, pairs); err != nil {
		return nil, err
	}
	if err := rejectEncodingPrefixedSecrets(pairs, []string{key + "=" + value}); err != nil {
		return nil, err
	}

	existing, err := client.GetServiceEnv(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if id := findEnvIDByKey(existing, pairs[0].Key); id != "" {
		if _, delErr := client.DeleteUserData(ctx, id); delErr != nil {
			if hasAPICode(delErr, apiCodeUserDataDeleteForbidden) {
				// hostname is unknown at this call site (callers pass a
				// resolved serviceID, not a hostname) — name the service ID
				// instead; the guidance reads the same either way.
				return nil, yamlOwnedKeyError(pairs[0].Key, serviceID)
			}
			return nil, delErr
		}
	}
	return client.CreateServiceEnvVar(ctx, serviceID, pairs[0].Key, pairs[0].Value, sensitive)
}

// EnvDeleteProjectKeyIfPresent deletes one project-scope env key when it
// exists; missing key is a silent no-op. Owner of the F5 lazy migration
// off the legacy project-singleton GIT_TOKEN.
func EnvDeleteProjectKeyIfPresent(ctx context.Context, client platform.Client, projectID, key string) error {
	envs, err := client.GetProjectEnv(ctx, projectID)
	if err != nil {
		return err
	}
	for _, e := range envs {
		if e.Key == key {
			_, delErr := client.DeleteProjectEnv(ctx, e.ID)
			return delErr
		}
	}
	return nil
}

// EnvHasServiceKey reports whether the service has an env var with the given
// key, by PRESENCE only — it never reads, returns, or logs the value. Credential
// safety: the adopt git-push reconcile uses it to detect that a GIT_TOKEN secret
// EXISTS on a service (a signal that git-push was configured outside ZCP) without
// the value ever entering the reconcile / response / meta / audit surfaces.
func EnvHasServiceKey(ctx context.Context, client platform.Client, serviceID, key string) (bool, error) {
	envs, err := client.GetServiceEnv(ctx, serviceID)
	if err != nil {
		return false, fmt.Errorf("get service env: %w", err)
	}
	return findEnvIDByKey(envs, key) != "", nil
}

// EnvDeleteServiceKeyIfPresent deletes one service-scope env key when it
// exists; missing key is a silent no-op (returns deleted=false). Sister
// of EnvDeleteProjectKeyIfPresent for the SERVICE scope — owner of the
// confirm-production staged-secret delete, where the absent-key case is
// a benign idempotent re-call, not an error.
func EnvDeleteServiceKeyIfPresent(ctx context.Context, client platform.Client, serviceID, key string) (bool, error) {
	envs, err := client.GetServiceEnv(ctx, serviceID)
	if err != nil {
		return false, err
	}
	id := findEnvIDByKey(envs, key)
	if id == "" {
		return false, nil
	}
	if _, err := client.DeleteUserData(ctx, id); err != nil {
		return false, err
	}
	return true, nil
}

// EnvDelete deletes environment variables from a service or project.
// Service-level: each variable is deleted individually; only the last process
// is returned. Project-level: same behavior. On error, returns immediately —
// earlier variables may already be deleted.
func EnvDelete(
	ctx context.Context,
	client platform.Client,
	projectID string,
	hostname string,
	isProject bool,
	variables []string,
) (*EnvDeleteResult, error) {
	if hostname == "" && !isProject {
		return nil, platform.NewPlatformError(platform.ErrInvalidUsage,
			"Provide serviceHostname or set project=true", "")
	}

	if isProject {
		envs, err := client.GetProjectEnv(ctx, projectID)
		if err != nil {
			return nil, err
		}
		var lastProc *platform.Process
		for _, key := range variables {
			envID := findEnvIDByKey(envs, key)
			if envID == "" {
				return nil, platform.NewPlatformError(platform.ErrInvalidParameter,
					fmt.Sprintf("Environment variable '%s' not found", key), "")
			}
			proc, delErr := client.DeleteProjectEnv(ctx, envID)
			if delErr != nil {
				return nil, delErr
			}
			lastProc = proc
		}
		return &EnvDeleteResult{Process: lastProc}, nil
	}

	svc, err := LookupService(ctx, client, projectID, hostname)
	if err != nil {
		return nil, err
	}

	envs, err := client.GetServiceEnv(ctx, svc.ID)
	if err != nil {
		return nil, err
	}

	var lastProc *platform.Process
	for _, key := range variables {
		envID := findEnvIDByKey(envs, key)
		if envID == "" {
			// Genuinely absent: since 2026-08 a yaml-baked run.envVariables key
			// is ALSO mirrored (read-only) on this slim service env, so a
			// PRESENT yaml-baked key is now caught by the userDataDeleteForbidden
			// branch below instead of landing here — envID=="" means no record
			// with this key exists at all. Still hint at the yaml-baked
			// possibility (a stale local zerops.yaml reference, a typo, etc.).
			return nil, platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("env var %q not found in %s's service-scope env — if it is a yaml-baked zerops.yaml run.envVariables key it can't be deleted at service scope", key, hostname),
				"Remove it from zerops.yaml run.envVariables and redeploy; otherwise check the key name.")
		}
		proc, delErr := client.DeleteUserData(ctx, envID)
		if delErr != nil {
			if hasAPICode(delErr, apiCodeUserDataDeleteForbidden) {
				return nil, platform.NewPlatformError(platform.ErrInvalidParameter,
					fmt.Sprintf("env var %q on %s is a yaml-baked zerops.yaml run.envVariables key — it cannot be deleted at service scope", key, hostname),
					"Remove it from zerops.yaml run.envVariables and redeploy")
			}
			return nil, delErr
		}
		lastProc = proc
	}

	return &EnvDeleteResult{Process: lastProc}, nil
}

// encodingPrefixes names framework conventions where a prefix tells the
// framework to DECODE the suffix. Wrapping preprocessor output in one of
// these turns an N-char string into ceil(3N/4) bytes — breaking fixed-
// length ciphers like aes-256-cbc and causing boot-time failures. The
// list stays intentionally short: these are prefixes where the framework
// mutates the trailing bytes, not prefixes that are just stored verbatim.
var encodingPrefixes = []string{"base64:", "hex:"}

// rejectEncodingPrefixedSecrets refuses values shaped like
// `base64:<preprocessor-output>`. The original caller input (`variables`)
// is inspected for the `<@` token — that's the signal the prefix was
// slapped on top of a preprocessor expression, rather than being part of
// a literal value the caller actually base64-encoded themselves.
func rejectEncodingPrefixedSecrets(pairs []envPair, originalVariables []string) error {
	if len(pairs) != len(originalVariables) {
		// Can't line up pairs with originals — fall back to skipping the
		// check rather than emitting a spurious error.
		return nil
	}
	for i, p := range pairs {
		lower := strings.ToLower(p.Value)
		for _, prefix := range encodingPrefixes {
			if !strings.HasPrefix(lower, prefix) {
				continue
			}
			// Only reject when the ORIGINAL input wrapped a preprocessor
			// expression. A caller passing a pre-encoded literal (e.g.
			// `base64:{their-own-real-base64}`) is fine and passes through.
			if !strings.Contains(originalVariables[i], "<@") {
				continue
			}
			return platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("value for %q starts with %q wrapping a preprocessor expression — the framework will decode the suffix, turning %d-char output into ~%d bytes and breaking any fixed-length cipher",
					p.Key, strings.TrimSuffix(prefix, ":"),
					len(p.Value)-len(prefix), (len(p.Value)-len(prefix))*3/4),
				"Pass the <@...> expression without the "+prefix+" prefix. Frameworks like Laravel accept the raw 32-char output directly (Encrypter::supported() checks the byte length, which equals the char length for the preprocessor's single-byte ASCII alphabet).")
		}
	}
	return nil
}

// rejectContainerHostnames refuses a value naming a container
// (`node-id-N.runtime.<service>.zerops`, WR-CONTAINER): it names no part, so
// zcp wires it to no branch's copy, and every copy reading it reaches that one
// container, which a pool hands to whichever Draft takes it next.
func rejectContainerHostnames(pairs []envPair) error {
	for _, p := range pairs {
		host := containerHostnameIn.FindString(p.Value)
		if host == "" {
			continue
		}
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("%s names the container %s: every copy reading %s would reach that one container, which a pool hands to whichever Draft takes it next, and zcp wires a container to no branch's copy", p.Key, host, p.Key),
			"Point at the part's stage hostname instead (http://<stage>:<port> or ${<stage>_hostname}): zcp wires it in each Draft to that branch's copy of the part.")
	}
	return nil
}

// RefusePoolLinks refuses a value written to a dev pool's own variables
// that points at another part than the pool's (WR-POOLLINK), by that part's
// stage or pool hostname as wiring.Names.PointsAt reads one: pools is each
// dev pool and what it serves, target the service written. A lease reads its
// pool setup and its pool's variables alike, but only the setup is in the
// code: another Mate of the application can build its pool without the
// variable. A stage, the Shared vault and a service that is no pool refuse
// nothing: a stage's link to another part is its environment's own wiring.
// An entry that does not parse is left to the write's own check.
func RefusePoolLinks(variables []string, target string, pools map[string]PoolServes) error {
	serves, ok := pools[target]
	if !ok {
		return nil
	}
	var others wiring.Names
	for pool, other := range pools {
		if other.Part != serves.Part {
			others.Parts = append(others.Parts, pool, other.Part)
		}
	}
	pairs, err := parseEnvPairs(variables)
	if err != nil {
		return nil //nolint:nilerr // the write's own parse reports it
	}
	for _, p := range pairs {
		at := others.PointsAt(p.Value)
		if len(at) == 0 {
			continue
		}
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("%s points at %s, another part, from pool %s's own variables, which stay with this project's pool: another Mate of the application can build its pool without it", p.Key, at[0], target),
			"Declare it in run.envVariables (or build.envVariables) of the calling part's pool setup in its zerops.yaml, at the called part's stage hostname (http://<stage>:<port> or ${<stage>_hostname}), never its pool's, and commit it: each lease gets it wired to its branch's copy of the called part.")
	}
	return nil
}

// expandPairs expands the pairs whose value holds a preprocessor expression
// (<@…>) through zParser together, in the order given, so setVar/getVar and
// a key pair's other half (generateRSA2048Key's <name>Private) span entries,
// as in the platform's own import. Every other value is left byte for byte
// as given — a password with "<" or a snippet of HTML is no expression, and
// zParser would eat its brackets or the batch's delimiter with them. A
// failure names the entry by its key, never by a value.
func expandPairs(ctx context.Context, pairs []envPair) error {
	var keys []string
	inputs := map[string]string{}
	at := map[string]int{}
	for i, p := range pairs {
		if !strings.Contains(p.Value, "<@") {
			continue
		}
		// The index is the batch key — pair keys may repeat.
		batchKey := strconv.Itoa(i)
		keys = append(keys, batchKey)
		inputs[batchKey] = p.Value
		at[batchKey] = i
	}
	if len(keys) == 0 {
		return nil
	}
	expanded, err := preprocess.Batch(ctx, keys, inputs)
	if err != nil {
		named := keys
		if failed := failingExpression(ctx, keys, inputs); failed != "" {
			named = []string{failed}
		}
		names := make([]string, len(named))
		for i, k := range named {
			names[i] = pairs[at[k]].Key
		}
		name := strings.Join(names, ", ")
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("preprocessor expansion of %s failed: %v", name, err),
			"Check the <@...> syntax in "+name+", or omit it for a literal value")
	}
	for _, k := range keys {
		pairs[at[k]].generated = generateString.MatchString(inputs[k])
		pairs[at[k]].Value = expanded[k]
	}
	return nil
}

// failingExpression is the batch key of the first expression a batch fails
// at — the shortest failing prefix of keys, in order, since a later entry
// may read what an earlier one set — or "" when no prefix fails alone. Run
// only once the whole batch failed.
func failingExpression(ctx context.Context, keys []string, inputs map[string]string) string {
	for n := 1; n <= len(keys); n++ {
		if _, err := preprocess.Batch(ctx, keys[:n], inputs); err != nil {
			return keys[n-1]
		}
	}
	return ""
}
