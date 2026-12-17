//go:build linux || darwin

package devsup

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// echoOver sends msg to 127.0.0.1:port and reads it back; ok is false when the
// port refuses or the answer differs.
func echoOver(port int, msg string) bool {
	d := net.Dialer{Timeout: time.Second}
	c, err := d.DialContext(context.Background(), "tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		return false
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Write([]byte(msg)); err != nil {
		return false
	}
	got := make([]byte, len(msg))
	n, _ := c.Read(got)
	return bytes.Equal(got[:n], []byte(msg))
}

func (r *rig) echoer(name string, port int) Server {
	return Server{Name: name, Port: port, Command: helperCmd(r.t, "echo", "PORT="+strconv.Itoa(port))}
}

func TestSupervisor_PreviewForward_SlotPort(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.env = []string{"ZEROPS_StableNumber=3"}
	preview := freePort(t)
	base := preview - 3
	serverPort := func() int {
		for {
			port := freePort(t)
			if !ReservedPreviewPort(base, port) {
				return port
			}
		}
	}
	web, api := serverPort(), serverPort()
	// The marked server is the one forwarded when several have a port.
	r.writeDeclaration(`{"version":1,"previewPortBase":` + strconv.Itoa(base) + `,"servers":[` +
		`{"name":"web","port":` + strconv.Itoa(web) + `,"command":` + strconv.Quote(r.echoer("web", web).Command) + `},` +
		`{"name":"api","port":` + strconv.Itoa(api) + `,"preview":true,"command":` + strconv.Quote(r.echoer("api", api).Command) + `}]}`)
	s := r.supervisor()
	s.Boot()

	eventually(t, "the preview port to carry api's traffic", func() bool { return echoOver(preview, "ping") })
	st := s.State()
	if got := mustServer(t, st, "api").PreviewPort; got != preview {
		t.Fatalf("api previewPort = %d, want %d", got, preview)
	}
	if got := mustServer(t, st, "web").PreviewPort; got != 0 {
		t.Fatalf("web previewPort = %d, want none", got)
	}
}

func TestSupervisor_PreviewForward_AbsentBase_NoForward(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		env  []string
		// base is the declaration's previewPortBase offset from the probed
		// port; 0 leaves the key out.
		withBase bool
	}{
		{name: "no previewPortBase", env: []string{"ZEROPS_StableNumber=3"}},
		{name: "a base but no slot in the environment", withBase: true},
		{name: "a base but a slot that is not a number", env: []string{"ZEROPS_StableNumber=x"}, withBase: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.env = tt.env
			web := freePort(t)
			probe := freePort(t)
			base := ""
			if tt.withBase {
				base = `"previewPortBase":` + strconv.Itoa(probe-3) + `,`
			}
			r.writeDeclaration(`{"version":1,` + base + `"servers":[` +
				`{"name":"web","port":` + strconv.Itoa(web) + `,"command":` + strconv.Quote("exec sleep 300") + `}]}`)
			s := r.supervisor()
			s.Boot()

			if listening(probe) {
				t.Fatalf("something listens on %d with no preview forward configured", probe)
			}
			if got := mustServer(t, s.State(), "web").PreviewPort; got != 0 {
				t.Fatalf("previewPort = %d, want none", got)
			}
		})
	}
}

// echoTarget is a server on 127.0.0.1 that echoes every connection's bytes
// back, in this process: the target a forward under test dials.
func echoTarget(t *testing.T) int {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v is not TCP", ln.Addr())
	}
	return addr.Port
}

// heldConn is a connection through port that has carried one round trip and
// stays open until the test closes it (or the test ends).
func heldConn(t *testing.T, port int) net.Conn {
	t.Helper()
	d := net.Dialer{Timeout: time.Second}
	c, err := d.DialContext(context.Background(), "tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(c, got); err != nil || string(got) != "ping" {
		t.Fatalf("round trip through :%d answered %q (%v), want the bytes back unchanged", port, got, err)
	}
	return c
}

// forwardAll is the view of a server that runs: every connection is
// forwarded.
func forwardAll() (previewView, <-chan struct{}) {
	return previewView{kind: previewForward}, nil
}

// previewOpen is the open-connection count seen holds now.
func previewOpen(seen *previewSeen) int {
	_, open := seen.read()
	return open
}

