package ops

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

type keptTestSSH struct {
	SSHDeployer
	root   string
	calls  atomic.Int32
	listed func(int32)
	reads  atomic.Int32
	after  func(int32)
	writes atomic.Int32
	cut    int32
}

func (s *keptTestSSH) ExecSSHStdio(ctx context.Context, host, command string, in io.Reader, out, stderr io.Writer) (int, error) {
	s.calls.Add(1)
	command = strings.ReplaceAll(command, shellQuote(LeaseWorkDir), shellQuote(s.root))
	if strings.HasSuffix(command, ignoredSizes()) && s.listed != nil {
		s.listed(s.reads.Add(1))
	}
	if !strings.HasSuffix(command, streamKept) {
		return runLocalShell(ctx, command, in, out, stderr)
	}
	i := s.writes.Add(1)
	if i == s.cut {
		out = &truncating{w: out, n: 1}
	}
	code, err := runLocalShell(ctx, command, in, out, stderr)
	if s.after != nil {
		s.after(i)
	}
	return code, err
}

// The large row exercises the SSH request and the save without starting
// a checksum process and a cat process for each one-byte fixture.
type keptUploadsSSH struct {
	*keptTestSSH
	count int
}

func (s keptUploadsSSH) ExecSSHStdio(ctx context.Context, host, command string, in io.Reader, out, stderr io.Writer) (int, error) {
	if strings.HasSuffix(command, ignoredSizes()) {
		return s.keptTestSSH.ExecSSHStdio(ctx, host, command, in, out, stderr)
	}
	s.calls.Add(1)
	names, err := io.ReadAll(in)
	if err != nil {
		return 1, err
	}
	var expected strings.Builder
	for i := range s.count {
		fmt.Fprintf(&expected, "./uploads/%080d\n", i)
	}
	if string(names) != expected.String() {
		return 1, errors.New("missing upload paths on stdin")
	}
	reply := "x"
	if strings.HasSuffix(command, hashKept) {
		reply = fmt.Sprintf("%x  -\n", sha256.Sum256([]byte("x")))
	}
	_, err = io.WriteString(out, strings.Repeat(reply, s.count))
	return 0, err
}

