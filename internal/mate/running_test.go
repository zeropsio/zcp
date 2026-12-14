package mate

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zeropsio/zcp/internal/loader"
)

// R-ID: review 12-13 S8 (one installed-version authority)
// witness: internal/mate/mate.go | if c := st.Committed[loader.ComponentMate]; c.Version != "" { → if c := st.Committed[loader.ComponentMate]; c.Version == "x" {
func TestRunningVersion_RunningCommitted_ReadsTheLoadersMate(t *testing.T) {
	link := filepath.Join(t.TempDir(), "current")
	must(t, os.MkdirAll(filepath.Join(link, "node_modules", "zerops-mate"), 0o755))
	must(t, os.WriteFile(filepath.Join(link, "node_modules", "zerops-mate", "package.json"), []byte(`{"version":"0.16.1"}`), 0o644))
	store := loader.Store{Dir: t.TempDir()}
	if v, err := runningVersionIn(store, link); err != nil || v != "0.16.1" {
		t.Fatalf("not crossed: got %q, %v; want npm's 0.16.1", v, err)
	}
	must(t, os.WriteFile(store.StatePath(), []byte(`{"schema":1,"committed":{"mate":{"version":"0.17.0"}}}`), 0o644))
	if v, err := runningVersionIn(store, link); err != nil || v != "0.17.0" {
		t.Fatalf("crossed: got %q, %v; want the loader's 0.17.0", v, err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
