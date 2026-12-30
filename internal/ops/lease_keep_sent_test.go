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

// Every answer to a sending, on every route that saves a copy's files. The store
// stands over its bound with another branch's only upload. An answer nobody
// listed must leave both saves.
//
// witness: internal/ops/copy_fate.go | return slices.Contains(poolRefusals, se.Reason) → return se.Reason != ""
// witness: internal/ops/copy_fate.go | return errors.As(err, &pe) && slices.Contains(zeropsRefusals, pe.Code) → return errors.As(err, &pe)
// witness: internal/ops/copy_fate.go | s.fate = copyUnknown → _ = copyUnknown
// witness: internal/ops/copy_fate.go | return s.note + " " + keptUnknown → return s.note
// witness: internal/ops/lease_return.go | case held: → case false:
// witness: internal/ops/lease_keep.go | gone = gone || c.fate == copyGone → gone = true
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
		own    copyFate
		renews bool
	}{
		{"busy", poolRoutes, pool(409, "container-busy"), copyStands, true},
		{"a command runs", poolRoutes, pool(400, "command-running"), copyStands, true},
		{"held by other, but still ours", poolRoutes, pool(400, "held-by-other"), copyStands, true},
		{"held by other, and nobody says whose", poolRoutes, pool(400, "held-by-other"), copyUnknown, false},
		{"reset failed", poolRoutes, pool(400, "reset-failed"), copyUnknown, true},
		{"no reason", poolRoutes, pool(400, ""), copyUnknown, true},
		{"a reason of next year", poolRoutes, pool(400, "never-seen"), copyUnknown, true},
		{"not authorized", poolRoutes, pool(403, ""), copyUnknown, true},
		{"busy said by a failure", poolRoutes, pool(503, "container-busy"), copyUnknown, true},
		{"no answer", poolRoutes, errors.New("connection closed"), copyUnknown, true},
		{"done", poolRoutes, nil, copyGone, true},
		{"too many calls", zeropsRoutes, zerops(platform.ErrAPIRateLimited, ""), copyStands, true},
		{"no connection", zeropsRoutes, zerops(platform.ErrNetworkError, ""), copyStands, true},
		{"refused by Zerops", zeropsRoutes, zerops(platform.ErrAPIError, "neverSeen"), copyUnknown, true},
		{"no answer", zeropsRoutes, zerops(platform.ErrZeropsWriteUncertain, ""), copyUnknown, true},
		{"already deleted", zeropsRoutes, zerops(platform.ErrAPIError, "serviceStackNotFound"), copyUnknown, true},
		{"accepted", zeropsRoutes, nil, copyUnknown, true},
	} {
		for _, route := range tt.routes {
			t.Run(route+" "+tt.name, func(t *testing.T) {
				gf, _ := releaseExample(t, false)
				gf.deps.MateEnabled = true
				gf.deps.Env = func(key string) (string, bool) { return testPoolToken, strings.HasSuffix(key, "_API_TOKEN") }
				root := t.TempDir()
				putIn(t, root, "upload", "photo")
				ssh := &keptTestSSH{SSHDeployer: gf.ssh, root: root}
				gf.deps.SSH = ssh
				gf.answerGuard(map[string]string{"hqpool-3": "!! upload\n"}, nil)
				old := oldSave(t, gf.deps, time.Now().Add(-time.Hour), keptMateLimit+1)
				gf.hq.releaseErr = tt.err
				if !tt.renews {
					gf.hq.afterRelease = func() { gf.hq.renewErr = errors.New("no answer") }
				}
				attempt := func() string {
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
							t.Fatal(err)
						}
						note, err := saves.Sent(t.Context(), tt.err)
						said = append(said, note, err)
					}
					return fmt.Sprint(said...)
				}
				said := attempt()
				if tt.own == copyStands {
					said += attempt() + attempt()
					if ssh.writes.Load() != 3 {
						t.Fatalf("three attempts made %d saves", ssh.writes.Load())
					}
				}
				left := keptFolders(t, gf.deps)
				own := slices.DeleteFunc(slices.Clone(left), func(folder string) bool { return folder == old })
				if slices.Contains(left, old) == (tt.own == copyGone) || (len(own) == 1) == (tt.own == copyStands) || len(own) > 1 {
					t.Fatalf("left %v and said %s", left, said)
				}
				if tt.own != copyStands && !strings.Contains(said, own[0]) || strings.Contains(said, keptUnknown) != (tt.own == copyUnknown) {
					t.Errorf("said %s", said)
				}
			})
		}
	}
}

