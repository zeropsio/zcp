package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// CommitDeployRequest names one commit deploy: the service it builds into,
// the setup in the commit's zerops.yaml it builds by, and the commit HQ holds.
type CommitDeployRequest struct {
	ServiceID  string
	Hostname   string
	Setup      string
	Repository string
	// Commit is the full commit id, or a Preview build's candidate key, which
	// is never a commit id; the app version is named by it.
	Commit string
	// Over is the version that stood when the caller chose Commit, "" for none.
	// A version that went live since is kept and the error is an
	// OvertakenError; nil replaces any version.
	Over *string
	// Older reports a commit known to be older than Commit: a version of one
	// is replaced although it went live since Over.
	Older func(ctx context.Context, commit string) bool
}

// CommitDeployResult is a submitted or joined commit deploy: the app version
// named by its commit, the build-and-deploy process behind it, and the commit
// it builds. The build itself is read from the app
// version, never waited on here.
type CommitDeployResult struct {
	AppVersionID string
	ProcessID    string
	Commit       string
	// BuildRequested is true once the platform was asked to build and deploy,
	// even when its answer was lost.
	BuildRequested bool
	// PageFile is the source's file of pages, empty when it has none; nil when
	// it was not read, and on a joined build, whose source this run never read.
	PageFile *string
}

// CommitDeploy builds a commit HQ holds into a service with no container's
// checkout: it creates an app version named by the commit, streams the
// commit's deploy source from source into it and starts build-and-deploy.
// Pools and main's previews use this path. A taken Preview uses PreparePreview.
//
// A live build of this commit is joined; a different build is waited to its
// end before this one starts.
//   - a different build is given the stand-up's 20-minute wait;
//   - a version a cut upload left UPLOADING (a zcp restart mid-upload; the
//     platform keeps it so for 14 min and more) is deleted before each try,
//     and any left beside a submitted build after it (F7);
//   - a Zerops answer of class unreachable (5xx, 429, no answer) is tried
//     three times, then the last answer is returned (F11). A
//     build-and-deploy that got no answer is never repeated in the run.
//
// Every error carries its class for platform.ClassOf: a Zerops answer as
// the platform's error, a failure of its own as a deployError.
func CommitDeploy(ctx context.Context, client platform.Client, source DeploySource, req CommitDeployRequest) (CommitDeployResult, error) {
	if req.ServiceID == "" || req.Setup == "" || req.Repository == "" || req.Commit == "" {
		return CommitDeployResult{}, &deployError{class: platform.ClassRefused, step: "commit deploy",
			words: fmt.Sprintf("service %q, setup %q, repository %q and commit %q are all needed", req.ServiceID, req.Setup, req.Repository, req.Commit)}
	}
	name := AppVersionName(req.Commit)
	service, err := zeropsTries(ctx, func() (*platform.ServiceStack, error) {
		return client.GetService(ctx, req.ServiceID)
	})
	if err != nil {
		return CommitDeployResult{}, err
	}
	run := commitRun{client: client, projectID: service.ProjectID, serviceID: req.ServiceID}
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	settled := make(map[string]bool)
	for {
		processes, err := run.builds(waitCtx)
		if err != nil {
			return CommitDeployResult{}, err
		}
		found, decision := commitFlight(processes, req.ServiceID, name, settled)
		if decision == flightWait {
			if err := run.waitFlight(waitCtx, found.ProcessID); err != nil {
				return CommitDeployResult{}, err
			}
			settled[found.ProcessID] = true
			continue
		}
		if decision == flightJoin {
			found.Commit = req.Commit
			return found, nil
		}
		if len(settled) > 0 || req.Over != nil {
			// Read once no other build is live: one that ended has changed the version.
			if service, err = run.service(ctx); err != nil {
				return CommitDeployResult{}, fmt.Errorf("read the version %s runs: %w", req.Hostname, err)
			}
		}
		if err := run.overtaken(ctx, service, req); err != nil {
			return CommitDeployResult{}, err
		}
		res, err := run.build(ctx, source, req, name, service, settled)
		if !errors.Is(err, errBuildBeside) {
			return res, err
		}
	}
}

