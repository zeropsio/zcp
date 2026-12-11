//go:build unix

package service

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// endSideWork kills the side work (sideWork) and reaps this process's own children among it, so the
// zcp a reload execs inherits only the server.
func endSideWork(server int) {
	self := os.Getpid()
	parent := procParents()
	work := sideWork(self, server, parent)
	for _, pid := range work {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	deadline := time.Now().Add(2 * time.Second)
	for _, pid := range work {
		if parent[pid] != self {
			continue
		}
		for time.Now().Before(deadline) {
			var ws syscall.WaitStatus
			got, err := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
			if got == pid || err != nil {
				break // reaped here, or by its os/exec waiter
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// procParents maps every process in /proc to its parent; empty where there is no /proc.
func procParents() map[int]int {
	out := map[int]int{}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return out
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		i := bytes.LastIndexByte(stat, ')')
		if i < 0 {
			continue
		}
		fields := strings.Fields(string(stat[i+1:]))
		if len(fields) < 2 {
			continue
		}
		if pp, err := strconv.Atoi(fields[1]); err == nil {
			out[pid] = pp
		}
	}
	return out
}