// witness: internal/ops/lease_keep_read.go | -name .env -o -name '.env.*' → -name .env
func TestLeaseRelease_LPKeepFiles_OnlyUploadsAndPrivateEnvSurvive(t *testing.T) {
	d, rec, root := guardFixture(t)
	d.MateEnabled = true
	rec.Repo, rec.Branch, rec.AcquiredAt = testRepo, "next", "first"
	d.SSH = &keptTestSSH{SSHDeployer: d.SSH, root: root}
	putIn(t, root, ".git/info/exclude", "node_modules/\nuploads/\n.crew/\n")
	linked := filepath.Join(root, ".crew", "linked")
	gitIn(t, root, "worktree", "add", "-q", "--detach", linked)
	linked, err := filepath.EvalSymlinks(linked)
	if err != nil {
		t.Fatal(err)
	}
	putIn(t, root, "uploads/photo", "\x00photo")
	putIn(t, linked, "node_modules/app/.env.local", "VALUE=private")
	putIn(t, linked, "node_modules/app/.env", "")
	putIn(t, linked, "node_modules/app/.env.big", "KEY=private")
	if err := os.Truncate(filepath.Join(linked, "node_modules/app/.env.big"), keptFileLimit+1); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(linked, "node_modules/app/cache")
	putIn(t, linked, "node_modules/app/cache", "cache")
	if err := os.Truncate(cache, keptCopyLimit+1); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(linked, filepath.Join(root, "uploads/link")); err != nil {
		t.Fatal(err)
	}
	before, _, err := guardRelease(t.Context(), d, rec, LeaseDiscard{})
	if err != nil {
		t.Fatal(err)
	}
	notes, err := saveCopies(t.Context(), d, []keptCopy{before.keep})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(cache, keptCopyLimit+2); err != nil {
		t.Fatal(err)
	}
	after, _, err := guardRelease(t.Context(), d, rec, LeaseDiscard{})
	if err == nil {
		err = before.keep.unchanged(t.Context(), d, after.keep)
	}
	if err != nil {
		t.Fatalf("cache blocked return: %v", err)
	}
	dir := filepath.Join(d.StateDir, "kept")
	saves, err := listSaves(dir, keptScope(testRepo, "next"), d.now())
	if err != nil || len(saves) != 1 || len(saves[0].files) != 2 {
		t.Fatalf("want only the upload and nested env: %v, %v", saves, err)
	}
	for path, want := range map[string]string{"checkout/uploads/photo": "\x00photo", "linked" + linked + "/node_modules/app/.env.local": "VALUE=private"} {
		file := filepath.Join(dir, saves[0].name, path)
		got, err := os.ReadFile(file)
		if err != nil || string(got) != want {
			t.Fatalf("failed recovery of %s: %v", path, err)
		}
		if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0600 {
			t.Errorf("unprotected %s", path)
		}
	}
	if strings.Contains(notes[0].note, "VALUE=private") || !strings.Contains(notes[0].note, "uploads/photo") {
		t.Error("wrong recovery notice")
	}
	for _, n := range []int{1, 2000} {
		t.Run(fmt.Sprintf("%d files", n), func(t *testing.T) {
			gf, release := releaseExample(t, false)
			gf.deps.MateEnabled = true
			gf.deps.Env = func(key string) (string, bool) { return testPoolToken, strings.HasSuffix(key, "_API_TOKEN") }
			gf.answerGuard(map[string]string{"hqpool-3": "!! uploads/\n"}, nil)
			ssh := &keptTestSSH{SSHDeployer: gf.ssh, root: t.TempDir()}
			gf.deps.SSH = keptUploadsSSH{ssh, n}
			for i := range n {
				putIn(t, ssh.root, fmt.Sprintf("uploads/%080d", i), "x")
			}
			if err := release(LeaseDiscard{}); err != nil {
				t.Fatal(err)
			}
			if ssh.calls.Load() != 5 {
				t.Fatalf("preservation used %d SSH calls", ssh.calls.Load())
			}
			note := keptOnAcquire(gf.deps, testRepo, "feat")
			if strings.Count(note, "checkout/uploads/") != min(n, 10) || !strings.Contains(note, "save-") || n > 10 && !strings.Contains(note, "1990 more") {
				t.Fatalf("incomplete or unbounded recovery notice (%d bytes)", len(note))
			}
		})
	}
}

