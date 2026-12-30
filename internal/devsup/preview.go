package devsup

import (
	"bytes"
	"fmt"
	"hash/fnv"
	"html"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// HoldPath is the path the holding page's one held request asks for on the
// preview port, naming the page it came from (?page=pageID). The preview
// forward answers it itself while the preview server is not running; a
// running server gets it like any other path, and the page reloads on its
// answer (docs/spec-mate.md §2.8a.2).
const HoldPath = "/.zcp-devsup/hold"

// Page marks let a browser distinguish the supervisor's page from an app's.
const (
	PageMarkName  = "zcp-devsup"
	PageMarkHold  = "hold"
	PageMarkFinal = "final"
)

// holdWait bounds a held request: it answers once the port would serve
// another page than the one the request came from (holdDone), or after
// holdWait with holdAgain, on which the page asks again without reloading.
const holdWait = 25 * time.Second

// holdHeader carries holdAgain on the answer a held request gets when
// holdWait passed with nothing changed; every other answer reloads the page.
// The page reads it across origins (its sandboxed frame gives it an opaque
// one), so the port's own answers to the held request allow any origin.
const (
	holdHeader = PageMarkHeader
	holdAgain  = "again"
)

// PageMarkHeader carries the holding page's mark (PageMarkHold or
// PageMarkFinal) on the port's own answer with that page, so a program that
// watches responses, zcp's browser, tells the supervisor's 503 from the
// app's (PV-MARKHEAD).
const PageMarkHeader = "X-Zcp-Devsup"

// previewKind is what the preview port does with a connection.
type previewKind int

const (
	// previewForward: the bytes go to the server and back.
	previewForward previewKind = iota
	// previewHold: the holding page that says the server is starting or
	// restarting.
	previewHold
	// previewFinal says why the server is down or no longer answers.
	previewFinal
)

// previewAnswer is what the preview port does for the preview server in
// status, retryPending its one more start still to come: a running server
// gets the bytes; a starting server, or a crashed one that starts again,
// gets the page that says it is coming; a crashed or stopped one that nothing
// will start gets the page that says so. Either page holds one request and
// opens the server once it runs (holdDone).
func previewAnswer(status Status, retryPending bool) previewKind {
	switch status {
	case StatusRunning:
		return previewForward
	case StatusStarting:
		return previewHold
	case StatusCrashed:
		if retryPending {
			return previewHold
		}
	case StatusStopped:
	}
	return previewFinal
}

// previewView is the preview server as the preview port answers for it.
type previewView struct {
	kind   previewKind
	name   string
	status Status
	exit   *Exit
	// reason is why the supervisor last restarted it, "" before its first
	// restart.
	reason string
	// healthPath is the path the held request probes on a server that runs
	// ("" for /).
	healthPath string
	// startedAt is when its current start began, nil before its first.
	startedAt *time.Time
	silence   *previewSilence
}

// previewForwarded reports whether the preview port listens for the
// declaration's preview server, whose facts are f and whose preview port is
// listen (0 for none): while the supervisor has not shut down (closed) and
// the server has a port — whatever its status, so its own page answers there
// before its first start, while it starts, after an exit and while stopped,
// and never the platform's error page.
func previewForwarded(closed bool, listen int, f statusFacts) bool {
	return !closed && listen != 0 && f.port > 0
}

// onceMore is why a server's exit is followed by one more start, "" when it
// is not: a start crash (startCrash), or an exit after it answered of the
// preview server (previewed: the preview port reaches it), whom a person
// watches through that port — unless this start was already that one more
// start (retry).
func onceMore(retry, startCrash, previewed bool) string {
	switch {
	case retry:
		return ""
	case startCrash:
		return reasonRetry
	case previewed:
		return reasonExited
	}
	return ""
}

// reply is how a server reacted to one probe of its healthPath.
type reply int

const (
	// replyNone: the dial was refused, the wait passed with the request held,
	// or the server ended the connection without a byte — a dev server that
	// accepts at once and holds or drops its first page while it compiles.
	replyNone reply = iota
	// replyReal: any reply, an app's own 503 included — the app answers.
	replyReal
)

// replyOf classifies the start of a server's reply.
func replyOf(head []byte) reply {
	if len(head) == 0 {
		return replyNone
	}
	return replyReal
}

// previewSilence is how long a server that worked has not answered. A page
// that waits asks at least every holdWait: after a longer gap nobody knows
// what happened between, so the wait starts again.
type previewSilence struct {
	mu          sync.Mutex
	since, last time.Time
}

func probedView(v previewView, r reply) previewView {
	if v.kind != previewForward {
		return v
	}
	if r == replyNone {
		v.kind = previewHold
	}
	if s := v.silence; s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if time.Since(s.last) > 2*holdWait {
			s.since = time.Time{}
		}
		s.last = time.Now()
		switch {
		case r == replyReal:
			s.since = time.Time{}
		case s.since.IsZero():
			s.since = time.Now()
		case time.Since(s.since) >= ListenWait:
			v.kind = previewFinal
		}
	}
	return v
}

