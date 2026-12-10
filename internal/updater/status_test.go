package updater_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/update"
	"github.com/zeropsio/zcp/internal/updater"
)

// IP-STATUS: mate status's updater key is a projection of the record and both last-goods: updating
// while a candidate is in flight, postponed with the Mate's reason, rolled-back only while the failed
// version is newer than what runs, idle otherwise; protocol 2 and zcpVersion always.
// witness: internal/updater/status.go | (rec.Phase == update.PhaseDraining && rec.DrainBootID != ""): → (rec.Phase == update.PhaseDraining):
func TestStatus_IPStatus_PhaseFromRecord(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 10, 13, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		rec    update.Record
		phase  string
		to     string
		failed string
	}{
		{"no record", update.Record{}, mate.PhaseIdle, "", ""},
		{"judging", update.Record{Phase: update.PhaseJudging, What: update.WhatZCP, To: "v9.3.0"}, mate.PhaseUpdating, "zcp v9.3.0", ""},
		{"offered, not drained", update.Record{Phase: update.PhaseDraining, What: update.WhatMate, To: "0.17.0"}, mate.PhaseIdle, "", ""},
		{"drained", update.Record{Phase: update.PhaseDraining, What: update.WhatMate, To: "0.17.0", DrainBootID: "b"}, mate.PhaseUpdating, "mate 0.17.0", ""},
		{"postponed", update.Record{Phase: update.PhaseIdle, Postponed: "a turn runs", PostponedAt: at}, mate.PhasePostponed, "", ""},
		{"zcp rolled back", update.Record{Phase: update.PhaseIdle, Failed: "v9.3.0", FailedZCP: "v9.3.0"}, mate.PhaseRolledBack, "", "zcp v9.3.0"},
		{"zcp failure older than last-good", update.Record{Phase: update.PhaseIdle, Failed: "v9.1.0", FailedZCP: "v9.1.0"}, mate.PhaseIdle, "", ""},
		{"mate rolled back", update.Record{Phase: update.PhaseIdle, Failed: "0.17.0", FailedMate: "0.17.0"}, mate.PhaseRolledBack, "", "0.17.0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := update.StoreAt(t.TempDir())
			bin := filepath.Join(t.TempDir(), "zcp")
			if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := s.Seed(bin, "v9.2.0"); err != nil {
				t.Fatal(err)
			}
			if tt.name != "no record" {
				if err := s.WriteRecord(tt.rec); err != nil {
					t.Fatal(err)
				}
			}
			got := updater.Status(s, mate.Versions{Current: "0.16.0", LastGood: "0.16.0"})
			if got.Protocol != 2 || got.ZCPVersion != "v9.2.0" || got.Phase != tt.phase || got.To != tt.to || got.FailedVersion != tt.failed {
				t.Errorf("status = %+v, want phase %s to %q failed %q", *got, tt.phase, tt.to, tt.failed)
			}
		})
	}
}
