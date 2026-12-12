package platform

import (
	"context"
	"slices"
	"sync"
)

// Compile-time interface checks.
var _ Client = (*Mock)(nil)
var _ LogFetcher = (*MockLogFetcher)(nil)

// Mock is a configurable mock for the Platform Client interface.
type Mock struct {
	mu sync.RWMutex

	userInfo           *UserInfo
	boundOrg           string // last BindOrg argument
	projects           []Project
	accountVerified    map[string]bool
	project            *Project
	services           []ServiceStack
	service            *ServiceStack
	processes          map[string]*Process
	processScenarios   map[string]*processScenarioState // optional per-process state machine driven by GetProcess calls
	envVars            map[string][]ServiceEnvVar       // serviceID -> service env vars
	projectEnv         []ProjectEnvVar                  // project-level env vars
	logAccess          *LogAccess
	importResult       *ImportResult
	activeServiceTypes []mockServiceTypeVersion
	processEvents      []ProcessEvent
	appVersionEvents   []AppVersionEvent
	servicesDirect     []ServiceStack      // optional override for ListServicesDirect; nil → falls back to services
	projectProcesses   []Process           // returned by GetProjectProcessesDirect
	publicHTTPRoutings []PublicHTTPRouting // returned by ListPublicHTTPRoutings
	autoscalingProcess *Process            // non-nil → SetAutoscaling returns this process
	exportYAML         string              // project export YAML
	serviceExportYAML  string              // service export YAML

	// deleteRemovesService — when true, a successful DeleteService call
	// drops the service from m.services so subsequent ListServices reflects
	// the deletion. Default off preserves backwards-compatibility with
	// tests that model the eventual-consistency window (delete process
	// FINISHED but list still reports the service).
	deleteRemovesService bool

	// CapturedImportYAML stores the YAML content passed to ImportServices.
	CapturedImportYAML string

	// CapturedImportProjectID records the projectID arg of the last
	// ImportServices call (existing-project mutation path verification).
	CapturedImportProjectID string

	// CapturedProjectEnvCreations records each CreateProjectEnv call so
	// tests can assert per-env mutation occurred with the expected
	// (key, value, sensitive) tuple. Used by the launch-production
	// existing-project path tests (Phase 2c).
	CapturedProjectEnvCreations []CapturedProjectEnvCreate

	// CapturedValidateZeropsYaml stores inputs passed to ValidateZeropsYaml
	// so deploy-flow tests can assert call ordering / field propagation.
	CapturedValidateZeropsYaml []ValidateZeropsYamlInput

	// Setup-name cascade test data (P0):
	//   - integrationStatus: GH/GitLab integration per service stack ID,
	//     consumed by GetServiceStackIntegrationStatus (cascade step 2).
	//     Seed via WithIntegrationStatus; unseeded keys return
	//     IntegrationStatus{State: IntegrationNotConfigured} to mirror
	//     the real wrapper's HTTP-400-as-state mapping.
	//   - appVersionURLs: signed download URL per app-version ID,
	//     consumed by GetAppVersionAppCode (cascade step 4). Seed via
	//     WithAppVersionAppCode; unseeded returns empty string (cascade
	//     treats empty URL as miss).
	integrationStatus  map[string]IntegrationStatus
	appVersionURLs     map[string]string
	appVersionUserData map[string][]ServiceEnvVar
	// appVersionZeropsYaml seeds GetAppVersionZeropsYaml — the ZEROPS_YAML
	// blob text per app-version ID (R2 artifact-redeploy yaml source #1).
	appVersionZeropsYaml map[string]string
	// serviceAppVersions seeds ListServiceAppVersions — the DIRECT
	// (non-ES) app-version list per service ID (R2 artifact/container
	// facts). Distinct from appVersionEvents (SearchAppVersions, ES).
	serviceAppVersions map[string][]AppVersionEvent
	// pushes answers Pushes (WithPushes); nil wakes every read at once.
	pushes chan struct{}
	// redeployAppVersionProcess is the process RedeployAppVersion
	// returns; nil → a default PENDING stack.deploy process is
	// synthesized so unseeded tests still get a pollable shape.
	redeployAppVersionProcess *Process
	// CapturedRedeployAppVersion records every RedeployAppVersion call so
	// tests can assert the (appVersionID, zeropsYaml, setup) tuple sent.
	CapturedRedeployAppVersion []CapturedRedeployAppVersion

	// tokenDelegations / mintedToken back ListOwnTokenDelegations /
	// MintDelegatedLaunchToken. Seed via WithTokenDelegations /
	// WithMintedToken. Unseeded (nil) means a pre-delegation / consumed
	// platform: empty list, mint errors ErrDelegationUnavailable. A
	// successful mint clears tokenDelegations — F4's one-shot semantics.
	tokenDelegations []TokenDelegation
	mintedToken      *MintedToken

	// boxAccess backs MintBoxAccess per Box service ID. Seed via
	// WithBoxAccess; an unseeded ID answers the platform's refusal for a
	// service that is not there.
	boxAccess map[string]BoxAccess

	// CallCounts tracks how many times each method was called.
	CallCounts map[string]int

	// Error overrides: method name -> error
	errors map[string]error
}

