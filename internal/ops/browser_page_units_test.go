package ops

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/platform"
)

// non-parallel: these cases replace the DevTools dialer and page probe.
// witness: internal/ops/browser_walk.go | 		if w.page.session == nil || !isCommand(step, browserCmdOpen) || result.Error == nil || !strings.HasPrefix(*result.Error, browserNavigationNoAnswer) { → 		if true {
// witness: internal/ops/browser_cdp.go | 		if errors.Is(nctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil { → 		if errors.Is(nctx.Err(), context.DeadlineExceeded) && false {
func TestBrowserPage_BPOpenbound_AnUncommittedOpenIsDiagnosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   string
	}{
		{"slow page", 200, ErrorKindSlowPage},
		{"server error", 503, ErrorKindServerError},
		{"server does not answer", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				chrome := newFakeChrome().dialedBy(t)
				chrome.pages["t2"] = "about:blank"
				chrome.stall["https://example.invalid"] = true
				t.Cleanup(OverrideBrowserPageProbeForTest(func(ctx context.Context, _ string) (int, time.Duration, error) {
					if tc.status == 0 {
						<-ctx.Done()
						return 0, 0, ctx.Err()
					}
					return tc.status, 200 * time.Millisecond, nil
				}))
				b := &tabsBrowser{tabs: []string{"t1", "t2"}, active: "t2"}
				run := func(ctx context.Context, args []string) (string, string, error) {
					if slices.Equal(args, []string{"get", "cdp-url"}) {
						return `{"success":true,"data":{"cdpUrl":"ws://127.0.0.1/devtools/browser/test"}}`, "", nil
					}
					return b.run(ctx, args)
				}
				steps, caller, _ := buildCanonicalBatch("https://example.invalid/", [][]string{{"get", "title"}}, "page.png", false)
				ctx, cancel := context.WithTimeout(t.Context(), 95*time.Second)
				defer cancel()
				started := time.Now()
				out, _, _, err := runCallSteps(ctx, steps, run, caller)
				if err != nil {
					t.Fatalf("walk: %v", err)
				}
				var got []BrowserStepResult
				if err := json.Unmarshal([]byte(out), &got); err != nil || len(got) != len(steps) {
					t.Fatalf("steps = %s (%v), want the completed walk", out, err)
				}
				if got[1].Success || got[1].ErrorKind != tc.want || got[1].Error == nil || !strings.Contains(*got[1].Error, browserNoAnswer) {
					t.Errorf("open = %+v, want unanswered %s", got[1], tc.want)
				}
				wantElapsed := 30 * time.Second
				if tc.status == 0 {
					wantElapsed += 30 * time.Second
					if got[3].Success || got[3].Error == nil || !strings.Contains(*got[3].Error, "open") {
						t.Errorf("caller step = %+v, want skip naming the uncommitted open", got[3])
					}
					var result BrowserBatchResult
					_, recycled := classifyRunResult(&result, out, "", nil, 95*time.Second)
					if !recycled || result.Steps[1].ErrorKind != ErrorKindWedge {
						t.Errorf("unanswered open = %+v, recycled = %v; want wedge and recycle", result.Steps[1], recycled)
					}
				}
				if elapsed := time.Since(started); elapsed != wantElapsed {
					t.Errorf("elapsed = %s, want %s", elapsed, wantElapsed)
				}
				if tc.status == 200 {
					verdict := pageVerdict(got)
					if !strings.Contains(verdict, "did not commit") || !strings.Contains(verdict, "HTTP 200") || strings.Contains(verdict, "agent-browser") {
						t.Errorf("slow-open verdict = %q, want direct navigation and probe status", verdict)
					}
				}
				for _, step := range [][]string{{"screenshot", "page.png"}, {"errors"}, {"console"}, {"network", "requests", "--status", "400-599"}} {
					if b.ranIn(step...) != "t2" {
						t.Errorf("diagnostic %v did not run on the page", step)
					}
				}
			})
		})
	}
	t.Run("call deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			chrome := newFakeChrome().dialedBy(t)
			chrome.pages["t2"] = "about:blank"
			chrome.stall["https://example.invalid"] = true
			b := &tabsBrowser{tabs: []string{"t1", "t2"}, active: "t2"}
			run := func(ctx context.Context, args []string) (string, string, error) {
				if slices.Equal(args, []string{"get", "cdp-url"}) {
					return `{"success":true,"data":{"cdpUrl":"ws://127.0.0.1/devtools/browser/test"}}`, "", nil
				}
				return b.run(ctx, args)
			}
			steps, caller, _ := buildCanonicalBatch("https://example.invalid/", nil, "", false)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			_, _, _, err := runCallSteps(ctx, steps, run, caller)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("walk error = %v, want the call deadline", err)
			}
		})
	})
}

// non-parallel: these cases replace the DevTools dialer.
// witness: internal/ops/browser_cdp.go | 			if ctx.Err() != nil { → 			if true {
func TestBrowserPage_BPObserver_AFailedObserverDoesNotStopTheWalk(t *testing.T) {
	for _, tc := range []struct {
		name            string
		failure         string
		navigateWithCDP bool
	}{
		{"tab list unavailable", "tabs", false},
		{"tab target unavailable", "target", false},
		{"CDP URL unavailable", "url", false},
		{"DevTools connection unavailable", "dial", false},
		{"target attach refused", "attach", false},
		{"runtime observation refused", "Runtime.enable", true},
		{"network observation refused", "Network.enable", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				chrome := newFakeChrome().dialedBy(t)
				if tc.failure != "attach" {
					chrome.pages["t2"] = "about:blank"
				}
				if tc.failure == "dial" {
					browserCDPDial = func(context.Context, string) (browserCDPConn, error) { return nil, errors.New("connection refused") }
				}
				chrome.refuseMethod = tc.failure
				b := &tabsBrowser{tabs: []string{"t1", "t2"}, active: "t2"}
				run := func(ctx context.Context, args []string) (string, string, error) {
					if slices.Equal(args, []string{"tab", "list"}) && tc.failure == "tabs" {
						return `{"success":false,"error":"tabs unavailable"}`, "", nil
					}
					if slices.Equal(args, []string{"tab", "list"}) && tc.failure == "target" {
						return `{"success":true,"data":{"tabs":[{"tabId":"t2","active":true}]}}`, "", nil
					}
					if slices.Equal(args, []string{"get", "cdp-url"}) {
						if tc.failure == "url" {
							return `{"success":false,"error":"CDP URL unavailable"}`, "", nil
						}
						return `{"success":true,"data":{"cdpUrl":"ws://127.0.0.1/devtools/browser/test"}}`, "", nil
					}
					return b.run(ctx, args)
				}
				steps, caller, _ := buildCanonicalBatch("https://example.invalid/", [][]string{{"wait", "--text", "Ready"}}, "page.png", false)
				out, _, _, err := runCallSteps(t.Context(), steps, run, caller)
				if err != nil {
					t.Fatalf("walk: %v", err)
				}
				var got []BrowserStepResult
				if err := json.Unmarshal([]byte(out), &got); err != nil || len(got) != len(steps) {
					t.Fatalf("steps = %s (%v), want the completed walk", out, err)
				}
				for _, step := range got {
					if !step.Success {
						t.Errorf("step did not succeed: %+v", step)
					}
				}
				if viaCDP := b.ranIn("open", "https://example.invalid/") == ""; viaCDP != tc.navigateWithCDP {
					t.Errorf("navigation via CDP = %v, want %v", viaCDP, tc.navigateWithCDP)
				}
			})
		})
	}
}

