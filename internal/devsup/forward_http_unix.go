//go:build linux || darwin

package devsup

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// forwardIdleServerConns bounds the idle connections to the server the
// forward keeps for the next request.
const forwardIdleServerConns = 16

// forwardIdleClient bounds how long a client's kept connection waits for its
// next request: longer than a balancer keeps an idle one.
const forwardIdleClient = 5 * time.Minute

// The preview port forwards an HTTP client one request at a time: a balancer
// keeps its connection to the port for many requests, and a server that drops
// any one of them — not just a connection's first — gets that request the
// holding page, never an empty end the balancer shows as its own error and
// counts against the port. A websocket (a dev server's reload channel) is
// upgraded and then copied as bytes; a reply streams as it comes.

// httpProxy is the forward's HTTP side: a server over the clients serve hands
// it (handOff) and a reverse proxy to the server's port.
type httpProxy struct {
	srv     *http.Server
	ln      *handOff
	proxy   *httputil.ReverseProxy
	traffic *http.Transport
}

// newHTTPProxy serves the clients handed to it for f until f is shut.
func (f *forward) newHTTPProxy(ctx context.Context) *httpProxy {
	quiet := log.New(io.Discard, "", 0)
	target := &url.URL{Scheme: "http", Host: "127.0.0.1:" + strconv.Itoa(f.targetPort)}
	traffic := &http.Transport{
		Proxy:               nil,
		DialContext:         f.dialServer,
		DisableCompression:  true,
		MaxIdleConnsPerHost: forwardIdleServerConns,
		IdleConnTimeout:     90 * time.Second,
	}
	p := &httpProxy{ln: newHandOff(), traffic: traffic}
	p.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			// The query as the client sent it: the proxy drops a parameter
			// with a semicolon from the one it hands Rewrite.
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			// The request reaches the server as the client sent it: its Host
			// and the balancer's X-Forwarded headers, which Rewrite drops.
			pr.Out.Host = pr.In.Host
			for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if v, ok := pr.In.Header[h]; ok {
					pr.Out.Header[h] = v
				}
			}
		},
		Transport:     traffic,
		FlushInterval: -1,
		// The framing an HTML answer limits is read by the agent's next
		// turn (ServerState.PreviewFraming): a refused frame says nothing
		// the browser reports anywhere else.
		ModifyResponse: func(res *http.Response) error {
			if fr, ok := framingOf(res.Header, time.Now().UTC()); ok {
				fr.Path = framedPath(res.Request.URL)
				f.seen.framed(fr)
			}
			return nil
		},
		ErrorLog: quiet,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, _ error) {
			if r.Context().Err() != nil {
				return
			}
			f.heldPage(w)
		},
	}
	p.srv = &http.Server{
		Handler:  http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { f.forwardRequest(ctx, w, r) }),
		ErrorLog: quiet,
		// A request's head comes at once from a balancer; the connection it
		// keeps waits between requests for as long as the balancer keeps it.
		ReadHeaderTimeout: forwardRequestWait,
		IdleTimeout:       forwardIdleClient,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	f.wg.Go(func() { _ = p.srv.Serve(p.ln) })
	return p
}

// forwardRequest is one request of a forwarded client: to the server while it
// runs; the held request of a holding page, and any request once the server
// stopped, are the port's own to answer, as at a connection's first request
// (serve).
func (f *forward) forwardRequest(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == HoldPath {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, forwardBodyDrain))
		rc := http.NewResponseController(w)
		client, _, err := rc.Hijack()
		if err != nil {
			return
		}
		defer client.Close()
		f.hold(ctx, client, r.URL.Query().Get("page"), heldPath(r.URL.Query().Get("path")))
		return
	}
	if v, _ := f.view(); v.kind != previewForward {
		f.heldPage(w)
		return
	}
	// The request counts as seen (previewSeen) while it is forwarded — an
	// upgraded websocket for as long as it is open — and the connection a
	// balancer keeps between requests does not.
	f.seen.opened(time.Now().UTC())
	defer f.seen.closed()
	f.http.proxy.ServeHTTP(w, r)
}

// heldPage answers a request with the holding page (heldAnswer) through the
// HTTP side.
func (f *forward) heldPage(w http.ResponseWriter) {
	v, _ := f.view()
	if v.kind == previewForward {
		v.kind = previewHold
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set(PageMarkHeader, pageMark(v))
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write(holdingPage(v))
}

// dialServer is the HTTP side's dial to the server: its connections are the
// forward's, which a stop of the server cuts.
func (f *forward) dialServer(ctx context.Context, _, _ string) (net.Conn, error) {
	d := net.Dialer{Timeout: forwardDialTimeout}
	c, err := d.DialContext(ctx, "tcp", "127.0.0.1:"+strconv.Itoa(f.targetPort))
	if err != nil {
		return nil, err //nolint:wrapcheck // the proxy reads it as no reply
	}
	if !f.track(c, false) {
		_ = c.Close()
		return nil, net.ErrClosed
	}
	return &trackedConn{Conn: c, f: f}, nil
}

// trackedConn is a connection to the server that leaves the forward's record
// when it closes.
type trackedConn struct {
	net.Conn
	f    *forward
	once sync.Once
}

func (c *trackedConn) Close() error {
	c.once.Do(func() {
		c.f.mu.Lock()
		delete(c.f.conns, c.Conn)
		c.f.mu.Unlock()
	})
	return c.Conn.Close() //nolint:wrapcheck // net's own error
}

// handOff is the listener the HTTP side serves: serve hands it each client
// whose first request is HTTP.
type handOff struct {
	conns  chan net.Conn
	done   chan struct{}
	closer sync.Once
}

func newHandOff() *handOff {
	return &handOff{conns: make(chan net.Conn), done: make(chan struct{})}
}

// give hands c to the HTTP side, false once it is closed.
func (l *handOff) give(c net.Conn) bool {
	select {
	case l.conns <- c:
		return true
	case <-l.done:
		return false
	}
}

func (l *handOff) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *handOff) Close() error {
	l.closer.Do(func() { close(l.done) })
	return nil
}

func (l *handOff) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

// servedConn is a client the HTTP side holds: ended closes once it closed it.
type servedConn struct {
	*peekedConn
	ended chan struct{}
	once  sync.Once
}

func (c *servedConn) Close() error {
	c.once.Do(func() { close(c.ended) })
	return c.peekedConn.Close() //nolint:wrapcheck // net's own error
}

// serveHTTP hands client to the HTTP side and returns once it is done with it
// or the forward is shut.
func (f *forward) serveHTTP(ctx context.Context, client *peekedConn) {
	c := &servedConn{peekedConn: client, ended: make(chan struct{})}
	if !f.http.ln.give(c) {
		return
	}
	select {
	case <-c.ended:
	case <-ctx.Done():
	}
}

// shutHTTP ends the HTTP side and its connections to the server.
func (p *httpProxy) shut() {
	_ = p.ln.Close()
	_ = p.srv.Close()
	p.traffic.CloseIdleConnections()
}

// framedPathMax is the most of a framed page's path the status keeps.
const framedPathMax = 120

// framedPath is the page a framing answer was for as the request sent it:
// its escaped path, ASCII by construction, cut to framedPathMax. Anyone on
// the public preview port picks the path, so it enters the status escaped,
// never decoded into a line break or a different page.
func framedPath(u *url.URL) string {
	p := u.EscapedPath()
	if len(p) > framedPathMax {
		p = p[:framedPathMax]
	}
	return p
}
