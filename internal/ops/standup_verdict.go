package ops

import (
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
)

// StandupRowInput is what one pooled service's verdict row is derived from:
// its app version named Commit and the process behind it, its bearer, and
// the class and words of a failure met on the way.
type StandupRowInput struct {
	Hostname string
	Kind     mate.StandupRowKind
	Commit   string
	// AppVersionID and AppVersionStatus are the version named Commit; empty
	// when none exists.
	AppVersionID     string
	AppVersionStatus platform.VersionStatus
	ProcessID        string
	ProcessStatus    string
	// ZeropsFailed is that Zerops itself failed the process (ZeropsFailed).
	ZeropsFailed bool
	// Unready is the time its readiness check had and did not pass in (Unready).
	Unready time.Duration
	// BearerResolves is read for a pool row only.
	BearerResolves bool
	// Pool is a stage row's part's pool, whose row says whether the stage
	// can be worked on in a lease of it (StandupRowsOf).
	Pool string
	// FailureLogs carries redacted evidence from the phase that failed.
	FailureLogs []string
	// Class and Cause are a failure met on the way ("" for none): one the
	// caller no longer waits on. A ClassUnreachable failure is passed only
	// once its bounded wait is over; while the bound lasts the caller passes
	// none, and the row stays building.
	Class  platform.ErrorClass
	Cause  string
	Detail string
	// Fix is what repairs the failure, for the agent; "" gives the step of
	// its class.
	Fix string
}

// StandupRowOf is the one derivation of a service's verdict row and the one
// owner of its next step. A failed version wins over an accompanying
// failure, such as a bearer still literal after the pool's first build.
// A version a newer one replaced (BACKUP) failed too: the commit no longer
// runs. A pool is done only when its version is active and its bearer
// reference resolves, never from the version alone. Next is "" unless the
// row failed.
func StandupRowOf(in StandupRowInput) mate.StandupRow {
	return standupRowOf(in, poolLeaseUnknown)
}

type standupPoolState uint8

const (
	poolLeaseUnknown standupPoolState = iota
	poolWithoutBuild
	poolLeaseReady
)

// StandupRowsOf reads each pool's verdict before its stages, in either input order.
func StandupRowsOf(inputs []StandupRowInput) []mate.StandupRow {
	rows := make([]mate.StandupRow, len(inputs))
	pools := make(map[string]standupPoolState)
	for i, in := range inputs {
		if in.Kind != mate.RowPool {
			continue
		}
		rows[i] = StandupRowOf(in)
		switch {
		case rows[i].State == mate.RowDone:
			pools[in.Hostname] = poolLeaseReady
		case !in.AppVersionStatus.Runs():
			pools[in.Hostname] = poolWithoutBuild
		}
	}
	for i, in := range inputs {
		if in.Kind != mate.RowPool {
			rows[i] = standupRowOf(in, pools[in.Pool])
		}
	}
	return rows
}

func standupRowOf(in StandupRowInput, pool standupPoolState) mate.StandupRow {
	row := mate.StandupRow{
		Hostname:     in.Hostname,
		Kind:         in.Kind,
		Commit:       in.Commit,
		AppVersionID: in.AppVersionID,
		ProcessID:    in.ProcessID,
	}
	active := in.AppVersionStatus.Runs()
	bearerMissing := in.Kind == mate.RowPool && !in.BearerResolves
	switch {
	case versionFailed(in.AppVersionStatus, in.ProcessStatus):
		row.State, row.Class = mate.RowFailed, platform.ClassFailed
		row.Cause, row.Next = failedVersionVerdict(in, pool)
		row.Detail = failureLogDetail(in)
	case in.AppVersionStatus.Is(platform.BuildStatusBackup):
		row.State, row.Class = mate.RowFailed, platform.ClassFailed
		row.Cause = "A newer version replaced the one setup built."
		row.Next = rerunStep
	case in.Class != "":
		row.State, row.Class = mate.RowFailed, in.Class
		row.Detail = in.Detail
		switch {
		case active && bearerMissing && in.Class == platform.ClassUnreachable:
			row.Cause, row.Next = bearerCause(in)
		case buildInFlight(in) && in.Class == platform.ClassUnreachable:
			// A new run joins this build, never builds again (CommitDeploy).
			row.Cause = in.Cause
			row.Next = "run zerops_standup again: it waits on the build in flight (" + orNamed(in.AppVersionStatus.String(), "building") + ")"
		default:
			row.Cause, row.Next = in.Cause, classStep(in.Class)
			if in.Fix != "" {
				row.Next = in.Fix + " Then " + rerunStep
			}
		}
	case active && !bearerMissing:
		row.State = mate.RowDone
	default:
		row.State = mate.RowBuilding
	}
	return row
}

// buildInFlight reports a version whose build had not ended when the row was
// cut off: one exists, it is not active, and its process did not finish (a
// failed one is versionFailed's).
func buildInFlight(in StandupRowInput) bool {
	return in.AppVersionID != "" && !in.AppVersionStatus.Runs() && ProcessOutcomeOf(in.ProcessStatus) != ProcessFinished
}

