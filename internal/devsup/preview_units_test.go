package devsup

import (
	"bufio"
	"bytes"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// witness: internal/devsup/declaration.go | if ReservedPreviewPort(d.PreviewPortBase, s.Port) { → if !ReservedPreviewPort(d.PreviewPortBase, s.Port) {
func TestPreview_PVReserved_OnlyPoolCopiesExcludeReservedListeners(t *testing.T) {
	t.Parallel()
	decl := Declaration{PreviewPortBase: 4000, Servers: []Server{
		{Name: "web", Service: "webpool", Port: 3999},
		{Name: "extra", Service: "webpool", Port: 4002},
		{Name: "api", Service: "apipool", Port: 8080},
	}}
	for _, tc := range []struct {
		name        string
		pool        bool
		runnable    []Server
		reserved    []Server
		previewName string
	}{
		{name: "pool", pool: true, runnable: decl.Servers[:1], reserved: decl.Servers[1:2], previewName: "web"},
		{name: "classic service", runnable: decl.Servers[:2]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runnable, reserved := decl.RunnableForService("webpool", tc.pool)
			if !slices.Equal(runnable, tc.runnable) || !slices.Equal(reserved, tc.reserved) {
				t.Fatalf("runnable %v, reserved %v, want %v and %v", runnable, reserved, tc.runnable, tc.reserved)
			}
			preview, _ := PreviewServer(runnable)
			if preview.Name != tc.previewName {
				t.Errorf("Preview server = %q, want %q", preview.Name, tc.previewName)
			}
		})
	}
}

// witness: internal/devsup/declaration.go | port <= base+PoolContainerCeiling → port < base+PoolContainerCeiling
func TestPreview_PVReservedRun_ReservesEveryCopySlot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		base, port int
		reserved   bool
	}{
		{name: "before the first slot", base: 4000, port: 4000},
		{name: "the first slot", base: 4000, port: 4001, reserved: true},
		{name: "the last slot", base: 4000, port: 4010, reserved: true},
		{name: "after the last slot", base: 4000, port: 4011},
		{name: "pool without a forward", port: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := ReservedPreviewPort(tc.base, tc.port); got != tc.reserved {
				t.Errorf("reserved port %d at base %d = %t, want %t", tc.port, tc.base, got, tc.reserved)
			}
		})
	}
}

// witness: internal/devsup/preview.go | return !closed && listen != 0 && f.port > 0 → return !closed && listen != 0 && f.port > 0 && f.live
func TestPreview_PVForward_EveryStatusOfThePreviewServerIsForwarded(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		closed bool
		listen int
		facts  statusFacts
		want   bool
	}{
		{name: "before its first start", listen: 9002, facts: statusFacts{desired: DesiredRunning, port: 5173}, want: true},
		{name: "while it starts", listen: 9002, facts: statusFacts{desired: DesiredRunning, starting: true, port: 5173}, want: true},
		{name: "while it runs", listen: 9002, facts: statusFacts{desired: DesiredRunning, live: true, port: 5173, answered: true, accepts: true}, want: true},
		{name: "after an exit", listen: 9002, facts: statusFacts{desired: DesiredRunning, port: 5173, exited: true}, want: true},
		{name: "while stopped", listen: 9002, facts: statusFacts{desired: DesiredStopped, port: 5173, exited: true}, want: true},
		{name: "after the supervisor shut down", closed: true, listen: 9002, facts: statusFacts{desired: DesiredRunning, port: 5173}},
		{name: "a container without a preview port", facts: statusFacts{desired: DesiredRunning, live: true, port: 5173}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := previewForwarded(tt.closed, tt.listen, tt.facts); got != tt.want {
				t.Fatalf("preview forward listens = %v, want %v", got, tt.want)
			}
		})
	}
}

