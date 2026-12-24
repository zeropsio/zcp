package ops

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// buildTagForEvent returns the exact log tag the Zerops builder emits for a
// given app-version event. Every entry of the build carries this tag
// (verified 2026-04-23 against api.app-prg1.zerops.io), and so does the
// runtime prepare phase's output, which is logged on its own prepare service
// stack, not on the build stack (verified 2026-10-16 on a
// PREPARING_RUNTIME_FAILED appVersion). Scoping a log query by this tag, and
// not by a service stack, surfaces exactly this build's entries from both.
func buildTagForEvent(event *platform.AppVersionEvent) string {
	if event == nil || event.ID == "" {
		return ""
	}
	return "zbuilder@" + event.ID
}

// FetchBuildLogs fetches the last N lines of build pipeline output for the
// given app-version event, the runtime prepare phase's included. Scoped to
// this build via tag identity and the application facility so daemon noise is
// excluded; the build container's own error lines the platform logs without
// the tag (fetchBuildContainerAlerts) are merged in, in time order.
// Best-effort: returns nil on any error.
func FetchBuildLogs(
	ctx context.Context,
	client platform.Client,
	fetcher platform.LogFetcher,
	projectID string,
	event *platform.AppVersionEvent,
	limit int,
) []string {
	entries, _, _ := fetchBuildLog(ctx, client, fetcher, projectID, event, "", limit)
	if entries == nil {
		return nil
	}
	return messagesOf(entries)
}

// FetchVersionBuildLogs reads the named stage version, never the latest build
// of the stage. A successful empty answer is distinct from a failed read.
func FetchVersionBuildLogs(ctx context.Context, client platform.Client, fetcher platform.LogFetcher, projectID, stage, versionID string, limit int) ([]string, error) {
	if client == nil || fetcher == nil || stage == "" || versionID == "" {
		return nil, fmt.Errorf("read version build log: stage, version or platform access missing")
	}
	_, event, err := FindVersionEvent(ctx, client, projectID, stage, versionID)
	if err != nil {
		return nil, fmt.Errorf("read version build log: %w", err)
	}
	entries, _, err := fetchBuildLog(ctx, client, fetcher, projectID, event, "", limit, true)
	if err != nil {
		return nil, fmt.Errorf("read version build log: %w", err)
	}
	return messagesOf(entries), nil
}

// FindVersionEvent is app version versionID of stage and the ID of the
// service that holds it.
func FindVersionEvent(ctx context.Context, client platform.Client, projectID, stage, versionID string) (string, *platform.AppVersionEvent, error) {
	if client == nil || stage == "" || versionID == "" {
		return "", nil, fmt.Errorf("find version: stage, version or platform access missing")
	}
	serviceIDs, err := stageServiceIDs(ctx, client, projectID, stage)
	if err != nil {
		return "", nil, err
	}
	for _, serviceID := range serviceIDs {
		versions, err := client.ListServiceAppVersions(ctx, serviceID)
		if err != nil {
			return "", nil, fmt.Errorf("list stage versions: %w", err)
		}
		for i := range versions {
			if versions[i].ID == versionID {
				return serviceID, &versions[i], nil
			}
		}
	}
	return "", nil, fmt.Errorf("version %s not found on stage %s", versionID, stage)
}

