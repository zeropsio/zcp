package ops

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// BuildLogSource names the build a zerops_logs facility=build read came from.
type BuildLogSource struct {
	AppVersionID string                 `json:"appVersionId"`
	Status       platform.VersionStatus `json:"status"`
	// Running is a build still on its way (uploading, building, preparing,
	// deploying): a later read shows its newer lines.
	Running bool `json:"running,omitempty"`
}

// fetchServiceBuildLog is zerops_logs facility=build: the log of svc's newest
// build, a running one included, read the way a deploy reads its failed
// build's log (fetchBuildLog — the build's zbuilder tag, the runtime prepare
// phase logged under it, and the build container's alerts). since does not
// apply: a build's log belongs to its build. search and limit do, over the
// newest lines.
func fetchServiceBuildLog(
	ctx context.Context,
	client platform.Client,
	fetcher platform.LogFetcher,
	projectID string,
	svc *platform.ServiceStack,
	severity string,
	limit int,
	search string,
) (*LogsResult, error) {
	event, found, err := NewestServiceBuild(ctx, client, svc.ID)
	if err != nil {
		return nil, err
	}
	if !found {
		return &LogsResult{
			Entries:       []LogEntryOutput{},
			ServiceStatus: svc.Status,
			EmptyReason:   "no build of this service exists yet — nothing has been deployed to it, so there is no build log.",
		}, nil
	}

	query := limit + 1
	if search != "" {
		query = platform.LogLimitMax
	}
	entries, _, err := fetchBuildLog(ctx, client, fetcher, projectID, &event, severity, query)
	if err != nil {
		return nil, err
	}
	if search != "" {
		entries = platform.SearchLogs(entries, search)
	}
	hasMore := len(entries) > limit
	if hasMore {
		entries = entries[len(entries)-limit:]
	}

	result := &LogsResult{
		Entries: make([]LogEntryOutput, len(entries)),
		HasMore: hasMore,
		Build: &BuildLogSource{
			AppVersionID: event.ID,
			Status:       event.Status,
			Running:      event.Status.InProgress(),
		},
	}
	for i, e := range entries {
		result.Entries[i] = LogEntryOutput{Timestamp: e.Timestamp, Severity: e.Severity, Message: e.Message, Container: e.Container}
	}
	if len(result.Entries) == 0 {
		result.ServiceStatus = svc.Status
		result.EmptyReason = fmt.Sprintf("build %s (%s) has logged nothing that matched yet.", event.ID, event.Status)
		if result.Build.Running {
			result.EmptyReason += " It is still on its way — an upload or a queued build logs nothing; read again shortly."
		}
	}
	return result, nil
}

// ServiceBuild is the version versionID of a service from its direct list, or
// its newest build when versionID is "" or no longer listed. nil is none.
func ServiceBuild(ctx context.Context, client platform.Client, serviceID, versionID string) (*platform.AppVersionEvent, error) {
	versions, err := client.ListServiceAppVersions(ctx, serviceID)
	if err != nil {
		return nil, fmt.Errorf("list app versions: %w", err)
	}
	if named := namedBuild(versions, versionID); versionID != "" && named != nil {
		return named, nil
	}
	return newestBuild(versions), nil
}

// BuildOfCommit is svc's newest version created since that is named after
// commit, or the newest one built without a commit in its name. nil is none:
// what came since is another commit's or still uploads, unnamed until it builds.
func BuildOfCommit(ctx context.Context, client platform.Client, projectID string, svc *platform.ServiceStack, commit string, since time.Time) (*platform.AppVersionEvent, error) {
	versions, err := client.ListServiceAppVersions(ctx, svc.ID)
	if err != nil {
		return nil, fmt.Errorf("list app versions: %w", err)
	}
	processes, err := client.GetProjectProcessesDirect(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("read builds: %w", err)
	}
	names := NewVersionNames(client, projectID, svc, processes)
	unnamed := ""
	for i := range versions {
		created, err := time.Parse(time.RFC3339, versions[i].Created)
		if isStartWithoutCodeEvent(&versions[i]) || err != nil || created.Before(since) {
			continue
		}
		version, err := names.Of(ctx, versions[i].ID)
		if err != nil && !errors.Is(err, ErrVersionNotNamed) {
			return nil, err
		}
		if topology.VersionBuiltFrom(version.Name, commit) {
			return namedBuild(versions, versions[i].ID), nil
		}
		if unnamed == "" && buildAppeared(&versions[i]) && !topology.VersionNamesCommit(version.Name) {
			unnamed = versions[i].ID
		}
	}
	return namedBuild(versions, unnamed), nil
}

// NewestServiceBuild is the service's newest version that carries a build,
// from its direct list: what else ran in the project never hides it. false
// is none.
func NewestServiceBuild(ctx context.Context, client platform.Client, serviceID string) (platform.AppVersionEvent, bool, error) {
	versions, err := client.ListServiceAppVersions(ctx, serviceID)
	if err != nil {
		return platform.AppVersionEvent{}, false, fmt.Errorf("list app versions: %w", err)
	}
	if newest := newestBuild(versions); newest != nil {
		return *newest, true, nil
	}
	return platform.AppVersionEvent{}, false, nil
}

func newestBuild(versions []platform.AppVersionEvent) *platform.AppVersionEvent {
	for i := range versions {
		if !isStartWithoutCodeEvent(&versions[i]) {
			return &versions[i]
		}
	}
	return nil
}
