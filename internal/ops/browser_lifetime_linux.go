//go:build linux

package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/syslog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// browserLockPath serialises every call in the container. It stays
	// outside the service's directories, which every stop removes: a lock
	// file removed while held would let the next call lock a new one.
	browserLockPath = "/tmp/zcp-browser.lock"
	// browserReleaseTimeout bounds the end-of-call tab cleanup and a stop.
	browserReleaseTimeout = 15 * time.Second
	// browserPresencePath is the running browser's presence of the kept
	// sign-in (browserPresence); it dies with the service.
	browserPresencePath = browserRuntimeDir + "/zcp-signin.json"
	// browserKeptPagePath names the page a call kept (keptBrowserPage); it
	// dies with the service.
	browserKeptPagePath = browserRuntimeDir + "/zcp-page.json"
	// browserCallPath names the call that holds the browser
	// (publishBrowserCall); beside the stream's port, it dies with the
	// service.
	browserCallPath = browserRuntimeDir + "/default.call"
)

// browserHost is how this process reaches the warm browser (browser_warm.go).
type browserHost struct {
	home   string
	binary string
	env    []string
}

func newBrowserHost(ctx context.Context) (browserHost, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return browserHost{}, fmt.Errorf("browser home: %w", err)
	}
	binary, err := exec.LookPath("agent-browser")
	if err != nil {
		return browserHost{}, fmt.Errorf("browser binary: %w", err)
	}
	// Unread, it ends the call: other flags than the browser runs with would
	// relaunch Chrome under it.
	version, err := exec.CommandContext(ctx, binary, "--version").Output()
	if err != nil {
		return browserHost{}, fmt.Errorf("browser version: %w", err)
	}
	return browserHost{home: home, binary: binary, env: browserEnv(home, os.Getenv("PATH"), string(version))}, nil
}

// step runs one agent-browser command against the warm browser's socket.
// Ending ctx ends only this client; the service bounds what the daemon was
// doing, and a cut call recycles the service.
func (h browserHost) step(ctx context.Context, args []string) (string, string, error) {
	cmd := exec.CommandContext(ctx, h.binary, append([]string{"--json"}, args...)...) //nolint:gosec // G204: agent-browser from PATH, args are the walk's own steps
	cmd.Env = h.env
	// One byte past the cap tells runBrowserSteps the answer was cut.
	out := &capBuffer{cap: browserOutputCap + 1}
	errBuf := &capBuffer{cap: browserOutputCap}
	cmd.Stdout, cmd.Stderr = out, errBuf
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	return out.String(), errBuf.String(), err
}

