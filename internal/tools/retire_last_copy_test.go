package tools

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// bundleHolds reports whether the bundle at path verifies and one of its
// commits holds app.txt with text.
func bundleHolds(t *testing.T, path, text string) bool {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) (string, bool) {
		out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...).CombinedOutput() //nolint:gosec // the test's own repository
		return string(out), err == nil
	}
	if out, ok := git("init", "-q", "--bare"); !ok {
		t.Fatalf("git init: %s", out)
	}
	if out, ok := git("fetch", "-q", path, "refs/*:refs/*"); !ok {
		t.Logf("fetch from %s: %s", path, out)
		return false
	}
	refs, _ := git("for-each-ref", "--format=%(refname)")
	return slices.ContainsFunc(strings.Fields(refs), func(ref string) bool {
		got, ok := git("show", ref+":app.txt")
		return ok && got == text
	})
}

// PR-LASTCOPY: a retire deletes the code volume only while the bundle its
// record names is whole on this container. The volume was bundled, its
// replacement was cut or its file is gone, and the checkout reads as it did
// when the recorded bundle was taken.
// witness: internal/ops/pool_migrate_bundle.go | if err := SyncPath(dir); err != nil { → if err := SyncPath(dir); err != nil && os.Remove(in.Path) == nil {
// witness: internal/tools/workflow_pool_migrate_retire_volume.go | if len(moved) > 0 || !r.rec.holdsBundle() { → if len(moved) > 0 {
func TestPoolRetire_PRLastCopy_TheVolumeGoesOnlyWithItsBundle(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	const recorded = "v1\nwritten while the dev services went\n"
	for _, tc := range []struct {
		name string
		lose func(t *testing.T, v *codeVolumeRig, bundle string)
	}{
		{name: "the replacement's name was not synced", lose: func(t *testing.T, v *codeVolumeRig, bundle string) {
			t.Helper()
			migrate := filepath.Dir(bundle)
			v.r.ssh.afterStream = func() {
				if err := os.Chmod(migrate, 0o300); err != nil {
					t.Error(err)
				}
			}
			t.Cleanup(func() { _ = os.Chmod(migrate, 0o700) })
			if out, _ := v.retire(t, variantBRetireInput(true, true)); out["step"] != "retiring" {
				t.Fatalf("retire over a folder that refuses its sync = %v, want retiring", out)
			}
			v.r.ssh.afterStream = nil
			if err := os.Chmod(migrate, 0o700); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(bundle); err != nil {
				t.Errorf("the verified bundle was removed: %v", err)
			}
		}},
		{name: "its file is gone", lose: func(t *testing.T, _ *codeVolumeRig, bundle string) {
			t.Helper()
			if err := os.Remove(bundle); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "its file holds other bytes of the same size", lose: func(t *testing.T, _ *codeVolumeRig, bundle string) {
			t.Helper()
			info, err := os.Stat(bundle)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(bundle, make([]byte, info.Size()), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v := newCodeVolumeRig(t, variantBConfig)
			checkout := func(text string) {
				if err := os.WriteFile(filepath.Join(v.r.ssh.repo, "app.txt"), []byte(text), 0o644); err != nil {
					t.Error(err)
				}
			}
			v.client.onDelete = func(id string) {
				if id == "svc-api" {
					checkout(recorded)
				}
			}
			if out, _ := v.retire(t, variantBRetireInput(true, false)); out["step"] != "retiring" {
				t.Fatalf("retire = %v, want retiring, held by the moved checkout", out)
			}
			v.r.ssh.afterStream = func() { checkout("v1\nwritten while the volume's bundle streamed\n") }
			if out, _ := v.retire(t, variantBRetireInput(true, true)); out["step"] != "retiring" {
				t.Fatalf("forced = %v, want retiring, held by the checkout that moved again", out)
			}
			v.r.ssh.afterStream = nil
			bundle := retireRecordOf(t, v.r.f.stateDir).CodeVolume.Bundle.Path
			tc.lose(t, v, bundle)

			checkout(recorded)
			out, isErr := v.retire(t, variantBRetireInput(true, true))
			if isErr || out["step"] != "retired" || !slices.Contains(v.client.deletes(), "svc-vol") {
				t.Fatalf("retire = %v, deletes %q; want the volume bundled again and deleted", out, v.client.deletes())
			}
			rec := retireRecordOf(t, v.r.f.stateDir)
			if !rec.holdsBundle() || !bundleHolds(t, rec.CodeVolume.Bundle.Path, recorded) {
				t.Errorf("the volume was deleted and its recorded bundle %s does not hold its checkout", rec.CodeVolume.Bundle.Path)
			}
		})
	}
}

// PR-KEEPREADING: a resume whose first bundle is damaged keeps the reading the
// volume's delete is checked against, though the person forced an earlier call.
// No bundle holds an env file.
// witness: internal/tools/workflow_pool_migrate_retire_volume.go | if rec.CodeVolume.Fingerprint == nil { → if rec.CodeVolume.Fingerprint = nil; false {
func TestPoolRetire_PRKeepReading_ADamagedBundleKeepsTheReading(t *testing.T) {
	t.Parallel()
	v := newCodeVolumeRig(t, variantBConfig)
	v.seedVolumeRecord(t, poolRetireDeletingVolume)
	rec := retireRecordOf(t, v.r.f.stateDir)
	rec.Forced = true
	if err := savePoolRetireRecord(v.r.f.stateDir, rec); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rec.Bundle.Path, make([]byte, rec.Bundle.Bytes), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v.r.ssh.repo, ".env.local"), []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, isErr := v.retire(t, variantBRetireInput(true, false))
	if isErr || !slices.Equal(poolMigrateReasons(out), []string{poolRetireAbortFingerprint}) || len(v.client.deletes()) > 0 {
		t.Fatalf("retire = %v, deletes %q; want it held by the moved checkout, nothing deleted", out, v.client.deletes())
	}
	if strings.Contains(fmt.Sprint(out), "holds no reading") {
		t.Errorf("retire = %v, want the checkout compared with the recorded reading", out)
	}
}

// PR-BUNDLEBYTES: a bundle file with other bytes of the recorded size is not the
// verified one.
// witness: internal/tools/workflow_pool_migrate_retire.go | hex.EncodeToString(h.Sum(nil)) == b.SHA256 → hex.EncodeToString(h.Sum(nil)) != ""
func TestPoolRetireRecord_PRBundleBytes_ABundleIsKnownByItsBytes(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "appdev.bundle")
	const sum = "2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae" // sha256 of "foo"
	rec := &poolRetireRecord{Bundle: &ops.PoolMigrateBundle{Path: path, SHA256: sum, Bytes: 3}}
	for text, want := range map[string]bool{"foo": true, "bar": false, "fo": false} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := rec.holdsBundle(); got != want {
			t.Errorf("holdsBundle over %q = %v, want %v", text, got, want)
		}
	}
}

