package ops

import (
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
)

// SV-READY — While a stage still builds and every pool is done, the headline
// is "ready".
// witness: internal/mate/status.go | poolsDone = poolsDone && r.Kind != RowPool → poolsDone = poolsDone && r.Kind != RowStage
func TestStandupVerdict_SVReady_PoolsDoneStageBuilding_Ready(t *testing.T) {
	t.Parallel()
	got := mate.StandupHeadlineOf([]mate.StandupRow{
		{Hostname: "webpool", Kind: mate.RowPool, State: mate.RowDone},
		{Hostname: "webstage", Kind: mate.RowStage, State: mate.RowBuilding},
	})
	if got != mate.HeadlineReady {
		t.Fatalf("headline = %q, want %q", got, mate.HeadlineReady)
	}
}

// SV-DONE — Once every pool and every stage is done, the headline is "done",
// not "ready".
// witness: internal/mate/status.go | return HeadlineDone → return HeadlineReady
func TestStandupVerdict_SVDone_EveryRowDone_Done(t *testing.T) {
	t.Parallel()
	got := mate.StandupHeadlineOf([]mate.StandupRow{
		{Hostname: "webpool", Kind: mate.RowPool, State: mate.RowDone},
		{Hostname: "webstage", Kind: mate.RowStage, State: mate.RowDone},
	})
	if got != mate.HeadlineDone {
		t.Fatalf("headline = %q, want %q", got, mate.HeadlineDone)
	}
}

// SV-BUILDING — While a pool still builds, the headline is "building", never
// "ready", even when the stage is done.
// witness: internal/mate/status.go | if poolsDone && pools > 0 { → if pools > 0 {
func TestStandupVerdict_SVBuilding_PoolBuildingStageDone_Building(t *testing.T) {
	t.Parallel()
	got := mate.StandupHeadlineOf([]mate.StandupRow{
		{Hostname: "webpool", Kind: mate.RowPool, State: mate.RowBuilding},
		{Hostname: "webstage", Kind: mate.RowStage, State: mate.RowDone},
	})
	if got != mate.HeadlineBuilding {
		t.Fatalf("headline = %q, want %q", got, mate.HeadlineBuilding)
	}
}

// SV-F17 — With two pools where one failed and the other is done, the
// headline is "failed", never "done".
// witness: internal/mate/status.go | if r.State == RowFailed { → if r.State == RowFailed && r.Kind == RowStage {
func TestStandupVerdict_SVF17_OnePartFailedOneDone_Failed(t *testing.T) {
	t.Parallel()
	got := mate.StandupHeadlineOf([]mate.StandupRow{
		{Hostname: "webpool", Kind: mate.RowPool, State: mate.RowDone},
		{Hostname: "apipool", Kind: mate.RowPool, State: mate.RowFailed, Class: platform.ClassFailed},
	})
	if got != mate.HeadlineFailed {
		t.Fatalf("headline = %q, want %q", got, mate.HeadlineFailed)
	}
}

// SV-F6 — With the pools done and the stage failed, the headline is
// "failed", so the agent's turn starts to fix the stage.
// witness: internal/mate/status.go | if r.State == RowFailed { → if r.State == RowFailed && r.Kind == RowPool {
func TestStandupVerdict_SVF6_PoolsDoneStageFailed_Failed(t *testing.T) {
	t.Parallel()
	got := mate.StandupHeadlineOf([]mate.StandupRow{
		{Hostname: "webpool", Kind: mate.RowPool, State: mate.RowDone},
		{Hostname: "webstage", Kind: mate.RowStage, State: mate.RowFailed, Class: platform.ClassFailed},
	})
	if got != mate.HeadlineFailed {
		t.Fatalf("headline = %q, want %q", got, mate.HeadlineFailed)
	}
}

// SV-POOL-DONE — A pool whose version is active and whose bearer reference
// resolves is "done", leasable.
// witness: internal/ops/standup_verdict.go | bearerMissing := in.Kind == mate.RowPool && !in.BearerResolves → bearerMissing := in.Kind == mate.RowPool
func TestStandupVerdict_SVPoolDone_ActiveAndBearerResolves_Done(t *testing.T) {
	t.Parallel()
	row := StandupRowOf(StandupRowInput{
		Hostname: "webpool", Kind: mate.RowPool, Commit: "3f1c2a9",
		AppVersionID: "nQZWI8p", AppVersionStatus: platform.AppVersionStatusActive.Status(), ProcessID: "pr1", ProcessStatus: "FINISHED",
		BearerResolves: true,
	})
	if row.State != mate.RowDone {
		t.Fatalf("state = %q, want %q", row.State, mate.RowDone)
	}
}