// CapturedProjectEnvCreate is one row of CapturedProjectEnvCreations.
// Field shapes mirror the platform.Client.CreateProjectEnv args so
// tests can compare values directly.
type CapturedProjectEnvCreate struct {
	ProjectID string
	Key       string
	Content   string
	Sensitive bool
}

// CapturedRedeployAppVersion is one row of CapturedRedeployAppVersion —
// the args a RedeployAppVersion call carried. Field shapes mirror
// platform.Client.RedeployAppVersion so tests can compare values directly.
type CapturedRedeployAppVersion struct {
	AppVersionID string
	ZeropsYaml   string
	Setup        string
}

type mockServiceTypeVersion struct {
	Name   string
	Status string
}

// NewMock creates a new configurable mock.
func NewMock() *Mock {
	return &Mock{
		processes:            make(map[string]*Process),
		processScenarios:     make(map[string]*processScenarioState),
		envVars:              make(map[string][]ServiceEnvVar),
		integrationStatus:    make(map[string]IntegrationStatus),
		appVersionURLs:       make(map[string]string),
		appVersionUserData:   make(map[string][]ServiceEnvVar),
		appVersionZeropsYaml: make(map[string]string),
		serviceAppVersions:   make(map[string][]AppVersionEvent),
		boxAccess:            make(map[string]BoxAccess),
		CallCounts:           make(map[string]int),
		errors:               make(map[string]error),
	}
}

// WithIntegrationStatus seeds the IntegrationStatus returned by
// GetServiceStackIntegrationStatus for a service ID. Unseeded IDs
// return IntegrationStatus{State: IntegrationNotConfigured} (mirrors
// the real wrapper's HTTP-400-as-state mapping) so cascade tests can
// rely on "no seed = not configured" without explicit setup.
func (m *Mock) WithIntegrationStatus(serviceID string, status IntegrationStatus) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.integrationStatus[serviceID] = status
	return m
}

// WithAppVersionAppCode seeds the download URL returned by
// GetAppVersionAppCode for an app-version ID. Tests that exercise the
// archive-fetch cascade step pre-seed the URL their HTTP harness will
// serve from.
func (m *Mock) WithAppVersionAppCode(appVersionID, url string) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.appVersionURLs[appVersionID] = url
	return m
}

