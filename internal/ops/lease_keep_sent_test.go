package ops

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

func keptFolders(t *testing.T, d LeaseDeps) []string {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(d.StateDir, "kept", "*save-*"))
	if err != nil {
		t.Fatal(err)
	}
	return left
}

// oldSave puts a save of another branch beside the call's, size bytes big.
func oldSave(t *testing.T, d LeaseDeps, at time.Time, size int64) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(d.StateDir, "kept"), 0o700); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("kept/save-%d-%s-old-1", at.UnixNano(), keptScope(testRepo, "other"))
	putIn(t, d.StateDir, name+"/checkout/upload", "x")
	if err := os.Truncate(filepath.Join(d.StateDir, name, "checkout/upload"), size); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(d.StateDir, name)
}

// One return by each route that saves a copy's files: refused, its answer lost,
// and done. The store stands over its bound with another branch's only upload,
// which makes room only for a copy known to be gone: Zerops can still fail a
// deletion it accepted.
//
// witness: internal/ops/lease_keep.go | if s != nil && !s.unanswered { → if false {
// witness: internal/ops/lease_keep.go | _ = dropSave(dir, filepath.Base(c.folder)) → _ = dir
// witness: internal/ops/lease_keep.go | if gone { → if true {
// witness: internal/ops/lease_keep.go | if gone { → if len(own) > 0 {
// witness: internal/ops/copy_work.go | stay := err == nil || !answeredNo(err) → stay := err == nil
// witness: internal/ops/copy_work.go | stay := err == nil || !answeredNo(err) → stay := true
func TestLeaseRelease_LPKeepSent_OnlyASentReturnKeepsItsSave(t *testing.T) {
	busy := &platform.SwarmError{Status: 409, Code: "containerAction", Reason: "container-busy", Retryable: true, Message: "work in progress"}
	for _, route := range []string{"one copy", "whole branch", "deleted service"} {
		for _, answer := range []string{"refused", "lost", "done"} {
			t.Run(route+" "+answer, func(t *testing.T) {
				gf, release := releaseExample(t, route == "whole branch")
				gf.deps.MateEnabled = true
				gf.deps.Env = func(key string) (string, bool) { return testPoolToken, strings.HasSuffix(key, "_API_TOKEN") }
				root := t.TempDir()
				putIn(t, root, "upload", "photo")
				ssh := &keptTestSSH{SSHDeployer: gf.ssh, root: root}
				gf.deps.SSH = ssh
				gf.answerGuard(map[string]string{"hqpool-3": "!! upload\n"}, nil)
				old := oldSave(t, gf.deps, time.Now().Add(-time.Hour), keptMateLimit+1)
				var sent error
				switch answer {
				case "refused":
					gf.hq.releaseErr, sent = busy, platform.NewPlatformError(platform.ErrAPIError, "the service has a running process", "")
				case "lost":
					gf.hq.releaseErr = errors.New("connection closed")
					sent = platform.NewPlatformError(platform.ErrZeropsWriteUncertain, "no answer", "")
				}
				attempt := func() error { return release(LeaseDiscard{}) }
				if route == "whole branch" {
					attempt = func() error {
						change, err := LeaseReleaseGroupChange(t.Context(), gf.deps, "", "feat", LeaseDiscard{}, nil)
						for _, v := range change.Leases {
							if v.Failure != nil {
								err = errors.Join(err, v.Failure, errors.New(v.Recovery))
							}
						}
						return err
					}
				}
				if route == "deleted service" {
					attempt = func() error {
						var saves CopySaves
						defer saves.Close()
						ReadCopies(t.Context(), saves.ReadWith(gf.deps), []string{"hqpool-3"})
						if _, err := saves.Save(t.Context()); err != nil {
							t.Fatal(err)
						}
						return saves.Sent(t.Context(), sent)
					}
				}
				err := attempt()
				if (err == nil) != (answer == "done") {
					t.Fatalf("return %s: %v", answer, err)
				}
				if answer == "refused" {
					for range 2 {
						if attempt() == nil {
							t.Fatal("the refused return passed")
						}
					}
					if left := keptFolders(t, gf.deps); len(left) != 1 || left[0] != old || ssh.writes.Load() != 3 {
						t.Fatalf("three refused returns made %d saves and left %v, want only the older save", ssh.writes.Load(), left)
					}
					return
				}
				left := keptFolders(t, gf.deps)
				own := slices.DeleteFunc(slices.Clone(left), func(folder string) bool { return folder == old })
				gone := answer == "done" && route != "deleted service"
				if len(own) != 1 || slices.Contains(left, old) == gone {
					t.Fatalf("the return left %v, want its own save and the older one %t", left, !gone)
				}
				if err != nil && !strings.Contains(err.Error(), own[0]) {
					t.Errorf("the error names no folder: %v", err)
				}
			})
		}
	}
}