// witness: internal/ops/browser.go | if mark == devsup.PageMarkHold { → if mark == devsup.PageMarkFinal {
func TestBrowserPage_BPDevsup_TheSupervisorsPageFailsTheCall(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		mark, says    string
		failure, wait bool
	}{
		{"hold", "web is starting.", true, true},
		{"final", "web exited with code 1.", true, false},
		{"", "Internal Server Error", false, false},
	} {
		got, ok := devsupPageFailure(tt.mark, tt.says)
		if ok != tt.failure {
			t.Errorf("mark %q: failure = %v, want %v", tt.mark, ok, tt.failure)
			continue
		}
		if !ok {
			continue
		}
		if got.Code != platform.ErrPrerequisiteMissing || !strings.Contains(got.Message, strconv.Quote(tt.says)) {
			t.Errorf("mark %q: code/message = %q/%q, want prerequisite and quoted page text", tt.mark, got.Code, got.Message)
		}
		if !strings.Contains(got.Suggestion, "zerops_dev_server action=status") || strings.Contains(got.Suggestion, "waitSeconds") != tt.wait {
			t.Errorf("mark %q: suggestion = %q, want status and waitSeconds = %v", tt.mark, got.Suggestion, tt.wait)
		}
		if !tt.wait && (!strings.Contains(got.Suggestion, "exit") || !strings.Contains(got.Suggestion, "log")) {
			t.Errorf("mark %q: suggestion = %q, want exit and log", tt.mark, got.Suggestion)
		}
	}
}

// BP-DEVSUP — the holding page of a server that is starting is waited out: a
// page that becomes the app's is walked, one that becomes the supervisor's
// final page fails in its words.
// witness: internal/ops/browser_walk.go | 			if mark == devsup.PageMarkHold { → 			if mark == devsup.PageMarkHold && false {
// witness: internal/ops/browser_walk.go | 		if doc.status == 0 { → 		if false {
func TestBrowserPage_BPDevsupHold_AStartingServersHoldIsWaitedOut(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, after string
		wantNote    string
		unread      bool
	}{
		{"the server answers", "", "", false},
		{"the server exits", devsup.PageMarkFinal, devsupPageNotePrefix + devsup.PageMarkFinal, false},
		{"a mark read that fails mid-hold is waited past", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := &tabsBrowser{tabs: []string{"t1"}, active: "t1"}
			var mu sync.Mutex
			holds, appAt := 0, 2
			if tc.unread {
				appAt = 3
			}
			run := func(ctx context.Context, args []string) (string, string, error) {
				mu.Lock()
				defer mu.Unlock()
				if slices.Equal(args, browserDocumentProbe) {
					holds++
					if holds < 2 {
						return `{"success":true,"data":{"result":{"status":503,"mark":"hold","says":"web is starting."}}}`, "", nil
					}
					if holds < appAt {
						return "", "", errors.New("CDP command timed out")
					}
					if tc.after == "" {
						return `{"success":true,"data":{"result":{"status":200,"mark":"","says":""}}}`, "", nil
					}
					return `{"success":true,"data":{"result":{"status":503,"mark":"final","says":"web exited with code 1."}}}`, "", nil
				}
				return b.run(ctx, args)
			}
			steps := [][]string{{"open", "https://example.invalid/"}, browserPaintWait, {"wait", "#app"}}
			out, _, _, err := walkBrowserSteps(t.Context(), steps, run, false, []bool{false, false, true})
			if err != nil {
				t.Fatalf("walk: %v", err)
			}
			var got []BrowserStepResult
			if err := json.Unmarshal([]byte(out), &got); err != nil || len(got) < 2 {
				t.Fatalf("steps = %s (%v)", out, err)
			}
			if got[1].Note != tc.wantNote {
				t.Errorf("paint step note = %q, want %q", got[1].Note, tc.wantNote)
			}
			if tc.after == "" && (len(got) != 3 || !got[2].Success) {
				t.Errorf("steps = %+v, want the caller's wait walked on the app", got)
			}
			mu.Lock()
			defer mu.Unlock()
			if holds != appAt {
				t.Errorf("the hold's wait read the page %d times, want %d: an unread page is no answer of the app's", holds, appAt)
			}
		})
	}
}

