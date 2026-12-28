// Tests for: internal/state/internal/disk (disk_SENTENCES.md).
package disk

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

var plain = Form{Dir: 0o755, File: 0o600, Temp: ".rec-*.tmp"}

// witness: internal/state/internal/disk/disk.go | return "", ErrNoFolder → return name, nil
func TestDir_DKNone_WithoutAFolderNothingIsReadOrWritten(t *testing.T) {
	t.Chdir(t.TempDir())
	none := At("")
	if _, err := Read(none, "rec.json"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Read = %v, want nothing there", err)
	}
	if _, err := List(none, "recs"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("List = %v, want nothing there", err)
	}
	_, logged := Append(none, "one.log", plain)
	_, _, scratch := Scratch(none, ".", "one-*")
	_, held := Take(context.Background(), none, "rec.lock", Lock{File: 0o600})
	for name, err := range map[string]error{
		"Replace": Replace(none, "rec.json", []byte("{}"), plain),
		"Create":  Create(none, "rec.json", []byte("{}"), plain),
		"Touch":   Touch(none, "mark", time.Now(), plain),
		"Folder":  Folder(none, "recs", 0o755),
		"Remove":  Remove(none, "rec.json"),
		"Append":  logged,
		"Scratch": scratch,
		"Take":    held,
	} {
		if !errors.Is(err, ErrNoFolder) {
			t.Errorf("%s = %v, want ErrNoFolder", name, err)
		}
	}
	if left, err := os.ReadDir("."); err != nil || len(left) != 0 {
		t.Errorf("the working directory holds %v (%v), want nothing", left, err)
	}
}

// witness: internal/state/internal/disk/disk.go | if !filepath.IsLocal(filepath.FromSlash(name)) → if name == ""
func TestDir_DKInside_ANameOutOfTheFolderIsRefused(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	d := At(filepath.Join(root, "state"))
	if err := os.WriteFile(filepath.Join(root, "secret"), []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../secret", "a/../../secret", "/secret", ""} {
		if got, err := Read(d, name); err == nil || errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Read(%q) = %q, %v, want a refusal", name, got, err)
		}
		if err := Replace(d, name, []byte("in"), plain); err == nil {
			t.Errorf("Replace(%q) wrote", name)
		}
		if err := RemoveAll(d, name); err == nil {
			t.Errorf("RemoveAll(%q) removed", name)
		}
	}
}

func leftOver(t *testing.T, d Dir, name string) {
	t.Helper()
	if err := errors.Join(Folder(d, path.Dir(name), 0o700), os.WriteFile(Path(d, name), []byte("half of a longer record"), 0o644)); err != nil {
		t.Fatal(err)
	}
}

func mkdir(t *testing.T, mode fs.FileMode) string {
	t.Helper()
	made := filepath.Join(t.TempDir(), "beside")
	if err := os.Mkdir(made, mode); err != nil {
		t.Fatal(err)
	}
	return made
}

// witness: internal/state/internal/disk/disk.go | f.Chmod(form.File) → f.Chmod(0o600)
// witness: internal/state/internal/disk/disk.go | os.MkdirAll(filepath.Dir(path), form.Dir) → os.MkdirAll(filepath.Dir(path), 0o755)
func TestReplace_DKForm_TheRecordItsFolderAndNothingElse(t *testing.T) {
	t.Parallel()
	for _, form := range []Form{
		{Dir: 0o700, File: 0o600, Temp: ".rec-*.tmp"},
		{Dir: 0o755, File: 0o644, Temp: ".rec-*.tmp"},
		{Dir: 0o700, File: 0o600},
	} {
		d := At(t.TempDir())
		if form.Temp == "" { // a writer killed under the lock left it, open to all
			leftOver(t, d, "recs/one.json.tmp")
		}
		for _, data := range []string{"a long first record", "short"} {
			if err := Replace(d, "recs/one.json", []byte(data), form); err != nil {
				t.Fatal(err)
			}
			if got, err := Read(d, "recs/one.json"); err != nil || string(got) != data {
				t.Errorf("Read = %q, %v, want %q", got, err, data)
			}
		}
		entries, err := List(d, "recs")
		if err != nil || len(entries) != 1 || entries[0].Name() != "one.json" {
			t.Errorf("%+v leaves %v (%v), want the record alone", form, entries, err)
		}
		// The umask takes its part of a folder's mode, never of the record's.
		beside, err := os.Stat(mkdir(t, form.Dir))
		if err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]fs.FileMode{"recs": beside.Mode().Perm(), "recs/one.json": form.File} {
			if info, err := Info(d, name); err != nil || info.Mode().Perm() != want {
				t.Errorf("%s has %v (%v), want %v", name, info.Mode().Perm(), err, want)
			}
		}
	}
}

