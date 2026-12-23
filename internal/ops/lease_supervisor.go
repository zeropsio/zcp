package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/update"
)

// A lease always has its supervisor (docs/spec-workflows.md §8 DP-13). A pool
// container released with reset=true comes back as its image and Zerops never
// runs its run.start again, and zcp releases every lease with a reset (DP-4),
// so a reused container runs no zcp-devsup unless zcp starts it: after an
// acquire's checkout, and once when a dev-server call on a lease finds it
// installed but not answering. The start is run.start by hand — `zcp-devsup
// run` in the lease's work dir, as the ssh session's user with the session's
// env (the pool's service env and ZEROPS_StableNumber, DP-6) — detached so it
// outlives the ssh call. A dev service is never started this way: its
// supervisor is its dev setup's run.start (docs/spec-mate.md §2.8a.2).

// leaseSupervisorWait is how many seconds a started supervisor gets for its
// control socket to answer; binding it takes milliseconds.
const leaseSupervisorWait = 10

// leaseSupervisorTimeout bounds one ensure call: the lock wait (60 s), the
// check and the last wait's `ctl status` (each may wait out ctl's own 60 s
// exchange bound, for a supervisor that holds the socket while it boots its
// servers) and the wait itself.
const leaseSupervisorTimeout = 4 * time.Minute

// leaseSupervisorOutcome is what ensuring a lease's supervisor found or did.
type leaseSupervisorOutcome string

const (
	// leaseSupervisorRunning: one answered; nothing was started.
	leaseSupervisorRunning leaseSupervisorOutcome = "running"
	// leaseSupervisorStarted: none answered; zcp started one and it answers.
	leaseSupervisorStarted leaseSupervisorOutcome = "started"
	// leaseSupervisorAbsent: the container has no zcp-devsup, so nothing was
	// started.
	leaseSupervisorAbsent leaseSupervisorOutcome = "absent"
	// leaseSupervisorUnresponsive: a supervisor holds the control socket but
	// did not answer in time; a second is never started beside it.
	leaseSupervisorUnresponsive leaseSupervisorOutcome = "unresponsive"
	// leaseSupervisorFailed: zcp started one and its socket never answered.
	leaseSupervisorFailed leaseSupervisorOutcome = "failed"
)

// leaseSupervisorResult is one ensure.
type leaseSupervisorResult struct {
	outcome leaseSupervisorOutcome
	version string
	// log is the tail of a failed supervisor's own output.
	log string
	// reloadErr is a running supervisor's refusal of the reload an acquire
	// asked for after its overlay (an invalid declaration, say).
	reloadErr error
	// found is the process of each server a supervisor that already
	// answered held when the ensure found it; nil for one it started.
	found map[string]serverProcess
}

// serverProcess is the process a supervisor's answer names for one server:
// its group leader's pid and start time (0 for none), which together tell
// one process from a later one with the same pid.
type serverProcess struct {
	Pid         int   `json:"pid"`
	LeaderStart int64 `json:"leaderStart"`
	// Status is empty when the answer names none.
	Status devsup.Status `json:"status"`
}

// live reports whether the answer named a running process.
func (p serverProcess) live() bool { return p.Pid > 0 }

// leaseSupervisorLog is where a supervisor zcp starts writes its own output,
// beside its state in the zerops user's home ($HOME/.zcp/devsup), as the
// agent addresses it; the reset at release takes it away.
const leaseSupervisorLog = "~/.zcp/devsup/supervisor.log"

// supervisorCurrencyNote says that the supervisor running on alias is older
// than the zcp driving it and names both versions (docs/spec-mate.md §2.8a.2,
// Supervisor currency). It is "" when the supervisor is not older, or when
// either version is not a release.
func (d LeaseDeps) supervisorCurrencyNote(alias, running string) string {
	if d.ZCPRelease == "" || running == "" || !update.Newer(d.ZCPRelease, running) {
		return ""
	}
	return fmt.Sprintf("%s runs zcp-devsup %s, older than this zcp's %s: it keeps serving as it is; release the lease and acquire its branch again to run the newest zcp-devsup its container has", alias, running, d.ZCPRelease)
}

