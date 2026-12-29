package main

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/tools"
)

// witness: cmd/zcp/ask.go | answer, err = tools.AskDeclined(deps.StateDir, asked, openedAt) → answer, err = tools.AskDeclined(deps.StateDir, asked, openedAt.AddDate(-1, 0, 0))
// witness: internal/tools/ask_tell.go | if asked.Environment != "" && !ops.IsEnvironmentID(asked.Environment) { → if false {
// witness: cmd/zcp/ask.go | asked.Environment != "" && asked.Replace { → false {
// witness: cmd/zcp/ask.go | if id == "" { → if false {
// witness: internal/ops/vault_ask.go | if !found && req.Environment != "" { → if false {
// witness: internal/ops/vault_ask.go | if !found && req.Environment != "" { → if !found {
func TestAskCmd_AskCmd_AnswersByExitCode(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	req := &ops.EnvRequestResult{Key: "MAIL_KEY", Scope: ops.EnvRequestScopeShared}
	if _, _, err := ops.ClaimVaultAsk(stateDir, req, ops.NewVaultAsk(req, time.Now())); err != nil {
		t.Fatal(err)
	}
	elsewhere := &ops.EnvRequestResult{Key: "MAIL_KEY", Scope: ops.EnvRequestScopeShared, Environment: "p-1"}
	if _, _, err := ops.ClaimVaultAsk(stateDir, elsewhere, ops.NewVaultAsk(elsewhere, time.Now())); err != nil {
		t.Fatal(err)
	}
	live := func(bool) (tools.AskDeps, error) {
		return tools.AskDeps{Client: platform.NewMock().WithProjectEnv([]platform.ProjectEnvVar{{ID: "p", Key: "SET_KEY", Content: "value"}}), RT: runtime.Info{ProjectID: "proj-1"}, StateDir: stateDir}, nil
	}
	at := time.Now().Add(time.Second).Format(time.RFC3339Nano)
	for _, tt := range []struct {
		name string
		args []string
		code int
		want string
	}{
		{"set", []string{"held", "--key", "SET_KEY", "--json"}, 0, `{"held":true}`},
		{"not set", []string{"held", "--key", "MAIL_KEY", "--json"}, 0, `{"held":false}`},
		{"missing environment id", []string{"declined", "--key", "MAIL_KEY", "--environment", "", "--at", at, "--json"}, tools.LeaseReleaseExitFailed, "usage"},
		{"declined", []string{"declined", "--key", "MAIL_KEY", "--at", at, "--json"}, 0, `{"key":"MAIL_KEY","declined":true}`},
		{"told again", []string{"declined", "--key", "MAIL_KEY", "--at", at, "--json"}, 0, `{"key":"MAIL_KEY","declined":false}`},
		{"declined elsewhere", []string{"declined", "--key", "MAIL_KEY", "--environment", "p-1", "--at", at, "--json"}, 0, `{"key":"MAIL_KEY","declined":true}`},
		{"told again elsewhere", []string{"declined", "--key", "MAIL_KEY", "--environment", "p-1", "--at", at, "--json"}, 0, `{"key":"MAIL_KEY","declined":false}`},
		{"declined elsewhere, its ask not recorded", []string{"declined", "--key", "OLD_KEY", "--environment", "p-2", "--at", at, "--json"}, 0, `{"key":"OLD_KEY","declined":true}`},
		{"declined, none asked", []string{"declined", "--key", "OLD_KEY", "--at", at, "--json"}, 0, `{"key":"OLD_KEY","declined":false}`},
		{"a path elsewhere", []string{"declined", "--key", "MAIL_KEY", "--environment", "../x", "--at", at, "--json"}, tools.LeaseReleaseExitFailed, "no project id"},
		{"the Mate's own as a path", []string{"declined", "--key", "MAIL_KEY", "--environment", ".", "--at", at, "--json"}, tools.LeaseReleaseExitFailed, "no project id"},
		{"no time", []string{"declined", "--key", "MAIL_KEY", "--json"}, tools.LeaseReleaseExitFailed, "error"},
		{"no key", []string{"held", "--json"}, tools.LeaseReleaseExitFailed, "error"},
		{"replace elsewhere", []string{"held", "--key", "K", "--environment", "p", "--replace", "--json"}, tools.LeaseReleaseExitFailed, "usage"},
		{"no verb", nil, tools.LeaseReleaseExitFailed, "error"},
	} { // in order: "told again" reads what "declined" left
		var out bytes.Buffer
		if code := runAskCmd(tt.args, &out, live); code != tt.code {
			t.Fatalf("%s: exit %d, want %d: %s", tt.name, code, tt.code, out.String())
		}
		got := string(bytes.TrimSpace(out.Bytes()))
		if tt.code == 0 && got != tt.want || tt.code != 0 && (!json.Valid([]byte(got)) || !bytes.Contains(out.Bytes(), []byte(tt.want))) {
			t.Errorf("%s: %s, want %s", tt.name, got, tt.want)
		}
	}
}

// witness: cmd/zcp/mate.go | mateCapabilityOriginAnswered, mateCapabilityValueAsks) → mateCapabilityOriginAnswered)
func TestCapabilities_CapValueAsks_ListsTheValueAsks(t *testing.T) {
	t.Parallel()
	if !slices.Contains(mateCapabilities(), "value-asks") {
		t.Fatalf("capabilities %v lack value-asks", mateCapabilities())
	}
}