// witness: internal/ops/copy_work.go | s.settle(context.Background()) → _ = context.Background()
func TestCopySaves_LPKeepUnsent_ACallThatNeverSentLeavesNothing(t *testing.T) {
	gf, _ := releaseExample(t, false)
	gf.deps.MateEnabled = true
	gf.deps.Env = func(key string) (string, bool) { return testPoolToken, strings.HasSuffix(key, "_API_TOKEN") }
	root := t.TempDir()
	putIn(t, root, "upload", "photo")
	gf.deps.SSH = &keptTestSSH{SSHDeployer: gf.ssh, root: root}
	gf.answerGuard(map[string]string{"hqpool-3": "!! upload\n"}, nil)
	var saves CopySaves
	ReadCopies(t.Context(), saves.ReadWith(gf.deps), []string{"hqpool-3"})
	if _, err := saves.Save(t.Context()); err != nil || len(keptFolders(t, gf.deps)) != 1 {
		t.Fatalf("not saved: %v", err)
	}
	saves.Close()
	if left := keptFolders(t, gf.deps); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// Every attempt whose answer is lost keeps its own save and removes none, so
// they end where the disk does: the next attempt sends nothing.
//
// witness: internal/ops/lease_keep.go | if free-need < keptDiskLeft { → if false {
// witness: internal/ops/lease_keep.go | if free-need < keptDiskLeft { → if free < keptDiskLeft {
func TestLeaseRelease_LPKeepRoom_UnansweredReturnsStopAtTheFreeDisk(t *testing.T) {
	for _, branch := range []bool{false, true} {
		gf, release := releaseExample(t, branch)
		gf.deps.MateEnabled = true
		gf.deps.Env = func(key string) (string, bool) { return testPoolToken, strings.HasSuffix(key, "_API_TOKEN") }
		root := t.TempDir()
		putIn(t, root, "upload", "photo")
		gf.deps.SSH = &keptTestSSH{SSHDeployer: gf.ssh, root: root}
		gf.answerGuard(map[string]string{"hqpool-3": "!! upload\n"}, nil)
		gf.hq.releaseErr = errors.New("connection closed")
		old := oldSave(t, gf.deps, time.Now().Add(-time.Hour), 1)
		const fit = 3
		gf.deps.diskFree = func(string) (int64, error) {
			taken := int64(len(keptFolders(t, gf.deps)) - 1)
			return keptDiskLeft + int64(len("photo"))*(fit-taken) + 1, nil
		}
		var err error
		for range fit {
			err = release(LeaseDiscard{})
		}
		saved, sent := keptFolders(t, gf.deps), len(gf.hq.releases)
		if len(saved) != fit+1 || sent != fit {
			t.Fatalf("branch %t: %d returns left %v: %v", branch, sent, saved, err)
		}
		for range 2 {
			err = release(LeaseDiscard{})
			if err == nil || !strings.Contains(err.Error(), "so the copy stays") || !strings.Contains(err.Error(), filepath.Dir(old)) {
				t.Fatalf("branch %t: a return without room for its save: %v", branch, err)
			}
		}
		if left := keptFolders(t, gf.deps); !slices.Equal(left, saved) || len(gf.hq.releases) != sent {
			t.Fatalf("branch %t: without room %d returns went and left %v, want %v", branch, len(gf.hq.releases)-sent, left, saved)
		}
		if _, held, err := readLeaseRecord(gf.deps.StateDir, "hqpool-3"); err != nil || !held {
			t.Fatalf("branch %t: the copy did not stay: %v", branch, err)
		}
	}
}

// witness: internal/ops/copy_work.go | && !IsServiceGone(err) →
// witness: internal/ops/copy_work.go | !platform.IsUncertain(err) → !platform.IsUncertain(err) && !platform.IsTransient(err)
func TestCopySaves_LPKeepNo_OnlyAPlainNoTakesTheSaveBack(t *testing.T) {
	gone := platform.NewPlatformError(platform.ErrAPIError, "no such service", "")
	gone.APICode = "serviceStackNotFound"
	for name, tt := range map[string]struct {
		err   error
		stays bool
	}{
		"too many calls":          {platform.NewPlatformError(platform.ErrAPIRateLimited, "slow down", ""), false},
		"no connection":           {platform.NewPlatformError(platform.ErrNetworkError, "dial tcp: connection refused", ""), false},
		"no answer":               {platform.NewPlatformError(platform.ErrZeropsWriteUncertain, "no answer", ""), true},
		"the service was deleted": {fmt.Errorf("delete service: %w", gone), true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			putIn(t, dir, "kept/save-1-scope-holding-1/checkout/upload", "photo")
			if err := os.Chmod(filepath.Join(dir, "kept"), 0o700); err != nil {
				t.Fatal(err)
			}
			saves := CopySaves{deps: LeaseDeps{MateEnabled: true, StateDir: dir}, saved: savedCopies{{folder: filepath.Join(dir, "kept/save-1-scope-holding-1"), note: "Saved upload."}}}
			err := saves.Sent(t.Context(), tt.err)
			if left := keptFolders(t, saves.deps); (len(left) == 1) != tt.stays || strings.Contains(err.Error(), "Saved upload.") != tt.stays {
				t.Fatalf("left %v and said %v", left, err)
			}
		})
	}
}