// non-parallel: the refusal case replaces the browser runner and scaler.
// witness: internal/ops/browser_walk.go | 	if callers && w.skip != "" { → 	if false {
// witness: internal/ops/browser.go | 		if why, ok := refusedCommand(cmd); ok { → 		if why, ok := refusedCommand(cmd); ok && false {
// witness: internal/ops/browser_walk.go | 		if w.page.session == nil || !isCommand(step, browserCmdOpen) || result.Error == nil || !strings.HasPrefix(*result.Error, browserNavigationNoAnswer) { → 		if !callers && (w.page.session == nil || !isCommand(step, browserCmdOpen) || result.Error == nil || !strings.HasPrefix(*result.Error, browserNavigationNoAnswer)) {
func TestBrowserPage_BPSkip_AFailedStepSkipsLaterCallerSteps(t *testing.T) {
	for _, tc := range []struct {
		name, errorText string
		first           []string
		recycle         bool
	}{
		{"missing element", "no element #missing", []string{"click", "#missing"}, false},
		{"hung script on a live page", "CDP command timed out", []string{"eval", "hang()"}, false},
		{"wedged browser", "CDP command timed out", []string{"click", "#stuck"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &tabsBrowser{tabs: []string{"t1", "t2"}, active: "t2", on: map[string]func(*tabsBrowser) (bool, string){
				strings.Join(tc.first, " "): func(*tabsBrowser) (bool, string) { return false, tc.errorText },
			}}
			steps := [][]string{browserDefaultViewport, {"open", "https://example.invalid"}, browserPaintWait, tc.first, {"wait", "#next", "--timeout", "120000"}, {"console"}, {"screenshot", "page.png"}, {"errors"}, {"console"}, {"network", "requests", "--status", "400-599"}}
			out, _, _, err := walkBrowserSteps(t.Context(), steps, b.run, false, []bool{false, false, false, true, true, true, false, false, false, false})
			if err != nil {
				t.Fatalf("walk: %v", err)
			}
			var got []BrowserStepResult
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("decode steps: %v", err)
			}
			if tc.recycle {
				if len(got) != 4 || got[3].Success {
					t.Fatalf("steps = %+v, want the walk to end at the wedged caller step", got)
				}
				for _, step := range steps[4:] {
					if b.ranIn(step...) != "" {
						t.Errorf("step %v ran after the browser wedged", step)
					}
				}
				var result BrowserBatchResult
				_, recycled := classifyRunResult(&result, out, "", nil, time.Second)
				if !recycled {
					t.Error("the wedged browser was kept")
				}
				return
			}
			if len(got) != len(steps) {
				t.Fatalf("steps = %+v, want each step reported", got)
			}
			for _, at := range []int{4, 5} {
				if got[at].Success || got[at].Error == nil || *got[at].Error != "not run: an earlier caller step failed" {
					t.Errorf("step %d = %+v, want a skip because an earlier step failed", at, got[at])
				}
			}
			if b.ranIn("wait", "#next", "--timeout", "120000") != "" {
				t.Error("the wait after a failed click ran")
			}
			for _, at := range []int{6, 7, 8, 9} {
				if !got[at].Success {
					t.Errorf("diagnostic step %d did not run: %+v", at, got[at])
				}
			}
			var result BrowserBatchResult
			_, recycled := classifyRunResult(&result, out, "", nil, time.Second)
			if recycled != tc.recycle {
				t.Errorf("recycled = %v, want %v", recycled, tc.recycle)
			}
		})
	}
	t.Run("refused command", func(t *testing.T) {
		b := &tabsBrowser{tabs: []string{"t1"}, active: "t1"}
		t.Cleanup(OverrideBrowserRunnerForTest(&walkRunner{exec: b.run}))
		result, err := BrowserBatch(t.Context(), BrowserBatchInput{URL: "https://example.invalid/", Commands: [][]string{{"open", "https://other.invalid/"}, {"get", "title"}}})
		if err != nil {
			t.Fatalf("batch: %v", err)
		}
		if len(result.Steps) == 0 || !slices.Equal(result.Steps[0].Command, []string{"open", "https://other.invalid/"}) || result.Steps[0].ErrorKind != ErrorKindInvalidCommand {
			t.Errorf("first result = %+v, want the refused open", result.Steps)
		}
		if b.ranIn("get", "title") != "t1" {
			t.Error("the command after the refusal did not run")
		}
	})
}

// non-parallel: the existing fake DevTools connection replaces browserCDPDial.
// witness: internal/ops/browser_walk.go | 	opens := w.page.session != nil && isCommand(step, browserCmdOpen) && len(step) > 1 → 	opens := false
// witness: internal/ops/browser_walk.go | 		result.Success, result.Error, result.Result = true, nil, slices.Clone(browserNoPaint) → 		result.Success, result.Error, result.Result = false, nil, slices.Clone(browserNoPaint)
func TestBrowserPage_BPPaint_AWalkDoesNotWaitForLoad(t *testing.T) {
	for _, tc := range []struct {
		name, url string
		paint     bool
	}{
		{"page paints while load never ends", "https://app.example.invalid/", true},
		{"page never paints", "https://app.example.invalid/", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				chrome := newFakeChrome().dialedBy(t)
				chrome.pages["t2"] = "about:blank"
				b := &tabsBrowser{tabs: []string{"t1", "t2"}, active: "t2"}
				run := func(ctx context.Context, args []string) (string, string, error) {
					if slices.Equal(args, []string{"get", "cdp-url"}) {
						return `{"success":true,"data":{"cdpUrl":"ws://127.0.0.1/devtools/browser/test"}}`, "", nil
					}
					if isCommand(args, "open") {
						<-ctx.Done() // agent-browser waits for a load that never fires
						return "", "", ctx.Err()
					}
					if slices.Equal(args, browserPaintWait) && !tc.paint {
						return `{"success":false,"error":"Wait timed out after 5000ms"}`, "", nil
					}
					return b.run(ctx, args)
				}
				steps, caller, _ := buildCanonicalBatch(tc.url, [][]string{{"get", "title"}}, "", false)
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				out, _, _, err := runCallSteps(ctx, steps, run, caller)
				if err != nil {
					t.Fatalf("painted page was not walked: %v", err)
				}
				var got []BrowserStepResult
				if err := json.Unmarshal([]byte(out), &got); err != nil || len(got) != len(steps) {
					t.Fatalf("steps = %s (%v), want the completed walk", out, err)
				}
				if !got[1].Success || !got[2].Success || !got[3].Success {
					t.Errorf("open, paint and caller step = %+v, want the walk to continue", got[1:4])
				}
				if !tc.paint && (got[2].Error != nil || string(got[2].Result) != string(browserNoPaint)) {
					t.Errorf("the paint timeout result = %s, error = %v; want %s and no error", got[2].Result, got[2].Error, browserNoPaint)
				}
			})
		})
	}
}