// requestMethods are the methods that start an HTTP request.
var requestMethods = []string{
	http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
	http.MethodDelete, http.MethodOptions, http.MethodConnect, http.MethodTrace,
}

// partialMethod says whether a client's first bytes end inside an HTTP
// method, before the space after it: more must come to tell whether they
// start an HTTP request (relayedRequest).
func partialMethod(head []byte) bool {
	if bytes.IndexByte(head, ' ') >= 0 {
		return false
	}
	for _, m := range requestMethods {
		if len(head) <= len(m) && strings.HasPrefix(m, string(head)) {
			return true
		}
	}
	return false
}

// relayedRequest reads the first bytes a client sent: whether they start an
// HTTP request and whether the request is a holding page's held request, which
// the preview port answers itself and never relays. A request line cut before
// its target ends is HTTP but no held request.
func relayedRequest(head []byte) (isHTTP, held bool) {
	method, rest, ok := bytes.Cut(head, []byte(" "))
	if !ok {
		return false, false
	}
	if !slices.Contains(requestMethods, string(method)) {
		return false, false
	}
	target, _, ok := bytes.Cut(rest, []byte(" "))
	if !ok {
		return true, false
	}
	u, err := url.ParseRequestURI(string(target))
	return true, err == nil && u.Path == HoldPath
}

// heldPath is the address a holding page stands in for, as its held request
// names it (?path=): the held request probes it in place of healthPath, so a
// page reloads once its own address replies, never on another address's
// reply. "" for none, or for anything but a path of this origin.
func heldPath(raw string) string {
	if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.HasPrefix(raw, HoldPath) ||
		strings.IndexFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 {
		return ""
	}
	u, err := url.ParseRequestURI(raw)
	if err != nil {
		return ""
	}
	return u.RequestURI()
}

// pageID names the holding page v gives: two views with one ID give the same
// page. The page sends it with its held request.
func pageID(v previewView) string {
	// No clock: a page saying how long ago a server ended is the same page
	// minute after minute.
	title, says := pageText(v, time.Time{})
	h := fnv.New32a()
	fmt.Fprintf(h, "%d\x00%s\x00%s", v.kind, title, strings.Join(says, "\x00"))
	return fmt.Sprintf("%08x", h.Sum32())
}

// holdDone reports whether a held request that came from the page served
// (its pageID) answers, now being what the port answers: once the server is
// forwarded, or the page it would give differs — a page that says the server
// stopped opens it once someone starts it, one that says it is starting shows
// its crash. While the page would be the same it holds, so no page reloads
// into itself.
func holdDone(served string, now previewView) bool {
	return now.kind == previewForward || pageID(now) != served
}

// pageMark tells a program whether anything will start the server.
func pageMark(view previewView) string {
	if view.kind == previewHold {
		return PageMarkHold
	}
	return PageMarkFinal
}

