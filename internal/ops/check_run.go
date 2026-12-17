package ops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// CheckSource is the source a check runs in: the build's head joined with the
// main it took (Main "" when the build names none).
type CheckSource struct {
	Head, Main string
}

// CheckRun is what one run of a declared check answered.
type CheckRun struct {
	Passed   bool
	TimedOut bool
	// Output is the end of the command's output (stdout and stderr), at most
	// CheckOutputMax bytes.
	Output string
	// Reason is a failure as the card shows it: the output's last line, or
	// "timed out after N s", at most checkReasonMax characters; "" on a pass.
	Reason string
}

// CheckOutputMax bounds the output a check run keeps.
const CheckOutputMax = 64 << 10

const checkReasonMax = 300

// ErrNoCheckContainer is a pool with no free container for a check now.
var ErrNoCheckContainer = errors.New("the pool has no free container")

// checkExitMarker opens the line a check run answers its command's exit on.
const checkExitMarker = "@@zcp-check exit "

// checkTimeoutExit is timeout(1)'s exit for a command it stopped, and the
// one after its kill.
const (
	checkTimeoutExit = 124
	checkKilledExit  = 137
	checkKillGrace   = 10
	// checkNotExecutableExit and checkNotFoundExit are a shell's exit for a
	// program it found but cannot run, and for one it cannot find.
	checkNotExecutableExit = 126
	checkNotFoundExit      = 127
)

// RunPoolCheck runs check in a container of pool's own: it takes a free one
// from the orchestrator (never a lease's, and recorded nowhere: no lease
// list, alias or HQ tell sees it), puts a checkout of the pool's repository
// at source into LeaseWorkDir, runs the command there in check.Cwd within its
// timeout, and gives the container back reset whatever happened. An error is
// a run that did not happen — no free container (ErrNoCheckContainer), an
// orchestrator or checkout failure; a command that failed or timed out is a
// CheckRun.
func RunPoolCheck(ctx context.Context, d LeaseDeps, pool string, source CheckSource, check Check) (CheckRun, error) {
	if d.SSH == nil {
		return CheckRun{}, errors.New("this zcp runs no command in a pool's container")
	}
	repo, err := resolveLeaseRepo(d, pool, "")
	if err != nil {
		return CheckRun{}, err
	}
	rp, err := resolvePool(ctx, d, pool)
	if err != nil {
		return CheckRun{}, err
	}
	acqCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), LeaseCallTimeout)
	if err := d.holdPoolMemoryToAcquire(acqCtx, rp); err != nil {
		cancel()
		return CheckRun{}, err
	}
	got, _, err := acquireThroughPreparing(acqCtx, d, rp)
	cancel()
	var se *platform.SwarmError
	if errors.As(err, &se) && (se.Reason == platform.SwarmReasonAllReserved || se.Reason == platform.SwarmReasonContainersPreparing) {
		return CheckRun{}, fmt.Errorf("%s: %w", pool, ErrNoCheckContainer)
	}
	if err != nil {
		return CheckRun{}, fmt.Errorf("take a container of %s: %w", pool, err)
	}
	defer func() {
		relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), LeaseCallTimeout)
		defer cancel()
		_, _ = rp.api.Release(relCtx, got.Container.ID, got.Lease.Secret(), true)
	}()
	host := got.Container.Hostname
	hqURL := d.hqAddress()
	tokenScope, _ := leaseTokenScope(d, pool, repo)
	if _, err := d.gitSSH(IsHQRemote(repo, hqURL)).ExecSSH(ctx, host, checkCheckoutCommand(repo, source, hqURL, tokenScope)); err != nil {
		return CheckRun{}, fmt.Errorf("check out %s in a container of %s: %w", source.Head, pool, err)
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(check.TimeoutSeconds+checkKillGrace+60)*time.Second)
	defer cancel()
	out, err := d.SSH.ExecSSH(runCtx, host, checkRunCommand(check))
	if err != nil {
		return CheckRun{}, fmt.Errorf("run check %q in a container of %s: %w", check.Name, pool, err)
	}
	return readCheckRun(string(out), check.TimeoutSeconds), nil
}