// errBuildBeside is another build that began during this one's upload.
var errBuildBeside = errors.New("another build began during the upload")

// build submits the commit over the version service runs, three times at most.
func (r commitRun) build(ctx context.Context, source DeploySource, req CommitDeployRequest, name string, service *platform.ServiceStack, settled map[string]bool) (CommitDeployResult, error) {
	if err := holdStageMemory(ctx, r.client, service); err != nil {
		return CommitDeployResult{}, fmt.Errorf("prepare the stage for deploy: %w", err)
	}
	for try := 0; ; try++ {
		if err := r.removeCutUploads(ctx, ""); err != nil {
			return CommitDeployResult{}, err
		}
		res, final, err := r.submit(ctx, source, req, name, settled)
		res.BuildRequested = final
		if err == nil {
			_ = r.removeCutUploads(ctx, res.AppVersionID) // the next run removes what this one could not
			return res, nil
		}
		if final || platform.ClassOf(err) != platform.ClassUnreachable || try == len(zeropsTryPauses) {
			return res, err
		}
		if !pause(ctx, zeropsTryPauses[try]) {
			return res, err
		}
	}
}

// builds are the project's processes, read lag-free.
func (r commitRun) builds(ctx context.Context) ([]platform.Process, error) {
	processes, err := zeropsTries(ctx, func() ([]platform.Process, error) {
		return r.client.GetProjectProcessesDirect(ctx, r.projectID)
	})
	if err != nil {
		return nil, fmt.Errorf("commit deploy: read builds: %w", err)
	}
	return processes, nil
}

func (r commitRun) service(ctx context.Context) (*platform.ServiceStack, error) {
	return zeropsTries(ctx, func() (*platform.ServiceStack, error) {
		return r.client.GetService(ctx, r.serviceID)
	})
}

// waitFlight waits another build to its end.
func (r commitRun) waitFlight(ctx context.Context, process string) error {
	for {
		waited, err := WaitProcesses(ctx, r.client, []string{process}, nil)
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return fmt.Errorf("commit deploy: wait for build %s: %w", process, err)
		}
		if !waited.TimedOut {
			return nil
		}
	}
}

// overtaken is the one answer to whether service runs a version newer than
// req's commit: an OvertakenError when it does. A version is newer when it
// went live since req.Over, unless req.Older knows its commit as older.
func (r commitRun) overtaken(ctx context.Context, service *platform.ServiceStack, req CommitDeployRequest) error {
	if req.Over == nil {
		return nil
	}
	now := DeployedVersion(service)
	if now == "" || now == *req.Over {
		return nil
	}
	if req.Older != nil {
		running, err := RunningVersion(ctx, r.client, r.projectID, service)
		if err == nil && running.Commit != "" && running.Commit != req.Commit && req.Older(ctx, running.Commit) {
			return nil
		}
	}
	return &OvertakenError{Running: service}
}

// uploaded asks overtaken again after the upload, and whether another build
// began during it. What begins after this read is not seen.
func (r commitRun) uploaded(ctx context.Context, req CommitDeployRequest, name string, settled map[string]bool) error {
	if req.Over == nil {
		return nil
	}
	processes, err := r.builds(ctx)
	if err != nil {
		return err
	}
	if _, decision := commitFlight(processes, r.serviceID, name, settled); decision != flightNone {
		return errBuildBeside
	}
	service, err := r.service(ctx)
	if err != nil {
		return fmt.Errorf("read the version %s runs: %w", req.Hostname, err)
	}
	return r.overtaken(ctx, service, req)
}

// OvertakenError is a commit deploy that built nothing, because the service
// runs a version newer than its commit.
type OvertakenError struct {
	Running *platform.ServiceStack
}

func (e *OvertakenError) Error() string {
	return fmt.Sprintf("%s now runs version %s, which this deploy may not replace", e.Running.Name, DeployedVersion(e.Running))
}

