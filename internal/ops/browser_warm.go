package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

// The warm browser: one transient systemd service holds agent-browser's
// daemon and its Chrome between calls. systemd bounds its tasks, CPU and age
// and kills its whole cgroup on stop; the daemon exits by itself when idle.
// Its socket lives in the service's RuntimeDirectory, so once the service is
// gone no client can respawn a daemon outside it.
const (
	browserUnit       = "zcp-browser.service"
	browserRuntimeDir = "/run/zcp-browser"
	// browserTmpDir holds Chrome's profile; the service removes it on stop.
	browserTmpDir = "/tmp/zcp-browser"
	// browserMarkerPath says whether a call is in the browser ("busy") or
	// the last one ended cleanly ("idle", with the service's CPU time then);
	// its mtime is the last call's end.
	// It lives in the RuntimeDirectory, so it dies with the service.
	browserMarkerPath = browserRuntimeDir + "/zcp-call"
	browserMarkerIdle = "idle"
	browserMarkerBusy = "busy"

	// browserIdleTimeout is agent-browser's own idle exit for the daemon.
	browserIdleTimeout = 20 * time.Minute
	// browserMaxAge is the service's RuntimeMaxSec.
	browserMaxAge = time.Hour
	// browserBoundMargin keeps a call from starting on a browser about to
	// hit its idle exit.
	browserBoundMargin = 30 * time.Second
	browserTasksMax    = 1000
	// browserCPUPercentPerCPU caps the browser at 75% of the container's
	// CPUs, so a runaway page always leaves the agent some.
	browserCPUPercentPerCPU = 75
	// browserMemoryPercent caps the browser at 75% of the container's memory
	// at its start, so a page that grows without end is killed with it.
	browserMemoryPercent = 75
)

// browserEnv is the whole environment of the warm browser's service and of
// every step sent to it. agent-browser restarts a daemon whose settings
// differ from the client's, so both sides get exactly this, never an
// inherited AGENT_BROWSER_* variable. It names no agent-browser session, so
// agent-browser itself never restores or saves a sign-in: zcp does
// (browser_signin.go).
func browserEnv(home, path, version string) []string {
	return []string{
		"HOME=" + home,
		"PATH=" + path,
		"TMPDIR=" + browserTmpDir,
		"AGENT_BROWSER_SOCKET_DIR=" + browserRuntimeDir,
		"AGENT_BROWSER_SESSION=default",
		"AGENT_BROWSER_IDLE_TIMEOUT_MS=" + strconv.FormatInt(browserIdleTimeout.Milliseconds(), 10),
		// No page sits in Chrome's back/forward cache, a renderer apiece: a
		// call's tabs close when it ends, so the cache only ever held the
		// kept sign-in's stub pages, for minutes, in the idle browser. The
		// same args on every command keep agent-browser's launch hash, so
		// it never relaunches Chrome for them.
		"AGENT_BROWSER_ARGS=" + browserChromeArgs(version),
		// Mesa, which Chrome draws 3D content with, renders on the CPU and
		// into memory: a container has no graphics card and no display.
		"LIBGL_ALWAYS_SOFTWARE=1",
		"EGL_PLATFORM=surfaceless",
	}
}

// browserWholeArgs is the first agent-browser that hands Chrome a flag with
// commas in it whole; an earlier one splits it and Chrome opens the parts as
// pages.
const browserWholeArgs = "v0.39.2"

// browserDrawArgs make Chrome draw 3D content with the image's Mesa, about
// twice as fast as Chrome's own SwiftShader. The last three keep the rest of a
// page off it, where Mesa is slower; without Mesa Chrome takes SwiftShader.
const browserDrawArgs = "--use-gl=angle,--use-angle=gl-egl,--ignore-gpu-blocklist," +
	"--disable-gpu-compositing,--disable-gpu-rasterization,--disable-accelerated-2d-canvas," +
	browserTextureLimit

// browserTextureLimit offers a page the largest texture SwiftShader offered.
// Mesa offers 16384, and a page that sizes its shadows by the offer then ran
// Chrome out of the memory of a 2 GB container.
const browserTextureLimit = "--enable-angle-features=limitWebglMaxTextureSizeTo8192"

