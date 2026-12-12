// Package updater is the in-place updater of a Mate container, `zcp update run`, the one ExecStart of
// zcp-update.service (design mate-dev notes/designs/2026-12-10-zcp-inplace-update.md §2; docs/spec-mate.md
// §2.1e). systemd keeps one activation of that unit, so one run at most writes the store and the
// binary (INV0). A run reads the record and the facts, asks update.Next for one step, takes it and asks
// again, until Next says done; every step that changes something writes the record first (INV6).
package updater

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/update"
)

// Bin is the binary init, nginx, code-server and every agent session run: it changes only at a commit
// (INV2) or when a foreign write is put back (INV-F).
const Bin = "/usr/local/bin/zcp"

// MateUnit is the Mate's systemd unit.
const MateUnit = "zerops@" + mate.UnitName + ".service"

// UnitName is the updater's own unit; a start of it while it runs merges into that run (INV0).
const UnitName = "zcp-update.service"

// idleWaitBound ends a run that waits on a booting Mate outside a judgement; the timer's next run
// (60-90 s) reads it again. Judging and rolling back wait until the judge's deadline decides.
const idleWaitBound = 3 * time.Minute

// Runner is one run.
type Runner struct {
	Store   update.Store
	Checker *update.Checker
	Logf    func(format string, args ...any)

	rec       update.Record
	mem       update.Memory
	offerWhat string
	wantRetry bool // the requested zcp could not be staged for a passing reason: the request stays
	loop      update.LoopCount
	waited    time.Duration
}

// Run takes every request into the record, then steps until Next says done; a request that arrived
// meanwhile starts another round.
func (r *Runner) Run(ctx context.Context) error {
	rec, err := r.Store.ReadRecord()
	if err != nil {
		return err
	}
	r.rec = rec
	for round := range 3 {
		taken, err := r.takeRequests()
		if err != nil {
			return err
		}
		if round > 0 && !taken {
			return nil
		}
		if err := r.steps(ctx); err != nil {
			return err
		}
	}
	return nil
}

// takeRequests moves every request into the record (a named version becomes Want) and deletes them.
// No request is an automatic run: the drain asks with the organization's policy.
func (r *Runner) takeRequests() (bool, error) {
	paths, reqs := r.Store.Requests()
	if len(paths) == 0 {
		return false, nil
	}
	r.rec.Attended = true
	for _, q := range reqs {
		switch {
		case q.To == "":
		case q.What == update.WhatMate:
			r.rec.WantMate = q.To
		default:
			r.rec.Want = q.To
		}
		r.rec.Force = r.rec.Force || q.Force
	}
	if err := r.Store.WriteRecord(r.rec); err != nil {
		return false, err
	}
	for _, p := range paths {
		_ = os.Remove(p)
	}
	return true, nil
}

func (r *Runner) steps(ctx context.Context) error {
	r.waited = 0
	for range 10000 {
		if err := ctx.Err(); err != nil {
			return err
		}
		f := r.facts(ctx)
		a := update.Next(r.rec, f, r.mem)
		if a != update.ActWait {
			r.Logf("%s %s %s: %s", r.rec.Phase, r.rec.What, r.rec.To, actionName[a])
		}
		done, err := r.take(ctx, a, f)
		if err != nil || done {
			return err
		}
	}
	return errors.New("the run took 10000 steps without reaching done")
}

var actionName = map[update.Action]string{
	update.ActDone: "done", update.ActWait: "wait", update.ActStartMate: "start the Mate",
	update.ActPutBack: "put last-good back over " + Bin, update.ActOffer: "offer", update.ActDrain: "drain",
	update.ActJudge: "judging write", update.ActExit: "fenced exit", update.ActReload: "reload zcp", update.ActRestartMate: "restart the hanging candidate",
	update.ActLink: "link last-good", update.ActInstall: "install last-good over " + Bin, update.ActOpen: "open admission",
	update.ActClear: "clear", update.ActRollBack: "roll back",
}