// DeployedVersion is the version whose code the service runs, "" without one.
func DeployedVersion(service *platform.ServiceStack) string {
	if !service.HasDeployedCode() {
		return ""
	}
	return service.ActiveAppVersion.ID
}

// AppVersionName is the name of the app version a commit deploy creates:
// the commit in it, so a version shows which head it builds (F13) and a
// later run finds it. topology.AppVersionCommit reads the commit back.
func AppVersionName(commit string) string {
	return topology.AppVersionPrefix + commit
}

// commitRun is one commit deploy's reads and writes on one service.
type commitRun struct {
	client    platform.Client
	projectID string
	serviceID string
}

type flightDecision int

const (
	flightNone flightDecision = iota
	flightWait
	flightJoin
)

// commitFlight waits for other live builds before joining this commit's build.
// A version without the requested name is not evidence of the requested head.
func commitFlight(processes []platform.Process, serviceID, name string, settled map[string]bool) (CommitDeployResult, flightDecision) {
	var matching CommitDeployResult
	for _, p := range processes {
		if !IsStageVersionProcess(p, serviceID) || settled[p.ID] {
			continue
		}
		if p.ActionName != actionStackBuild || p.AppVersion == nil {
			return CommitDeployResult{ProcessID: p.ID}, flightWait
		}
		found := CommitDeployResult{AppVersionID: p.AppVersion.ID, ProcessID: p.ID}
		if p.AppVersion.Name != name || p.ID == "" {
			return found, flightWait
		}
		matching = found
	}
	if matching.ProcessID != "" {
		return matching, flightJoin
	}
	return CommitDeployResult{}, flightNone
}

// inFlight finds a submitted version after an unanswered build request.
func (r commitRun) inFlight(ctx context.Context, name string) (CommitDeployResult, bool, error) {
	processes, err := r.builds(ctx)
	if err != nil {
		return CommitDeployResult{}, false, err
	}
	found, decision := commitFlight(processes, r.serviceID, name, nil)
	return found, decision == flightJoin, nil
}

// touches reports whether process p acts on the service.
func touches(p platform.Process, serviceID string) bool {
	for _, s := range p.ServiceStacks {
		if s.ID == serviceID {
			return true
		}
	}
	return false
}

// removeCutUploads deletes the service's versions a commit deploy created
// and left UPLOADING, except keep (the version just built, which the
// search may still show UPLOADING).
func (r commitRun) removeCutUploads(ctx context.Context, keep string) error {
	uploading, err := zeropsTries(ctx, func() ([]platform.AppVersionEvent, error) {
		return r.client.ListUploadingAppVersions(ctx, r.projectID, r.serviceID)
	})
	if err != nil {
		return err
	}
	for _, v := range uploading {
		if v.ID == keep || !strings.HasPrefix(v.Name, topology.AppVersionPrefix) {
			continue
		}
		if _, err := zeropsTries(ctx, func() (struct{}, error) {
			return struct{}{}, r.client.DeleteAppVersion(ctx, v.ID)
		}); err != nil {
			return err
		}
	}
	return nil
}

