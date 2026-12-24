package ops

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// EventsResult contains the merged activity timeline.
type EventsResult struct {
	ProjectID string          `json:"projectId"`
	Events    []TimelineEvent `json:"events"`
	Summary   EventsSummary   `json:"summary"`
	// AppVersions is populated only when serviceHostname scopes the call
	// to one service (docs/spec-workflows.md §8 R2 / §12.6 GF-8): the
	// SAME candidate rows ReactivateAppVersion's "does not belong"
	// refusal lists (AppVersionCandidates), marked ACTIVE/BACKUP. An
	// agent reads this instead of probing zerops_deploy with a fake
	// appVersion id to harvest the candidate list from an error message.
	AppVersions []AppVersionCandidate `json:"appVersions,omitempty"`
}

// EventsSummary contains event counts.
type EventsSummary struct {
	Total     int `json:"total"`
	Processes int `json:"processes"`
	Deploys   int `json:"deploys"`
}

// TimelineEvent represents a single event in the activity timeline.
//
// FailureClass + FailureCause carry the structured classification for
// failed appVersion events (BUILD_FAILED / DEPLOY_FAILED /
// PREPARING_RUNTIME_FAILED). They mirror DeployResult.FailureClassification
// from the synchronous deploy path so async webhook/actions builds get
// the same diagnostic vocabulary the agent already knows from default
// `zerops_deploy` (zcli) failures. Empty when the event is non-failure
// or a LogFetcher was not provided. C3 closure (audit 2026-04-29 +
// round-2 follow-up).
type TimelineEvent struct {
	Timestamp    string `json:"timestamp"`
	Type         string `json:"type"`
	Action       string `json:"action"`
	Status       string `json:"status"`
	Service      string `json:"service"`
	Detail       string `json:"detail,omitempty"`
	Duration     string `json:"duration,omitempty"`
	User         string `json:"user,omitempty"`
	ProcessID    string `json:"processId,omitempty"`
	FailReason   string `json:"failReason,omitempty"`
	FailureClass string `json:"failureClass,omitempty"`
	FailureCause string `json:"failureCause,omitempty"`
	// SuggestedAction is the classifier's grounded next-step — the SAME owner
	// (ops.ClassifyDeployFailure) and field the synchronous deploy path
	// surfaces via DeployResult.FailureClassification.SuggestedAction. Without
	// it the events/discover path carried only category + cause and DROPPED the
	// actionable step, so an agent diagnosing a PRE-EXISTING failure (found via
	// discover/events/verify, not the deploy-poll path) got "what broke" but no
	// "what to do" — weaker than a sync deploy failure (Wave-1 parity gap).
	SuggestedAction string `json:"suggestedAction,omitempty"`
	// BuildLogTail carries the last lines of the failed build's pipeline
	// output (the stderr the SuggestedAction refers to) — the event is the
	// only surface an agent reads for an async (webhook/actions) build, and
	// a failed build never started a runtime process, so `zerops_logs` has
	// nothing for it. Populated only when a LogFetcher was available.
	BuildLogTail []string `json:"buildLogTail,omitempty"`
	Hint         string   `json:"hint,omitempty"`

	// appVersionID is the app version of a build or deploy event.
	appVersionID string
}

// Event type constants.
const (
	eventTypeProcess = "process"
	eventTypeDeploy  = "deploy"
	eventTypeBuild   = "build"
)

// actionNameMap normalizes Zerops API action names to human-readable forms.
// API returns "stack.*" format (verified 2026-03-23 against live Zerops API).
var actionNameMap = map[string]string{
	"stack.create":                 "create",
	"stack.start":                  "start",
	"stack.stop":                   "stop",
	"stack.restart":                "restart",
	"stack.autoscaling":            "scale",
	"stack.updateAutoscaling":      "scale",
	"stack.import":                 "import",
	"stack.delete":                 "delete",
	"stack.build":                  "build",
	"stack.userDataFile":           "env-update",
	"stack.enableSubdomainAccess":  "subdomain-enable",
	"stack.disableSubdomainAccess": "subdomain-disable",
}

// processHintMap maps process statuses to interpretation hints.
var processHintMap = map[string]string{
	platform.ProcessStatusFinished: "COMPLETE: Process finished successfully.",
	platform.ProcessStatusFailed:   "FAILED: Process failed.",
	"RUNNING":                      "IN_PROGRESS: Process still running.",
	"PENDING":                      "IN_PROGRESS: Process queued.",
}