// witness: internal/devsup/state.go | case f.port > 0 && (!f.answered || !f.accepts): → case f.port > 0 && !f.accepts:
func TestPreview_PVAnswered_AcceptingIsNotRunningUntilTheHealthPathAnswered(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		facts statusFacts
		want  Status
	}{
		{name: "accepts, healthPath not answered yet", facts: statusFacts{desired: DesiredRunning, live: true, port: 5173, accepts: true}, want: StatusStarting},
		{name: "accepts and answered", facts: statusFacts{desired: DesiredRunning, live: true, port: 5173, accepts: true, answered: true}, want: StatusRunning},
		{name: "answered, port closed again", facts: statusFacts{desired: DesiredRunning, live: true, port: 5173, answered: true}, want: StatusStarting},
		{name: "a worker without a port", facts: statusFacts{desired: DesiredRunning, live: true}, want: StatusRunning},
		{name: "no group and no exit: being stopped or about to start", facts: statusFacts{desired: DesiredRunning, port: 5173, answered: true}, want: StatusStarting},
		{name: "exited", facts: statusFacts{desired: DesiredRunning, port: 5173, exited: true}, want: StatusCrashed},
		{name: "stopped", facts: statusFacts{desired: DesiredStopped, port: 5173, exited: true}, want: StatusStopped},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := deriveStatus(tt.facts); got != tt.want {
				t.Fatalf("status = %q, want %q", got, tt.want)
			}
		})
	}
}

// witness: internal/devsup/preview.go | if retryPending { → if !retryPending {
func TestPreview_PVPage_SaysWhetherSomethingWillStartTheServer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		status       Status
		retryPending bool
		want         previewKind
	}{
		{name: "running", status: StatusRunning, want: previewForward},
		{name: "starting", status: StatusStarting, want: previewHold},
		{name: "crashed, its one more start coming", status: StatusCrashed, retryPending: true, want: previewHold},
		{name: "crashed, nothing starts it", status: StatusCrashed, want: previewFinal},
		{name: "stopped", status: StatusStopped, want: previewFinal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := previewAnswer(tt.status, tt.retryPending); got != tt.want {
				t.Fatalf("answer = %d, want %d", got, tt.want)
			}
		})
	}
}

// witness: internal/devsup/preview.go | return now.kind == previewForward || pageID(now) != served → return now.kind != previewHold
func TestPreview_PVHold_TheHeldRequestReturnsOnceThePortWouldAnswerAnotherPage(t *testing.T) {
	t.Parallel()
	exit := &Exit{Code: 1, At: time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)}
	starting := previewView{kind: previewHold, name: "web", status: StatusStarting}
	restarting := previewView{kind: previewHold, name: "web", status: StatusStarting, reason: "a restart was asked for"}
	crashedAgain := previewView{kind: previewHold, name: "web", status: StatusCrashed, exit: exit}
	crashed := previewView{kind: previewFinal, name: "web", status: StatusCrashed, exit: exit}
	stopped := previewView{kind: previewFinal, name: "web", status: StatusStopped}
	running := previewView{kind: previewForward, name: "web", status: StatusRunning}
	tests := []struct {
		name         string
		served, now  previewView
		wantAnswered bool
	}{
		{name: "a stopped page while it stays stopped", served: stopped, now: stopped},
		{name: "a crashed page while nothing starts it", served: crashed, now: crashed},
		{name: "a starting page while it starts", served: starting, now: starting},
		{name: "a stopped page once the server is started again", served: stopped, now: starting, wantAnswered: true},
		{name: "a crashed page once the server runs", served: crashed, now: running, wantAnswered: true},
		{name: "a starting page once the server runs", served: starting, now: running, wantAnswered: true},
		{name: "a starting page once the server crashed for good", served: starting, now: crashed, wantAnswered: true},
		{name: "a starting page once the server crashed and starts once more", served: starting, now: crashedAgain, wantAnswered: true},
		{name: "a starting page once the start is a restart", served: starting, now: restarting, wantAnswered: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := holdDone(pageID(tt.served), tt.now); got != tt.wantAnswered {
				t.Fatalf("held request answered = %v, want %v", got, tt.wantAnswered)
			}
		})
	}
}

// witness: internal/devsup/preview.go | return reasonExited → return ""
func TestPreview_PVOnceMore_ThePreviewServerIsStartedOnceMoreAfterAnExit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                       string
		retry, startCrash, preview bool
		want                       string
	}{
		{name: "the preview server", preview: true, want: reasonExited},
		{name: "the preview server's one more start", retry: true, preview: true, want: ""},
		{name: "another server", want: ""},
		{name: "another server's start crash", startCrash: true, want: reasonRetry},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := onceMore(tt.retry, tt.startCrash, tt.preview); got != tt.want {
				t.Fatalf("one more start = %q, want %q", got, tt.want)
			}
		})
	}
}

