package ops

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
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
	platform.AppVersionStatusActive:   "DEPLOYED: App version is deployed and running. Build pipeline complete. No further polling needed.",
	statusBuilding:                    "IN_PROGRESS: Build is running. Continue polling; its log as it runs: zerops_logs facility=\"build\" for this event's service.",
	statusBuildFailed:                 "FAILED: Build failed. Read this event's `failureClass` + `failureCause` for the structured diagnosis (populated when LogFetcher is available — same shape as DeployResult.FailureClassification). That IS the build diagnosis — a failed build never started a runtime process, so the service's app log is empty; the build's own log is zerops_logs facility=\"build\" for this event's service. Don't re-call zerops_deploy until the cause is identified — re-running without a fix loops the failure.",
	platform.BuildStatusDeploying:     "IN_PROGRESS: Deploy is running. Continue polling.",
	"PREPARING_RUNTIME_FAILED":        "FAILED: run.prepareCommands exited non-zero. The prepare output is at the end of this event's buildLogTail; read this event's `failureClass` + `failureCause` for the diagnosis.",
	"DEPLOY_FAILED":                   "FAILED: the new container failed after the build (a run.initCommand, the start command or the container itself). Read this service's runtime log (zerops_logs for this event's service, since=10m) — NOT buildLogTail (that's build output).",
	platform.AppVersionStatusCanceled: "CANCELED: Build was canceled.",
}

// statusHint returns an interpretation hint for the given status and hint map.
// Lookup is case-insensitive.
func statusHint(status string, hints map[string]string) string {
	upper := strings.ToUpper(status)
	return hints[upper]
}

const defaultEventsLimit = 50

// Events fetches and merges the project activity timeline.
// Parallel fetch of processes, app versions, and services. When fetcher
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
		processes     []platform.ProcessEvent
		appVersions   []platform.AppVersionEvent
		services      []platform.ServiceStack
		processErr    error
		appVersionErr error
		serviceErr    error
	)

	var wg sync.WaitGroup
	wg.Add(3)

	go func() {
		defer wg.Done()
		processes, processErr = client.SearchProcesses(ctx, projectID, limit)
	}()
	go func() {
		defer wg.Done()
		appVersions, appVersionErr = client.SearchAppVersions(ctx, projectID, limit)
	}()
	go func() {
		defer wg.Done()
		services, serviceErr = client.ListServices(ctx, projectID)
	}()

	wg.Wait()

	if processErr != nil {
		return nil, processErr
	}
	if appVersionErr != nil {
		return nil, appVersionErr
	}
	if serviceErr != nil {
		return nil, serviceErr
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
		if av.Source == "NONE" && av.Build == nil {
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

		te := TimelineEvent{
			Timestamp: av.Created,
			Type:      eventType,
			Action:    eventType,
			Status:    av.Status,
			Service:   svcName,
			Hint:      statusHint(av.Status, appVersionHintMap),
		}

		// C3 closure: classify failed async builds. The deploy-failure
		// classifier already handles the synchronous deploy path
		// (deploy_poll.go); wiring it here gives webhook/actions builds
		// the same `failureClass` + `failureCause` shape the agent
		// already knows from sync deploys, so atoms can read one field
		// regardless of whether the build was ZCP-driven or external.
		// Skipped when fetcher is nil (test/mock callsites that only
		// need metadata) or when status isn't a failure.
		if fetcher != nil {
			if phase := FailurePhaseFromStatus(av.Status); phase != "" {
				logs, tail := FetchBuildLogTail(ctx, client, fetcher, projectID, &av, 200, buildLogTailLines)
				te.BuildLogTail = tail
				if cls := ClassifyDeployFailure(FailureInput{
					Phase:     phase,
					Status:    av.Status,
					BuildLogs: logs,
				}); cls != nil {
					te.FailureClass = string(cls.Category)
					te.FailureCause = cls.LikelyCause
					// Parity with the deploy-poll path: carry the grounded
					// next-step, not just category + cause (Wave-1 gap).
					te.SuggestedAction = cls.SuggestedAction
				}
			}
		}

		events = append(events, te)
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

	appVersionCandidates, err := resolveAppVersionCandidates(ctx, client, services, serviceHostname)
	if err != nil {
		return nil, err
	}
	nameEventAppVersions(ctx, client, projectID, appVersionCandidates)

	// Sort by parsed instant, descending (parse-compare — see
	// sortTimelineDescending). Then trim to limit.
	sortTimelineDescending(events)
	if len(events) > limit {
		events = events[:limit]
	}
	readProcessErrors(ctx, client, events)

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

// The direct version list has no names; build processes carry the version ID
// and name. A missing process leaves its version name unknown.
func nameEventAppVersions(ctx context.Context, client platform.Client, projectID string, candidates []AppVersionCandidate) {
	if len(candidates) == 0 {
		return
	}
	processes, err := client.GetProjectProcessesDirect(ctx, projectID)
	if err != nil {
		return
	}
	for _, process := range processes {
		version := process.AppVersion
		if process.ActionName != "stack.build" || version == nil || version.Name == "" {
			continue
		}
		for i := range candidates {
			candidate := &candidates[i]
			if candidate.ID == version.ID {
				candidate.Name = version.Name
			}
		}
	}
}

// readProcessErrors fills a failed process's FailReason from its by-ID read
// where the activity search gave none: the search's process carries only
// publicMeta.failReason, never the process's `error`, so a failed stack.build
// reached the timeline with no reason at all (verified 2026-10-16 on a
// BUILD_FAILED Next.js build). Best-effort: a failed read leaves it empty.
func readProcessErrors(ctx context.Context, client platform.Client, events []TimelineEvent) {
	for i := range events {
		e := &events[i]
		if e.Type != eventTypeProcess || ProcessOutcomeOf(e.Status) != ProcessFailed || e.FailReason != "" || e.ProcessID == "" {
			continue
		}
		proc, err := client.GetProcess(ctx, e.ProcessID)
		if err != nil || proc.FailReason == nil {
			continue
		}
		e.FailReason = *proc.FailReason
	}
}

// resolveAppVersionCandidates is Events' per-service `appVersions`
// section (docs/spec-workflows.md §8 R2 / §12.6 GF-8): only populated
// when the caller scoped the call to one service, by resolving its
// serviceID from the already-fetched services list and reading the SAME
// candidate rows ReactivateAppVersion's "does not belong" refusal lists.
// A hostname with no matching service (typo, or the service was just
// deleted) returns (nil, nil) rather than erroring — the timeline itself
// is still valid and useful without it.
func resolveAppVersionCandidates(ctx context.Context, client platform.Client, services []platform.ServiceStack, serviceHostname string) ([]AppVersionCandidate, error) {
	if serviceHostname == "" {
		return nil, nil
	}
	for _, s := range services {
		if s.Name != serviceHostname {
			continue
		}
		candidates, err := AppVersionCandidates(ctx, client, s.ID)
		if err != nil {
			return nil, fmt.Errorf("events: %w", err)
		}
		return candidates, nil
	}
	return nil, nil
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