// stageServiceIDs resolves the stage host through the platform's routing
// when it is public; several paths on one host may name different services.
func stageServiceIDs(ctx context.Context, client platform.Client, projectID, stage string) ([]string, error) {
	if !strings.Contains(stage, ".") {
		services, err := client.ListServicesDirect(ctx, projectID)
		if err != nil {
			return nil, fmt.Errorf("read stage services: %w", err)
		}
		svc, err := FindService(services, stage)
		if err != nil {
			return nil, fmt.Errorf("resolve stage: %w", err)
		}
		return []string{svc.ID}, nil
	}
	routings, err := client.ListPublicHTTPRoutings(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("read stage routing: %w", err)
	}
	var ids []string
	seen := map[string]bool{}
	for _, routing := range routings {
		for _, domain := range routing.Domains {
			if !strings.EqualFold(strings.TrimSuffix(domain.Name, "."), strings.TrimSuffix(stage, ".")) {
				continue
			}
			for _, location := range routing.Locations {
				if location.ServiceID != "" && !seen[location.ServiceID] {
					ids = append(ids, location.ServiceID)
					seen[location.ServiceID] = true
				}
			}
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("no service routes stage %s", stage)
	}
	return ids, nil
}

// FetchBuildLogTail returns the build log FetchBuildLogs returns and its last
// n lines, with what says why kept even when it comes earlier: the build
// container's alerts, since a builder the platform stopped for memory starts
// again in the same container and its output fills the tail, and the line that
// names the cause (BuildFailureLine), since a package manager can print its
// whole manual after it.
func FetchBuildLogTail(
	ctx context.Context,
	client platform.Client,
	fetcher platform.LogFetcher,
	projectID string,
	event *platform.AppVersionEvent,
	limit int,
	n int,
) (logs, tail []string) {
	entries, tag, _ := fetchBuildLog(ctx, client, fetcher, projectID, event, "", limit)
	if entries == nil {
		return nil, nil
	}
	logs = messagesOf(entries)
	_, cause := buildFailure(logs)
	start := max(0, len(entries)-n)
	for i, e := range entries {
		if i >= start || e.Tag != tag || i == cause {
			tail = append(tail, e.Message)
		}
	}
	return logs, tail
}

// fetchBuildLog is FetchBuildLogs' entries in time order, with the build's tag:
// an entry without it is one of the build container's alerts. severity, when
// set, is the least severe line kept of the build's own output ("" keeps
// all). A read that failed returns its error; the deploy paths read best
// effort and drop it, zerops_logs facility=build reports it. A Review build
// also reports an unreadable alert stream, which might hold the failure.
func fetchBuildLog(
	ctx context.Context,
	client platform.Client,
	fetcher platform.LogFetcher,
	projectID string,
	event *platform.AppVersionEvent,
	severity string,
	limit int,
	strictAlerts ...bool,
) ([]platform.LogEntry, string, error) {
	tag := buildTagForEvent(event)
	if tag == "" {
		return nil, "", nil
	}
	logAccess, err := client.GetProjectLog(ctx, projectID)
	if err != nil {
		return nil, "", fmt.Errorf("project log access: %w", err)
	}
	entries, err := fetcher.FetchLogs(ctx, logAccess, platform.LogFetchParams{
		Severity: severity,
		Facility: "application",
		Tags:     []string{tag},
		Limit:    limit,
	})
	if err != nil {
		return nil, "", fmt.Errorf("build log %s: %w", tag, err)
	}
	alerts, err := fetchBuildContainerAlerts(ctx, fetcher, logAccess, event, tag, limit)
	if err != nil && len(strictAlerts) > 0 && strictAlerts[0] {
		return entries, tag, fmt.Errorf("build container alerts: %w", err)
	}
	entries = append(entries, alerts...)
	sortByTime(entries)
	return entries, tag, nil
}

// fetchBuildContainerAlerts fetches the error lines the platform logs on the
// build's service stack without the build's tag: a build container that runs
// out of memory is reported as "granted 8.00GB, max: 8.00GB, …" and "OOM
// Alert: Process '…' terminated - memory limit exceeded", while the build's
// tagged output just stops (verified 2026-10-16 on a BUILD_FAILED Next.js
// build). Lines with the build's tag come from the tagged query; anchoring at
// the pipeline start keeps an earlier build's alerts out, so without that
// anchor nothing is fetched.
func fetchBuildContainerAlerts(
	ctx context.Context,
	fetcher platform.LogFetcher,
	logAccess *platform.LogAccess,
	event *platform.AppVersionEvent,
	tag string,
	limit int,
) ([]platform.LogEntry, error) {
	if event.Build == nil || event.Build.ServiceStackID == nil || *event.Build.ServiceStackID == "" || event.Build.PipelineStart == nil {
		return nil, nil
	}
	since, err := time.Parse(time.RFC3339, *event.Build.PipelineStart)
	if err != nil {
		return nil, fmt.Errorf("parse build start: %w", err)
	}
	entries, err := fetcher.FetchLogs(ctx, logAccess, platform.LogFetchParams{
		ServiceID: *event.Build.ServiceStackID,
		Severity:  "error",
		Facility:  "application",
		Since:     since,
		Limit:     limit,
	})
	if err != nil {
		return nil, fmt.Errorf("fetch alerts: %w", err)
	}
	alerts := make([]platform.LogEntry, 0, len(entries))
	for _, e := range entries {
		if e.Tag != tag {
			alerts = append(alerts, e)
		}
	}
	return alerts, nil
}

// sortByTime orders entries by their parsed timestamp, keeping the order of
// entries with the same instant.
func sortByTime(entries []platform.LogEntry) {
	at := make(map[string]time.Time, len(entries))
	for _, e := range entries {
		at[e.Timestamp], _ = time.Parse(time.RFC3339, e.Timestamp)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return at[entries[i].Timestamp].Before(at[entries[j].Timestamp])
	})
}

