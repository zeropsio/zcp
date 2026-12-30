package devsup

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// witness: internal/devsup/live_env.go | base = withOverlay(base, live()) → base = withOverlay(base, nil)
func TestStartEnv_LVLive_LiveStoreOverBootEnvOverlayOverBoth(t *testing.T) {
	t.Parallel()
	store := filepath.Join(t.TempDir(), "env.json")
	if err := os.WriteFile(store, []byte(`{"DATABASE_URL":"postgresql://db:pw@db:5432/db","PORT":"9000","EMPTY":"","APP_KEY":"live"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got := serverStartEnv([]string{"PATH=/bin", "PORT=8000", "EMPTY=boot"}, func() map[string]string { return ReadLiveEnv(store) }, map[string]string{"APP_KEY": "overlay"})
	for _, want := range []string{"PATH=/bin", "PORT=9000", "EMPTY=boot", "DATABASE_URL=postgresql://db:pw@db:5432/db", "APP_KEY=overlay"} {
		if !slices.Contains(got, want) {
			t.Errorf("start env lacks %q: %v", want, got)
		}
	}
	if slices.Contains(got, "PORT=8000") || slices.Contains(got, "APP_KEY=live") {
		t.Errorf("a replaced value survived: %v", got)
	}
	if ReadLiveEnv(filepath.Join(t.TempDir(), "missing.json")) != nil {
		t.Error("a missing store reads as variables")
	}
}

// witness: internal/devsup/live_env.go | base := append([]string{viteAllowedHosts}, boot...) → base := boot
func TestStartEnv_LVViteHosts_InternalNamesAllowedUnlessTheServiceNamesItsOwn(t *testing.T) {
	t.Parallel()
	const name = "__VITE_ADDITIONAL_SERVER_ALLOWED_HOSTS="
	// The last value of a name is the one a process sees.
	seen := func(env []string) string {
		value := ""
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, name); ok {
				value = v
			}
		}
		return value
	}
	own := func() map[string]string {
		return map[string]string{"__VITE_ADDITIONAL_SERVER_ALLOWED_HOSTS": "app.example.com"}
	}
	got := []string{
		seen(serverStartEnv([]string{"PATH=/bin"}, nil, nil)),
		seen(serverStartEnv([]string{"PATH=/bin", name + "boot.example.com"}, nil, nil)),
		seen(serverStartEnv([]string{"PATH=/bin"}, own, nil)),
	}
	if want := []string{".zerops", "boot.example.com", "app.example.com"}; !slices.Equal(got, want) {
		t.Errorf("allowed hosts = %v, want %v", got, want)
	}
}
