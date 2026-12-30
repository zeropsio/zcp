// Tests for: tools/env.go, env_finish.go, env_request.go — the answer of a
// write that stopped part way or closed a request (env_write_SENTENCES.md).
package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// refusesEnvDelete refuses the delete of one variable's row.
type refusesEnvDelete struct {
	platform.Client
	id string
}

func (c refusesEnvDelete) DeleteUserData(ctx context.Context, id string) (*platform.Process, error) {
	if id == c.id {
		return nil, platform.NewPlatformError(platform.ErrAPIError, "refused", "")
	}
	return c.Client.DeleteUserData(ctx, id)
}

func (c refusesEnvDelete) DeleteProjectEnv(ctx context.Context, id string) (*platform.Process, error) {
	if id == c.id {
		return nil, platform.NewPlatformError(platform.ErrAPIError, "refused", "")
	}
	return c.Client.DeleteProjectEnv(ctx, id)
}

// witness: internal/tools/env.go | if err != nil && (setResult == nil || len(setResult.Stored) == 0) { → if err != nil {
// witness: internal/tools/env.go | if err != nil && (delResult == nil || len(delResult.Deleted) == 0) { → if err != nil {
// witness: internal/tools/env_request.go | if err != nil && len(done.deleted) == 0 { → if err != nil {
// witness: internal/tools/env_finish.go | if steps.Refused != nil { → if false {
func TestEnvWrite_ETPartway_ARefusalSaysWhatChangedAndRestartsItsReaders(t *testing.T) {
	t.Parallel()
	readOnly := platform.NewPlatformError(platform.ErrInvalidParameter, "Record is read only.", "")
	readOnly.APICode = "recordIsReadOnly"
	held := []platform.ProjectEnvVar{{ID: "pe-foo", Key: "FOO", Content: "old"}, {ID: "pe-bar", Key: "BAR", Content: "old"}}
	for _, tc := range []struct {
		name    string
		mock    *platform.Mock
		args    map[string]any
		says    []string
		restart string
	}{
		{
			name: "a service's set", mock: readersMock().WithError("UpdateServiceEnvVar", readOnly).
				WithAppVersionUserData("av-worker", []platform.ServiceEnvVar{{Key: "GREETER", Content: "${api_GREETER_TOKEN}"}}),
			args:    map[string]any{"action": "set", "serviceHostname": "api", "variables": []any{"GREETER_TOKEN=<@generateRandomString(<32>)>", "TOKEN=x"}},
			says:    []string{"zerops.yaml", "stored `GREETER_TOKEN`"},
			restart: "worker",
		},
		{
			name: "a Shared set", mock: readersMock().WithProjectEnv(held[1:]).WithError("UpdateProjectEnv", readOnly),
			args:    map[string]any{"action": "set", "project": true, "variables": []any{"FOO=new", "BAR=new"}},
			says:    []string{"Record is read only", "stored `FOO`"},
			restart: "api",
		},
		{
			name: "a service's delete", mock: readersMock().
				WithServiceEnv("svc-api", []platform.ServiceEnvVar{{ID: "u-tok", Key: "TOKEN", Content: "t"}, {ID: "u-last", Key: "LAST", Content: "t"}}).
				WithProcess(&platform.Process{ID: "proc-envdel-u-tok", Status: platform.ProcessStatusFinished}),
			args:    map[string]any{"action": "delete", "serviceHostname": "api", "variables": []any{"TOKEN", "LAST"}},
			says:    []string{"refused", "deleted `TOKEN`"},
			restart: "worker",
		},
		{
			name: "a Shared delete", mock: readersMock().WithProjectEnv(held),
			args:    map[string]any{"action": "delete", "project": true, "variables": []any{"FOO", "BAR"}},
			says:    []string{"refused", "deleted `FOO`"},
			restart: "api",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			client := refusesEnvDelete{Client: tc.mock, id: "u-last"}
			if tc.args["project"] == true {
				client.id = "pe-bar"
			}
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterEnv(srv, client, "proj-1", "zcp", WithVaultAsks(stateDir))

			result := callTool(t, srv, "zerops_env", tc.args)
			text := resultText(t, result)

			if !result.IsError {
				t.Errorf("answer %s, want the refusal", text)
			}
			for _, want := range append(tc.says, tc.restart) {
				if !strings.Contains(text, want) {
					t.Errorf("answer %s, want %q in it", text, want)
				}
			}
			if tc.mock.CallCount("RestartService") == 0 {
				t.Error("nothing that reads the changed variable was restarted")
			}
			if tc.name != "a service's set" {
				return
			}
			envs, err := tc.mock.GetServiceEnv(t.Context(), "svc-api")
			if err != nil {
				t.Fatal(err)
			}
			at := slices.IndexFunc(envs, func(env platform.ServiceEnvVar) bool { return env.Key == "GREETER_TOKEN" })
			if at < 0 {
				t.Fatal("GREETER_TOKEN is not stored")
			}
			if drawn, err := ops.GeneratedEnv(stateDir, "api", "GREETER_TOKEN", envs[at].ID, envs[at].LastUpdate); err != nil || !drawn {
				t.Errorf("GREETER_TOKEN recorded as drawn %t, %v; want it recorded", drawn, err)
			}
			if strings.Contains(text, envs[at].Content) {
				t.Error("the answer shows the stored value")
			}
		})
	}
}

