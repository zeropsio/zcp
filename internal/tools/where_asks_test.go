package tools

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// witness: internal/tools/where.go | openAskNotices(g.openAsks), → openAskNotices(nil),
// witness: internal/tools/where.go | if asks[0].Scope == ops.EnvRequestScopeService { → if false {
// witness: internal/ops/vault_ask.go | 		if !ask.DeclinedAt.IsZero() || !ask.AnsweredAt.IsZero() { → 		if !ask.AnsweredAt.IsZero() {
// witness: internal/ops/vault_ask.go | return !ask.AnsweredAt.IsZero() }), err → return false }), err
// witness: internal/ops/vault_ask.go | 		if !ask.AnsweredBy(req) { → 		if req != nil {
func TestWhere_WGAsks_NamesTheValuesThatStillWait(t *testing.T) {
	t.Parallel()
	shared := func(key string) ops.VaultAsk {
		return ops.VaultAsk{Key: key, Label: key, Scope: ops.EnvRequestScopeShared}
	}
	api := ops.VaultAsk{Key: "STRIPE_KEY", Label: "Stripe key", Scope: ops.EnvRequestScopeService, ServiceHostname: "api"}
	declined := shared("SHOP_EMAIL")
	declined.DeclinedAt = time.Date(2026, 12, 25, 2, 0, 0, 0, time.UTC)
	const starts = "Vault values that wait on the person: "
	for _, tc := range []struct {
		name  string
		asks  []ops.VaultAsk
		saved []platform.ProjectEnvVar
		want  string // "" says nothing of vault values
	}{
		{"two open", []ops.VaultAsk{shared("SHOP_EMAIL"), shared("SHOP_PASSWORD")}, nil,
			starts + "Shared/SHOP_EMAIL, Shared/SHOP_PASSWORD. One they said no to in the chat, now or earlier, you close yourself (zerops_env action=\"withdraw\" project=true key=\"SHOP_EMAIL\")"},
		{"a service's own", []ops.VaultAsk{api}, nil, starts + "api/STRIPE_KEY. One they said no to in the chat, now or earlier, you close yourself (zerops_env action=\"withdraw\" serviceHostname=\"api\" key=\"STRIPE_KEY\")"},
		{"declined", []ops.VaultAsk{declined}, nil, ""},
		{"saved", []ops.VaultAsk{shared("SHOP_EMAIL")}, []platform.ProjectEnvVar{{ID: "e1", Key: "SHOP_EMAIL", Content: "a@b.c"}}, ""},
		{"saved with no value", []ops.VaultAsk{shared("SHOP_EMAIL")}, []platform.ProjectEnvVar{{ID: "e1", Key: "SHOP_EMAIL"}}, starts + "Shared/SHOP_EMAIL"},
		{"none asked", nil, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for _, ask := range tc.asks {
				req := &ops.EnvRequestResult{Key: ask.Key, Scope: ask.Scope, ServiceHostname: ask.ServiceHostname}
				if _, claimed, err := ops.ClaimVaultAsk(dir, req, ask); err != nil || !claimed {
					t.Fatalf("claim: %v %v", claimed, err)
				}
			}
			client := platform.NewMock().WithProject(&platform.Project{ID: "proj-1", Name: "proj"}).
				WithServices([]platform.ServiceStack{{ID: "svc-api", Name: "api"}}).WithProjectEnv(tc.saved)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				deps := ops.LeaseDeps{Client: client, ProjectID: "proj-1", StateDir: dir,
					Swarm: func(string, string) ops.SwarmAPI { return retireSwarm{} }}
				got, err := WhereAnswer(ctx, deps, runtime.Info{}, nil, time.Now())
				if err != nil {
					t.Fatalf("where: %v", err)
				}
				if tc.want == "" && strings.Contains(got, "Vault values") {
					t.Errorf("answer names a value nobody waits for: %q", got)
				}
				if !strings.Contains(got, tc.want) {
					t.Errorf("answer %q lacks %q", got, tc.want)
				}
			})
			open, _ := ops.SharedAsks(dir)
			if tc.name == "saved" && len(open) != 0 {
				t.Errorf("a saved value's ask still counts as asked: %v", open)
			}
		})
	}
}
