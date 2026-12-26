package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/httpc"
)

// The walk of a browser call's steps on the warm browser (browser_warm.go): one
// step at a time, in the call's own tabs, with what the page's observer saw.

// browserStepExec runs one agent-browser command and returns its --json
// answer.
type browserStepExec func(ctx context.Context, args []string) (stdout, stderr string, err error)

// browserPaintWait waits for the page's first contentful paint: it returns
// at once on a page that has painted and gives up after 5 s on one that never
// does, while the walk goes on. Its timeout is reported in the step's result.
var browserPaintWait = []string{"wait", "--fn", browserPaintedScript, "--timeout", "5000"}

// browserWaitTimedOut is agent-browser's error for a wait whose --timeout ran
// out (agent-browser 0.39.1).
const browserWaitTimedOut = "Wait timed out"

// browserNoPaint is the result of a paint wait that saw no paint.
var browserNoPaint = json.RawMessage(`"no first paint within 5 s; the walk went on"`)

// runBrowserSteps walks steps one at a time and answers with the JSON
// []BrowserStepResult of the steps that got an answer. A step that answered
// success:false is kept in its place and the walk goes on, unless it names a
// CDP wedge, which ends the walk there — save an eval that ran into the CDP
// timeout on a page that still answers (evalOnLivePage), which is the
// script's own hang: it says ErrorKindScriptTimeout and the walk goes on. A
// step with no answer, or the end of ctx, ends the walk with an error,
// keeping the steps before it.
func runBrowserSteps(ctx context.Context, steps [][]string, run browserStepExec) (string, string, bool, error) {
	return walkBrowserSteps(ctx, steps, run, false, nil)
}

// runCallSteps walks a call's batch as runBrowserSteps does, in the call's
// tabs (browser_tabs.go): while the call's own page loads, a tab it opens is
// recorded and the call's tab kept active for the first-paint wait and the
// document's status; after them and after each caller step, a tab its page
// opened becomes active and focused, and a closed popup hands back to the tab
// before it; a read-only step that failed in a popup that closed under it
// runs once more in that tab, any other keeps its one answer and says so; a
// tab list that fails twice after a popup was active runs no caller step
// more; and a caller's tab command lists or switches the call's tabs only.
// Those steps of its own are none of the result's.
func runCallSteps(ctx context.Context, steps [][]string, run browserStepExec, caller []bool) (string, string, bool, error) {
	return walkBrowserSteps(ctx, steps, run, true, caller)
}

func walkBrowserSteps(ctx context.Context, steps [][]string, run browserStepExec, followTabs bool, caller []bool) (string, string, bool, error) {
	// A batch that opens nothing goes on in the page an earlier call kept, which
	// is never opened again: its state is what the call came back for.
	goesOn := followTabs && !slices.ContainsFunc(steps, func(step []string) bool { return isCommand(step, browserCmdOpen) })
	w := browserWalk{run: run, stderr: &capBuffer{cap: browserOutputCap}, followTabs: followTabs, loading: followTabs && !goesOn, acted: goesOn}
	defer func() {
		if w.page.session != nil {
			w.page.session.cdp.close()
		}
	}()
	if followTabs {
		w.tabs = startBrowserCallTabs(ctx, run, w.stderr)
	}
	if goesOn {
		w.observe(ctx)
	}
	results := make([]BrowserStepResult, 0, len(steps))
	var walkErr error
	for at, step := range steps {
		if walkErr = ctx.Err(); walkErr != nil {
			break
		}
		var result BrowserStepResult
		var ends bool
		begun := time.Now()
		result, ends, walkErr = w.step(ctx, at, step, at < len(caller) && caller[at])
		addBrowserStepTime(ctx, step, time.Since(begun))
		if walkErr != nil {
			break
		}
		results = append(results, result)
		if ends {
			break
		}
	}
	w.noteOpening(ctx, results)
	out, err := json.Marshal(results)
	if err != nil {
		return "", w.stderr.String(), w.truncated, fmt.Errorf("marshal steps: %w", err)
	}
	return string(out), w.stderr.String(), w.truncated || w.stderr.truncated, walkErr
}

