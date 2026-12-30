package ops

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// maxRollbackCandidates caps how many app-version ids ReactivateAppVersion
// lists back to the caller on a not-found refusal — enough to orient an
// agent without dumping a service's whole history. AppVersionCandidates
// itself is uncapped — the cap only applies to the inline error text.
const maxRollbackCandidates = 5

// AppVersionCandidate is one row of a service's app-version history — the
// SAME shape both ReactivateAppVersion's "does not belong" refusal
// (rollbackCandidateList) and zerops_events' per-service `appVersions`
// section (docs/spec-workflows.md §8 R2 / §12.6 GF-8) render from. The two
// are the candidate sources an agent reads BEFORE calling
// `zerops_deploy appVersion=<id>` — never by probing with a fake id to
// harvest the list from the refusal error.
type AppVersionCandidate struct {
	ID       string                 `json:"id"`
	Name     string                 `json:"name,omitempty"`
	Status   platform.VersionStatus `json:"status"`
	Sequence int                    `json:"sequence"`
	Created  string                 `json:"created,omitempty"`
	// Active marks the CURRENTLY active appVersion (platform.ServiceStatusActive).
	Active bool `json:"active,omitempty"`
	// Backup marks a rollback-eligible appVersion (platform.BuildStatusBackup)
	// — the only status ReactivateAppVersion accepts as a target.
	Backup bool `json:"backup,omitempty"`
	// KeptAt is the platform's last change of the version. For a kept one that
	// is the moment another version took over from it.
	KeptAt string `json:"-"`
}

// AppVersionCandidates reads serviceID's app-version history via
// ListServiceAppVersions — the same source ReactivateAppVersion already used for its "does not
// belong" refusal, now exported so zerops_events and the status envelope
// can surface the identical rows without an agent needing to probe
// zerops_deploy with a fake appVersion id to harvest them from an error
// message. A version created in
// the last moments of an in-flight build/deploy can still be a beat
// behind other platform state settling; a caller reading this right
// after a mutation should re-query rather than treat a short list as
// final.
//
// Newest first (Sequence descending, ListServiceAppVersions' own ordering).
func AppVersionCandidates(ctx context.Context, client platform.Client, serviceID string) ([]AppVersionCandidate, error) {
	versions, err := client.ListServiceAppVersions(ctx, serviceID)
	if err != nil {
		return nil, fmt.Errorf("app version candidates: %w", err)
	}
	return versionCandidates(versions), nil
}

// versionCandidates is one service's app versions as the rows a rollback
// chooses from.
func versionCandidates(versions []platform.AppVersionEvent) []AppVersionCandidate {
	out := make([]AppVersionCandidate, 0, len(versions))
	for _, v := range versions {
		out = append(out, AppVersionCandidate{
			ID:       v.ID,
			Status:   v.Status,
			Sequence: v.Sequence,
			Created:  v.Created,
			Active:   v.Status.Runs(),
			Backup:   v.Status.Is(platform.BuildStatusBackup),
			KeptAt:   v.LastUpdate,
		})
	}
	return out
}

// PreviousVersion is the version that ran before the running one, and how
// many versions a rollback can take. The highest number does not say it: after
// a rollback and a new deploy it is the version that was rolled away from.
func PreviousVersion(candidates []AppVersionCandidate) (id string, kept int) {
	var last time.Time
	for _, c := range candidates {
		if !c.Backup {
			continue
		}
		kept++
		if at, _ := time.Parse(time.RFC3339Nano, c.KeptAt); id == "" || at.After(last) {
			id, last = c.ID, at
		}
	}
	return id, kept
}