// take performs one action. done ends this round.
func (r *Runner) take(ctx context.Context, a update.Action, f update.Facts) (done bool, err error) {
	switch a {
	case update.ActDone:
		if r.rec.Phase == update.PhaseIdle && !r.wantRetry && (r.rec.Want != "" || r.rec.WantMate != "" || r.rec.Attended || r.rec.Force) {
			for what, want := range map[string]string{"zcp": r.rec.Want, "Mate": r.rec.WantMate} {
				if want != "" {
					r.Logf("the requested %s %s cannot be offered (not due over last-good, marked failed, not held, or failing its smoke); request dropped", what, want)
				}
			}
			next := r.rec
			next.Want, next.WantMate, next.Attended, next.Force = "", "", false, false
			return true, r.write(next)
		}
		return true, nil
	case update.ActWait:
		if r.rec.Phase == update.PhaseIdle || r.rec.Phase == update.PhaseDraining {
			if r.waited >= idleWaitBound {
				r.Logf("the Mate is not there to ask after %s; the next run asks again", idleWaitBound)
				return true, nil
			}
		}
		time.Sleep(time.Second)
		r.waited += time.Second
		return false, nil
	case update.ActStartMate:
		return false, r.systemctl(ctx, "start", MateUnit)
	case update.ActPutBack:
		// A boot's install.sh or init that ran another zcp also rendered its container steps: they
		// converge from last-good again, as after a commit.
		if err := installBin(ctx, r.Store.LastGoodBinary()); err != nil {
			return false, err
		}
		r.reconcile(ctx)
		return false, nil
	case update.ActInstall:
		return false, installBin(ctx, r.Store.LastGoodBinary())
	case update.ActOffer:
		next := update.Record{Phase: update.PhaseDraining, What: r.offerWhat, To: f.Offer, At: time.Now().UTC(),
			Failed: r.rec.Failed, FailedZCP: r.rec.FailedZCP, FailedMate: r.rec.FailedMate,
			Attended: r.rec.Attended, Force: r.rec.Force}
		next.Want, next.WantMate = r.rec.Want, r.rec.WantMate
		switch {
		case r.offerWhat == update.WhatZCP && f.Offer == r.rec.Want:
			next.Want = ""
		case r.offerWhat == update.WhatMate && f.Offer == r.rec.WantMate:
			next.WantMate = ""
		}
		if err := r.write(next); err != nil {
			return false, err
		}
		cue(ctx)
		return false, nil
	case update.ActDrain:
		return r.drain(ctx)
	case update.ActJudge:
		next := r.rec
		next.Phase, next.Boot, next.At = update.PhaseJudging, f.Boot, time.Now().UTC()
		return false, r.write(next)
	case update.ActExit:
		exiting := showUnit(ctx).pid
		if err := r.exit(ctx); err != nil {
			return false, err
		}
		r.mem.Exited = !r.mem.ExitRefused
		if r.mem.Exited {
			r.startAfterExit(ctx, exiting)
		}
		return false, nil
	case update.ActReload:
		r.mem.Reloaded = true
		return false, r.reload(ctx)
	case update.ActRestartMate:
		return false, r.systemctl(ctx, "restart", MateUnit)
	case update.ActLink:
		if r.rec.What == update.WhatMate {
			return false, mate.SetLastGood(r.rec.To)
		}
		return false, r.Store.Link(r.rec.To)
	case update.ActOpen:
		// Admission stays closed until the committed Mate acknowledges: a failure ends the run in
		// judging, and the timer's next run opens it (finishCommit) instead of clearing a closed Mate.
		if err := mate.OpenCommitted(ctx); err != nil {
			return false, fmt.Errorf("open admission of the committed Mate: %w", err)
		}
		r.mem.Opened = true
		return false, nil
	case update.ActClear:
		return r.clear(ctx)
	case update.ActRollBack:
		next := r.rec
		next.Phase, next.Failed, next.At = update.PhaseRollingBack, r.rec.To, time.Now().UTC()
		r.mem.Reloaded = false // the reload toward the candidate is not one toward last-good
		if r.rec.What == update.WhatMate {
			next.FailedMate = r.rec.To
		} else {
			next.FailedZCP = r.rec.To
		}
		return false, r.write(next)
	}
	return false, fmt.Errorf("unknown action %d", a)
}

