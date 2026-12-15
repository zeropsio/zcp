package watch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// orgAPI answers the auth exchange, and a subscribe in the org "krls" with
// 200 and in any other org as Zerops answers a clientId the key is no member
// of: 400, "search is not allowed, insufficient privileges".
type orgAPI struct {
	mu      sync.Mutex
	logins  int
	clients []string
}

const insufficient = `{"error":{"code":"invalidUserInputWithText","message":"Invalid user input: search is not allowed, insufficient privileges"}}`

func (a *orgAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	answer := func(status int, body string) *http.Response {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: req}
	}
	if strings.HasSuffix(req.URL.Path, "/web-socket/login") {
		a.logins++
		return answer(http.StatusOK, `{"webSocketToken":"wstok"}`), nil
	}
	var body recordedSubscribe
	_ = json.NewDecoder(req.Body).Decode(&body)
	org, _ := body.Search[0].Value.(string)
	a.clients = append(a.clients, org)
	if org != "krls" {
		return answer(http.StatusBadRequest, insufficient), nil
	}
	return answer(http.StatusOK, `{"items":[]}`), nil
}

func (a *orgAPI) seen() (int, []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.logins, slices.Clone(a.clients)
}

// orgs answers each of its orgs once, then its last one.
func orgs(list ...string) OrgOf {
	var mu sync.Mutex
	return func(context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		org := list[0]
		if len(list) > 1 {
			list = list[1:]
		}
		return org, nil
	}
}

// witness: internal/platform/watch/watch.go | if clientID, err = cfg.Org(ctx); err != nil { → if _, err = cfg.Org(ctx); err != nil {
func TestWatch_WBOrg_EachSessionSubscribesInTheOrgTheProjectIsInThen(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		api := &orgAPI{}
		connected := make(chan struct{}, 1)
		cfg := Config{
			APIHost: "api", Token: func() string { return "tok" }, ClientID: "pool", Org: orgs("pool", "krls"),
			Streams: ProjectStreams(), insecureScheme: true, httpClient: &http.Client{Transport: api}, PingInterval: time.Hour,
			log: func(string) {},
			dialWebSocket: func(context.Context, string) (wsConn, error) {
				stub := newStub()
				stub.msgs <- []byte(`{"type":"SocketSuccess"}`)
				return stub, nil
			},
		}
		go func() {
			_ = Watch(ctx, cfg, func(e Event) {
				if e.Type == EventConnected {
					connected <- struct{}{}
				}
			})
		}()
		select {
		case <-connected:
		case <-time.After(10 * time.Minute):
			t.Fatal("never subscribed in the org the project moved to")
		}
		logins, clients := api.seen()
		want := []string{"pool", "krls", "krls", "krls"}
		if logins != 2 || !slices.Equal(clients, want) {
			t.Fatalf("%d logins subscribing in %v, want 2 subscribing in %v: a session refused in the org the project left is tried again, from its login, in the org the project is in now", logins, clients, want)
		}
	})
}

// witness: internal/platform/watch/watch.go | wait = refusedBackoff[min(refusals, len(refusedBackoff)-1)] → wait = backoff
// witness: internal/platform/watch/watch.go | return "", answerFailure(resp, raw) → return "", answerFailure(resp, raw[:0])
func TestWatch_WBRefused_ARefusedSessionIsTriedAgainAfter10s1mThen5mWithZeropsReason(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		var at []time.Duration
		var logged []string
		api := &orgAPI{}
		cfg := Config{
			APIHost: "api", Token: func() string { return "tok" }, Org: orgs("pool"),
			Streams: ProjectStreams(), insecureScheme: true, httpClient: &http.Client{Transport: api}, PingInterval: time.Hour,
			log: func(line string) { logged = append(logged, line) },
			dialWebSocket: func(context.Context, string) (wsConn, error) {
				at = append(at, time.Since(start))
				if len(at) == 5 {
					cancel()
				}
				return newStub(), nil
			},
		}
		_ = Watch(ctx, cfg, func(Event) {})
		want := []time.Duration{0, 10 * time.Second, 70 * time.Second, 370 * time.Second, 670 * time.Second}
		if !slices.Equal(at, want) {
			t.Fatalf("sessions at %v, want %v", at, want)
		}
		if len(logged) < 4 || !strings.Contains(logged[0], "refused with status 400") || !strings.Contains(logged[0], "insufficient privileges") ||
			!strings.Contains(logged[0], "reconnecting in 10s") || !strings.Contains(logged[2], "reconnecting in 5m0s") {
			t.Errorf("journal %q, want each refusal with Zerops' status, its reason and the wait", logged)
		}
	})
}

// witness: internal/platform/watch/watch.go | if subscribed.Load() { → if !subscribed.Load() {
// witness: internal/platform/watch/watch.go | 				since = time.Time{} → 				_ = since
func TestWakes_WBFallback_ReadsEveryFallbackWhileNotSubscribedAndStopsWhenSubscribed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		start := time.Now()
		var mu sync.Mutex
		var logged []string
		api := &orgAPI{}
		cfg := Config{
			APIHost: "api", Token: func() string { return "tok" }, Org: orgs("pool", "pool", "krls"), Fallback: 4 * time.Second,
			Streams: ProjectStreams(), insecureScheme: true, httpClient: &http.Client{Transport: api}, PingInterval: time.Hour,
			log: func(line string) { mu.Lock(); logged = append(logged, line); mu.Unlock() },
			dialWebSocket: func(context.Context, string) (wsConn, error) {
				stub := newStub()
				stub.msgs <- []byte(`{"type":"SocketSuccess"}`)
				return stub, nil
			},
		}
		wakes := Wakes(ctx, cfg)
		var woken []time.Duration
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				select {
				case <-ctx.Done():
					return
				case <-wakes:
					woken = append(woken, time.Since(start))
				}
			}
		}()
		time.Sleep(200 * time.Second)
		cancel()
		<-done
		before, after := 0, 0
		for _, w := range woken {
			switch {
			case w < 70*time.Second:
				before++
			case w > 70*time.Second:
				after++
			}
		}
		// Refused at 0 s and 10 s, subscribed at 70 s: a read every 4 s from 4 s
		// (no tick at 70 s, so the subscribe and a tick never race).
		if before != 17 || after != 0 {
			t.Fatalf("woken at %v: %d reads before the streams were subscribed at 70s, want 17 (every 4s), and %d after, want none", woken, before, after)
		}
		mu.Lock()
		defer mu.Unlock()
		var starts, ends int
		for _, line := range logged {
			if strings.Contains(line, "not subscribed: reading every 4s") {
				starts++
			}
			if strings.Contains(line, "reads every 4s ended") {
				ends++
			}
		}
		if starts != 1 || ends != 1 || !strings.Contains(strings.Join(logged, "\n"), "subscribed: reads every 4s ended after 1m8s") {
			t.Errorf("journal %q, want one line when the reads start and one when they end", logged)
		}
	})
}
