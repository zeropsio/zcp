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
	if err := os.Chtimes(filepath.Join(d.StateDir, name), at, at); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(d.StateDir, name)
}

// keptRelease is a branch whose hqpool copy holds one upload, its files under root.
func keptRelease(t *testing.T, gf *groupFixture) (ssh *keptTestSSH, root string) {
	t.Helper()
	gf.deps.MateEnabled = true
	gf.deps.Env = func(key string) (string, bool) { return testPoolToken, strings.HasSuffix(key, "_API_TOKEN") }
	root = t.TempDir()
	putIn(t, root, "upload", "photo")
	gf.answerGuard(map[string]string{"hqpool-3": "!! upload\n"}, nil)
	ssh = &keptTestSSH{SSHDeployer: gitOver{SSHDeployer: gf.deps.SSH, git: gf.ssh}, root: root}
	gf.deps.SSH = ssh
	return ssh, root
}

// keptAttempt returns or destroys the hqpool copy by the route and is every word
// it said of it. sent is what Zerops answers the last route.
func keptAttempt(t *testing.T, gf *groupFixture, route string, sent error) string {
	t.Helper()
	var said []any
	switch route {
	case "one copy":
		change, err := LeaseReleaseChange(t.Context(), gf.deps, "hqpool-3", LeaseReleaseBy{}, LeaseDiscard{})
		said = append(said, err)
		for _, v := range change.Leases {
			said = append(said, v.Recovery)
		}
	case "whole branch":
		change, err := LeaseReleaseGroupChange(t.Context(), gf.deps, "", "feat", LeaseDiscard{}, nil)
		said = append(said, err)
		for _, v := range change.Leases {
			said = append(said, v.Failure, v.Recovery)
		}
	default:
		var saves CopySaves
		defer saves.Close()
		ReadCopies(t.Context(), saves.ReadWith(gf.deps), []string{"hqpool-3"})
		if err := saves.Save(t.Context()); err != nil {
			_, err = saves.Sent(err) // as an import does
			return err.Error()
		}
		note, err := saves.Sent(sent)
		said = append(said, note, err)
	}
	return fmt.Sprint(said...)
}

// Every answer to a sending, on every route that saves a copy's files, three
// times over. The store stands over its bound with another branch's only
// upload. No answer takes a save back, and only a confirmed return makes room.
//
// witness: internal/ops/lease_keep.go | return c.folder != "" && c.gone → return c.folder != ""
// witness: internal/ops/lease_keep.go | s.gone = true → _ = s
// witness: internal/ops/lease_keep.go | case s.gone: → case true:
func TestLeaseRelease_LPKeepSent_EveryAnswerOnEveryRoute(t *testing.T) {
	pool := func(status int, reason string) error {
		return &platform.SwarmError{Status: status, Code: "containerAction", Reason: reason, Message: "no"}
	}
	zerops := func(code, api string) error {
		err := platform.NewPlatformError(code, "no", "")
		err.APICode = api
		return fmt.Errorf("sent: %w", err)
	}
	poolRoutes, zeropsRoutes := []string{"one copy", "whole branch"}, []string{"deleted service"}
	for _, tt := range []struct {
		name   string
		routes []string
		err    error
		silent bool // the pool says nothing of the copy after its answer
	}{
		{"busy", poolRoutes, pool(409, "container-busy"), false},
		{"a command runs", poolRoutes, pool(400, "command-running"), false},
		{"held by other, but still ours", poolRoutes, pool(400, "held-by-other"), false},
		{"held by other, and nobody says whose", poolRoutes, pool(400, "held-by-other"), true},
		{"reset failed", poolRoutes, pool(400, "reset-failed"), false},
		{"no reason", poolRoutes, pool(400, ""), false},
		{"not authorized", poolRoutes, pool(403, ""), false},
		{"no answer", poolRoutes, errors.New("connection closed"), false},
		{"done", poolRoutes, nil, false},
		{"too many calls", zeropsRoutes, zerops(platform.ErrAPIRateLimited, ""), false},
		{"no connection", zeropsRoutes, zerops(platform.ErrNetworkError, ""), false},
		{"refused by Zerops", zeropsRoutes, zerops(platform.ErrAPIError, "neverSeen"), false},
		{"no answer", zeropsRoutes, zerops(platform.ErrZeropsWriteUncertain, ""), false},
		{"accepted", zeropsRoutes, nil, false},
	} {
		for _, route := range tt.routes {
			t.Run(route+" "+tt.name, func(t *testing.T) {
				gf, _ := releaseExample(t, false)
				ssh, _ := keptRelease(t, gf)
				old := oldSave(t, gf.deps, time.Now().Add(-time.Hour), keptMateLimit+1)
				gf.hq.releaseErr = tt.err
				if tt.silent {
					gf.hq.afterRelease = func() { gf.hq.renewErr = errors.New("no answer") }
				}
				returned := tt.name == "done"
				attempts := 3
				if returned {
					attempts = 1
				}
				for range attempts {
					gf.hq.renewErr = nil
					said := keptAttempt(t, gf, route, tt.err)
					left := keptFolders(t, gf.deps)
					own := slices.DeleteFunc(slices.Clone(left), func(folder string) bool { return folder == old })
					if len(own) != 1 || slices.Contains(left, old) == returned || ssh.writes.Load() != 1 {
						t.Fatalf("%d saves made, left %v and said %s", ssh.writes.Load(), left, said)
					}
					if !strings.Contains(said, own[0]) || strings.Contains(said, "in case the copy loses them") == (tt.err == nil) {
						t.Errorf("said %s", said)
					}
				}
			})
		}
	}
}

