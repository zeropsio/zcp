package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// witness: internal/tools/standup_pooled.go | at != "" { → true {
func TestStandup_SRRunning_NamesTheStartOnlyWhenKnown(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ doc, want string }{
		{`{"schemaVersion":1,"standup":{"state":"running","startedAt":"2026-10-01T10:05:00Z"}}`, "started none. It started at 2026-10-01T10:05:00Z. Call"},
		{`{"schemaVersion":1,"standup":{"state":"running"}}`, "started none. Call"},
	} {
		path := filepath.Join(t.TempDir(), "status.json")
		if err := os.WriteFile(path, []byte(tc.doc), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := runningStandupLine(path, "Call zerops_standup again"); !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.doc, got, tc.want)
		}
	}
}