// WithAppVersionUserData seeds the yaml-baked run.envVariables returned by
// GetAppVersionUserData for an app-version ID. The mock runs the seeds through
// the real classifier (Sensitive always false — the app-version DTO carries
// no Sensitive field; bare seeds default to USER; SYSTEM-typed / ZEROPS_YAML
// records filtered). Unseeded IDs return nil; note the never-deployed
// lifecycle (no active app version) is gated by ops.AppVersionEnvVars BEFORE
// this method is reached, so an active-but-empty app version (seeded with no
// run vars) is the shape this models.
func (m *Mock) WithAppVersionUserData(appVersionID string, vars []ServiceEnvVar) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.appVersionUserData[appVersionID] = vars
	return m
}

// WithAppVersionZeropsYaml seeds the ZEROPS_YAML blob text returned by
// GetAppVersionZeropsYaml for an app-version ID. Unseeded IDs return "" —
// the R2 artifact-redeploy cascade falls back to the app-code archive.
func (m *Mock) WithAppVersionZeropsYaml(appVersionID, yaml string) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.appVersionZeropsYaml[appVersionID] = yaml
	return m
}

// WithServiceAppVersions seeds the DIRECT (non-ES) app-version list
// returned by ListServiceAppVersions for a service ID — distinct from
// WithAppVersionEvents (which backs the ES-backed SearchAppVersions).
// Callers key off index 0 as newest, mirroring the real client's
// newest-first-by-sequence contract; seed already in that order.
// WithPushes makes Pushes answer pushes: a test sends a wake on it when the
// platform would push. Unseeded, every read is woken at once.
func (m *Mock) WithPushes(pushes chan struct{}) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pushes = pushes
	return m
}

func (m *Mock) WithServiceAppVersions(serviceID string, events []AppVersionEvent) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.serviceAppVersions[serviceID] = events
	return m
}

// WithRedeployAppVersionProcess seeds the process RedeployAppVersion
// returns. Unseeded → a default PENDING stack.deploy process keyed
// "redeploy-<appVersionID>" is synthesized per call.
func (m *Mock) WithRedeployAppVersionProcess(p *Process) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.redeployAppVersionProcess = p
	return m
}

// WithBoxAccess seeds the zproxy access MintBoxAccess mints for a Box
// service ID.
func (m *Mock) WithBoxAccess(serviceID string, access BoxAccess) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.boxAccess[serviceID] = access
	return m
}

// trackCall increments the call count for a method.
func (m *Mock) trackCall(method string) {
	m.mu.Lock()
	m.CallCounts[method]++
	m.mu.Unlock()
}

// CallCount reads a method's call count under the lock — the safe read
// while a call may still be in flight on another goroutine (CallCounts
// itself is only safe to read once every call has returned).
func (m *Mock) CallCount(method string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.CallCounts[method]
}

// WithUserInfo sets the user info returned by GetUserInfo.
func (m *Mock) WithUserInfo(info *UserInfo) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.userInfo = info
	return m
}

// WithAccountVerified sets what AccountVerified answers for the org
// clientID; an org never set is unreadable.
func (m *Mock) WithAccountVerified(clientID string, verified bool) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.accountVerified == nil {
		m.accountVerified = map[string]bool{}
	}
	m.accountVerified[clientID] = verified
	return m
}

// WithProjects sets the projects ListProjects searches: each is returned
// only for the org (Project.ClientID) that owns it.
func (m *Mock) WithProjects(projects []Project) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.projects = projects
	return m
}

// WithProject sets the project returned by GetProject.
func (m *Mock) WithProject(project *Project) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.project = project
	return m
}

// WithServices sets the services returned by ListServices.
func (m *Mock) WithServices(services []ServiceStack) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.services = services
	return m
}

// WithServicesDirect sets the services returned by ListServicesDirect. When
// unset, ListServicesDirect falls back to the WithServices list — so tests that
// only seed WithServices keep working; set this only to assert discover uses the
// DIRECT read (e.g. seed it non-empty while WithServices is empty/stale).
func (m *Mock) WithServicesDirect(services []ServiceStack) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.servicesDirect = services
	return m
}