func (r *Runner) write(next update.Record) error {
	if err := r.Store.WriteRecord(next); err != nil {
		return err
	}
	if next.Phase != r.rec.Phase {
		// A Mate looping is counted from the phase it loops in: restarts before the judging write (a
		// Mate below the floor, refused at every start) are not the candidate's.
		r.loop.Forget()
	}
	r.rec = next
	return nil
}

// drain asks the serving Mate to prove idle (docs/spec-mate.md §2.1d). A yes binds the record to the
// boot that said it; "not now" ends the round (a draining offer turns idle and postponed).
func (r *Runner) drain(ctx context.Context) (bool, error) {
	d, err := mate.DrainUpdate(ctx, r.rec.To, !r.rec.Attended, r.rec.Force)
	if err == nil {
		r.mem.ExitRefused, r.mem.Exited, r.mem.Drained, r.mem.Reloaded = false, false, true, false
		next := r.rec
		next.DrainBootID, next.Postponed, next.PostponedAt, next.PostponedFor = d.BootID, "", time.Time{}, ""
		return false, r.write(next)
	}
	why := d.Why
	if why == "" {
		why = err.Error()
	}
	r.Logf("not now: %s", why)
	next := r.rec
	next.Postponed, next.PostponedAt, next.PostponedFor = why, time.Now().UTC(), r.rec.What+" "+r.rec.To
	if r.rec.Phase == update.PhaseDraining {
		next = update.Record{Phase: update.PhaseIdle, Failed: r.rec.Failed, FailedZCP: r.rec.FailedZCP,
			FailedMate: r.rec.FailedMate, Want: r.rec.Want, WantMate: r.rec.WantMate, Attended: r.rec.Attended, Force: r.rec.Force,
			Postponed: why, PostponedAt: next.PostponedAt,
			PostponedFor: next.PostponedFor}
	}
	if err := r.write(next); err != nil {
		return true, err
	}
	if r.rec.Phase != update.PhaseRollingBack {
		cue(ctx)
	}
	return true, nil
}

// exit asks the Mate the drain bound to exit (fenced, docs/mate-contract.md, the updater seam); every Mate zcp starts
// is at least MinimumMateVersion, the first with exit.
func (r *Runner) exit(ctx context.Context) error {
	refused, err := mate.ExitUpdate(ctx, r.rec.DrainBootID)
	if refused {
		r.Logf("the Mate refused the exit: its drain no longer holds")
		r.mem.ExitRefused = true
		return nil
	}
	return err
}

// reload asks zerops@mate's supervisor to exec the zcp the exec rule names while its server runs on
// (docs/mate-contract.md, the updater seam): SIGHUP to the unit's main process only, never to the server.
func (r *Runner) reload(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sudo", "systemctl", "kill", "--kill-whom=main", "--signal=HUP", MateUnit)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("reload zcp in %s: %w", MateUnit, err)
	}
	return nil
}

// exitStartBound is how long the updater watches a drained boot stop before leaving its next start to
// systemd; the Mate's graceful stop takes about a second.
const exitStartBound = 15 * time.Second

