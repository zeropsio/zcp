package tools

import (
	"strings"
	"testing"
)

// PR-VOLSETUP: the answer after a retire that deleted the code volume says the
// app's setup still lists it and names the call that takes it out of there; a
// retire without one says nothing of it.
// Breaks: the volume is gone here, every new environment still gets it, and
// nobody said so.
//
// witness: internal/tools/workflow_pool_migrate_retire.go | v.Gaps = rec.gaps() → v.Gaps = (&poolRetireRecord{}).gaps()
func TestPoolMigrateRetire_PRVolSetup_TheAnswerNamesTheCallForTheVolume(t *testing.T) {
	t.Parallel()
	const call = `action="group-recipe" service="vol"`
	for name, tc := range map[string]struct {
		volume *poolRetireVolume
		says   bool
	}{
		"a code volume deleted": {&poolRetireVolume{Hostname: "vol", ServiceID: "svc-vol"}, true},
		"no code volume":        {nil, false},
	} {
		rec := &poolRetireRecord{Dev: "appdev", DevServiceID: "svc-dev", CodeVolume: tc.volume, Phase: poolRetireRetired}
		if gaps := strings.Join(rec.view().Gaps, "\n"); strings.Contains(gaps, call) != tc.says {
			t.Errorf("%s: %s", name, gaps)
		}
	}
}