// TestForward_RecordsLastConnectionAndOpenCount: the preview forward records
// when it last took a connection and counts the connections it holds open —
// the clients, never its own dial to the server — while their bytes pass
// unchanged. A closed connection lowers the count and keeps the time; a
// closed forward leaves the count at 0 and the time as it was, and the next
// forward of the same server counts on from there (docs/spec-mate.md §2.8a.2).
func TestForward_RecordsLastConnectionAndOpenCount(t *testing.T) {
	t.Parallel()
	target, listen := echoTarget(t), freePort(t)
	seen := &previewSeen{}
	f, err := openForward("web", listen, target, seen, forwardAll)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.close)
	if last, open := seen.read(); last != nil || open != 0 {
		t.Fatalf("before any connection: last %v, open %d; want none and 0", last, open)
	}

	before := time.Now()
	a := heldConn(t, listen)
	_ = heldConn(t, listen)
	after := time.Now()

	last, open := seen.read()
	if open != 2 {
		t.Errorf("open = %d with two clients connected, want 2 (the forward's own dials are not preview connections)", open)
	}
	if last == nil || last.Before(before.Truncate(time.Microsecond)) || last.After(after) {
		t.Fatalf("last connection = %v, want between %s and %s", last, before, after)
	}
	first := *last

	_ = a.Close()
	eventually(t, "the closed connection to leave the count", func() bool { return previewOpen(seen) == 1 })
	if last, _ := seen.read(); last == nil || !last.Equal(first) {
		t.Errorf("last connection = %v after a close, want %s: a close is not a connection", last, first)
	}

	f.close()
	if last, open := seen.read(); open != 0 || last == nil || !last.Equal(first) {
		t.Fatalf("after the forward closed: last %v, open %d; want %s and 0", last, open, first)
	}

	// The server's next forward (a restart opens a new one) records into the
	// same record. Another port: the closed one may linger in TIME_WAIT.
	next := freePort(t)
	f2, err := openForward("web", next, target, seen, forwardAll)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f2.close)
	_ = heldConn(t, next)
	if last, open := seen.read(); open != 1 || last == nil || last.Before(first) {
		t.Fatalf("on the next forward: last %v, open %d; want a time from %s on and 1", last, open, first)
	}
}

// acceptFailsOnce is a listener whose first Accept fails as the kernel does
// with every file descriptor in use.
type acceptFailsOnce struct {
	net.Listener
	failed bool
}

func (l *acceptFailsOnce) Accept() (net.Conn, error) {
	if !l.failed {
		l.failed = true
		return nil, &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept", syscall.EMFILE)}
	}
	return l.Listener.Accept() //nolint:wrapcheck // the listener's own error, as net returns it
}

// TestForward_AnAcceptErrorNeverEndsTheForward: an Accept that fails while the
// forward is open — out of file descriptors, a connection aborted before it
// was taken — ended the forward for good while its port stayed bound: the
// preview completed handshakes nothing served, and status read an observed 0
// open connections. The forward waits a moment and takes the next one; only
// its shut ends it.
func TestForward_AnAcceptErrorNeverEndsTheForward(t *testing.T) {
	t.Parallel()
	target, listen := echoTarget(t), freePort(t)
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", ":"+strconv.Itoa(listen))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	f := &forward{name: "web", view: forwardAll, listenPort: listen, targetPort: target, ln: &acceptFailsOnce{Listener: ln}, seen: &previewSeen{}, cancel: cancel, conns: map[net.Conn]bool{}}
	f.wg.Go(func() { f.accept(ctx) })
	t.Cleanup(f.close)

	if !echoOver(listen, "after an accept error") {
		t.Fatal("the forward served nothing after one accept error: it ended while its port stayed bound")
	}
	f.close()
	if echoOver(listen, "after the shut") {
		t.Fatal("a shut forward still serves")
	}
}

