package workflow

import (
	"os"
	"path/filepath"
	"testing"
)

// OA-HELD — An origin ask is held per repository until ended; a record that does not
// decode still reads as open, so a damaged file never lets a land through.
// witness: internal/workflow/hq_origin_ask.go | if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) { → if false {
func TestHQOriginAsk_OAHeld_HeldUntilEnded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, open, err := ReadHQOriginAsk(dir, "app"); err != nil || open {
		t.Fatalf("nothing asked read open=%v err=%v", open, err)
	}
	want := HQOriginAsk{URL: "https://github.com/acme/later", Repo: "app"}
	if err := RecordHQOriginAsk(dir, want); err != nil {
		t.Fatal(err)
	}
	got, open, err := ReadHQOriginAsk(dir, "app")
	if err != nil || !open || got != want {
		t.Fatalf("read %+v open=%v err=%v, want %+v", got, open, err, want)
	}
	if asks, err := HQOriginAsks(dir); err != nil || len(asks) != 1 || asks[0] != want {
		t.Fatalf("asks %+v err=%v", asks, err)
	}
	if err := EndHQOriginAsk(dir, "app"); err != nil {
		t.Fatal(err)
	}
	if err := EndHQOriginAsk(dir, "app"); err != nil {
		t.Fatalf("ending an ended ask: %v", err)
	}
	if _, open, _ := ReadHQOriginAsk(dir, "app"); open {
		t.Fatal("ended ask still open")
	}
	if err := RecordHQOriginAsk(dir, want); err != nil {
		t.Fatal(err)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "hq", "origin-asks", "*"))
	if len(matches) != 1 {
		t.Fatalf("records %v", matches)
	}
	if err := os.WriteFile(matches[0], []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, open, _ := ReadHQOriginAsk(dir, "app"); !open {
		t.Fatal("a record that does not decode read as no ask")
	}
}
