package topology

import "testing"

// TestDefaultSensitive — the name rule a value falls back on when nobody says.
func TestDefaultSensitive(t *testing.T) {
	t.Parallel()
	tests := []struct {
		key  string
		want bool
	}{
		{"APP_SECRET", true},
		{"GITHUB_TOKEN", true},
		{"APP_KEY", true},
		{"stripe_api_key", true},
		{"DB_PASSWORD", true},
		{"SMTP_PASS", true},
		{"SENTRY_DSN", true},
		{"PRIVATE_KEY_PEM", true},
		{"GOOGLE_CREDENTIALS", true},
		{"NODE_ENV", false},
		{"LOG_LEVEL", false},
		{"API_BASE_URL", false},
		// Public by design: a browser bundle ships it.
		{"STRIPE_PUBLISHABLE_KEY", false},
		{"NEXT_PUBLIC_STRIPE_KEY", false},
		{"PUBLIC_SECRET_KEY", true},
		// An admin's sign-in password is a secret too: the person shows it in Mate's vault.
		{"SUPERADMIN_PASSWORD", true},
		{"ADMIN_PASS", true},
		{"GRAFANA_ADMIN_PASSWORD", true},
		{"ADMIN_API_TOKEN", true},
	}
	for _, tt := range tests {
		if got := DefaultSensitive(tt.key); got != tt.want {
			t.Errorf("DefaultSensitive(%q) = %v, want %v", tt.key, got, tt.want)
		}
	}
}

// TestDefaultSensitiveValue_ESSetting_ASettingAboutASecretIsPlain — a name
// that ends in what it says about a secret is a setting, in doubt a secret.
// witness: internal/topology/env_sensitive.go | if ReadableByDesign(key) || namesSetting(key) { → if ReadableByDesign(key) {
// witness: internal/topology/env_sensitive.go | readsSecret(key) && opaqueValue(value) → readsSecret(key) && false
func TestDefaultSensitiveValue_ESSetting_ASettingAboutASecretIsPlain(t *testing.T) {
	t.Parallel()
	tests := []struct {
		key, value string
		want       bool
	}{
		{"JWT_SECRET_EXPIRES_IN", "7d", false},
		{"CACHE_KEY_PREFIX", "shop", false},
		{"TOKEN_TTL_SECONDS", "3600", false},
		{"SESSION_SECRET_NAME", "sid", false},
		{"ACCESS_KEY_IN", "x", true},
		{"PREFIX_KEY", "shop", true},
		{"PASSWORD_PROD", "shop", true},
		{"AWS_ACCESS_KEY_ID", "AKIA", true},
		{"PRIVATE_KEY_FILE", "/app/key", true},
		{"TOKEN_URL", "https://x", true},
		{"CACHE_KEY_PREFIX", "hB7nK2mQ9xLr7TbN", true},
		{"IMAGE_NAME", "hB7nK2mQ9xLr7TbN", false},
	}
	for _, tt := range tests {
		if got := DefaultSensitiveValue(tt.key, tt.value); got != tt.want {
			t.Errorf("DefaultSensitiveValue(%q, %q) = %v, want %v", tt.key, tt.value, got, tt.want)
		}
	}
}

// TestReadableByDesign — a public name stays readable even when its value is a
// secret zcp generates; an admin's sign-in password does not.
func TestReadableByDesign(t *testing.T) {
	t.Parallel()
	tests := []struct {
		key  string
		want bool
	}{
		{"STRIPE_PUBLISHABLE_KEY", true},
		{"NEXT_PUBLIC_API_URL", true},
		{"SUPERADMIN_PASSWORD", false},
		{"PUBLIC_SECRET_KEY", false},
		{"ADMIN_API_TOKEN", false},
		{"APP_SALT", false},
		{"NODE_ENV", false},
	}
	for _, tt := range tests {
		if got := ReadableByDesign(tt.key); got != tt.want {
			t.Errorf("ReadableByDesign(%q) = %v, want %v", tt.key, got, tt.want)
		}
	}
}

// TestDefaultSensitiveValue — a value made only of references is wiring: it holds no secret of
// its own, so it stays readable whatever its name, and the agent can still read how it is wired.
func TestDefaultSensitiveValue(t *testing.T) {
	t.Parallel()
	tests := []struct {
		key, value string
		want       bool
	}{
		{"DB_PASSWORD", "${db_password}", false},
		{"REDIS_PASS", " ${redis_password} ", false},
		{"APP_KEY", "${APP_KEY_SECRET}", false},
		{"DB_PASSWORD", "${db_password|lower}", false},
		{"DB_PASSWORD", "${db_password:-hunter2}", true},
		{"DB_PASSWORD", "hunter2", true},
		{"APP_KEY", "base64:${APP_KEY_SECRET}", true},
		{"DATABASE_URL", "postgresql://${db_user}:${db_password}@db/db", false},
		{"API_URL", "${zeropsSubdomainHost}", false},
	}
	for _, tt := range tests {
		if got := DefaultSensitiveValue(tt.key, tt.value); got != tt.want {
			t.Errorf("DefaultSensitiveValue(%q, %q) = %v, want %v", tt.key, tt.value, got, tt.want)
		}
	}
}