// internalActionPrefixes are action name prefixes for internal platform operations
// that should be excluded from user-facing timelines.
var internalActionPrefixes = []string{
	"zL7Master.",
}

// isInternalAction returns true for platform-internal actions not relevant to users.
func isInternalAction(actionName string) bool {
	for _, prefix := range internalActionPrefixes {
		if strings.HasPrefix(actionName, prefix) {
			return true
		}
	}
	return false
}

// appVersionHintMap maps app version statuses to interpretation hints.
var appVersionHintMap = map[string]string{
	platform.AppVersionStatusActive.String():          "DEPLOYED: App version is deployed and running. Build pipeline complete. No further polling needed.",
	platform.BuildStatusBuilding.String():             "IN_PROGRESS: Build is running. Continue polling; its log as it runs: zerops_logs facility=\"build\" for this event's service.",
	platform.BuildStatusBuildFailed.String():          "FAILED: Build failed. Read this event's `failureClass` + `failureCause` for the structured diagnosis (populated when LogFetcher is available — same shape as DeployResult.FailureClassification). That IS the build diagnosis — a failed build never started a runtime process, so the service's app log is empty; the build's own log is zerops_logs facility=\"build\" for this event's service. Don't re-call zerops_deploy until the cause is identified — re-running without a fix loops the failure.",
	platform.BuildStatusValidationFailed.String():     "FAILED: Zerops rejected the build configuration, so nothing was built. Fix zerops.yaml, then deploy again.",
	platform.BuildStatusDeploying.String():            "IN_PROGRESS: Deploy is running. Continue polling.",
	platform.BuildStatusPreparingRuntimeFail.String(): "FAILED: run.prepareCommands exited non-zero. The prepare output is at the end of this event's buildLogTail; read this event's `failureClass` + `failureCause` for the diagnosis.",
	platform.BuildStatusDeployFailed.String():         "FAILED: the new container failed after the build (a run.initCommand, the start command or the container itself). Read this service's runtime log (zerops_logs for this event's service, since=10m) — NOT buildLogTail (that's build output).",
	platform.AppVersionStatusCanceled.String():        "CANCELED: Build was canceled.",
}

// statusHint returns an interpretation hint for the given status and hint map.
// Lookup is case-insensitive.
func statusHint(status string, hints map[string]string) string {
	upper := strings.ToUpper(status)
	return hints[upper]
}

const defaultEventsLimit = 50