// startAfterExit restarts the Mate's unit as soon as the boot that exited for the update is gone, so the
// person waits for no RestartSec pause (docs/mate-contract.md, the updater seam). Any failure leaves systemd's own start.
func (r *Runner) startAfterExit(ctx context.Context, exitedPID int) {
	for waited := time.Duration(0); waited < exitStartBound; waited += 100 * time.Millisecond {
		unit := showUnit(ctx)
		switch update.StartAfterExit(unit.sub, unit.pid, exitedPID) {
		case update.AfterExitDone:
			return
		case update.AfterExitRestart:
			if err := r.systemctl(ctx, "restart", MateUnit); err != nil {
				r.Logf("start after the exit: %v; systemd starts it after its pause", err)
				return
			}
			// The loop is counted from NRestarts as read before this restart, which neither flushes
			// nor adds to it.
			r.loop.From(unit.restarts)
			return
		case update.AfterExitWait:
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// clear ends a transaction: idle, keeping every mark. After a zcp commit the container steps converge
// from the new last-good (design §2.1); a failure there is reported and never holds the Mate.
func (r *Runner) clear(ctx context.Context) (bool, error) {
	committed := r.rec.Phase == update.PhaseJudging
	what := r.rec.What
	next := update.Record{Phase: update.PhaseIdle, Failed: r.rec.Failed, FailedZCP: r.rec.FailedZCP,
		FailedMate: r.rec.FailedMate, Want: r.rec.Want, WantMate: r.rec.WantMate, Attended: r.rec.Attended, Force: r.rec.Force}
	if err := r.write(next); err != nil {
		return false, err
	}
	r.mem = update.Memory{}
	cue(ctx)
	if committed && what == update.WhatZCP {
		r.Store.Prune("")
		r.reconcile(ctx)
	}
	return false, nil
}

// reconcile runs the container steps of the committed zcp (`zcp mate reconcile`).
func (r *Runner) reconcile(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.Store.LastGoodBinary(), "mate", "reconcile") //nolint:gosec // the store's committed binary, fixed argv
	cmd.Dir = mate.WorkspaceDir
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		r.Logf("container steps after the commit: %v; the next boot's init repeats them", err)
	}
}

// cue is the loopback cancel, the Mate's cue to re-read `zcp mate status --local` (C4).
func cue(ctx context.Context) { _ = mate.PostUpdate(ctx, "cancel") }

func (r *Runner) systemctl(ctx context.Context, verb, unit string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sudo", "systemctl", verb, "--no-block", unit)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("systemctl %s %s: %w", verb, unit, err)
	}
	return nil
}

// installBin copies src over Bin through a temp file in its directory and a rename (INV-W, K7).
func installBin(ctx context.Context, src string) error {
	tmp := filepath.Join(filepath.Dir(Bin), ".zcp.next")
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for _, argv := range [][]string{{"install", "-m", "0755", src, tmp}, {"mv", "-f", tmp, Bin}} {
		cmd := exec.CommandContext(ctx, "sudo", argv...)
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("install %s over %s: %w", src, Bin, err)
		}
	}
	return nil
}

// facts reads everything Next decides on, afresh.
func (r *Runner) facts(ctx context.Context) update.Facts {
	f := update.Facts{Boot: update.BootID(), BinIsLastGood: sameContent(Bin, r.Store.LastGoodBinary())}
	what := r.rec.What
	unit := showUnit(ctx)
	r.loop.Read(unit.restarts)
	if r.rec.Phase == update.PhaseIdle {
		if unit.active == "inactive" || unit.active == "failed" {
			f.Mate = update.MateStopped
			return f
		}
		f.Mate = update.MateServing
		if !f.BinIsLastGood {
			return f
		}
		f.Offer, what = r.offer(ctx)
		r.offerWhat = what
		f.LastGood = r.lastGood(what)
		return f
	}
	f.LastGood = r.lastGood(what)
	f.DeadlineGone = (r.rec.Phase == update.PhaseJudging || r.rec.Phase == update.PhaseRollingBack) &&
		time.Since(r.rec.At) > update.JudgeDeadline
	if unit.active == "inactive" || unit.active == "failed" {
		f.Mate = update.MateStopped
		return f
	}
	if ready, err := mate.ReadUpdateReadiness(ctx); err == nil {
		f.Mate, f.MateBoot = update.MateServing, ready.BootID
		f.MateRuns = r.runs(ctx, what, unit.pid, ready.Version)
		if f.MateRuns == r.rec.To && r.rec.Phase == update.PhaseJudging {
			f.Healthy = r.healthy(ctx, what)
		}
		return f
	}
	startedAfterWrite := !procStart(unit.pid).Before(r.rec.At)
	switch {
	case r.loop.Looping(unit.restarts):
		f.Mate = update.MateLooping
	case r.rec.Phase == update.PhaseJudging && startedAfterWrite && f.DeadlineGone:
		f.Mate = update.MateHanging
	case r.rec.Phase == update.PhaseRollingBack && unit.pid > 0 && !startedAfterWrite:
		f.Mate = update.MateHanging
	default:
		f.Mate = update.MateWait
	}
	return f
}

