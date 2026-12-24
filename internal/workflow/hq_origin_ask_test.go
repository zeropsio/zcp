package workflow

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
)

// OA-HELD — An origin ask is held per repository until ended; a record that does not
// decode still reads as open, so a damaged file never lets a land through.
// witness: internal/workflow/hq_origin_ask.go | return ask, true, nil → return ask, ask.URL != "", nil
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

// witness: internal/workflow/hq_origin_ask.go | unlock, err := lockHQChangeFile(hqChangeLockPath(path, "lock"), hqChangeWriteWait) → unlock, err := func() {}, error(nil)
func TestRecordHQOriginLetGo_OABothStand_TwoWritersOfOneRepositoryKeepEachOthersLine(t *testing.T) {
	t.Parallel()
	const asked, other = "https://github.com/acme/shop", "https://github.com/acme/later"
	for _, tc := range []struct {
		name string
		// first is what the writer holding the record writes, second the one that came meanwhile.
		first    HQOriginLetGoRecord
		second   func(dir string) error
		answered map[string]bool
	}{
		{"two addresses", HQOriginLetGoRecord{URL: other},
			func(dir string) error { return RecordHQOriginLetGo(dir, HQOriginAsk{URL: asked, Repo: "app"}, true) },
			map[string]bool{asked: false, other: false}},
		{"an address the agent lets go of while the person answers it", HQOriginLetGoRecord{URL: asked},
			func(dir string) error {
				return RecordHQOriginAnswered(dir, HQOriginAsk{URL: asked, Repo: "app"}, true)
			},
			map[string]bool{asked: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, hqOriginLetGoDir, "app.json")
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				release, err := lockHQChangeFile(hqChangeLockPath(path, "lock"), 0)
				if err != nil {
					t.Fatal(err)
				}
				second := make(chan error, 1)
				go func() { second <- tc.second(dir) }()
				synctest.Wait()
				if err := atomicWriteJSON(filepath.Dir(path), ".let-go-*.tmp", path, []HQOriginLetGoRecord{tc.first}); err != nil {
					t.Fatal(err)
				}
				release()
				if err := <-second; err != nil {
					t.Fatal(err)
				}
				records, err := HQOriginLetGo(dir, "app")
				if err != nil {
					t.Fatal(err)
				}
				got := map[string]bool{}
				for _, l := range records {
					got[l.URL] = l.Answered
				}
				if !maps.Equal(got, tc.answered) {
					t.Errorf("the record holds %v, want %v (address: answered by the person)", got, tc.answered)
				}
			})
		})
	}
}
