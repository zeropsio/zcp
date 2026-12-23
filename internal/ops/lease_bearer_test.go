package ops

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// zcpServiceID is zcp's own service in these cases, on which a Mate's pool
// bearer references are written.
const zcpServiceID = "svc-zcp"

// bearerWriteMock is a project whose zcp service holds own; a write on it
// finishes its process.
func bearerWriteMock(own ...platform.ServiceEnvVar) *platform.Mock {
	return platform.NewMock().
		WithServiceEnv(zcpServiceID, own).
		WithProcess(&platform.Process{ID: "proc-envset-" + zcpServiceID, Status: platform.ProcessStatusFinished})
}

// zcpVariable is the variable key of zcp's service in mock, and whether it
// is there.
func zcpVariable(t *testing.T, mock *platform.Mock, key string) (string, int) {
	t.Helper()
	envs, err := mock.GetServiceEnv(t.Context(), zcpServiceID)
	if err != nil {
		t.Fatal(err)
	}
	var content string
	count := 0
	for _, e := range envs {
		if e.Key == key {
			content, count = e.Content, count+1
		}
	}
	return content, count
}

// mateLiveEnv is a Mate container's live env: the pool's bearer reference
// resolved, as zcp's import or start writes it.
func mateLiveEnv(key string) (string, bool) {
	if key == testPoolHost+"_LEASE_TOKEN" {
		return testPoolToken, true
	}
	return "", false
}

// witness: internal/ops/lease_bearer.go | if present { → if present && false {
func TestWritePoolBearerReference_LPBearerWrite_OnceAndNeverOverOtherText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		own         []platform.ServiceEnvVar
		wantWritten bool
		wantRefused string
	}{
		{name: "absent is written", wantWritten: true},
		{name: "present is left", own: []platform.ServiceEnvVar{{Key: "devpool_LEASE_TOKEN", Content: "${devpool_API_TOKEN}"}}},
		{name: "other text is refused", own: []platform.ServiceEnvVar{{Key: "devpool_LEASE_TOKEN", Content: "typed-by-hand"}}, wantRefused: "holds something other than"},
		{name: "a same-name variable is refused", own: []platform.ServiceEnvVar{{Key: "devpool_API_TOKEN", Content: "${devpool_API_TOKEN}"}}, wantRefused: "named like the reference it holds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mock := bearerWriteMock(tc.own...)
			written, err := WritePoolBearerReference(t.Context(), mock, zcpServiceID, "devpool")
			if tc.wantRefused != "" {
				if err == nil || !strings.Contains(err.Error()+platform.WordsOf(err), tc.wantRefused) {
					t.Fatalf("err = %v, want a refusal naming %q", err, tc.wantRefused)
				}
				if mock.CallCount("CreateServiceEnvVar") != 0 {
					t.Error("a refused reference was written")
				}
				return
			}
			if err != nil || written != tc.wantWritten {
				t.Fatalf("written = %v, err = %v; want %v", written, err, tc.wantWritten)
			}
			if content, n := zcpVariable(t, mock, "devpool_LEASE_TOKEN"); n != 1 || content != "${devpool_API_TOKEN}" {
				t.Errorf("zcp's service holds devpool_LEASE_TOKEN %d times as %q, want once as ${devpool_API_TOKEN}", n, content)
			}
		})
	}
}

// witness: internal/ops/lease.go | 	if d.MateEnabled { → 	if false {
func TestLeaseStatus_LPBearerLive_AMateReadsTheLiveEnvAlone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		live      map[string]string
		status    string
		wantToken string
		wantWords []string
		notWords  []string
	}{
		{name: "the lease token", live: map[string]string{"devpool_LEASE_TOKEN": "live-lease"}, wantToken: "live-lease"},
		{name: "none: refused naming the writer, never the env API", wantWords: []string{"devpool_LEASE_TOKEN", "when it creates a pool and at each of its starts"}, notWords: []string{"masked", "acquire"}},
		{name: "literal on a pool with no deploy: no image yet", live: map[string]string{"devpool_LEASE_TOKEN": "${devpool_API_TOKEN}"}, status: "READY_TO_DEPLOY", wantWords: []string{"no image yet"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := newLeaseFixture(t)
			fx.deps.MateEnabled = true
			if tc.status != "" {
				mock := fx.deps.Client.(*platform.Mock)
				services, _ := mock.ListServicesDirect(t.Context(), "p1")
				services[0].Status = platform.ReadServiceStatus(tc.status)
				mock.WithServices(services)
			}
			fx.deps.Env = func(key string) (string, bool) {
				v, ok := tc.live[key]
				return v, ok
			}
			_, err := LeaseStatus(context.Background(), fx.deps, testPoolHost)
			if tc.wantToken != "" {
				if err != nil || fx.gotToken != tc.wantToken {
					t.Fatalf("bearer = %q, err = %v; want %q", fx.gotToken, err, tc.wantToken)
				}
			} else {
				var pe *platform.PlatformError
				if !errors.As(err, &pe) {
					t.Fatalf("err = %v, want a refusal", err)
				}
				words := pe.Message + " " + pe.Suggestion
				for _, w := range tc.wantWords {
					if !strings.Contains(words, w) {
						t.Errorf("refusal %q misses %q", words, w)
					}
				}
				for _, w := range tc.notWords {
					if strings.Contains(words, w) {
						t.Errorf("refusal %q says %q", words, w)
					}
				}
			}
		})
	}
}

// witness: internal/ops/lease_group.go | if !d.MateEnabled || d.hqAddress() != "" { → if true {
func TestLeaseAcquire_LPUnlinked_RefusedBeforeAnything(t *testing.T) {
	t.Parallel()
	fx := newLeaseFixture(t)
	fx.deps.MateEnabled = true
	fx.deps.HQAddress = func() string { return "" }
	fx.swarm.acquired = acquiredAs(3)
	_, err := LeaseAcquire(context.Background(), fx.deps, testPoolHost, testRepo, "feature")
	var pe *platform.PlatformError
	if !errors.As(err, &pe) || !strings.Contains(pe.Message, "This Mate is not linked to HQ yet") {
		t.Fatalf("err = %v, want the not-linked refusal", err)
	}
	if fx.gotToken != "" {
		t.Error("the orchestrator was reached before the refusal")
	}
	outside := newLeaseFixture(t)
	outside.swarm.acquired = acquiredAs(3)
	outside.deps.HQAddress = func() string { return "" }
	if _, err := LeaseAcquire(context.Background(), outside.deps, testPoolHost, testRepo, "feature"); err != nil {
		t.Errorf("outside a Mate an acquire with no HQ address was refused: %v", err)
	}
}