// witness: internal/devsup/preview.go | view.kind == previewHold → view.kind == previewFinal
func TestPreview_PVMark_SaysWhetherTheServerIsComing(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		view previewView
		want string
	}{
		{"starting", previewView{kind: previewHold, status: StatusStarting}, "hold"},
		{"crashed with retry", previewView{kind: previewHold, status: StatusCrashed}, "hold"},
		{"crashed", previewView{kind: previewFinal, status: StatusCrashed}, "final"},
		{"stopped", previewView{kind: previewFinal, status: StatusStopped}, "final"},
	} {
		if got := pageMark(tt.view); got != tt.want {
			t.Errorf("%s: pageMark = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// A crashed server's page says how long ago it ended, never a clock time a
// person would read as their own zone's, and it stays the same page while
// the minutes pass, so it never reloads into itself.
// witness: internal/devsup/preview.go | 		return fmt.Sprintf("%d min ago", int(d/time.Minute)) → 		return time.Now().Add(-d).UTC().Format("15:04")
func TestPreview_PVAgo_AnExitIsSaidAsHowLongAgo(t *testing.T) {
	t.Parallel()
	for d, want := range map[time.Duration]string{
		20 * time.Second: "just now", 4 * time.Minute: "4 min ago", 3 * time.Hour: "3 h ago", 72 * time.Hour: "3 d ago",
	} {
		if got := AgoWords(d); got != want {
			t.Errorf("AgoWords(%s) = %q, want %q", d, got, want)
		}
	}
	now := time.Date(2026, 12, 16, 14, 25, 0, 0, time.UTC)
	view := previewView{kind: previewFinal, name: "web", status: StatusCrashed, exit: &Exit{Code: 1, At: now.Add(-4 * time.Minute)}}
	if _, says := pageText(view, now); !slices.Contains(says, "web exited with code 1 4 min ago.") {
		t.Errorf("page says %q, want the exit 4 min ago", says)
	}
	before := pageID(view)
	view.exit.At = view.exit.At.Add(-time.Hour)
	if pageID(view) != before {
		t.Error("the page's identity moved with the clock")
	}
}

// witness: internal/devsup/preview.go | 	if len(head) == 0 { → 	if len(head) < 0 {
func TestPreview_PVReply_OnlyARealReplyAnswersTheHealthPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		head string
		want reply
	}{
		{name: "the server ended the connection without a byte", head: "", want: replyNone},
		{name: "an app's own 503", head: "HTTP/1.1 503", want: replyReal},
		{name: "an HTTP 200", head: "HTTP/1.1 200", want: replyReal},
		{name: "an app's own 500", head: "HTTP/1.1 500", want: replyReal},
		{name: "an app's 404", head: "HTTP/1.0 404", want: replyReal},
		{name: "a reply cut short", head: "HTTP/1", want: replyReal},
		{name: "a server that speaks no HTTP", head: "SSH-2.0-Go", want: replyReal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := replyOf([]byte(tt.head)); got != tt.want {
				t.Fatalf("reply = %d, want %d", got, tt.want)
			}
		})
	}
}

// witness: internal/devsup/preview.go | 	if r == replyNone { → 	if r != replyNone {
func TestPreview_PVProbed_AHeldPageOpensAServerOnceItReplies(t *testing.T) {
	t.Parallel()
	running := previewView{kind: previewForward, name: "web", status: StatusRunning}
	tests := []struct {
		name string
		r    reply
		want previewKind
	}{
		{name: "refused, dropped or still compiling", r: replyNone, want: previewHold},
		{name: "the app answers", r: replyReal, want: previewForward},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := probedView(running, tt.r).kind; got != tt.want {
				t.Fatalf("answer = %d, want %d", got, tt.want)
			}
		})
	}
}