// heldSupervisorNote reads the supervisor a held lease runs, which an
// acquire of its branch never ends (LP-SUP-HELD), and says when it is older
// than this zcp (LP-SUP-CURRENT). It answers the running version, "" with no
// note when the read does not answer: the acquire never waits on it.
func heldSupervisorNote(ctx context.Context, d LeaseDeps, alias string) (string, string) {
	if d.SSH == nil || d.ZCPRelease == "" {
		return "", ""
	}
	readCtx, cancel := context.WithTimeout(ctx, containerIdentityTimeout)
	defer cancel()
	out, err := d.SSH.ExecSSH(readCtx, alias, leaseSupervisorStatusRead)
	if err != nil {
		return "", ""
	}
	sections, err := splitDevsupSections(string(out))
	if err != nil {
		return "", ""
	}
	status, ok := sections["status"]
	var state devsup.State
	if !ok || status.code != devsupCodeOK || json.Unmarshal([]byte(status.body), &state) != nil {
		return "", ""
	}
	return state.Supervisor.Version, d.supervisorCurrencyNote(alias, state.Supervisor.Version)
}

const (
	leaseSupervisorVersionRead = `if command -v zcp-devsup >/dev/null 2>&1; then zcp-devsup ctl version --json 2>/dev/null; c=$?; echo; echo "@@zcp-devsup version $c"; else echo '@@zcp-devsup version 127'; fi`
	leaseSupervisorStatus      = `zcp-devsup ctl status --json 2>/dev/null`
	leaseSupervisorStatusRead  = leaseSupervisorStatus + `; c=$?; echo; echo "@@zcp-devsup status $c"`

	// imageDevsup is where a prepareCommands download puts zcp-devsup, ahead
	// of hostDevsup on the PATH.
	imageDevsup = "/usr/local/bin/zcp-devsup"
	// hostDevsup is the file Zerops mounts from its host into every container
	// and replaces with each release.
	hostDevsup = "/opt/zerops/bin/zcp-devsup"

	// leaseSupervisorRenewalRead answers what the container has installed,
	// what its host provides and what runs.
	leaseSupervisorRenewalRead = leaseSupervisorVersionRead + `; ` +
		`if [ -x ` + hostDevsup + ` ]; then ` + hostDevsup + ` ctl version --json 2>/dev/null; c=$?; echo; echo "@@zcp-devsup host $c"; else echo '@@zcp-devsup host 127'; fi; ` +
		leaseSupervisorStatusRead
)

// renewLeaseSupervisor brings the lease container alias to the newest
// zcp-devsup it has (renewSupervisor). woken says that this call just started
// the container: run.start then booted the supervisor that answers, and its
// servers are that boot's starts, not a person's work, so it ends even with
// servers running. The supervisor that replaces it starts them again
// (LP-SUP-WOKEN).
func renewLeaseSupervisor(ctx context.Context, d LeaseDeps, alias string, woken bool) error {
	if d.ZCPRelease == "" {
		return nil
	}
	readCtx, cancel := context.WithTimeout(ctx, leaseSupervisorTimeout)
	defer cancel()
	out, err := d.SSH.ExecSSH(readCtx, alias, leaseSupervisorRenewalRead)
	if err != nil {
		return fmt.Errorf("read the container's supervisor: %w", err)
	}
	return renewSupervisor(ctx, d.SSH, alias, out, false, woken)
}

// supervisorRenewal is what a container needs to run the newest zcp-devsup it
// has.
type supervisorRenewal struct {
	// installed is the version the container's PATH answers, and version the
	// one it answers after the renewal.
	installed, version string
	// dropImage removes the image's older download, so that the PATH answers
	// the host's file.
	dropImage bool
	// pid is the older supervisor to end, 0 for none. status is the answer
	// it gave.
	pid    int
	status string
	// woken says the supervisor booted with a container this call started:
	// its servers may run, and its status changes meanwhile.
	woken bool
}

