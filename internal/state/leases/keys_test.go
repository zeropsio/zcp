package leases

import (
	"context"
	"errors"
	"io/fs"
	"testing"

	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/internal/disk"
)

// witness: internal/state/leases/keys.go | keyName("hq-open", → keyName("group",
func TestKeys_KYNames_FourIndependentHolds(t *testing.T) {
	t.Parallel()
	dir := state.At(t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	k := Key{Repo: " https://example.org/Team/App.git/ ", Branch: "Feature", Pool: "pool"}
	const pool = "lease-a2903f25f093207a31d168f84b96a135.lock"
	if k.Name() != pool {
		t.Fatalf("intent names %q, want %q", k.Name(), pool)
	}
	if KeysSupported {
		if _, err := TryFinishing(dir, k); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("finishing without the lock folder returned %v", err)
		}
	}
	hold := func(name string, take func() (func(), error)) func() {
		t.Helper()
		release, err := take()
		if err != nil {
			t.Fatal(err)
		}
		again, err := take()
		if !KeysSupported {
			if err != nil {
				t.Fatal(err)
			}
			again()
			return release
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("second hold of %s returned %v", name, err)
		}
		if info, err := disk.Info(dir, "locks/"+name); err != nil || info.Mode().Perm() != 0o600 || info.Size() != 0 {
			t.Fatalf("lock %s has %v (%v)", name, info, err)
		}
		return release
	}
	group := hold("group-a2e28cfae8ab265b96b72308cd58fa92.lock", func() (func(), error) {
		return HoldGroup(ctx, dir, "app\x00ID", k.Branch)
	})
	defer group()
	open := hold("hq-open-1498659ca2b750581dd90de751b3eabf.lock", func() (func(), error) {
		return HoldHQOpen(ctx, dir, "ID", "Repo", k.Branch)
	})
	defer open()
	releasePool := hold(pool, func() (func(), error) {
		return HoldKeys(ctx, dir, k.Repo, k.Branch, []string{k.Pool})
	})
	finish, err := TryFinishing(dir, k)
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	releasePool()
	if !KeysSupported {
		if entries, err := disk.List(dir, "locks"); err != nil || len(entries) != 0 {
			t.Fatalf("without key locks: %v (%v)", entries, err)
		}
		return
	}
	if _, err := disk.Info(dir, "locks/"+pool+".finishing"); err != nil {
		t.Fatal(err)
	}
	if _, err := TryFinishing(dir, k); !errors.Is(err, disk.ErrHeld) {
		t.Fatalf("second install returned %v", err)
	}
	writer, err := HoldKeys(ctx, dir, k.Repo, k.Branch, []string{k.Pool})
	if err != nil {
		t.Fatalf("the install kept the pool key: %v", err)
	}
	defer writer()
	if _, err := TryIntentKey(dir, Intent{KeyLock: pool}); !errors.Is(err, disk.ErrHeld) {
		t.Fatalf("sweep of a live writer returned %v", err)
	}
}

// witness: internal/state/leases/keys.go | slices.Sorted(slices.Values(pools)) → pools
func TestKeys_KYOrder_AFailedAcquireLetsGoAndReleaseTakesEachKeyOnce(t *testing.T) {
	t.Parallel()
	if !KeysSupported {
		t.Skip("no key locks")
	}
	dir := state.At(t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	held, err := HoldKeys(ctx, dir, "repo", "main", []string{"b", "c"})
	if err != nil {
		t.Fatal(err)
	}
	defer held()
	_, err = HoldKeys(ctx, dir, "repo", "main", []string{"c", "b", "a"})
	var failed *KeyError
	if !errors.As(err, &failed) || failed.Key.Pool != "b" || !errors.Is(err, context.Canceled) {
		t.Fatalf("want contention on b, got %v", err)
	}
	a := Key{Repo: "repo", Branch: "main", Pool: "a"}
	if _, err := disk.Info(dir, "locks/"+a.Name()); err != nil {
		t.Fatalf("a was never taken: %v", err)
	}
	// Case folding before sorting would take b first.
	b := Key{Repo: "repo", Branch: "main", Pool: "b"}
	c := Key{Repo: "Repo", Branch: "main", Pool: "c"}
	_, err = HoldReleaseKeys(ctx, dir, []Key{b, c})
	if !errors.As(err, &failed) || failed.Key != c || !errors.Is(err, context.Canceled) {
		t.Fatalf("want release contention on c, got %v", err)
	}
	other := a
	other.Repo = "Repo"
	release, err := HoldReleaseKeys(ctx, dir, []Key{a, other})
	if err != nil {
		t.Fatalf("a stayed held or the release waited on itself: %v", err)
	}
	release()
}

// witness: internal/state/leases/keys.go | if len(keys) == 0 { → if keys == nil {
func TestKeys_KYEmpty_OnlyAnAcquireNeedsTheFolderForNoKeys(t *testing.T) {
	t.Parallel()
	dir := state.At(t.TempDir())
	ctx := t.Context()
	for _, take := range []func() (func(), error){
		func() (func(), error) { return HoldGroup(ctx, state.At(""), "app", "main") },
		func() (func(), error) { return HoldGroup(ctx, dir, "", "main") },
		func() (func(), error) { return HoldReleaseKeys(ctx, dir, []Key{}) },
	} {
		release, err := take()
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	if _, err := disk.Info(dir, "locks"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("empty release made a folder: %v", err)
	}
	if _, err := HoldKeys(ctx, state.At(""), "repo", "main", nil); !errors.Is(err, disk.ErrNoFolder) {
		t.Fatalf("acquire without state returned %v", err)
	}
	release, err := HoldKeys(ctx, dir, "repo", "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if info, err := disk.Info(dir, "locks"); err != nil || !info.IsDir() || KeysSupported && info.Mode().Perm() != 0o700 {
		t.Fatalf("empty acquire folder: %v (%v)", info, err)
	}
}