// witness: internal/devsup/preview.go | 	return true, err == nil && u.Path == HoldPath → 	return true, err == nil && u.Path != ""
func TestPreview_PVDropped_AnHTTPRequestTheServerDroppedGetsTheHoldingPage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		head   string
		isHTTP bool
		held   bool
	}{
		{name: "a page load", head: "GET / HTTP/1.1\r\n", isHTTP: true},
		{name: "a form post", head: "POST /a HTTP/1.1\r\n", isHTTP: true},
		{name: "a holding page's held request", head: "GET /.zcp-devsup/hold?page=1a2b HTTP/1.1\r\n", isHTTP: true, held: true},
		{name: "a held request cut before its target ends", head: "GET /.zcp-devsup/hold?pa", isHTTP: true},
		{name: "a request line cut before its space", head: "GE"},
		{name: "nothing sent"},
		{name: "a TLS hello", head: "\x16\x03\x01\x02\x00\x01\x00\x01"},
		{name: "another protocol", head: "PING x\r\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			isHTTP, held := relayedRequest([]byte(tt.head))
			if isHTTP != tt.isHTTP || held != tt.held {
				t.Fatalf("relayedRequest = %v %v, want %v %v", isHTTP, held, tt.isHTTP, tt.held)
			}
		})
	}
}