// FetchBuildWarnings fetches only warning-and-above lines from the build
// pipeline, scoped to this build's tag identity. Used on successful (ACTIVE)
// deploys to surface build issues without full log noise. Previous-build
// warnings are physically excluded — they have a different tag.
// Best-effort: returns nil on any error.
func FetchBuildWarnings(
	ctx context.Context,
	client platform.Client,
	fetcher platform.LogFetcher,
	projectID string,
	event *platform.AppVersionEvent,
	limit int,
) []string {
	if event == nil || event.Build == nil {
		return nil
	}
	tag := buildTagForEvent(event)
	if tag == "" {
		return nil
	}
	logAccess, err := client.GetProjectLog(ctx, projectID)
	if err != nil {
		return nil
	}
	entries, err := fetcher.FetchLogs(ctx, logAccess, platform.LogFetchParams{
		Severity: "warning",
		Facility: "application",
		Tags:     []string{tag},
		Limit:    limit,
	})
	if err != nil {
		return nil
	}
	return messagesOf(entries)
}

// FetchRuntimeLogs fetches the last N lines from the target runtime container
// whose creation time is containerCreationStart. The Since anchor is essential
// because the runtime service-stack persists across deploys — without it,
// stale crash output from the previous container bleeds into this deploy's
// failure context. When containerCreationStart is zero (event mapper hasn't
// populated it), the filter is omitted and the caller receives unanchored
// logs — a best-effort fallback.
// Best-effort: returns nil on any error.
func FetchRuntimeLogs(
	ctx context.Context,
	client platform.Client,
	fetcher platform.LogFetcher,
	projectID string,
	serviceID string,
	containerCreationStart time.Time,
	limit int,
) []string {
	return fetchRuntimeLog(ctx, client, fetcher, projectID, platform.LogFetchParams{
		ServiceID: serviceID,
		Facility:  "application",
		Since:     containerCreationStart,
		Limit:     limit,
	})
}

// startLogWait bounds the wait for a failed start's log. Zerops served its last
// lines up to 11 s after the version's end.
const startLogWait = 20 * time.Second

// FetchFailedStartLogs reads the last limit lines of a version whose container,
// created at containerCreationStart, did not start. The lines of the version
// that still serves are left out where the log tells them apart.
func FetchFailedStartLogs(ctx context.Context, client platform.Client, fetcher platform.LogFetcher, projectID, serviceID string, containerCreationStart time.Time, limit int) []string {
	read := func(ctx context.Context) ([]string, bool, error) {
		lines, err := FetchVersionRuntimeLogs(ctx, client, fetcher, projectID, serviceID, containerCreationStart)
		if err != nil {
			lines = FetchRuntimeLogs(ctx, client, fetcher, projectID, serviceID, containerCreationStart, limit)
		}
		return lines, slices.ContainsFunc(lines, initCommandsEnded), nil
	}
	lines, _ := wait[[]string]{timeout: startLogWait, read: read}.await(ctx)
	return lines[max(0, len(lines)-limit):]
}

// initCommandsEnded reports a line Zerops writes when the init commands of a
// container have ended, or when its start command follows.
func initCommandsEnded(line string) bool {
	return strings.Contains(line, "RUN.INIT COMMANDS FINISHED") || strings.Contains(line, "RUNNING RUN.START COMMAND")
}

