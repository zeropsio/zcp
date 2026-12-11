package updater

import (
	"time"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/update"
)

// Status is the updater key of `zcp mate status` (docs/mate-contract.md, the updater seam, protocol 2), read from
// the record and both last-goods; nil with no Mate installed. A record this zcp cannot read (a newer
// schema) shows idle: the next run, of the newer zcp, says more.
func Status(store update.Store, v mate.Versions) *mate.UpdaterStatus {
	if v.Current == "" {
		return nil
	}
	s := &mate.UpdaterStatus{Protocol: 2, Phase: mate.PhaseIdle, RunningVersion: v.Current, ZCPVersion: store.LastGood()}
	rec, err := store.ReadRecord()
	if err != nil {
		return s
	}
	switch {
	case rec.Phase == update.PhaseJudging || rec.Phase == update.PhaseRollingBack ||
		(rec.Phase == update.PhaseDraining && rec.DrainBootID != ""):
		s.Phase, s.To = mate.PhaseUpdating, rec.What+" "+rec.To
	case rec.Postponed != "":
		s.Phase, s.PostponedWhy, s.PostponedFor = mate.PhasePostponed, rec.Postponed, rec.PostponedFor
		s.PostponedSince = rec.PostponedAt.UTC().Format(time.RFC3339)
	case rec.FailedMate != "" && rec.FailedMate == rec.Failed && mate.VersionOlder(v.LastGood, rec.FailedMate):
		s.Phase, s.FailedVersion = mate.PhaseRolledBack, rec.FailedMate
	case rec.FailedZCP != "" && rec.FailedZCP == rec.Failed && update.Newer(rec.FailedZCP, s.ZCPVersion):
		s.Phase, s.FailedVersion = mate.PhaseRolledBack, "zcp "+rec.FailedZCP
	}
	return s
}