// witness: internal/ops/lease_keep_read.go | if !samePaths || !slices.Equal(c.files, next.files) { → if !samePaths {
//
//nolint:maintidx // one table over every change between the save and the reset
func TestLeaseRelease_LPKeepGuard_NoResetBeforeTheLastSave(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		group                  bool
		cut                    int32
		change, large, removed bool
		left                   int
	}{
		{name: "one copy"},
		{name: "whole branch", group: true},
		{name: "short stream", cut: 1},
		{name: "changed bytes", group: true, change: true, left: 2},
		{name: "last stream short", group: true, cut: 2, left: 1},
		{name: "over limit", large: true},
		{name: "removed save", group: true, removed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gf, release := releaseExample(t, tc.group)
			gf.deps.MateEnabled = true
			gf.deps.Env = func(key string) (string, bool) { return testPoolToken, strings.HasSuffix(key, "_API_TOKEN") }
			gf.answerGuard(map[string]string{"hqpool-3": "!! upload\n", "webpool-7": "!! upload\n"}, nil)
			root := t.TempDir()
			putIn(t, root, "upload", "first")
			ssh := &keptTestSSH{SSHDeployer: gf.ssh, root: root, cut: tc.cut}
			gf.deps.SSH = ssh
			if tc.large {
				if err := os.Truncate(filepath.Join(root, "upload"), keptFileLimit+1); err != nil {
					t.Fatal(err)
				}
			}
			if tc.large {
				ssh.listed = func(n int32) {
					if n == 3 {
						if err := os.Truncate(filepath.Join(root, "upload"), keptFileLimit+2); err != nil {
							t.Error(err)
						}
					}
				}
			}
			if tc.change {
				ssh.after = func(i int32) {
					if i == 2 {
						putIn(t, root, "upload", "later")
					}
				}
			}
			if !tc.group && !tc.large && tc.cut == 0 {
				ssh.listed = func(n int32) {
					if n != 2 {
						return
					}
					ctx, cancel := context.WithCancel(t.Context())
					cancel()
					_, unlock, err := keptDirectory(ctx, gf.deps)
					if err != nil {
						t.Error("writer held the lock across the second read")
						return
					}
					unlock()
					if note := keptOnAcquire(gf.deps, testRepo, "feat"); !strings.Contains(note, "checkout/upload") {
						t.Error("acquire missed the completed save")
					}
				}
			}
			if tc.removed {
				ssh.listed = func(n int32) {
					if n == 3 {
						if err := os.RemoveAll(filepath.Join(gf.deps.StateDir, "kept")); err != nil {
							t.Error(err)
						}
					}
				}
			}
			err := release(LeaseDiscard{})
			if tc.cut == 0 && !tc.change && !tc.large && !tc.removed {
				want := 1
				if tc.group {
					want = 2
				}
				if err != nil || len(gf.records(t)) != 2-want || strings.Count(keptOnAcquire(gf.deps, testRepo, "feat"), "checkout/upload") != want {
					t.Fatalf("return or recovery failed: %v", err)
				}
				return
			}
			if err == nil || len(gf.hq.releaseLog())+len(gf.web.releaseLog()) != 0 || len(gf.records(t)) != 2 {
				t.Fatalf("released before preservation: %v", err)
			}
			if left := keptFolders(t, gf.deps); len(left) != tc.left {
				t.Fatalf("a refused return left %v, want %d", left, tc.left)
			}
			if tc.large {
				if refusedMark(err) == "" || !strings.Contains(err.Error(), "upload") {
					t.Fatalf("missing file or discard mark: %v", err)
				}
				if err := release(LeaseDiscard{Asked: true, Named: refusedMark(err)}); err != nil {
					t.Fatalf("confirmed excess: %v", err)
				}
				if ssh.reads.Load() != 3 || ssh.writes.Load() != 0 {
					t.Fatal("the oversized file was saved or not checked again")
				}
			} else if ssh.writes.Load() != map[bool]int32{false: 1, true: 2}[tc.group] || strings.Contains(err.Error(), "first") {
				t.Fatalf("wrong save failure: %v", err)
			}
		})
	}
	for _, group := range []bool{false, true} {
		t.Run(fmt.Sprintf("oversized entries group=%t", group), func(t *testing.T) {
			gf, release := releaseExample(t, group)
			const held = "!! opt/\n!! photos/\n"
			gf.answerGuard(map[string]string{"hqpool-3": held}, nil)
			parent := release(LeaseDiscard{})
			var want *platform.PlatformError
			if !errors.As(parent, &want) || refusedMark(parent) == "" {
				t.Fatalf("missing ordinary refusal: %v", parent)
			}
			gf.deps.MateEnabled = true
			gf.deps.Env = func(key string) (string, bool) { return testPoolToken, strings.HasSuffix(key, "_API_TOKEN") }
			gf.answerGuard(map[string]string{"hqpool-3": held + "!! upload\n"}, nil)
			root := t.TempDir()
			putIn(t, root, "upload", "small")
			putIn(t, root, "photos/keep", "photo")
			sparse := func(name string, size int64) {
				t.Helper()
				putIn(t, root, name, "x")
				if err := os.Truncate(filepath.Join(root, name), size); err != nil {
					t.Fatal(err)
				}
			}
			sparse("photos/big", keptFileLimit+1)
			for left := keptCopyLimit; left > 0; left -= keptFileLimit {
				sparse(fmt.Sprintf("opt/%d", left), min(left, keptFileLimit))
			}
			if group {
				putIn(t, root, "opt/extra", "x")
			}
			ssh := &keptTestSSH{SSHDeployer: gf.ssh, root: root}
			gf.deps.SSH = ssh
			err := release(LeaseDiscard{})
			var got *platform.PlatformError
			if !errors.As(err, &got) || got.Message != want.Message || got.Suggestion != want.Suggestion || len(gf.hq.releaseLog())+len(gf.web.releaseLog()) != 0 || ssh.calls.Load() != 1 {
				t.Fatalf("want %v with original question and mark, got %v", parent, err)
			}
			putIn(t, root, "upload", "newer")
			if err := release(LeaseDiscard{Asked: true, Named: refusedMark(err)}); err != nil {
				t.Fatalf("confirmed discard: %v", err)
			}
			note := keptOnAcquire(gf.deps, testRepo, "feat")
			if !strings.Contains(note, "checkout/upload") || !strings.Contains(note, "photos/keep") || strings.Contains(note, "photos/big") || strings.Contains(note, "opt/") || len(gf.hq.releaseLog()) == 0 {
				t.Fatalf("wrong recovery after discard: %s", note)
			}
		})
	}
}