// witness: internal/devsup/preview.go | 		strings.IndexFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 { → 		false {
func TestPreview_PVPath_AHeldRequestProbesOnlyItsPagesOwnAddress(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "a page", raw: "/dashboard", want: "/dashboard"},
		{name: "a page with its query", raw: "/a?q=1&b=2", want: "/a?q=1&b=2"},
		{name: "none: the healthPath", raw: "", want: ""},
		{name: "another origin", raw: "https://example.com/", want: ""},
		{name: "a protocol-relative address", raw: "//example.com/x", want: ""},
		{name: "the held request itself", raw: HoldPath + "?page=1", want: ""},
		{name: "a line break that would add a header", raw: "/a\r\nX-Evil: 1", want: ""},
		{name: "a space that would end the target", raw: "/a?q=a b", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := heldPath(tt.raw); got != tt.want {
				t.Fatalf("heldPath(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}

// TestPreview_PVElapsed_AStartingPageSaysHowLongTheStartHasTaken: a page that
// says the server is starting — under way, or running and not yet replying —
// says how long its start has taken and counts on; a page about a crash or a
// stop says no time, and the time never changes the page's ID.
// witness: internal/devsup/preview.go | (v.status != StatusStarting && v.status != StatusRunning) { → (v.status != StatusStarting && v.status != StatusRunning && false) {
func TestPreview_PVElapsed_AStartingPageSaysHowLongTheStartHasTaken(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	began := now.Add(-245 * time.Second)
	exit := &Exit{Code: 1, At: now.Add(-time.Minute)}
	for _, tc := range []struct {
		name string
		v    previewView
		want string
	}{
		{name: "starting", v: previewView{kind: previewHold, name: "web", status: StatusStarting, startedAt: &began}, want: "4 min 5 s so far"},
		{name: "running, not replying yet", v: previewView{kind: previewHold, name: "web", status: StatusRunning, startedAt: &began}, want: "4 min 5 s so far"},
		{name: "crashed, one more start coming", v: previewView{kind: previewHold, name: "web", status: StatusCrashed, exit: exit, startedAt: &began}},
		{name: "stopped", v: previewView{kind: previewFinal, name: "web", status: StatusStopped, startedAt: &began}},
		{name: "never started", v: previewView{kind: previewHold, name: "web", status: StatusStarting}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			since, ok := startingFor(tc.v, now)
			if got := map[bool]string{true: elapsedText(since)}[ok]; got != tc.want {
				t.Fatalf("the page says %q, want %q", got, tc.want)
			}
		})
	}
	if got := elapsedText(40 * time.Second); got != "40 s so far" {
		t.Errorf("elapsedText(40 s) = %q, want %q", got, "40 s so far")
	}
	later := began.Add(-time.Hour)
	a := previewView{kind: previewHold, name: "web", status: StatusStarting, startedAt: &began}
	b := a
	b.startedAt = &later
	if pageID(a) != pageID(b) {
		t.Error("the page's ID changed with the start's time: the held request would reload it for the time alone")
	}
	if page := string(holdingPage(a)); !strings.Contains(page, "zcp-devsup-elapsed") {
		t.Error("the holding page of a starting server does not say how long it has taken")
	}
}

// witness: internal/devsup/preview.go | if len(words) > 0 && strings.EqualFold(words[0], "frame-ancestors") { → if len(words) > 0 && words[0] == "x" {
func TestPreview_PVFraming_AnHTMLAnswerThatLimitsFramingIsRecorded(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	h := http.Header{}
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Add("Content-Security-Policy", "default-src 'self'; Frame-Ancestors 'self'  https://mate.zerops.io")
	h.Add("Content-Security-Policy", "frame-ancestors")
	h.Set("Content-Security-Policy-Report-Only", "frame-ancestors 'none'")
	h.Set("X-Frame-Options", "SAMEORIGIN")
	fr, ok := framingOf(h, at)
	want := Framing{XFrameOptions: "SAMEORIGIN", FrameAncestors: []string{"'self' https://mate.zerops.io", ""}, At: at}
	if !ok || !reflect.DeepEqual(fr, want) {
		t.Fatalf("framingOf = %+v %v, want %+v", fr, ok, want)
	}
	h.Set("Content-Type", "application/javascript")
	if _, ok := framingOf(h, at); ok {
		t.Error("a script's framing headers were recorded")
	}
	plain := http.Header{}
	plain.Set("Content-Type", "text/html")
	if _, ok := framingOf(plain, at); ok {
		t.Error("an HTML answer that limits nothing was recorded")
	}
}

// witness: internal/devsup/preview.go | framed = strings.Join(append(kept, "SameSite=None", "Secure", "Partitioned"), "; ") → framed = strings.Join(append(kept, "SameSite=None", "Secure"), "; ")
func TestPreview_PVCookie_AnAppsCookieIsKeptInTheFrame(t *testing.T) {
	t.Parallel()
	const framed = "; SameSite=None; Secure; Partitioned"
	for _, tc := range []struct {
		name, proto, sent string
		set, want         []string
	}{
		{"a framework's default", "https", "",
			[]string{"sid=a=b; Path=/; HttpOnly; SameSite=Lax", "csrftoken=x; expires=Sat, 26 Dec 2026 10:00:00 GMT; Path=/"},
			[]string{"sid=a=b; Path=/; HttpOnly" + framed, "csrftoken=x; expires=Sat, 26 Dec 2026 10:00:00 GMT; Path=/" + framed}},
		{"a namesake the browser holds ends first", "https", "sid=old",
			[]string{"sid=new; path=/; secure; samesite=strict"},
			[]string{"sid=; path=/; Max-Age=0; SameSite=None; Secure", "sid=new; path=/" + framed}},
		{"the app partitions it itself", "https", "sid=old",
			[]string{"sid=new; Path=/; Partitioned; Secure; SameSite=None"},
			[]string{"sid=new; Path=/" + framed}},
		{"plain http", "http", "sid=old",
			[]string{"sid=new; Path=/; SameSite=Lax"},
			[]string{"sid=new; Path=/; SameSite=Lax"}},
	} {
		req := &http.Request{Header: http.Header{"X-Forwarded-Proto": {tc.proto}, "Cookie": {tc.sent}}}
		h := http.Header{"Set-Cookie": tc.set}
		frameCookies(req, h)
		if got := h.Values("Set-Cookie"); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: Set-Cookie = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// witness: internal/devsup/preview.go | "Content-Type: text/html; charset=utf-8", PageMarkHeader + ": " + pageMark(v)} → "Content-Type: text/html; charset=utf-8"}
// witness: internal/devsup/preview.go | 	h.Set(PageMarkHeader, pageMark(v)) → 	h.Set(PageMarkHeader, "")
func TestPreview_PVMarkHead_TheHoldingPagesAnswerCarriesItsMark(t *testing.T) {
	t.Parallel()
	for _, kind := range []previewKind{previewHold, previewFinal} {
		v := previewView{kind: kind}
		want := pageMark(v)

		var raw bytes.Buffer
		if err := writeHoldingAnswer(&raw, v); err != nil {
			t.Fatalf("writeHoldingAnswer: %v", err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(&raw), nil)
		if err != nil {
			t.Fatalf("read the answer: %v", err)
		}
		_ = resp.Body.Close()
		if got := resp.Header.Get(PageMarkHeader); resp.StatusCode != http.StatusServiceUnavailable || got != want {
			t.Errorf("connection answer = %d %s %q, want 503 with %q", resp.StatusCode, PageMarkHeader, got, want)
		}

		rec := httptest.NewRecorder()
		serveHoldingPage(rec, v)
		if got := rec.Header().Get(PageMarkHeader); rec.Code != http.StatusServiceUnavailable || got != want {
			t.Errorf("HTTP answer = %d %s %q, want 503 with %q", rec.Code, PageMarkHeader, got, want)
		}
	}
}