// Events fetches and merges the project activity timeline from the project's own
// lists: its services, its processes and its services' app versions. None goes
// through Zerops' searches, which trail a build by tens of seconds, so a build
// that just ended is in the timeline. When fetcher
// is non-nil, failed appVersion events are enriched with structured
// FailureClass + FailureCause via the deploy-failure classifier — same
// classification taxonomy the synchronous deploy path produces, so the
// agent gets a unified diagnostic vocabulary across sync and async
// build paths. fetcher=nil keeps the call lean (no log round-trip), used
// by tests and any callsite that only needs metadata.
func Events(
	ctx context.Context,
	client platform.Client,
	fetcher platform.LogFetcher,
	projectID string,
	serviceHostname string,
	limit int,
) (*EventsResult, error) {
	if limit <= 0 {
		limit = defaultEventsLimit
	}

	var (
		processes  []platform.Process
		services   []platform.ServiceStack
		processErr error
		serviceErr error
	)

	var wg sync.WaitGroup
	wg.Go(func() { processes, processErr = client.GetProjectProcessesDirect(ctx, projectID) })
	wg.Go(func() { services, serviceErr = ListProjectServicesDirect(ctx, client, projectID) })
	wg.Wait()

	if processErr != nil {
		return nil, processErr
	}
	if serviceErr != nil {
		return nil, serviceErr
	}
	appVersions, err := timelineAppVersions(ctx, client, services, serviceHostname)
	if err != nil {
		return nil, err
	}

	// Build serviceID -> hostname map.
	svcMap := make(map[string]string, len(services))
	for _, s := range services {
		svcMap[s.ID] = s.Name
	}

	var events []TimelineEvent

	// Map process events (skip internal platform actions).
	for _, p := range processes {
		if isInternalAction(p.ActionName) {
			continue
		}

		svcName := ""
		if len(p.ServiceStacks) > 0 {
			svcName = svcMap[p.ServiceStacks[0].ID]
			if svcName == "" {
				svcName = p.ServiceStacks[0].Name
			}
		}

		action := mapActionName(p.ActionName)
		user := ""
		if p.CreatedByUser != nil {
			user = p.CreatedByUser.FullName
		}

		failReason := ""
		if p.FailReason != nil {
			failReason = *p.FailReason
		}

		events = append(events, TimelineEvent{
			Timestamp:  p.Created,
			Type:       eventTypeProcess,
			Action:     action,
			Status:     p.Status,
			Service:    svcName,
			Duration:   calcDuration(p.Started, p.Finished),
			User:       user,
			ProcessID:  p.ID,
			FailReason: failReason,
			Hint:       statusHint(p.Status, processHintMap),
		})
	}

	// Map app version events.
	failed := map[string]*platform.AppVersionEvent{}
	for i := range appVersions {
		av := appVersions[i]
		// Skip startWithoutCode appVersions (Source="NONE", no build info).
		// These are pre-existing ACTIVE entries created by bootstrap with
		// `startWithoutCode: true` that would otherwise be the latest
		// "deploy" event for a never-pushed service — leading consumers
		// (`recordDeployBuildStatusGate`) to treat the bootstrap stamp as
		// a successful deploy. `progress.go::PollBuild` filters them at the
		// poll site; we filter here at the timeline-construction site so
		// every TimelineEvent represents a real build/deploy. F1 fix
		// (round-3 audit). Pinned by `TestEvents_SkipsStartWithoutCode`.
		if isStartWithoutCodeEvent(&av) {
			continue
		}
		svcName := svcMap[av.ServiceStackID]
		if svcName == "" {
			svcName = av.ServiceStackID
		}
		eventType := eventTypeDeploy
		if av.Build != nil && av.Build.PipelineStart != nil {
			eventType = eventTypeBuild
		}

		if av.Status.Failed() {
			failed[av.ID] = &appVersions[i]
		}
		events = append(events, TimelineEvent{
			Timestamp:    av.Created,
			Type:         eventType,
			Action:       eventType,
			Status:       av.Status.String(),
			Service:      svcName,
			Hint:         statusHint(av.Status.String(), appVersionHintMap),
			appVersionID: av.ID,
		})
	}

	// Filter by service if specified.
	if serviceHostname != "" {
		filtered := make([]TimelineEvent, 0, len(events))
		for _, e := range events {
			if e.Service == serviceHostname {
				filtered = append(filtered, e)
			}
		}
		events = filtered
	}

	var appVersionCandidates []AppVersionCandidate
	if serviceHostname != "" {
		appVersionCandidates = versionCandidates(appVersions)
	}
	names := BuildVersionNames(processes)
	for i := range appVersionCandidates {
		appVersionCandidates[i].Name = names[appVersionCandidates[i].ID]
	}

	// Sort by parsed instant, descending (parse-compare — see
	// sortTimelineDescending). Then trim to limit.
	sortTimelineDescending(events)
	if len(events) > limit {
		events = events[:limit]
	}
	if fetcher != nil {
		for i := range events {
			if av := failed[events[i].appVersionID]; av != nil {
				classifyFailedVersion(ctx, client, fetcher, projectID, av, &events[i])
			}
		}
	}

	// Compute counts from filtered+trimmed events.
	processCount := 0
	deployCount := 0
	for _, e := range events {
		switch e.Type {
		case eventTypeProcess:
			processCount++
		case eventTypeDeploy, eventTypeBuild:
			deployCount++
		}
	}

	return &EventsResult{
		ProjectID: projectID,
		Events:    events,
		Summary: EventsSummary{
			Total:     len(events),
			Processes: processCount,
			Deploys:   deployCount,
		},
		AppVersions: appVersionCandidates,
	}, nil
}

// timelineAppVersions reads the app versions of the runtime named
// serviceHostname, or of every runtime of the project when it is "".
func timelineAppVersions(ctx context.Context, client platform.Client, services []platform.ServiceStack, serviceHostname string) ([]platform.AppVersionEvent, error) {
	var (
		wg   sync.WaitGroup
		read = make([][]platform.AppVersionEvent, len(services))
		errs = make([]error, len(services))
	)
	for i, svc := range services {
		if svc.IsSystem() || topology.IsManagedService(svc.ServiceStackTypeInfo.ServiceStackTypeVersionName) ||
			serviceHostname != "" && svc.Name != serviceHostname {
			continue
		}
		wg.Go(func() { read[i], errs[i] = client.ListServiceAppVersions(ctx, svc.ID) })
	}
	wg.Wait()
	return slices.Concat(read...), errors.Join(errs...)
}