// non-parallel: the existing fake DevTools connection replaces browserCDPDial.
// witness: internal/ops/browser_walk.go | 			step.Note = joinBrowserNote(step.Note, browserFaultNote(fault)) → 			step.Note = ""
func TestBrowserPage_BPFailed_AFailedStepCarriesThePagesEarlierFault(t *testing.T) {
	for _, tc := range []struct {
		name, method, want string
		params             map[string]any
		waitPasses         bool
	}{
		{"uncaught exception", "Runtime.exceptionThrown", "Failed to fetch dynamically imported module", map[string]any{"exceptionDetails": map[string]any{"text": "Uncaught", "exception": map[string]any{"description": "Failed to fetch dynamically imported module"}}}, false},
		{"page error resembling a driver timeout", "Runtime.exceptionThrown", "CDP command timed out", map[string]any{"exceptionDetails": map[string]any{"text": "Uncaught", "exception": map[string]any{"description": "CDP command timed out"}}}, false},
		{"failed script", "Network.responseReceived", "HTTP 503", map[string]any{"type": "Script", "response": map[string]any{"status": 503, "url": "https://example.invalid/app.js"}}, false},
		{"failed document", "Network.responseReceived", "HTTP 502", map[string]any{"type": "Document", "response": map[string]any{"status": 502, "url": "https://example.invalid/"}}, false},
		{"other request", "Network.responseReceived", "", map[string]any{"type": "XHR", "response": map[string]any{"status": 503, "url": "https://example.invalid/api"}}, false},
		{"missing script", "Network.responseReceived", "", map[string]any{"type": "Script", "response": map[string]any{"status": 404, "url": "https://example.invalid/app.js"}}, false},
		{"a fault the page survives", "Runtime.exceptionThrown", "", map[string]any{"exceptionDetails": map[string]any{"text": "Uncaught", "exception": map[string]any{"description": "Failed to fetch dynamically imported module"}}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				chrome := newFakeChrome().dialedBy(t)
				chrome.pages["t2"] = "about:blank"
				b := &tabsBrowser{tabs: []string{"t1", "t2"}, active: "t2", on: map[string]func(*tabsBrowser) (bool, string){
					"wait --text Ready": func(*tabsBrowser) (bool, string) { return tc.waitPasses, "Timeout 25000ms exceeded." },
				}}
				run := func(ctx context.Context, args []string) (string, string, error) {
					if slices.Equal(args, []string{"get", "cdp-url"}) {
						return `{"success":true,"data":{"cdpUrl":"ws://127.0.0.1/devtools/browser/test"}}`, "", nil
					}
					if slices.Equal(args, browserPaintWait) {
						chrome.send(map[string]any{"method": tc.method, "sessionId": "S1-t2", "params": tc.params})
						synctest.Wait()
					}
					return b.run(ctx, args)
				}
				steps, caller, _ := buildCanonicalBatch("https://example.invalid/", [][]string{{"wait", "--text", "Ready"}, {"click", "#next"}}, "", false)
				out, _, _, err := runCallSteps(t.Context(), steps, run, caller)
				if err != nil {
					t.Fatalf("walk: %v", err)
				}
				var got []BrowserStepResult
				if err := json.Unmarshal([]byte(out), &got); err != nil || len(got) != len(steps) {
					t.Fatalf("steps = %s (%v)", out, err)
				}
				if b.ranIn("wait", "--text", "Ready") == "" {
					t.Fatal("the caller's wait did not run")
				}
				if tc.waitPasses {
					if !got[3].Success || !got[4].Success || got[3].Note != "" || b.ranIn("click", "#next") == "" {
						t.Errorf("wait and next step = %+v, want both run and no note on a page that still serves", got[3:5])
					}
				} else {
					if got[3].Success {
						t.Errorf("wait = %+v, want it to have run out", got[3])
					}
					if tc.want == "" && got[3].Note != "" {
						t.Errorf("wait note = %q, want none for a request that is no page fault", got[3].Note)
					}
					if tc.want != "" && (!strings.HasPrefix(got[3].Note, browserPageFaultNote) || !strings.Contains(got[3].Note, tc.want)) {
						t.Errorf("wait note = %q, want the page's fault %q", got[3].Note, tc.want)
					}
					if got[4].Success || b.ranIn("click", "#next") != "" {
						t.Errorf("next step = %+v, want it not run after the wait ran out", got[4])
					}
					if got[4].Note != "" {
						t.Errorf("skipped step note = %q, want the fault once", got[4].Note)
					}
				}
				var result BrowserBatchResult
				_, recycled := classifyRunResult(&result, out, "", nil, time.Second)
				if recycled {
					t.Error("a page-owned error recycled the browser")
				}
				for _, step := range got[len(got)-3:] {
					if !step.Success {
						t.Errorf("diagnostic did not run: %+v", step)
					}
				}
			})
		})
	}
}

// witness: internal/ops/browser.go | 			sig, browserCheckWhatTookEffect, → 			sig, "",
// witness: internal/ops/browser.go | 			timeout, runErr, len(result.Steps), browserCheckWhatTookEffect, retry) → 			timeout, runErr, len(result.Steps), "", retry)
func TestBrowserPage_BPRetry_ACutCallSaysCheckWhatTookEffectFirst(t *testing.T) {
	wedged := `[{"command":["click","#save"],"success":false,"error":"CDP command timed out: Runtime.callFunctionOn"}]`
	for _, tc := range []struct {
		name, stdout string
		runErr       error
	}{
		{"deadline", `[{"command":["click","#save"],"success":true}]`, context.DeadlineExceeded},
		{"wedge", wedged, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var result BrowserBatchResult
			_, recycled := classifyRunResult(&result, tc.stdout, "", tc.runErr, time.Minute)
			if !recycled {
				t.Fatalf("message = %q, want a recycled browser", result.Message)
			}
			if !strings.Contains(result.Message, browserCheckWhatTookEffect) {
				t.Errorf("message = %q, want it to say check what took effect before repeating", result.Message)
			}
		})
	}
}

// BP-FAILED-HOLD — the supervisor's holding page answered 503 while the
// server started; once the app answered, its own first error is the cause a
// failed step carries, not that 503 (a starting server's 503 hid it).
// witness: internal/ops/browser_cdp.go | 			!devsupAnswered(event.Response.Headers) { → 			true {
func TestBrowserPage_BPFailedHold_TheHoldingPagesAnswerIsNoFaultOfTheApps(t *testing.T) {
	t.Parallel()
	p := &browserPageSession{session: "s1"}
	held := `{"type":"Document","response":{"status":503,"url":"https://app.example/","headers":{"x-zcp-devsup":"hold"}}}`
	app := `{"type":"Document","response":{"status":500,"url":"https://app.example/","headers":{"Content-Type":"text/html"}}}`
	p.observe(browserCDPMessage{SessionID: "s1", Method: "Network.responseReceived", Params: json.RawMessage(held)})
	if got := p.failure(); got != "" {
		t.Fatalf("after the holding page: failure = %q, want none", got)
	}
	p.observe(browserCDPMessage{SessionID: "s1", Method: "Network.responseReceived", Params: json.RawMessage(app)})
	if got, want := p.failure(), "document answered HTTP 500: https://app.example/"; got != want {
		t.Fatalf("after the app: failure = %q, want %q", got, want)
	}
}

// moduleOpening is one opening of a page whose code may not load: what its
// DevTools session reports, and when after the opening it paints and shows the
// text "Ready", each at a time.
type moduleOpening struct {
	events        []moduleEvent
	paints, shows time.Duration
}

type moduleEvent struct {
	at time.Duration
	// msg is nil for a popup the page opens.
	msg func(world int) map[string]any
}

const moduleNever = time.Hour

func moduleWorld(id int, frame string) map[string]any {
	return map[string]any{"method": "Runtime.executionContextCreated", "sessionId": "S1-t2", "params": map[string]any{
		"context": map[string]any{"id": id, "auxData": map[string]any{"isDefault": true, "frameId": frame}}}}
}

func moduleRequestLost(int) map[string]any {
	return map[string]any{"method": "Network.loadingFailed", "sessionId": "S1-t2", "params": map[string]any{"type": "Script", "errorText": "net::ERR_FAILED"}}
}

func moduleFault(world int) map[string]any {
	return map[string]any{"method": "Runtime.exceptionThrown", "sessionId": "S1-t2", "params": map[string]any{"exceptionDetails": map[string]any{
		"executionContextId": world, "text": "Uncaught (in promise)",
		"exception": map[string]any{"description": "TypeError: Failed to fetch dynamically imported module: https://example.invalid/src/page.tsx"}}}}
}

