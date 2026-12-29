package tools

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops"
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
		r.ssh.output = strings.Replace(r.ssh.output, "zcp-census-end\n", "S stash@{0}\t4444444444444444444444444444444444444444\tOn main: wip\nzcp-census-end\n", 1)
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

// addEnvFile makes the census read an env file on the checkout from now on.
func addEnvFile(r *retireRig) {
	r.ssh.output = strings.Replace(r.ssh.output, "zcp-census-end\n", "TE .env.local\nzcp-census-end\n", 1)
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

// PR-UNREADTREE: a linked worktree the first bundle read on the dev service
// and the volume's own container cannot: git registers it under the dev's mount.
// witness: internal/tools/workflow_pool_migrate_retire.go | 	lost = append(lost, r.rec.unreadTrees(census, root)...) → 	_ = r.rec.unreadTrees(census, root)
// witness: internal/tools/workflow_pool_migrate_retire.go | return t.Path == path && t.Missing → return t.Path == path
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
		held  bool
	}{
		{name: "a mount spelled with a slash at its end", path: crew, bundled: []ops.PoolMigrateBundleTree{{Path: crew}}, readAt: variantBMount, mount: variantBMount + "/", held: true},
		{name: "in the bundle", path: crew, bundled: []ops.PoolMigrateBundleTree{{Path: crew}}, readAt: variantBMount, held: true},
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
			v.r.ssh.output = strings.Replace(v.r.ssh.output, "zcp-census-end\n", "T "+tc.path+"\nTM\nzcp-census-end\n", 1)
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
			if out, isErr := v.retire(t, variantBRetireInput(true, true)); isErr || out["step"] != "retired" {
				t.Fatalf("forced = %v, want retired", out)
			}
			if rec := retireRecordOf(t, v.r.f.stateDir); !rec.Forced || !strings.Contains(strings.Join(rec.NotKept, "\n"), tc.path) {
				t.Errorf("forced %v, not kept %q; want the worktree named", rec.Forced, rec.NotKept)
			}
		})
	}
}
