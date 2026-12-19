// Package watch is the Zerops websocket watcher: it rides the platform's
// (undocumented) realtime channel and turns changes of the project's services
// and processes into a small event stream — the Studio cockpit's topology
// signal and the Mate's waits — so they follow on push instead of polling.
//
// The protocol below was reverse-engineered from the legacy web frontend
// (frontend-legacy/libs/zef/src/websocket) and VERIFIED LIVE against
// api.app-prg1.zerops.io, under a Mate's project-scoped key as well
// (ZEROPS-078, ZEROPS-079). It is NOT a public/documented API — treat the
// legacy frontend as the source of truth if it ever drifts.
//
// Flow:
//  1. Auth exchange:  POST https://<host>/api/rest/public/web-socket/login
//     body {"token": <accessToken>} + Authorization: Bearer <accessToken>
//     -> {"webSocketToken": "..."}   (short-lived)
//  2. Connect:        wss://<host>/api/rest/public/web-socket/<receiverId>/<webSocketToken>
//     server greets with {"type":"SocketSuccess"}
//  3. Subscribe:      per stream, POST https://<host>/api/rest/public/<entity>/search
//     + Bearer, body = the search filtered by the org (clientId; a projectId
//     filter answers 400 for every key, ZEROPS-079 — the key's own scope keeps
//     the stream to its project) PLUS {"subscriptionName":<stream>,
//     "receiverId":<uuid>, "wsOutputType":"listStream"|"updateStream",
//     "disableOutput":true}
//  4. Push:           {"type":"search","subscriptionName":<stream>,
//     "data":{"add":[...],"update":[...],"delete":[...]}}  on a change
//  5. Heartbeat:      send {"type":"ping"} -> receive {"type":"pong"}
//
// The watcher is a "change SIGNAL" — it does NOT carry state. On a push it
// emits its stream's event; the consumer re-reads the authoritative state over
// REST. On disconnect it self-heals (re-auth -> reconnect -> re-subscribe) and
// emits disconnected; the next connected event tells the consumer to read
// again for whatever changed in between.
package watch

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/zeropsio/zcp/internal/httpc"
)

// Stream is one subscription a watcher holds, by the name its pushes carry
// (frontend getSubscriptionNameForFeature).
type Stream string

const (
	// ServiceList is the project's services coming and going (ZEROPS-079).
	ServiceList Stream = "ServiceStack__list-subscription"
	// ServiceUpdate is a change of a service's row, its status among them
	// (ZEROPS-079).
	ServiceUpdate Stream = "ServiceStack__update-subscription"
	// ProcessUpdate is a process changing state (ZEROPS-078).
	ProcessUpdate Stream = "Process__update-subscription"
)

// ProjectStreams are the streams a wait on the project's services and their
// processes holds.
func ProjectStreams() []Stream { return []Stream{ServiceList, ServiceUpdate, ProcessUpdate} }

// subscription is how stream is subscribed: its search entity, output mode,
// the terms beside the org's, and the event its push emits.
func (s Stream) subscription() (entity, mode string, terms []searchTerm, event EventType) {
	switch s {
	case ServiceUpdate:
		return "service-stack", "updateStream", nil, EventServiceChanged
	case ProcessUpdate:
		// The frontend's process filter, with the failed and canceled ends
		// added so a process's every end is pushed. A process ends as
		// CANCELED: a push filtered on CANCELLED never arrives (recorded on a
		// test organisation's canceled service create, 2026-12-13).
		return "process", "updateStream", []searchTerm{
			{Name: "status", Operator: "in", Value: []string{"PENDING", "RUNNING", "FINISHED", "FAILED", "CANCELED"}},
			{Name: "executorTag", Operator: "ne", Value: "L7_MASTER"},
		}, EventProcessChanged
	case ServiceList:
	}
	return "service-stack", "listStream", nil, EventTopologyChanged
}

// EventType is the kind of event the watcher emits to its consumer.
type EventType string

const (
	// EventConnected fires when the socket is up + subscribed (SocketSuccess).
	EventConnected EventType = "connected"
	// EventTopologyChanged fires on a ServiceList push — the cockpit should
	// re-read topology. It is a signal, not the data.
	EventTopologyChanged EventType = "topology-changed"
	// EventServiceChanged fires on a ServiceUpdate push.
	EventServiceChanged EventType = "service-changed"
	// EventProcessChanged fires on a ProcessUpdate push.
	EventProcessChanged EventType = "process-changed"
	// EventDisconnected fires when the socket drops (before a reconnect attempt)
	// so the consumer can fall back to polling in the meantime.
	EventDisconnected EventType = "disconnected"
)