// Nothing was sent, whatever the copy, read after its save, has by then.
//
// witness: internal/ops/lease.go | return LeaseChange{}, held, withNote(err, guard.kept.recovery()) → return LeaseChange{}, held, err
// witness: internal/ops/lease_group.go | err = withNote(err, m.guard.kept.recovery()) → _ = m
// witness: internal/ops/copy_work.go | err = withNote(err, s.saved[i].recovery()) → _ = i
// witness: internal/ops/copy_work.go | s.saved = nil → _ = s
func TestLeaseRelease_LPKeepRead_ARefusalNamesTheSave(t *testing.T) {
	for _, route := range []string{"one copy", "whole branch", "deleted service"} {
		for _, what := range []string{"other work", "a changed file", "a deleted file", "no ssh"} {
			t.Run(route+" "+what, func(t *testing.T) {
				gf, _ := releaseExample(t, route == "whole branch")
				ssh, root := keptRelease(t, gf)
				ssh.after = func(int32) {
					switch what {
					case "other work":
						gf.answerGuard(map[string]string{"hqpool-3": "!! upload\n?? notes.txt\n"}, nil)
					case "a changed file":
						putIn(t, root, "upload", "another photo")
					case "a deleted file":
						if err := os.Remove(filepath.Join(root, "upload")); err != nil {
							t.Error(err)
						}
						gf.answerGuard(nil, nil)
					case "no ssh":
						gf.ssh.setHandler(func(string, string) ([]byte, error) { return nil, errors.New("ssh cut") })
					}
				}
				said := keptAttempt(t, gf, route, nil)
				left := keptFolders(t, gf.deps)
				if len(left) != 1 || strings.Count(said, "saved in "+left[0]) != 1 || len(gf.hq.releases) != 0 {
					t.Fatalf("%d returns left %v and said %s", len(gf.hq.releases), left, said)
				}
			})
		}
	}
}

// The first copy of a branch is saved and the save of the second one fails.
//
// witness: internal/ops/lease_keep.go | err = withNote(err, saves[j].recovery()) → _ = j
func TestLeaseReleaseGroup_LPKeepSecond_AFailedSaveNamesAnEarlierOne(t *testing.T) {
	gf, release := releaseExample(t, true)
	ssh, _ := keptRelease(t, gf)
	ssh.cut = 2
	gf.answerGuard(map[string]string{"hqpool-3": "!! upload\n", "webpool-7": "!! upload\n"}, nil)
	err := release(LeaseDiscard{})
	left := keptFolders(t, gf.deps)
	if err == nil || len(left) != 1 || !strings.Contains(err.Error(), left[0]) || len(gf.hq.releases)+len(gf.web.releases) != 0 {
		t.Fatalf("left %v and said %v", left, err)
	}
}

