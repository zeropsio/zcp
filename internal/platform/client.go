package platform

import (
	"context"
	"io"
)

// Client is the interface for Zerops API operations.
// Mocked in tests, real implementation wraps zerops-go SDK.
type Client interface {
	// Auth
	GetUserInfo(ctx context.Context) (*UserInfo, error)
	// BindOrg names the org (client) owning the project this client works
	// on; every clientId-filtered call targets it. auth.Resolve binds it.
	BindOrg(clientID string)
	// OrgID is the org clientId-filtered calls target: the bound one, else
	// the token's only membership; ErrOrgAmbiguous for an unbound token in
	// several orgs.
	OrgID(ctx context.Context) (string, error)

	// AccountVerified reads whether the org (client) clientID is verified,
	// by a top-up or by hand: an unverified org runs its services within
	// lower limits than their maximum states, and a maximum set above them is
	// kept as set and capped silently.
	AccountVerified(ctx context.Context, clientID string) (bool, error)

	// Project discovery
	// ListProjects is the organization's projects the token reads (POST
	// /project/search: it alone answers what the token reaches, the direct list
	// names every project of the organization). Its delay harms nobody: no
	// caller takes a project missing from it as one that does not exist.
	ListProjects(ctx context.Context, clientID string) ([]Project, error)
	GetProject(ctx context.Context, projectID string) (*Project, error)

	// Service discovery
	// ListServicesDirect reads the project's own service list
	// (GET /project/{id}/service-stack), which shows a change as soon as Zerops
	// made it. Zerops' service search trails it by seconds, so nothing reads
	// the services through the search.
	ListServicesDirect(ctx context.Context, projectID string) ([]ServiceStack, error)
	GetService(ctx context.Context, serviceID string) (*ServiceStack, error)
	// ActiveServiceTypeVersions reads the platform's current provisioning
	// availability. It is a runtime overlay on the public import schema, not a
	// schema-drift or artifact-sync dependency.
	ActiveServiceTypeVersions(ctx context.Context) ([]string, error)

	// Service management (async -- return process)
	StartService(ctx context.Context, serviceID string) (*Process, error)
	StopService(ctx context.Context, serviceID string) (*Process, error)
	RestartService(ctx context.Context, serviceID string) (*Process, error)
	ReloadService(ctx context.Context, serviceID string) (*Process, error)

	// SetAutoscaling returns *Process which MAY be nil (API: ResponseProcessNil).
	// When process == nil -> treat as sync (scaling applied immediately).
	// When process != nil -> treat as async (track via process ID).
	SetAutoscaling(ctx context.Context, serviceID string, params AutoscalingParams) (*Process, error)

	// Environment variables. Project + service envs are server-side
	// distinct entities sharing one type enum since the platform's 2026-08
	// model (USER|SYSTEM — spec-zerops-env-lifecycle.md §1); the wrappers
	// keep the scope split at compile time regardless.
	GetServiceEnv(ctx context.Context, serviceID string) ([]ServiceEnvVar, error)
	// CreateServiceEnvVar creates ONE service userData record (single key).
	// Per-var by design: the bulk env-file PUT replaces the whole file and
	// silently drops every other user-set var, so EnvSet writes one key at a
	// time and updates a held one (UpdateServiceEnvVar).
	// sensitive is REQUIRED by the platform on every write (masked for
	// read-only roles; spec §7) — hand-rolled on the
	// SDK's authorized transport. A refusal of a secret never carries it,
	// here and in every other write of a value (scrubAPIError).
	// Errors with userDataDuplicateKey when the key is owned by yaml
	// run.envVariables (incl. the read-only mirror on this same slim env).
	CreateServiceEnvVar(ctx context.Context, serviceID, key, content string, sensitive bool) (*Process, error)
	// UpdateServiceEnvVar replaces one service userData record's value in
	// place, keeping its id: a refusal leaves the old value. The row of a key
	// yaml run.envVariables owns refuses it with recordIsReadOnly.
	UpdateServiceEnvVar(ctx context.Context, userDataID, key, content string, sensitive bool) (*Process, error)
	DeleteUserData(ctx context.Context, userDataID string) (*Process, error)
	GetProjectEnv(ctx context.Context, projectID string) ([]ProjectEnvVar, error)
	CreateProjectEnv(ctx context.Context, projectID string, key, content string, sensitive bool) (*Process, error)
	DeleteProjectEnv(ctx context.Context, envID string) (*Process, error)
	// UpdateProjectEnv replaces one project entry's value in place, keeping
	// its id: a refusal leaves the old value. It is also the one write for an
	// entry the platform creates itself (envIsolation).
	UpdateProjectEnv(ctx context.Context, envID, key, content string, sensitive bool) (*Process, error)

	// Export (returns import YAML; sensitive values come back REDACTED)
	GetProjectExport(ctx context.Context, projectID string) (string, error)
	GetServiceStackExport(ctx context.Context, serviceID string) (string, error)

	// Import
	ImportServices(ctx context.Context, projectID string, yaml string) (*ImportResult, error)

	// Pre-deploy zerops.yaml validation. Nil error = valid. Non-nil error
	// = deploy should abort — structured validation failures land as
	// *PlatformError{Code: ErrInvalidZeropsYml, APIMeta: <fields>};
	// transport/auth failures land as the corresponding network/auth code.
	// No "proceed on failure" fallback — if the validator can't confirm
	// valid, downstream deploy steps would fail against the same API
	// anyway, so fail fast with the clearer error.
	ValidateZeropsYaml(ctx context.Context, in ValidateZeropsYamlInput) error

	// Delete
	DeleteService(ctx context.Context, serviceID string) (*Process, error)

	// Process
	GetProcess(ctx context.Context, processID string) (*Process, error)
	// Pushes opens a session on the project's realtime channel for as long
	// as ctx lives and answers a wake after it connects and after each push
	// of the project's services or processes (watch.Wakes): a wake makes a
	// waiter's next read sooner, and the waiter's own clock (watch.LookPause)
	// makes it without one.
	Pushes(ctx context.Context) (<-chan struct{}, error)
	CancelProcess(ctx context.Context, processID string) (*Process, error)
	CancelAppVersionBuild(ctx context.Context, appVersionID string) error

	// Subdomain
	EnableSubdomainAccess(ctx context.Context, serviceID string) (*Process, error)
	DisableSubdomainAccess(ctx context.Context, serviceID string) (*Process, error)

	// ListPublicHTTPRoutings reads the project's custom-domain routing list
	// (GET /project/{id}/public-http-routing) — the service DTO carries no
	// domain field, so this is the only read that surfaces a service's public
	// domain(s) (docs/spec-workflows.md §8 O3). Iterate the returned slice;
	// the platform's TotalCount field is unreliable (observed 0 with a
	// non-empty list).
	ListPublicHTTPRoutings(ctx context.Context, projectID string) ([]PublicHTTPRouting, error)

	// Logs (2-step: get access URL, then fetch from log backend)
	GetProjectLog(ctx context.Context, projectID string) (*LogAccess, error)

	// Activity
	// GetProjectProcessesDirect reads ALL of a project's processes via
	// GET /project/{id}/process, each
	// process carrying its embedded appVersion phase. Used by ops.ProjectActivity
	// for live in-flight detection (the caller filters to live + sorts).
	GetProjectProcessesDirect(ctx context.Context, projectID string) ([]Process, error)

	// External-repository integration status — public read. Same response
	// shape ProjectAdminClient.GetServiceStackIntegrationStatus exposes
	// for the launch-window. Used by setup-name cascade (P1) step 2 to
	// read GithubIntegration.ZeropsYamlSetup without requiring an admin
	// session. Plan: plans/setup-name-local-canonical-2026-05-27.md.
	GetServiceStackIntegrationStatus(ctx context.Context, serviceID string) (IntegrationStatus, error)

	// AppVersion source archive — signed download URL for the source
	// bundle uploaded at deploy time. Used by setup-name cascade (P1)
	// step 4 for orphan services with at least one prior deploy.
	GetAppVersionAppCode(ctx context.Context, appVersionID string) (string, error)

	// GetAppVersionUserData returns the app version's yaml-baked
	// run.envVariables (as templates), Sensitive always false (the DTO
	// carries no Sensitive field). The raw userDataList is a superset
	// (run.envVariables Type USER + SYSTEM intrinsics + the ZEROPS_YAML
	// blob); the mapper classifies it and returns ONLY genuine
	// run.envVariables (SYSTEM intrinsics + ZEROPS_YAML are filtered out at
	// the boundary — classifyAppVersionUserData). This is the GUI
	// "Environment variables from master" source; since 2026-08 these
	// yaml-baked vars are ALSO mirrored read-only on the slim
	// GetServiceEnv, but Type alone can't tell that mirror apart from a
	// user-set var there (both USER) — this endpoint stays the
	// unambiguous source. Read for env-ref validation, shadow detection,
	// and discover env review on LIVE runtime services (a service
	// must have an active app version — managed deps and never-deployed services
	// have none). Spec: docs/spec-zerops-env-lifecycle.md §1/§6.
	GetAppVersionUserData(ctx context.Context, appVersionID string) ([]ServiceEnvVar, error)

	// GetAppVersionZeropsYaml returns the app version's ZEROPS_YAML
	// user-data blob — the full deployed zerops.yaml TEXT, verbatim
	// (unlike GetAppVersionUserData, which filters that record out).
	// Used by the R2 artifact-redeploy recovery (docs/spec-workflows.md
	// §8 R2) as the first yaml source for PUT /app-version/{id}/deploy,
	// which does not reuse the platform's stored yaml on its own.
	GetAppVersionZeropsYaml(ctx context.Context, appVersionID string) (string, error)

	// ListServiceAppVersions reads a service's app-version history via
	// GET /service-stack/{id}/app-version. Returns newest-first by Sequence. Used by ops.ComputeRecoveryState for the R2
	// artifact/container facts (docs/spec-workflows.md §8 R2).
	ListServiceAppVersions(ctx context.Context, serviceID string) ([]AppVersionEvent, error)
	// NextAppVersionSequence is the Sequence the next app version created on
	// the service will have, read from the direct list: a deploy reads it
	// before its push, so its build wait follows only what the push made.
	NextAppVersionSequence(ctx context.Context, serviceID string) (int, error)
	// ListServiceAppVersionNames reads names from the service's search index,
	// the only place that names a version which is not the active one. Its delay
	// harms nobody: the caller has the versions from the direct list, and one the
	// search does not name yet reads as unanswered, never as absent.
	ListServiceAppVersionNames(ctx context.Context, projectID, serviceID string) (map[string]string, error)

	// RedeployAppVersion re-deploys an existing appVersion via PUT
	// /app-version/{id}/deploy — the ONLY in-place recovery for a never-
	// activated buildFromGit service (docs/spec-workflows.md §8 R2): no
	// rebuild, no re-import. Both zeropsYaml and setup MUST be supplied —
	// the platform does not reuse the stored yaml.
	RedeployAppVersion(ctx context.Context, appVersionID, zeropsYaml, setup string) (*Process, error)

	// Commit deploy (ops.CommitDeploy): the three calls HQ makes to build a
	// commit into a service, and the removal of a version whose upload was
	// cut.
	//
	// CreateAppVersion is POST /service-stack/{id}/app-version {name}: the
	// new version's id, status UPLOADING.
	CreateAppVersion(ctx context.Context, serviceID, name string) (string, error)
	// UploadAppVersion is PUT /app-version/{id}/upload: archive streamed as
	// application/octet-stream, chunked (a Content-Length upload is accepted
	// and then fails source preparation, ZEROPS-004), never held whole. It
	// fails once no byte moved for UploadStall; a read error of archive is
	// returned as archive gave it.
	UploadAppVersion(ctx context.Context, appVersionID string, archive io.Reader) error
	// BuildAndDeployAppVersion is PUT /app-version/{id}/build-and-deploy
	// {zeropsYaml, zeropsYamlSetup}: the build-and-deploy process.
	BuildAndDeployAppVersion(ctx context.Context, appVersionID, zeropsYaml, setup string) (*Process, error)
	// ListUploadingAppVersions is the service's versions still UPLOADING,
	// with their names (POST /app-version/search; the direct list carries
	// no name). Its delay harms nobody: an upload it does not show yet is
	// removed by the next deploy, and one it still shows is skipped by id.
	ListUploadingAppVersions(ctx context.Context, projectID, serviceID string) ([]AppVersionEvent, error)
	// DeleteAppVersion is DELETE /app-version/{id}: how a version left
	// UPLOADING by a cut upload goes (it stays UPLOADING for 14 min and
	// more, s0b).
	DeleteAppVersion(ctx context.Context, appVersionID string) error

	// ListOwnTokenDelegations returns the delegations attached to the token
	// this client authenticates with. Fresh read every call — the platform
	// is the sole source of delegation truth (D-1); ZCP never persists or
	// infers availability locally. See zerops_delegation.go / P-LP-15.
	ListOwnTokenDelegations(ctx context.Context) ([]TokenDelegation, error)

	// MintDelegatedLaunchToken consumes the one-time delegation to mint a
	// NO_ACCESS + canCreateProjects integration token named name. The
	// returned Token value is shown by the platform exactly once — the
	// caller owns the P-LP-14 staging discipline (never persisted here).
	MintDelegatedLaunchToken(ctx context.Context, name string) (MintedToken, error)

	// MintBoxAccess mints a zproxy access to a Zerops Box's workspace API
	// (POST /service-stack/{id}/ui-access, hand-rolled: not in the SDK) with
	// this client's own Zerops token. The access token is a bearer to the
	// whole workspace for an hour after its last use: BoxAccess formats and
	// marshals it redacted, and urlUi — which carries it in its path — is
	// never kept (zbox.go, docs/spec-workflows.md §8 PS-12, PS-14).
	MintBoxAccess(ctx context.Context, serviceID string) (BoxAccess, error)
}

// LogFetcher fetches logs from the log backend (step 2).
// Separate interface because it's an HTTP call to a different service.
type LogFetcher interface {
	FetchLogs(ctx context.Context, logAccess *LogAccess, params LogFetchParams) ([]LogEntry, error)
}