// moduleWalk is what one call's walk of such a page did.
type moduleWalk struct {
	steps  []BrowserStepResult
	ran    *tabsBrowser
	opened int
	took   time.Duration
}

func (w moduleWalk) step(t *testing.T, command ...string) BrowserStepResult {
	t.Helper()
	at := slices.IndexFunc(w.steps, func(s BrowserStepResult) bool { return slices.Equal(s.Command, command) })
	if at < 0 {
		t.Fatalf("no step %v in %+v", command, w.steps)
	}
	return w.steps[at]
}

// walkModulePage walks commands on a page whose openings are given in order,
// the last one repeated. The walk's own first-paint wait passes at once unless
// paintWait. Runs inside synctest.
func walkModulePage(t *testing.T, openings []moduleOpening, paintWait bool, commands ...[]string) moduleWalk {
	t.Helper()
	const worldStep = 10
	chrome := newFakeChrome().dialedBy(t)
	chrome.pages["t2"] = "about:blank"
	var began, begun time.Time
	var page moduleOpening
	opened := 0
	chrome.painted = func() bool { return time.Since(begun) >= page.paints }
	b := &tabsBrowser{tabs: []string{"t1", "t2"}, active: "t2", on: map[string]func(*tabsBrowser) (bool, string){}}
	var popup atomic.Bool
	// A wait polls the tab its command began in; agent-browser makes a tab the
	// page opened active as its next command begins.
	polls := func(args []string, at time.Duration) string {
		b.ran = append(b.ran, tabsBrowserStep{command: args, in: b.active})
		_, ms, _ := browserWaitTimeout(args)
		left, shows := time.Duration(ms)*time.Millisecond, at-time.Since(begun)
		if b.active == "t2" && shows <= left {
			time.Sleep(shows)
			return `{"success":true,"data":{},"error":null}`
		}
		time.Sleep(left)
		return fmt.Sprintf(`{"success":false,"data":null,"error":"Wait timed out after %dms"}`, ms)
	}
	run := func(ctx context.Context, args []string) (string, string, error) {
		if slices.Equal(args, []string{"get", "cdp-url"}) {
			return `{"success":true,"data":{"cdpUrl":"ws://127.0.0.1/devtools/browser/test"}}`, "", nil
		}
		if n := len(chrome.sites()); n > opened {
			opened, begun, page = n, time.Now(), openings[min(n, len(openings))-1]
			if n == 1 {
				began = begun
			}
			world := n * worldStep
			chrome.send(moduleWorld(world, "t2"))
			for _, e := range page.events {
				if e.at == 0 {
					chrome.send(e.msg(world))
					continue
				}
				time.AfterFunc(e.at, func() {
					if e.msg == nil {
						popup.Store(true)
						return
					}
					chrome.send(e.msg(world))
				})
			}
			synctest.Wait()
		}
		if popup.Swap(false) {
			b.tabs, b.active = append(b.tabs, "t3"), "t3"
		}
		if len(args) > 2 && args[2] == "Ready" {
			return polls(args, page.shows), "", nil
		}
		if paintWait && slices.Equal(args, browserPaintWait) {
			return polls(args, page.paints), "", nil
		}
		return b.run(ctx, args)
	}
	steps, caller, _ := buildCanonicalBatch("https://example.invalid/", commands, "", false)
	out, _, _, err := runCallSteps(t.Context(), steps, run, caller)
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	walk := moduleWalk{ran: b, opened: opened, took: time.Since(began)}
	if err := json.Unmarshal([]byte(out), &walk.steps); err != nil || len(walk.steps) != len(steps) {
		t.Fatalf("steps = %s (%v)", out, err)
	}
	return walk
}

// BP-MODULE — a cold dev server drops one of a page's modules: the page stays
// blank and a Mate's wait stood out its whole time, 25 to 120 s, on each of 22
// looks in one day.
// non-parallel: the existing fake DevTools connection replaces browserCDPDial.
// witness: internal/ops/browser_walk.go | w.page.session.moduleLost(browserModuleGrace) && → false &&
// witness: internal/ops/browser_walk.go | w.tabs.active == w.tabs.own && w.page.session.blank(ctx) → true
// witness: internal/ops/browser_walk.go | 		if w.tabs.hold(ctx, w.run) { → 		if false {
// witness: internal/ops/browser_cdp.go | 	if world == 0 || world != p.world || p.module != "" { → 	if p.module != "" {
// witness: internal/ops/browser_cdp.go | 	p.world, p.module, p.lostScript = world, "", "" → 	p.world = world
func TestBrowserPage_BPModule_AWaitOnAPageWhoseCodeDidNotLoadEndsEarly(t *testing.T) {
	fault := func(at time.Duration) moduleEvent { return moduleEvent{at, moduleFault} }
	lost := func(at time.Duration) moduleEvent { return moduleEvent{at, moduleRequestLost} }
	reloads := moduleEvent{time.Second, func(world int) map[string]any { return moduleWorld(world+1, "t2") }}
	frame := moduleEvent{0, func(int) map[string]any { return moduleWorld(9, "inner") }}
	frameFault := moduleEvent{0, func(int) map[string]any { return moduleFault(9) }}
	for _, tc := range []struct {
		name   string
		events []moduleEvent
		paints time.Duration
		shows  time.Duration
		passes bool
		kind   string
		within time.Duration
	}{
		{"both openings lose the module at once", []moduleEvent{lost(0), fault(0)}, moduleNever, moduleNever, false, ErrorKindPageNotLoaded, 5 * time.Second},
		{"both openings lose the module while the wait runs", []moduleEvent{lost(8 * time.Second), fault(9 * time.Second)}, moduleNever, moduleNever, false, ErrorKindPageNotLoaded, 25 * time.Second},
		{"the page reloads itself and loads", []moduleEvent{fault(0), reloads}, 19 * time.Second, 20 * time.Second, true, "", 22 * time.Second},
		{"what it waits for shows all the same", []moduleEvent{fault(0)}, time.Second, time.Second, true, "", 2 * time.Second},
		{"a frame inside the page lost the module", []moduleEvent{frame, frameFault}, moduleNever, 20 * time.Second, true, "", 22 * time.Second},
		{"a page that works without the part it lost", []moduleEvent{fault(0)}, 0, 9 * time.Second, true, "", 10 * time.Second},
		{"a page that opens a popup while it is blank", []moduleEvent{{at: time.Second}}, 5 * time.Second, 9 * time.Second, true, "", 10 * time.Second},
		{"a healthy slow page", nil, 49 * time.Second, 50 * time.Second, true, "", 52 * time.Second},
		{"a healthy page that never shows it", nil, 10 * time.Second, moduleNever, false, "", 60 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				wait := []string{"wait", "--text", "Ready", "--timeout", "60000"}
				walk := walkModulePage(t, []moduleOpening{{tc.events, tc.paints, tc.shows}}, false, wait, []string{"click", "#next"})
				waited := walk.step(t, wait...)
				if waited.Success != tc.passes || waited.ErrorKind != tc.kind || walk.took > tc.within {
					t.Fatalf("wait = %+v after %v; want success %t, kind %q within %v", waited, walk.took, tc.passes, tc.kind, tc.within)
				}
				if whole := walk.ran.ranIn(wait...) != ""; whole != (tc.paints == 0) {
					t.Errorf("the wait was asked whole = %t on a page that painted after %v", whole, tc.paints)
				}
				if ran := walk.ran.ranIn("click", "#next") != ""; ran != tc.passes {
					t.Errorf("the next step ran = %t, want %t", ran, tc.passes)
				}
				if again := walk.opened > 1; again != (tc.kind != "") {
					t.Errorf("the page was opened again = %t, want it for a lost module alone", again)
				}
				switch {
				case tc.kind != "":
					if !strings.Contains(waited.Note, "src/page.tsx") || !strings.Contains(waited.Note, "net::ERR_FAILED") {
						t.Errorf("note = %q, want the module and why the browser lost it", waited.Note)
					}
				case !tc.passes:
					if waited.Error == nil || *waited.Error != "Wait timed out after 60000ms" || walk.took != 60*time.Second {
						t.Errorf("error = %v after %v, want the wait's own whole time", waited.Error, walk.took)
					}
				}
			})
		})
	}
}

