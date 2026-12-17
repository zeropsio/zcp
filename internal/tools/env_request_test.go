// Tests for: env_request.go — zerops_env action="request": a value only the
// person has is asked once, a wrong saved one replaced on the agent's word,
// and the answer names what restarts once the person saved it
// (docs/spec-mate.md §5.8, docs/spec-zerops-env-lifecycle.md).

package tools

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/platform"
)

// requestWire is the answer to action=request, as the agent and Mate read it.
type requestWire struct {
	Requested *struct {
		Key     string `json:"key"`
		Why     string `json:"why"`
		Replace bool   `json:"replace"`
	} `json:"requested"`
	AlreadySet       map[string]any `json:"alreadySet"`
	AlreadyAsked     string         `json:"alreadyAsked"`
	Readers          []string       `json:"readers"`
	RestartAfterSave []string       `json:"restartAfterSave"`
	NextActions      string         `json:"nextActions"`
}

func parseRequest(t *testing.T, result *mcp.CallToolResult) requestWire {
	t.Helper()
	text := getTextContent(t, result)
	if result.IsError {
		t.Fatalf("request failed: %s", text)
	}
	var got requestWire
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatalf("parse: %v\n%s", err, text)
	}
	return got
}

// kioskChangedAt is when the placeholder Mate set (08:46) last changed.
var kioskChangedAt = time.Date(2026, 10, 25, 8, 46, 0, 0, time.UTC)

// kioskMock is a Mate's Shared vault: KIOSK_GOOGLE_CLIENT_ID holds a placeholder.
func kioskMock() *platform.Mock {
	return platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "api", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE")}}).
		WithProjectEnv([]platform.ProjectEnvVar{{ID: "p-kiosk", Key: "KIOSK_GOOGLE_CLIENT_ID", Content: "REDACTED", Sensitive: true, LastUpdate: kioskChangedAt}})
}

func kioskRequest(extra map[string]any) map[string]any {
	args := map[string]any{"action": "request", "project": true, "key": "KIOSK_GOOGLE_CLIENT_ID",
		"label": "Google sign-in client ID", "why": "for Google sign-in on the preview", "sensitive": true}
	maps.Copy(args, extra)
	return args
}

// TestEnvTool_Request_AlreadySet_NamesHowToReplace: a key the vault holds is
// not asked for, as before — and the answer names the way to ask for a new
// value when the saved one is wrong (live, 10-25 and 10-28: a placeholder
// and an invalid value read "already in the Shared vault; nothing was asked").
func TestEnvTool_Request_AlreadySet_NamesHowToReplace(t *testing.T) {
	t.Parallel()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterEnv(srv, kioskMock(), "proj-1", "", WithAskCard())

	got := parseRequest(t, callTool(t, srv, "zerops_env", kioskRequest(nil)))
	if got.AlreadySet == nil || got.Requested != nil {
		t.Fatalf("want alreadySet and nothing asked, got %+v", got)
	}
	for _, want := range []string{"nothing was asked", "replace=true", "replaceWhy", "wrong"} {
		if !strings.Contains(got.NextActions, want) {
			t.Errorf("nextActions lacks %q: %s", want, got.NextActions)
		}
	}
}

// TestEnvTool_Request_Replace_AsksForTheHeldKey: replace=true with a
// replaceWhy asks the person for a key the vault holds; the why Mate shows
// carries what is wrong with the saved value. Nothing is written: the saved
// value stays until the person saves a new one.
func TestEnvTool_Request_Replace_AsksForTheHeldKey(t *testing.T) {
	t.Parallel()
	mock := kioskMock()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterEnv(srv, mock, "proj-1", "", WithAskCard())

	result := callTool(t, srv, "zerops_env", kioskRequest(map[string]any{"replace": true, "replaceWhy": "it is not in Google's format"}))
	got := parseRequest(t, result)
	if got.Requested == nil || got.AlreadySet != nil {
		t.Fatalf("want the held key requested, got %+v", got)
	}
	if !got.Requested.Replace {
		t.Error("requested.replace = false, want true")
	}
	if got.Requested.Why != "for Google sign-in on the preview — replacing the saved value: it is not in Google's format" {
		t.Errorf("requested.why = %q, want the why and what is wrong with the saved value", got.Requested.Why)
	}
	if !strings.Contains(got.NextActions, "saved value stays") {
		t.Errorf("nextActions does not say the saved value stays until the save: %s", got.NextActions)
	}
	if mock.CallCounts["CreateServiceEnvVar"] != 0 || len(mock.CapturedProjectEnvCreations) != 0 || mock.CallCounts["DeleteProjectEnv"] != 0 {
		t.Error("a replace request wrote to the platform")
	}
}