// versionFailed reports a version or its build-and-deploy process that ended
// failed or cancelled.
func versionFailed(version platform.VersionStatus, processStatus string) bool {
	outcome := ProcessOutcomeOf(processStatus)
	return version.Failed() || version.Cancelled() || outcome == ProcessFailed || outcome == ProcessCanceled
}

// failedVersionVerdict gives the person's explanation and the way to
// continue. The logs and identifiers are available on the verdict row.
func failedVersionVerdict(in StandupRowInput, pool standupPoolState) (cause, next string) {
	version := in.AppVersionStatus
	switch {
	case in.ZeropsFailed:
		return "Zerops itself failed the build, not the code.", rerunStep
	case version.Is(platform.BuildStatusDeployFailed):
		service := "The stage"
		if in.Kind == mate.RowPool {
			service = "The dev pool"
		}
		failure := ClassifyDeployFailure(FailureInput{Phase: PhaseInit, RuntimeLogs: in.FailureLogs})
		if failure != nil && slices.Contains(failure.Signals, runtimeOOMSignal) {
			return service + " ran out of memory while starting.", "raise " + in.Hostname + "'s minimum memory with zerops_scale before trying setup again"
		}
		if in.Unready > 0 {
			return UnreadyCause(in.Unready), "correct the app or deploy.readinessCheck in zerops.yaml, then " + rebuildStep(in, pool)
		}
		cause = service + " could not finish starting after the build completed."
	case version.Is(platform.BuildStatusBuildFailed):
		cause = "The build failed during setup."
	case version.Is(platform.BuildStatusPreparingRuntimeFail):
		cause = "The build could not prepare the runtime."
	case version.Is(platform.BuildStatusValidationFailed):
		cause = "Zerops rejected the build configuration."
	case version.Cancelled(), ProcessOutcomeOf(in.ProcessStatus) == ProcessCanceled:
		return "The setup deploy was canceled.", rerunStep
	default:
		cause = "The build and deploy did not finish."
	}
	return cause, rebuildStep(in, pool)
}

// failureLogDetail is the row's evidence: the line of a failed build that says
// why, or the last lines of a container that did not start.
func failureLogDetail(in StandupRowInput) string {
	const maxLines, maxBytes = 5, 300
	name, lines := "runtime log", in.FailureLogs
	if in.AppVersionStatus.Is(platform.BuildStatusDeployFailed) {
		lines = lines[max(0, len(lines)-maxLines):]
	} else {
		name, lines = "build log", nil
		if line := BuildFailureLine(in.FailureLogs); line != "" {
			lines = []string{line}
		}
	}
	if len(lines) == 0 {
		return ""
	}
	var quoted []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if len(line) > maxBytes {
			line = strings.ToValidUTF8(line[:maxBytes], "") + "…"
		}
		quoted = append(quoted, line)
	}
	return name + ": " + strings.Join(quoted, " | ")
}

// rerunStep ends every step that changes main: no agent tool commit-deploys
// a branch's commit, the stand-up commit-deploys main.
const rerunStep = "run zerops_standup again: it commit-deploys main"

// rebuildStep is how a failed version is fixed: on a branch, merged to main
// through the HQ change, then the stand-up again. A failed start
// (DEPLOY_FAILED) left its reason in the runtime log, any other in the build's.
// Only a pool that is done offers its stage a branch lease: an active build
// may still have a bearer that does not resolve.
func rebuildStep(in StandupRowInput, pool standupPoolState) string {
	evidence := "the build log"
	if in.AppVersionStatus.Is(platform.BuildStatusDeployFailed) {
		evidence = in.Hostname + "'s runtime log"
	}
	where := "a branch in a checkout on zcp's own container"
	switch {
	case in.Kind == mate.RowPool:
		where += " (the pool has no build to lease)"
	case pool == poolWithoutBuild:
		where += " (its pool " + in.Pool + " has no build to lease)"
	case in.Pool == "" || pool == poolLeaseReady:
		where = "a branch lease"
	}
	return "read " + evidence + ", fix the code on " + where + ", merge it to main through the HQ change, then " + rerunStep
}

// bearerCause names the pool's bearer variable that does not resolve, and
// what makes it resolve: the import writes it, a deploy resolves it.
func bearerCause(in StandupRowInput) (cause, next string) {
	variable := in.Hostname + "_" + leaseTokenAliasKey
	cause = variable + " (${" + in.Hostname + "_" + leaseTokenKey + "}) does not resolve on zcp"
	if in.Cause != "" {
		cause += ": " + in.Cause
	}
	return cause, "deploy " + in.Hostname + " again and run the stand-up again: zcp writes " + variable + " when it imports the pool, and a deploy resolves it"
}

// classStep is the next step for a failure of class c met outside a build
// (c is never "" here).
func classStep(c platform.ErrorClass) string {
	switch c {
	case platform.ClassRefused:
		return "change what the refusal names, then " + rerunStep
	case platform.ClassUnreachable:
		return "once the target answers, " + rerunStep
	case platform.ClassFailed:
		return "fix what the cause names, then " + rerunStep
	}
	return ""
}

// orNamed is s, or name when s is "".
func orNamed(s, name string) string {
	if s == "" {
		return name
	}
	return s
}