// SV-F2 — A service still being created, with no version and no failure, is
// "building", never "done".
// witness: internal/ops/standup_verdict.go | case active && !bearerMissing: → case !bearerMissing:
func TestStandupVerdict_SVF2_CreatingService_Building(t *testing.T) {
	t.Parallel()
	row := StandupRowOf(StandupRowInput{Hostname: "webstage", Kind: mate.RowStage, Commit: "3f1c2a9"})
	if row.State != mate.RowBuilding {
		t.Fatalf("state = %q, want %q", row.State, mate.RowBuilding)
	}
}

// SV-BEARER-WAIT — A pool whose version is active but whose bearer reference
// does not resolve yet is "building", not leasable from the active version
// alone.
// witness: internal/ops/standup_verdict.go | case active && !bearerMissing: → case active:
func TestStandupVerdict_SVBearerWait_ActivePoolUnresolvedBearer_Building(t *testing.T) {
	t.Parallel()
	row := StandupRowOf(StandupRowInput{
		Hostname: "webpool", Kind: mate.RowPool, Commit: "3f1c2a9",
		AppVersionID: "nQZWI8p", AppVersionStatus: platform.AppVersionStatusActive.Status(), ProcessID: "pr1", ProcessStatus: "FINISHED",
	})
	if row.State != mate.RowBuilding {
		t.Fatalf("state = %q, want %q", row.State, mate.RowBuilding)
	}
}

// SV-F10 — A pool whose bearer still does not resolve once the wait is over
// is "failed" and its cause names the variable <pool>_LEASE_TOKEN, never
// "restart zcp".
// witness: internal/ops/standup_verdict.go | variable := in.Hostname + "_" + leaseTokenAliasKey → variable := in.Hostname + "_" + leaseTokenKey
func TestStandupVerdict_SVF10_BearerUnresolvedAfterWait_FailedNamesVariable(t *testing.T) {
	t.Parallel()
	row := StandupRowOf(StandupRowInput{
		Hostname: "webpool", Kind: mate.RowPool, Commit: "3f1c2a9",
		AppVersionID: "nQZWI8p", AppVersionStatus: platform.AppVersionStatusActive.Status(), ProcessID: "pr1", ProcessStatus: "FINISHED",
		Class: platform.ClassUnreachable,
	})
	if row.State != mate.RowFailed {
		t.Fatalf("state = %q, want %q", row.State, mate.RowFailed)
	}
	if !strings.Contains(row.Cause, "webpool_LEASE_TOKEN") {
		t.Errorf("cause %q does not name webpool_LEASE_TOKEN", row.Cause)
	}
	if strings.Contains(strings.ToLower(row.Cause+row.Next), "restart") {
		t.Errorf("cause %q, next %q tell to restart", row.Cause, row.Next)
	}
}

// SV-F4 — A refusal before any build is "failed" with class "refused" and
// the refusal's own words.
// witness: internal/ops/standup_verdict.go | row.State, row.Class = mate.RowFailed, in.Class → row.State, row.Class = mate.RowFailed, platform.ClassFailed
func TestStandupVerdict_SVF4_RefusedBeforeBuild_FailedRefused(t *testing.T) {
	t.Parallel()
	const words = "zerops.yaml on main has no setup webpool"
	row := StandupRowOf(StandupRowInput{
		Hostname: "webpool", Kind: mate.RowPool, Commit: "3f1c2a9",
		Class: platform.ClassRefused, Cause: words,
	})
	if row.State != mate.RowFailed || row.Class != platform.ClassRefused {
		t.Fatalf("state, class = %q, %q, want %q, %q", row.State, row.Class, mate.RowFailed, platform.ClassRefused)
	}
	if row.Cause != words {
		t.Errorf("cause = %q, want the refusal's words %q", row.Cause, words)
	}
}

