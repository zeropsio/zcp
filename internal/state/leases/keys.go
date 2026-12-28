package leases

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/internal/disk"
	"github.com/zeropsio/zcp/internal/topology"
)

// KeysSupported tells a sweep whether a free key means its writer has gone.
const KeysSupported = runtime.GOOS != "windows"

// Key identifies one reservation across processes sharing the state folder.
type Key struct {
	Repo, Branch, Pool string
}

// Name is the basename that an intent keeps so a sweep can try the same lock.
func (k Key) Name() string {
	repo := strings.ToLower(topology.CanonicalRepoURL(k.Repo))
	return keyName("lease", repo+"\x00"+k.Branch+"\x00"+k.Pool)
}

func keyName(kind, identity string) string {
	sum := sha256.Sum256([]byte(identity))
	return kind + "-" + hex.EncodeToString(sum[:16]) + ".lock"
}

// KeyError identifies the lock that failed after its folder was made.
type KeyError struct {
	Key Key
	Err error
}

func (e *KeyError) Error() string { return e.Err.Error() }
func (e *KeyError) Unwrap() error { return e.Err }

// HoldKeys takes pools in order so overlapping acquires cannot wait on each other.
func HoldKeys(ctx context.Context, dir state.Dir, repo, branch string, pools []string) (func(), error) {
	if err := disk.Folder(dir, locks, 0o700); err != nil {
		return nil, err
	}
	keys := make([]Key, 0, len(pools))
	for _, pool := range slices.Sorted(slices.Values(pools)) {
		keys = append(keys, Key{Repo: repo, Branch: branch, Pool: pool})
	}
	return holdKeys(ctx, dir, keys, false)
}

// HoldReleaseKeys orders the records by repository spelling before folding case for the lock.
func HoldReleaseKeys(ctx context.Context, dir state.Dir, keys []Key) (func(), error) {
	if len(keys) == 0 {
		return func() {}, nil
	}
	keys = slices.Clone(keys)
	slices.SortFunc(keys, func(a, b Key) int {
		return cmp.Or(strings.Compare(a.Repo, b.Repo), strings.Compare(a.Branch, b.Branch), strings.Compare(a.Pool, b.Pool))
	})
	if err := disk.Folder(dir, locks, 0o700); err != nil {
		return nil, err
	}
	return holdKeys(ctx, dir, keys, true)
}

func holdKeys(ctx context.Context, dir state.Dir, keys []Key, deduplicate bool) (func(), error) {
	var releases []func()
	release := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	locked := map[string]bool{}
	for _, k := range keys {
		name := k.Name()
		// Different records can name one lock. A second open would wait on our own hold.
		if deduplicate && locked[name] {
			continue
		}
		unlock, err := takeKey(ctx, dir, name, k)
		if err != nil {
			release()
			return nil, err
		}
		locked[name] = true
		releases = append(releases, unlock)
	}
	return release, nil
}

// HoldGroup orders membership changes and rewiring across all pools of a branch.
func HoldGroup(ctx context.Context, dir state.Dir, key, branch string) (func(), error) {
	if dir.None() || key == "" {
		return func() {}, nil
	}
	if err := disk.Folder(dir, locks, 0o700); err != nil {
		return nil, err
	}
	return takeKey(ctx, dir, keyName("group", key+"\x00"+branch), Key{Branch: branch})
}

// HoldHQOpen uses HQ's repository identity even before the branch has a lease.
func HoldHQOpen(ctx context.Context, dir state.Dir, appID, repo, branch string) (func(), error) {
	if err := disk.Folder(dir, locks, 0o700); err != nil {
		return nil, err
	}
	return takeKey(ctx, dir, keyName("hq-open", appID+"\x00"+repo+"\x00"+branch), Key{Branch: branch})
}

func takeKey(ctx context.Context, dir state.Dir, name string, k Key) (func(), error) {
	if !KeysSupported {
		return func() {}, nil
	}
	unlock, err := disk.Take(ctx, dir, locks+"/"+name, disk.Lock{File: 0o600, For: disk.Always, Every: 50 * time.Millisecond})
	if err != nil {
		return nil, &KeyError{Key: k, Err: err}
	}
	return unlock, nil
}

// TryFinishing lets an install outlive the acquire's hold on the pool key.
func TryFinishing(dir state.Dir, k Key) (func(), error) {
	return tryKey(dir, k.Name()+".finishing")
}

// TryIntentKey never waits because the sweep can already hold other keys.
func TryIntentKey(dir state.Dir, in Intent) (func(), error) {
	return tryKey(dir, in.KeyLock)
}

func tryKey(dir state.Dir, name string) (func(), error) {
	if !KeysSupported {
		return func() {}, nil
	}
	return disk.TakeWithin(dir, filepath.Join(locks, name), disk.Lock{File: 0o600})
}