func (execBrowserRunner) Acquire(ctx context.Context, ask BrowserAsk) (BrowserTurn, error) {
	unlock, queue, err := waitBrowserLock(ctx, ask.Queue, browserLockPath, browserCallPath)
	if err != nil {
		return BrowserTurn{Queue: queue}, err
	}
	isolation, budget := ask.Isolation, ask.Limit
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	// The call's turn starts here; a call that died in its own leaves its
	// file behind, which names nobody now.
	since := time.Now()
	withdrawBrowserCall(browserCallPath)
	// A page that is gone is refused before anything starts or stops.
	var resumed keptBrowserPage
	if ask.Page != "" {
		if resumed, err = keptPageAsked(browserKeptPagePath, ask.Page, ask.URL); err != nil {
			unlock()
			return BrowserTurn{Queue: queue}, err
		}
	}
	h, err := newBrowserHost(ctx)
	if err != nil {
		unlock()
		return BrowserTurn{Queue: queue}, err
	}
	// stateDir is where the call's browser keeps the sign-in, "" when the
	// call keeps none (docs/spec-mate.md §2.6c).
	stateDir := ""
	if browserKeepsSignIn(isolation, h.home) {
		stateDir = browserStateDir(h.home)
	}
	warm, state, err := readWarmBrowser(ctx)
	if err != nil {
		unlock()
		return BrowserTurn{Queue: queue}, err
	}
	reused := warm.reusable(isolation, budget)
	// A browser busy since the last call is waited out a few seconds: closing
	// a heavy page settles, a page of its own does not.
	settled := false
	if !reused && warm.reusableButBusy(isolation, budget) {
		settled = settleWhileIdle(ctx, browserServiceCPU, browserSettleWindow, browserSettleBound)
		reused = settled
	}
	// A call that keeps the sign-in reuses only a browser holding it in the
	// Chrome it was restored into; any other gets a fresh browser and a
	// restore.
	signInHeld := true
	if reused && stateDir != "" && !keptSignInLetsReuse(ctx, h.step, browserPresencePath) {
		reused, signInHeld = false, false
	}
	why := ""
	if !reused {
		why = browserFreshReason(warm, isolation, budget, settled, signInHeld)
	}
	if ask.Page != "" && !reused {
		unlock()
		return BrowserTurn{Queue: queue, Why: why}, keptPageGone()
	}
	fresh := false
	note := ""
	// ownTab is the call's own tab, the one its setup opened: the hand-back's
	// save reads its page's origin. ownTarget is its CDP target.
	ownTab, ownTarget := "", ""
	keptTab, saveNote := "", ""
	handBack := func(rctx context.Context) error {
		var err error
		saveNote, err = handBackBrowser(rctx, h.step, stateDir, browserPresencePath, ownTab, keptTab, func(mctx context.Context) error {
			w, _, err := readWarmBrowser(mctx)
			if err != nil {
				return err
			}
			return writeBrowserMarker(browserIdleMarker(w.CPU))
		})
		return err
	}
	// pageGone: only the page is gone, the browser answers.
	pageGone := false
	setup := func() (err error) {
		if ask.Page != "" {
			ownTab, ownTarget = resumed.TabID, resumed.TargetID
			there, err := h.resume(ctx, resumed)
			if err == nil && !there {
				pageGone, err = true, keptPageGone()
			}
			return err
		}
		ownTab, ownTarget, err = h.setup(ctx, isolation)
		return err
	}
	ready := func(running bool) error {
		fresh = true
		if running {
			if err := stopBrowser(ctx); err != nil {
				return err
			}
		}
		if err := h.start(ctx, stateDir); err != nil {
			return err
		}
		if stateDir != "" {
			var err error
			if note, err = restoreBrowserSignIn(ctx, h.step, stateDir, browserPresencePath, time.Now()); err != nil {
				return err
			}
		}
		return setup()
	}
	if reused {
		err = setup()
		if err != nil && ask.Page == "" {
			// The warm browser did not answer; one fresh start is the retry.
			why = "the warm browser did not answer its setup"
			err = ready(true)
		}
	} else {
		err = ready(state != "inactive")
	}
	if err != nil {
		err = errors.Join(err, releaseBrowser(ctx, pageGone, browserReleaseTimeout, handBack, stopBrowser))
		unlock()
		return BrowserTurn{Queue: queue, Why: why}, err
	}
	// Published only now the call has its tab; withdrawn once its tabs
	// closed or the browser stopped, before the next call can take the lock.
	withdraw, err := publishBrowserCall(browserCallPath, browserCallOf(ctx), ownTarget, since)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zerops_browser: %v\n", err)
	}
	keepPage := func() (string, error) {
		kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), browserReleaseTimeout)
		defer cancel()
		name, err := keepCallPage(kctx, h.step, browserKeptPagePath, keptBrowserPage{Name: ask.Page, URL: ask.URL, TabID: ownTab, TargetID: ownTarget})
		if err == nil {
			keptTab = ownTab
		}
		return name, err
	}
	release := func(reuse bool) (string, error) {
		defer unlock()
		defer withdraw()
		err := releaseBrowser(ctx, reuse, browserReleaseTimeout, handBack, stopBrowser)
		return saveNote, err
	}
	return BrowserTurn{Release: release, KeepPage: keepPage, Fresh: fresh, Why: why, Note: note, Queue: queue}, nil
}