// witness: internal/state/internal/disk/lock.go | held, err := tryLock(f, l.Shared) → held, err := true, error(nil)
// witness: internal/state/internal/disk/lock.go | held, err := tryLock(f, l.Shared) → held, err := tryLock(f, false)
func TestTake_DKOne_OneHolderOrOnlySharedOnes(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		first, second bool
		together      bool
	}{{false, false, false}, {false, true, false}, {true, false, false}, {true, true, true}} {
		d := At(t.TempDir())
		once := func(shared bool) (func(), error) {
			return Take(context.Background(), d, "locks/one.lock", Lock{Dir: 0o700, File: 0o600, Shared: shared})
		}
		release, err := once(tt.first)
		if err != nil {
			t.Fatal(err)
		}
		second, err := once(tt.second)
		if tt.together != (err == nil) || !tt.together && !errors.Is(err, ErrHeld) {
			t.Errorf("shared %v beside shared %v = %v, want together %v", tt.second, tt.first, err, tt.together)
		}
		if err == nil {
			second()
		}
		release()
		again, err := once(false)
		if err != nil {
			t.Errorf("a released lock is held: %v", err)
			continue
		}
		again()
	}
}

// witness: internal/state/internal/disk/lock.go | left <= 0 → left <= l.For
// witness: internal/state/internal/disk/lock.go | return ended() → return ErrHeld
func TestTake_DKWait_AsLongAsAskedOrTheCallLives(t *testing.T) {
	t.Parallel()
	bounded := Lock{File: 0o600, For: 10 * time.Second, Every: 50 * time.Millisecond}
	endless := Lock{File: 0o600, For: Always, Every: 50 * time.Millisecond}
	for _, tt := range []struct {
		name     string
		lock     Lock
		released time.Duration
		canceled time.Duration
		want     error
		took     time.Duration
	}{
		{name: "it comes free", lock: bounded, released: 9*time.Second - time.Millisecond, took: 9 * time.Second},
		{name: "it stays held", lock: bounded, released: time.Minute, want: ErrHeld, took: 10 * time.Second},
		{name: "the call ends first", lock: endless, released: time.Hour, canceled: 30 * time.Second, want: context.Canceled, took: 30 * time.Second},
		{name: "no end to the wait", lock: endless, released: 40*time.Minute - time.Millisecond, took: 40 * time.Minute},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := At(t.TempDir())
				release, err := Take(t.Context(), d, "one.lock", bounded)
				if err != nil {
					t.Fatal(err)
				}
				time.AfterFunc(tt.released, release)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tt.canceled > 0 {
					time.AfterFunc(tt.canceled, cancel)
				}
				waits, start := 0, time.Now()
				tt.lock.Waits = func() { waits++ }
				got, err := Take(ctx, d, "one.lock", tt.lock)
				if !errors.Is(err, tt.want) || time.Since(start) != tt.took || waits != 1 {
					t.Errorf("Take = %v after %s told %d times, want %v after %s told once", err, time.Since(start), waits, tt.want, tt.took)
				}
				if err == nil {
					got()
				}
				time.Sleep(time.Hour) // the first holder lets go inside the test
			})
		})
	}
}

// witness: internal/state/internal/disk/disk.go | if err == nil && check != nil { → if check != nil && check(temp.Name()) == nil {
func TestReplaceBy_DKStream_OnlyAWholeCheckedCopyTakesThePlace(t *testing.T) {
	t.Parallel()
	d := At(t.TempDir())
	refused := errors.New("refused")
	text := func(s string) func(io.Writer) error {
		return func(w io.Writer) error { _, err := io.WriteString(w, s); return err }
	}
	cut := func(w io.Writer) error { return errors.Join(text("ha")(w), refused) }
	for _, tt := range []struct {
		name  string
		write func(io.Writer) error
		check func(string) error
		err   error
		want  string
	}{
		{"whole", text("first"), nil, nil, "first"},
		{"cut", cut, func(string) error { return nil }, refused, "first"},
		{"refused", text("second"), func(string) error { return refused }, refused, "first"},
		{"checked", text("second"), func(path string) error {
			if got, err := os.ReadFile(path); err != nil || string(got) != "second" {
				t.Errorf("the check sees %q (%v), want the whole copy", got, err)
			}
			return nil
		}, nil, "second"},
	} {
		if err := ReplaceBy(d, "recs/one", plain, tt.write, tt.check); !errors.Is(err, tt.err) {
			t.Errorf("%s: %v, want %v", tt.name, err, tt.err)
		}
		if got, err := Read(d, "recs/one"); err != nil || string(got) != tt.want {
			t.Errorf("%s: the record is %q (%v), want %q", tt.name, got, err, tt.want)
		}
	}
	if entries, err := List(d, "recs"); err != nil || len(entries) != 1 {
		t.Errorf("the folder holds %v (%v), want the record alone", entries, err)
	}
}