// Event is one watcher event.
type Event struct {
	Type EventType `json:"type"`
}

// Config is what the watcher needs to authenticate + scope the subscriptions.
type Config struct {
	APIHost string // e.g. api.app-prg1.zerops.io (ZCP_API_HOST)
	// Token is the API access token, read at each (re)connect so a rotated
	// key is the one used (never logged).
	Token    func() string
	ClientID string // the org owning the project (search scope) when Org is nil
	// Org answers the org owning the project, asked at each (re)connect: a
	// project that moved to another org (a pool item claimed by its owner)
	// is subscribed in the org that owns it now, under the key Token answers
	// now. A clientId the key is no member of is refused with 400 on every
	// try. nil => ClientID.
	Org     OrgOf
	Streams []Stream // the subscriptions held
	// Fallback, when non-zero, is how often Wakes wakes its reader while
	// the streams are not subscribed (fallbackReads); zero => no reads but
	// the pushes'.
	Fallback time.Duration

	// PingInterval / reconnect backoff are overridable for tests; zero => defaults.
	PingInterval   time.Duration
	MinBackoff     time.Duration
	MaxBackoff     time.Duration
	dialWebSocket  func(ctx context.Context, url string) (wsConn, error) // test seam
	httpClient     *http.Client
	insecureScheme bool         // tests: use http/ws instead of https/wss
	log            func(string) // test seam; nil => stderr
}

// wsConn is the minimal websocket surface the watcher uses (so tests can stub it).
type wsConn interface {
	ReadMessage() (messageType int, p []byte, err error)
	WriteMessage(messageType int, data []byte) error
	SetReadDeadline(t time.Time) error
	Close() error
}

// Watch runs the watcher until ctx is cancelled, calling emit for every event.
// It blocks. emit must be cheap + non-blocking (the consumer should hand off);
// it is called from the read goroutine. Reconnects forever while ctx is live,
// after a backoff that doubles from MinBackoff up to MaxBackoff over
// connections that delivered nothing past their connect and starts again at
// MinBackoff after one that delivered a push or a pong; each ended connection is logged with its cause.
//
// A session Zerops refused (a 4xx to its login or a subscribe: the key, or
// the org it was asked in) is tried again from scratch — the org and key
// read again, a new login, receiver and subscribe — after refusedBackoff's
// 10 s, 1 min, then every 5 min, its answer's body journaled.
func Watch(ctx context.Context, cfg Config, emit func(Event)) error {
	cfg = withDefaults(cfg)
	backoff := cfg.MinBackoff
	refusals := 0
	for ctx.Err() == nil {
		delivered, err := cfg.streamOnce(ctx, emit)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if delivered {
			backoff = cfg.MinBackoff
			refusals = 0
		}
		// Connection ended (drop / auth expiry / read error). Tell the consumer
		// so it can poll, then back off and reconnect.
		emit(Event{Type: EventDisconnected})
		wait := backoff
		var refused *refusal
		if errors.As(err, &refused) {
			wait = refusedBackoff[min(refusals, len(refusedBackoff)-1)]
			refusals++
		}
		cfg.log(fmt.Sprintf("zerops push connection ended: %v; reconnecting in %s", err, wait))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		if refused != nil {
			continue
		}
		if backoff < cfg.MaxBackoff {
			backoff *= 2
			if backoff > cfg.MaxBackoff {
				backoff = cfg.MaxBackoff
			}
		}
	}
	return ctx.Err()
}

// refusedBackoff is the wait after each refused session in a row: a key or
// an org Zerops refuses is refused again a second later, while a key the
// owner replaces or an org's membership that changes arrives in seconds to
// minutes. The frontend tries a refused socket again after 10 s.
var refusedBackoff = []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute}

// refusal is Zerops answering a session's login or subscribe with a 4xx,
// with the start of its body, the reason it gives.
type refusal struct {
	status int
	body   string
	cause  error // an OrgOf's refused read (Refused)
}