// browserChromeArgs are the Chrome flags the warm browser runs with, for what
// agent-browser --version answered. A container has no mouse, so Chrome would
// tell a page that nothing can hover, as a phone does.
func browserChromeArgs(version string) string {
	args := "--disable-back-forward-cache," + browserDrawArgs + ",--blink-settings=primaryHoverType=2"
	number := version[strings.LastIndexByte(strings.TrimSpace(version), ' ')+1:]
	if semver.Compare("v"+strings.TrimSpace(number), browserWholeArgs) < 0 {
		return args
	}
	return args + ",availableHoverTypes=2,primaryPointerType=4,availablePointerTypes=4"
}

// browserUnitArgs are the sudo arguments that start the warm browser: the
// daemon forks out of `agent-browser open about:blank` and its pid file
// makes it the service's main process. containerMemory is the container's
// memory ceiling in bytes, 0 when unknown. OOMScoreAdjust makes Chrome, not
// the agent, the first to go when the whole container runs out.
func browserUnitArgs(binary string, env []string, uid, cpus int, containerMemory int64) []string {
	args := make([]string, 0, 20+len(env))
	args = append(args,
		"-n", "systemd-run", "--quiet", "--collect",
		"--unit="+browserUnit,
		"--uid="+strconv.Itoa(uid),
		"--service-type=forking",
		"--property=PIDFile="+browserRuntimeDir+"/default.pid",
		"--property=RuntimeDirectory=zcp-browser",
		"--property=KillMode=control-group",
		"--property=KillSignal=SIGKILL",
		"--property=TasksMax="+strconv.Itoa(browserTasksMax),
		"--property=CPUQuota="+strconv.Itoa(browserCPUPercentPerCPU*max(cpus, 1))+"%",
		"--property=RuntimeMaxSec="+strconv.Itoa(int(browserMaxAge.Seconds())),
		"--property=ExecStopPost=/usr/bin/rm -rf "+browserTmpDir,
		"--property=OOMScoreAdjust=1000",
		// Every file it writes, the kept sign-in's cookies among them, is
		// its user's alone.
		"--property=UMask=0077",
	)
	if containerMemory > 0 {
		args = append(args, "--property=MemoryMax="+strconv.FormatInt(containerMemory*browserMemoryPercent/100, 10))
	}
	for _, kv := range env {
		args = append(args, "--setenv="+kv)
	}
	return append(args, binary, browserCmdOpen, "about:blank")
}

// warmBrowser is what a call knows about the browser before it starts.
type warmBrowser struct {
	Active  bool
	Age     time.Duration
	Marker  string
	IdleFor time.Duration
	// CPU is the service's CPU time so far, -1 when unknown; IdleCPU is the
	// part of it used since the last call ended, -1 when unknown.
	CPU     time.Duration
	IdleCPU time.Duration
}

// reusable reports whether a call at the given isolation and budget may run
// on the warm browser: it did not ask for a new browser, the browser is
// running, the last call in it ended cleanly, and neither its idle exit nor
// its max age can cut the call.
func (w warmBrowser) reusable(isolation string, budget time.Duration) bool {
	return isolation != BrowserIsolationNewBrowser &&
		w.Active && w.Marker == browserMarkerIdle &&
		w.IdleFor < browserIdleTimeout-browserBoundMargin &&
		w.Age+budget < browserMaxAge && w.quietWhileIdle()
}

// quietWhileIdle reports whether the browser used at most a tenth of a CPU
// while no call was in it. One that used more may still run a page: a popup
// agent-browser never tracked, or a hung renderer Chrome kept after its tab
// closed — or it was only closing a heavy page, which settleWhileIdle tells
// apart. A gap under a second is too short to judge.
func (w warmBrowser) quietWhileIdle() bool {
	return w.IdleCPU < 0 || w.IdleFor < time.Second || w.IdleCPU <= w.IdleFor/10
}

// reusableButBusy reports whether the warm browser would be reusable but for
// the CPU it used since the last call ended.
func (w warmBrowser) reusableButBusy(isolation string, budget time.Duration) bool {
	busy := w
	busy.IdleCPU = -1
	return busy.reusable(isolation, budget) && !w.quietWhileIdle()
}

// Closing a heavy page — a WebGL game, a large app — keeps Chrome busy for
// seconds after a call's tabs close (4.7 s of CPU in the 6 s after a three.js
// example on a Mate, then nothing), so a call that follows within that time
// would see a browser that used more than a tenth of a CPU and recycle it,
// paying a launch and a restore. settleWhileIdle watches the service's CPU in
// windows of browserSettleWindow, up to browserSettleBound: a browser whose
// use in one window falls to a tenth of a CPU has settled and is kept; one
// still above it at the bound runs a page of its own and is recycled.
const (
	browserSettleWindow = 250 * time.Millisecond
	browserSettleBound  = 4 * time.Second
)