// browserWalk is what one walk of steps keeps between them: how it runs a
// step, the stderr it gathered and whether any was cut, the page it opened,
// and the call's tabs when it follows them (nil otherwise, or when they could
// not be read).
type browserWalk struct {
	run        browserStepExec
	stderr     *capBuffer
	truncated  bool
	page       browserPage
	tabs       *browserCallTabs
	followTabs bool
	// loading lasts until the first-paint wait has run and the document's
	// status is read: the call's own page's load.
	loading bool
	// skip is why no later caller's step runs, "" while they do.
	skip string
	// reopened: the walk opened its page a second time; acted: a caller's step
	// that may change something ran.
	reopened, acted bool
}

// step runs step number at of the batch, a caller's own or the walk's, and
// answers its result and whether the walk ends with it. An error ends the walk
// with the step unanswered.
func (w *browserWalk) step(ctx context.Context, at int, step []string, callers bool) (result BrowserStepResult, ends bool, err error) {
	if callers && w.skip != "" {
		reason := w.skip
		return BrowserStepResult{Command: step, Error: &reason}, false, nil
	}
	if own, ok, ran := w.ownStep(ctx, step); ok {
		if callers && ran {
			w.rememberFailure(&own)
		}
		return own, false, nil
	}
	if isCommand(step, browserCmdOpen) {
		if err := w.readyPage(ctx, step); err != nil {
			return result, false, err
		}
	}
	answer, cut, closedUnder, err := w.answer(ctx, at, step)
	if err != nil {
		return result, false, err
	}
	if cut {
		msg := fmt.Sprintf("the answer exceeded %d bytes and was cut", browserOutputCap)
		result = BrowserStepResult{Command: step, Error: &msg}
		if callers {
			w.rememberFailure(&result)
		}
		return result, false, nil
	}
	result = answer.stepResult(step, closedUnder)
	if callers {
		w.rememberFailure(&result)
		w.acted = w.acted || !browserReadOnly(step) && !browserOpensAlike(step)
	}
	// A wedged page would make every later step wait out the same CDP
	// timeout; the browser is recycled for it anyway. A step whose popup
	// closed under it got the closed page's answer ("Target closed"); the
	// tab list after it answered, so Chrome is no wedge.
	if _, wedged := scanStepsForCDPWedge([]BrowserStepResult{result}); wedged && !closedUnder && !w.outlivesWedge(ctx, &result) {
		if w.page.session == nil || !isCommand(step, browserCmdOpen) || result.Error == nil || !strings.HasPrefix(*result.Error, browserNavigationNoAnswer) {
			return result, true, nil
		}
		// The unanswered direct open still permits paint and closing reports.
		w.skip = "not run: the open did not commit"
	}
	w.settle(ctx, step, &result)
	return result, w.page.devsup, nil
}

// readyPage readies the walk for step's open of a page: the page's address,
// and in the call's tabs its observer. The observer is optional: without one
// agent-browser opens the page as it did before this session existed.
func (w *browserWalk) readyPage(ctx context.Context, step []string) error {
	if len(step) > 1 {
		w.page.url = step[1]
	}
	w.observe(ctx)
	return ctx.Err()
}

// observe starts the observer of the call's own page.
func (w *browserWalk) observe(ctx context.Context) {
	if w.tabs == nil {
		return
	}
	setupCtx, cancel := context.WithTimeout(ctx, browserLivenessTimeout)
	defer cancel()
	w.page.session, _ = openBrowserPage(setupCtx, w.run, w.tabs.ownTarget)
}

// answer asks step and answers what it got, whether that was cut, and whether
// a popup closed under it. A popup that closes itself once it is done can
// close under the step after the one that finished it. A step that only reads
// runs once more in the tab the call is back in; one that may have acted — its
// own effect may be what closed the popup — keeps its answer.
func (w *browserWalk) answer(ctx context.Context, at int, step []string) (answer browserAnswer, cut, closedUnder bool, err error) {
	opens := w.page.session != nil && isCommand(step, browserCmdOpen) && len(step) > 1
	for attempt := 0; ; attempt++ {
		if opens {
			answer, err = w.page.session.navigate(ctx, step[1])
		} else {
			answer, cut, err = w.askOrWait(ctx, at, step)
		}
		if err != nil || cut || answer.Success || attempt > 0 || w.tabs == nil || isReportingCommand(step) {
			return answer, cut, closedUnder, err
		}
		if closedUnder = w.tabs.closedUnder(ctx, w.run); !closedUnder || !browserReadOnly(step) {
			return answer, false, closedUnder, nil
		}
	}
}

