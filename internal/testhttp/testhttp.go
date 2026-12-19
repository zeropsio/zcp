// Package testhttp owns the HTTP client a test talks to a test server
// with. Every httptest.Server.Close calls
// http.DefaultTransport.CloseIdleConnections, so a client on the default
// transport loses a request in flight whenever a parallel test's server
// closes ("http: CloseIdleConnections called", Tests run 50364282077). A
// test's client is on its server's own transport, or on one of its own.
package testhttp

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Timeout bounds one request of a test's client, as platform.DefaultAPITimeout
// bounds zcp's own.
const Timeout = 10 * time.Second

// Client talks to srv on srv's own transport: no other test's server closes
// its connections, and a TLS server's certificate is trusted.
func Client(srv *httptest.Server) *http.Client {
	return &http.Client{Timeout: Timeout, Transport: srv.Client().Transport}
}

// Own is a client on a transport of the test's own, for a test whose
// address is no httptest.Server (a closed port, a listener of its own); its
// connections close when the test ends.
func Own(tb testing.TB) *http.Client {
	tb.Helper()
	transport := http.DefaultTransport.(*http.Transport).Clone() //nolint:forcetypeassert // the standard library's own
	tb.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Timeout: Timeout, Transport: transport}
}