func (r *refusal) Error() string {
	if r.cause != nil {
		return "refused: " + r.cause.Error()
	}
	return fmt.Sprintf("refused with status %d: %s", r.status, r.body)
}

func (r *refusal) Unwrap() error { return r.cause }

// Refused marks err, an OrgOf's answer, as Zerops refusing the session's key
// or project (a 4xx): the session is tried again at the refused pace, not
// every few seconds.
func Refused(err error) error { return &refusal{cause: err} }

// refusalBodyCap bounds the body a refusal journals.
const refusalBodyCap = 300

// answerFailure is a non-OK answer: a refusal for a 4xx, its status alone otherwise.
func answerFailure(resp *http.Response, raw []byte) error {
	if resp.StatusCode < 400 || resp.StatusCode >= 500 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	body := strings.Join(strings.Fields(string(raw)), " ")
	if len(body) > refusalBodyCap {
		body = body[:refusalBodyCap] + "…"
	}
	return &refusal{status: resp.StatusCode, body: body}
}

// requestBound cuts each REST request of a stream's connect (the socket
// login, a subscription): the 10 s every Zerops request takes
// (platform.DefaultAPITimeout; the slowest measured answer was 5.1 s). A cut
// one is a failed connect, tried again after the backoff.
const requestBound = 10 * time.Second

func withDefaults(cfg Config) Config {
	if cfg.PingInterval == 0 {
		cfg.PingInterval = 15 * time.Second
	}
	if cfg.MinBackoff == 0 {
		cfg.MinBackoff = time.Second
	}
	if cfg.MaxBackoff == 0 {
		cfg.MaxBackoff = 30 * time.Second
	}
	if cfg.httpClient == nil {
		cfg.httpClient = httpc.Within(requestBound)
	}
	if cfg.log == nil {
		cfg.log = journalLine
	}
	return cfg
}

// streamOnce does one full connect→subscribe→read lifecycle; it returns when the
// connection ends (error, close, or ctx cancel), with whether the connection
// delivered a frame past its connect (a push or a pong; a server that drops
// each socket right after SocketSuccess keeps the backoff growing) and why it
// ended.
func (cfg Config) streamOnce(ctx context.Context, emit func(Event)) (delivered bool, err error) {
	clientID := cfg.ClientID
	if cfg.Org != nil {
		if clientID, err = cfg.Org(ctx); err != nil {
			return false, fmt.Errorf("read the project's organization: %w", err)
		}
	}
	token := cfg.Token()
	wsToken, err := cfg.authExchange(ctx, token)
	if err != nil {
		return false, fmt.Errorf("auth exchange: %w", err)
	}

	receiverID := newReceiverID()
	conn, err := cfg.dial(ctx, receiverID, wsToken)
	if err != nil {
		return false, fmt.Errorf("ws dial: %w", err)
	}
	defer conn.Close()
	// The connection's own context: its heartbeat and its closer end with it.
	connCtx, endConn := context.WithCancel(ctx)
	defer endConn()

	// Subscribe AFTER connect so pushes route to our live receiverId.
	events := make(map[Stream]EventType, len(cfg.Streams))
	for _, stream := range cfg.Streams {
		event, err := cfg.subscribe(ctx, token, clientID, receiverID, stream)
		if err != nil {
			return false, fmt.Errorf("subscribe %s: %w", stream, err)
		}
		events[stream] = event
	}
	cfg.log(fmt.Sprintf("zerops push connection subscribed: %d streams of the organization %s", len(cfg.Streams), clientID))

	// Heartbeat writer (the only writer on this conn — gorilla allows one
	// concurrent reader + one writer). A dead server stops sending pongs; the
	// read deadline below then trips and the read loop returns -> reconnect.
	go func() {
		t := time.NewTicker(cfg.PingInterval)
		defer t.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-t.C:
				if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"ping"}`)); err != nil {
					return
				}
			}
		}
	}()

	// Cancel the read by closing the conn when ctx ends.
	go func() {
		<-connCtx.Done()
		_ = conn.Close()
	}()

	readTimeout := cfg.PingInterval*2 + 5*time.Second
	for {
		_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
		_, data, err := conn.ReadMessage()
		if err != nil {
			return delivered, fmt.Errorf("read: %w", err)
		}
		var msg struct {
			Type             string `json:"type"`
			SubscriptionName string `json:"subscriptionName"`
		}
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		switch msg.Type {
		case "SocketSuccess":
			emit(Event{Type: EventConnected})
		case "search":
			delivered = true
			if event, ok := events[Stream(msg.SubscriptionName)]; ok {
				emit(Event{Type: event})
			}
		case "pong":
			// A heartbeat ack, the read deadline already refreshed above: the
			// connection outlived its connect, as SocketSuccess alone never says.
			delivered = true // answered past its connect
		}
	}
}

// authExchange swaps the API access token for a short-lived webSocketToken.
// VERIFIED: the body field is "token" AND the Bearer header is required.
func (cfg Config) authExchange(ctx context.Context, token string) (string, error) {
	body, err := json.Marshal(struct {
		Token string `json:"token"`
	}{Token: token})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.scheme("https")+"://"+cfg.APIHost+"/api/rest/public/web-socket/login", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := cfg.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("login %w", answerFailure(resp, raw))
	}
	var out struct {
		WebSocketToken string `json:"webSocketToken"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.WebSocketToken == "" {
		return "", fmt.Errorf("no webSocketToken in login response")
	}
	return out.WebSocketToken, nil
}

