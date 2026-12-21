package update_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zeropsio/zcp/internal/testexec"
	"github.com/zeropsio/zcp/internal/update"
)

// IP-STORE: the store reads what an older zcp's updater left: last-good, the record and the requests.
// witness: internal/update/store.go | if r.Schema > RecordSchema { → if false {
func TestStore_IPStore_ReadsWhatTheUpdaterLeft(t *testing.T) {
	t.Parallel()
	s := update.StoreAt(t.TempDir())
	if s.Crossed() || s.LastGood() != "" {
		t.Fatal("an empty store says it crossed")
	}
	if rec, err := s.ReadRecord(); err != nil || rec.Phase != update.PhaseIdle {
		t.Fatalf("missing record = %+v, %v; want idle", rec, err)
	}
	if err := os.MkdirAll(filepath.Dir(s.Binary("v9.2.0")), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := testexec.WriteFile(s.Binary("v9.2.0"), []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("versions", "v9.2.0"), s.LastGoodLink()); err != nil {
		t.Fatal(err)
	}
	if s.LastGood() != "v9.2.0" || !s.Crossed() {
		t.Fatalf("last-good %q, crossed %v", s.LastGood(), s.Crossed())
	}

	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(s.RecordPath(), `{"schema":1,"phase":"judging","what":"zcp","to":"v9.3.0"}`)
	if rec, err := s.ReadRecord(); err != nil || rec.Phase != update.PhaseJudging || rec.To != "v9.3.0" {
		t.Fatalf("record = %+v, %v", rec, err)
	}
	write(s.RecordPath(), `{"schema":99,"phase":"idle"}`)
	if _, err := s.ReadRecord(); !errors.Is(err, update.ErrNewerSchema) {
		t.Errorf("newer record: %v, want ErrNewerSchema", err)
	}

	requests := filepath.Join(s.Dir, "requests")
	write(filepath.Join(requests, "1-1.json"), `{"schema":1,"to":"v9.3.0","force":true}`)
	write(filepath.Join(requests, "2-1.json"), `{"schema":1,"what":"mate","to":"0.16.5-dev.abc"}`)
	write(filepath.Join(requests, "3-1.json"), `{"schema":99,"to":"v9.9.9"}`)
	paths, reqs := s.Requests()
	if len(paths) != 3 || reqs[0].To != "v9.3.0" || !reqs[0].Force || reqs[0].What != "" || reqs[1].What != update.WhatMate || reqs[2] != (update.Request{}) {
		t.Fatalf("requests = %+v", reqs)
	}
}

// IP-EXEC: the exec rule starts a part's candidate only while the record holds it in flight for this
// container boot.
// witness: internal/update/inplace.go | r.Boot == boot && → true &&
func TestExecTarget_IPExec_CandidateOnlyForItsBoot(t *testing.T) {
	t.Parallel()
	judging := update.Record{Phase: update.PhaseJudging, What: update.WhatZCP, To: "v9.3.0", Boot: "b1"}
	tests := []struct {
		name     string
		rec      update.Record
		what     string
		boot     string
		lastGood string
		want     string
	}{
		{"the candidate in flight for this boot", judging, update.WhatZCP, "b1", "v9.2.0", "v9.3.0"},
		{"another boot runs last-good", judging, update.WhatZCP, "b2", "v9.2.0", ""},
		{"the other part runs last-good", judging, update.WhatMate, "b1", "v9.2.0", ""},
		{"a candidate that is last-good is no candidate", judging, update.WhatZCP, "b1", "v9.3.0", ""},
		{"a failed candidate never runs", update.Record{Phase: update.PhaseJudging, What: update.WhatZCP, To: "v9.3.0", Boot: "b1", Failed: "v9.3.0"}, update.WhatZCP, "b1", "v9.2.0", ""},
		{"rolling back runs last-good", update.Record{Phase: update.PhaseRollingBack, What: update.WhatZCP, To: "v9.3.0", Boot: "b1"}, update.WhatZCP, "b1", "v9.2.0", ""},
		{"an idle record runs last-good", update.Record{Phase: update.PhaseIdle}, update.WhatZCP, "b1", "v9.2.0", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := update.ExecTarget(tt.rec, tt.what, tt.boot, tt.lastGood); got != tt.want {
				t.Errorf("ExecTarget = %q, want %q", got, tt.want)
			}
		})
	}
}