// WithProjectProcesses sets the processes returned by GetProjectProcessesDirect
// (the direct, live in-flight detection source for ops.ProjectActivity).
func (m *Mock) WithProjectProcesses(procs []Process) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.projectProcesses = procs
	return m
}

// WithPublicHTTPRoutings sets the routings returned by
// ListPublicHTTPRoutings. Unset (nil) returns an empty list.
func (m *Mock) WithPublicHTTPRoutings(routings ...PublicHTTPRouting) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.publicHTTPRoutings = routings
	return m
}

// WithService sets the service returned by GetService.
func (m *Mock) WithService(service *ServiceStack) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.service = service
	return m
}

func (m *Mock) WithActiveServiceTypeVersions(versions []mockServiceTypeVersion) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.activeServiceTypes = slices.Clone(versions)
	return m
}

// WithProcess adds a process to the mock.
func (m *Mock) WithProcess(process *Process) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.processes[process.ID] = process
	return m
}

// WithServiceEnv sets env vars for a service. Accepts scope-specific
// ServiceEnvVar (with Type/Sensitive fields the SDK exposes on
// service-stack-env scope; NO Editable field — see types.go).
func (m *Mock) WithServiceEnv(serviceID string, vars []ServiceEnvVar) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.envVars[serviceID] = vars
	return m
}

// WithProjectEnv sets project-level env vars. Accepts scope-specific
// ProjectEnvVar (with Type/Sensitive/Editable fields the SDK exposes
// on project-env scope).
func (m *Mock) WithProjectEnv(vars []ProjectEnvVar) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.projectEnv = vars
	return m
}

// WithLogAccess sets the log access returned by GetProjectLog.
func (m *Mock) WithLogAccess(access *LogAccess) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logAccess = access
	return m
}

// WithImportResult sets the result returned by ImportServices.
func (m *Mock) WithImportResult(result *ImportResult) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.importResult = result
	return m
}

// WithProcessEvents sets the process events returned by SearchProcesses.
func (m *Mock) WithProcessEvents(events []ProcessEvent) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.processEvents = events
	return m
}

// WithAppVersionEvents sets the app version events returned by SearchAppVersions.
func (m *Mock) WithAppVersionEvents(events []AppVersionEvent) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.appVersionEvents = events
	return m
}

// WithAutoscalingProcess sets the process returned by SetAutoscaling (nil = sync, no process).
func (m *Mock) WithAutoscalingProcess(proc *Process) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.autoscalingProcess = proc
	return m
}

// WithExportYAML sets the YAML returned by GetProjectExport.
func (m *Mock) WithExportYAML(yaml string) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.exportYAML = yaml
	return m
}

// WithServiceExportYAML sets the YAML returned by GetServiceStackExport.
func (m *Mock) WithServiceExportYAML(yaml string) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.serviceExportYAML = yaml
	return m
}

// WithDeleteRemovesService toggles the realistic-platform behavior on
// DeleteService: when true, a successful DeleteService call drops the
// matching service from the mock's services list so the next ListServices
// reflects deletion. Default off keeps existing tests that intentionally
// model the eventual-consistency race ("process FINISHED but service
// still listed") and don't expect the mock to honor the delete.
func (m *Mock) WithDeleteRemovesService(b bool) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleteRemovesService = b
	return m
}

// WithTokenDelegations sets the delegations returned by
// ListOwnTokenDelegations. A successful MintDelegatedLaunchToken call
// clears this (F4: mint consumes the one-time delegation).
func (m *Mock) WithTokenDelegations(delegations ...TokenDelegation) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokenDelegations = delegations
	return m
}

// WithMintedToken seeds the exact MintedToken value MintDelegatedLaunchToken
// returns on success (verbatim — the caller-supplied name is NOT merged in,
// so tests fully control the returned shape). Unseeded, a mint against a
// non-empty delegation list returns a generated placeholder value.
func (m *Mock) WithMintedToken(token MintedToken) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mintedToken = &token
	return m
}