// witness: internal/ops/lease_keep_read.go | path.Base(name) == ".git" → path.Base(name) == ".gitignore"
func TestLeaseRelease_LPKeepRepo_ASeparateRepositoryStillNeedsConsent(t *testing.T) {
	d, rec, root := guardFixture(t)
	d.MateEnabled = true
	d.SSH = &keptTestSSH{SSHDeployer: d.SSH, root: root}
	putIn(t, root, ".git/info/exclude", "scratch/\nother/\nupload\n")
	putIn(t, root, "upload", "photo")
	putIn(t, root, "other/.git", "gitdir: ../outside\n")
	inner := filepath.Join(root, "scratch", "deep", "prototype")
	putIn(t, inner, "draft", "one")
	gitIn(t, inner, "init", "-q")
	commitFile(t, inner, "first")
	putIn(t, inner, "draft", "two")
	gitIn(t, inner, "stash", "push", "-q")
	guard, _, err := guardRelease(t.Context(), d, rec, LeaseDiscard{})
	if refusedMark(err) == "" || strings.Join(guard.keep.excess, ",") != "other/,scratch/" || len(guard.keep.files) != 1 || guard.keep.files[0].name != "./upload" {
		t.Fatalf("expected both repositories held and the upload saved, got %v, %v", guard.keep.excess, err)
	}
}

// witness: internal/ops/copy_work.go | if discardMark([]copyRead{again}) != s.marks[i] { → if discardMark([]copyRead{again}) != s.marks[i] && w.unpushed > 0 {
func TestCopySaves_LPLaterWork_NewWorkStopsDestruction(t *testing.T) {
	for _, extra := range []string{"?? draft.txt", " M draft.txt", stashMark + "stash@{0}: new", "!! huge"} {
		t.Run(extra, func(t *testing.T) {
			gf, _ := releaseExample(t, false)
			gf.deps.MateEnabled = true
			gf.deps.Env = func(key string) (string, bool) { return testPoolToken, strings.HasSuffix(key, "_API_TOKEN") }
			root := t.TempDir()
			putIn(t, root, "huge", "x")
			if err := os.Truncate(filepath.Join(root, "huge"), keptFileLimit+1); err != nil {
				t.Fatal(err)
			}
			gf.deps.SSH = &keptTestSSH{SSHDeployer: gf.ssh, root: root}
			gf.answerGuard(nil, nil)
			var saves CopySaves
			defer saves.Close()
			if w := ReadCopies(t.Context(), saves.ReadWith(gf.deps), []string{"hqpool-3"})[0]; w.Mark != "" {
				t.Fatal(w.Text)
			}
			gf.answerGuard(map[string]string{"hqpool-3": extra + "\n"}, nil)
			if err := saves.Save(t.Context()); err == nil || !strings.Contains(err.Error(), "changed") {
				t.Fatalf("new work passed the confirmation: %v", err)
			}
		})
	}
}

