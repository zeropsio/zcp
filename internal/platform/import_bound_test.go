package platform

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

// deadlineTransport records the deadline each request is sent with.
type deadlineTransport struct {
	bound time.Duration
}

func (d *deadlineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if deadline, ok := r.Context().Deadline(); ok {
		d.bound = time.Until(deadline)
	}
	return nil, errors.New("no platform here")
}

// TestImportServices_IMBound_WaitsPastTheReadBound: Zerops answers an import
// only once it has written the stacks, which has taken an import past the 30 s
// every other request waits; the import waits ImportTimeout instead, so its
// answer — the processes zcp then polls — comes back.
// witness: internal/platform/zerops.go | importing.Timeout = ImportTimeout → importing.Timeout = httpClient.Timeout
func TestImportServices_IMBound_WaitsPastTheReadBound(t *testing.T) {
	t.Parallel()
	transport := &deadlineTransport{}
	client := newZeropsClientOn(func() string { return "key" }, "https://zerops.invalid/",
		&http.Client{Timeout: DefaultAPITimeout, Transport: transport})
	if _, err := client.ImportServices(t.Context(), "p1", "services: []"); err == nil {
		t.Fatal("an import no platform answered succeeded")
	}
	if transport.bound <= DefaultAPITimeout {
		t.Fatalf("the import waits %s for its answer, want more than the %s of a read", transport.bound.Round(time.Second), DefaultAPITimeout)
	}
}