// TestSupervisor_PreviewActivity_KeptAcrossServerRestartsNeverInStateFile:
// the preview server's state reports when its forward last took a connection
// and how many it holds open; a server without a preview port reports
// neither. A restart of the server cuts its connections, its forward stays,
// and the time stays. Both live in memory only: state.json never
// holds them.
func TestSupervisor_PreviewActivity_KeptAcrossServerRestartsNeverInStateFile(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.env = []string{"ZEROPS_StableNumber=1"}
	web, api, preview := freePort(t), freePort(t), freePort(t)
	r.writeDeclaration(`{"version":1,"previewPortBase":` + strconv.Itoa(preview-1) + `,"servers":[` +
		`{"name":"web","port":` + strconv.Itoa(web) + `,"preview":true,"command":` + strconv.Quote(r.echoer("web", web).Command) + `},` +
		`{"name":"api","port":` + strconv.Itoa(api) + `,"command":` + strconv.Quote(r.echoer("api", api).Command) + `}]}`)
	s := r.supervisor()
	s.Boot()
	forwarded := func() bool {
		s.mu.Lock()
		open := s.fwd != nil && s.fwd.name == "web"
		s.mu.Unlock()
		view, _ := s.previewView("web")
		return open && view.kind == previewForward
	}
	eventually(t, "web's preview forward to carry traffic", forwarded)

	st := s.State()
	if w := mustServer(t, st, "web"); w.PreviewOpenConns == nil || *w.PreviewOpenConns != 0 || w.PreviewLastConnAt != nil {
		t.Fatalf("web before any connection: open %v, last %v; want an observed 0 and no time", w.PreviewOpenConns, w.PreviewLastConnAt)
	}
	if a := mustServer(t, st, "api"); a.PreviewOpenConns != nil || a.PreviewLastConnAt != nil {
		t.Fatalf("api has no preview port, yet reports open %v, last %v", a.PreviewOpenConns, a.PreviewLastConnAt)
	}

	before := time.Now()
	held := heldConn(t, preview)
	w := mustServer(t, s.State(), "web")
	if w.PreviewOpenConns == nil || *w.PreviewOpenConns != 1 || w.PreviewLastConnAt == nil || w.PreviewLastConnAt.Before(before.Truncate(time.Microsecond)) {
		t.Fatalf("web with one connection: open %v, last %v; want 1 and a time from %s on", w.PreviewOpenConns, w.PreviewLastConnAt, before)
	}
	last := *w.PreviewLastConnAt

	s.persist()
	raw, err := os.ReadFile(statePath(r.state))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("previewOpenConns")) || bytes.Contains(raw, []byte("previewLastConnAt")) {
		t.Errorf("state.json holds the preview activity, which lives in memory only:\n%s", raw)
	}

	if err := s.Restart("web"); err != nil {
		t.Fatal(err)
	}
	_ = held.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := held.Read(make([]byte, 1)); err == nil {
		t.Fatalf("the held connection still reads (%d bytes) after its server restarted", n)
	}
	eventually(t, "the cut connection to leave the count", func() bool {
		w := mustServer(t, s.State(), "web")
		return w.PreviewOpenConns != nil && *w.PreviewOpenConns == 0
	})
	w = mustServer(t, s.State(), "web")
	if w.PreviewOpenConns == nil || *w.PreviewOpenConns != 0 || w.PreviewLastConnAt == nil || !w.PreviewLastConnAt.Equal(last) {
		t.Fatalf("web after its restart: open %v, last %v; want 0 and %s kept", w.PreviewOpenConns, w.PreviewLastConnAt, last)
	}
}

// stalledTarget accepts a connection on 127.0.0.1 and holds it without reading
// or answering, leaving a preview forward's copies waiting on either OS.
// accepted closes once the target has taken the forward's connection.
func stalledTarget(t *testing.T) (port int, accepted <-chan struct{}) {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		t.Fatalf("listener address %v is not TCP", ln.Addr())
	}
	taken, stop, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		_ = ln.Close()
		<-done
	})
	go func() {
		defer close(done)
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		close(taken)
		<-stop
	}()
	return addr.Port, taken
}

// TestSyncPreview_ClosingAForward_NeverHoldsTheNextSync: a forward that ends
// is closed without holding the lock that orders preview syncs while it
// waits — its copies, and a dial to the server that has not finished, may
// take up to the dial timeout — so another sync (a Shutdown's, or a
// reconcile's under op) goes on at once, and the port is free by the time
// the closing sync returns.
func TestSyncPreview_ClosingAForward_NeverHoldsTheNextSync(t *testing.T) {
	t.Parallel()
	target, accepted := stalledTarget(t)
	listen := freePort(t)
	seen := &previewSeen{}
	f, err := openForward("web", listen, target, seen, forwardAll)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.close)
	d := net.Dialer{Timeout: time.Second}
	c, err := d.DialContext(context.Background(), "tcp", "127.0.0.1:"+strconv.Itoa(listen))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	// A request: the forward dials the server once the client's first bytes came.
	if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	// The forward took the client and connected to the server, which never answers.
	eventually(t, "the forward to take the client", func() bool { return previewOpen(seen) == 1 })
	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the target never accepted the forward's connection")
	}

	// web is not the declaration's preview server: its forward is stale.
	s := &Supervisor{cfg: Config{Log: io.Discard}, servers: map[string]*server{"web": {name: "web", preview: seen}}, fwd: f}
	first := make(chan struct{})
	go func() {
		s.syncPreview()
		close(first)
	}()
	eventually(t, "the first sync to take the stale forward off", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.fwd == nil
	})

	start := time.Now()
	s.syncPreview()
	if waited := time.Since(start); waited > 500*time.Millisecond {
		t.Errorf("the second sync waited %s on the first one's close of a forward", waited)
	}
	select {
	case <-first:
	case <-time.After(5 * time.Second):
		t.Fatal("the first sync never returned")
	}
	released(t, listen)
}