// rememberFailure ends the caller's steps with the first of them that fails.
// That one carries the fault the page's observer recorded before it: often the
// only witness of why a wait ran out (an uncaught error the errors tail no
// longer lists).
func (w *browserWalk) rememberFailure(step *BrowserStepResult) {
	if step.Success {
		return
	}
	w.skip = "not run: an earlier caller step failed"
	if w.page.session != nil {
		if fault := w.page.session.failure(); fault != "" {
			step.Note = joinBrowserNote(step.Note, browserFaultNote(fault))
		}
	}
}

// noteOpening says on the walk's open step what the page's observer saw of the
// opening: a page of very many scripts, one drawn slowly, and one opened a
// second time.
func (w *browserWalk) noteOpening(ctx context.Context, results []BrowserStepResult) {
	opened := slices.IndexFunc(results, func(r BrowserStepResult) bool { return isCommand(r.Command, browserCmdOpen) })
	if w.page.session == nil || opened < 0 {
		return
	}
	if many := w.page.session.manyScripts(); many != "" {
		results[opened].Note = joinBrowserNote(results[opened].Note, many)
	}
	if slow := w.page.session.drewSlowly(ctx); slow != "" {
		results[opened].Note = joinBrowserNote(results[opened].Note, slow)
	}
	if w.reopened {
		results[opened].Note = joinBrowserNote(results[opened].Note, browserReopened)
	}
}

// browserAnswer is agent-browser's --json answer to one step.
type browserAnswer struct {
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data"`
	Error   *string         `json:"error"`
	// kind is the ErrorKind the walk itself gives the answer, "" for none.
	kind string
}

// ownStep answers a step the walk does not hand agent-browser as written,
// and reports whether it did and whether the caller's command ran. On a page
// whose server answered 5xx only a command that reads it runs, with the
// screenshot and the canned tail: any other would wait or fail on it. A walk that lost
// track of its tabs runs no step that acts on a page: it could run in the
// base tab; the canned tail still runs, the screenshot would show an unknown
// tab. A caller's tab command lists or switches the call's tabs only.
func (w *browserWalk) ownStep(ctx context.Context, step []string) (BrowserStepResult, bool, bool) {
	switch {
	case w.page.serverStatus >= 500 && !isReportingCommand(step) && !w.readsErrorPage(step):
		msg := w.page.notRun()
		return BrowserStepResult{Command: step, Error: &msg, ErrorKind: ErrorKindServerError}, true, false
	case w.tabs != nil && w.tabs.lost && (!isReportingCommand(step) || isCommand(step, browserCmdScreenshot)):
		msg := browserTabsLost
		return BrowserStepResult{Command: step, Error: &msg, ErrorKind: ErrorKindOther}, true, false
	}
	if _, _, isTab := readBrowserTabCommand(step); !isTab || !w.followTabs {
		return BrowserStepResult{}, false, false
	}
	if w.tabs == nil {
		msg := "not run: the call's tabs could not be read, so no tab command runs in it"
		return BrowserStepResult{Command: step, Error: &msg, ErrorKind: ErrorKindInvalidCommand}, true, false
	}
	result := w.tabs.command(ctx, step, w.run)
	return result, true, result.ErrorKind != ErrorKindInvalidCommand
}