// Every attempt of a copy whose files keep changing leaves a save of its own and
// removes none, so they end where the disk does: the next one sends nothing. A
// copy whose files are saved already needs no room.
//
// witness: internal/ops/lease_keep.go | if free-need < keptDiskLeft { → if false {
// witness: internal/ops/lease_keep.go | if free-need < keptDiskLeft { → if free < keptDiskLeft {
// witness: internal/ops/lease_keep.go | roomFor(d, dir, fresh) → roomFor(d, dir, copies)
// witness: internal/ops/lease_keep.go | if need == 0 { → if need < 0 {
func TestLeaseRelease_LPKeepRoom_ChangingReturnsStopAtTheFreeDisk(t *testing.T) {
	for _, route := range []string{"one copy", "whole branch", "deleted service"} {
		gf, _ := releaseExample(t, route == "whole branch")
		ssh, root := keptRelease(t, gf)
		refused := &platform.SwarmError{Status: 409, Code: "containerAction", Reason: "container-busy", Message: "no"}
		gf.hq.releaseErr = refused
		old := oldSave(t, gf.deps, time.Now().Add(-time.Hour), 1)
		const fit = 12
		gf.deps.diskFree = func(string) (int64, error) {
			taken := int64(len(keptFolders(t, gf.deps)) - 1)
			return keptDiskLeft + int64(len("photo 00"))*(fit-taken) + 1, nil
		}
		attempt := func(i int) string {
			putIn(t, root, "upload", fmt.Sprintf("photo %02d", i))
			return keptAttempt(t, gf, route, refused)
		}
		for i := range fit {
			said := attempt(i)
			if left := keptFolders(t, gf.deps); len(left) != i+2 || !strings.Contains(said, left[len(left)-1]) {
				t.Fatalf("%s: attempt %d left %v and said %s", route, i, left, said)
			}
		}
		saved, sent := keptFolders(t, gf.deps), len(gf.hq.releases)
		for i := range 2 {
			if said := attempt(fit + i); !strings.Contains(said, "so the copy stays") || !strings.Contains(said, filepath.Dir(old)) {
				t.Fatalf("%s: a return without room for its save said %s", route, said)
			}
		}
		if len(gf.hq.releases) != sent {
			t.Fatalf("%s: without room %d returns went", route, len(gf.hq.releases)-sent)
		}
		gf.deps.diskFree = func(string) (int64, error) { return 0, nil }
		if said := attempt(fit - 1); !strings.Contains(said, saved[len(saved)-1]) {
			t.Fatalf("%s: files saved already need room: %s", route, said)
		}
		if left := keptFolders(t, gf.deps); !slices.Equal(left, saved) || ssh.writes.Load() != fit {
			t.Fatalf("%s: without room left %v, want %v", route, left, saved)
		}
		if _, held, err := readLeaseRecord(gf.deps.StateDir, "hqpool-3"); err != nil || !held {
			t.Fatalf("%s: the copy did not stay: %v", route, err)
		}
	}
}

// One copy of a branch is lost while the branch is read again, and work in the
// other one refuses the branch.
//
// witness: internal/ops/lease_group.go | m.guard.kept.isGone() → _ = m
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
	if err == nil || len(left) != 1 || !strings.Contains(err.Error(), left[0]) || strings.Contains(err.Error(), "in case the copy loses them") || len(gf.web.releases) != 0 {
		t.Fatalf("the refused branch left %v and said %v", left, err)
	}
}

// keptUpload is one copy of dev pools with one upload, saved by save, its files
// under root.
func keptUpload(t *testing.T, now *time.Time) (d LeaseDeps, root string, save func() savedCopies) {
	t.Helper()
	root = t.TempDir()
	putIn(t, root, "upload", "photo")
	d = LeaseDeps{MateEnabled: true, StateDir: t.TempDir(), SSH: &keptTestSSH{root: root}, Now: func() time.Time { return *now }}
	return d, root, func() savedCopies {
		t.Helper()
		c := keptCopy{host: "pool-1", root: root, repo: testRepo, branch: "next", acquired: "first"}
		if err := c.inspect(t.Context(), d, unsavedWork{ignored: []string{"upload"}}); err != nil {
			t.Fatal(err)
		}
		copies := []keptCopy{c}
		planCopies(copies)
		saves, err := saveCopies(t.Context(), d, copies)
		if err != nil {
			t.Fatal(err)
		}
		return saves
	}
}