// witness: internal/ops/copy_work.go | defer s.stopAll() → if len(s.copies) == 0 { defer s.stopAll() }
func TestCopySaves_LPInspectPark_TheCopyIsParkedBeforeSubmission(t *testing.T) {
	gf, _ := releaseExample(t, false)
	if _, err := LeasePark(t.Context(), gf.deps, "webpool-7"); err != nil {
		t.Fatal(err)
	}
	gf.deps.MateEnabled = true
	gf.deps.Env = func(key string) (string, bool) { return testPoolToken, strings.HasSuffix(key, "_API_TOKEN") }
	gf.answerGuard(nil, nil)
	var saves CopySaves
	defer saves.Close()
	if w := ReadCopies(t.Context(), saves.ReadWith(gf.deps), []string{"webpool-7"})[0]; w.Mark != "" {
		t.Fatal(w.Text)
	}
	if err := saves.Save(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(gf.web.powers, ","); got != "STOPPED c-webpool-7,ACTIVE c-webpool-7,STOPPED c-webpool-7" {
		t.Fatalf("power before submission: %s", got)
	}
}

// witness: internal/ops/lease_group.go | if settledHead != "" && haveFiles { → if settledHead != "" && !haveFiles {
func TestLeaseRelease_LPKeepMoved_ARefusedSettlementSavesNothing(t *testing.T) {
	gf, _ := releaseExample(t, true)
	gf.deps.MateEnabled = true
	gf.deps.Env = func(key string) (string, bool) { return testPoolToken, strings.HasSuffix(key, "_API_TOKEN") }
	root := t.TempDir()
	putIn(t, root, "upload", "photo")
	ssh := &keptTestSSH{SSHDeployer: gf.ssh, root: root}
	gf.deps.SSH = ssh
	gf.answerGuard(map[string]string{"hqpool-3": "!! upload\n"}, nil)
	guard := gf.ssh.fn
	gf.ssh.setHandler(func(host, command string) ([]byte, error) {
		if strings.Contains(command, "checkout-head:") {
			return []byte("checkout-head:" + strings.Repeat("a", 40) + "\ncheckout-branch:feat\ncheckout-clean\n"), nil
		}
		if strings.Contains(command, "settled-lacks") {
			return []byte("settled-lacks"), nil
		}
		return guard(host, command)
	})
	for range 2 {
		change, err := LeaseReleaseGroupAtHead(t.Context(), gf.deps, testRepo, "feat", strings.Repeat("b", 40), func([]LeaseTargetInfo) bool { return true })
		if err != nil || len(change.Leases) != 0 {
			t.Fatalf("moved checkout: %+v, %v", change, err)
		}
	}
	folders, err := filepath.Glob(filepath.Join(gf.deps.StateDir, "kept", "save-*"))
	if err != nil || len(folders) != 0 || ssh.writes.Load() != 0 {
		t.Fatalf("two attempts made %d saves and left %d: %v", ssh.writes.Load(), len(folders), err)
	}
}

// An ignored folder zcp cannot list asks what it asked before zcp saved
// anything, and a confirmed discard still returns the copy.
//
// witness: internal/ops/lease_keep_read.go | if len(w.listed) > 0 { → if len(w.listed) == 0 {
func TestLeaseRelease_LPKeepUnlisted_AFolderNobodyCanListStaysAQuestion(t *testing.T) {
	for _, group := range []bool{false, true} {
		t.Run(fmt.Sprintf("group=%t", group), func(t *testing.T) {
			gf, release := releaseExample(t, group)
			gf.answerGuard(map[string]string{"hqpool-3": "!! opt/\n!! node_modules/\n"}, nil)
			parent := release(LeaseDiscard{})
			gf.deps.MateEnabled = true
			gf.deps.Env = func(key string) (string, bool) { return testPoolToken, strings.HasSuffix(key, "_API_TOKEN") }
			root := t.TempDir()
			putIn(t, root, "opt/two\nlines", "x")
			putIn(t, root, "node_modules/app/.env.local", "VALUE=private")
			gf.deps.SSH = &keptTestSSH{SSHDeployer: gf.ssh, root: root}
			err := release(LeaseDiscard{})
			if err == nil || refusedMark(err) == "" || err.Error() != parent.Error() {
				t.Fatalf("want the question %v, got %v", parent, err)
			}
			if err := release(LeaseDiscard{Asked: true, Named: refusedMark(err)}); err != nil {
				t.Fatalf("confirmed discard: %v", err)
			}
			matches, err := filepath.Glob(filepath.Join(gf.deps.StateDir, "kept", "*", "checkout/node_modules/app/.env.local"))
			if err != nil || len(matches) != 1 {
				t.Fatalf("missing env recovery: %v %v", matches, err)
			}
			if got, readErr := os.ReadFile(matches[0]); readErr != nil || string(got) != "VALUE=private" {
				t.Fatal("wrong env recovery")
			}
		})
	}
}

// witness: internal/ops/lease_keep.go | total += s.size → total = s.size
func TestLeaseRelease_LPKeepLimit_ConcurrentReturnsCountTheIncomingSave(t *testing.T) {
	group := make([]keptCopy, 0, keptMateLimit/keptCopyLimit+1)
	for i := range keptMateLimit / keptCopyLimit {
		e := &keptEntry{printed: "work/", size: keptCopyLimit}
		for j := range keptCopyLimit / keptFileLimit {
			e.files = append(e.files, keptFile{name: fmt.Sprintf("work/%d", j), size: keptFileLimit})
		}
		group = append(group, keptCopy{host: fmt.Sprint(i), entries: []*keptEntry{e}})
	}
	group = append(group, keptCopy{host: "last", entries: []*keptEntry{{printed: "upload", size: 1, files: []keptFile{{name: "upload", size: 1}}}}})
	planCopies(group)
	many := []keptCopy{{host: "many", entries: []*keptEntry{{printed: "work/", files: make([]keptFile, keptCopyFiles+1)}}}}
	planCopies(many)
	if len(many[0].files) != 0 || strings.Join(many[0].excess, ",") != "work/" {
		t.Fatal("more files than one SSH call can send are not left to the person")
	}
	lastBig := group[len(group)-2]
	if len(group[len(group)-1].files) != 1 || len(lastBig.files) != 0 || strings.Join(lastBig.excess, ",") != "work/" {
		t.Fatal("the group split a folder or displaced a small upload")
	}

	now := time.Unix(1800000000, 0)
	root := t.TempDir()
	putIn(t, root, "upload", "photo")
	d := LeaseDeps{MateEnabled: true, StateDir: t.TempDir(), SSH: &keptTestSSH{root: root}, Now: func() time.Time { return now }}
	c := keptCopy{host: "pool-1", root: root, repo: testRepo, branch: "next", acquired: "first"}
	if err := c.inspect(t.Context(), d, unsavedWork{ignored: []string{"upload"}}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(d.StateDir, "kept")
	copies := []keptCopy{c}
	planCopies(copies)
	save := func() {
		t.Helper()
		saves, err := saveCopies(t.Context(), d, copies)
		if err != nil {
			t.Fatal(err)
		}
		saves[0].isGone()
		saves.settle(t.Context(), d)
	}
	save()
	now = now.Add(time.Hour)
	copies[0].acquired = "second"
	save()
	partial := filepath.Join(dir, ".partial-interrupted")
	putIn(t, partial, "upload", "short")
	note := keptOnAcquire(d, testRepo, "next")
	if strings.Count(note, "checkout/upload") != 2 || !strings.Contains(note, "without overwriting") || !strings.Contains(note, "within the Mate's storage limit") {
		t.Fatalf("missing holdings: %s", note)
	}
	if _, err := os.Stat(partial); err != nil {
		t.Error("acquire removed the interrupted save")
	}
	if keptOnAcquire(d, testRepo, "other") != "" {
		t.Error("another branch sees saved files")
	}
	previous, err := listSaves(dir, keptScope(testRepo, "next"), now)
	if err != nil || len(previous) != 2 {
		t.Fatal("missing completed saves")
	}
	if err := os.Truncate(filepath.Join(dir, previous[0].name, "checkout/upload"), keptMateLimit-int64(len("photo"))); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	ssh := d.SSH.(*keptTestSSH)
	ssh.after = func(_ int32) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, unlock, err := keptDirectory(ctx, d)
		if err == nil {
			unlock()
			t.Error("another writer entered during the save")
		}
		if got := keptOnAcquire(d, testRepo, "next"); strings.Count(got, "checkout/upload") != 2 {
			t.Errorf("acquire during save: %s", got)
		}
	}
	copies[0].acquired = "third"
	save()
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Error("writer left an interrupted save")
	}
	if _, err := os.Stat(filepath.Join(dir, previous[0].name)); !os.IsNotExist(err) {
		t.Error("incoming save exceeded the total")
	}
	left, err := listSaves(dir, keptScope(testRepo, "next"), now)
	if err != nil || len(left) != 2 || left[0].name != previous[1].name {
		t.Fatalf("eviction chose the wrong save: %v, %v", left, err)
	}
	now = now.Add(keptLifetime - time.Hour)
	if got := keptOnAcquire(d, testRepo, "next"); strings.Count(got, "checkout/upload") != 1 {
		t.Errorf("wrong expiry: %s", got)
	}
}

