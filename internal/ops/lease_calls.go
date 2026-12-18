package ops

import (
	"fmt"
	"slices"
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
			return fmt.Errorf("record %s's calls: %w", rec.alias(), err)
		}
	}
	return nil
}

func recordLeaseCalls(stateDir string, rec leaseRecord, calls []string) error {
	unlock, err := lockLeaseRecord(stateDir, rec.alias())
	if err != nil {
		return err
	}
	defer unlock()
	current, found, kept := leaseRecordToKeep(stateDir, rec)
	if kept != "" || !found {
		return nil
	}
	current.Calls = slices.Clone(calls)
	return writeLeaseRecordLocked(stateDir, current)
}
