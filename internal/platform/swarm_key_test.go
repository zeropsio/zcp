// Tests for: platform/swarm.go — an acquire's idempotency key.
package platform

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const swarmTestKey = "a1b2c3d4e5f60718293a4b5c6d7e8f90"

// witness: internal/platform/swarm.go | 	if s.key != "" { → 	if false {
// witness: internal/platform/swarm.go | 	for _, secret := range []string{s.lease, s.key, c.token} { → 	for _, secret := range []string{s.lease, c.token} {
// witness: internal/platform/swarm.go | 	return SwarmAcquired{Container: wire.SwarmContainer, Lease: SwarmLease(wire.Lease), Replayed: wire.Replayed}, nil → 	return SwarmAcquired{Container: wire.SwarmContainer, Lease: SwarmLease(wire.Lease)}, nil
func TestSwarmClient_LPKeyHeader_AnAcquiresKeyTravelsInItsHeaderAlone(t *testing.T) {
	t.Parallel()
	var gotKey, gotBody string
	refuse := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get(SwarmIdempotencyHeader)
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		if refuse {
			// An orchestrator may echo what it was sent anywhere.
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"key ` + gotKey + `","message":"key ` + gotKey + ` in use","meta":[{"metadata":{"reason":"` + gotKey + `","message":"` + gotKey + `"}}]}}`))
			return
		}
		_, _ = w.Write([]byte(strings.TrimSuffix(acquiredFixture, "}") + `,"replayed":true}`))
	}))
	defer srv.Close()
	c := NewSwarmClient(srv.URL, "api-token-xyz", srv.Client())

	got, err := c.Acquire(context.Background(), SwarmAcquireRequest{Start: true, Clean: true, Key: swarmTestKey})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if gotKey != swarmTestKey || strings.Contains(gotBody, swarmTestKey) {
		t.Errorf("key header %q, body %q: want the key in %s alone", gotKey, gotBody, SwarmIdempotencyHeader)
	}
	if got.Replayed == nil || !*got.Replayed {
		t.Errorf("replayed = %v, want the orchestrator's mark read", got.Replayed)
	}

	refuse = true
	_, err = c.Acquire(context.Background(), SwarmAcquireRequest{Start: true, Clean: true, Key: swarmTestKey})
	var se *SwarmError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want the orchestrator's refusal", err)
	}
	if strings.Contains(err.Error(), swarmTestKey) || strings.Contains(fmt.Sprintf("%+v", *se), swarmTestKey) {
		t.Errorf("the refusal carries the key: %v", err)
	}
}

// witness: internal/platform/swarm.go | 	if err := c.do(ctx, http.MethodPost, "/container", body, "", &out); err != nil { → 	if err := c.call(ctx, http.MethodPost, "/container", body, swarmSecrets{key: "a-warm-create-key"}, &out); err != nil {
func TestSwarmClient_LPWarmNoKey_ACreateCarriesNoKey(t *testing.T) {
	t.Parallel()
	keyed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, keyed = r.Header[http.CanonicalHeaderKey(SwarmIdempotencyHeader)]
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	if _, err := NewSwarmClient(srv.URL, "api-token-xyz", srv.Client()).Create(context.Background(), 2); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if keyed {
		t.Errorf("a warm create of 2 containers carried %s: the orchestrator refuses a keyed create of more than one, and a create reserves nothing", SwarmIdempotencyHeader)
	}
}