// subscribe registers stream against our receiverId by POSTing its entity's
// search, filtered by the org, augmented with the ws fields; it answers the
// event the stream's pushes emit.
func (cfg Config) subscribe(ctx context.Context, token, clientID, receiverID string, stream Stream) (EventType, error) {
	entity, mode, terms, event := stream.subscription()
	body, err := json.Marshal(subscribeBody{
		Search:           append([]searchTerm{{Name: "clientId", Operator: "eq", Value: clientID}}, terms...),
		Sort:             []string{},
		Limit:            limitOf(mode),
		SubscriptionName: string(stream),
		ReceiverID:       receiverID,
		WSOutputType:     mode,
		DisableOutput:    true,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.scheme("https")+"://"+cfg.APIHost+"/api/rest/public/"+entity+"/search", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := cfg.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return "", answerFailure(resp, raw)
	}
	return event, nil
}

// subscribeLimit is the frontend's page size for a subscribed list.
const subscribeLimit = 200

// limitOf is the limit a stream of mode asks: a list's page, and none on an
// update stream, as Zerops' GUI and HQ subscribe. An update stream with a
// limit pushes only changes within its window of rows, so past 200 processes
// a change can come late, inside an unrelated frame, or not at all.
func limitOf(mode string) int {
	if mode == "listStream" {
		return subscribeLimit
	}
	return 0
}

func (cfg Config) dial(ctx context.Context, receiverID, wsToken string) (wsConn, error) {
	url := cfg.scheme("wss") + "://" + cfg.APIHost + "/api/rest/public/web-socket/" + receiverID + "/" + wsToken
	if cfg.dialWebSocket != nil {
		return cfg.dialWebSocket(ctx, url)
	}
	conn, resp, err := websocket.DefaultDialer.DialContext(ctx, url, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	return conn, nil
}

// subscribeBody is an entity's search payload + the ws-subscription fields
// (the frontend's updateSubscribe/listSubscribe shape, ZEROPS-078/079).
type subscribeBody struct {
	Search           []searchTerm `json:"search"`
	Sort             []string     `json:"sort"`
	Limit            int          `json:"limit,omitempty"`
	SubscriptionName string       `json:"subscriptionName"`
	ReceiverID       string       `json:"receiverId"`
	WSOutputType     string       `json:"wsOutputType"`
	DisableOutput    bool         `json:"disableOutput"`
}

// searchTerm is one filter of a search; Value is a string, or a list for "in".
type searchTerm struct {
	Name     string `json:"name"`
	Operator string `json:"operator"`
	Value    any    `json:"value"`
}

// Pushes opens a push session for as long as ctx lives and answers its wakes
// (Wakes): the seam a wait on the project holds.
type Pushes func(ctx context.Context) <-chan struct{}

// OrgOf answers the org owning the project now.
type OrgOf func(ctx context.Context) (string, error)

// FixedOrg is OrgOf of an org that does not change.
func FixedOrg(clientID string) OrgOf {
	return func(context.Context) (string, error) { return clientID, nil }
}

// WaitFallback is how often a wait reads while its pushes are not
// subscribed (fallbackReads): a process Zerops ends in seconds is seen ended
// within one more, and a wait of ten minutes makes at most 120 reads.
const WaitFallback = 5 * time.Second

// ProjectPushes is Pushes over the project's streams (ProjectStreams) in the
// organization org answers, under the key token answers, both read at each connect;
// while they are not subscribed it wakes its reader every fallback.
func ProjectPushes(apiHost string, token func() string, org OrgOf, fallback time.Duration) Pushes {
	return func(ctx context.Context) <-chan struct{} {
		return Wakes(ctx, Config{APIHost: apiHost, Token: token, Org: org, Streams: ProjectStreams(), Fallback: fallback})
	}
}

// Wakes watches cfg's streams until ctx ends and answers one wake after each
// connection — a read then covers whatever changed while there was none —
// and after each push, coalesced: a reader away for several finds one. With
// cfg.Fallback set it also wakes the reader every Fallback while the streams
// are not subscribed (fallbackReads).
func Wakes(ctx context.Context, cfg Config) <-chan struct{} {
	cfg = withDefaults(cfg)
	wakes := make(chan struct{}, 1)
	wake := func() {
		select {
		case wakes <- struct{}{}:
		default:
		}
	}
	var subscribed atomic.Bool
	if cfg.Fallback > 0 {
		go fallbackReads(ctx, cfg, &subscribed, wake)
	}
	go func() {
		_ = Watch(ctx, cfg, func(e Event) {
			switch e.Type {
			case EventDisconnected:
				subscribed.Store(false)
				return
			case EventConnected:
				subscribed.Store(true)
			case EventTopologyChanged, EventServiceChanged, EventProcessChanged:
			}
			wake()
		})
	}()
	return wakes
}

// fallbackReads is the reads a wait makes while Zerops cannot push to it: the
// event source is down. They start when the streams have not been subscribed
// (SocketSuccess after every subscribe answered) for one Fallback — at the
// session's start, after a drop, or while Zerops refuses the session — and
// wake the reader every Fallback until the streams are subscribed again or
// the wait ends (its own bound: a process's ten minutes, a build's fifteen).
// Each start and each end is one journal line.
func fallbackReads(ctx context.Context, cfg Config, subscribed *atomic.Bool, wake func()) {
	tick := time.NewTicker(cfg.Fallback)
	defer tick.Stop()
	var since time.Time
	for {
		select {
		case <-ctx.Done():
			switch {
			case since.IsZero():
			case subscribed.Load():
				cfg.log(fmt.Sprintf("zerops pushes subscribed: reads every %s ended after %s", cfg.Fallback, time.Since(since).Round(time.Second)))
			default:
				cfg.log(fmt.Sprintf("zerops pushes still not subscribed: reads every %s ended with the wait after %s", cfg.Fallback, time.Since(since).Round(time.Second)))
			}
			return
		case <-tick.C:
		}
		if subscribed.Load() {
			if !since.IsZero() {
				cfg.log(fmt.Sprintf("zerops pushes subscribed: reads every %s ended after %s", cfg.Fallback, time.Since(since).Round(time.Second)))
				since = time.Time{}
			}
			continue
		}
		if since.IsZero() {
			since = time.Now()
			cfg.log(fmt.Sprintf("zerops pushes not subscribed: reading every %s until they are or the wait ends", cfg.Fallback))
		}
		wake()
	}
}

// journal is where every watcher's lines go besides stderr (JournalTo).
var journal struct {
	mu sync.Mutex
	w  io.Writer
}

// JournalTo also writes each line the watchers journal, timestamped, to w:
// the serve's own log, as an MCP client keeps none of a serve's stderr past
// its start.
func JournalTo(w io.Writer) {
	journal.mu.Lock()
	journal.w = w
	journal.mu.Unlock()
}

func journalLine(line string) {
	fmt.Fprintf(os.Stderr, "[zcp] %s\n", line)
	journal.mu.Lock()
	defer journal.mu.Unlock()
	if journal.w != nil {
		fmt.Fprintf(journal.w, "[%s] %s\n", time.Now().UTC().Format(time.RFC3339), line)
	}
}

// scheme returns the secure scheme normally, or its insecure variant in tests.
func (cfg Config) scheme(secure string) string {
	if !cfg.insecureScheme {
		return secure
	}
	switch secure {
	case "wss":
		return "ws"
	default:
		return "http"
	}
}

func newReceiverID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