// BP-REOPEN — a Mate made 15 browser calls for one picture of a page whose
// modules its cold dev server dropped, and opened the page itself each time.
// non-parallel: the existing fake DevTools connection replaces browserCDPDial.
// witness: internal/ops/browser_walk.go | 			if w.reopen(ctx) { → 			if false {
// witness: internal/ops/browser_walk.go | 	if w.reopened || w.acted { → 	if w.reopened {
// witness: internal/ops/browser_walk.go | 	if w.reopened || w.acted { → 	if w.acted {
// witness: internal/ops/browser_walk.go | !w.page.session.blank(ctx) || !w.reopen(ctx) { → !w.page.session.blank(ctx) || true {
// witness: internal/ops/browser_cdp.go | 	p.world, p.module, p.lostScript, p.fault = 0, "", "", "" → 	p.world, p.module, p.lostScript = 0, "", ""
func TestBrowserPage_BPReopen_APageWhoseCodeDidNotLoadIsOpenedOnceMore(t *testing.T) {
	lost := moduleOpening{[]moduleEvent{{0, moduleRequestLost}, {0, moduleFault}}, moduleNever, moduleNever}
	loads := moduleOpening{nil, time.Second, time.Second}
	unready := moduleOpening{nil, time.Second, moduleNever}
	wait := []string{"wait", "--text", "Ready", "--timeout", "10000"}
	picture := []string{"screenshot", "page.png"}
	for _, tc := range []struct {
		name      string
		openings  []moduleOpening
		paintWait bool
		commands  [][]string
		opened    int
		// err and note are what the wait says, "" for a wait that passes.
		err, note string
		within    time.Duration
	}{
		{"the second opening loads", []moduleOpening{lost, loads}, false, [][]string{{"set", "viewport", "800", "600"}, wait}, 2, "", "", 4 * time.Second},
		{"the second opening loses it too", []moduleOpening{lost}, false, [][]string{wait}, 2, "zcp opened the page twice", "src/page.tsx", 5 * time.Second},
		{"a step before it may have acted", []moduleOpening{lost, loads}, false, [][]string{{"press", "Enter"}, wait}, 1, "Open it again in a new call", "src/page.tsx", 3 * time.Second},
		{"a picture alone", []moduleOpening{lost, loads}, true, [][]string{picture}, 2, "", "", 7 * time.Second},
		{"the second opening fails for another reason", []moduleOpening{lost, unready}, false, [][]string{wait}, 2, "Wait timed out", "", 11 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				walk := walkModulePage(t, tc.openings, tc.paintWait, tc.commands...)
				if walk.opened != tc.opened || walk.took > tc.within {
					t.Fatalf("opened %d times in %v, want %d within %v", walk.opened, walk.took, tc.opened, tc.within)
				}
				last := walk.step(t, tc.commands[len(tc.commands)-1]...)
				said := ""
				if last.Error != nil {
					said = *last.Error
				}
				if last.Success != (tc.err == "") || !strings.Contains(said, tc.err) || !strings.Contains(last.Note, tc.note) || tc.note == "" && last.Note != "" {
					t.Errorf("last step = %+v (%s), want error %q, note %q", last, said, tc.err, tc.note)
				}
				open := walk.step(t, "open", "https://example.invalid/")
				if told := strings.Contains(open.Note, "opened it once more"); told != (tc.opened > 1) {
					t.Errorf("the open's note = %q, want the second opening told = %t", open.Note, tc.opened > 1)
				}
			})
		})
	}
}

