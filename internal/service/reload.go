package service

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/update"
)

// adoptEnv names the server a reloaded zcp adopts: the pid of the Mate server the supervisor that
// exec'd it was running (reloadZCP). Exec keeps the pid, so that server is still this process's child.
const adoptEnv = "ZCP_ADOPT"

// reloadable keeps the Mate's server across a zcp update (docs/mate-contract.md, the updater seam): from the launch
// on, the updater's SIGHUP execs the zcp the exec rule names and the new image adopts the server.
// Registered before the launch, so a SIGHUP then waits for the server instead of ending zcp.
func reloadable(watch childWatch) childWatch {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	return func(child *os.Process, exited <-chan bool) {
		go reloadOnHangup(hup, child.Pid)
		if watch != nil {
			watch(child, exited)
		}
	}
}

func reloadOnHangup(hup <-chan os.Signal, server int) {
	for range hup {
		if err := reloadZCP(server); err != nil {
			logMate(fmt.Sprintf("reload: %v; this zcp runs on", err))
		}
	}
}

// reloadZCP replaces this supervisor, never its server: it execs the zcp the exec rule names for
// this boot, else last-good, with the server's pid in ZCP_ADOPT. The server, its sockets and every
// turn in it run on; the work this zcp ran beside the server ends as a restart of the unit ends it.
// It returns nil when this zcp already is that zcp, and otherwise only when the exec failed.
func reloadZCP(server int) error {
	store := update.MateStore()
	rec, err := store.ReadRecord()
	if err != nil {
		return err
	}
	bin, what := store.LastGoodBinary(), "last-good"
	if to := update.ExecTarget(rec, update.WhatZCP, update.BootID(), store.LastGood()); to != "" {
		bin, what = store.Binary(to), "candidate "+to
	}
	target, err := filepath.EvalSymlinks(bin)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", bin, err)
	}
	if self, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(self); err == nil && resolved == target {
			return nil
		}
	}
	endSideWork(server)
	logMate(fmt.Sprintf("reload: zcp %s adopts the server, pid %d", what, server))
	return syscall.Exec(bin, append([]string{bin}, os.Args[1:]...), adoptionEnv(os.Environ(), server))
}

// adoptionEnv is the environment a reload execs with: the server's pid to adopt, and no candidate
// mark, which only a server's launch reads and the adopted zcp launches none.
func adoptionEnv(env []string, server int) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, adoptEnv+"=") || strings.HasPrefix(kv, update.CandidateEnv+"=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, adoptEnv+"="+strconv.Itoa(server))
}

// adoptedServer reads and clears ZCP_ADOPT, so no process this zcp starts inherits it. A value that
// is no pid is still an adoption (pid 0): this zcp must not launch a second server beside one running.
func adoptedServer() (int, bool) {
	v, ok := os.LookupEnv(adoptEnv)
	if !ok {
		return 0, false
	}
	_ = os.Unsetenv(adoptEnv)
	pid, err := strconv.Atoi(v)
	if err != nil || pid <= 0 {
		return 0, true
	}
	return pid, true
}

// superviseAdopted is the start of a zcp a reload exec'd: its server runs and answers, so the exec
// rule, the version choice, the TasksMax tune and the launch are skipped; the state lock and the
// work beside the server are taken again, and the server is supervised as runCommand supervises it.
// An error ends this zcp and so the unit, whose next start is a plain one.
func superviseAdopted(server int) error {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	if server <= 0 {
		return fmt.Errorf("start mate: %s names no server", adoptEnv)
	}
	child, err := os.FindProcess(server)
	if err != nil {
		return fmt.Errorf("start mate: adopt pid %d: %w", server, err)
	}
	release, err := hq.LockMateState(hq.MateStateLockPath())
	if err != nil {
		return fmt.Errorf("start mate: %w", err)
	}
	defer release()
	logMate(fmt.Sprintf("adopted the server, pid %d", server))
	go mateLaunchSetup()
	go reloadOnHangup(hup, server)
	err = superviseChild(mate.BinPath(), mate.UnitName, child, signals, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[zcp] service %s: exited with error: %v\n", mate.UnitName, err)
	} else {
		fmt.Fprintf(os.Stderr, "[zcp] service %s: exited cleanly\n", mate.UnitName)
	}
	return err
}

// sideWork is every process under self but the server and the server's own tree: what a restart of
// the unit would end and a reload must end itself.
func sideWork(self, server int, parent map[int]int) []int {
	kids := map[int][]int{}
	for pid, pp := range parent {
		kids[pp] = append(kids[pp], pid)
	}
	for _, k := range kids {
		sort.Ints(k)
	}
	var out []int
	var walk func(int)
	walk = func(p int) {
		for _, c := range kids[p] {
			out = append(out, c)
			walk(c)
		}
	}
	for _, c := range kids[self] {
		if c != server {
			out = append(out, c)
			walk(c)
		}
	}
	return out
}