// PR-ABORTWHOLE: a retire is aborted only once its pair is keyed by the dev
// alone. The disk refuses the sync of the reverted pair's name, so the pool's
// pair stays beside it.
// witness: internal/tools/workflow_pool_migrate_retire.go | err != nil && r.rec.rekeyBegun(r.d.stateDir) { → err != nil && !poolRetireKeyedByDev(r.d.stateDir, r.rec.Dev) {
func TestPoolRetire_PRAbortwhole_AHalfRevertedPairIsNotAborted(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	r := newRetireRig(t, nil)
	r.seedRetireRecord(t, poolRetireDeleting)
	if err := os.WriteFile(filepath.Join(r.ssh.repo, "app.txt"), []byte("v1\nwritten after the bundle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	services := filepath.Join(r.f.stateDir, "services")
	if err := os.Chmod(services, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(services, 0o700) })
	out, isErr := r.retire(t, retireInput(true, false))
	if rec := retireRecordOf(t, r.f.stateDir); !isErr || rec.Phase != poolRetireDeleting {
		t.Errorf("retire = %v, record at %s; want an error and the record at %s", out, rec.Phase, poolRetireDeleting)
	}

	if err := os.Chmod(services, 0o700); err != nil {
		t.Fatal(err)
	}
	out, isErr = r.retire(t, retireInput(true, false))
	if isErr || out["status"] != poolMigrateStatusAborted {
		t.Errorf("the same call again = %v, want the retire aborted", out)
	}
	if m, err := workflow.FindServiceMeta(r.f.stateDir, "appstage"); err != nil || m == nil || m.Hostname != "appdev" {
		t.Errorf("appstage's pair = %+v (%v), want it keyed by appdev", m, err)
	}
	if m, _ := workflow.ReadServiceMeta(r.f.stateDir, "apppool"); m != nil {
		t.Errorf("the pool's pair is still there: %+v", m)
	}
}

// PR-NEWFORCE: a bundle covers unsaved work only on a call that carries force,
// whatever an earlier call carried. The env file is new since the recorded
// reading, and git ignores it, so the reading does not show it.
// witness: internal/tools/workflow_pool_migrate_retire.go | force: input.Force.Bool()} → force: input.Force.Bool() || rec.Forced}
// witness: internal/tools/workflow_pool_migrate_retire_volume.go | if blocking := poolRetireBlocking(census); len(blocking) > 0 && !r.force { → if blocking := poolRetireBlocking(census); false {
func TestPoolRetire_PRNewForce_ANewBundleAsksForNewWork(t *testing.T) {
	t.Parallel()
	newWork := func(t *testing.T, r *retireRig, forced bool) {
		t.Helper()
		stateDir := r.f.stateDir
		addEnvFile(r)
		r.ssh.output = strings.Replace(r.ssh.output, "zcp-census-only-here\n", "S stash@{0}\t4444444444444444444444444444444444444444\tOn main: wip\nzcp-census-only-here\n", 1)
		rec := retireRecordOf(t, stateDir)
		rec.Forced = forced
		if err := savePoolRetireRecord(stateDir, rec); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(rec.Bundle.Path, make([]byte, rec.Bundle.Bytes), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, forced := range []bool{false, true} {
		t.Run(fmt.Sprintf("a code volume, forced before %v", forced), func(t *testing.T) {
			t.Parallel()
			v := newCodeVolumeRig(t, variantBConfig)
			v.seedVolumeRecord(t, poolRetireDeletingVolume)
			newWork(t, v.r, forced)
			out, _ := v.retire(t, variantBRetireInput(true, false))
			if !slices.Equal(poolMigrateReasons(out), []string{poolRetireRefuseUnsaved}) || !strings.Contains(fmt.Sprint(out["refusals"]), "stash@{0}") || len(v.client.deletes()) > 0 {
				t.Fatalf("retire = %v, deletes %q; want it held by the env file and the stash, nothing deleted", out, v.client.deletes())
			}
			if out, isErr := v.retire(t, variantBRetireInput(true, true)); isErr || out["step"] != "retired" {
				t.Fatalf("forced = %v, want retired", out)
			}
			if rec := retireRecordOf(t, v.r.f.stateDir); !strings.Contains(strings.Join(rec.NotKept, "\n"), ".env.local") {
				t.Errorf("not kept = %q, want the env file named", rec.NotKept)
			}
		})
	}
	t.Run("a live dev service, forced before", func(t *testing.T) {
		t.Parallel()
		r := newRetireRig(t, nil)
		r.seedRetireRecord(t, poolRetireDeleting)
		newWork(t, r, true)
		out, _ := r.retire(t, retireInput(true, false))
		if rec := retireRecordOf(t, r.f.stateDir); len(r.client.deletes()) > 0 || rec.Phase != poolRetireAborted || !strings.Contains(rec.AbortReason, ".env.local") {
			t.Fatalf("retire = %v, deletes %q, record at %s; want it aborted by the env file", out, r.client.deletes(), rec.Phase)
		}
	})
}

// PR-TAGGED: a commit only a tag holds is unsaved work of the retire, and the
// bundle keeps it.
// witness: internal/tools/workflow_pool_migrate_retire.go | range c.Tags → range c.Tags[:0]
func TestPoolRetire_PRTagged_ACommitOnlyATagHoldsAsksFirst(t *testing.T) {
	t.Parallel()
	r := newRetireRig(t, nil)
	r.ssh.output = strings.Replace(r.ssh.output, "zcp-census-only-here\n", "V refs/tags/v1\t2\nzcp-census-only-here\n", 1)
	out, _ := r.retire(t, retireInput(true, false))
	if !slices.Equal(poolMigrateReasons(out), []string{poolRetireRefuseUnsaved}) || !strings.Contains(fmt.Sprint(out["refusals"]), "tag v1: 2 commits") || len(r.client.deletes()) > 0 {
		t.Fatalf("retire = %v, deletes %q; want it held by the tag", out, r.client.deletes())
	}
	if out, isErr := r.retire(t, retireInput(true, true)); isErr || out["step"] != "retired" {
		t.Fatalf("forced = %v, want retired", out)
	}
	if rec := retireRecordOf(t, r.f.stateDir); !strings.Contains(strings.Join(rec.KeptInBundle, "\n"), "tag v1") {
		t.Errorf("in the bundle %q, want the tag named", rec.KeptInBundle)
	}
	if named := poolRetireBlocking(&ops.PoolMigrateCensus{Tags: make([]ops.PoolMigrateTag, 12)}); len(named) != 12 {
		t.Errorf("12 tags = %q, want each named: a delete keeps no bundle", named)
	}
}

// PR-ONLYHERE: a retire asks for what only the dev's checkout holds, though git
// ignores it.
// witness: internal/tools/workflow_pool_migrate_retire.go | if t.OnlyHere != nil && t.OnlyHere.Count > 0 { → if false {
// witness: internal/tools/workflow_pool_migrate_retire.go | slices.Contains(unbundled, item) → false
func TestPoolRetire_PROnlyHere_ADatabaseGitIgnoresHoldsIt(t *testing.T) {
	t.Parallel()
	ignores := func(r *retireRig, entries ...string) {
		lines := "@@ tree \n!! " + strings.Join(entries, "\n!! ") + "\n"
		r.ssh.output = strings.Replace(r.ssh.output, "zcp-census-only-here\n", "zcp-census-only-here\n"+lines, 1)
	}
	const db = "data/app.db"
	t.Run("asked on the call that deletes", func(t *testing.T) {
		t.Parallel()
		r := newRetireRig(t, nil)
		ignores(r, "node_modules/", db)
		asked, _ := r.retire(t, retireInput(false, false))
		if said := fmt.Sprint(asked); !strings.Contains(said, "force=true") || !strings.Contains(said, "keeps only what git carries") {
			t.Errorf("the first call = %v, want it to say that no bundle keeps the database", asked)
		}
		out, _ := r.retire(t, retireInput(true, false))
		if said := fmt.Sprint(out["refusals"]); !slices.Equal(poolMigrateReasons(out), []string{poolRetireRefuseUnsaved}) || !strings.Contains(said, db) || strings.Contains(said, "node_modules") || len(r.client.deletes()) > 0 {
			t.Fatalf("retire = %v, deletes %q; want it held by the database alone", out, r.client.deletes())
		}
		if out, isErr := r.retire(t, retireInput(true, true)); isErr || out["step"] != "retired" {
			t.Fatalf("forced = %v, want retired", out)
		}
		rec := retireRecordOf(t, r.f.stateDir)
		if !strings.Contains(strings.Join(rec.NotKept, "\n"), db) || strings.Contains(strings.Join(rec.KeptInBundle, "\n"), db) {
			t.Errorf("not kept %q, in the bundle %q; want the database in no bundle", rec.NotKept, rec.KeptInBundle)
		}
	})
	t.Run("made files alone", func(t *testing.T) {
		t.Parallel()
		r := newRetireRig(t, nil)
		ignores(r, "node_modules/", "dist/", ".next/")
		if out, isErr := r.retire(t, retireInput(true, false)); isErr || out["step"] != "retired" {
			t.Fatalf("retire = %v, want retired: an install and a build make them again", out)
		}
	})
	t.Run("new right before the dev's delete", func(t *testing.T) {
		t.Parallel()
		r := newRetireRig(t, nil)
		r.seedRetireRecord(t, poolRetireDeleting)
		ignores(r, db)
		out, _ := r.retire(t, retireInput(true, false))
		if rec := retireRecordOf(t, r.f.stateDir); len(r.client.deletes()) > 0 || rec.Phase != poolRetireAborted || !strings.Contains(rec.AbortReason, db) {
			t.Fatalf("retire = %v, deletes %q, record at %s; want it aborted by the database", out, r.client.deletes(), rec.Phase)
		}
	})
	t.Run("new right before the volume's delete", func(t *testing.T) {
		t.Parallel()
		v := newCodeVolumeRig(t, variantBConfig)
		v.seedVolumeRecord(t, poolRetireDeletingVolume)
		ignores(v.r, db)
		out, _ := v.retire(t, variantBRetireInput(true, false))
		if !slices.Equal(poolMigrateReasons(out), []string{poolRetireRefuseUnsaved}) || !strings.Contains(fmt.Sprint(out["refusals"]), db) || len(v.client.deletes()) > 0 {
			t.Fatalf("retire = %v, deletes %q; want it held by the database", out, v.client.deletes())
		}
	})
}

// PR-OUTSIDE: what a dev service's container alone holds outside the code
// volume is asked about by name, and a read that fails deletes nothing.
// witness: internal/tools/workflow_pool_migrate_retire.go | g.unsaved, g.notKept = append(g.unsaved, lost...), append(g.notKept, lost...) → _ = lost
// witness: internal/tools/workflow_pool_migrate_retire.go | 	if g.volume != nil && g.devID != "" { → 	if false {
// witness: internal/tools/workflow_pool_migrate_retire_volume.go | lost, err := r.agreed(outside()) → _, _ = r.agreed(outside()); lost, err := []string(nil), error(nil)
// witness: internal/tools/workflow_pool_migrate_retire_volume.go | if i > 0 || len(live) < len(devs) { → if false {
// witness: internal/tools/workflow_pool_migrate_retire_volume.go | if i > 0 || len(live) < len(devs) { → if i > 0 {
// witness: internal/tools/workflow_pool_migrate_retire_volume.go | return !strings.Contains(item, poolRetireOutside) → return true
func TestPoolRetire_PROutside_FilesBesideTheVolumeHoldIt(t *testing.T) {
	t.Parallel()
	const db = "data/app.db"
	held := func(t *testing.T, v *codeVolumeRig, out map[string]any, deleted ...string) {
		t.Helper()
		if said := fmt.Sprint(out["refusals"]); !slices.Equal(poolMigrateReasons(out), []string{poolRetireRefuseUnsaved}) || !strings.Contains(said, "apidev"+poolRetireOutside+db) || !slices.Equal(v.client.deletes(), deleted) {
			t.Fatalf("retire = %v, deletes %q; want it held by apidev's database after %q", out, v.client.deletes(), deleted)
		}
	}
	t.Run("asked by name on the call that deletes", func(t *testing.T) {
		t.Parallel()
		v := newCodeVolumeRig(t, variantBConfig)
		v.ssh.putOutside("apidev", db)
		if asked, _ := v.retire(t, variantBRetireInput(false, false)); !strings.Contains(fmt.Sprint(asked), db) {
			t.Errorf("the first call = %v, want the database named", asked)
		}
		out, _ := v.retire(t, variantBRetireInput(true, false))
		held(t, v, out)
		if out, isErr := v.retire(t, variantBRetireInput(true, true)); isErr || out["step"] != "retired" {
			t.Fatalf("forced = %v, want retired", out)
		}
		if rec := retireRecordOf(t, v.r.f.stateDir); !rec.Forced || !strings.Contains(strings.Join(rec.NotKept, "\n"), db) {
			t.Errorf("forced %v, not kept %q; want the database named", rec.Forced, rec.NotKept)
		}
	})
	t.Run("nothing there", func(t *testing.T) {
		t.Parallel()
		v := newCodeVolumeRig(t, variantBConfig)
		if out, isErr := v.retire(t, variantBRetireInput(true, false)); isErr || out["step"] != "retired" || strings.Contains(fmt.Sprint(out), poolRetireOutside) {
			t.Fatalf("retire = %v, want retired, with nothing named there", out)
		}
	})
	t.Run("a read that failed", func(t *testing.T) {
		t.Parallel()
		v := newCodeVolumeRig(t, variantBConfig)
		v.ssh.outsideErr["apidev"] = errors.New("connection refused")
		out, _ := v.retire(t, variantBRetireInput(true, true))
		if !slices.Equal(poolMigrateReasons(out), []string{poolMigrateRefuseDevUnreadable}) || !strings.Contains(fmt.Sprint(out), "start it") || len(v.client.deletes()) > 0 {
			t.Fatalf("retire = %v, deletes %q; want it refused, force or not", out, v.client.deletes())
		}
	})
	t.Run("written while the bundle was taken", func(t *testing.T) {
		t.Parallel()
		v := newCodeVolumeRig(t, variantBConfig)
		v.r.ssh.afterStream = func() { v.ssh.putOutside("apidev", db) }
		out, _ := v.retire(t, variantBRetireInput(true, false))
		held(t, v, out)
	})
	t.Run("written while the dev went", func(t *testing.T) {
		t.Parallel()
		v := newCodeVolumeRig(t, variantBConfig)
		v.client.onDelete = func(id string) {
			if id == "svc-dev" {
				v.ssh.putOutside("apidev", db)
			}
		}
		out, _ := v.retire(t, variantBRetireInput(true, false))
		held(t, v, out, "svc-dev")
		out, _ = v.retire(t, variantBRetireInput(true, false))
		held(t, v, out, "svc-dev")
		v.r.ssh.afterStream = nil
		if err := os.WriteFile(filepath.Join(v.r.ssh.repo, "app.txt"), []byte("moved\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, isErr := v.retire(t, variantBRetireInput(true, true)); isErr || out["step"] != "retired" {
			t.Fatalf("forced = %v, want retired", out)
		}
		if rec := retireRecordOf(t, v.r.f.stateDir); !strings.Contains(strings.Join(rec.NotKept, "\n"), db) {
			t.Errorf("after a new bundle of the volume not kept is %q; want the database still named", rec.NotKept)
		}
	})
}

// addEnvFile makes the census read an env file on the checkout from now on.
func addEnvFile(r *retireRig) {
	r.ssh.output = strings.Replace(r.ssh.output, "zcp-census-only-here\n", "TE .env.local\nzcp-census-only-here\n", 1)
}

// PR-LASTLOOK: an env file written after the census reached the bundle holds
// the delete that loses it, until that call carries force. Git ignores it, so
// both readings agree, and nothing shows that one agreed to earlier changed.
// witness: internal/tools/workflow_pool_migrate_retire.go | lost, err := r.lossHeld(ctx, dev, r.rec.root()) → lost, err := []string(nil), error(nil)
// witness: internal/tools/workflow_pool_migrate_retire_volume.go | lost, err := r.lossHeld(ctx, v.Hostname, ops.CodeVolumeDataRoot) → lost, err := []string(nil), error(nil)
// witness: internal/tools/workflow_pool_migrate_retire_volume.go | if len(unkept) > 0 { → if false {
func TestPoolRetire_PRLastLook_ALateEnvFileHoldsTheDelete(t *testing.T) {
	t.Parallel()
	named := func(t *testing.T, r *retireRig) {
		t.Helper()
		if rec := retireRecordOf(t, r.f.stateDir); !rec.Forced || !strings.Contains(strings.Join(rec.NotKept, "\n"), ".env.local") {
			t.Errorf("forced %v, not kept %q, want the env file named", rec.Forced, rec.NotKept)
		}
	}
	t.Run("a live dev service", func(t *testing.T) {
		t.Parallel()
		r := newRetireRig(t, nil)
		r.ssh.afterStream = func() { addEnvFile(r) }
		out, _ := r.retire(t, retireInput(true, false))
		if rec := retireRecordOf(t, r.f.stateDir); len(r.client.deletes()) > 0 || rec.Phase != poolRetireAborted || !strings.Contains(rec.AbortReason, ".env.local") {
			t.Fatalf("retire = %v, deletes %q, record at %s; want it aborted by the env file", out, r.client.deletes(), rec.Phase)
		}
		if out, isErr := r.retire(t, retireInput(true, true)); isErr || out["step"] != "retired" {
			t.Fatalf("forced = %v, want retired", out)
		}
		named(t, r)
	})
	t.Run("a code volume", func(t *testing.T) {
		t.Parallel()
		v := newCodeVolumeRig(t, variantBConfig)
		v.seedVolumeRecord(t, poolRetireDeletingVolume)
		addEnvFile(v.r)
		out, _ := v.retire(t, variantBRetireInput(true, false))
		if !slices.Equal(poolMigrateReasons(out), []string{poolRetireRefuseUnsaved}) || len(v.client.deletes()) > 0 {
			t.Fatalf("retire = %v, deletes %q; want it held by the env file, nothing deleted", out, v.client.deletes())
		}
		if out, isErr := v.retire(t, variantBRetireInput(true, true)); isErr || out["step"] != "retired" {
			t.Fatalf("forced = %v, want retired", out)
		}
		named(t, v.r)
	})
	t.Run("agreed to on an earlier call", func(t *testing.T) {
		t.Parallel()
		agreed := []string{".env.local in " + topology.CodeMountRoot + ": a .env file is named, never archived", ".env.local in " + variantBMount + ": a .env file is named, never archived"}
		v := newCodeVolumeRig(t, variantBConfig)
		v.seedVolumeRecord(t, poolRetireDeletingVolume)
		addEnvFile(v.r)
		rec := retireRecordOf(t, v.r.f.stateDir)
		rec.Forced, rec.NotKept = true, agreed
		if err := savePoolRetireRecord(v.r.f.stateDir, rec); err != nil {
			t.Fatal(err)
		}
		out, _ := v.retire(t, variantBRetireInput(true, false))
		if !slices.Equal(poolMigrateReasons(out), []string{poolRetireRefuseUnsaved}) || !strings.Contains(fmt.Sprint(out), ".env.local") || len(v.client.deletes()) > 0 {
			t.Fatalf("retire = %v, deletes %q; want it held by the env file again: its content may be new", out, v.client.deletes())
		}
	})
	t.Run("beside a moved checkout", func(t *testing.T) {
		t.Parallel()
		v := newCodeVolumeRig(t, variantBConfig)
		v.seedVolumeRecord(t, poolRetireDeletingVolume)
		addEnvFile(v.r)
		if err := os.WriteFile(filepath.Join(v.r.ssh.repo, "app.txt"), []byte("moved\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		out, _ := v.retire(t, variantBRetireInput(true, false))
		if said := fmt.Sprint(out["refusals"]); !slices.Equal(poolMigrateReasons(out), []string{poolRetireAbortFingerprint}) || !strings.Contains(said, ".env.local") {
			t.Fatalf("retire = %v, want the env file named in the call that asks for force", out)
		}
	})
}

// witness: internal/ops/pool_migrate_bundle.go | .Parts[key] == want → .Parts[key] != ""
func TestPoolRetire_PRVolumeTree_OnlyTheBundledTreeCanGoWithoutForce(t *testing.T) {
	t.Parallel()
	const path = variantBMount + "/topic one"
	const tree = "T " + path + "\nH " + poolMigrateHead + "\nS status\nI index\nW clean\nU files\n"
	census := poolMigrateCensusFor("main", "origin", "main", "worktree "+path+"\nHEAD "+poolMigrateHead+"\ndetached", "T "+path, "TM")
	saved := "zcp-fingerprint 1\nF " + strings.ReplaceAll(strings.TrimSuffix(tree, "\n"), "\n", "\nF ") + "\nzcp-fingerprint-end\n"
	fp, err := ops.ReadPoolMigrateFingerprint(t.Context(), &stubSSH{output: []byte(saved)}, "dev", variantBMount, "")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "saved.bundle")
	data := []byte("saved")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	b := &ops.PoolMigrateBundle{Path: file, Bytes: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256(data)), Fingerprint: fp,
		Trees: []ops.PoolMigrateBundleTree{{Path: variantBMount}, {Path: path}}}
	for _, tc := range []struct {
		name, now, outside string
		held               bool
	}{
		{name: "same files", now: tree},
		{name: "late untracked edit", now: strings.Replace(tree, "U files", "U changed", 1), held: true},
		{name: "ignored database", now: tree, outside: "!! private.db\n", held: true},
		{name: "unreadable", held: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ssh := &leaseStubSSH{fn: func(cmd string) ([]byte, error) {
				if strings.Contains(cmd, "zcp-census 1") {
					return []byte(census), nil
				}
				if tc.now == "" {
					return nil, errors.New("tree unavailable")
				}
				return []byte(tc.outside + "zcp-fingerprint 1\n" + tc.now + "zcp-fingerprint-end\n"), nil
			}}
			r := poolRetireRun{rec: &poolRetireRecord{Bundle: b, CodeVolume: &poolRetireVolume{MountPath: variantBMount + "/"}}}
			r.d.ssh = ssh
			lost, err := r.lossHeld(t.Context(), "vol", ops.CodeVolumeDataRoot)
			if err != nil || (len(lost) > 0) != tc.held {
				t.Fatalf("losses %q, error %v, want held %v", lost, err, tc.held)
			}
		})
	}
}

// PR-UNREADTREE: a linked worktree the first bundle read on the dev service
// and the volume's own container cannot: git registers it under the dev's mount.
// witness: internal/tools/workflow_pool_migrate_retire.go | 	lost = append(lost, r.unreadTrees(ctx, census, host, root)...) → 	_ = r.unreadTrees(ctx, census, host, root)
// witness: internal/tools/workflow_pool_migrate_retire.go | return t.Path == path && t.Missing → return t.Path == path
// witness: internal/tools/workflow_pool_migrate_retire.go | if readOnDev && poolRetireBundleWhole(b) { → if readOnDev {
func TestPoolRetire_PRUnreadTree_AWorktreeTheVolumeCannotReadHoldsIt(t *testing.T) {
	t.Parallel()
	const crew = variantBMount + "/.crew/a"
	for _, tc := range []struct {
		name, path string
		// bundled are the worktrees the first bundle read beside its checkout.
		bundled []ops.PoolMigrateBundleTree
		// readAt is where the first bundle read the checkout.
		readAt string
		// mount is the volume's mount as the record spells it.
		mount string
		// lost says the first bundle's file is gone from this container.
		lost bool
		held bool
	}{
		{name: "a mount spelled with a slash at its end", path: crew, bundled: []ops.PoolMigrateBundleTree{{Path: crew}}, readAt: variantBMount, mount: variantBMount + "/", held: true},
		{name: "in the bundle", path: crew, bundled: []ops.PoolMigrateBundleTree{{Path: crew}}, readAt: variantBMount, held: true},
		{name: "in a bundle that is gone", path: crew, bundled: []ops.PoolMigrateBundleTree{{Path: crew}}, readAt: variantBMount, lost: true, held: true},
		{name: "never in the bundle", path: crew, readAt: variantBMount, held: true},
		{name: "gone when the bundle was taken", path: crew, bundled: []ops.PoolMigrateBundleTree{{Path: crew, Missing: true}}, readAt: variantBMount},
		{name: "outside the volume", path: "/tmp/a", bundled: []ops.PoolMigrateBundleTree{{Path: "/tmp/a"}}, readAt: variantBMount},
		{name: "the bundle was taken in the volume's container", path: crew, bundled: []ops.PoolMigrateBundleTree{{Path: crew, Missing: true}}, readAt: ops.CodeVolumeDataRoot, held: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v := newCodeVolumeRig(t, variantBConfig)
			v.seedVolumeRecord(t, poolRetireDeletingVolume)
			rec := retireRecordOf(t, v.r.f.stateDir)
			rec.Bundle.Trees = append([]ops.PoolMigrateBundleTree{{Path: tc.readAt}}, tc.bundled...)
			rec.CodeVolume.MountPath = cmp.Or(tc.mount, variantBMount)
			if err := savePoolRetireRecord(v.r.f.stateDir, rec); err != nil {
				t.Fatal(err)
			}
			if tc.lost {
				if err := os.Remove(rec.Bundle.Path); err != nil {
					t.Fatal(err)
				}
			}
			v.r.ssh.output = strings.Replace(v.r.ssh.output, "zcp-census-only-here\n", "T "+tc.path+"\nTM\nzcp-census-only-here\n", 1)
			out, isErr := v.retire(t, variantBRetireInput(true, false))
			if !tc.held {
				if isErr || out["step"] != "retired" {
					t.Fatalf("retire = %v, want retired: the worktree has nothing to lose", out)
				}
				return
			}
			if !slices.Equal(poolMigrateReasons(out), []string{poolRetireRefuseUnsaved}) || !strings.Contains(fmt.Sprint(out["refusals"]), tc.path) || len(v.client.deletes()) > 0 {
				t.Fatalf("retire = %v, deletes %q; want it held, naming %s", out, v.client.deletes(), tc.path)
			}
			if lateAlone := strings.Contains(fmt.Sprint(out["refusals"]), "edits made in it after the first bundle"); lateAlone != (tc.readAt == variantBMount && !tc.lost) {
				t.Errorf("refusals %v; late edits alone are at stake only while the first bundle is here", out["refusals"])
			}
			if out, isErr := v.retire(t, variantBRetireInput(true, true)); isErr || out["step"] != "retired" {
				t.Fatalf("forced = %v, want retired", out)
			}
			if rec := retireRecordOf(t, v.r.f.stateDir); !rec.Forced || !strings.Contains(strings.Join(rec.NotKept, "\n"), tc.path) {
				t.Errorf("forced %v, not kept %q; want the worktree named", rec.Forced, rec.NotKept)
			}
		})
	}
}

// witness: internal/tools/workflow_pool_migrate_retire.go | Reason != poolRetireRefuseUnsaved { → Reason == "" {
// witness: internal/tools/workflow_pool_migrate_retire.go | call the retire again without force: a new bundle is taken → call the retire again: a new bundle is taken
// witness: internal/tools/workflow_pool_migrate_retire_volume.go | or delete the service; then call the retire again without force → or delete the service; then call the retire again
func TestPoolRetire_PRForceOnce_AdviceForALaterCallLeavesForceOut(t *testing.T) {
	t.Parallel()
	advised := func(t *testing.T, out map[string]any, reason string) {
		t.Helper()
		if said := poolMigrateRefusalMessage(out, reason); !strings.Contains(said, "without force") {
			t.Errorf("a forced retire held by %s answers %v; want the next call advised without force", reason, out)
		}
	}
	t.Run("a guard refuses", func(t *testing.T) {
		t.Parallel()
		r := newRetireRig(t, nil)
		r.swarm = nil
		out, _ := r.retire(t, retireInput(true, true))
		advised(t, out, poolRetireRefuseLeaseUnreadable)
	})
	t.Run("the repository moved", func(t *testing.T) {
		t.Parallel()
		r := newRetireRig(t, nil)
		r.ssh.afterStream = func() {
			if err := os.WriteFile(filepath.Join(r.ssh.repo, "app.txt"), []byte("late\n"), 0o600); err != nil {
				t.Error(err)
			}
		}
		out, _ := r.retire(t, retireInput(true, true))
		advised(t, out, poolRetireAbortFingerprint)
	})
	t.Run("the volume is mounted", func(t *testing.T) {
		t.Parallel()
		v := newCodeVolumeRig(t, variantBConfig)
		reason := "containerAction: This Local Storage volume is still mounted by other services."
		v.client.after["svc-vol"] = volumeFailed
		v.r.f.mock.WithProcess(&platform.Process{ID: "proc-delete-svc-vol", Status: platform.ProcessStatusFailed, FailReason: &reason})
		out, _ := v.retire(t, variantBRetireInput(true, true))
		advised(t, out, poolRetireRefuseVolumeMounted)
	})
}