// ReactivateAppVersion re-activates a SPECIFIC recorded appVersion of
// hostname via PUT /app-version/{id}/deploy (docs/spec-workflows.md §8 R2
// generalised, §12.6 GF-8) — the rollback path. Unlike
// RedeployLastAppVersion (which only ever targets the newest appVersion,
// for the R2 never-activated-service recovery), this accepts any id the
// caller names, letting an agent roll a service back to an OLDER
// artifact.
//
// Only a BACKUP appVersion (the status a previously-active version flips
// to once a newer one activates, live-verified 2026-09-14) is accepted:
//
//   - the id doesn't belong to hostname's app-version history ⇒ refuse,
//     listing the candidate ids/statuses/sequence (newest first, capped
//     at maxRollbackCandidates) instead of guessing;
//   - the id is the CURRENTLY active appVersion ⇒ refuse "already active,
//     nothing to do" (the platform would 400 appVersionInvalidStatus
//     anyway);
//   - any other status (WAITING_TO_BUILD, DEPLOY_FAILED, ...) ⇒ refuse
//     naming the status — none of those name a built, re-activatable
//     artifact the way BACKUP does.
//
// No platform call happens on any refusal.
//
// The request body is IGNORED by the platform for a BACKUP target
// (live-verified: null / {} / wrong setup all flip cleanly), so this
// sends an empty zerops.yaml + setup rather than resolving/resending real
// content the way RedeployLastAppVersion must for its DEPLOY_FAILED case.
// It answers once Zerops took the request; Reactivation.Follow brings the end.
func ReactivateAppVersion(
	ctx context.Context,
	client platform.Client,
	svc platform.ServiceStack,
	appVersionID string,
) (*Reactivation, error) {
	hostname := svc.Name
	candidates, err := AppVersionCandidates(ctx, client, svc.ID)
	if err != nil {
		return nil, fmt.Errorf("reactivate app version: %w", err)
	}

	var target *AppVersionCandidate
	for i := range candidates {
		if candidates[i].ID == appVersionID {
			target = &candidates[i]
			break
		}
	}
	if target == nil {
		return nil, platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("appVersion %s does not belong to %s. %s", appVersionID, hostname, rollbackCandidateList(hostname, candidates)),
			"Pass one of the listed appVersion ids to zerops_deploy.",
		)
	}

	switch {
	case target.Status.Runs():
		return nil, platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("appVersion %s is already active, nothing to do", appVersionID),
			"",
		)
	case target.Status.Is(platform.BuildStatusBackup):
		// proceed
	default:
		return nil, platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("appVersion %s status is %s, want %s. %s", appVersionID, target.Status, platform.BuildStatusBackup, rollbackCandidateList(hostname, candidates)),
			"Pass one of the listed appVersion ids to zerops_deploy.",
		)
	}

	put, err := putUp(ctx, client, svc.ProjectID, &Reactivation{
		Result: &DeployResult{TargetService: hostname, TargetServiceID: svc.ID, AppVersionID: appVersionID},
		Done:   fmt.Sprintf("re-activated appVersion %s on %s without a rebuild (stack.deploy.backup)", appVersionID, hostname),
	}, "", "")
	if err != nil {
		return put, fmt.Errorf("reactivate app version: %w", err)
	}
	return put, nil
}

// putUpLookBound bounds the look for a process after a lost answer; it runs
// past the caller's cancellation, which may be what lost it.
const putUpLookBound = 30 * time.Second

// putUp asks Zerops to put r's version up. After a lost answer it goes on with
// the process Zerops started all the same; when none shows, r comes back with
// the error, so the caller can name the version that may still go up.
func putUp(ctx context.Context, client platform.Client, projectID string, r *Reactivation, yaml, setup string) (*Reactivation, error) {
	asked := time.Now()
	proc, err := client.RedeployAppVersion(ctx, r.Result.AppVersionID, yaml, setup)
	if platform.IsUncertain(err) {
		look, cancel := context.WithTimeout(context.WithoutCancel(ctx), putUpLookBound)
		defer cancel()
		started, readErr := PutUpProcess(look, client, projectID, r.Result.TargetServiceID, r.Result.AppVersionID, asked)
		if readErr != nil || started == nil {
			return r, err
		}
		proc, err = started, nil
	}
	if err != nil {
		return nil, err
	}
	r.Process = StartedProcess{ProcessID: proc.ID, Action: proc.ActionName, Status: proc.Status, Service: r.Result.TargetService}
	return r, nil
}

// putUpClockSlack is how far this clock may run ahead of Zerops'.
const putUpClockSlack = 10 * time.Second

