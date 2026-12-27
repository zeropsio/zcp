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

func (q *queueRunner) Acquire(context.Context, BrowserAsk) (BrowserTurn, error) {
	if q.err != nil {
		return BrowserTurn{Queue: q.queue, Why: q.why}, q.err
	}
	return BrowserTurn{Release: func(bool) BrowserEnd { return BrowserEnd{state: browserWarm} }, Fresh: q.fresh, Why: q.why, Queue: q.queue}, nil
}

func (*queueRunner) Run(context.Context, string, time.Duration, []bool) (string, string, bool, error) {
	return `[]`, "", false, nil
}

// witness: internal/ops/browser_queue.go | 		queue.saw(holder.CallID) → 		queue.saw("")
func TestBrowserQueue_BQWait_AQueuedCallSaysItsWaitAndWhoItWaitedBehind(t *testing.T) {
	call := filepath.Join(t.TempDir(), "default.call")
	synctest.Test(t, func(t *testing.T) {
		alone, err := waitBrowserTurn(context.Background(), browserQueueLimit, func() (bool, error) { return true, nil }, call)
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
			q, err := waitBrowserTurn(context.Background(), browserQueueLimit, func() (bool, error) { return !held.Load(), nil }, call)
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

// BQ-BUSY — three calls waited 100 s each for the browser and were told only
// that it was busy.
// witness: internal/ops/browser_queue.go | 		int(q.Waited.Seconds()), behind, holds) → 		0, behind, holds)
func TestBrowserQueue_BQBusy_ACallWhoseTurnDidNotComeSaysItStoodInAQueue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "default.call")
	synctest.Test(t, func(t *testing.T) {
		publish := func(id string) {
			if _, err := publishBrowserCall(path, BrowserCall{ID: id}, "", time.Now()); err != nil {
				t.Error(err)
			}
		}
		publish("toolu_first")
		time.AfterFunc(60*time.Second, func() { publish("toolu_second") })
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
		defer cancel()
		_, err := waitBrowserTurn(ctx, browserQueueLimit, func() (bool, error) { return false, nil }, path)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want the deadline", err)
		}
		for _, want := range []string{"busy", "queue 100 s", "behind at least 2 calls", "call toolu_second has held the browser for 40 s", "Nothing of this call ran"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want it to say %q", err, want)
			}
		}
		_, err = waitBrowserTurn(ctx, browserQueueLimit, func() (bool, error) { return false, nil }, path+".none")
		if err == nil || !strings.Contains(err.Error(), "another call holds the browser") {
			t.Errorf("error = %v, want a holder without an id called another call", err)
		}
	})
}

// turnRunner gets its turn through waitBrowserTurn once held passed, and keeps
// how much time its walk was given.
type turnRunner struct {
	held   time.Duration
	call   string
	left   time.Duration
	walked bool
}

func (*turnRunner) LookPath() (string, error) { return "/fake/agent-browser", nil }

func (r *turnRunner) Acquire(ctx context.Context, ask BrowserAsk) (BrowserTurn, error) {
	free := time.Now().Add(r.held)
	queue, err := waitBrowserTurn(ctx, ask.Queue, func() (bool, error) { return !time.Now().Before(free), nil }, r.call)
	return BrowserTurn{Release: func(bool) BrowserEnd { return BrowserEnd{state: browserWarm} }, Queue: queue}, err
}

func (r *turnRunner) Run(ctx context.Context, _ string, _ time.Duration, _ []bool) (string, string, bool, error) {
	deadline, _ := ctx.Deadline()
	r.left, r.walked = time.Until(deadline), true
	return `[]`, "", false, nil
}