// settleWhileIdle reports whether the browser's CPU use fell to a tenth of a
// CPU within bound, read through cpuOf in windows of window; false when a
// read fails or ctx ends.
func settleWhileIdle(ctx context.Context, cpuOf func(context.Context) (time.Duration, error), window, bound time.Duration) bool {
	before, err := cpuOf(ctx)
	if err != nil || before < 0 {
		return false
	}
	deadline := time.Now().Add(bound)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(window):
		}
		now, err := cpuOf(ctx)
		if err != nil || now < 0 {
			return false
		}
		if now-before <= window/10 {
			return true
		}
		before = now
	}
	return false
}

// browserFreshReason says why a call does not run on the warm browser; ""
// when it does. settled is settleWhileIdle's verdict for a browser that was
// reusable but busy, and signInHeld whether the warm browser holds the kept
// sign-in the call needs.
func browserFreshReason(w warmBrowser, isolation string, budget time.Duration, settled, signInHeld bool) string {
	switch {
	case isolation == BrowserIsolationNewBrowser:
		return "the call asked for a new browser"
	case !w.Active:
		return "no browser was running"
	case w.Marker != browserMarkerIdle:
		return fmt.Sprintf("the last call did not end cleanly (marker %q)", w.Marker)
	case w.IdleFor >= browserIdleTimeout-browserBoundMargin:
		return fmt.Sprintf("it idled %s, past its idle exit", w.IdleFor.Round(time.Second))
	case w.Age+budget >= browserMaxAge:
		return fmt.Sprintf("it is %s old, too old for the call's %s", w.Age.Round(time.Second), budget.Round(time.Second))
	case !w.quietWhileIdle() && !settled:
		return fmt.Sprintf("it used %s of CPU in %s idle and was still busy after %s", w.IdleCPU.Round(time.Millisecond), w.IdleFor.Round(100*time.Millisecond), browserSettleBound)
	case !signInHeld:
		return "it does not hold the kept sign-in"
	}
	return ""
}

// browserIdleMarker is the marker a clean call leaves: idle, with the
// service's CPU time when the call ended.
func browserIdleMarker(cpu time.Duration) string {
	return browserMarkerIdle + " " + strconv.FormatInt(cpu.Nanoseconds(), 10)
}

// parseBrowserMarker reads a marker back: its state and the CPU time it
// carries, -1 when it carries none.
func parseBrowserMarker(raw string) (string, time.Duration) {
	state, cpu, _ := strings.Cut(strings.TrimSpace(raw), " ")
	nsec, err := strconv.ParseInt(cpu, 10, 64)
	if err != nil {
		return state, -1
	}
	return state, time.Duration(nsec)
}

// browserClearSteps clear the logs earlier calls left.
var browserClearSteps = [][]string{
	{browserCmdConsole, "--clear"},
	{browserCmdErrors, "--clear"},
	{browserCmdNetwork, browserSubcmdRequests, "--clear"},
}

// browserSetupSteps ready the browser for one call: clear the logs earlier
// calls left (they are daemon-wide), then open the call's own tab — in the
// warm default context, or in a fresh browser context.
func browserSetupSteps(isolation string) [][]string {
	steps := slices.Clone(browserClearSteps)
	if isolation == BrowserIsolationFreshContext {
		return append(steps, []string{"window", "new"})
	}
	return append(steps, []string{"tab", "new"})
}

