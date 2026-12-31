package ops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

type PreviewAction uint8

const (
	PreviewWait PreviewAction = iota
	PreviewSettle
	PreviewCreate
	PreviewAsk
	PreviewFollow
	PreviewActive
	PreviewFailed
	PreviewReplace
)

type PreviewVersion struct {
	Action  PreviewAction
	Service *platform.ServiceStack
	Version platform.AppVersionEvent
	Process string
	// Unready is the time the version's readiness check had and did not pass in
	// (Unready), 0 for any other.
	Unready time.Duration
	cut     string
	names   *VersionNames
}

// Confirms checks the source of a caller whose Take did not record its main.
func (v PreviewVersion) Confirms(ctx context.Context, candidate string) (bool, error) {
	if v.Version.ID == "" || v.names == nil {
		return false, nil
	}
	named, err := v.names.Of(ctx, v.Version.ID)
	if err != nil {
		return false, fmt.Errorf("confirm version %s: %w", v.Version.ID, err)
	}
	return named.Name == AppVersionName(candidate), nil
}

var ErrForeignPreview = errors.New("Zerops returned a different preview") //nolint:staticcheck // Zerops is a name.

func readPreviewService(ctx context.Context, client platform.Client, project, service string) (*platform.ServiceStack, error) {
	svc, err := client.GetService(ctx, service)
	if err != nil {
		return nil, fmt.Errorf("read preview %s: %w", service, err)
	}
	if svc == nil {
		return nil, fmt.Errorf("Zerops did not return preview %s", service) //nolint:staticcheck // Zerops is a name.
	}
	if svc.ID != service || svc.ProjectID != "" && svc.ProjectID != project {
		return nil, fmt.Errorf("read preview %s: %w", service, ErrForeignPreview)
	}
	return svc, nil
}

// A missing search hit cannot exclude a version on the direct list.
func ReadPreviewVersion(ctx context.Context, client platform.Client, project, service, candidate, kept string) (PreviewVersion, error) {
	svc, err := readPreviewService(ctx, client, project, service)
	if err != nil {
		return PreviewVersion{}, fmt.Errorf("read preview version: %w", err)
	}
	versions, err := client.ListServiceAppVersions(ctx, service)
	if err != nil {
		return PreviewVersion{}, fmt.Errorf("read versions of %s: %w", service, err)
	}
	processes, err := client.GetProjectProcessesDirect(ctx, project)
	if err != nil {
		return PreviewVersion{}, fmt.Errorf("read processes of %s: %w", project, err)
	}
	return previewVersion(ctx, client, project, svc, versions, processes, AppVersionName(candidate), kept)
}

func previewVersion(ctx context.Context, client platform.Client, project string, svc *platform.ServiceStack, versions []platform.AppVersionEvent, processes []platform.Process, name, kept string) (PreviewVersion, error) {
	out := PreviewVersion{Service: svc}
	active := ""
	if svc.ActiveAppVersion != nil {
		active = svc.ActiveAppVersion.ID
	}
	out.names = NewVersionNames(client, project, svc, processes)
	var unknown error
	var foreign, busy, missingActive bool
	missingActive = active != ""
	var matching []platform.Process
	for _, p := range processes {
		if !touches(p, svc.ID) {
			continue
		}
		v := p.AppVersion
		if IsStageVersionProcess(p, svc.ID) {
			busy = true
		}
		if v == nil || v.ID == "" {
			if p.ActionName == actionStackBuild && !ProcessOutcomeOf(p.Status).Ended() {
				foreign = true
			}
			continue
		}
		if kept == "" && v.Name == "" && p.ActionName == actionStackBuild {
			named, err := out.names.Of(ctx, v.ID)
			if err != nil {
				unknown = err
				continue
			}
			if named.Name != name {
				continue
			}
		} else if kept != "" && v.ID != kept || kept == "" && v.Name != name {
			if IsStageVersionProcess(p, svc.ID) {
				foreign = true
			}
			continue
		}
		matching = append(matching, p)
		if p.ActionName == actionStackBuild && IsProcessLive(p.Status) && p.ID != "" {
			out.Action, out.Version.ID, out.Process = PreviewFollow, v.ID, p.ID
		}
	}
	if out.Action == PreviewFollow {
		return out, nil
	}
	for _, v := range versions {
		if v.ID == "" || v.ServiceStackID != "" && v.ServiceStackID != svc.ID || v.ProjectID != "" && v.ProjectID != project {
			return out, fmt.Errorf("incomplete version history for preview %s", svc.ID)
		}
		if !v.Status.Known() {
			foreign = true
		}
		if v.ID == active {
			missingActive = false
		}
		if v.ID != kept {
			if kept != "" && !v.Status.Is(platform.AppVersionStatusUploading) {
				continue
			}
			named, err := out.names.Of(ctx, v.ID)
			if err != nil {
				unknown = err
				continue
			}
			if named.Name != name {
				// Zerops deletes an earlier check's upload when this one creates its version.
				if v.Status.Is(platform.AppVersionStatusUploading) && !strings.HasPrefix(named.Name, topology.AppVersionPrefix) {
					foreign = true
				}
				continue
			}
			if v.Status.Is(platform.AppVersionStatusUploading) {
				if out.cut != "" || v.ID == active {
					foreign = true
				}
				out.cut = v.ID
				continue
			}
		}
		if out.Version.ID == "" || v.ID == active {
			out.Version = v
		}
	}
	v := out.Version
	if v.ID != "" && v.ID == active {
		if !foreign && v.Status.Runs() {
			out.Action = PreviewActive
		}
		return out, nil
	}
	if v.ID != "" {
		moving := busy || foreign
		return inactiveVersion(out, matching, kept, moving, !moving && !missingActive && unknown == nil), nil
	}
	if unknown != nil {
		return out, fmt.Errorf("name versions of %s: %w", svc.ID, unknown)
	}
	if len(matching) > 0 {
		out.Version.ID = matching[0].AppVersion.ID
		return out, nil
	}
	if busy {
		out.Action = PreviewSettle
	} else if !foreign && !missingActive {
		out.Action = PreviewCreate
	}
	return out, nil
}