// BQ-LIMIT — a call waited 99 s of its 120 s behind another builder's and was
// cut 21 s into its walk; two more waited 166 s and 233 s and never ran.
// witness: internal/ops/browser.go | acquireStart.Add(turn.Queue.Waited).Add(timeout) → acquireStart.Add(timeout)
// witness: internal/ops/browser.go | cmp.Or(input.Queue, browserQueueLimit) → cmp.Or(input.Queue, timeout)
// witness: internal/ops/verify_render.go | 		Queue:          browserRenderTimeoutSeconds * time.Second, → 		Queue:          0 * time.Second,
func TestBrowserQueue_BQLimit_ACallsOwnLimitStartsWithItsTurn(t *testing.T) {
	call := filepath.Join(t.TempDir(), "default.call")
	batch := func(ctx context.Context) error {
		_, err := BrowserBatch(ctx, BrowserBatchInput{URL: "https://example.com"})
		return err
	}
	for _, tc := range []struct {
		name string
		held time.Duration
		ask  func(ctx context.Context) error
		// left is what the walk is given, 0 for a call whose turn never came
		// after waited.
		left, waited time.Duration
	}{
		{name: "the browser is free", ask: batch, left: 120 * time.Second},
		{name: "freed after 99 s", held: 99 * time.Second, ask: batch, left: 120 * time.Second},
		{name: "freed after 233 s", held: 233 * time.Second, ask: batch, left: 120 * time.Second},
		{name: "never freed", held: time.Hour, ask: batch, waited: 300 * time.Second},
		{name: "never freed, a short call", held: time.Hour, waited: 300 * time.Second, ask: func(ctx context.Context) error {
			_, err := BrowserBatch(ctx, BrowserBatchInput{URL: "https://example.com", TimeoutSeconds: 10})
			return err
		}},
		{name: "never freed, a verify's look at the page", held: time.Hour, waited: 30 * time.Second, ask: func(ctx context.Context) error {
			_ = renderHTTPRoot(ctx, "https://example.com")
			return context.DeadlineExceeded
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runner := &turnRunner{held: tc.held, call: call}
				defer OverrideBrowserRunnerForTest(runner)()
				begun := time.Now()
				err := tc.ask(t.Context())
				if runner.left != tc.left || runner.walked != (tc.left > 0) {
					t.Errorf("the walk ran: %v, with %v, want %v", runner.walked, runner.left, tc.left)
				}
				if tc.left > 0 {
					if err != nil {
						t.Errorf("err = %v", err)
					}
					return
				}
				if waited := time.Since(begun); waited != tc.waited || !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("gave up after %v with %v, want %v and the queue's limit", waited, err, tc.waited)
				}
			})
		})
	}
}

