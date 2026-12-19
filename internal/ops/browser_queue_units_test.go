package ops

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// queueRunner answers the turn its queue says, as the production runner does
// once its lock wait ends.
type queueRunner struct {
	queue BrowserQueue
	fresh bool
	why   string
	err   error
}

func (*queueRunner) LookPath() (string, error) { return "/fake/agent-browser", nil }

func (q *queueRunner) Acquire(context.Context, string) (BrowserTurn, error) {
	if q.err != nil {
		return BrowserTurn{Queue: q.queue, Why: q.why}, q.err
	}
	return BrowserTurn{Release: func(bool) (string, error) { return "", nil }, Fresh: q.fresh, Why: q.why, Queue: q.queue}, nil
}

func (*queueRunner) Run(context.Context, string, time.Duration, []bool) (string, string, bool, error) {
	return `[]`, "", false, nil
}

// witness: internal/ops/browser_queue.go | 		queue.saw(readBrowserCallID(callPath)) → 		queue.saw("")
func TestBrowserQueue_BQWait_AQueuedCallSaysItsWaitAndWhoItWaitedBehind(t *testing.T) {
	call := filepath.Join(t.TempDir(), "default.call")
	synctest.Test(t, func(t *testing.T) {
		alone, err := waitBrowserTurn(context.Background(), func() (bool, error) { return true, nil }, call)
		if err != nil || alone.Waited != 0 || alone.Behind != nil {
			t.Errorf("a call that took the browser at once: %+v, %v; want no wait", alone, err)
		}

		var held atomic.Bool
		held.Store(true)
		withdraw, err := publishBrowserCall(call, BrowserCall{ID: "toolu_first", Client: "claude-code"}, "", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		got := make(chan BrowserQueue, 1)
		go func() {
			q, err := waitBrowserTurn(context.Background(), func() (bool, error) { return !held.Load(), nil }, call)
			if err != nil {
				t.Errorf("queued call: %v", err)
			}
			got <- q
		}()
		// The holder lets go between two of the waiter's retries.
		const holding = 3*time.Second + browserLockPoll/2
		time.Sleep(holding)
		withdraw()
		held.Store(false)
		q := <-got
		if q.Waited < holding || q.Waited > holding+browserLockPoll {
			t.Errorf("waited %v, want the %v the call waited", q.Waited, holding)
		}
		if !slices.Equal(q.Behind, []string{"toolu_first"}) {
			t.Errorf("behind %v, want [toolu_first]", q.Behind)
		}

		defer OverrideBrowserRunnerForTest(&queueRunner{queue: q})()
		r, err := BrowserBatch(context.Background(), BrowserBatchInput{URL: "https://example.com"})
		if err != nil {
			t.Fatal(err)
		}
		if r.QueuedMs != q.Waited.Milliseconds() || !slices.Equal(r.QueuedBehind, q.Behind) {
			t.Errorf("result queuedMs %d, queuedBehind %v; want %d, %v", r.QueuedMs, r.QueuedBehind, q.Waited.Milliseconds(), q.Behind)
		}
	})
}

// witness: internal/ops/browser.go | 	record.HandBack = browserHandBack(reuse, isolation, err) → 	record.HandBack = ""
// witness: internal/ops/browser.go | 	record.Queued, record.Behind, record.Why = turn.Queue.Waited, len(turn.Queue.Behind), turn.Why → 	record.Queued, record.Behind, record.Why = 0, 0, ""
// witness: internal/ops/browser.go | 	case b >= 1<<62: → 	case b == 0 || b >= 1<<62:
// witness: internal/ops/browser.go | 	case before == 0 || after <= before: → 	case before == 0:
func TestBrowserQueue_BQLog_EveryCallWritesOneLineOfWhereItsTimeWent(t *testing.T) {
	line := browserCallRecord{
		Call: "toolu_1", Isolation: BrowserIsolationTab, Queued: 3 * time.Second, Behind: 1, Acquire: 5500 * time.Millisecond,
		Fresh: true, Why: "no browser was running", FreeBefore: 930 << 20, CeilingBefore: 2048 << 20, CeilingAfter: 4096 << 20,
		Grant: 4 * time.Second, Walk: 9 * time.Second, Steps: 7, FailedSteps: 1, HandBack: "warm", Release: 200 * time.Millisecond,
	}.line()
	for _, want := range []string{"call=toolu_1", "isolation=tab", "queuedMs=3000", "behind=1", "acquireMs=5500", `acquire=fresh "no browser was running"`,
		"freeBefore=930MiB", "ceiling=2048MiB", "grantMs=4000", "grant=+2048MiB", "walkMs=9000", "steps=7", "failedSteps=1", "handBack=warm", "releaseMs=200"} {
		if !strings.Contains(line, want) {
			t.Errorf("line %q lacks %q", line, want)
		}
	}
	if got := browserGrantBytes(2048<<20, 2048<<20); got != "none" {
		t.Errorf("grant on an unchanged ceiling = %q, want none", got)
	}
	if got := browserBytes(-1); got != "unknown" {
		t.Errorf("unread bytes = %q, want unknown", got)
	}
	if got := browserBytes(0); got != "0MiB" {
		t.Errorf("used-up memory = %q, want 0MiB", got)
	}

	for _, tc := range []struct {
		name   string
		runner *queueRunner
		want   []string
	}{
		{"fresh", &queueRunner{queue: BrowserQueue{Waited: 2 * time.Second, Behind: []string{"toolu_0"}}, fresh: true, why: "it idled 21m0s, past its idle exit"},
			[]string{"call=toolu_2", "queuedMs=2000", "behind=1", `acquire=fresh "it idled 21m0s, past its idle exit"`, "handBack=warm", "steps=0"}},
		{"reused", &queueRunner{}, []string{"call=toolu_2", "queuedMs=0", "acquire=reused", "handBack=warm"}},
		{"acquire failed", &queueRunner{err: errors.New("browser lock: busy"), queue: BrowserQueue{Waited: 4 * time.Second, Behind: []string{"toolu_0"}}},
			[]string{"call=toolu_2", "queuedMs=4000", "behind=1", `acquire=failed "browser lock: busy"`}},
		{"fresh start failed", &queueRunner{err: errors.New("chrome did not start"), why: "no browser was running"},
			[]string{`acquire=failed "chrome did not start" fresh "no browser was running"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lines []string
			defer OverrideBrowserCallLogForTest(func(l string) { lines = append(lines, l) })()
			defer OverrideBrowserRunnerForTest(tc.runner)()
			_, _ = BrowserBatch(context.Background(), BrowserBatchInput{URL: "https://example.com", Call: BrowserCall{ID: "toolu_2"}})
			if len(lines) != 1 {
				t.Fatalf("lines = %q, want one per call", lines)
			}
			for _, want := range tc.want {
				if !strings.Contains(lines[0], want) {
					t.Errorf("line %q lacks %q", lines[0], want)
				}
			}
		})
	}
}