// holdingPage is the page the preview port answers while its server is not
// running. It renders in Mate's sandboxed frame (scripts allowed, same origin
// only for a page on another origin): inline style and script only, nothing
// fetched but the held request. That request reloads the page on any answer
// but holdAgain, on which it asks again, and 2 s after it failed.
func holdingPage(v previewView) []byte {
	title, says := pageText(v, time.Now())
	var b strings.Builder
	b.WriteString("<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\">")
	b.WriteString("<meta name=\"viewport\" content=\"width=device-width,initial-scale=1\">")
	fmt.Fprintf(&b, "<meta name=\"%s\" content=\"%s\">", PageMarkName, pageMark(v))
	fmt.Fprintf(&b, "<title>%s</title>", html.EscapeString(title))
	b.WriteString("<style>:root{color-scheme:light dark}body{margin:0;min-height:100vh;display:grid;place-items:center;font:15px/1.5 system-ui,sans-serif}main{max-width:32rem;padding:2rem}h1{font-size:1.15rem;margin:0 0 .5rem}p{margin:.25rem 0;opacity:.8}</style>")
	b.WriteString("</head><body><main>")
	fmt.Fprintf(&b, "<h1>%s</h1>", html.EscapeString(title))
	for _, line := range says {
		fmt.Fprintf(&b, "<p>%s</p>", html.EscapeString(line))
	}
	// How long the start has taken, counted on in the page: the page's ID
	// holds no clock, so the held request never reloads it for the time alone.
	since, starting := startingFor(v, time.Now())
	if starting {
		fmt.Fprintf(&b, "<p id=\"zcp-devsup-elapsed\">%s</p>", html.EscapeString(elapsedText(since)))
	}
	b.WriteString("</main>")
	if starting {
		fmt.Fprintf(&b, "<script>(function(){var s=%d,t=Date.now(),e=document.getElementById(\"zcp-devsup-elapsed\");setInterval(function(){var n=s+Math.floor((Date.now()-t)/1000),m=Math.floor(n/60);e.textContent=(m>0?m+\" min \"+(n%%60)+\" s\":n+\" s\")+\" so far\"},1000)})()</script>", int(since/time.Second))
	}
	fmt.Fprintf(&b, "<script>(function(){var u=%q+\"&path=\"+encodeURIComponent(location.pathname+location.search),reload=function(){location.reload()},ask=function(){fetch(u,{cache:\"no-store\"}).then(function(r){if(r.headers.get(%q)===%q){ask()}else{reload()}},function(){setTimeout(reload,2000)})};ask()})()</script>", HoldPath+"?page="+pageID(v), holdHeader, holdAgain)
	b.WriteString("</body></html>")
	return []byte(b.String())
}

// startingFor is how long the start of a server the page says is starting
// has taken by now; false when the page says no start is under way.
func startingFor(v previewView, now time.Time) (time.Duration, bool) {
	if v.kind != previewHold || v.startedAt == nil || (v.status != StatusStarting && v.status != StatusRunning) {
		return 0, false
	}
	return max(now.Sub(*v.startedAt), 0), true
}

// elapsedText says how long a start has taken, as the page's script counts
// it on: "40 s so far", "4 min 5 s so far".
func elapsedText(d time.Duration) string {
	n := int(d / time.Second)
	if n < 60 {
		return fmt.Sprintf("%d s so far", n)
	}
	return fmt.Sprintf("%d min %d s so far", n/60, n%60)
}

// pageText is the holding page's title and lines for v, an exit said as how
// long before now it was (none for a zero now).
func pageText(v previewView, now time.Time) (string, []string) {
	const soon = "This page opens it as soon as it answers."
	if v.kind == previewHold {
		switch {
		case v.status == StatusCrashed:
			return "Restarting the dev server", []string{v.name + " " + exitText(v.exit, now) + " and starts once more.", soon}
		case v.reason != "":
			return "Restarting the dev server", []string{v.name + " is starting again: " + v.reason + ".", soon}
		}
		return "Starting the dev server", []string{v.name + " is starting.", soon}
	}
	if v.status == StatusStarting || v.status == StatusRunning {
		return "The dev server does not answer", []string{v.name + " started, but nothing answers on its port.", "Ask your Mate to fix it.", soon}
	}
	const opens = "This page opens it once it runs."
	if v.status == StatusCrashed {
		return "The dev server stopped", []string{v.name + " " + exitText(v.exit, now) + ".", "Ask your Mate to start it again.", opens}
	}
	return "The dev server is stopped", []string{v.name + " is stopped.", "Ask your Mate to start it.", opens}
}

// exitText says how a server's last process ended, and how long before now
// (none for a zero now): a person reads the page in their own zone, so it
// never says a clock time.
func exitText(e *Exit, now time.Time) string {
	if e == nil {
		return "stopped"
	}
	var how string
	switch e.Signal {
	case ExitPortBusy:
		how = "could not start: its port stayed busy"
	case ExitStartFailed:
		how = "could not start"
	case "":
		how = fmt.Sprintf("exited with code %d", e.Code)
	default:
		how = "was ended by " + e.Signal
	}
	if !e.At.IsZero() && !now.IsZero() {
		how += " " + AgoWords(now.Sub(e.At))
	}
	return how
}

// AgoWords says a past moment to a person as how long ago it was — "just
// now", "4 min ago", "3 h ago", "2 d ago" — never a clock time, which a
// person reads as their own zone's.
func AgoWords(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d/time.Hour))
	}
	return fmt.Sprintf("%d d ago", int(d/(24*time.Hour)))
}