// inactiveVersion decides about the check's own version while another, or none, is active.
// moving: the service has work of its own or of others; settled: nothing about it is unread.
func inactiveVersion(out PreviewVersion, matching []platform.Process, kept string, moving, settled bool) PreviewVersion {
	v := out.Version
	if v.Status.Cancelled() {
		out.Action = PreviewFailed
		return out
	}
	if p := UnreadyVersion(matching, v.ID); p != nil {
		out.Unready = Unready(*p)
	}
	if id := ZeropsFailedVersion(matching, v.ID); id != "" {
		if settled {
			if kept == "" && out.cut != "" {
				out.Action, out.Version = PreviewCreate, platform.AppVersionEvent{}
			} else {
				out.Action, out.Process = PreviewReplace, id
			}
		}
		return out
	}
	if v.Status.Failed() {
		out.Action = PreviewFailed
		return out
	}
	for _, p := range matching {
		if p.AppVersion.ID != v.ID {
			continue
		}
		if outcome := ProcessOutcomeOf(p.Status); outcome == ProcessFailed || outcome == ProcessCanceled {
			out.Action = PreviewFailed
		}
		return out
	}
	if v.Status.Is(platform.AppVersionStatusUploading) && !moving {
		out.Action = PreviewAsk
	}
	return out
}

// PreparePreview rechecks the decision after the service and source waits.
// Only this path can create a version for a taken Preview.
func PreparePreview(ctx context.Context, client platform.Client, project string, source DeploySource, req CommitDeployRequest, kept string, canReplace bool) (PreviewVersion, CommitSource, error) {
	var none CommitSource
	svc, err := client.GetService(ctx, req.ServiceID)
	if err != nil {
		return PreviewVersion{}, none, fmt.Errorf("read preview %s: %w", req.ServiceID, err)
	}
	if svc == nil {
		return PreviewVersion{}, none, fmt.Errorf("missing preview %s", req.ServiceID)
	}
	if err := holdStageMemory(ctx, client, svc); err != nil {
		return PreviewVersion{}, none, fmt.Errorf("prepare preview %s: %w", req.ServiceID, err)
	}
	opened, err := source.Open(ctx, req.Repository, req.Commit)
	if err != nil {
		return PreviewVersion{}, none, &SourceError{Err: err}
	}
	defer opened.Archive.Close()
	holdNotedContainers(ctx, client, req, PreviewContainers(cmp.Or(opened.CommittedYaml, opened.ZeropsYaml), req.Setup))
	choice, err := ReadPreviewVersion(ctx, client, project, req.ServiceID, req.Commit, kept)
	if err != nil {
		return choice, none, err
	}
	if choice.Action == PreviewReplace && (kept == "" || !canReplace) {
		choice.Action = PreviewWait
	}
	if choice.Action != PreviewCreate && choice.Action != PreviewReplace {
		return choice, opened, nil
	}
	if choice.cut != "" {
		if err := client.DeleteAppVersion(ctx, choice.cut); err != nil {
			if platform.AppVersionRefusal(err) == platform.VersionBeingBuilt {
				winner, readErr := ReadPreviewVersion(ctx, client, project, req.ServiceID, req.Commit, choice.cut)
				if readErr == nil && (winner.Action == PreviewFollow || winner.Action == PreviewActive || winner.Action == PreviewFailed) {
					return winner, opened, nil
				}
			}
			return PreviewVersion{}, none, &deployError{step: "close preview upload " + choice.cut, err: err, class: platform.ClassUnreachable}
		}
	}
	if err := ctx.Err(); err != nil {
		return PreviewVersion{}, none, fmt.Errorf("before creating the preview version: %w", err)
	}
	id, err := uploadCommit(ctx, client, req.ServiceID, AppVersionName(req.Commit), opened.Archive)
	if err != nil {
		return PreviewVersion{}, none, err
	}
	choice.Version = platform.AppVersionEvent{ID: id}
	return choice, opened, nil
}