// renewSupervisor makes host run the newest zcp-devsup it has. read is
// leaseSupervisorRenewalRead's answer. warm says that a checkout may take the
// container meanwhile.
func renewSupervisor(ctx context.Context, ssh SSHDeployer, host string, read []byte, warm, woken bool) error {
	plan, err := planSupervisorRenewal(read, woken)
	if err != nil || plan == nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, leaseSupervisorTimeout)
	defer cancel()
	out, err := ssh.ExecSSH(callCtx, host, leaseSupervisorRenewCommand(*plan, warm))
	if err != nil {
		return fmt.Errorf("replace the older supervisor over ssh: %w", err)
	}
	if strings.TrimSpace(string(out)) != plan.version {
		return errors.New("the container did not confirm the newer supervisor version")
	}
	return nil
}

// planSupervisorRenewal is nil when the container runs the newest zcp-devsup
// it has. Versions that are not releases are never replaced: they are a build
// the pool's image installs on purpose (ZCP_DEVSUP_URL).
func planSupervisorRenewal(read []byte, woken bool) (*supervisorRenewal, error) {
	sections, err := splitDevsupSections(string(read))
	if err != nil {
		return nil, fmt.Errorf("read the container's supervisor: %w", err)
	}
	reply := sections["version"]
	if reply.code == devsupCodeAbsent {
		return nil, nil //nolint:nilnil // nothing installed, so nothing to renew
	}
	installed := answeredVersion(reply)
	if installed == "" {
		return nil, errors.New("the container's supervisor did not report its version")
	}
	plan := &supervisorRenewal{installed: installed, version: installed, woken: woken}
	if provided := answeredVersion(sections["host"]); update.IsRelease(installed) && update.Newer(provided, installed) {
		plan.version, plan.dropImage = provided, true
	}
	status := sections["status"]
	if status.code == devsupCodeNoSupervisor {
		if !plan.dropImage {
			return nil, nil //nolint:nilnil // the newest is installed and none runs
		}
		return plan, nil
	}
	var state devsup.State
	if status.code != devsupCodeOK || json.Unmarshal([]byte(status.body), &state) != nil ||
		state.Supervisor.Pid <= 1 || state.Servers == nil {
		return nil, errors.New("the running supervisor did not confirm that it is idle")
	}
	if running := state.Supervisor.Version; !update.Newer(plan.version, running) {
		if !plan.dropImage {
			return nil, nil //nolint:nilnil // the newest runs
		}
		return plan, nil
	}
	for _, server := range state.Servers {
		if !woken && (server.Status != devsup.StatusStopped || server.Desired != devsup.DesiredStopped || server.Pid != 0 || server.Pgid != 0) {
			return nil, errors.New("the existing supervisor has active dev servers")
		}
	}
	plan.pid, plan.status = state.Supervisor.Pid, status.body
	return plan, nil
}

// answeredVersion is the file's own version in a `ctl version` answer, ""
// when it did not answer.
func answeredVersion(reply devsupAnswer) string {
	var file struct {
		Version string `json:"version"`
	}
	if reply.code != devsupCodeOK || json.Unmarshal([]byte(reply.body), &file) != nil {
		return ""
	}
	return file.Version
}

func leaseSupervisorLock(seconds int) string {
	return `exec 9>>"$d/ensure.lock" || exit 1; ` + leaseFlockWait("9", seconds)
}