// BP-FILES — a dev server sends every module as a request of its own, and a
// page of hundreds opens only sometimes at its public address: a design page of
// Mate's web opened 3 times of 11 and no error named why.
// non-parallel: the existing fake DevTools connection replaces browserCDPDial.
// witness: internal/ops/browser_cdp.go | 	if total <= browserScriptsMany { → 	if total < browserScriptsMany {
// witness: internal/ops/browser_cdp.go | event.Type == browserScript && (!event.Response.Cached || → event.Type == browserScript && (true ||
// witness: internal/ops/browser_cdp.go | strings.EqualFold(name, "Cache-Control") && strings.Contains(value, "immutable") → strings.EqualFold(name, "Cache-Control") && strings.Contains(value, "no-store")
// witness: internal/ops/browser_cdp.go | != p.origin || strings.HasPrefix(folder, browserLibraries+".") { → != p.origin {
// witness: internal/ops/browser_cdp.go | 	if script.Scheme+"://"+script.Host != p.origin || → 	if p.origin == "" ||
// witness: internal/ops/browser_cdp.go | 	p.origin, p.scripts = origin, nil → 	p.origin = origin
// witness: internal/ops/browser_cdp.go | 	if at := strings.LastIndex(path, browserLibraries); at >= 0 { → 	if at := strings.Index(path, browserLibraries); at >= 0 {
func TestBrowserPage_BPFiles_APageOfHundredsOfScriptsSaysHowManyAndWhere(t *testing.T) {
	type scripts struct {
		of     int
		from   string
		path   string
		cached bool
		kept   string
	}
	const reload, server = -1, "https://web-1-5173.prg1.zerops.app"
	const library = "/@fs/var/www/node_modules/.pnpm/lucide-react@1.95.0/node_modules/lucide-react/dist/icon"
	for _, tc := range []struct {
		name string
		came []scripts
		want string
	}{
		{"a library as its source", []scripts{{of: 299, path: library}, {of: 2, path: "/src/App.tsx"}}, "301 scripts one by one, 299 of them from /node_modules/lucide-react."},
		{"a library in a scope", []scripts{{of: 301, path: "/node_modules/@acme/ui/dist/index.js"}}, "301 scripts one by one, 301 of them from /node_modules/@acme/ui."},
		{"a workspace package", []scripts{{of: 200, path: "/@fs/var/www/packages/ui/src/a.tsx"}, {of: 101, path: "/src/a.tsx"}}, "301 scripts one by one, 200 of them from /@fs/var/www/packages/ui/src."},
		{"300 scripts", []scripts{{of: 300, path: "/src/a.tsx"}}, ""},
		{"a library the browser kept", []scripts{{of: 301, path: library, cached: true, kept: "max-age=31536000,immutable"}}, "301 scripts one by one, 301 of them from /node_modules/lucide-react."},
		{"scripts out of a web bundle", []scripts{{of: 1000, path: "/src/a.tsx", cached: true}, {of: 30, path: "/src/b.tsx"}}, ""},
		{"pre-bundled dependencies", []scripts{{of: 301, path: "/node_modules/.vite/deps/a.js", kept: "max-age=31536000,immutable"}, {of: 100, path: "/src/a.tsx", kept: "no-cache"}}, ""},
		{"a page that carries its modules", []scripts{{of: 1800, from: "blob:" + server, path: "/0b1ff1ab-5b2c-4f1e-9d51-7f7c1b1f3c0a"}, {of: 30, path: "/src/a.tsx"}}, ""},
		{"another server's modules", []scripts{{of: 301, from: "https://esm.example", path: "/react/index.mjs"}, {of: 30, path: "/src/a.tsx"}}, ""},
		{"a page opened twice", []scripts{{of: 200, path: "/src/a.tsx"}, {of: reload}, {of: 200, path: "/src/a.tsx"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				chrome := newFakeChrome().dialedBy(t)
				chrome.pages["t2"] = "about:blank"
				b := &tabsBrowser{tabs: []string{"t1", "t2"}, active: "t2"}
				run := func(ctx context.Context, args []string) (string, string, error) {
					if slices.Equal(args, []string{"get", "cdp-url"}) {
						return `{"success":true,"data":{"cdpUrl":"ws://127.0.0.1/devtools/browser/test"}}`, "", nil
					}
					if slices.Equal(args, browserPaintWait) {
						for i, s := range tc.came {
							if i == 0 || s.of == reload {
								chrome.send(map[string]any{"method": "Runtime.executionContextsCleared", "sessionId": "S1-t2", "params": map[string]any{}})
								chrome.send(map[string]any{"method": "Runtime.executionContextCreated", "sessionId": "S1-t2", "params": map[string]any{
									"context": map[string]any{"id": i + 1, "origin": server, "auxData": map[string]any{"isDefault": true, "frameId": "t2"}}}})
							}
							for range s.of {
								chrome.send(map[string]any{"method": "Network.responseReceived", "sessionId": "S1-t2", "params": map[string]any{"type": "Script",
									"response": map[string]any{"status": 200, "url": cmp.Or(s.from, server) + s.path + "?t=1", "fromDiskCache": s.cached, "headers": map[string]any{"cache-control": s.kept}}}})
							}
							synctest.Wait()
						}
					}
					return b.run(ctx, args)
				}
				steps, caller, _ := buildCanonicalBatch(server+"/", nil, "", false)
				out, _, _, err := runCallSteps(t.Context(), steps, run, caller)
				if err != nil {
					t.Fatalf("walk: %v", err)
				}
				var got []BrowserStepResult
				if err := json.Unmarshal([]byte(out), &got); err != nil {
					t.Fatalf("steps = %s (%v)", out, err)
				}
				note := got[slices.IndexFunc(got, func(s BrowserStepResult) bool { return isCommand(s.Command, browserCmdOpen) })].Note
				if tc.want == "" && note != "" {
					t.Errorf("note = %q, want none", note)
				}
				if !strings.Contains(note, tc.want) || tc.want != "" && !strings.Contains(note, "zerops://themes/dev-servers") {
					t.Errorf("note = %q, want %q and where its mend is", note, tc.want)
				}
			})
		})
	}
}

// BP-DRAWN — three builders spent about 15 minutes finding out that a page of
// theirs drew one frame a second; the cut call told them to ask for more time.
// non-parallel: the existing fake DevTools connection replaces browserCDPDial.
// witness: internal/ops/browser_cdp.go | 	if drawn < browserDrawnLong || drawn < walked/2 { → 	if drawn < walked/2 {
// witness: internal/ops/browser_cdp.go | 	if drawn < browserDrawnLong || drawn < walked/2 { → 	if drawn < browserDrawnLong {
// witness: internal/ops/browser_cdp.go | 	if drawn >= p.drawn { → 	if true {
// witness: internal/ops/browser_cdp.go | 	if p.drawn == browserUnread { → 	if false {
// witness: internal/ops/browser_cdp.go | context.WithTimeout(context.WithoutCancel(ctx), browserDrawnRead) → context.WithTimeout(ctx, browserDrawnRead)
// witness: internal/ops/browser.go | strings.Contains(s.Note, browserDrawn) → false
func TestBrowserPage_BPDrawn_APageChromeDrawsSlowlySaysSo(t *testing.T) {
	const unread = -1.0
	for _, tc := range []struct {
		name string
		// before and after are the GPU process's CPU seconds at the open and at
		// the walk's end, took how long the page keeps the call.
		before, after float64
		took          time.Duration
		cut           bool
		want          string
	}{
		{name: "a WebGL page", before: 5, after: 39, took: 55 * time.Second, want: "34 s of CPU time in 55 s"},
		{name: "a WebGL page that outlasts the call", before: 5, after: 90, took: time.Hour, cut: true, want: "85 s of CPU time in 120 s"},
		{name: "drawing that is a third of the call", before: 5, after: 25, took: 60 * time.Second},
		{name: "a short call", before: 5, after: 13, took: 8 * time.Second},
		{name: "the drawing process started again", before: 40, after: 30, took: 50 * time.Second, want: "30 s of CPU time in 50 s"},
		{name: "not read at the open", before: unread, after: 90, took: 55 * time.Second},
		{name: "not read at the end", before: 5, after: unread, took: 55 * time.Second},
		{name: "not read at the end of a cut call", before: 5, after: unread, took: time.Hour, cut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				chrome := newFakeChrome().dialedBy(t)
				chrome.pages["t2"] = "about:blank"
				reads := 0
				chrome.drawn = func() (float64, bool) {
					reads++
					seconds := tc.before
					if reads > 1 {
						seconds = tc.after
					}
					return seconds, seconds != unread
				}
				b := &tabsBrowser{tabs: []string{"t1", "t2"}, active: "t2"}
				run := func(ctx context.Context, args []string) (string, string, error) {
					if slices.Equal(args, []string{"get", "cdp-url"}) {
						return `{"success":true,"data":{"cdpUrl":"ws://127.0.0.1/devtools/browser/test"}}`, "", nil
					}
					if slices.Equal(args, browserPaintWait) {
						select {
						case <-ctx.Done():
							return "", "", ctx.Err()
						case <-time.After(tc.took):
						}
					}
					return b.run(ctx, args)
				}
				const limit = 120 * time.Second
				ctx, cancel := context.WithTimeout(t.Context(), limit)
				defer cancel()
				steps, caller, _ := buildCanonicalBatch("https://example.invalid/", nil, "", false)
				out, _, _, err := runCallSteps(ctx, steps, run, caller)
				if errors.Is(err, context.DeadlineExceeded) != tc.cut {
					t.Fatalf("walk: %v, want a cut call: %v", err, tc.cut)
				}
				var result BrowserBatchResult
				_, _ = classifyRunResult(&result, out, "", err, limit)
				at := slices.IndexFunc(result.Steps, func(s BrowserStepResult) bool { return isCommand(s.Command, browserCmdOpen) })
				if at < 0 {
					t.Fatalf("no open in %s", out)
				}
				note := result.Steps[at].Note
				if (note != "") != (tc.want != "") || !strings.Contains(note, tc.want) {
					t.Errorf("note = %q, want %q", note, tc.want)
				}
				if more := strings.Contains(result.Message, "raise timeoutSeconds"); tc.cut && more != (tc.want == "") {
					t.Errorf("message = %q, want more time advised only without a slow drawing", result.Message)
				}
			})
		})
	}
}