// witness: internal/ops/browser.go | 	record.HandBack = end.handBack(result.Page != "") → 	record.HandBack = ""
// witness: internal/ops/browser.go | 	record.Queued, record.Behind, record.Why = turn.Queue.Waited, len(turn.Queue.Behind), turn.Why → 	record.Queued, record.Behind, record.Why = 0, 0, ""
// witness: internal/ops/browser.go | 	case b >= 1<<62: → 	case b == 0 || b >= 1<<62:
// witness: internal/ops/browser.go | 	brake := high → 	brake := maxB
func TestBrowserQueue_BQLog_EveryCallWritesOneLineOfWhereItsTimeWent(t *testing.T) {
	line := browserCallRecord{
		Call: "toolu_1", Isolation: BrowserIsolationTab, Queued: 3 * time.Second, Behind: 1, Acquire: 5500 * time.Millisecond,
		Fresh: true, Why: "no browser was running", FreeBefore: 930 << 20, CeilingBefore: 2048 << 20,
		Walk: 9 * time.Second, Times: browserStepTimes{Open: 5 * time.Second, Wait: 2 * time.Second, Question: time.Second, Picture: 800 * time.Millisecond, Other: 200 * time.Millisecond}, Steps: 7, FailedSteps: 1, HandBack: "warm", Release: 200 * time.Millisecond,
	}.line()
	for _, want := range []string{"call=toolu_1", "isolation=tab", "queuedMs=3000", "behind=1", "acquireMs=5500", `acquire=fresh "no browser was running"`,
		"freeBefore=930MiB", "ceiling=2048MiB", "walkMs=9000", "openMs=5000 waitMs=2000 questionMs=1000 pictureMs=800 otherMs=200", "steps=7", "failedSteps=1", "handBack=warm", "releaseMs=200"} {
		if !strings.Contains(line, want) {
			t.Errorf("line %q lacks %q", line, want)
		}
	}
	const mib = 1 << 20
	for _, tc := range []struct {
		name                string
		high, maxB, current int64
		want                int64
	}{
		{name: "below the brake, not the ceiling", high: 1024 * mib, maxB: 2048 * mib, current: 800 * mib, want: 224 * mib},
		{name: "over the brake", high: 1024 * mib, maxB: 2048 * mib, current: 1100 * mib, want: 0},
		{name: "no brake before the first grant change", high: 0, maxB: 2048 * mib, current: 800 * mib, want: 1248 * mib},
		{name: "unbounded", high: 0, maxB: 0, current: 800 * mib, want: 1 << 62},
	} {
		if got := freeBelowBrake(tc.high, tc.maxB, tc.current); got != tc.want {
			t.Errorf("%s: free = %d MiB, want %d MiB", tc.name, got/mib, tc.want/mib)
		}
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

// BQ-TIMES — why a crew's visits took 42 s could be read only out of people's conversations.
// witness: internal/ops/browser_walk.go | 		addBrowserStepTime(ctx, step, time.Since(begun)) → 		addBrowserStepTime(ctx, step, time.Since(begun)/2)
// witness: internal/ops/browser_call.go | || slices.Equal(step, browserPaintWait): → || slices.Equal(step, browserDefaultViewport):
// non-parallel: swaps the package's browser runner and call log
func TestBrowserQueue_BQTimes_TheTimeOfEachKindOfStepAndNoAddress(t *testing.T) {
	// The 700 ms question the walk asks after the open is part of the open.
	took := map[string]time.Duration{"open": 3 * time.Second, "wait": 2 * time.Second, "eval": 700 * time.Millisecond, "get": 300 * time.Millisecond,
		"screenshot": 400 * time.Millisecond, "click": 50 * time.Millisecond}
	for _, tc := range []struct {
		name string
		last []string
		want string
	}{
		{"a whole walk", []string{"click", "#secret-button"}, "openMs=5700 waitMs=2000 questionMs=1000 pictureMs=400 otherMs=50 "},
		{"a wait the call's limit cut", []string{"wait", "--text", "never"}, "openMs=5700 waitMs=53300 questionMs=1000 pictureMs=0 otherMs=0 "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				run := func(ctx context.Context, args []string) (string, string, error) {
					d := took[args[0]]
					if slices.Contains(args, "never") {
						d = time.Hour
					}
					select {
					case <-ctx.Done():
						return "", "", ctx.Err()
					case <-time.After(d):
						return `{"success":true,"data":null,"error":null}`, "", nil
					}
				}
				var lines []string
				defer OverrideBrowserCallLogForTest(func(l string) { lines = append(lines, l) })()
				defer OverrideBrowserRunnerForTest(&walkRunner{exec: run})()
				_, err := BrowserBatch(t.Context(), BrowserBatchInput{URL: "https://shop.example.com/cart", TimeoutSeconds: 60, Screenshot: true,
					Commands: [][]string{{"wait", "#cart"}, {"eval", "document.title"}, {"get", "text", "#cart"}, tc.last}})
				if err != nil || len(lines) != 1 {
					t.Fatalf("lines = %q, err = %v", lines, err)
				}
				if !strings.Contains(lines[0], tc.want) {
					t.Errorf("line %q lacks %q", lines[0], tc.want)
				}
				for _, private := range []string{"shop.example", "cart", "secret-button", "title"} {
					if strings.Contains(lines[0], private) {
						t.Errorf("line %q names %q", lines[0], private)
					}
				}
			})
		})
	}
}