// leaseSupervisorRenewCommand carries plan out and prints the version the PATH
// answers then. Everything runs under the lock DP-13 starts a supervisor
// with, and warm adds the checkout's lock. The image's download goes before
// the TERM, because zenv can run run.start again as soon as the old process
// exits. The process is not the SSH shell's child and ctl exposes no shutdown
// receipt, so the command holds the process's executable open and waits until
// the pid no longer runs it.
func leaseSupervisorRenewCommand(plan supervisorRenewal, warm bool) string {
	q := shellQuote
	steps := []string{`refuse() { printf '%s\n' "$1" >&2; exit 1; }`}
	if warm {
		wd := q(LeaseWorkDir)
		steps = append(steps,
			"exec "+leaseCheckoutLockFD+"<"+wd,
			"flock -n "+leaseCheckoutLockFD+" || refuse 'a checkout or clone holds the work directory'",
			"[ ! -e "+q(LeaseWorkDir+"/.git")+" ] || [ -f "+q(LeaseWorkDir+"/.git/"+leaseWarmStateFile)+" ] || refuse 'a lease already checked out the work directory'",
		)
	}
	steps = append(steps,
		`d="$HOME/.zcp/devsup"; mkdir -p "$d" || exit 1`,
		leaseSupervisorLock(5)+` || refuse 'the supervisor lock is busy'`,
		`[ "$(zcp-devsup ctl version)" = `+q(plan.installed)+` ] || refuse 'the installed supervisor changed meanwhile'`,
	)
	if plan.dropImage {
		steps = append(steps,
			`[ "$(command -v zcp-devsup)" = `+imageDevsup+` ] || refuse 'the older zcp-devsup is outside its image path'`,
			`[ "$(`+hostDevsup+` ctl version)" = `+q(plan.version)+` ] || refuse 'the zcp-devsup Zerops provides changed meanwhile'`,
		)
	}
	if plan.pid == 0 {
		// Removing the file under a supervisor that boots now would leave it
		// running beside a newer ctl.
		steps = append(steps, leaseSupervisorStatus+` >/dev/null; [ $? -eq 2 ] || refuse 'a supervisor started meanwhile'`)
	} else {
		same := `[ "$code" -eq 0 ] && [ "$state" = ` + q(plan.status) + ` ] || refuse 'the supervisor changed or started servers meanwhile'`
		if plan.woken {
			same = `[ "$code" -eq 0 ] || refuse 'the supervisor stopped answering meanwhile'`
		}
		steps = append(steps,
			`state=$(`+leaseSupervisorStatus+`); code=$?`,
			same,
			"pid="+strconv.Itoa(plan.pid),
			`case "$(readlink "/proc/$pid/exe")" in */zcp-devsup|*'/zcp-devsup (deleted)') ;; *) refuse 'the reported pid is not a zcp-devsup process' ;; esac`,
			`exec 8<"/proc/$pid/exe" || refuse 'cannot open the running supervisor executable'`,
			`old=/proc/$$/fd/8`,
		)
	}
	if plan.dropImage {
		steps = append(steps,
			`sudo -n rm -f -- `+imageDevsup+` || refuse 'cannot remove the older zcp-devsup'`,
			`hash -r`,
		)
	}
	if plan.pid != 0 {
		exit := leaseSupervisorIdleExit
		if plan.woken {
			exit = leaseSupervisorWokenExit
		}
		steps = append(steps,
			`if [ "/proc/$pid/exe" -ef "$old" ]; then`,
			`  kill -TERM "$pid" || refuse 'cannot end the older supervisor'`,
			`  end=$(( $(date +%s) + `+strconv.Itoa(int(exit/time.Second))+` ))`,
			`  while [ "/proc/$pid/exe" -ef "$old" ]; do [ "$(date +%s)" -lt "$end" ] || refuse 'the older supervisor did not exit'; sleep 0.1; done`,
			`fi`,
		)
	}
	return strings.Join(append(steps, `zcp-devsup ctl version`), "\n")
}

// leaseSupervisorIdleExit bounds the wait for the exit of a supervisor that
// runs no server.
const leaseSupervisorIdleExit = 5 * time.Second