// writeAnswer writes one HTTP/1.1 answer that ends the connection and is never
// cached, with the header lines given: each request the preview port answers
// itself comes on a connection of its own, decided again.
// writeHoldingAnswer writes the holding page for v, with 503 and its mark in
// PageMarkHeader, as a whole answer on a connection (PV-MARKHEAD).
func writeHoldingAnswer(w io.Writer, v previewView) error {
	return writeAnswer(w, http.StatusServiceUnavailable, []string{"Content-Type: text/html; charset=utf-8", PageMarkHeader + ": " + pageMark(v)}, holdingPage(v))
}

// serveHoldingPage is writeHoldingAnswer through an HTTP handler.
func serveHoldingPage(w http.ResponseWriter, v previewView) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set(PageMarkHeader, pageMark(v))
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write(holdingPage(v))
}

func writeAnswer(w io.Writer, code int, header []string, body []byte) error {
	var head strings.Builder
	fmt.Fprintf(&head, "HTTP/1.1 %d %s\r\nCache-Control: no-store\r\nConnection: close\r\nContent-Length: %d\r\n", code, http.StatusText(code), len(body))
	for _, line := range header {
		head.WriteString(line + "\r\n")
	}
	head.WriteString("\r\n")
	if _, err := io.WriteString(w, head.String()); err != nil {
		return fmt.Errorf("write answer: %w", err)
	}
	if _, err := w.Write(body); err != nil {
		return fmt.Errorf("write answer: %w", err)
	}
	return nil
}

// frameCookies makes the cookies of an answer to req ones a browser keeps in
// Mate's preview pane: the pane is a frame on another site, where a browser
// drops every cookie that is not SameSite=None; Secure; Partitioned. The
// forward serves dev servers only, so no live app's cookie passes here. A
// plain http request keeps the app's own cookies, since a browser refuses a
// Secure one there.
func frameCookies(req *http.Request, h http.Header) {
	set := h.Values("Set-Cookie")
	if len(set) == 0 || !strings.EqualFold(req.Header.Get("X-Forwarded-Proto"), "https") {
		return
	}
	var out []string
	for _, line := range set {
		name, framed, unframed := frameCookie(line)
		// A browser keeps a cookie of that name set before, without
		// Partitioned, beside the new one and sends both: a sign-in or a
		// sign-out would read the old one.
		if _, err := req.Cookie(name); err == nil && unframed != "" {
			out = append(out, unframed)
		}
		out = append(out, framed)
	}
	h["Set-Cookie"] = out
}

// frameCookie is one Set-Cookie line's cookie name, the line as the pane
// keeps it and the line that ends its unpartitioned namesake, empty for a
// cookie the app itself already partitions.
func frameCookie(line string) (name, framed, unframed string) {
	pair, attrs, _ := strings.Cut(line, ";")
	name, _, _ = strings.Cut(pair, "=")
	name = strings.TrimSpace(name)
	kept := make([]string, 1, 1+strings.Count(line, ";"))
	kept[0] = strings.TrimSpace(pair)
	scope := []string{name + "="}
	partitioned := false
	for attr := range strings.SplitSeq(attrs, ";") {
		attr = strings.TrimSpace(attr)
		key, _, _ := strings.Cut(attr, "=")
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "", "samesite", "secure":
			continue
		case "partitioned":
			partitioned = true
			continue
		case "path", "domain":
			scope = append(scope, attr)
		}
		kept = append(kept, attr)
	}
	framed = strings.Join(append(kept, "SameSite=None", "Secure", "Partitioned"), "; ")
	if partitioned {
		return name, framed, ""
	}
	unframed = strings.Join(append(scope, "Max-Age=0", "SameSite=None", "Secure"), "; ")
	return name, framed, unframed
}

// framingOf is the framing an answer's headers limit, for an HTML answer
// that sends X-Frame-Options or a Content-Security-Policy frame-ancestors;
// false for any other answer. A report-only policy limits nothing.
func framingOf(h http.Header, at time.Time) (Framing, bool) {
	media, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	if !strings.EqualFold(strings.TrimSpace(media), "text/html") {
		return Framing{}, false
	}
	fr := Framing{XFrameOptions: strings.Join(h.Values("X-Frame-Options"), ", "), At: at}
	for _, policy := range h.Values("Content-Security-Policy") {
		for directive := range strings.SplitSeq(policy, ";") {
			words := strings.Fields(directive)
			if len(words) > 0 && strings.EqualFold(words[0], "frame-ancestors") {
				fr.FrameAncestors = append(fr.FrameAncestors, strings.Join(words[1:], " "))
			}
		}
	}
	return fr, fr.XFrameOptions != "" || fr.FrameAncestors != nil
}