// TestForward_ClientHalfCloses_GetsTheWholeReply: a client that sends its
// request and then shuts its write side (shutdown SHUT_WR — a request whose
// end is the end of the stream) still reads the server's whole reply through
// the preview forward: the end of one direction is passed on as a half-close,
// never a close of both.
func TestForward_ClientHalfCloses_GetsTheWholeReply(t *testing.T) {
	t.Parallel()
	// The server reads the request to its end, then answers and closes.
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				req, _ := io.ReadAll(c)
				time.Sleep(50 * time.Millisecond)
				_, _ = c.Write(append([]byte("reply to "), req...))
			}()
		}
	}()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v is not TCP", ln.Addr())
	}
	listen := freePort(t)
	f, err := openForward("web", listen, addr.Port, &previewSeen{}, forwardAll)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.close)

	d := net.Dialer{Timeout: time.Second}
	c, err := d.DialContext(context.Background(), "tcp", "127.0.0.1:"+strconv.Itoa(listen))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	tc, ok := c.(*net.TCPConn)
	if !ok {
		t.Fatalf("connection %T is not TCP", c)
	}
	if err := tc.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(c)
	if err != nil || string(got) != "reply to ping" {
		t.Fatalf("read %q (%v) after the half-close, want the whole reply %q", got, err, "reply to ping")
	}
}

// routeTarget answers every request with a 404, except one for drop, whose
// connection it closes without a byte — a dev server one of whose pages fails.
func routeTarget(t *testing.T, drop string) int {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				line, _ := bufio.NewReader(c).ReadString('\n')
				if f := strings.Fields(line); len(f) > 1 && f[1] == drop {
					return
				}
				_, _ = io.WriteString(c, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			}()
		}
	}()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v is not TCP", ln.Addr())
	}
	return addr.Port
}

// askHeld sends a holding page's held request for path to the preview port
// and reads what comes within wait: the answer's first bytes, or none.
func askHeld(t *testing.T, port int, page, path string, wait time.Duration) []byte {
	t.Helper()
	d := net.Dialer{Timeout: time.Second}
	c, err := d.DialContext(context.Background(), "tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(wait))
	if _, err := io.WriteString(c, "GET "+HoldPath+"?page="+page+"&path="+path+" HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 64)
	n, err := c.Read(got)
	if n == 0 {
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Fatalf("the held request ended without an answer (%v)", err)
		}
	}
	return got[:n]
}

// TestPreview_PVPath_AHeldRequestWaitsForItsOwnPageNotAnother: a running
// server that drops one page and answers every other address — the held
// request among them, were it relayed — keeps that page's held request
// waiting, so the page never reloads in a loop; another page's held request,
// whose address replies, is answered at once.
// witness: internal/devsup/forward_unix.go | 		if _, held := relayedRequest(head); !held { → 		if _, held := relayedRequest(head); true || !held {
func TestPreview_PVPath_AHeldRequestWaitsForItsOwnPageNotAnother(t *testing.T) {
	t.Parallel()
	listen := freePort(t)
	f, err := openForward("web", listen, routeTarget(t, "/dashboard"), &previewSeen{}, forwardAll)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.close)
	page := pageID(previewView{kind: previewHold})
	if got := askHeld(t, listen, page, "%2Fdashboard", 1500*time.Millisecond); len(got) > 0 {
		t.Fatalf("the held request of a page that still drops was answered: %q", got)
	}
	if got := askHeld(t, listen, page, "%2Freport", 3*time.Second); !bytes.HasPrefix(got, []byte("HTTP/1.1 204")) {
		t.Fatalf("the held request of a page whose address replies got %q, want a 204 that reloads it", got)
	}
}

// TestPreview_PVDropped_AStopGivesAPageInFlightTheHoldingPage: a stop of the
// server (cut) while a request waits for its reply ends only the server's end,
// so the request gets the holding page rather than an empty end a balancer
// shows as its own error.
// witness: internal/devsup/forward_unix.go | 		if server { → 		if server || true {
func TestPreview_PVDropped_AStopGivesAPageInFlightTheHoldingPage(t *testing.T) {
	t.Parallel()
	target, accepted := stalledTarget(t)
	listen := freePort(t)
	seen := &previewSeen{}
	f, err := openForward("web", listen, target, seen, forwardAll)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.close)
	d := net.Dialer{Timeout: time.Second}
	c, err := d.DialContext(context.Background(), "tcp", "127.0.0.1:"+strconv.Itoa(listen))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the target never accepted the forward's connection")
	}
	eventually(t, "the relay to hold the server's end", func() bool { return previewOpen(seen) == 1 })
	f.cut()
	got, _ := io.ReadAll(c)
	if !bytes.HasPrefix(got, []byte("HTTP/1.1 503")) {
		t.Fatalf("a request in flight across a stop got %q, want the holding page", got)
	}
}