// leaseSupervisorWokenExit bounds the wait for a woken supervisor's exit: it
// stops its servers first, each within the supervisor's grace.
const leaseSupervisorWokenExit = 60 * time.Second

func leaseSupervisorRenewNote(err error) string {
	if err == nil {
		return ""
	}
	return "zcp could not replace the container's older zcp-devsup (" + boundedText(sshFailureText(err)) + ")"
}

// leaseSupervisorCommand starts `zcp-devsup run` in workDir unless a
// supervisor already holds the control socket, and waits up to waitSeconds
// for the one it started to answer. It answers in devsup sections: "check"
// carries `ctl status`'s state and exit code before anything is started (127
// without the binary); "started" the state and code after the start; "log" the tail of the
// started supervisor's output when it does not answer. The servers' sibling
// overlay and an acquire's reload are separate exchanges after it
// (afterLeaseCheckout): the overlay is computed and sent under the group's
// lock, which this command, whose start may wait seconds, never holds.
//
// Only `ctl status` exit 2 (no supervisor: the socket is absent or refused)
// starts one: 0 answers, and 5 holds the socket unanswering, so a second would
// fight it for the socket and the servers' ports. Where flock exists the check
// and the start run under a lock in the state dir, so concurrent calls start
// one. The supervisor runs in its own session (setsid; nohup where there is
// none), stdin from /dev/null, its output appended to leaseSupervisorLog and
// the lock's descriptor closed, so it holds nothing of the ssh session and
// outlives it, in a scope of its own (ownScopeStep) with the dev servers it
// starts. workDir is shell-quoted; nothing else is composed in.
func leaseSupervisorCommand(workDir string, waitSeconds int) string {
	status := `state=$(` + leaseSupervisorStatus + `); c=$?`
	report := `if [ "$c" -eq 0 ]; then printf '%s\n' "$state"; fi`
	run := `zcp-devsup run </dev/null >>"$d/supervisor.log" 2>&1 9>&-`
	return ownScopeStep(ownScopeDevsup) + strings.Join([]string{
		`if ! command -v zcp-devsup >/dev/null 2>&1; then echo '@@zcp-devsup check 127'; exit 0; fi`,
		`d="$HOME/.zcp/devsup"`,
		`mkdir -p "$d" || exit 1`,
		`if command -v flock >/dev/null 2>&1; then ` + leaseSupervisorLock(60) + ` || exit 1; fi`,
		status,
		report,
		`echo "@@zcp-devsup check $c"`,
		`if [ "$c" -ne 2 ]; then exit 0; fi`,
		`cd ` + shellQuote(workDir) + ` || exit 1`,
		`if command -v setsid >/dev/null 2>&1; then setsid ` + run + ` & else nohup ` + run + ` & fi`,
		`end=$(( $(date +%s) + ` + strconv.Itoa(waitSeconds) + ` ))`,
		`while :; do ` + status + `; if [ "$c" -ne 2 ] || [ "$(date +%s)" -ge "$end" ]; then break; fi; sleep 0.2 2>/dev/null || sleep 1; done`,
		report,
		`echo "@@zcp-devsup started $c"`,
		`if [ "$c" -ne 0 ]; then tail -n 20 "$d/supervisor.log" 2>/dev/null; echo '@@zcp-devsup log 0'; fi`,
	}, "\n")
}

// ensureLeaseSupervisor makes sure zcp-devsup runs in the leased container
// behind alias, leaving one that answers alone: a dev-server call never
// reloads (with the declaration missing from a checkout a reload would stop
// every server); an acquire reloads one that answered by its own call, after
// the overlay (afterLeaseCheckout).
func ensureLeaseSupervisor(ctx context.Context, ssh SSHDeployer, alias string) (leaseSupervisorResult, error) {
	return ensureSupervisorIn(ctx, ssh, alias, LeaseWorkDir, leaseSupervisorWait)
}