// FetchDeployRuntimeErrors reads errors on this version's runtime stack.
// Platform alerts can have no application tag or facility.
func FetchDeployRuntimeErrors(ctx context.Context, client platform.Client, fetcher platform.LogFetcher, projectID, serviceID string, version *platform.AppVersionEvent, limit int) []string {
	if version == nil {
		return nil
	}
	var since time.Time
	if version.Build != nil && version.Build.PipelineStart != nil {
		since, _ = time.Parse(time.RFC3339, *version.Build.PipelineStart)
	}
	if since.IsZero() {
		since, _ = time.Parse(time.RFC3339, version.Created)
	}
	if since.IsZero() {
		return nil
	}
	return fetchRuntimeLog(ctx, client, fetcher, projectID, platform.LogFetchParams{
		ServiceID: serviceID,
		Severity:  "error",
		Since:     since,
		Limit:     limit,
	})
}

func fetchRuntimeLog(ctx context.Context, client platform.Client, fetcher platform.LogFetcher, projectID string, params platform.LogFetchParams) []string {
	if params.ServiceID == "" || client == nil || fetcher == nil {
		return nil
	}
	logAccess, err := client.GetProjectLog(ctx, projectID)
	if err != nil {
		return nil
	}
	entries, err := fetcher.FetchLogs(ctx, logAccess, params)
	if err != nil {
		return nil
	}
	return messagesOf(entries)
}

// FetchVersionRuntimeLogs reads what the containers of a version created at
// created logged. The version before it can serve on and log in the same
// service, so a container that logged before created is left out. When the
// newest lines the log serves do not reach back to created, nothing tells the
// containers apart and the read fails.
func FetchVersionRuntimeLogs(ctx context.Context, client platform.Client, fetcher platform.LogFetcher, projectID, serviceID string, created time.Time) ([]string, error) {
	if client == nil || fetcher == nil || serviceID == "" || created.IsZero() {
		return nil, fmt.Errorf("read version runtime log: service, container creation or platform access missing")
	}
	logAccess, err := client.GetProjectLog(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("project log access: %w", err)
	}
	entries, err := fetcher.FetchLogs(ctx, logAccess, platform.LogFetchParams{
		ServiceID: serviceID,
		Facility:  "application",
		Limit:     platform.LogLimitMax,
	})
	if err != nil {
		return nil, fmt.Errorf("runtime log: %w", err)
	}
	var since []platform.LogEntry
	earlier := map[string]bool{}
	for _, e := range entries {
		at, err := time.Parse(time.RFC3339, e.Timestamp)
		switch {
		case err != nil:
			// A line without a time belongs to no version.
		case at.Before(created):
			earlier[logContainer(e)] = true
		default:
			since = append(since, e)
		}
	}
	if len(earlier) == 0 && len(entries) >= platform.LogLimitMax {
		return nil, fmt.Errorf("runtime log does not reach back to the container's creation")
	}
	var lines []string
	for _, e := range since {
		if !earlier[logContainer(e)] {
			lines = append(lines, e.Message)
		}
	}
	if len(lines) == 0 {
		lines = newestContainerLines(entries, since, created)
	}
	return lines, nil
}

// logContainer names the container that wrote a line. Zerops serves a line with
// its container's hostname and mostly without the container's id.
func logContainer(e platform.LogEntry) string { return cmp.Or(e.Container, e.ContainerID) }

// containerClockSkew bounds how early a container may stamp its first line
// before the platform's creation anchor and still be the version's container.
const containerClockSkew = time.Minute

// newestContainerLines reads the version's container when no container began
// after its creation anchor: the container clock can stamp a container's first
// lines a moment before the platform's anchor. The version's container is then
// the one that logged since the anchor and began last, within containerClockSkew
// of it; a container serving before that stays out.
func newestContainerLines(entries, since []platform.LogEntry, created time.Time) []string {
	first := map[string]time.Time{}
	for _, e := range entries {
		at, err := time.Parse(time.RFC3339, e.Timestamp)
		if err != nil {
			continue
		}
		if seen, ok := first[logContainer(e)]; !ok || at.Before(seen) {
			first[logContainer(e)] = at
		}
	}
	newest, found := "", false
	for _, e := range since {
		if first[logContainer(e)].Before(created.Add(-containerClockSkew)) {
			continue
		}
		if !found || first[logContainer(e)].After(first[newest]) {
			newest, found = logContainer(e), true
		}
	}
	if !found || newest == "" {
		return nil
	}
	var lines []string
	for _, e := range entries {
		if logContainer(e) == newest {
			lines = append(lines, e.Message)
		}
	}
	return lines
}

func messagesOf(entries []platform.LogEntry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Message
	}
	return out
}