// ask runs step once, step number at of the batch, and reads its answer. cut
// reports an answer longer than browserOutputCap, which is not read; an
// answer that is no JSON ends the walk with the step unanswered, or with
// ctx's end when that came first.
func (w *browserWalk) ask(ctx context.Context, at int, step []string) (answer browserAnswer, cut bool, err error) {
	out, serr, runErr := w.run(ctx, step)
	_, _ = w.stderr.Write([]byte(serr))
	// A step's own capture keeps browserOutputCap bytes of its stderr
	// (browserHost.step): one that filled it may have been cut there.
	if len(serr) >= browserOutputCap {
		w.truncated = true
	}
	if len(out) > browserOutputCap {
		w.truncated = true
		return answer, true, nil
	}
	if jsonErr := json.Unmarshal([]byte(strings.TrimSpace(out)), &answer); jsonErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return answer, false, ctxErr
		}
		return answer, false, &browserStepUnansweredError{step: at, command: step, err: errors.Join(runErr, jsonErr)}
	}
	return answer, false, nil
}

// browserWaitTurn is how long one turn of a caller's wait on a blank page
// runs. The daemon answers one command at a time and does not drop a wait
// whose client went away, so a wait zcp may end early is asked turn by turn.
// browserModuleGrace is how long after a module fault the wait still goes on:
// what already showed passes, and a page that reloads itself starts anew.
const (
	browserWaitTurn    = 2 * time.Second
	browserModuleGrace = 2 * time.Second
)

// browserModuleLost is the error of a wait ended on a blank page whose code
// did not load; the step's note names the module.
const (
	browserModuleLost  = "wait ended after %d s of its %d s: the page is blank and a module of it did not load (its fault is in the note). %s"
	browserModuleTwice = "zcp opened the page twice, so another opening is unlikely to help: read zerops_dev_server action=logs hostname=\"<host>\" and request the module's own address"
	browserModuleActed = "zcp did not open it again, because an earlier step of this call may have changed something. Open it again in a new call: a dev server that was still starting, or a balancer that ended the connection, often serves the module then"
	browserReopened    = "a module of the page did not load and the page stayed blank, so zcp opened it once more; the steps after the open are on the second opening"
)

// askOrWait asks step. While the call's own page is blank, a wait that polls
// it is asked turn by turn. A page that lost a module of its code
// (browserPageSession.moduleLost) draws nothing until it is opened again, so
// the walk reopens it, or ends the wait where it may not (browserWalk.reopen).
// Once the page painted, or when that cannot be read, the rest of the wait is
// asked whole, as one the page's popup or a lost part of a working page does
// not touch. Between turns the call's own tab is kept
// active: agent-browser makes a tab the page opened active on its next
// command, and the wait is for the page it began on.
func (w *browserWalk) askOrWait(ctx context.Context, at int, step []string) (browserAnswer, bool, error) {
	whole, turnOf := browserPollingWait(step)
	if w.page.session == nil || w.tabs == nil || whole <= browserWaitTurn {
		return w.ask(ctx, at, step)
	}
	if slices.Equal(step, browserPaintWait) {
		answer, cut, err := w.ask(ctx, at, step)
		if err != nil || cut || answer.Success || !w.page.session.moduleLost(0) || !w.page.session.blank(ctx) || !w.reopen(ctx) {
			return answer, cut, err
		}
		return w.ask(ctx, at, step)
	}
	begun := time.Now()
	for spent := time.Duration(0); ; {
		left := whole - spent
		blank := w.tabs.active == w.tabs.own && w.page.session.blank(ctx)
		if spent == 0 && !blank {
			return w.ask(ctx, at, step)
		}
		if blank {
			left = min(browserWaitTurn, left)
		}
		answer, cut, err := w.ask(ctx, at, turnOf(left))
		if err != nil || cut || answer.Success || answer.Error == nil || !strings.Contains(*answer.Error, browserWaitTimedOut) {
			return answer, cut, err
		}
		spent = max(spent+left, time.Since(begun))
		if spent >= whole {
			text := fmt.Sprintf("%s after %dms", browserWaitTimedOut, whole.Milliseconds())
			answer.Error = &text
			return answer, false, nil
		}
		if w.page.session.moduleLost(browserModuleGrace) && w.page.session.blank(ctx) {
			if w.reopen(ctx) {
				continue
			}
			next := browserModuleActed
			if w.reopened {
				next = browserModuleTwice
			}
			text := fmt.Sprintf(browserModuleLost, int(spent.Seconds()), int(whole.Seconds()), next)
			answer.Error, answer.kind = &text, ErrorKindPageNotLoaded
			return answer, false, nil
		}
		if w.tabs.hold(ctx, w.run) {
			text := "the page's tab closed during the wait"
			answer.Error = &text
			return answer, false, nil
		}
	}
}

