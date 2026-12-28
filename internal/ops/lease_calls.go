package ops

import (
	"fmt"
	"slices"

	"github.com/zeropsio/zcp/internal/state/leases"
)

// RecordDraftCalls keeps, on each lease of app's Draft on branch, the parts
// of its affected set its part's values point at (calls, by the lease's
// pool), as the pass that last read the set found them (docs/spec-workflows.md
// §8 DP-44): the runs value orders the Draft's copies by them, as a change's
// previews by their records' calls. A lease whose pool calls lacks keeps none.
func RecordDraftCalls(stateDir, app, branch string, calls map[string][]string) error {
	records, err := readLeaseRecords(stateDir)
	if err != nil {
		return err
	}
	for _, rec := range records {
		if rec.HolderID != "" || rec.HQ == nil || rec.HQ.AppID != app || recordBranch(rec) != branch || slices.Equal(rec.Calls, calls[rec.PoolHostname]) {
			continue
		}
		if err := recordLeaseCalls(stateDir, rec, calls[rec.PoolHostname]); err != nil {
			return fmt.Errorf("record %s's calls: %w", rec.Alias(), err)
		}
	}
	return nil
}

func recordLeaseCalls(stateDir string, rec leases.Record, calls []string) error {
	held, err := holdLeaseRecord(stateDir, rec.Alias())
	if err != nil {
		return err
	}
	defer held.Release()
	current, found, kept := leaseRecordToKeep(rec, held.Read)
	if kept != "" || !found {
		return nil
	}
	current.Calls = slices.Clone(calls)
	return writeHeldLeaseRecord(stateDir, held, current)
}
