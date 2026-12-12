package ops

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// witness: internal/ops/preview_hold.go | path := filepath.Join(dir, strconv.Itoa(number)+"-"+strings.ReplaceAll(holder, string(filepath.Separator), "_")) → path := filepath.Join(dir, strconv.Itoa(number)+"-hold")
// witness: internal/ops/preview_hold.go | err == nil && now.Before(until) { → err == nil && !until.IsZero() {
func TestPreviewHold_RBHold_EachRunHoldsUntilItsReleaseOrDeadline(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Now()
	held := func(number int, at time.Time) bool {
		var got bool
		if err := PreviewUnheld(dir, number, at, func(h bool) { got = h }); err != nil {
			t.Fatal(err)
		}
		return got
	}
	check, err := HoldPreview(dir, 7, "check", now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	build, err := HoldPreview(dir, 7, "build-1", now.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !held(7, now) || held(8, now) {
		t.Fatal("a held change reads unheld, or another change held")
	}
	check()
	if !held(7, now) {
		t.Fatal("a check's release let go of the build's hold")
	}
	if held(7, now.Add(3*time.Hour)) {
		t.Fatal("a hold outlived its deadline")
	}
	build()
	if held(7, now) {
		t.Fatal("a released change reads held")
	}
}

// witness: internal/ops/preview_hold.go | 	prunePreviewHolds(dir, now) → 	_ = now
// witness: internal/ops/preview_hold.go | if err != nil || !now.Before(until) || strings.HasSuffix(path, ".tmp") { → if err != nil || until.IsZero() || strings.HasSuffix(path, ".tmp") {
func TestPreviewHold_RBHoldPrune_ExpiredAndLeftoverHoldsAreRemoved(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Now()
	holds := filepath.Join(dir, previewHolds)
	if err := os.MkdirAll(holds, 0o700); err != nil {
		t.Fatal(err)
	}
	// A hand-over check of change 3 an older zcp left, and a write it cut.
	for name, body := range map[string]string{"3-check": now.Add(-time.Hour).UTC().Format(time.RFC3339), "3-check.tmp": "", "4-old": "not a deadline"} {
		if err := os.WriteFile(filepath.Join(holds, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := HoldPreview(dir, 7, "build-1", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := PreviewUnheld(dir, 9, now, func(bool) {}); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(holds)
	left := make([]string, 0, len(entries))
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if !slices.Equal(left, []string{".lock", "7-build-1"}) {
		t.Fatalf("holds left %q, want only the lock and the live build's", left)
	}
}
