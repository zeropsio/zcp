package tools

import (
	"cmp"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/leases"
	"github.com/zeropsio/zcp/internal/workflow"
)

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

// recordLeaseSessions lets release detect another live conversation sharing a lease.
func recordLeaseSessions(stateDir string, views []ops.LeaseView) {
	if stateDir == "" {
		return
	}
	pid := os.Getpid()
	now := time.Now().UTC().Format(time.RFC3339)
	serving, _ := os.LookupEnv(servingFileEnv)
	dir := state.At(stateDir)
	for _, v := range views {
		if v.Alias == "" || v.AcquiredAt == "" {
			continue
		}
		if ready, _ := leases.PrepareConversations(dir, v.Alias, v.AcquiredAt); !ready {
			continue
		}
		_ = leases.RecordConversation(dir, v.Alias, leases.Conversation{
			AcquiredAt: v.AcquiredAt, PID: pid, Start: workflow.CurrentProcessStartTime(),
			At: now, Reused: v.Reused, Serving: serving,
		})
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

// readLeaseSessions uses every readable record even if another cannot be read.
func readLeaseSessions(stateDir, alias string) []leases.Conversation {
	sessions, _ := leases.Conversations(state.At(cmp.Or(stateDir, ".")), alias)
	return sessions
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

// forgetLeaseSessions leaves the conversations of any lease that remains held.
func forgetLeaseSessions(stateDir string, views []ops.LeaseView) {
	if stateDir == "" {
		return
	}
	for _, v := range views {
		if v.ReleaseOutcome() == "" {
			continue
		}
		_ = leases.ForgetConversations(state.At(stateDir), v.Alias, v.AcquiredAt)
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
