package workflow

import (
	"maps"
	"testing"

	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/workflow/service_meta.go | if kept.Intent != was.Intent && (kept.Intent == topology.PublicAccessNone || → if (kept.Intent == topology.PublicAccessNone ||
// witness: internal/workflow/service_meta.go | was.Intent == topology.PublicAccessNone && kept.Intent == topology.PublicAccessSubdomain) { → kept.Intent == topology.PublicAccessSubdomain) {
// witness: internal/workflow/pool_pair.go | 	out.moveTierAccess(dev, move.Pool) →
// witness: internal/workflow/bootstrap_outputs.go | meta.TierAccessOwed[hostname] = change → _ = change
// witness: internal/workflow/bootstrap_outputs.go | if change, owed := existing.TierAccessOwed[hostname]; owed { → if change := 0; false {
func TestChangePublicAccess_MetaTierOwed_OnlyAClosingOrAReopening(t *testing.T) {
	t.Parallel()
	const none, auto, open, domain = topology.PublicAccessNone, topology.PublicAccessAuto, topology.PublicAccessSubdomain, topology.PublicAccessDomain
	for _, tc := range []struct {
		was, now topology.PublicAccessIntent
		owed     bool
	}{
		{auto, none, true}, {open, none, true}, {domain, none, true}, {none, open, true},
		{none, domain, false}, {auto, open, false}, {open, domain, false},
	} {
		dir := t.TempDir()
		m := &ServiceMeta{Hostname: "appdev", Mode: topology.PlanModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}},
			HQ: &HQRepoRef{Repo: "app"}, BootstrapSession: "s", BootstrappedAt: "2026-12-01"}
		for _, host := range []string{"appdev", "appstage"} {
			m.SetPublicAccess(host, topology.PublicAccessRecord{Intent: tc.was})
		}
		if err := WriteServiceMeta(dir, m); err != nil {
			t.Fatal(err)
		}
		for _, host := range []string{"appdev", "appstage"} {
			if _, err := ChangePublicAccess(dir, host, func(rec topology.PublicAccessRecord) topology.PublicAccessRecord {
				rec.SubdomainEnabledByZcpAt = "2026-12-02T00:00:00Z"
				return rec
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := ChangePublicAccess(dir, host, func(rec topology.PublicAccessRecord) topology.PublicAccessRecord {
				rec.Intent = tc.now
				return rec
			}); err != nil {
				t.Fatal(err)
			}
		}
		onPool, err := MigratePairToPool(dir, appPoolMove())
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]int{}
		if tc.owed {
			want = map[string]int{appPoolMove().Pool: 0, "appstage": 0}
		}
		if !maps.Equal(onPool.TierAccessOwed, want) {
			t.Errorf("%s to %s owes the recipe %v, want %v", tc.was, tc.now, onPool.TierAccessOwed, want)
		}
		if tc.owed {
			onPool.TierAccessOwed["appstage"], want["appstage"] = 4, 4
		}
		again := &ServiceMeta{Hostname: onPool.Hostname, Stages: onPool.Stages}
		mergeExistingMeta(again, onPool)
		if !maps.Equal(again.TierAccessOwed, want) {
			t.Errorf("%s to %s, recorded again, owes the recipe %v, want %v", tc.was, tc.now, again.TierAccessOwed, want)
		}
	}
}