// SV-FIX — A refused row whose repair is known keeps the person's words in its
// cause and gives the agent that repair as its next step.
// witness: internal/ops/standup_verdict.go | if in.Fix != "" { → if in.Fix == "" {
func TestStandupVerdict_SVFix_TheAgentGetsTheRepairThePersonPlainWords(t *testing.T) {
	t.Parallel()
	const words, fix = "Its setup is incomplete.", `Add port 4001 to the setup "webpool".`
	row := StandupRowOf(StandupRowInput{Hostname: "webpool", Kind: mate.RowPool, Class: platform.ClassRefused, Cause: words, Fix: fix})
	if row.Cause != words {
		t.Errorf("cause = %q, want %q", row.Cause, words)
	}
	if !strings.HasPrefix(row.Next, fix) || !strings.Contains(row.Next, "zerops_standup") {
		t.Errorf("next = %q, want the repair, then the stand-up again", row.Next)
	}
}

// SV-F5 — A failed first pool build is one "failed" row with its build evidence
// and identifiers in separate fields from the explanation,
// and its next step fixes the code on zcp's own container.
// witness: internal/ops/standup_verdict.go | case versionFailed(in.AppVersionStatus, in.ProcessStatus): → case in.Class == "" && versionFailed(in.AppVersionStatus, in.ProcessStatus):
func TestStandupVerdict_SVF5_FailedFirstPoolBuild_OneRowFixOnZcp(t *testing.T) {
	t.Parallel()
	const bearerWords = "pwpool_LEASE_TOKEN is still ${pwpool_API_TOKEN}"
	const log = "❌ Unable to install package"
	row := StandupRowOf(StandupRowInput{
		Hostname: "pwpool", Kind: mate.RowPool, Commit: "3f1c2a9",
		AppVersionID: "yNHYDse6", AppVersionStatus: platform.BuildStatusBuildFailed.Status(), ProcessID: "pr2", ProcessStatus: "FAILED",
		Class: platform.ClassUnreachable, Cause: bearerWords, FailureLogs: []string{log},
	})
	if row.State != mate.RowFailed || row.Class != platform.ClassFailed {
		t.Fatalf("state, class = %q, %q, want %q, %q", row.State, row.Class, mate.RowFailed, platform.ClassFailed)
	}
	if row.Commit != "3f1c2a9" || row.ProcessID != "pr2" {
		t.Errorf("commit, process = %q, %q, want 3f1c2a9, pr2", row.Commit, row.ProcessID)
	}
	if !strings.Contains(row.Cause, "build") || strings.Contains(row.Cause, bearerWords) || strings.Contains(row.Cause, log) {
		t.Errorf("cause %q should explain the build failure", row.Cause)
	}
	if !strings.Contains(row.Detail, log) {
		t.Errorf("detail %q should carry the build evidence", row.Detail)
	}
	if !strings.Contains(row.Next, "zcp's own container") {
		t.Errorf("next %q does not fix the code on zcp's own container", row.Next)
	}
}

// witness: internal/ops/standup_verdict.go | Phase: PhaseInit, RuntimeLogs → Phase: PhaseBuild, RuntimeLogs
func TestStandupVerdict_SVStageCause_FailedStartup_ExplainsItToThePerson(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, status, log, cause, next string
	}{
		{name: "out of memory", status: platform.BuildStatusDeployFailed.String(),
			log:   "OOM Alert: Process 'MainThread' terminated - memory limit exceeded.",
			cause: "out of memory", next: "zerops_scale"},
		{name: "other startup failure", status: platform.BuildStatusDeployFailed.String(),
			log: "Connection refused", cause: "starting after the build", next: "runtime log"},
		{name: "build out of memory", status: platform.BuildStatusBuildFailed.String(),
			log:   "OOM Alert: Process 'node' terminated - memory limit exceeded.",
			cause: "build failed", next: "build log"},
		{name: "replaced", status: platform.BuildStatusBackup.String(), cause: "newer version replaced", next: "zerops_standup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := StandupRowInput{
				Kind: mate.RowStage, Hostname: "appstage", Commit: "commit-id",
				AppVersionID: "version-id", AppVersionStatus: platform.ReadVersionStatus(tc.status),
				ProcessID: "process-id", ProcessStatus: platform.ProcessStatusFinished,
			}
			if tc.log != "" {
				in.FailureLogs = []string{tc.log}
			}
			row := StandupRowOf(in)
			if row.State != mate.RowFailed || !strings.Contains(row.Cause, tc.cause) || !strings.Contains(row.Next, tc.next) {
				t.Fatalf("row = %+v, want a failed row naming %q and pointing to %q", row, tc.cause, tc.next)
			}
			for _, id := range []string{in.Commit, in.AppVersionID, in.ProcessID, in.AppVersionStatus.String()} {
				if strings.Contains(row.Cause, id) || strings.Contains(row.Next, id) {
					t.Errorf("the explanation or next step exposes %q: %+v", id, row)
				}
			}
			if row.AppVersionID != in.AppVersionID || row.ProcessID != in.ProcessID || row.Commit != in.Commit {
				t.Errorf("row lost its diagnostic identifiers: %+v", row)
			}
			if tc.log != "" && (strings.Contains(row.Cause, tc.log) || !strings.Contains(row.Detail, tc.log)) {
				t.Errorf("log should appear in the detail alone: %+v", row)
			}
		})
	}
}