// reopen opens the call's page once more, and reports whether it did: once a
// call, and never after a caller's step that may have acted, whose effect
// another opening would lose.
func (w *browserWalk) reopen(ctx context.Context) bool {
	if w.reopened || w.acted {
		return false
	}
	w.reopened = true
	w.page.session.forget()
	answer, err := w.page.session.navigate(ctx, w.page.url)
	return err == nil && answer.Success
}

// browserOpensAlike reports whether a step that is no read leaves nothing a
// second opening of the page would lose: an open, a picture, a setting of the
// browser itself.
func browserOpensAlike(step []string) bool {
	return isCommand(step, browserCmdOpen) || isCommand(step, browserCmdScreenshot) || isCommand(step, browserCmdSet)
}

// stepResult is the result the answer gives step. A step that may have acted
// and failed in a popup that closed under it says it is not run again. The
// paint wait is zcp's own: a page that did not paint within it is no failed
// step; any other failure of it stays what it is.
func (a browserAnswer) stepResult(step []string, closedUnder bool) BrowserStepResult {
	data := a.Data
	if string(data) == "null" {
		data = nil
	}
	if browserNetworkRequests(step) {
		data = redactBrowserNetworkHeaders(data)
	}
	errText := a.Error
	if closedUnder && !a.Success && errText != nil && !browserReadOnly(step) {
		text := *errText + "; " + browserClosedUnderNote
		errText = &text
	}
	result := BrowserStepResult{Command: step, Success: a.Success, Result: withoutLifecycle(data), Error: errText, ErrorKind: a.kind}
	if slices.Equal(step, browserPaintWait) && !result.Success && result.Error != nil && strings.Contains(*result.Error, browserWaitTimedOut) {
		result.Success, result.Error, result.Result = true, nil, slices.Clone(browserNoPaint)
	}
	return result
}

// outlivesWedge reports whether the walk goes on after last named a CDP
// wedge. An eval whose script hung on a live page, or a step the daemon did
// not answer while the page's server does, is no wedge.
func (w *browserWalk) outlivesWedge(ctx context.Context, last *BrowserStepResult) bool {
	if evalOnLivePage(ctx, *last, w.run) {
		last.ErrorKind = ErrorKindScriptTimeout
		return true
	}
	return w.page.answeredSlowly(ctx, last)
}

// settle ends a step. While the call's own page loads — the viewport, the open
// and the paint wait the walk itself puts first — a tab the page opens is held
// back, so the paint wait and the status are the page's own. The document's
// status is read once the page painted (or gave up painting): a 5xx page ends
// the caller's commands. Once the page has loaded, a tab a caller's step opened
// becomes the call's, and last carries what the tabs noted.
func (w *browserWalk) settle(ctx context.Context, step []string, last *BrowserStepResult) {
	if w.readsErrorPage(step) {
		last.Note = joinBrowserNote(last.Note, fmt.Sprintf(browserReadOnError, w.page.serverStatus))
	}
	paintWait := slices.Equal(step, browserPaintWait)
	w.loading = w.loading && (isSetViewport(step) || isCommand(step, browserCmdOpen) || paintWait)
	if w.tabs != nil && w.loading {
		w.tabs.hold(ctx, w.run)
	}
	if paintWait && w.page.serverStatus == 0 {
		doc := readDocument(ctx, w.run)
		w.page.serverStatus = doc.status
		if w.page.serverStatus >= 500 {
			mark, says := doc.mark, doc.says
			if mark == devsup.PageMarkHold {
				mark, says = w.waitOutHold(ctx, says)
			}
			if _, ok := devsupPageFailure(mark, says); ok {
				if words, err := json.Marshal(devsupPageWords{Says: says}); err == nil {
					// Page text rides Result, which the env redactor reads; Note
					// carries only the supervisor's fixed mark.
					last.Note = devsupPageNotePrefix + mark
					last.Result = words
					w.page.devsup = true
					return
				}
			}
			// A failed wait keeps the kind of its own failure.
			if last.Error == nil {
				last.ErrorKind = ErrorKindServerError
			}
		}
		w.page.drewError = w.page.serverStatus >= 500
	}
	w.loading = w.loading && !paintWait
	if w.tabs != nil && !w.loading && !isReportingCommand(step) {
		w.tabs.sync(ctx, w.run)
		if w.tabs.note != "" {
			last.Note = joinBrowserNote(last.Note, w.tabs.note)
		}
	}
}

