// Tests for: ops/bundle/group_unplaced.go (group_setup_SENTENCES.md).
package bundle

import (
	"testing"
)

// witness: internal/ops/bundle/group_unplaced.go | in.Runtimes[i].ServiceEnvs = placed(r.ServiceEnvs) → _ = r
// witness: internal/ops/wiring/wiring.go | host = from + k + 1 → host = from
// witness: internal/ops/wiring/wiring.go | kindBare && hostKey.MatchString(key) → kindBare && addressKey.MatchString(key)
// witness: internal/ops/bundle/group_unplaced.go | || recipeBoolean.MatchString(value) →
// witness: internal/ops/bundle/group_unplaced.go | hosts, envs = append(hosts, stage.Hostname), → hosts, envs = append(hosts, "x"),
func TestGroupRecipeInputs_GSUnplaced_AnAddressOfNoServiceIsHeldBack(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		key, value string
		held       bool
	}{
		{"SMTP_HOST", "mailpit", true},
		{"SMTP_HOST", "mailpit.zerops:1025", true},
		{"API_URL", "http://api.zerops:3000", true},
		{"API_URL", "http://api.zerops.example:3000", false},
		{"MAILER_DSN", "smtp://user:pass@mailpit:1025", true},
		{"MAIL_API", "http://mailpit:8025/api", true},
		{"MAIL_URL", "mailpit:1025", true},
		{"ORIGINS", "https://mailpit-${zeropsSubdomainHost}-8025.prg1.zerops.app,https://app.example.com", false},
		{"PARTNER_URL", "https://partner-${zeropsSubdomainHost}.example.com", false},
		{"SMTP_HOST", "db", false},
		{"API_URL", "http://appstage:3000", false},
		{"SMTP_HOST", "smtp.example.com", false},
		{"API_URL", "https://example.com/mailpit", false},
		{"BIND_HOST", "localhost", false},
		{"BIND_HOST", "0.0.0.0", false},
		{"LOG_LEVEL", "info", false},
		{"LOGIN_REDIRECT_URL", "dashboard", false},
		{"API_URL", "api/v1", false},
		{"AUTH_TRUST_HOST", "true", false},
		{"MAILER_DSN", "smtp://apikey:k@smtp.example.com:587", false},
		{"DATABASE_URL", "postgres://admin:1234@10.0.0.5:5432/shop", false},
		{"HOME_URL", "shop://home", false},
		{"DB_URL", "${db_connectionString}", false},
	} {
		env := []ProjectEnvVar{{Key: tt.key, Value: tt.value}}
		in := GroupRecipeInputs{ProjectHostnames: []string{"db"}, ProjectEnvs: env, Runtimes: []GroupRuntime{{
			DevHostname: "appdev", ServiceEnvs: env, Stages: []GroupStage{{Hostname: "appstage", ServiceEnvs: env}},
		}}}
		out := in.Without(in.UnplacedAddresses())
		for where, left := range map[string][]ProjectEnvVar{"project": out.ProjectEnvs, "dev half": out.Runtimes[0].ServiceEnvs, "stage": out.Runtimes[0].Stages[0].ServiceEnvs} {
			if (len(left) == 0) != tt.held {
				t.Errorf("%s=%s of the %s: held back %v, want %v", tt.key, tt.value, where, len(left) == 0, tt.held)
			}
		}
		if env[0].Key != tt.key {
			t.Errorf("%s: the inputs the caller keeps changed", tt.key)
		}
	}
}