// TestEnvTool_Request_Replace_NeedsReplaceWhy: replace without the line the
// person reads asks nothing.
func TestEnvTool_Request_Replace_NeedsReplaceWhy(t *testing.T) {
	t.Parallel()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterEnv(srv, kioskMock(), "proj-1", "", WithAskCard())

	result := callTool(t, srv, "zerops_env", kioskRequest(map[string]any{"replace": true}))
	text := getTextContent(t, result)
	if !result.IsError || !strings.Contains(text, "replaceWhy") {
		t.Fatalf("want a refusal naming replaceWhy, got: %s", text)
	}
}

// TestEnvTool_Request_OpenAsk_AnswersAlreadyAsked: a request for a key and
// vault whose ask is still open answers as any request does, plus
// alreadyAsked — when the open ask was made — and a line that the person's
// prompt is already open, so the agent does not ask again (live, 10-26 20:55:
// a second request showed a second prompt, and the person saved each value
// twice). Mate's engine opens no second card for a key and vault whose card
// is open. Another key, or the same key in another vault, is its own ask.
func TestEnvTool_Request_OpenAsk_AnswersAlreadyAsked(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "api", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE")}})
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterEnv(srv, mock, "proj-1", "", WithVaultAsks(t.TempDir()))

	before := time.Now().UTC().Truncate(time.Second)
	if got := parseRequest(t, callTool(t, srv, "zerops_env", kioskRequest(nil))); got.Requested == nil || got.AlreadyAsked != "" {
		t.Fatalf("the first request: want requested and no alreadyAsked, got %+v", got)
	}
	after := time.Now().UTC()
	for _, again := range []map[string]any{nil, {"replace": true, "replaceWhy": "it is not in Google's format"}} {
		got := parseRequest(t, callTool(t, srv, "zerops_env", kioskRequest(again)))
		if got.Requested == nil || got.Requested.Key != "KIOSK_GOOGLE_CLIENT_ID" {
			t.Fatalf("a repeat (%v) is not answered requested: %+v", again, got)
		}
		asked, err := time.Parse(time.RFC3339, got.AlreadyAsked)
		if err != nil || asked.Before(before) || asked.After(after) {
			t.Errorf("alreadyAsked = %q, want when the first request asked (%s..%s)", got.AlreadyAsked, before.Format(time.RFC3339), after.Format(time.RFC3339))
		}
		for _, want := range []string{"already open", "do not ask again", "again=true", "declined"} {
			if !strings.Contains(got.NextActions, want) {
				t.Errorf("nextActions lacks %q: %s", want, got.NextActions)
			}
		}
	}

	if got := parseRequest(t, callTool(t, srv, "zerops_env", kioskRequest(map[string]any{"key": "KIOSK_GOOGLE_CLIENT_SECRET", "label": "Google sign-in client secret"}))); got.Requested == nil || got.AlreadyAsked != "" {
		t.Errorf("another key: want a fresh ask, got %+v", got)
	}
	service := kioskRequest(map[string]any{"serviceHostname": "api"})
	delete(service, "project")
	if got := parseRequest(t, callTool(t, srv, "zerops_env", service)); got.Requested == nil || got.AlreadyAsked != "" {
		t.Errorf("the same key in another vault: want a fresh ask, got %+v", got)
	}
}

// TestEnvTool_Request_AnsweredAsk_AsksNoMore: once the vault holds the key
// written since the ask — the person saved it, or the agent set it — the ask
// is answered: a later request reads the vault as before. A value replaced in
// place keeps its row's id, so its time tells it was saved.
func TestEnvTool_Request_AnsweredAsk_AsksNoMore(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		first platform.ProjectEnvVar
		ask   map[string]any
		saved platform.ProjectEnvVar
	}{
		{
			name:  "the person saved a value nobody held",
			ask:   kioskRequest(nil),
			saved: platform.ProjectEnvVar{ID: "p-new", Key: "KIOSK_GOOGLE_CLIENT_ID", Sensitive: true, LastUpdate: kioskChangedAt.Add(time.Hour)},
		},
		{
			name:  "the person replaced the held value in place",
			first: platform.ProjectEnvVar{ID: "p-kiosk", Key: "KIOSK_GOOGLE_CLIENT_ID", Sensitive: true, LastUpdate: kioskChangedAt},
			ask:   kioskRequest(map[string]any{"replace": true, "replaceWhy": "it is not in Google's format"}),
			saved: platform.ProjectEnvVar{ID: "p-kiosk", Key: "KIOSK_GOOGLE_CLIENT_ID", Sensitive: true, LastUpdate: kioskChangedAt.Add(time.Hour)},
		},
		{
			name:  "the agent set it itself",
			first: platform.ProjectEnvVar{ID: "p-kiosk", Key: "KIOSK_GOOGLE_CLIENT_ID", Sensitive: true, LastUpdate: kioskChangedAt},
			ask:   kioskRequest(map[string]any{"replace": true, "replaceWhy": "it is not in Google's format"}),
			saved: platform.ProjectEnvVar{ID: "p-set", Key: "KIOSK_GOOGLE_CLIENT_ID", Sensitive: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock := platform.NewMock()
			if tt.first.ID != "" {
				mock.WithProjectEnv([]platform.ProjectEnvVar{tt.first})
			}
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterEnv(srv, mock, "proj-1", "", WithVaultAsks(t.TempDir()))

			if got := parseRequest(t, callTool(t, srv, "zerops_env", tt.ask)); got.Requested == nil {
				t.Fatalf("the ask asked nothing: %+v", got)
			}
			if got := parseRequest(t, callTool(t, srv, "zerops_env", kioskRequest(nil))); got.AlreadyAsked == "" {
				t.Fatalf("before the save, a second request does not say the ask is open: %+v", got)
			}
			mock.WithProjectEnv([]platform.ProjectEnvVar{tt.saved})
			if got := parseRequest(t, callTool(t, srv, "zerops_env", kioskRequest(nil))); got.AlreadySet == nil {
				t.Errorf("after the save, want alreadySet, got %+v", got)
			}
			if got := parseRequest(t, callTool(t, srv, "zerops_env", tt.ask)); tt.ask["replace"] == true && (got.Requested == nil || got.AlreadyAsked != "") {
				t.Errorf("after the save, a replace asks anew; got %+v", got)
			}
		})
	}
}