// witness: internal/ops/lease_keep_read.go | size > keptFileLimit || unread[name] → size > keptFileLimit
func TestLeaseRelease_LPKeepUnread_AnUnreadableFileIsAsked(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	gf, release := releaseExample(t, false)
	gf.deps.MateEnabled = true
	gf.deps.Env = func(key string) (string, bool) { return testPoolToken, strings.HasSuffix(key, "_API_TOKEN") }
	root := t.TempDir()
	putIn(t, root, "upload", "photo")
	putIn(t, root, "locked", "private")
	if err := os.Chmod(filepath.Join(root, "locked"), 0); err != nil {
		t.Fatal(err)
	}
	gf.deps.SSH = &keptTestSSH{SSHDeployer: gf.ssh, root: root}
	gf.answerGuard(map[string]string{"hqpool-3": "!! upload\n!! locked\n"}, nil)
	err := release(LeaseDiscard{})
	mark := refusedMark(err)
	if mark == "" || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("want the unreadable file named with a mark, got %v", err)
	}
	if err := release(LeaseDiscard{Asked: true, Named: mark}); err != nil {
		t.Fatalf("confirmed discard: %v", err)
	}
	if note := keptOnAcquire(gf.deps, testRepo, "feat"); !strings.Contains(note, "checkout/upload") || strings.Contains(note, "locked") {
		t.Fatalf("wrong recovery: %s", note)
	}
}