// BP-MOUSE — an agent handed hover styles over unseen five times, because its
// browser matched no `hover: hover`; the person corrected their look twice.
// witness: internal/ops/browser_warm.go | const browserWholeArgs = "v0.39.2" → const browserWholeArgs = "v0.39.1"
// witness: internal/ops/browser_warm.go | --blink-settings=primaryHoverType=2" → --blink-settings=primaryHoverType=1"
// witness: internal/ops/browser_warm.go | 	return args + ",availableHoverTypes=2, → 	return args + ",
func TestBrowserPage_BPMouse_AContainersBrowserSaysItHasAMouse(t *testing.T) {
	t.Parallel()
	const hovers = "--disable-back-forward-cache," + browserDrawArgs + ",--blink-settings=primaryHoverType=2"
	const mouse = hovers + ",availableHoverTypes=2,primaryPointerType=4,availablePointerTypes=4"
	for _, tc := range []struct{ name, version, want string }{
		{"today's", "agent-browser 0.45.1\n", mouse},
		{"the first that keeps a flag whole", "agent-browser 0.39.2\n", mouse},
		{"the last that splits a flag", "agent-browser 0.39.1\n", hovers},
		{"an answer that names no version", "agent-browser\n", hovers},
		{"an empty answer", "", hovers},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if env := browserEnv("/home/zerops", "/usr/bin", tc.version); !slices.Contains(env, "AGENT_BROWSER_ARGS="+tc.want) {
				t.Errorf("env = %v, want %q", env, tc.want)
			}
		})
	}
}

// BP-MESA — a 3D game's visit took 31 to 34 s of a crew's time, half of it drawing.
// witness: internal/ops/browser_warm.go | --use-angle=gl-egl → --use-angle=swiftshader
// witness: internal/ops/browser_warm.go | 		"LIBGL_ALWAYS_SOFTWARE=1", → 		"LIBGL_ALWAYS_SOFTWARE=0",
// witness: internal/ops/browser_warm.go | --disable-gpu-rasterization, →
// witness: internal/ops/browser_warm.go | limitWebglMaxTextureSizeTo8192 → limitWebglMaxTextureSizeTo16384
func TestBrowserPage_BPMesa_OnlyThreeDContentIsDrawnWithMesa(t *testing.T) {
	t.Parallel()
	env := browserEnv("/home/zerops", "/usr/bin", "agent-browser 0.45.1")
	at := slices.IndexFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "AGENT_BROWSER_ARGS=") })
	if at < 0 {
		t.Fatalf("env = %v, want Chrome's flags", env)
	}
	flags := strings.Split(strings.TrimPrefix(env[at], "AGENT_BROWSER_ARGS="), ",")
	for _, want := range []string{"--use-gl=angle", "--use-angle=gl-egl", "--ignore-gpu-blocklist",
		"--disable-gpu-compositing", "--disable-gpu-rasterization", "--disable-accelerated-2d-canvas",
		"--enable-angle-features=limitWebglMaxTextureSizeTo8192"} {
		if !slices.Contains(flags, want) {
			t.Errorf("flags = %q, want %q", flags, want)
		}
	}
	for _, want := range []string{"LIBGL_ALWAYS_SOFTWARE=1", "EGL_PLATFORM=surfaceless"} {
		if !slices.Contains(env, want) {
			t.Errorf("env = %q, want %q", env, want)
		}
	}
}

// BP-TURNS — a wait zcp may end early is asked in turns; any other command, and a wait
// for something the daemon hears only while it listens, is asked whole.
// witness: internal/ops/browser_args.go | err == nil && !target { → err == nil && target {
func TestBrowserPage_BPTurns_OnlyAWaitThatPollsThePageIsAskedInTurns(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		cmd   []string
		whole time.Duration
		turn  []string
	}{
		{[]string{"wait", "#a"}, 25 * time.Second, []string{"wait", "#a", "--timeout", "2000"}},
		{[]string{"wait", "--timeout", "90000", "--text", "42"}, 90 * time.Second, []string{"wait", "--timeout", "2000", "--text", "42"}},
		{[]string{"wait", "--fn", "window.ok", "--timeout", "9000"}, 9 * time.Second, []string{"wait", "--fn", "window.ok", "--timeout", "2000"}},
		{[]string{"wait", "500"}, 0, nil},
		{[]string{"wait", "--load", "networkidle"}, 0, nil},
		{[]string{"wait", "--url", "**/done", "--timeout", "9000"}, 0, nil},
		{[]string{"wait", "--download"}, 0, nil},
		{[]string{"wait"}, 0, nil},
		{[]string{"click", "#a"}, 0, nil},
	} {
		whole, turnOf := browserPollingWait(tc.cmd)
		if whole != tc.whole {
			t.Errorf("%q polls %v, want %v", tc.cmd, whole, tc.whole)
			continue
		}
		if whole > 0 && !slices.Equal(turnOf(2*time.Second), tc.turn) {
			t.Errorf("a turn of %q = %q, want %q", tc.cmd, turnOf(2*time.Second), tc.turn)
		}
	}
}