// witness: internal/ops/standup_verdict.go | if in.Unready > 0 { → if false {
func TestStandupVerdict_ZFUnreadyRow_NamesTheCheck(t *testing.T) {
	t.Parallel()
	row := StandupRowOf(StandupRowInput{Hostname: "apistage", Kind: mate.RowStage, Commit: "3f1c2a9", AppVersionID: "v",
		AppVersionStatus: platform.BuildStatusDeployFailed.Status(), ProcessID: "proc-9", ProcessStatus: "FAILED", Unready: time.Minute})
	if row.State != mate.RowFailed || !strings.Contains(row.Cause, "readiness check did not pass within 1m.") || !strings.Contains(row.Next, "readinessCheck") {
		t.Fatalf("a stage that did not pass its check reads %+v", row)
	}
}

// witness: internal/ops/standup_verdict.go | case in.ZeropsFailed: → case false:
func TestStandupVerdict_ZFToldrow_ZeropsOwnFailureAsksNobodyToFixTheCode(t *testing.T) {
	t.Parallel()
	row := StandupRowOf(StandupRowInput{Hostname: "apistage", Kind: mate.RowStage, Commit: "3f1c2a9", AppVersionID: "v",
		AppVersionStatus: platform.BuildStatusBuildFailed.Status(), ProcessID: "proc-9", ProcessStatus: "FAILED", ZeropsFailed: true})
	if row.State != mate.RowFailed || !strings.Contains(row.Cause, "Zerops itself") || row.ProcessID != "proc-9" || row.Next != rerunStep {
		t.Fatalf("a build Zerops failed reads %+v", row)
	}
}

// witness: internal/ops/standup_verdict.go | case rows[i].State == mate.RowDone: → case in.AppVersionStatus.Runs():
func TestStandupVerdict_SVStageLease_FailedStageNeedsItsPoolsBearer(t *testing.T) {
	t.Parallel()
	svc := &platform.ServiceStack{Name: "devpool", Status: platform.ReadServiceStatus("ACTIVE")}
	key, reference := PoolBearerReference(svc.Name)
	stage := StandupRowInput{
		Hostname: "appstage", Kind: mate.RowStage, Pool: svc.Name,
		AppVersionStatus: platform.BuildStatusBuildFailed.Status(),
	}
	for _, tc := range []struct {
		name, value string
		class       platform.ErrorClass
		lease       bool
	}{
		{"pending", reference, "", false},
		{"timed out", reference, platform.ClassUnreachable, false},
		{"resolved", "resolved", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := LeaseDeps{MateEnabled: true, Env: func(k string) (string, bool) { return tc.value, k == key }}
			token, err := PoolBearer(d, svc.Name)
			if err != nil {
				t.Fatal(err)
			}
			_, missing, err := readPoolBearer(t.Context(), d, svc)
			if err != nil || (missing == nil) != tc.lease {
				t.Fatalf("acquire missing bearer = %v, error = %v, want lease = %t", missing, err, tc.lease)
			}
			pool := StandupRowInput{
				Hostname: svc.Name, Kind: mate.RowPool, AppVersionStatus: platform.AppVersionStatusActive.Status(),
				BearerResolves: token != "", Class: tc.class,
			}
			for i, inputs := range [][]StandupRowInput{{stage, pool}, {pool, stage}} {
				next := StandupRowsOf(inputs)[i].Next
				if strings.Contains(next, "branch lease") != tc.lease ||
					strings.Contains(next, "zcp's own container") == tc.lease || strings.Contains(next, "no build") {
					t.Errorf("want lease = %t, got %q", tc.lease, next)
				}
			}
		})
	}
}