// begin marks the browser busy (a caller that dies mid-call leaves it so,
// and the next call recycles) and links the Mate's stream endpoint.
func (h browserHost) begin() error {
	if err := writeBrowserMarker(browserMarkerBusy); err != nil {
		return err
	}
	return linkBrowserStream(h.home)
}

// resume begins a call in the page an earlier one kept.
func (h browserHost) resume(ctx context.Context, kept keptBrowserPage) (bool, error) {
	if err := h.begin(); err != nil {
		return false, err
	}
	return resumeKeptPage(ctx, h.step, browserKeptPagePath, browserPresencePath, kept)
}

// setup begins a call, closes the page an earlier one kept, and opens the
// call's tab, which it answers with its CDP target.
func (h browserHost) setup(ctx context.Context, isolation string) (string, string, error) {
	if err := h.begin(); err != nil {
		return "", "", err
	}
	if err := dropKeptPage(ctx, h.step, browserKeptPagePath); err != nil {
		return "", "", err
	}
	return readyCallTab(ctx, isolation, h.step)
}

// start launches the warm browser's service, the kept sign-in's folder in
// stateDir readied first ("" when the call keeps none).
func (h browserHost) start(ctx context.Context, stateDir string) error {
	if err := os.MkdirAll(browserTmpDir, 0o700); err != nil {
		return fmt.Errorf("browser profile directory: %w", err)
	}
	if stateDir != "" {
		if err := readyBrowserState(stateDir, time.Now()); err != nil {
			return err
		}
	}
	memory, _ := containerMemoryMax()
	args := browserUnitArgs(h.binary, h.env, os.Getuid(), runtime.GOMAXPROCS(0), memory)
	if out, err := exec.CommandContext(ctx, "sudo", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("start the browser: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// stopBrowser stops the warm browser's service: systemd kills its whole
// cgroup and removes its runtime and profile directories. It returns once
// systemd has unloaded the service: stop answers while killed Chrome
// processes are still exiting, and until its cgroup is empty the service
// stays loaded and a new start of it is refused.
func stopBrowser(ctx context.Context) error {
	out, err := exec.CommandContext(ctx, "sudo", "-n", "systemctl", "stop", browserUnit).CombinedOutput()
	if err != nil {
		if _, state, showErr := readWarmBrowser(ctx); showErr != nil || state != "inactive" {
			return fmt.Errorf("stop the browser: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	for {
		load, err := exec.CommandContext(ctx, "systemctl", "show", browserUnit, "--property=LoadState", "--value").Output()
		if err == nil && strings.TrimSpace(string(load)) == "not-found" {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the stopped browser is still loaded: %w", ctx.Err())
		case <-time.After(browserLockPoll):
		}
	}
}

// readWarmBrowser reads the service's state and the last call's marker.
func readWarmBrowser(ctx context.Context) (warmBrowser, string, error) {
	out, err := exec.CommandContext(ctx, "systemctl", "show", browserUnit,
		"--property=ActiveState", "--property=ActiveEnterTimestampMonotonic", "--property=CPUUsageNSec").Output()
	if err != nil {
		return warmBrowser{}, "", fmt.Errorf("inspect the browser: %w", err)
	}
	var state string
	var enteredUsec int64
	cpu := time.Duration(-1)
	for line := range strings.SplitSeq(string(out), "\n") {
		if v, ok := strings.CutPrefix(line, "CPUUsageNSec="); ok {
			if nsec, err := strconv.ParseInt(v, 10, 64); err == nil {
				cpu = time.Duration(nsec)
			}
		}
		if v, ok := strings.CutPrefix(line, "ActiveState="); ok {
			state = v
		}
		if v, ok := strings.CutPrefix(line, "ActiveEnterTimestampMonotonic="); ok {
			enteredUsec, _ = strconv.ParseInt(v, 10, 64)
		}
	}
	w := warmBrowser{Active: state == "active", CPU: cpu, IdleCPU: -1}
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &now); err == nil && enteredUsec > 0 {
		w.Age = time.Duration(now.Nano()) - time.Duration(enteredUsec)*time.Microsecond
	}
	if data, err := os.ReadFile(browserMarkerPath); err == nil {
		var endCPU time.Duration
		w.Marker, endCPU = parseBrowserMarker(string(data))
		if info, err := os.Stat(browserMarkerPath); err == nil {
			w.IdleFor = time.Since(info.ModTime())
		}
		if endCPU >= 0 && cpu >= endCPU {
			w.IdleCPU = cpu - endCPU
		}
	}
	return w, state, nil
}

// browserServiceCPU is the warm browser's service CPU time so far.
func browserServiceCPU(ctx context.Context) (time.Duration, error) {
	w, _, err := readWarmBrowser(ctx)
	return w.CPU, err
}

// writeBrowserCallLog writes a call's line to the container's system log as
// zcp-browser, where it can be read from outside the agent's session.
func writeBrowserCallLog(line string) {
	if w, err := syslog.New(syslog.LOG_INFO|syslog.LOG_USER, "zcp-browser"); err == nil {
		_ = w.Info(line)
		_ = w.Close()
	}
}

func writeBrowserMarker(value string) error {
	if err := os.WriteFile(browserMarkerPath, []byte(value+"\n"), 0o600); err != nil {
		return fmt.Errorf("browser marker: %w", err)
	}
	return nil
}

// linkBrowserStream keeps the Mate's Browser panel endpoint pointing into
// the warm browser's runtime directory; it dangles, reading as no stream,
// while no browser runs. A file a raw session put there is left alone.
func linkBrowserStream(home string) error {
	stream := filepath.Join(home, ".agent-browser", "default.stream")
	target := filepath.Join(browserRuntimeDir, "default.stream")
	if current, err := os.Readlink(stream); err == nil && current == target {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(stream), 0o700); err != nil {
		return fmt.Errorf("browser stream directory: %w", err)
	}
	if err := os.Symlink(target, stream); err != nil && !os.IsExist(err) {
		return fmt.Errorf("browser stream link: %w", err)
	}
	return nil
}

func (execBrowserRunner) Run(ctx context.Context, stdin string, timeout time.Duration, caller []bool) (string, string, bool, error) {
	var steps [][]string
	if err := json.Unmarshal([]byte(stdin), &steps); err != nil {
		return "", "", false, fmt.Errorf("browser batch: %w", err)
	}
	h, err := newBrowserHost(ctx)
	if err != nil {
		return "", "", false, err
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stdout, stderr, truncated, walkErr := runCallSteps(rctx, steps, h.step, caller)
	// Inside the call's lock: the origins its open steps ended on are now
	// ones a save reads.
	if err := recordBrowserOpened(browserPresencePath, stdout); err != nil {
		logBrowserSignIn(err)
	}
	return stdout, stderr, truncated, walkErr
}

// readyCallTab runs a call's setup steps (browserSetupSteps) and answers the
// call's own tab, the one its last step opened, and its CDP target, "" when
// the answer names none (agent-browser 0.39.1's window new).
func readyCallTab(ctx context.Context, isolation string, run browserStepExec) (string, string, error) {
	steps := browserSetupSteps(isolation)
	if err := walkBrowser(ctx, steps[:len(steps)-1], run); err != nil {
		return "", "", err
	}
	opened := steps[len(steps)-1]
	out, _, err := run(ctx, opened)
	var answer struct {
		Success bool `json:"success"`
		Data    struct {
			TabID    string `json:"tabId"`
			TargetID string `json:"targetId"`
		} `json:"data"`
		Error *string `json:"error"`
	}
	if jsonErr := json.Unmarshal([]byte(strings.TrimSpace(out)), &answer); jsonErr != nil || !answer.Success || answer.Data.TabID == "" {
		reason := "no tab id in its answer"
		if answer.Error != nil {
			reason = *answer.Error
		}
		return "", "", fmt.Errorf("browser step %q: %s: %w", strings.Join(opened, " "), reason, errors.Join(err, jsonErr))
	}
	return answer.Data.TabID, answer.Data.TargetID, nil
}