// submit is one create, upload and build-and-deploy. A version it created
// and did not hand to the build is deleted before it returns. final is
// true once build-and-deploy was asked: whatever its answer, the run asks
// it no second time.
func (r commitRun) submit(ctx context.Context, source DeploySource, req CommitDeployRequest, name string, settled map[string]bool) (CommitDeployResult, bool, error) {
	opened, err := source.Open(ctx, req.Repository, req.Commit)
	if err != nil {
		return CommitDeployResult{}, false, &SourceError{Err: err}
	}
	defer opened.Archive.Close()
	if err := ctx.Err(); err != nil {
		return CommitDeployResult{}, false, fmt.Errorf("before creating the app version: %w", err)
	}
	if SetupContainers(opened.ZeropsYaml, req.Setup).One {
		holdNotedContainers(ctx, r.client, req, 1)
	}
	versionID, err := uploadCommit(ctx, r.client, req.ServiceID, name, opened.Archive)
	if err != nil {
		return CommitDeployResult{}, false, err
	}
	if err := ctx.Err(); err != nil {
		removeVersion(ctx, r.client, versionID)
		return CommitDeployResult{}, false, fmt.Errorf("before build and deploy: %w", err)
	}
	if err := r.uploaded(ctx, req, name, settled); err != nil {
		removeVersion(ctx, r.client, versionID)
		return CommitDeployResult{}, false, err
	}
	process, err := r.client.BuildAndDeployAppVersion(ctx, versionID, opened.ZeropsYaml, req.Setup)
	switch {
	case err == nil:
		return CommitDeployResult{AppVersionID: versionID, ProcessID: process.ID, Commit: req.Commit, PageFile: opened.PageFile}, true, nil
	case platform.IsUncertain(err) || platform.ClassOf(err) == platform.ClassUnreachable:
		// No answer: the build may have started. The version stays; a live
		// process for it is the build, else the next run finds the version
		// UPLOADING and removes it.
		if found, ok, readErr := r.inFlight(ctx, name); readErr == nil && ok && found.AppVersionID == versionID {
			found.Commit, found.PageFile = req.Commit, opened.PageFile
			return found, true, nil
		}
		return CommitDeployResult{AppVersionID: versionID, Commit: req.Commit}, true, err
	default:
		removeVersion(ctx, r.client, versionID)
		return CommitDeployResult{}, true, err
	}
}

func uploadCommit(ctx context.Context, client platform.Client, service, name string, archive io.Reader) (string, error) {
	id, err := client.CreateAppVersion(ctx, service, name)
	if err != nil {
		return "", fmt.Errorf("create version of %s: %w", service, err)
	}
	if id == "" {
		return "", fmt.Errorf("Zerops returned no version for %s", service) //nolint:staticcheck // Zerops is a name.
	}
	if err := client.UploadAppVersion(ctx, id, archive); err != nil {
		removeVersion(ctx, client, id)
		return "", fmt.Errorf("upload version %s: %w", id, err)
	}
	return id, nil
}

// removeVersionBound bounds the deletion of a version a try left behind;
// it runs past the caller's cancellation, which is what usually cut it.
const removeVersionBound = 30 * time.Second

// removeVersion deletes a version a try created and could not build. A
// deletion that fails leaves it UPLOADING, which the next run deletes.
func removeVersion(ctx context.Context, client platform.Client, versionID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removeVersionBound)
	defer cancel()
	_ = client.DeleteAppVersion(ctx, versionID)
}

// zeropsTryPauses are the pauses between the three tries of a call whose
// failure is of class unreachable.
var zeropsTryPauses = []time.Duration{5 * time.Second, 15 * time.Second}

// zeropsTries is call tried while it fails with class unreachable, three
// times at most; the last answer is returned.
func zeropsTries[T any](ctx context.Context, call func() (T, error)) (T, error) {
	for i := 0; ; i++ {
		out, err := call()
		if err == nil || platform.ClassOf(err) != platform.ClassUnreachable || i == len(zeropsTryPauses) {
			return out, err
		}
		if !pause(ctx, zeropsTryPauses[i]) {
			return out, err
		}
	}
}

// pause waits d, false when the caller stopped first.
func pause(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// SourceError is a deploy source that could not be opened, before Zerops was
// asked anything: the source's own words, its class the cause's.
type SourceError struct{ Err error }

func (e *SourceError) Error() string { return e.Err.Error() }
func (e *SourceError) Unwrap() error { return e.Err }

// deployError is a commit deploy's own failure, not a Zerops answer: the
// step, the source's words verbatim and its class (platform.Classed).
type deployError struct {
	class platform.ErrorClass
	step  string
	words string
	err   error
}

func (e *deployError) Error() string {
	switch {
	case e.words != "":
		return e.step + ": " + e.words
	case e.err != nil:
		return e.step + ": " + e.err.Error()
	}
	return e.step
}

func (e *deployError) Unwrap() error { return e.err }

// Class is the failure's class.
func (e *deployError) Class() platform.ErrorClass { return e.class }