// classifyFailedVersion gives a failed build or deploy the diagnosis the
// synchronous deploy path gives it (deploy_poll.go), so the agent reads one
// field whether zcp or a push outside it drove the build.
func classifyFailedVersion(ctx context.Context, client platform.Client, fetcher platform.LogFetcher, projectID string, av *platform.AppVersionEvent, te *TimelineEvent) {
	logs, tail := FetchBuildLogTail(ctx, client, fetcher, projectID, av, 200, buildLogTailLines)
	te.BuildLogTail = tail
	cls := ClassifyDeployFailure(FailureInput{
		Phase:     DeployFailurePhase(av.Status.FailedPhase()),
		BuildLogs: logs,
	})
	if cls == nil {
		return
	}
	te.FailureClass = string(cls.Category)
	te.FailureCause = cls.LikelyCause
	// Parity with the deploy-poll path: carry the grounded next-step, not just
	// category + cause (Wave-1 gap).
	te.SuggestedAction = cls.SuggestedAction
}

// BuildVersionNames is the name of each app version processes build, by the
// version's id. The direct version list has no names; a build process carries
// its version's.
func BuildVersionNames(processes []platform.Process) map[string]string {
	names := map[string]string{}
	for _, process := range processes {
		if version := process.AppVersion; process.ActionName == actionStackBuild && version != nil && version.Name != "" {
			names[version.ID] = version.Name
		}
	}
	return names
}

// mapActionName normalizes a Zerops action name.
func mapActionName(name string) string {
	if mapped, ok := ProcessActionWord(name); ok {
		return mapped
	}
	return name
}

// ProcessActionWord is the human-readable word for a Zerops process's action
// name; false for an action without one.
func ProcessActionWord(name string) (string, bool) {
	word, ok := actionNameMap[name]
	return word, ok
}

// calcDuration calculates human-readable duration between two RFC3339 timestamps.
// Accepts both RFC3339 and RFC3339Nano formats.
func calcDuration(started, finished *string) string {
	if started == nil || finished == nil {
		return ""
	}
	s, err := parseTimestamp(*started)
	if err != nil {
		return ""
	}
	f, err := parseTimestamp(*finished)
	if err != nil {
		return ""
	}
	d := f.Sub(s)
	if d < 0 {
		return ""
	}
	return formatDuration(d)
}

// parseTimestamp parses a timestamp in RFC3339 or RFC3339Nano format.
// sortTimelineDescending orders merged timeline events newest-first by parsed
// instant. The three merged API sources emit RFC3339 with varying fractional
// precision, so a lexicographic compare misorders entries at the '.' vs 'Z'
// boundary — and the caller's limit-trim would then drop the genuinely-newest
// event. Parse-compare is the invariant (mirrors logfetcher.go::filterEntries);
// malformed timestamps fall back to string compare, and identical instants get
// a deterministic string tie-break.
func sortTimelineDescending(events []TimelineEvent) {
	sort.SliceStable(events, func(i, j int) bool {
		ti, ei := parseTimestamp(events[i].Timestamp)
		tj, ej := parseTimestamp(events[j].Timestamp)
		if ei != nil || ej != nil {
			return events[i].Timestamp > events[j].Timestamp
		}
		if ti.Equal(tj) {
			return events[i].Timestamp > events[j].Timestamp
		}
		return ti.After(tj)
	})
}

func parseTimestamp(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t, err = time.Parse(time.RFC3339, s)
	}
	return t, err
}

// formatDuration returns a human-readable duration string.
func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		m := int(d.Minutes())
		s := int(d.Seconds()) % 60
		if s > 0 {
			return fmt.Sprintf("%dm%ds", m, s)
		}
		return fmt.Sprintf("%dm", m)
	}
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	if m > 0 {
		return fmt.Sprintf("%dh%dm", h, m)
	}
	return fmt.Sprintf("%dh", h)
}

// buildLogTailLines bounds TimelineEvent.BuildLogTail: enough to show the
// failing command and its error, small enough not to swamp the timeline.
const buildLogTailLines = 40