// browserHoldWait bounds how long a walk waits on the supervisor's holding
// page for a dev server that is starting, and browserHoldPoll how often it
// looks: the page reloads into the app once the server answers (devsup
// HoldPath), so a call made while the server starts walks the app rather
// than refusing — as a customer's call did, on a server that answered
// seconds later (2026-12-13).
const (
	browserHoldWait = 90 * time.Second
	browserHoldPoll = time.Second
)

// waitOutHold waits, within browserHoldWait and the call's own deadline, while
// the page is the supervisor's holding page. A page that became the app's
// answers no mark, its status read again and the paint waited for, so the walk
// continues on it; one that became the supervisor's final page answers its
// mark and words; a page still holding at the end answers hold and its words.
func (w *browserWalk) waitOutHold(ctx context.Context, says string) (string, string) {
	timer := time.NewTimer(browserHoldWait)
	defer timer.Stop()
	tick := time.NewTicker(browserHoldPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return devsup.PageMarkHold, says
		case <-timer.C:
			return devsup.PageMarkHold, says
		case <-tick.C:
		}
		doc := readDocument(ctx, w.run)
		switch doc.mark {
		case devsup.PageMarkHold:
			says = doc.says
			continue
		case devsup.PageMarkFinal:
			return doc.mark, doc.says
		}
		if doc.status == 0 {
			continue // unread, or between the reload and the app's document
		}
		w.page.serverStatus = doc.status
		_, _, _ = w.run(ctx, browserPaintWait)
		return "", ""
	}
}

// browserClosedUnderNote ends the error of a step that may have acted and
// failed in a popup that closed under it: it is not run again.
const browserClosedUnderNote = "the popup it ran in closed under it, so the call is back in the tab before it; a step that may have acted is not run again"

// browserStepUnansweredError is the error of a walk that ended on a step with no
// answer: the step's place in the batch and its command. A caller that ran
// the batch with other words than it was given names the step by its place
// (browserEnvUse.takeBack).
type browserStepUnansweredError struct {
	step    int
	command []string
	err     error
}

func (e *browserStepUnansweredError) Error() string {
	return fmt.Sprintf("step %q got no answer: %v", strings.Join(e.command, " "), e.err)
}

func (e *browserStepUnansweredError) Unwrap() error { return e.err }

// browserNoAnswer is agent-browser's word for a step the daemon took and did
// not answer within its client's own wait (at least 30 s): the step may still
// be running — an open of a page whose server is slow.
const browserNoAnswer = "no response came back"

// browserNavigationNoAnswer distinguishes a direct CDP navigation bound from
// the agent-browser client's own unanswered-command text.
const browserNavigationNoAnswer = "navigation did not commit: " + browserNoAnswer

// browserPageProbeTimeout bounds the plain request a walk sends a page whose
// open got no answer.
const browserPageProbeTimeout = 30 * time.Second

// browserDocumentProbe reads one document once: the HTTP status of the
// page's own document from the navigation timing entry (0 when the browser
// has none), the supervisor's page mark, and on a marked page its main text.
// One read answers all three, so a status is never paired with the mark of
// the document before or after a reload. It is no step of the walk.
var browserDocumentProbe = []string{browserCmdEval, fmt.Sprintf(
	`(()=>{const m=document.querySelector('meta[name="%s"]');const main=document.querySelector('main');`+
		`return {status:(performance.getEntriesByType('navigation')[0]||{}).responseStatus||0,mark:m?m.content:'',says:m&&main?main.innerText:''}})()`,
	devsup.PageMarkName)}

