package disk

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"
)

const (
	helperEnv = "ZCP_DISK_TEST_HELPER"
	folderEnv = "ZCP_DISK_TEST_FOLDER"
)

// TestMain lets this test binary be the other process of the tests below.
func TestMain(m *testing.M) {
	if does := os.Getenv(helperEnv); does != "" {
		if err := other(does, At(os.Getenv(folderEnv))); err != nil {
			panic(err)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// other writes until it is killed, writes past a limit, or holds a lock until
// it is killed. It says ready once a test may go on.
func other(does string, d Dir) error {
	switch does {
	case "write":
		for i := byte(0); ; i++ {
			if err := Replace(d, "one.json", content('a'+i%26), plain); err != nil {
				return err
			}
			if i == 0 {
				say()
			}
		}
	case "full":
		if err := limitFileSize(1000); err != nil {
			return err
		}
		for _, form := range []Form{plain, {File: 0o600}} {
			if err := Replace(d, "one.json", content('z'), form); err == nil {
				return errors.New("a write past the limit succeeded")
			}
		}
		if err := Create(d, "two.json", content('z'), plain); err == nil {
			return errors.New("a creation past the limit succeeded")
		}
		say()
	case "hold":
		release, err := Take(context.Background(), d, "one.lock", Lock{File: 0o600})
		if err != nil {
			return err
		}
		say()
		time.Sleep(time.Hour)
		runtime.KeepAlive(release) // an unreachable lock file is closed, which frees it
	}
	return nil
}

func say() { _, _ = os.Stdout.WriteString("ready\n") }

func content(b byte) []byte { return bytes.Repeat([]byte{b}, 1<<20) }

// helper starts the other process and returns once it says it is ready.
func helper(t *testing.T, does, folder string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0]) //nolint:gosec // re-runs this test binary
	cmd.Env = append(os.Environ(), helperEnv+"="+does, folderEnv+"="+folder)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewReader(out)
	if said, err := lines.ReadString('\n'); said != "ready\n" {
		rest, _ := io.ReadAll(lines)
		t.Fatalf("the %s process said %q (%v) %s", does, said, err, rest)
	}
	return cmd
}

func kill(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait() // killed is an error
}

// witness: internal/state/internal/disk/disk.go | temp, err := openTemp(path, form) → temp, err := os.Create(path)
func TestReplace_DKCut_AKilledWriterLeavesAWholeRecord(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	const wanted, tries = 5, 200
	inTheMiddle := 0 // a kill before the rename leaves the temporary file
	for i := 0; i < tries && inTheMiddle < wanted; i++ {
		cmd := helper(t, "write", folder)
		time.Sleep(time.Duration(i%10) * time.Millisecond)
		kill(t, cmd)
		got, err := Read(At(folder), "one.json")
		if err != nil || len(got) != 1<<20 || !bytes.Equal(got, content(got[0])) {
			t.Fatalf("after kill %d the record has %d bytes (%v), want one whole write", i, len(got), err)
		}
		entries, err := List(At(folder), ".")
		if err != nil {
			t.Fatal(err)
		}
		inTheMiddle = len(entries) - 1
	}
	if inTheMiddle < wanted {
		t.Errorf("%d of %d kills came in the middle of a write, want %d", inTheMiddle, tries, wanted)
	}
}

// witness: internal/state/internal/disk/disk.go | _ = os.Remove(temp.Name()) → _ = temp
// witness: internal/state/internal/disk/disk.go | _ = os.Remove(path) → _ = path
func TestReplace_DKFull_NoRoomCostsNothing(t *testing.T) {
	t.Parallel()
	if !limitsFileSize {
		t.Skip("no process here can be given a limit on what it writes")
	}
	folder := t.TempDir()
	if err := Replace(At(folder), "one.json", []byte("old"), plain); err != nil {
		t.Fatal(err)
	}
	if err := helper(t, "full", folder).Wait(); err != nil {
		t.Fatal(err)
	}
	entries, err := List(At(folder), ".")
	if err != nil || len(entries) != 1 {
		t.Errorf("the folder holds %v (%v), want the old record alone", entries, err)
	}
	if got, err := Read(At(folder), "one.json"); err != nil || string(got) != "old" {
		t.Errorf("the record is %q (%v), want the old one", got, err)
	}
}

// witness: internal/state/internal/disk/lock_unix.go | return flock(f, kind(shared)) → return nil
func TestTake_DKDead_TheLockOfAKilledProcessIsFree(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	cmd := helper(t, "hold", folder)
	once := Lock{File: 0o600}
	if release, err := Take(t.Context(), At(folder), "one.lock", once); err == nil {
		release()
		t.Fatal("two processes hold one lock")
	}
	kernel := make(chan error, 1)
	go func() {
		release, err := Take(context.Background(), At(folder), "one.lock", Lock{File: 0o600, For: Always})
		if err == nil {
			release()
		}
		kernel <- err
	}()
	select {
	case err := <-kernel:
		t.Fatalf("the waiter had the lock of a living process: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	kill(t, cmd)
	if err := <-kernel; err != nil {
		t.Error(err)
	}
}
