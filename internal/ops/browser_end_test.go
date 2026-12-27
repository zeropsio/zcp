package ops

import (
	"context"
	"strings"
	"testing"
)

func unansweredTabList(context.Context, []string) (string, string, error) {
	return noResponse, "", nil
}

// witness: internal/ops/browser.go | result.BrowserRecycled = end.state == browserRecycled → result.BrowserRecycled = result.partialWalk
// non-parallel: swaps the browser runner and call log
func TestBrowserBatch_BQEnd_ReportsHowTheBrowserTurnEnded(t *testing.T) {
	const url = "https://example.com/"
	for _, tc := range []struct {
		name, isolation string
		cleanup         browserStepExec
		runErr, stopErr error
		stops           int
		recycled        bool
		handBack        string
	}{
		{"cleanup failed", "tab", unansweredTabList, nil, nil, 1, true, "recycled"},
		{"clean", "tab", nil, nil, nil, 0, false, "warm"},
		{"clean fresh context", "fresh-context", nil, nil, nil, 1, false, "stopped"},
		{"cut fresh context", "fresh-context", nil, context.DeadlineExceeded, nil, 1, true, "recycled"},
		{"stop failed after cleanup", "new-browser", unansweredTabList, nil, context.DeadlineExceeded, 1, false, "failed"},
		{"stop failed after cut", "tab", nil, context.DeadlineExceeded, context.DeadlineExceeded, 1, false, "failed"},
		{"fresh stop failed", "fresh-context", nil, nil, context.DeadlineExceeded, 1, false, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeBrowserRunner{runStdout: makeRenderStdout(t, url, "ready", nil), cleanup: tc.cleanup, runErr: tc.runErr, stopErr: tc.stopErr}
			defer OverrideBrowserRunnerForTest(runner)()
			var line string
			defer OverrideBrowserCallLogForTest(func(s string) { line = s })()
			keep := tc.runErr != nil && tc.isolation == "tab"
			result, err := BrowserBatch(t.Context(), BrowserBatchInput{URL: url, Isolation: tc.isolation, Keep: keep})
			if err != nil {
				t.Fatal(err)
			}
			if runner.recycles() != tc.stops || result.BrowserRecycled != tc.recycled || !strings.Contains(line, "handBack="+tc.handBack+" ") {
				t.Errorf("stops=%d browserRecycled=%v log=%s", runner.recycles(), result.BrowserRecycled, line)
			}
			if keep && tc.stopErr != nil && result.NotKept != browserKeepFailed {
				t.Errorf("unconfirmed stop reported %q", result.NotKept)
			}
			if tc.runErr != nil && (strings.Contains(result.Message, "The browser is recycled.") != tc.recycled || !strings.Contains(result.Message, browserCheckWhatTookEffect)) {
				t.Errorf("cut walk reported %q", result.Message)
			}
			if tc.cleanup != nil && !strings.Contains(line, "tab list") || tc.stopErr != nil && !strings.Contains(line, tc.stopErr.Error()) {
				t.Errorf("release failure missing from %s", line)
			}
		})
	}
}

// witness: internal/ops/verify_render.go | if result.partialWalk { → if result.BrowserRecycled {
// non-parallel: swaps the browser runner
func TestRenderHTTPRoot_BPRender_UsesOnlyTheCompletedWalk(t *testing.T) {
	const url = "https://example.com/"
	runner := &fakeBrowserRunner{runStdout: makeRenderStdout(t, url, "ready", nil), cleanup: unansweredTabList}
	defer OverrideBrowserRunnerForTest(runner)()
	if got := renderHTTPRoot(t.Context(), url); got.bodyText != "ready" {
		t.Errorf("completed walk lost its text after cleanup failed: %q", got.bodyText)
	}
	runner.runErr, runner.stopErr = context.DeadlineExceeded, context.DeadlineExceeded
	if got := renderHTTPRoot(t.Context(), url); got.bodyText != "" {
		t.Errorf("interrupted walk reported text after stop failed: %q", got.bodyText)
	}
}

// witness: internal/ops/browser.go | result.Page != "" && end.state != browserWarm → result.Page != "" && end.state == browserUnknown
// non-parallel: swaps the browser runner
func TestBrowserKeep_BKRelease_ARecycledBrowserLeavesNoPage(t *testing.T) {
	runner := &keepingRunner{walkRunner: walkRunner{exec: browserOn(new([][]string))}}
	runner.cleanup = unansweredTabList
	defer OverrideBrowserRunnerForTest(runner)()
	result, err := BrowserBatch(t.Context(), BrowserBatchInput{URL: "https://example.com/", Keep: true})
	if err != nil {
		t.Fatal(err)
	}
	if runner.kept != 1 || result.Page != "" || result.NotKept == "" {
		t.Errorf("kept=%d page=%q notKept=%q", runner.kept, result.Page, result.NotKept)
	}
}