// WithError sets an error for a specific method.
func (m *Mock) WithError(method string, err error) *Mock {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.errors[method] = err
	return m
}

func (m *Mock) getError(method string) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.errors[method]
}

// MockLogFetcher is a configurable mock for LogFetcher.
type MockLogFetcher struct {
	entries []LogEntry
	err     error
}

// NewMockLogFetcher creates a new MockLogFetcher.
func NewMockLogFetcher() *MockLogFetcher {
	return &MockLogFetcher{}
}

// WithEntries sets the log entries to return.
func (f *MockLogFetcher) WithEntries(entries []LogEntry) *MockLogFetcher {
	f.entries = entries
	return f
}

// WithError sets the error to return.
func (f *MockLogFetcher) WithError(err error) *MockLogFetcher {
	f.err = err
	return f
}

// FetchLogs applies the same filters that ZeropsLogFetcher applies in
// production so consumer unit tests prove real behaviour:
//   - Server-side simulated: Severity (syslog numeric compare against entry),
//     Facility (maps "application"→"local0", "webserver"→"local1"),
//     Tags (OR over exact matches on entry.Tag), ContainerID (exact match).
//   - Client-side (shared with real fetcher via filterEntries): Since, Search,
//     Limit tail-trim.
//
// Matches the ordering documented in filterEntries — server-side first, then
// client-side, then limit.
func (f *MockLogFetcher) FetchLogs(_ context.Context, _ *LogAccess, params LogFetchParams) ([]LogEntry, error) {
	if f.err != nil {
		return nil, f.err
	}

	// Copy so mutations (tail-trim aliasing via entries[:0]) don't leak into
	// the mock's canned entries on a subsequent call.
	entries := make([]LogEntry, len(f.entries))
	copy(entries, f.entries)

	// Severity: keep entries whose numeric severity is <= the requested min.
	if params.Severity != "" && params.Severity != "all" {
		minNum := severityNumeric(params.Severity)
		filtered := entries[:0]
		for _, e := range entries {
			if severityNumeric(e.Severity) <= minNum {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}

	// Facility: map label to expected entry.Facility value. Unknown facility
	// values (want == "") are treated as "no filter", matching the real
	// fetcher which omits the query param for unknown facility.
	if want := facilityEntryLabel(params.Facility); want != "" {
		filtered := entries[:0]
		for _, e := range entries {
			if e.Facility == want {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}

	// Tags: OR over exact matches.
	if len(params.Tags) > 0 {
		filtered := entries[:0]
		for _, e := range entries {
			if slices.Contains(params.Tags, e.Tag) {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}

	// ContainerID: exact match.
	if params.ContainerID != "" {
		filtered := entries[:0]
		for _, e := range entries {
			if e.ContainerID == params.ContainerID {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}

	return filterEntries(entries, params, clampLimit(params.Limit)), nil
}

// severityNumeric converts a severity label (the on-wire LogEntry.Severity
// form — "Warning", "Error", etc., case-insensitive) OR the request form
// ("warning", "error") to syslog numeric 0..7. Unknown → 7 (debug) so entries
// with missing severity pass every filter except debug.
func severityNumeric(label string) int {
	if label == "" {
		return 7
	}
	n := mapSeverityToNumeric(label)
	switch n {
	case "0":
		return 0
	case "1":
		return 1
	case "2":
		return 2
	case "3":
		return 3
	case "4":
		return 4
	case "5":
		return 5
	case "6":
		return 6
	default:
		return 7
	}
}

// facilityEntryLabel maps a LogFetchParams.Facility ("application" / "webserver")
// to the syslog label that appears in LogEntry.Facility on the wire (e.g. the
// backend emits "local0" for facility=16). Empty return means "unknown facility
// in the request" — caller omits the filter. Matches probed backend behaviour.
func facilityEntryLabel(facility string) string {
	switch facility {
	case "application":
		return "local0"
	case "webserver":
		return "local1"
	default:
		return ""
	}
}