// ensureSupervisorIn is ensureLeaseSupervisor with the work dir and the wait
// given.
func ensureSupervisorIn(ctx context.Context, ssh SSHDeployer, alias, workDir string, waitSeconds int) (leaseSupervisorResult, error) {
	callCtx, cancel := context.WithTimeout(ctx, leaseSupervisorTimeout)
	defer cancel()
	out, err := ssh.ExecSSH(callCtx, alias, leaseSupervisorCommand(workDir, waitSeconds))
	err = withoutAnswer(err)
	if err != nil {
		return leaseSupervisorResult{}, fmt.Errorf("start zcp-devsup on %s: %w", alias, err)
	}
	sections, err := splitDevsupSections(string(out))
	if err != nil {
		return leaseSupervisorResult{}, fmt.Errorf("start zcp-devsup on %s: %w", alias, err)
	}
	check, ok := sections["check"]
	if !ok {
		return leaseSupervisorResult{}, fmt.Errorf("start zcp-devsup on %s: unreadable answer %q", alias, withoutState(string(out)))
	}
	return ensureOutcome(alias, out, check, sections)
}

// ensureOutcome reads what an ensure found or did from its answer's sections.
func ensureOutcome(alias string, out []byte, check devsupAnswer, sections map[string]devsupAnswer) (leaseSupervisorResult, error) {
	switch check.code {
	case devsupCodeAbsent:
		return leaseSupervisorResult{outcome: leaseSupervisorAbsent}, nil
	case devsupCodeOK:
		state := answeredState(check)
		return leaseSupervisorResult{outcome: leaseSupervisorRunning, version: state.Supervisor.Version, found: state.Servers}, nil
	case devsupCodeUnresponsive:
		return leaseSupervisorResult{outcome: leaseSupervisorUnresponsive}, nil
	case devsupCodeNoSupervisor:
	default:
		return leaseSupervisorResult{}, fmt.Errorf("start zcp-devsup on %s: zcp-devsup ctl status exited %d", alias, check.code)
	}
	started, ok := sections["started"]
	if !ok {
		return leaseSupervisorResult{}, fmt.Errorf("start zcp-devsup on %s: unreadable answer %q", alias, withoutState(string(out)))
	}
	switch started.code {
	case devsupCodeOK:
		return leaseSupervisorResult{outcome: leaseSupervisorStarted, version: answeredState(started).Supervisor.Version}, nil
	case devsupCodeUnresponsive:
		return leaseSupervisorResult{outcome: leaseSupervisorUnresponsive}, nil
	}
	return leaseSupervisorResult{outcome: leaseSupervisorFailed, log: sections["log"].body}, nil
}

// supervisorRead is what zcp reads of a supervisor's state: its version
// and each server's process.
type supervisorRead struct {
	Supervisor devsup.SupervisorInfo    `json:"supervisor"`
	Servers    map[string]serverProcess `json:"servers"`
}

// answeredState is what a supervisor's status answer carries; empty when it
// carries nothing that reads.
func answeredState(answer devsupAnswer) supervisorRead {
	var state supervisorRead
	if json.Unmarshal([]byte(answer.body), &state) != nil {
		return supervisorRead{}
	}
	return state
}

// leaseSupervisorNote is what an acquire says about the lease's supervisor:
// nothing when one answers. A supervisor that is missing or will not start
// never fails the acquire; the lease holds code either way.
func leaseSupervisorNote(alias string, r leaseSupervisorResult, err error) string {
	if err != nil {
		return fmt.Sprintf("zcp could not make sure the dev-server supervisor runs in the container (%s); zerops_dev_server starts it on its next call", sshFailureText(err))
	}
	switch r.outcome {
	case leaseSupervisorRunning, leaseSupervisorStarted:
		if r.reloadErr != nil {
			return fmt.Sprintf("the dev-server supervisor did not take the checked-out %s (%v); zerops_dev_server action=status hostname=%q names what is wrong with it", devsup.DeclarationPath, r.reloadErr, alias)
		}
		return ""
	case leaseSupervisorAbsent:
		return leaseNoDevsupSentence
	case leaseSupervisorUnresponsive:
		return "the dev-server supervisor (zcp-devsup) runs in the container but did not answer in time — it may be out of memory or CPU; zerops_dev_server reads it again"
	case leaseSupervisorFailed:
		return "zcp started the dev-server supervisor (zcp-devsup) in the container but it did not answer; zerops_dev_server starts it again on its next call" + supervisorOutputClause(r.log)
	}
	return ""
}