// A save is taken again only when it holds exactly the copy's files, byte for
// byte, for the same holding.
//
// witness: internal/ops/lease_keep.go | if c.sameAs(folder) == nil && → if false &&
// witness: internal/ops/lease_keep.go | if !f.is(file) { → if f.size < 0 {
// witness: internal/ops/lease_keep.go | if err == nil && len(left) > 0 { → if false {
// witness: internal/ops/lease_keep.go | "save-*-"+c.holding()+"-*" → "save-*"
func TestSaveCopies_LPKeepReuse_OnlyASaveOfTheSameFilesIsTakenAgain(t *testing.T) {
	for what, change := range map[string]func(t *testing.T, root, folder string){
		"the same files": nil,
		"other content of the same size": func(t *testing.T, root, _ string) {
			t.Helper()
			putIn(t, root, "upload", "PHOTO")
		},
		"a file missing in the save": func(t *testing.T, _, folder string) {
			t.Helper()
			if err := os.Remove(filepath.Join(folder, "checkout/upload")); err != nil {
				t.Fatal(err)
			}
		},
		"one more file in the save": func(t *testing.T, _, folder string) {
			t.Helper()
			putIn(t, folder, "checkout/more", "photo")
		},
		"a link in the save": func(t *testing.T, root, folder string) {
			t.Helper()
			file := filepath.Join(folder, "checkout/upload")
			if err := errors.Join(os.Remove(file), os.Symlink(filepath.Join(root, "upload"), file)); err != nil {
				t.Fatal(err)
			}
		},
		"another holding": func(t *testing.T, _, folder string) {
			t.Helper()
			parts := strings.Split(filepath.Base(folder), "-")
			parts[3] = "other"
			if err := os.Rename(folder, filepath.Join(filepath.Dir(folder), strings.Join(parts, "-"))); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(what, func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			d, root, save := keptUpload(t, &now)
			first := save()[0].folder
			if change != nil {
				change(t, root, first)
			}
			now = now.Add(time.Hour)
			again := save()[0].folder
			if left := keptFolders(t, d); (again == first) != (change == nil) || (len(left) == 1) != (change == nil) {
				t.Fatalf("saved in %s, then in %s, left %v", first, again, left)
			}
		})
	}
}

// A process killed between its save and the return leaves the folder: the copy
// may be gone by then, so it is a save like any other. An attempt that finds the
// same files takes it over with a time of its own, and it goes with that time or
// first at the Mate's limit.
//
// witness: internal/ops/lease_keep.go | if total <= limit && now.Before(s.at.Add(keptLifetime)) { → if total <= limit {
// witness: internal/ops/lease_keep.go | return own[s.name] }); i >= 0 { → return own[s.name] }); i > len(saves) {
// witness: internal/ops/lease_keep.go | && os.Chtimes(folder, now, now) == nil { →  {
func TestLeaseRelease_LPKeepDied_TheFolderOfADeadReturnIsAnOrdinarySave(t *testing.T) {
	now := time.Unix(1800000000, 0)
	d, root, save := keptUpload(t, &now)
	dead := save()[0].folder
	now = now.Add(keptLifetime - time.Hour)
	if taken := save()[0]; taken.folder != dead || !strings.Contains(taken.recovery(), now.Add(keptLifetime).UTC().Format(time.RFC3339)) {
		t.Fatalf("the next attempt said %s, want %s for fourteen days", taken.recovery(), dead)
	}
	now = now.Add(2 * time.Hour)
	putIn(t, root, "upload", "another photo")
	save()
	if left := keptFolders(t, d); len(left) != 2 || !strings.Contains(KeptSaves(d.StateDir, now, 5), dead) {
		t.Fatalf("past its first time left %v, want the dead one's save too", left)
	}
	now = now.Add(keptLifetime - time.Hour)
	next := save()
	next[0].isGone()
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

// A program that writes a log into one copy makes every refused return leave
// another save there.
//
// witness: internal/ops/lease_keep.go | range append(slices.DeleteFunc(slices.Clone(saves), isLast), lasts...) { → range append(lasts, slices.DeleteFunc(slices.Clone(saves), isLast)...) {
func TestLeaseRelease_LPKeepShare_ACopyOfManySavesMakesRoomFirst(t *testing.T) {
	now := time.Unix(1800000000, 0)
	d, root, save := keptUpload(t, &now)
	single := oldSave(t, d, now.Add(-time.Hour), keptCopyLimit)
	folders := make([]string, 0, 10)
	var last savedCopies
	for i := range 10 {
		now = now.Add(time.Minute)
		putIn(t, root, "upload", fmt.Sprintf("line %d", i))
		last = save()
		folders = append(folders, last[0].folder)
		if err := os.Truncate(filepath.Join(last[0].folder, "checkout/upload"), keptCopyLimit); err != nil {
			t.Fatal(err)
		}
	}
	last[0].isGone()
	last.settle(t.Context(), d)
	fit := int(keptMateLimit/keptCopyLimit) - 1 // beside the single one
	want := append([]string{single}, folders[10-fit:]...)
	if left := keptFolders(t, d); !slices.Equal(left, want) {
		t.Fatalf("left %v, want %v", left, want)
	}
}
