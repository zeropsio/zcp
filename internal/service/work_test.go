package service

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/testexec"
	"github.com/zeropsio/zcp/internal/tools"
)

type workTrace struct{ events []string }

func (w *workTrace) deps() workDeps {
	return workDeps{
		notify: func(s string) error { w.events = append(w.events, "notify "+s); return nil },
		lock: func() (func(), error) {
			w.events = append(w.events, "lock")
			return func() { w.events = append(w.events, "unlock") }, nil
		},
		setup: func() { w.events = append(w.events, "setup") },
		log:   func(string) {},
	}
}

func stopped() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// witness: internal/service/work.go | 	d.setup() → 	_ = d.setup
func TestWork_WorkReady_AfterConstruction(t *testing.T) {
	var w workTrace
	if err := work(stopped(), w.deps()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"lock", "setup", "notify READY=1", "unlock"}; !slices.Equal(w.events, want) {
		t.Fatalf("events %v, want %v", w.events, want)
	}
}

// witness: internal/service/work.go | 	release, err := d.lock() → 	release, err := d.lock(); err = nil
func TestWork_WorkLock_HeldLockNoReady(t *testing.T) {
	var w workTrace
	d := w.deps()
	d.lock = func() (func(), error) { return func() {}, errors.New("held by another") }
	if err := work(stopped(), d); err == nil || len(w.events) != 0 {
		t.Fatalf("a held lock: err %v events %v, want an error, no side work and no READY", err, w.events)
	}
}

// The ssh is one a process started by zcp work opens, as a warm clone's zcp lease does.
//
// non-parallel: t.Setenv puts a fake ssh, which prints its arguments, first on PATH.
//
// witness: internal/service/work.go | 	if err := platform.OwnSSHMasters(); err != nil { → 	if _, err := platform.OwnSSHMasters, error(nil); err != nil {
func TestWork_WorkSSH_MasterOfItsOwn(t *testing.T) {
	const child = "ZCP_TEST_SSH_OF_WORKS_CHILD"
	if os.Getenv(child) == "1" {
		args, err := platform.NewSystemSSHDeployer().ExecSSH(t.Context(), "docsdev", "true")
		t.Logf("ssh %s%v", args, err)
		return
	}
	bin := t.TempDir()
	if err := testexec.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\necho \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(child, "1")
	t.Setenv("ZCP_OWN_SSH_MASTERS", "")
	var w workTrace
	d := w.deps()
	var out []byte
	var runErr error
	d.setup = func() {
		out, runErr = exec.CommandContext(t.Context(), os.Args[0], "-test.v", "-test.run=^"+t.Name()+"$").CombinedOutput() //nolint:gosec // this test binary, run again
	}
	if err := work(stopped(), d); err != nil || runErr != nil {
		t.Fatalf("%v %v\n%s", err, runErr, out)
	}
	if !bytes.Contains(out, []byte("ssh -o ControlPath=/tmp/ssh-mux-work-%C ")) {
		t.Fatalf("a child of zcp work ran ssh without a ControlPath of its own:\n%s", out)
	}
}

// A Go panic exits 2, which the unit's RestartPreventExitStatus=2 never starts again; a signal's end it does.
//
// witness: internal/service/work.go | 	debug.SetTraceback("crash") → 	debug.SetTraceback("all")
func TestWork_WorkPanic_KeeperEndsTheProcess(t *testing.T) {
	const child = "ZCP_TEST_PANICKING_KEEPER"
	if os.Getenv(child) == "1" {
		var w workTrace
		d := w.deps()
		d.setup = func() {
			go tools.KeepMatePools(t.Context(), func() func(string) string { panic("the keeper broke") }, logHQ)
		}
		_ = work(t.Context(), d)
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$") //nolint:gosec // this test binary, run again as zcp work
	cmd.Env = append(os.Environ(), child+"=1")
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != -1 {
		t.Fatalf("zcp work with a panicking keeper: %v, want it ended by a signal, which systemd restarts\n%s", err, out)
	}
	if !bytes.Contains(out, []byte("panic: the keeper broke")) || !bytes.Contains(out, []byte("tools.KeepMatePools")) {
		t.Fatalf("the crash is not said with its stack:\n%s", out)
	}
}