// A first return that got no answer may have emptied the copy already, so a
// second one the pool refuses does not make its save needless.
//
// witness: internal/ops/lease_return.go | before := d.kept.sending() → d.kept.sending(); before := copyStands
func TestReturnHeld_LPKeepTwice_ARefusalDoesNotTakeBackALostAnswer(t *testing.T) {
	gf, _ := releaseExample(t, false)
	rec, _, err := readLeaseRecord(gf.deps.StateDir, "hqpool-3")
	if err != nil {
		t.Fatal(err)
	}
	rp, _, err := recordPool(t.Context(), gf.deps, rec)
	if err != nil {
		t.Fatal(err)
	}
	gf.deps.kept = &savedCopy{note: "Saved upload.", fate: copyStands}
	for _, answer := range []error{errors.New("connection closed"), &platform.SwarmError{Status: 409, Reason: "container-busy"}} {
		if _, err := returnHeld(t.Context(), gf.deps, rp, rec, func() error { return answer }); err != nil {
			t.Fatal(err)
		}
	}
	if gf.deps.kept.fate != copyUnknown {
		t.Fatalf("a later refusal made it %d", gf.deps.kept.fate)
	}
}

// Nothing was sent. The save goes only when the copy, read after it, still has
// the files.
//
// witness: internal/ops/lease.go | if again.lost == "" && guard.keep.stillHas(again.keep) { → if again.lost == "" {
// witness: internal/ops/lease_group.go | if before[i].stillHas(m.guard.keep) { → if true {
// witness: internal/ops/copy_work.go | if c.stillHas(next[i]) { → if c.stillHas(c) {
func TestLeaseRelease_LPKeepRead_OnlyACopyReadAgainTakesItsSaveBack(t *testing.T) {
	for _, route := range []string{"one copy", "whole branch", "deleted service"} {
		for what, stays := range map[string]bool{"other work": false, "a changed file": false, "a deleted file": true, "no ssh": true} {
			t.Run(route+" "+what, func(t *testing.T) {
				gf, release := releaseExample(t, route == "whole branch")
				gf.deps.MateEnabled = true
				gf.deps.Env = func(key string) (string, bool) { return testPoolToken, strings.HasSuffix(key, "_API_TOKEN") }
				root := t.TempDir()
				putIn(t, root, "upload", "photo")
				gf.answerGuard(map[string]string{"hqpool-3": "!! upload\n"}, nil)
				gf.deps.SSH = &keptTestSSH{SSHDeployer: gf.ssh, root: root, after: func(int32) {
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
				}}
				var err error
				if route == "deleted service" {
					var saves CopySaves
					ReadCopies(t.Context(), saves.ReadWith(gf.deps), []string{"hqpool-3"})
					err = saves.Save(t.Context())
					saves.Close()
				} else {
					err = release(LeaseDiscard{})
				}
				left := keptFolders(t, gf.deps)
				if err == nil || (len(left) == 1) != stays || stays && !strings.Contains(err.Error(), left[0]) || len(gf.hq.releases) != 0 {
					t.Fatalf("left %v and said %v", left, err)
				}
			})
		}
	}
}

// The first copy of a branch is saved and the save of the second one fails.
//
// witness: internal/ops/lease_keep.go | if again.hash(ctx, d) == nil { → if true {
// witness: internal/ops/lease_keep.go | err = withNote(err, saves[j].recovery()) → _ = j
func TestLeaseReleaseGroup_LPKeepSecond_AFailedSaveKeepsAnEarlierOneOnlyForAVanishedFile(t *testing.T) {
	for _, vanished := range []bool{false, true} {
		gf, release := releaseExample(t, true)
		gf.deps.MateEnabled = true
		gf.deps.Env = func(key string) (string, bool) { return testPoolToken, strings.HasSuffix(key, "_API_TOKEN") }
		root := t.TempDir()
		putIn(t, root, "upload", "photo")
		gf.deps.SSH = &keptTestSSH{SSHDeployer: gf.ssh, root: root, cut: 2, after: func(i int32) {
			if i == 1 && vanished {
				if err := os.Remove(filepath.Join(root, "upload")); err != nil {
					t.Error(err)
				}
			}
		}}
		gf.answerGuard(map[string]string{"hqpool-3": "!! upload\n", "webpool-7": "!! upload\n"}, nil)
		err := release(LeaseDiscard{})
		left := keptFolders(t, gf.deps)
		if err == nil || (len(left) == 1) != vanished || vanished && !strings.Contains(err.Error(), left[0]) || len(gf.hq.releases)+len(gf.web.releases) != 0 {
			t.Fatalf("vanished %t left %v and said %v", vanished, left, err)
		}
	}
}

