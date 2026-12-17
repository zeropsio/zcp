package tools

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
)

// witness: internal/tools/where_notices.go | if _, said := seen[n.Key]; said || len(lines) == whereNoticesShown { → if len(lines) == whereNoticesShown {
func TestWhereNotices_WGOnce_AnEventIsSaidOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	crash := ops.DevServerNotice{Key: "apppool-3|web|exit|1", Line: "Dev server web on apppool-3 ended unexpectedly"}
	if got := sayOnce(dir, []ops.DevServerNotice{crash}, now); len(got) != 1 || got[0] != crash.Line {
		t.Fatalf("first turn = %q, want the line", got)
	}
	if got := sayOnce(dir, []ops.DevServerNotice{crash}, now.Add(time.Minute)); len(got) != 0 {
		t.Fatalf("second turn = %q, want nothing", got)
	}
	again := ops.DevServerNotice{Key: "apppool-3|web|exit|2", Line: "Dev server web on apppool-3 ended unexpectedly again"}
	if got := sayOnce(dir, []ops.DevServerNotice{crash, again}, now.Add(2*time.Minute)); len(got) != 1 || got[0] != again.Line {
		t.Fatalf("a new event = %q, want only it", got)
	}
}

// witness: internal/tools/where_notices.go | if os.WriteFile(tmp, raw, 0o600) != nil || os.Rename(tmp, path) != nil { → if _, _ = os.WriteFile(tmp, raw, 0o600), os.Rename(tmp, path); false {
func TestWhereNotices_WGUnwritten_AnUnwritableSeenFileSaysNothing(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "gone")
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	crash := ops.DevServerNotice{Key: "k", Line: "line"}
	if got := sayOnce(dir, []ops.DevServerNotice{crash}, time.Now()); len(got) != 0 {
		t.Fatalf("sayOnce = %q with no seen file to write, want nothing", got)
	}
}
