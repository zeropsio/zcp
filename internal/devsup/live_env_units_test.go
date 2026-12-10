package devsup

import (
	"os"
	"path/filepath"
	"slices"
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