func (r *Runner) lastGood(what string) string {
	if what == update.WhatMate {
		return mate.ReadVersions().LastGood
	}
	return r.Store.LastGood()
}

// runs is the version of part what the serving unit runs: the Mate's own answer, or for zcp the
// store version its main process executes.
func (r *Runner) runs(ctx context.Context, what string, pid int, mateVersion string) string {
	if what == update.WhatMate {
		return mateVersion
	}
	exe := procExe(ctx, pid)
	versions := filepath.Join(r.Store.Dir, "versions") + string(filepath.Separator)
	if rest, ok := strings.CutPrefix(exe, versions); ok {
		return strings.Split(rest, string(filepath.Separator))[0]
	}
	return ""
}

// healthy is the judge's check of a serving candidate beyond its answer: a zcp candidate reads the
// Mate's status from the container as it is.
func (r *Runner) healthy(ctx context.Context, what string) bool {
	if what == update.WhatMate {
		return true
	}
	return smoke(ctx, r.Store.Binary(r.rec.To), "mate", "status", "--local", "--json") == nil
}

// offer stages the release to offer, Mate first, and names it with its part; "" when none is due.
// A request's named zcp version goes first.
func (r *Runner) offer(ctx context.Context) (string, string) {
	if r.rec.Want == "" {
		if v := r.mateOffer(ctx); v != "" {
			return v, update.WhatMate
		}
	}
	if v := r.zcpOffer(ctx); v != "" {
		return v, update.WhatZCP
	}
	return "", ""
}

// mateOffer is the Mate build due over its last-good by update.Due: a requested build (a dev build
// `zcp mate update <tarball>` placed) or the newest release.
func (r *Runner) mateOffer(ctx context.Context) string {
	v := mate.ReadVersions()
	if v.LastGood == "" {
		return ""
	}
	rel := mate.Manifest{Version: r.rec.WantMate}
	requested := rel.Version != ""
	if !requested {
		var err error
		if rel, err = mate.DesiredRelease(ctx, http.DefaultClient); err != nil {
			r.Logf("Mate release list: %v", err)
			return ""
		}
	}
	// The build the pin finds is the one running: a dev Mate in current beside a release last-good
	// (placed before the updater owned dev builds) is kept as one in last-good is.
	running := v.LastGood
	if v.DevPin != nil && mate.IsDevVersion(v.Current) {
		running = v.Current
	}
	if !update.Due(rel.Version, running, r.rec.FailedMate, requested, v.DevPin != nil) || mate.BelowFloor(rel.Version) {
		return ""
	}
	sctx, cancel := context.WithTimeout(ctx, mate.InstallTimeout)
	defer cancel()
	if err := mate.StageRelease(sctx, rel, mate.ReplaceFailing); err != nil {
		r.Logf("stage Mate %s: %v", rel.Version, err)
		return ""
	}
	// What the staging left of its deadline folds the records into the staged build's snapshots;
	// what it does not finish the boot folds.
	if report, err := mate.PrefoldRelease(sctx, rel.Version); err != nil {
		r.Logf("prefold Mate %s: %v; its boot folds", rel.Version, err)
	} else {
		r.Logf("prefold Mate %s: %s", rel.Version, report)
	}
	return rel.Version
}