// PutUpProcess is the newest process that puts versionID up on a service
// without a build and began after asked. nil is none.
func PutUpProcess(ctx context.Context, client platform.Client, projectID, serviceID, versionID string, asked time.Time) (*platform.Process, error) {
	processes, err := zeropsTries(ctx, func() ([]platform.Process, error) {
		return client.GetProjectProcessesDirect(ctx, projectID)
	})
	if err != nil {
		return nil, fmt.Errorf("find what puts app version %s up: %w", versionID, err)
	}
	var newest *platform.Process
	at := asked.Add(-putUpClockSlack)
	for i, p := range processes {
		if !putsVersionUp(p.ActionName) || !touches(p, serviceID) || p.AppVersion != nil && p.AppVersion.ID != versionID {
			continue
		}
		if created, err := parseTimestamp(p.Created); err == nil && created.After(at) {
			newest, at = &processes[i], created
		}
	}
	return newest, nil
}

// VersionLeftDown is versionID when its service neither runs it nor puts it up,
// and nil when it does or the version is not listed. A build read by
// ServiceBuild tells a replaced version as one that landed.
func VersionLeftDown(ctx context.Context, client platform.Client, serviceID, versionID string) (*platform.AppVersionEvent, error) {
	versions, err := client.ListServiceAppVersions(ctx, serviceID)
	if err != nil {
		return nil, fmt.Errorf("list app versions: %w", err)
	}
	for i, v := range versions {
		if v.ID == versionID && (v.Status.Is(platform.BuildStatusBackup) || v.Status.Failed()) {
			return &versions[i], nil
		}
	}
	return nil, nil //nolint:nilnil // nil is a version that is up or on its way
}

// Reactivation is an app version Zerops was asked to put up without a build,
// as a record can hold it: another zcp goes on with its Follow
// (docs/spec-workflows.md §3.6).
type Reactivation struct {
	Result  *DeployResult  `json:"result"`
	Process StartedProcess `json:"process"`
	// Done is the result's message once the process finished.
	Done string `json:"done"`
}

// Follow waits for the process and answers it with its version as it left it.
func (r *Reactivation) Follow(ctx context.Context, client platform.Client) (*platform.AppVersionEvent, *platform.Process, error) {
	TellStarted(ctx, r.Process)
	final, err := FollowProcess(ctx, client, r.Process.ProcessID, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("put an app version up on %s: follow process %s: %w", r.Result.TargetService, r.Process.ProcessID, err)
	}
	return ReactivatedVersion(r.Result.TargetServiceID, r.Result.AppVersionID, final), final, nil
}

// ReactivatedVersion is a version as the process that puts it up again leaves
// it. The version's own status and times tell of the deploy that once built it.
func ReactivatedVersion(serviceID, versionID string, proc *platform.Process) *platform.AppVersionEvent {
	version := &platform.AppVersionEvent{
		ID: versionID, ServiceStackID: serviceID, Created: proc.Created,
		Build: &platform.BuildInfo{PipelineStart: &proc.Created, PipelineFinish: proc.Finished},
	}
	switch ProcessOutcomeOf(proc.Status) {
	case ProcessFinished:
		version.Status = platform.AppVersionStatusActive.Status()
	case ProcessCanceled:
		version.Status = platform.AppVersionStatusCanceled.Status()
	case ProcessFailed:
		version.Status = platform.BuildStatusDeployFailed.Status()
	case ProcessRunning:
		version.Status = platform.BuildStatusDeploying.Status()
	case ProcessUnknown:
		version.Status = platform.ReadVersionStatus(proc.Status)
	}
	return version
}

// rollbackCandidateList renders the ids/statuses/sequence a caller can
// choose from, newest first (AppVersionCandidates' own ordering), capped
// at maxRollbackCandidates, and points at zerops_events for the full,
// uncapped list — the source an agent should read BEFORE calling
// zerops_deploy, not a probe with a fake id.
func rollbackCandidateList(hostname string, candidates []AppVersionCandidate) string {
	if len(candidates) == 0 {
		return fmt.Sprintf("no app-version history for %s", hostname)
	}
	n := min(len(candidates), maxRollbackCandidates)
	parts := make([]string, 0, n)
	for _, c := range candidates[:n] {
		parts = append(parts, fmt.Sprintf("%s (%s, seq %d)", c.ID, c.Status, c.Sequence))
	}
	return fmt.Sprintf("Candidates (newest first): %s. Full history: zerops_events serviceHostname=%s.", strings.Join(parts, "; "), hostname)
}
