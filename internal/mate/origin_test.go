package mate

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
)

func liveStore(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "env.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func originFor(named, storePath string) string {
	getenv := func(k string) string {
		if k == hq.EnvOrigin {
			return named
		}
		return ""
	}
	return hq.IdentityFrom(getenv, func() string { return defaultOrigin(storePath) }).Origin
}

// witness: internal/hq/identity.go | if id.Origin == "" { → if true {
func TestHQOrigin_OriginNamed_Wins(t *testing.T) {
	if got := originFor("https://hq.example", liveStore(t, `{"projectId":"p"}`)); got != "https://hq.example" {
		t.Fatalf("origin %q, want the named https://hq.example", got)
	}
}

// witness: internal/mate/mate.go | return hq.ProductionOrigin → return ""
func TestHQOrigin_OriginProd_StoreReadsNamesNone(t *testing.T) {
	if got := originFor("", liveStore(t, `{"projectId":"p"}`)); got != hq.ProductionOrigin {
		t.Fatalf("origin %q, want production %s", got, hq.ProductionOrigin)
	}
}

// witness: internal/mate/mate.go | if _, err := LoadLiveEnv(storePath); err != nil { → if _, err := LoadLiveEnv(storePath); err != nil && false {
func TestHQOrigin_OriginUnread_AsksNobody(t *testing.T) {
	for name, path := range map[string]string{
		"absent":   filepath.Join(t.TempDir(), "missing.json"),
		"not json": liveStore(t, "{"),
	} {
		if got := originFor("", path); got != "" {
			t.Errorf("%s store: origin %q, want none", name, got)
		}
	}
}