// checkCheckoutCommand puts LeaseWorkDir on source: head, with main merged
// onto it when the build names one, fetched as a lease's checkout fetches
// (leaseFetchStep) and with no helper or identity left behind.
func checkCheckoutCommand(repo string, source CheckSource, hqURL, tokenScope string) string {
	q := shellQuote
	fetch := leaseFetchStep(repo, hqURL, tokenScope)
	have := func(commit string) string {
		return "{ git cat-file -e " + q(commit+"^{commit}") + " 2>/dev/null || " + fetch + " " + q(commit) + "; }"
	}
	lockWarm, settleWarm := leaseWarmCheckoutSteps(repo)
	steps := []string{
		"mkdir -p " + q(LeaseWorkDir), "cd " + q(LeaseWorkDir), lockWarm, settleWarm,
		"{ [ -d .git ] || git init -q; }",
		"{ git remote add origin " + q(repo) + " 2>/dev/null || git remote set-url origin " + q(repo) + "; }",
		fetch, have(source.Head),
		"git checkout -q -f --detach " + q(source.Head),
		"git clean -fdq",
	}
	if topology.IsCommitID(source.Main) && source.Main != source.Head {
		steps = append(steps, have(source.Main),
			"git -c user.name=zcp -c user.email=zcp@check.invalid merge -q --no-edit "+q(source.Main))
	}
	return strings.Join(steps, " && ")
}

// checkRunCommand runs check's command in its cwd within its timeout,
// answering its exit on a checkExitMarker line and then the end of its
// output. Its shell first moves into a scope of its own, out of the
// platform agent's 300 tasks, which a bundler's or linter's worker threads
// pass (EAGAIN: a tool that starts its own ~50 threads per process, whatever
// the cores, run by several stages at once).
func checkRunCommand(check Check) string {
	q := shellQuote
	out := "/tmp/zcp-check.out"
	return ownScopeStep(ownScopeCheck) + "{ cd " + q(LeaseWorkDir+"/"+check.Cwd) + " && timeout -k " + strconv.Itoa(checkKillGrace) + " " + strconv.Itoa(check.TimeoutSeconds) +
		" sh -c " + q(check.Command) + "; } > " + out + " 2>&1 < /dev/null; " +
		"printf '" + checkExitMarker + "%s\n' \"$?\"; tail -c " + strconv.Itoa(CheckOutputMax) + " " + out
}

// readCheckRun reads a check run's answer (checkRunCommand).
func readCheckRun(answer string, timeoutSeconds int) CheckRun {
	head, output, _ := strings.Cut(answer, "\n")
	status, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(head, checkExitMarker)))
	if !strings.HasPrefix(head, checkExitMarker) || err != nil {
		return CheckRun{Output: answer, Reason: "the check's container gave no exit status"}
	}
	run := CheckRun{Passed: status == 0, Output: output}
	switch {
	case run.Passed:
	case status == checkTimeoutExit || status == checkKilledExit:
		run.TimedOut = true
		run.Reason = fmt.Sprintf("timed out after %d s", timeoutSeconds)
	default:
		run.Reason = CheckReason(output, status)
	}
	return run
}

// CheckReason is a failed check's reason: the last line of its output, at
// most checkReasonMax characters, or its exit status when it printed nothing.
func CheckReason(output string, status int) string {
	lines := strings.Split(strings.TrimRight(output, "\n\r \t"), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	if line, ok := environmentLine(lines, status); ok {
		return clipReason(checkEnvironmentPrefix + cmp.Or(line, last, fmt.Sprintf("exited with status %d", status)))
	}
	if last == "" {
		return fmt.Sprintf("exited with status %d", status)
	}
	return clipReason(last)
}

// checkEnvironmentPrefix starts the reason of a check its container could
// not run, so the repair goes to the pool's image, not the code.
const checkEnvironmentPrefix = "the pool's container cannot run this check (give its image what the check needs): "

// environmentMarkers are output a check's environment, not its code, fails
// with: a missing program or module, or a thread or process the kernel
// refused.
var environmentMarkers = []string{
	"command not found", ": not found",
	"Cannot find module", "ERR_MODULE_NOT_FOUND", "ModuleNotFoundError", "cannot open shared object file",
	"can't spawn worker thread", "Resource temporarily unavailable", "EAGAIN", "fork: retry", "Cannot allocate memory",
}

// environmentLine reports whether a check failed for its environment: the
// shell's exit for a program it cannot find or run (127, 126), or a line of
// its output carrying an environmentMarkers entry, the last such line.
func environmentLine(lines []string, status int) (string, bool) {
	for i := len(lines) - 1; i >= 0; i-- {
		for _, marker := range environmentMarkers {
			if strings.Contains(lines[i], marker) {
				return strings.TrimSpace(lines[i]), true
			}
		}
	}
	return "", status == checkNotFoundExit || status == checkNotExecutableExit
}

// clipReason cuts a reason to checkReasonMax characters.
func clipReason(reason string) string {
	if utf8.RuneCountInString(reason) > checkReasonMax {
		return string([]rune(reason)[:checkReasonMax-1]) + "…"
	}
	return reason
}
