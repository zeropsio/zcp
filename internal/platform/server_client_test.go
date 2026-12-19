package platform

import (
	"net/http"
	"net/http/httptest"
)

// newServerClient is NewZeropsClient with the fake token and srv.URL, on srv's own transport. Every
// httptest.Server.Close calls http.DefaultTransport.CloseIdleConnections, so a client on the
// default transport, as NewZeropsClient's is, loses a request in flight whenever a parallel
// test's server closes: "HTTP/1.x transport connection broken: http: CloseIdleConnections
// called" (TestIsTransient_GatewayAnswers, Tests run 50364282077).
//
//nolint:unparam // NewZeropsClient's shape, so each call site reads as it did
func newServerClient(srv *httptest.Server) (*ZeropsClient, error) {
	httpClient := &http.Client{Timeout: DefaultAPITimeout, Transport: srv.Client().Transport}
	return newZeropsClientOn(func() string { return "fake-token" }, resolveEndpoint(srv.URL), httpClient), nil
}