// witness: internal/ops/copy_work.go | notes = append(notes, note) → _ = note
func TestCopySaves_LPKeepSays_TheAnswerNamesTheFolder(t *testing.T) {
	gf, _ := releaseExample(t, false)
	gf.deps.MateEnabled = true
	gf.deps.Env = func(key string) (string, bool) { return testPoolToken, strings.HasSuffix(key, "_API_TOKEN") }
	root := t.TempDir()
	putIn(t, root, "upload", "photo")
	gf.deps.SSH = &keptTestSSH{SSHDeployer: gf.ssh, root: root}
	gf.answerGuard(map[string]string{"hqpool-3": "!! upload\n"}, nil)
	var saves CopySaves
	defer saves.Close()
	ReadCopies(t.Context(), saves.ReadWith(gf.deps), []string{"hqpool-3"})
	if err := saves.Save(t.Context()); err != nil {
		t.Fatal(err)
	}
	if kept, err := saves.Sent(nil); err != nil || !strings.Contains(kept, "checkout/upload") || !strings.Contains(kept, filepath.Join(gf.deps.StateDir, "kept")) {
		t.Fatalf("saved %q, %v", kept, err)
	}
}

// witness: internal/ops/lease_keep.go | err == nil && now.Before(s.at.Add(keptLifetime)) → err == nil
// witness: internal/ops/lease_keep.go | return b.at.Compare(a.at) → return a.at.Compare(b.at)
func TestKeptSaves_LPKeepListed_EveryBranchNewestFirst(t *testing.T) {
	t.Parallel()
	state, now := t.TempDir(), time.Unix(1800000000, 0)
	save := func(age time.Duration, branch string, files ...string) {
		for _, name := range files {
			putIn(t, state, fmt.Sprintf("kept/save-%d-%s-first-1/checkout/%s", now.Add(-age).UnixNano(), keptScope(testRepo, branch), name), "x")
		}
	}
	if got := KeptSaves(state, now, 1); got != "" {
		t.Fatalf("no save reads %q", got)
	}
	save(keptLifetime+time.Hour, "gone", "expired")
	putIn(t, state, "kept/.partial-x/upload", "x")
	if got := KeptSaves(state, now, 1); got != "" {
		t.Fatalf("an expired save reads %q", got)
	}
	save(2*time.Hour, "feat", "older")
	save(time.Hour, "next", "a", "b", "c", "d")
	one, all := KeptSaves(state, now, 1), KeptSaves(state, now, 10)
	if !strings.Contains(one, "checkout/a, ") || !strings.Contains(one, "and 1 more") || strings.Contains(one, "checkout/older") || !strings.Contains(one, "1 older in ") {
		t.Errorf("one = %s", one)
	}
	if !strings.Contains(all, "checkout/older") || strings.Index(all, "checkout/a") > strings.Index(all, "checkout/older") || strings.Contains(all, "expired") {
		t.Errorf("all = %s", all)
	}
}