// One copy of a branch is lost while the branch is read again, and work in the
// other one refuses the branch.
//
// witness: internal/ops/lease_group.go | m.guard.kept.left() → _ = m
// witness: internal/ops/lease_group.go | err = withNote(err, m.guard.kept.recovery()) → _ = m
func TestLeaseReleaseGroup_LPKeepLost_ARefusedBranchKeepsTheLostCopysSave(t *testing.T) {
	gf, _ := releaseExample(t, true)
	gf.deps.MateEnabled = true
	gf.deps.Env = func(key string) (string, bool) { return testPoolToken, strings.HasSuffix(key, "_API_TOKEN") }
	root := t.TempDir()
	putIn(t, root, "upload", "photo")
	var saved atomic.Bool
	gf.deps.SSH = &keptTestSSH{SSHDeployer: gf.ssh, root: root, after: func(int32) { saved.Store(true) }}
	gf.ssh.setHandler(func(host, command string) ([]byte, error) {
		switch {
		case host == "hqpool-3" && saved.Load():
			gf.hq.mu.Lock()
			gf.hq.containers = nil
			gf.hq.mu.Unlock()
			return nil, sshFailure("ssh: connect to host ... Connection timed out", exitError(t, 255))
		case strings.Contains(command, "status --porcelain") && host == "hqpool-3":
			return []byte("!! upload\n"), nil
		case strings.Contains(command, "status --porcelain") && saved.Load():
			return []byte("?? notes.txt\n"), nil
		case strings.Contains(command, "rev-list --count"):
			return []byte("0\n"), nil
		}
		return nil, nil
	})
	_, err := LeaseReleaseGroupChange(t.Context(), gf.deps, "", "feat", LeaseDiscard{}, nil)
	left := keptFolders(t, gf.deps)
	if err == nil || len(left) != 1 || !strings.Contains(err.Error(), left[0]) || len(gf.web.releases) != 0 {
		t.Fatalf("the refused branch left %v and said %v", left, err)
	}
}

// A process killed between its save and the return leaves the folder: the copy
// may be gone by then, so it is a save like any other. The next attempt leaves
// it, and it goes with its time or first at the Mate's limit.
//
// witness: internal/ops/lease_keep.go | && now.Before(oldest.at.Add(keptLifetime)) { →  {
// witness: internal/ops/lease_keep.go | if own[oldest.name] || total → if total
func TestLeaseRelease_LPKeepDied_TheFolderOfADeadReturnIsAnOrdinarySave(t *testing.T) {
	now := time.Unix(1800000000, 0)
	root := t.TempDir()
	putIn(t, root, "upload", "photo")
	d := LeaseDeps{MateEnabled: true, StateDir: t.TempDir(), SSH: &keptTestSSH{root: root}, Now: func() time.Time { return now }}
	c := keptCopy{host: "pool-1", root: root, repo: testRepo, branch: "next", acquired: "first"}
	if err := c.inspect(t.Context(), d, unsavedWork{ignored: []string{"upload"}}); err != nil {
		t.Fatal(err)
	}
	copies := []keptCopy{c}
	planCopies(copies)
	save := func() savedCopies {
		t.Helper()
		saves, err := saveCopies(t.Context(), d, copies)
		if err != nil {
			t.Fatal(err)
		}
		return saves
	}
	dead := save()[0].folder
	now = now.Add(time.Hour)
	save().settle(t.Context(), d)
	if left := keptFolders(t, d); len(left) != 1 || left[0] != dead {
		t.Fatalf("a refused next attempt left %v, want the dead one's save", left)
	}
	now = now.Add(keptLifetime)
	next := save()
	next[0].left()
	next.settle(t.Context(), d)
	if left := keptFolders(t, d); len(left) != 1 || left[0] != next[0].folder {
		t.Fatalf("after its time left %v, want this return's save alone", left)
	}
	newer := oldSave(t, d, now.Add(time.Second), keptMateLimit)
	next.settle(t.Context(), d)
	if left := keptFolders(t, d); len(left) != 2 || left[0] != next[0].folder || left[1] != newer {
		t.Fatalf("a newer return's save left %v, want both", left)
	}
}
