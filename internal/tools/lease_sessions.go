package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A lease is bound in Mate to the conversation whose acquire took it; a
// second conversation acquiring the same branch on the same pool gets it back
// `reused` and is bound to nothing (docs/spec-mate.md §6.3). A release of the
// branch on the first conversation's archive would take the lease from under
// the second, so every acquire inside a Mate records which zcp session — one
// per MCP server process (docs/spec-work-session.md) — took or reused each
// lease it answers, and `zcp lease release` refuses a lease another live
// session reused (docs/spec-workflows.md §8 DP-35). The record is zcp's own,
// beside the lease's, never the lease's: <stateDir>/lease-sessions/<alias>/
// <pid>.json, one file per session, so sessions never write one file at once.

// leaseSessionsDir is where zcp records the sessions of each lease, under the
// state dir.
const leaseSessionsDir = "lease-sessions"

// leaseSession is one zcp session's acquire of a lease.
type leaseSession struct {
	// AcquiredAt is the lease's own acquire time, as zcp's record keeps it:
	// a session of an earlier lease under the same alias names another.
	AcquiredAt string `json:"acquiredAt"`
	PID        int    `json:"pid"`
	// Start is the process's start time (workflow.CurrentProcessStartTime),
	// so a recycled PID never reads as the session.
	Start string `json:"start,omitempty"`
	// At is when the session's acquire answered.
	At string `json:"at"`
	// Reused: the session's acquire returned the lease another acquire took.
	Reused bool `json:"reused"`
	// Serving is the conversation's ZCP_SERVING_FILE, which the Mate server
	// writes before each of its turns; "" outside a Mate's conversation.
	Serving string `json:"serving,omitempty"`
}

// takenLeases is what this zcp process — one conversation — took or got back,
// by alias: the acquire time of the lease its acquire answered. A release by
// alias is checked against it (ops.LeaseReleaseBy), since the pool gives an
// alias out again. It ends with the process: a resumed conversation names the
// branch instead.
type takenLeases struct {
	mu sync.Mutex
	at map[string]string
}

func newTakenLeases() *takenLeases { return &takenLeases{at: map[string]string{}} }

func (l *takenLeases) take(views []ops.LeaseView) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, v := range views {
		if v.Alias != "" && v.AcquiredAt != "" {
			l.at[v.Alias] = v.AcquiredAt
		}
	}
}

func (l *takenLeases) acquiredAt(alias string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.at[alias]
}

// recordLeaseSessions records this zcp session against each lease an acquire
// answered, best-effort: a session already recorded as the lease's acquirer
// stays one, and records of an earlier lease under an alias go.
func recordLeaseSessions(stateDir string, views []ops.LeaseView) {
	if stateDir == "" {
		return
	}
	pid := os.Getpid()
	now := time.Now().UTC().Format(time.RFC3339)
	serving, _ := os.LookupEnv(servingFileEnv)
	for _, v := range views {
		if v.Alias == "" || v.AcquiredAt == "" {
			continue
		}
		dir := filepath.Join(stateDir, leaseSessionsDir, v.Alias)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			continue
		}
		removeLeaseSessions(dir, func(acquiredAt string) bool { return acquiredAt != v.AcquiredAt })
		s := leaseSession{AcquiredAt: v.AcquiredAt, PID: pid, Start: workflow.CurrentProcessStartTime(), At: now, Reused: v.Reused, Serving: serving}
		path := filepath.Join(dir, strconv.Itoa(pid)+".json")
		if kept, ok := readLeaseSession(path); ok && kept.AcquiredAt == v.AcquiredAt && !kept.Reused {
			s.Reused, s.At = false, kept.At
		}
		raw, err := json.Marshal(s)
		if err != nil {
			continue
		}
		tmp := path + ".tmp"
		if os.WriteFile(tmp, raw, 0o600) == nil {
			_ = os.Rename(tmp, path)
		}
	}
}

// removeLeaseSessions removes the records in dir of each lease whose acquire
// time of says so.
func removeLeaseSessions(dir string, of func(acquiredAt string) bool) {
	paths, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, path := range paths {
		if s, ok := readLeaseSession(path); ok && of(s.AcquiredAt) {
			_ = os.Remove(path)
		}
	}
}

