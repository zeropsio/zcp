// Package httpc builds every HTTP client zcp's production code talks
// through (HC-OWNER). They share one transport of the process's own, a copy
// of the standard library's defaults made once, so nothing that resets
// http.DefaultTransport — httptest.Server.Close calls its
// CloseIdleConnections — breaks a request zcp has in flight, and each
// client says what bounds it: Within a whole request's time, or ByContext
// the caller's own deadline. It imports the standard library only, so
// every layer may use it.
package httpc

import (
	"net/http"
	"sync/atomic"
	"time"
)

// own is the process's one transport: the standard library's default
// settings, copied once and never shared with code outside zcp.
var own http.RoundTripper = http.DefaultTransport.(*http.Transport).Clone() //nolint:forcetypeassert // httpc:own the standard library's own default, read once before anything replaces it

// inUse is the transport every httpc client sends on now: own, or what a
// test put in its place (SwapForTest).
var inUse atomic.Pointer[http.RoundTripper]

func init() { inUse.Store(&own) }

// processTransport sends each request on the transport in use when it is
// sent, so a client built before a test's swap meets the swap too.
type processTransport struct{}

func (processTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return (*inUse.Load()).RoundTrip(r)
}

// CloseIdleConnections passes http.Client.CloseIdleConnections on.
func (processTransport) CloseIdleConnections() {
	if closer, ok := (*inUse.Load()).(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// transport is what every httpc client carries.
var transport http.RoundTripper = processTransport{}

// SwapForTest puts rt in place of the process's transport for every httpc
// client until restore. Every production request goes through it, so a
// test that swaps does not run in parallel with another that talks HTTP
// through production code.
func SwapForTest(rt http.RoundTripper) (restore func()) {
	return WrapForTest(func(http.RoundTripper) http.RoundTripper { return rt })
}

// WrapForTest is SwapForTest with a transport built on the one it replaces.
func WrapForTest(wrap func(previous http.RoundTripper) http.RoundTripper) (restore func()) {
	old := inUse.Load()
	rt := wrap(*old)
	inUse.Store(&rt)
	return func() { inUse.Store(old) }
}

// Within is a client whose every request, its body read included, ends
// within d: a request Zerops, HQ or GitHub answers at once.
func Within(d time.Duration) *http.Client {
	return &http.Client{Timeout: d, Transport: transport} // httpc:own
}

// ByContext is a client with no bound of its own: each request ends with
// the context it carries — a download, an upload or a relayed git stream
// whose length its caller's deadline sizes.
func ByContext() *http.Client {
	return &http.Client{Transport: transport} // httpc:own
}