// TestEnvTool_Request_Again_AsksAfterADecline: the person declined (a message
// said so), so no prompt is open: again=true asks once more.
func TestEnvTool_Request_Again_AsksAfterADecline(t *testing.T) {
	t.Parallel()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterEnv(srv, platform.NewMock(), "proj-1", "", WithVaultAsks(t.TempDir()))

	if got := parseRequest(t, callTool(t, srv, "zerops_env", kioskRequest(nil))); got.Requested == nil {
		t.Fatalf("the first request asked nothing: %+v", got)
	}
	if got := parseRequest(t, callTool(t, srv, "zerops_env", kioskRequest(map[string]any{"again": true}))); got.Requested == nil || got.AlreadyAsked != "" {
		t.Errorf("again=true: want a fresh ask, got %+v", got)
	}
	if got := parseRequest(t, callTool(t, srv, "zerops_env", kioskRequest(nil))); got.AlreadyAsked == "" {
		t.Errorf("the ask again=true opened is not open: %+v", got)
	}
}

// TestEnvTool_Request_WithoutVaultAsks_AsksEachTime: a card drawn with
// nothing recording its asks (no WithVaultAsks) asks afresh each time.
func TestEnvTool_Request_WithoutVaultAsks_AsksEachTime(t *testing.T) {
	t.Parallel()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterEnv(srv, platform.NewMock(), "proj-1", "", WithAskCard())

	for i := range 2 {
		if got := parseRequest(t, callTool(t, srv, "zerops_env", kioskRequest(nil))); got.Requested == nil || got.AlreadyAsked != "" {
			t.Errorf("request %d: want a fresh ask, got %+v", i+1, got)
		}
	}
}

