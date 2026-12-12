package ops

import (
	"testing"
	"time"
)

// witness: internal/ops/preview_hold.go | path := filepath.Join(dir, strconv.Itoa(number)+"-"+strings.ReplaceAll(holder, string(filepath.Separator), "_")) → path := filepath.Join(dir, strconv.Itoa(number)+"-hold")
// witness: internal/ops/preview_hold.go | if until, err := time.Parse(time.RFC3339, strings.TrimSpace(string(body))); err == nil && now.Before(until) { → if true {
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
