package mate_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
)

// witness: internal/mate/checks.go | if ended, err := time.Parse(time.RFC3339Nano, c.EndedAt); err == nil && now.Sub(ended) > checkKept { → if false {
// witness: internal/mate/checks.go | if c.App == app && c.Repo == repo && c.Number == number { → if false {
func TestStatus_MSChecks_OneCheckPerDraftKeptADay(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "status.json")
	now := time.Date(2026, 12, 12, 16, 0, 0, 0, time.UTC)
	write := func(number int, head, state, endedAt string) {
		t.Helper()
		if err := mate.UpdateCheck(path, "app", "web", number, now, func(c *mate.Check) bool {
			*c = mate.Check{Head: head, State: state, EndedAt: endedAt}
			return true
		}); err != nil {
			t.Fatal(err)
		}
	}
	write(7, "old", mate.CheckFailed, now.Add(-25*time.Hour).Format(time.RFC3339Nano))
	write(8, "a", mate.CheckRunning, "")
	write(8, "b", mate.CheckRunning, "")
	status, err := mate.ReadStatus(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Checks) != 1 || status.Checks[0].Number != 8 || status.Checks[0].Head != "b" {
		t.Fatalf("checks = %+v, want only Draft 8 at b", status.Checks)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Checks []map[string]json.RawMessage `json:"checks"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if told, ok := doc.Checks[0]["told"]; !ok || string(told) != "false" || string(doc.Checks[0]["parts"]) != "[]" {
		t.Fatalf("entry %s carries no told boolean or parts list", raw)
	}
	if err := mate.UpdateCheck(path, "app", "web", 8, now, func(*mate.Check) bool { return false }); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(path); !bytes.Equal(again, raw) {
		t.Fatalf("an unchanged check rewrote the file")
	}
}