// conversationsSilent answers ops.LeaseDeps.ConversationsSilent from the
// session records: a conversation's last turn began when the Mate server last
// wrote its serving file. own is this conversation's, which is asking for the
// place. A lease no conversation is recorded for, or one whose serving file
// cannot be read, is not silent.
func conversationsSilent(stateDir, own string) func(ops.LeaseTargetInfo, time.Time) bool {
	return func(lease ops.LeaseTargetInfo, since time.Time) bool {
		if lease.Caller {
			return true
		}
		held := 0
		for _, s := range readLeaseSessions(stateDir, lease.Alias) {
			if s.AcquiredAt != lease.AcquiredAt {
				continue
			}
			held++
			if s.Serving != "" && s.Serving == own {
				continue
			}
			wrote, err := os.Stat(s.Serving)
			if err != nil || !wrote.ModTime().Before(since) {
				return false
			}
		}
		return held > 0
	}
}

// readLeaseSession reads one session record; false when it cannot be read.
func readLeaseSession(path string) (leaseSession, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return leaseSession{}, false
	}
	var s leaseSession
	if json.Unmarshal(raw, &s) != nil || s.PID <= 0 {
		return leaseSession{}, false
	}
	return s, true
}

// readLeaseSessions is every session record of alias, by PID; none when none
// is kept or the directory cannot be read.
func readLeaseSessions(stateDir, alias string) []leaseSession {
	paths, err := filepath.Glob(filepath.Join(stateDir, leaseSessionsDir, alias, "*.json"))
	if err != nil {
		return nil
	}
	var out []leaseSession
	for _, path := range paths {
		if s, ok := readLeaseSession(path); ok {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b leaseSession) int { return a.PID - b.PID })
	return out
}

// oweTakenLeases records which conversations lost the leases an acquire of
// branch released to take their place, for each to be told once
// (LA-TAKENTOLD), and forgets their sessions. The conversation that acquires
// is told by its answer.
func oweTakenLeases(stateDir string, take ops.IdleTake, branch string) {
	own, _ := os.LookupEnv(servingFileEnv)
	for _, v := range take.Leases {
		var held []string
		for _, s := range readLeaseSessions(stateDir, v.Alias) {
			if s.AcquiredAt == v.AcquiredAt && s.Serving != "" && s.Serving != own && !slices.Contains(held, s.Serving) {
				held = append(held, s.Serving)
			}
		}
		ops.OweTakenLease(stateDir, v, branch, held)
	}
	forgetLeaseSessions(stateDir, take.Leases)
}

// takenLeaseWords tell this conversation, once, of each copy another acquire
// took from it (LA-TAKENTOLD); held are the leases an acquire answers.
func takenLeaseWords(stateDir string, held []ops.LeaseView) string {
	own, _ := os.LookupEnv(servingFileEnv)
	return strings.Join(ops.TellTakenLeases(stateDir, own, held), " ")
}

// forgetLeaseSessions removes, best-effort, the session records of each lease
// a release answered gone — released or lost — never of one it left held, nor
// of a lease acquired since under the same alias.
func forgetLeaseSessions(stateDir string, views []ops.LeaseView) {
	if stateDir == "" {
		return
	}
	for _, v := range views {
		if v.ReleaseOutcome() == "" {
			continue
		}
		dir := filepath.Join(stateDir, leaseSessionsDir, v.Alias)
		removeLeaseSessions(dir, func(acquiredAt string) bool { return acquiredAt == v.AcquiredAt })
		_ = os.Remove(dir) // kept while a record is left in it
	}
}

// leaseSessionsSharing is how many live sessions other than the acquirer's
// reused the lease. A conversation archive may end its own acquirer's copy,
// but not one another live conversation shares (DP-35).
func leaseSessionsSharing(stateDir string, lease ops.LeaseTargetInfo, alive func(pid int, start string) bool) int {
	sessions := readLeaseSessions(stateDir, lease.Alias)
	acquirer := 0
	for _, s := range sessions {
		if s.AcquiredAt == lease.AcquiredAt && !s.Reused {
			acquirer = s.PID
		}
	}
	n := 0
	for _, s := range sessions {
		if s.AcquiredAt == lease.AcquiredAt && s.Reused && s.PID != acquirer && alive(s.PID, s.Start) {
			n++
		}
	}
	return n
}