func (r *Runner) zcpOffer(ctx context.Context) string {
	lastGood := r.Store.LastGood()
	want := r.rec.Want
	r.wantRetry = false
	if want == "" {
		latest, err := r.Checker.Latest(ctx)
		if err != nil {
			r.Logf("zcp latest release: %v", err)
			return ""
		}
		want = latest
	}
	if _, pinned := mate.ActiveDevPin(time.Now()); !update.Due(want, lastGood, r.rec.FailedZCP, r.rec.Want != "", pinned) {
		return ""
	}
	bin := r.Store.Binary(want)
	if _, err := os.Stat(bin); err != nil {
		if err := r.Checker.StageBinary(ctx, want, bin); err != nil {
			r.Logf("stage zcp %s: %v", want, err)
			r.wantRetry = r.rec.Want != "" && !errors.Is(err, update.ErrNoAsset)
			return ""
		}
	}
	out, err := exec.CommandContext(ctx, bin, "version").Output()
	if err != nil || !strings.Contains(string(out), want) {
		r.Logf("zcp %s fails its smoke (version: %q, %v); removed", want, strings.TrimSpace(string(out)), err)
		_ = os.RemoveAll(filepath.Dir(bin))
		return ""
	}
	if err := smoke(ctx, bin, "mate", "status", "--local", "--json"); err != nil {
		r.Logf("zcp %s fails its smoke (mate status): %v; removed", want, err)
		_ = os.RemoveAll(filepath.Dir(bin))
		return ""
	}
	return want
}

func smoke(ctx context.Context, bin string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = mate.WorkspaceDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s %s: %w: %s", filepath.Base(filepath.Dir(bin)), strings.Join(args, " "), err, lastLine(out))
	}
	return nil
}

func lastLine(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return lines[len(lines)-1]
}

type unitState struct {
	active   string
	sub      string
	pid      int
	restarts int
}

// showUnit is systemd's word on the Mate's unit; an answer it cannot read is a unit that runs.
func showUnit(ctx context.Context) unitState {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, "systemctl", "show", MateUnit, "-p", "ActiveState", "-p", "SubState", "-p", "MainPID", "-p", "NRestarts").Output()
	s := unitState{active: "active"}
	for line := range strings.SplitSeq(string(out), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "ActiveState":
			s.active = v
		case "SubState":
			s.sub = v
		case "MainPID":
			s.pid, _ = strconv.Atoi(v)
		case "NRestarts":
			s.restarts, _ = strconv.Atoi(v)
		}
	}
	return s
}

// procExe is the binary process pid executes; the unit may run as another user, so sudo reads it then.
func procExe(ctx context.Context, pid int) string {
	if pid <= 0 {
		return ""
	}
	link := fmt.Sprintf("/proc/%d/exe", pid)
	if exe, err := os.Readlink(link); err == nil {
		return strings.TrimSuffix(exe, " (deleted)")
	}
	out, err := exec.CommandContext(ctx, "sudo", "readlink", link).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(strings.TrimSpace(string(out)), " (deleted)")
}

// procStart is when process pid started, from its start time in clock ticks since boot (USER_HZ 100);
// the zero time when it cannot be read.
func procStart(pid int) time.Time {
	if pid <= 0 {
		return time.Time{}
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return time.Time{}
	}
	i := bytes.LastIndexByte(stat, ')')
	fields := strings.Fields(string(stat[i+1:]))
	up, err := os.ReadFile("/proc/uptime")
	if err != nil || len(fields) < 20 {
		return time.Time{}
	}
	ticks, _ := strconv.ParseFloat(fields[19], 64)
	uptime, _ := strconv.ParseFloat(strings.Fields(string(up))[0], 64)
	return time.Now().Add(-time.Duration((uptime - ticks/100) * float64(time.Second)))
}

// sameContent says two files hold the same bytes; a file that cannot be read differs.
func sameContent(a, b string) bool {
	ha, errA := fileSum(a)
	hb, errB := fileSum(b)
	return errA == nil && errB == nil && ha == hb
}

func fileSum(path string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	f, err := os.Open(path)
	if err != nil {
		return sum, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return sum, err
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}