// The copy was read again and had the files. Then the pool is asked about it
// once more, or told to stop it, and only its confirmation keeps that reading.
//
// witness: internal/ops/copy_fate.go | s.is(copyUnknown) → _ = s
// witness: internal/ops/copy_fate.go | s.is(copyGone) → _ = s
// witness: internal/ops/lease_park.go | before := d.kept.sending() → before := copyStands
// witness: internal/ops/lease_park.go | d.kept.is(before) → _ = before
// witness: internal/ops/lease_park.go | d.kept = m.guard.kept → _ = m
func TestLeaseRelease_LPKeepAsked_AReadingHoldsOnlyUntilThePoolIsAskedAgain(t *testing.T) {
	for _, branch := range []bool{false, true} {
		for what, own := range map[string]copyFate{
			"nobody says whose before the return": copyUnknown,
			"gone before it is parked again":      copyGone,
			"parking it again gets no answer":     copyUnknown,
			"parked again":                        copyStands,
		} {
			t.Run(fmt.Sprintf("branch %t %s", branch, what), func(t *testing.T) {
				gf, _ := releaseExample(t, branch)
				gf.deps.MateEnabled = true
				gf.deps.Env = func(key string) (string, bool) { return testPoolToken, strings.HasSuffix(key, "_API_TOKEN") }
				root := t.TempDir()
				putIn(t, root, "upload", "photo")
				ssh := &keptTestSSH{SSHDeployer: gf.ssh, root: root}
				gf.deps.SSH = ssh
				gf.answerGuard(map[string]string{"hqpool-3": "!! upload\n"}, nil)
				if what == "nobody says whose before the return" {
					gf.deps.Warm = &LeaseWarm{Target: 1, Go: func(fn func()) { fn() }}
				} else {
					if _, err := LeasePark(t.Context(), gf.deps, "hqpool-3"); err != nil {
						t.Fatal(err)
					}
					ssh.after = func(int32) {
						gf.answerGuard(map[string]string{"hqpool-3": "!! upload\n?? notes.txt\n"}, nil)
					}
				}
				ssh.listed = func(read int32) {
					if read != 2 {
						return
					}
					gf.hq.mu.Lock()
					defer gf.hq.mu.Unlock()
					switch what {
					case "nobody says whose before the return":
						gf.hq.renewErr = errors.New("no answer")
					case "gone before it is parked again":
						gf.hq.containers = nil
					case "parking it again gets no answer":
						gf.hq.powerCut = true
					}
				}
				var said []any
				if branch {
					change, err := LeaseReleaseGroupChange(t.Context(), gf.deps, "", "feat", LeaseDiscard{}, nil)
					said = append(said, err)
					for _, v := range change.Leases {
						said = append(said, v.Failure, v.Recovery)
					}
				} else {
					_, err := LeaseReleaseChange(t.Context(), gf.deps, "hqpool-3", LeaseReleaseBy{}, LeaseDiscard{})
					said = append(said, err)
				}
				words, left := fmt.Sprint(said...), keptFolders(t, gf.deps)
				if ssh.writes.Load() != 1 || len(gf.hq.releases) != 0 || (len(left) == 0) != (own == copyStands) {
					t.Fatalf("%d saves, %d returns, left %v and said %s", ssh.writes.Load(), len(gf.hq.releases), left, words)
				}
				if own != copyStands && !strings.Contains(words, left[0]) || strings.Contains(words, keptUnknown) != (own == copyUnknown) {
					t.Errorf("said %s", words)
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
	if err := saves.Save(t.Context()); err != nil || len(keptFolders(t, gf.deps)) != 1 {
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

// One copy of a branch is lost while the branch is read again, and work in the
// other one refuses the branch.
//
// witness: internal/ops/lease_group.go | m.guard.kept.is(copyGone) → _ = m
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
	if err == nil || len(left) != 1 || !strings.Contains(err.Error(), left[0]) || strings.Contains(err.Error(), keptUnknown) || len(gf.web.releases) != 0 {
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
	refused := save()
	refused[0].is(copyStands)
	refused.settle(t.Context(), d)
	if left := keptFolders(t, d); len(left) != 1 || left[0] != dead {
		t.Fatalf("a refused next attempt left %v, want the dead one's save", left)
	}
	now = now.Add(keptLifetime)
	next := save()
	next[0].is(copyGone)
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