// browserPage is what a walk learned of the page it opened: its URL, whether
// its open went unanswered while its server answered (slow), and the HTTP
// status its server answered (0 while unknown).
type browserPage struct {
	url          string
	slow         bool
	serverStatus int
	// drewError: the browser shows the 5xx answer's own document.
	drewError bool
	devsup    bool
	session   *browserPageSession
}

const devsupPageNotePrefix = "zcp-devsup page: "

type devsupPageWords struct {
	Says string `json:"says"`
}

// pageDocument is what one browserDocumentProbe read of the page answered:
// its document's status (0 when the browser cannot tell), the supervisor's
// mark and words when the page is the supervisor's. A page that did not
// answer the read is the zero value: no status and no mark, which no caller
// takes for the app's answer.
type pageDocument struct {
	status     int
	mark, says string
}

// readDocument reads the page's document once (browserDocumentProbe, bounded
// by browserLivenessTimeout).
func readDocument(ctx context.Context, run browserStepExec) pageDocument {
	pctx, cancel := context.WithTimeout(ctx, browserLivenessTimeout)
	defer cancel()
	out, _, err := run(pctx, browserDocumentProbe)
	if err != nil {
		return pageDocument{}
	}
	var answer struct {
		Success bool `json:"success"`
		Data    struct {
			Result struct {
				Status json.Number `json:"status"`
				Mark   string      `json:"mark"`
				Says   string      `json:"says"`
			} `json:"result"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(out)), &answer) != nil || !answer.Success {
		return pageDocument{}
	}
	status, err := answer.Data.Result.Status.Int64()
	if err != nil {
		status = 0
	}
	return pageDocument{status: int(status), mark: answer.Data.Result.Mark, says: answer.Data.Result.Says}
}

// answeredSlowly stamps a step the daemon did not answer, and reports whether
// the walk goes on. The page's open is checked with one plain request to its
// URL, sent after the open went unanswered: a server that answers makes the
// open slow-page, noting that request's time to first byte and status — all
// the walk measured — or server-error when it
// answered 5xx. A later step the daemon does not answer on a slow page is
// slow-page too. Anything else stays a wedge.
func (p *browserPage) answeredSlowly(ctx context.Context, step *BrowserStepResult) bool {
	if step.Error == nil || !strings.Contains(*step.Error, browserNoAnswer) {
		return false
	}
	if !isCommand(step.Command, browserCmdOpen) {
		if !p.slow {
			return false
		}
		step.ErrorKind = ErrorKindSlowPage
		*step.Error += "; slow page: it is still loading"
		return true
	}
	pctx, cancel := context.WithTimeout(ctx, browserPageProbeTimeout)
	defer cancel()
	status, firstByte, err := browserPageProbe(pctx, p.url)
	if err != nil || status <= 0 {
		return false
	}
	note := fmt.Sprintf("a plain request sent after the open got its first byte in %s (HTTP %d)", firstByte.Round(100*time.Millisecond), status)
	if status >= 500 {
		p.serverStatus = status
		step.ErrorKind = ErrorKindServerError
		*step.Error += "; server error: " + note
		return true
	}
	p.slow = true
	step.ErrorKind = ErrorKindSlowPage
	*step.Error += "; " + browserSlowPageMarker + note
	return true
}

// browserSlowPageMarker heads the note a slow-page open's error carries.
const browserSlowPageMarker = "slow page: "

// browserReadOnError is the note of a command that read a server-error page.
const (
	browserReadOnErrorHead = "read on a page that answered "
	browserReadOnError     = browserReadOnErrorHead + "HTTP %d, a server error"
)

// readsErrorPage reports whether step reads the server-error page the browser
// shows: get, is or snapshot. A wait is none: it would run out there.
func (w *browserWalk) readsErrorPage(step []string) bool {
	own, _ := browserCommandArgs(step)
	return w.page.drewError && browserReadOnly(step) && step[own[0]] != browserCmdWait
}

// notRun is the error of a caller's command a server-error page did not run.
func (p *browserPage) notRun() string {
	return fmt.Sprintf("not run: the page answered HTTP %d, a server error", p.serverStatus)
}

// isReportingCommand reports whether a step only reports on the page — the
// screenshot and the canned tail — and so runs on every server-error page.
func isReportingCommand(cmd []string) bool {
	return isCommand(cmd, browserCmdScreenshot) || isCommand(cmd, browserCmdErrors) ||
		isCommand(cmd, browserCmdConsole) || isCommand(cmd, browserCmdNetwork)
}

// browserPageProbe sends a page's server one plain request and answers its
// status and time to first byte. Tests override it
// (OverrideBrowserPageProbeForTest).
var browserPageProbe = httpPageProbe

// OverrideBrowserPageProbeForTest replaces the plain request a walk sends a
// page whose open got no answer. Returns restore.
func OverrideBrowserPageProbeForTest(fn func(ctx context.Context, url string) (int, time.Duration, error)) func() {
	old := browserPageProbe
	browserPageProbe = fn
	return func() { browserPageProbe = old }
}

// httpPageProbe GETs an http(s) url and answers the status and the time to
// the response's first byte; the body is never read.
func httpPageProbe(ctx context.Context, url string) (int, time.Duration, error) {
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
		return 0, 0, fmt.Errorf("probe page: %q is no http(s) URL", url)
	}
	start := time.Now()
	var firstByte time.Duration
	trace := &httptrace.ClientTrace{GotFirstResponseByte: func() { firstByte = time.Since(start) }}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, url, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("probe page: %w", err)
	}
	resp, err := httpc.ByContext().Do(req)
	if err != nil {
		return 0, 0, fmt.Errorf("probe page: %w", err)
	}
	_ = resp.Body.Close()
	if firstByte == 0 {
		firstByte = time.Since(start)
	}
	return resp.StatusCode, firstByte, nil
}

// withoutLifecycle drops the lifecycle agent-browser adds to every answer. It
// says how that step's client reached the browser — reused on every step
// after the browser's own start — not whether the call's Chrome is fresh;
// BrowserBatchResult.FreshBrowser says that. Data that is not an object, or
// has no lifecycle, is kept as it came.
// browserLivenessProbe is the trivial evaluate asked of a page after an eval
// ran into the CDP timeout: a page whose main thread and CDP connection
// still work answers it at once.
var browserLivenessProbe = []string{browserCmdEval, "1"}

// browserLivenessTimeout bounds that probe: well under agent-browser's 30 s
// CDP timeout, so a hung page costs the call only a few seconds more.
const browserLivenessTimeout = 5 * time.Second

// evalOnLivePage reports whether step is an eval that ran into the CDP
// timeout while the page still answers a trivial evaluate under
// browserLivenessTimeout — the script's promise never settled (a wait on a
// looping animation's finished), the page is alive. Any other wedge, or a
// probe that times out, gets no answer or answers a failure, is not.
func evalOnLivePage(ctx context.Context, step BrowserStepResult, run browserStepExec) bool {
	if !isCommand(step.Command, browserCmdEval) || step.Error == nil || !strings.Contains(*step.Error, cdpCommandTimedOut) {
		return false
	}
	pctx, cancel := context.WithTimeout(ctx, browserLivenessTimeout)
	defer cancel()
	out, _, err := run(pctx, browserLivenessProbe)
	if err != nil {
		return false
	}
	var answer struct {
		Success bool `json:"success"`
	}
	return json.Unmarshal([]byte(strings.TrimSpace(out)), &answer) == nil && answer.Success
}

func withoutLifecycle(data json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return data
	}
	if _, ok := fields["lifecycle"]; !ok {
		return data
	}
	delete(fields, "lifecycle")
	out, err := json.Marshal(fields)
	if err != nil {
		return data
	}
	return out
}

// browserPageFaultNote leads the note of a caller's failed step on a page
// that had already thrown an uncaught error or answered 5xx for its document
// or a script.
const browserPageFaultNote = "earlier a page failed: "

// browserFaultNote is the note of a failed caller step for the fault the
// page's observer recorded, whole: takeBack redacts it, then cuts it.
func browserFaultNote(fault string) string {
	return browserPageFaultNote + fault
}

// joinBrowserNote adds note to a step's existing note.
func joinBrowserNote(existing, note string) string {
	if existing == "" {
		return note
	}
	return existing + "; " + note
}
