package update_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/update"
)

// IP-STORE: the store seeds a last-good only once, links only a version it holds, refuses a record
// of a newer schema, and keeps every request until the updater takes it.
// witness: internal/update/store.go | if s.LastGood() != "" { → if false {
func TestStore_IPStore_SeedLinkRecordRequests(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	s := update.StoreAt(home)
	bin := filepath.Join(t.TempDir(), "zcp")
	if err := os.WriteFile(bin, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if s.Crossed() {
		t.Fatal("an empty store says it crossed")
	}
	if err := s.Seed(bin, "v9.1.0"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.Seed(bin, "v9.2.0"); err != nil {
		t.Fatal(err)
	}
	if got := s.LastGood(); got != "v9.1.0" || !s.Crossed() {
		t.Fatalf("last-good = %q after a second seed, want the first one kept", got)
	}
	if err := s.Link("v9.9.9"); err == nil {
		t.Error("linked last-good to a version the store does not hold")
	}
	if err := s.Place("v9.2.0", bin); err != nil {
		t.Fatal(err)
	}
	if err := s.Link("v9.2.0"); err != nil || s.LastGood() != "v9.2.0" {
		t.Fatalf("link v9.2.0: %v, last-good %q", err, s.LastGood())
	}
	s.Prune("")
	if _, err := os.Stat(s.Binary("v9.1.0")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("prune kept v9.1.0: %v", err)
	}

	rec, err := s.ReadRecord()
	if err != nil || rec.Phase != update.PhaseIdle {
		t.Fatalf("missing record = %+v, %v; want idle", rec, err)
	}
	if err := s.WriteRecord(update.Record{Phase: update.PhaseJudging, What: update.WhatZCP, To: "v9.3.0", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if rec, err := s.ReadRecord(); err != nil || rec.Phase != update.PhaseJudging || rec.To != "v9.3.0" {
		t.Fatalf("record = %+v, %v", rec, err)
	}
	if err := os.WriteFile(s.RecordPath(), []byte(`{"schema":99,"phase":"idle"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadRecord(); !errors.Is(err, update.ErrNewerSchema) {
		t.Errorf("newer record: %v, want ErrNewerSchema", err)
	}

	if err := s.AddRequest(update.WhatZCP, "v9.3.0", true); err != nil {
		t.Fatal(err)
	}
	if err := s.AddRequest(update.WhatMate, "0.16.5-dev.abc", false); err != nil {
		t.Fatal(err)
	}
	paths, reqs := s.Requests()
	if len(paths) != 2 || reqs[0].To != "v9.3.0" || !reqs[0].Force || reqs[0].What != "" || reqs[1].What != update.WhatMate {
		t.Fatalf("requests = %+v", reqs)
	}
}