// leaseNoDevsupSentence says what a container without zcp-devsup means for
// its lease. Zerops mounts the file when it creates a container.
const leaseNoDevsupSentence = "this container was created before Zerops provided zcp-devsup in it, so the lease serves no dev servers and no preview"

// leaseNoDevsupRemedy takes the pool's name.
const leaseNoDevsupRemedy = "Deploy the pool, release this lease, roll the pool out (zerops_lease action=rollout pool=%q), then acquire the branch again: a new container has zcp-devsup."

// leaseNoSupervisorDetail is a read of a lease whose supervisor does not
// answer, for a caller that starts nothing (verify): a lease's supervisor is
// zcp's to start, never a matter of the pool's run.start.
func leaseNoSupervisorDetail(alias string, installed bool) string {
	if !installed {
		return leaseNoDevsupSentence
	}
	return fmt.Sprintf("no zcp-devsup answers on %s (nothing started it since the container last started); zerops_dev_server action=status hostname=%q starts it", alias, alias)
}

// supervisorOutputClause quotes a failed supervisor's own output, "" when it
// wrote none.
func supervisorOutputClause(log string) string {
	if log = strings.TrimSpace(log); log == "" {
		return ""
	}
	return ". Its output: " + boundedTail(log)
}

// sshFailureText is err with the remote output an *SSHExecError keeps apart
// (its Error() drops it), bounded.
func sshFailureText(err error) string {
	msg := err.Error()
	var sshErr *platform.SSHExecError
	if errors.As(err, &sshErr) {
		if out := strings.TrimSpace(sshErr.Output); out != "" {
			msg += ": " + boundedText(out)
		}
	}
	return msg
}

// noteTextLimit is how much of an output a note carries.
const noteTextLimit = 600

// boundedText trims s to what a note carries, keeping its start.
func boundedText(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > noteTextLimit {
		return s[:noteTextLimit] + "…"
	}
	return s
}

// boundedTail trims an output to what a note carries, keeping its end (where
// a failure says why).
func boundedTail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > noteTextLimit {
		return "…" + s[len(s)-noteTextLimit:]
	}
	return s
}

// recoverLeaseSupervisor starts the supervisor of a lease whose container has
// zcp-devsup installed but runs none — a reused container restarted since its
// acquire, or a supervisor that died — once, and reads the dev servers again.
// Any other read stands. why says, for a supervisor that still does not
// answer, what zcp tried and what it saw.
func recoverLeaseSupervisor(ctx context.Context, ssh SSHDeployer, alias, root string, ds *DevServers, readErr error) (*DevServers, string, error) {
	var noSup *NoSupervisorError
	if !errors.As(readErr, &noSup) || !noSup.Installed {
		return ds, "", readErr
	}
	r, err := ensureLeaseSupervisor(ctx, ssh, alias)
	switch {
	case err != nil:
		return ds, "zcp could not start it: " + sshFailureText(err), readErr
	case r.outcome == leaseSupervisorAbsent:
		return ds, "", &NoSupervisorError{Hostname: alias}
	case r.outcome == leaseSupervisorFailed:
		return ds, "zcp started zcp-devsup there but it did not answer" + supervisorOutputClause(r.log), readErr
	}
	// Started, or one answers or holds the socket now: read it as it is.
	ds, err = ReadDevServers(ctx, ssh, alias, root)
	return ds, "", err
}