// TestEnvTool_Request_NamesTheRestartAfterTheSave: the person's save writes
// the vault from their own client and zcp never sees it (live, 10-26 20:56:
// "Neither has restarted yet"). A Mate whose card restarts the readers has the
// agent restart nothing itself; an older one's agent restarts each once a
// message says saved — never the service running this session. A key no entry
// references restarts nothing: the answer names who has it by name.
func TestEnvTool_Request_NamesTheRestartAfterTheSave(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		args        map[string]any
		wantReaders []string
		wantRestart []string
		wantNext    []string
		// cardRestarts: the Mate's card restarts the readers at the save.
		cardRestarts bool
	}{
		{
			name:        "a Shared key a runtime reads",
			args:        map[string]any{"action": "request", "project": true, "key": "STRIPE_SECRET_KEY", "label": "Stripe secret key", "why": "for checkout"},
			wantReaders: []string{"web"},
			wantRestart: []string{"web"},
			wantNext:    []string{"Saving restarts nothing", `zerops_manage action="restart" serviceHostname="web"`},
		},
		{
			name:         "a Mate whose card restarts: the agent restarts nothing itself",
			args:         map[string]any{"action": "request", "project": true, "key": "STRIPE_SECRET_KEY", "label": "Stripe secret key", "why": "for checkout"},
			wantReaders:  []string{"web"},
			wantRestart:  []string{"web"},
			wantNext:     []string{"the person's card restarts web", "Restart none of these yourself"},
			cardRestarts: true,
		},
		{
			name:        "a replaced Shared key this session's service reads too",
			args:        map[string]any{"action": "request", "project": true, "key": "FOO", "label": "Foo", "why": "for the API", "replace": true, "replaceWhy": "it is a placeholder"},
			wantReaders: []string{"api", "zcp"},
			wantRestart: []string{"api"},
			wantNext:    []string{`serviceHostname="api"`, "zcp", "runs this session"},
		},
		{
			name:        "a service's own key another service reads by its host",
			args:        map[string]any{"action": "request", "serviceHostname": "api", "key": "TOKEN", "label": "Token", "why": "for the worker", "replace": true, "replaceWhy": "it expired"},
			wantReaders: []string{"worker"},
			wantRestart: []string{"worker"},
			wantNext:    []string{`serviceHostname="worker"`, "only by its own name (api)"},
		},
		{
			name:         "a key nothing references yet restarts nothing and names who has it by name",
			args:         map[string]any{"action": "request", "project": true, "key": "SENTRY_DSN", "label": "Sentry DSN", "why": "for error reports"},
			wantNext:     []string{"No zerops.yaml entry references SENTRY_DSN yet", "deploy", "only by its own name (api, worker, web)", "when it says saved"},
			cardRestarts: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock := readersMock().
				WithAppVersionUserData("av-web", []platform.ServiceEnvVar{{Key: "STRIPE_KEY", Content: "${STRIPE_SECRET_KEY}"}})
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterEnv(srv, mock, "proj-1", "zcp", WithAskCard(), WithCardRestarts(func() bool { return tt.cardRestarts }))

			got := parseRequest(t, callTool(t, srv, "zerops_env", tt.args))
			if got.Requested == nil {
				t.Fatalf("nothing was asked: %+v", got)
			}
			if !slices.Equal(got.Readers, tt.wantReaders) {
				t.Errorf("readers = %v, want %v", got.Readers, tt.wantReaders)
			}
			if !slices.Equal(got.RestartAfterSave, tt.wantRestart) {
				t.Errorf("restartAfterSave = %v, want %v", got.RestartAfterSave, tt.wantRestart)
			}
			for _, want := range tt.wantNext {
				if !strings.Contains(got.NextActions, want) {
					t.Errorf("nextActions lacks %q: %s", want, got.NextActions)
				}
			}
			if strings.Contains(got.NextActions, `serviceHostname="zcp"`) {
				t.Errorf("nextActions names a restart of this session's own service: %s", got.NextActions)
			}
			if n := mock.CallCounts["RestartService"]; n != 0 {
				t.Errorf("a request restarted %d service(s) before anything was saved", n)
			}
		})
	}
}

// TestEnvSchema_RequestReplaceAndAgain: replace, replaceWhy and again are
// published with what each is for.
func TestEnvSchema_RequestReplaceAndAgain(t *testing.T) {
	t.Parallel()
	props := envInputSchema(false, true).Properties
	for name, want := range map[string]string{
		"replace":    "replaceWhy",
		"replaceWhy": "wrong with the saved value",
		"again":      "declined",
	} {
		prop, ok := props[name]
		if !ok || prop == nil {
			t.Errorf("%s is not published", name)
			continue
		}
		if !strings.Contains(prop.Description, want) {
			t.Errorf("%s description = %q, want it to name %q", name, prop.Description, want)
		}
	}
}

// TestEnvTool_Request_NoMate_OffersNoCardAndAsksNothing: where no Mate's
// client draws the card (plain zcp, a project outside a Mate) request is not
// offered, so a call of it — an agent that remembers it — is refused, never
// answered as asked; the handler's own answer says nothing was asked, never a
// card to decline, and tells the agent to have the person add the key
// themselves, never in the chat.
// witness: internal/tools/env.go | if asks { → if true {
func TestEnvTool_Request_NoMate_OffersNoCardAndAsksNothing(t *testing.T) {
	t.Parallel()
	if enum := envInputSchema(false, false).Properties["action"].Enum; slices.Contains(enum, any("request")) {
		t.Errorf("request is offered without a Mate: %v", enum)
	}
	if enum := envInputSchema(false, true).Properties["action"].Enum; !slices.Contains(enum, any("request")) {
		t.Errorf("request is not offered in a Mate: %v", enum)
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterEnv(srv, platform.NewMock(), "proj-1", "")
	result := callTool(t, srv, "zerops_env", kioskRequest(nil))
	if text := getTextContent(t, result); !result.IsError || strings.Contains(text, "requested") {
		t.Errorf("a request without a Mate answered as asked: %s", text)
	}
	text := getTextContent(t, noAskCard("KIOSK_GOOGLE_CLIENT_ID"))
	for _, want := range []string{"Nothing was asked", "no request for them to answer or decline", "add KIOSK_GOOGLE_CLIENT_ID themselves", "never to paste it into the chat"} {
		if !strings.Contains(text, want) {
			t.Errorf("answer lacks %q: %s", want, text)
		}
	}
}