// witness: internal/tools/env_ai_key.go | if err != nil && (set == nil || len(set.Stored) == 0) { → if err != nil {
func TestEnvWrite_ETAikey_AKeyStoredWithoutItsAddressSaysSo(t *testing.T) {
	fake := newAIKeyHQ(t, http.StatusOK, strings.Replace(aiKeyAnswer, "%s", orgKeyFixture, 1))
	mock := aiKeyMock().WithProjectEnv([]platform.ProjectEnvVar{{ID: "pe-base", Key: "NEBIUS_BASE_URL", Content: "old"}}).
		WithError("UpdateProjectEnv", platform.NewPlatformError(platform.ErrAPIError, "refused", ""))
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	linkAt(t, fake.srv.URL, "proj-1")
	RegisterEnv(srv, mock, "proj-1", "zcp", WithOrgAIKey(fake.srv.Client()))

	result := callTool(t, srv, "zerops_env", map[string]any{"action": "ai-key"})

	if text := resultText(t, result); !result.IsError || !strings.Contains(text, "stored `NEBIUS_API_KEY`") || strings.Contains(text, orgKeyFixture) {
		t.Errorf("answer %s, want the refusal with the stored key's name alone", text)
	}
	if got := mock.CallCount("RestartService"); got != 1 {
		t.Errorf("%d restarts, want the key's one reader restarted", got)
	}
}

// witness: internal/tools/env_request.go | done.withdrawn = append(done.withdrawn, → _ = append(done.withdrawn,
// witness: internal/tools/env_request.go | if ask.DeclinedAt.IsZero() && ask.AnsweredAt.IsZero() && → if
// witness: internal/tools/env_request.go | restoreAsks(stateDir, slices.DeleteFunc(forgotten, → _ = (slices.DeleteFunc(forgotten,
func TestEnvWrite_ETWithdrawn_ADeleteNamesTheRequestsItClosed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		held      []string
		asked     []string
		declined  string
		deletes   []string
		refused   bool
		withdrawn []string
	}{
		{name: "one never answered", asked: []string{"ONE"}, deletes: []string{"ONE"}, withdrawn: []string{"ONE"}},
		{name: "two never answered", asked: []string{"ONE", "TWO"}, deletes: []string{"ONE", "TWO"}, withdrawn: []string{"ONE", "TWO"}},
		{name: "one beside a value asked for anew", held: []string{"TWO"}, asked: []string{"ONE", "TWO"}, deletes: []string{"ONE", "TWO"}, withdrawn: []string{"ONE", "TWO"}},
		{name: "one the person declined", held: []string{"ONE"}, asked: []string{"ONE"}, declined: "ONE", deletes: []string{"ONE"}},
		{name: "a value nobody was asked for", held: []string{"TWO"}, asked: []string{"ONE"}, deletes: []string{"TWO"}},
		{name: "a delete Zerops refuses", held: []string{"TWO"}, asked: []string{"ONE", "TWO"}, deletes: []string{"ONE", "TWO"}, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			mock := platform.NewMock().WithServices([]platform.ServiceStack{})
			held := make([]platform.ProjectEnvVar, 0, len(tc.held))
			for _, key := range tc.held {
				held = append(held, platform.ProjectEnvVar{ID: "pe-" + key, Key: key, Content: "x"})
				mock.WithProcess(&platform.Process{ID: "proc-projenvdel-pe-" + key, Status: platform.ProcessStatusFinished})
			}
			mock.WithProjectEnv(held)
			if tc.refused {
				mock.WithError("DeleteProjectEnv", platform.NewPlatformError(platform.ErrAPIError, "refused", ""))
			}
			for _, key := range tc.asked {
				req := sharedAsk(key)
				ask := ops.NewVaultAsk(req, time.Now())
				if key == tc.declined {
					ask.DeclinedAt = time.Now()
				}
				if _, _, err := ops.ClaimVaultAsk(stateDir, req, ask); err != nil {
					t.Fatal(err)
				}
			}
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterEnv(srv, mock, "proj-1", "", WithVaultAsks(stateDir))

			result := callTool(t, srv, "zerops_env", map[string]any{"action": "delete", "project": true, "variables": tc.deletes})
			text := resultText(t, result)

			if result.IsError != tc.refused {
				t.Fatalf("answer %s, want refused %t", text, tc.refused)
			}
			var answer struct {
				WithdrawnAsks []ops.WithdrawnAsk `json:"withdrawnAsks"`
			}
			if err := json.Unmarshal([]byte(text), &answer); err != nil {
				t.Fatalf("answer %s: %v", text, err)
			}
			got := make([]string, 0, len(answer.WithdrawnAsks))
			for _, ask := range answer.WithdrawnAsks {
				if ask.Scope != ops.EnvRequestScopeShared || ask.ServiceHostname != "" {
					t.Errorf("closed %+v, want the Shared vault named", ask)
				}
				got = append(got, ask.Key)
			}
			if !slices.Equal(got, tc.withdrawn) {
				t.Errorf("answer %s names the closed requests %v, want %v", text, got, tc.withdrawn)
			}
			if !tc.refused {
				return
			}
			for _, key := range tc.asked {
				if ask, found, err := ops.ReadVaultAsk(stateDir, sharedAsk(key)); err != nil || !found || !ask.DeclinedAt.IsZero() {
					t.Errorf("after the refused delete the request for %s = %+v, %t, %v; want it open", key, ask, found, err)
				}
			}
		})
	}
}
