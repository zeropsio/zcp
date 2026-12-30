package ops

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
// and done. The store stands over its bound with another branch's only upload.
//
// witness: internal/ops/lease_keep.go | if s != nil && !s.unanswered { → if false {
// witness: internal/ops/lease_keep.go | _ = dropSave(dir, filepath.Base(c.folder)) → _ = dir
// witness: internal/ops/lease_keep.go | if len(own) > 0 { → if true {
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
				if len(left) != 1 || left[0] == old {
					t.Fatalf("the return left %v, want its own save in the older one's place", left)
				}
				if err != nil && !strings.Contains(err.Error(), left[0]) {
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
	next[0].stay()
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