// browserCleanupSteps end a call from its `tab list` answer: switch to the
// base tab first (closing beside a hung active tab stalls), then close every
// other tab but keep, popups included.
func browserCleanupSteps(tabList, keep string) ([][]string, error) {
	var answer struct {
		Success bool `json:"success"`
		Data    struct {
			Tabs []struct {
				TabID string `json:"tabId"`
			} `json:"tabs"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(tabList), &answer); err != nil {
		return nil, fmt.Errorf("tab list: %w", err)
	}
	if !answer.Success || len(answer.Data.Tabs) == 0 {
		return nil, errors.New("tab list: no tabs")
	}
	steps := [][]string{{"tab", answer.Data.Tabs[0].TabID}}
	for _, tab := range answer.Data.Tabs[1:] {
		if tab.TabID == keep {
			continue
		}
		steps = append(steps, []string{"tab", "close", tab.TabID})
	}
	return steps, nil
}

// walkBrowser runs housekeeping steps and fails unless every one succeeded.
func walkBrowser(ctx context.Context, steps [][]string, run browserStepExec) error {
	stdout, stderr, _, err := runBrowserSteps(ctx, steps, run)
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr))
	}
	var results []BrowserStepResult
	if err := json.Unmarshal([]byte(stdout), &results); err != nil {
		return fmt.Errorf("browser steps: %w", err)
	}
	for _, r := range results {
		if !r.Success {
			reason := browserFailed
			if r.Error != nil {
				reason = *r.Error
			}
			return fmt.Errorf("browser step %q: %s", strings.Join(r.Command, " "), reason)
		}
	}
	return nil
}

// closeCallTabs closes every tab but the base one and keep, "" for none.
func closeCallTabs(ctx context.Context, run browserStepExec, keep string) error {
	list, _, err := run(ctx, []string{"tab", "list"})
	if err != nil {
		return fmt.Errorf("tab list: %w", err)
	}
	steps, err := browserCleanupSteps(list, keep)
	if err != nil {
		return err
	}
	return walkBrowser(ctx, steps, run)
}

// handBackBrowser readies the browser for the next call after a clean one:
// it saves the sign-in into stateDir when the browser keeps one ("" when it
// does not; presencePath is the browser's presence, browserPresence, and
// ownTab the call's own tab), closes the call's tabs but keptTab, the page it
// keeps ("" for none), and only then marks the
// browser idle, so a call that follows finds the save done. The save has its
// own bound; one that fails or runs out is logged and hands the browser back
// all the same: the last good save stands, and the browser is not restarted.
// note is what the call's result says when the save found Chrome relaunched
// empty during the call.
func handBackBrowser(ctx context.Context, run browserStepExec, stateDir, presencePath, ownTab, keptTab string, markIdle func(context.Context) error) (note string, err error) {
	if stateDir != "" {
		sctx, cancel := context.WithTimeout(ctx, browserSignInSaveTimeout)
		err := saveBrowserSignIn(sctx, run, stateDir, presencePath, ownTab, time.Now())
		cancel()
		if err != nil {
			logBrowserSignIn(err)
		}
		if errors.Is(err, errBrowserRelaunched) {
			note = browserSignInLostInTheCall
		}
	}
	if err := closeCallTabs(ctx, run, keptTab); err != nil {
		return note, err
	}
	return note, markIdle(ctx)
}

// browserFailed is what zcp says of a step or a release that gave no other reason.
const browserFailed = "failed"

type browserEndState string

const (
	browserWarm     browserEndState = "warm"
	browserStopped  browserEndState = "stopped"
	browserRecycled browserEndState = "recycled"
	browserUnknown  browserEndState = ""
)

// BrowserEnd records what the release confirmed. A failed hand-back can
// still end in a confirmed stop.
type BrowserEnd struct {
	state browserEndState
	note  string
	err   error
}

func (end BrowserEnd) handBack(kept bool) string {
	word := string(end.state)
	if end.state == browserUnknown {
		word = browserFailed
	}
	if end.err != nil {
		return word + " " + strconv.Quote(end.err.Error())
	}
	if kept {
		return "warm kept"
	}
	return word
}

// A hung tab can spend the whole cleanup bound. Give stop its own bound
// even when the caller cancelled the walk.
func releaseBrowser(ctx context.Context, clean bool, isolation string, bound time.Duration, handBack func(context.Context) (string, error), stop func(context.Context) error) BrowserEnd {
	ctx = context.WithoutCancel(ctx)
	var end BrowserEnd
	// agent-browser cannot dispose a fresh context separately from Chrome.
	cleanStop := clean && isolation == BrowserIsolationFreshContext
	if clean && !cleanStop {
		hctx, cancel := context.WithTimeout(ctx, bound)
		note, err := handBack(hctx)
		cancel()
		if err == nil {
			return BrowserEnd{state: browserWarm, note: note}
		}
		end.note, end.err = note, fmt.Errorf("hand the browser back: %w", err)
	}

	sctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	if err := stop(sctx); err != nil {
		end.err = errors.Join(end.err, err)
	} else if cleanStop {
		end.state = browserStopped
	} else {
		end.state = browserRecycled
	}
	return end
}
