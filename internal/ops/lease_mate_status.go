package ops

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/state/leases"
	"github.com/zeropsio/zcp/internal/topology"
)

// publishMateLeases publishes after a record mutation, without changing the
// outcome of an already completed reservation or release if the file fails.
func publishMateLeases(stateDir, action string) {
	if !runtime.DetectFrom(mate.LiveLookup(mate.LiveEnvStorePath)).MateEnabled {
		return
	}
	if err := PublishMateLeases(stateDir, mate.StatusFilePath()); err != nil {
		fmt.Fprintf(os.Stderr, "[zcp] publish Mate leases after %s: %v\n", action, err)
	}
}

// PublishMateLeases replaces the record projection while holding the status
// lock. Reading inside that lock orders concurrent writers across aliases.
func PublishMateLeases(stateDir, statusPath string) error {
	return publishMateLeaseRecords(stateDir, statusPath, time.Time{})
}

// PublishMateRuns replaces the status file's runs value with what compose
// makes of the stored one. The runs lock spans read and compose, so a value
// read earlier never lands over one read later. read (nil for none) is the
// network part and runs before the status file's lock: a Zerops read may take
// its whole timeout, and every other writer of the file (a copy's state, its
// servers and address) would wait on it past statusLockWait and lose its
// write. compose runs under the status file's lock, reads local files only,
// and gets the copies of the same update.
func PublishMateRuns(ctx context.Context, stateDir, statusPath string, read func(ctx context.Context), compose func(ctx context.Context, copies *mate.CopyStatus, stored []mate.Run) []mate.Run) error {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return fmt.Errorf("publish the runs: create the state directory: %w", err)
	}
	release, err := lockKey(ctx, filepath.Join(stateDir, "mate-runs.lock"), "runs", nil)
	if err != nil {
		return fmt.Errorf("publish the runs: %w", err)
	}
	defer release()
	if read != nil {
		read(ctx)
	}
	moved := false
	if err := mate.UpdateRuns(statusPath, func(copies *mate.CopyStatus, stored []mate.Run) []mate.Run {
		runs := compose(ctx, copies, stored)
		moved = mainRunsMoved(stored, runs)
		return runs
	}); err != nil {
		return fmt.Errorf("publish the runs: %w", err)
	}
	if fn := runsMainMoved.Load(); moved && fn != nil {
		(*fn)()
	}
	return nil
}

// runsMainMoved is told after each publish of the runs value that changed a
// main's preview's state or commit, whichever writer published it.
var runsMainMoved atomic.Pointer[func()]

// OnRunsMainMoved names what is told when a publish of the runs value moves a
// main's preview (nil for nothing).
func OnRunsMainMoved(fn func()) {
	if fn == nil {
		runsMainMoved.Store(nil)
		return
	}
	runsMainMoved.Store(&fn)
}

// mainRunsMoved is whether a main's preview's state or commit differs
// between two runs values.
func mainRunsMoved(before, after []mate.Run) bool {
	type standing struct{ state, commit string }
	mains := func(runs []mate.Run) map[string]standing {
		out := map[string]standing{}
		for _, run := range runs {
			if run.Slot != mate.RunMain {
				continue
			}
			s := standing{state: run.State}
			if run.Commit != nil {
				s.commit = *run.Commit
			}
			out[run.Host] = s
		}
		return out
	}
	return !maps.Equal(mains(before), mains(after))
}

// PublishMateLeasesAtBoot discovers held records without first publishing
// their previous state as current. A report newer than boot remains newer.
func PublishMateLeasesAtBoot(stateDir, statusPath string, at time.Time) error {
	return publishMateLeaseRecords(stateDir, statusPath, at)
}

func publishMateLeaseRecords(stateDir, statusPath string, bootAt time.Time) error {
	if err := mate.UpdateStatusChecked(statusPath, func(s *mate.Status) error {
		records, err := readLeaseRecords(stateDir)
		if err != nil {
			return fmt.Errorf("read lease records: %w", err)
		}
		if s.Copies == nil {
			s.Copies = &mate.CopyStatus{}
		}
		previous := s.Copies.Leases
		leases := make([]mate.LeaseCopyStatus, 0, len(records))
		for _, rec := range records {
			fresh := mate.LeaseCopyStatus{Alias: rec.Alias(), Pool: rec.PoolHostname, ContainerHostname: rec.ContainerHostname,
				Branch: rec.Branch, Repo: topology.RepoIdentity(rec.Repo), AcquiredAt: rec.AcquiredAt, Caller: rec.Caller}
			v := fresh
			// The same acquisition keeps every observation of it (servers,
			// state, checkout); only the record's own fields are rewritten.
			for _, old := range previous {
				if old.Alias == fresh.Alias && old.AcquiredAt == fresh.AcquiredAt && old.Branch == fresh.Branch {
					v = old
					v.Pool, v.ContainerHostname, v.Repo, v.Caller = fresh.Pool, fresh.ContainerHostname, fresh.Repo, fresh.Caller
					break
				}
			}
			if !bootAt.IsZero() && bootAt.After(parseCopyTime(v.StateAt)) {
				v.State, _ = mate.NextCopyState(v.State, mate.CopyEvent{Kind: mate.CopyLinkLost})
				v.StateAt = bootAt.UTC().Format(time.RFC3339Nano)
			} else if v.State == "" {
				v.State, _ = mate.NextCopyState("", mate.CopyEvent{Kind: mate.CopyRecorded})
				v.StateAt = time.Now().UTC().Format(time.RFC3339Nano)
			}
			leases = append(leases, v)
		}
		s.Copies.Leases = leases
		return nil
	}); err != nil {
		return fmt.Errorf("publish lease records: %w", err)
	}
	return nil
}

// StoreMateLeaseServers keeps a supervisor read only while the record is the
// same lease. It holds the record lock in the same order as its writers.
func StoreMateLeaseServers(stateDir, statusPath string, target LeaseTargetInfo, servers []topology.DevServerState, readAt time.Time) error {
	held, err := holdLeaseRecord(stateDir, target.Alias)
	if err != nil {
		return fmt.Errorf("lock lease observation: %w", err)
	}
	defer held.Release()
	rec, ok, err := sayUnreadLease(held.Read())
	if err != nil {
		return fmt.Errorf("read lease observation: %w", err)
	}
	if !ok || rec.AcquiredAt != target.AcquiredAt || rec.Branch != target.Branch || rec.ContainerHostname != target.ContainerHostname {
		return nil
	}
	if err := mate.UpdateStatus(statusPath, func(s *mate.Status) {
		if s.Copies == nil {
			return
		}
		for i := range s.Copies.Leases {
			v := &s.Copies.Leases[i]
			if v.Alias == target.Alias && v.AcquiredAt == target.AcquiredAt && v.Branch == target.Branch {
				read := mateCopyServerRead{servers, readAt}
				read.store(&v.DevServers, &v.DevServersReadAt)
				return
			}
		}
	}); err != nil {
		return fmt.Errorf("store lease servers: %w", err)
	}
	return nil
}

func parseCopyTime(raw string) time.Time {
	at, _ := time.Parse(time.RFC3339Nano, raw)
	return at
}

// MateCopyTarget identifies an entry and, for a held wait, the state it saw.
type MateCopyTarget struct {
	Hostname, Pool, Branch, AcquiredAt string
	State                              mate.CopyState
	StateAt                            string
	DevServers                         *[]topology.DevServerState
}

type mateCopyServerRead struct {
	servers []topology.DevServerState
	at      time.Time
}

func (read *mateCopyServerRead) store(servers **[]topology.DevServerState, at *string) {
	if read != nil && read.at.After(parseCopyTime(*at)) {
		kept := topology.KeepUnreadURLs(*servers, read.servers)
		*servers, *at = &kept, read.at.UTC().Format(time.RFC3339Nano)
	}
}

// StoreMateCopyEvent orders the event under the status lock. A held wait may
// write only over the state from which it was armed; a late snapshot may not
// overwrite a newer event. Lease identity is checked under the record lock.
func StoreMateCopyEvent(stateDir, statusPath string, target MateCopyTarget, event mate.CopyEvent, at time.Time, expected string) error {
	return storeMateCopyEvent(stateDir, statusPath, target, event, at, expected, nil)
}

func storeMateCopyEvent(stateDir, statusPath string, target MateCopyTarget, event mate.CopyEvent, at time.Time, expected string, read *mateCopyServerRead) error {
	if target.Pool != "" {
		held, err := holdLeaseRecord(stateDir, target.Hostname)
		if err != nil {
			return fmt.Errorf("lock copy event: %w", err)
		}
		defer held.Release()
		rec, ok, err := sayUnreadLease(held.Read())
		if err != nil {
			return fmt.Errorf("read copy event lease: %w", err)
		}
		if !ok || rec.AcquiredAt != target.AcquiredAt || rec.Branch != target.Branch {
			return nil
		}
	}
	if err := mate.UpdateStatus(statusPath, func(s *mate.Status) {
		if s.Copies == nil {
			return
		}
		apply := func(state *mate.CopyState, stateAt *string, servers **[]topology.DevServerState, serversAt *string) {
			if expected != "" && *stateAt != expected {
				return
			}
			if !at.After(parseCopyTime(*stateAt)) {
				return
			}
			next, ok := mate.NextCopyState(*state, event)
			if !ok {
				fmt.Fprintf(os.Stderr, "[zcp] copy %s refused event %s in %s\n", target.Hostname, event.Kind, *state)
				return
			}
			*state, *stateAt = next, at.UTC().Format(time.RFC3339Nano)
			read.store(servers, serversAt)
		}
		if target.Pool != "" {
			for i := range s.Copies.Leases {
				v := &s.Copies.Leases[i]
				if v.Alias == target.Hostname && v.AcquiredAt == target.AcquiredAt && v.Branch == target.Branch {
					apply(&v.State, &v.StateAt, &v.DevServers, &v.DevServersReadAt)
					return
				}
			}
		} else {
			for i := range s.Copies.DevServices {
				v := &s.Copies.DevServices[i]
				if v.Hostname == target.Hostname {
					apply(&v.State, &v.StateAt, &v.DevServers, &v.DevServersReadAt)
					return
				}
			}
		}
	}); err != nil {
		return fmt.Errorf("store copy event: %w", err)
	}
	return nil
}

// MarkMateCopiesUnknown is the observer's boot event for every held copy.
func MarkMateCopiesUnknown(statusPath string, at time.Time) error {
	if err := mate.UpdateStatus(statusPath, func(s *mate.Status) {
		if s.Copies == nil {
			return
		}
		apply := func(state *mate.CopyState, when *string) {
			if !at.After(parseCopyTime(*when)) {
				return
			}
			next, ok := mate.NextCopyState(*state, mate.CopyEvent{Kind: mate.CopyLinkLost})
			if ok {
				*state, *when = next, at.UTC().Format(time.RFC3339Nano)
			}
		}
		for i := range s.Copies.Leases {
			v := &s.Copies.Leases[i]
			apply(&v.State, &v.StateAt)
		}
		for i := range s.Copies.DevServices {
			v := &s.Copies.DevServices[i]
			apply(&v.State, &v.StateAt)
		}
	}); err != nil {
		return fmt.Errorf("mark copy links lost: %w", err)
	}
	return nil
}

func publishMateLeaseEvent(d LeaseDeps, rec leases.Record, event mate.CopyEvent) {
	if !runtime.DetectFrom(mate.LiveLookup(mate.LiveEnvStorePath)).MateEnabled {
		return
	}
	target := MateCopyTarget{Hostname: rec.Alias(), Pool: rec.PoolHostname, Branch: rec.Branch, AcquiredAt: rec.AcquiredAt}
	if err := StoreMateCopyEvent(d.StateDir, mate.StatusFilePath(), target, event, d.now().UTC(), ""); err != nil {
		fmt.Fprintf(os.Stderr, "[zcp] publish lease copy event: %v\n", err)
	}
}

// publishMateLeaseWake marks a lost link while a stopped container wakes.
// An already-running container loses no link unless its projection was parked.
func publishMateLeaseWake(d LeaseDeps, rec leases.Record, restarted bool) {
	if restarted {
		publishMateLeaseEvent(d, rec, mate.CopyEvent{Kind: mate.CopyLinkLost})
		return
	}
	if !runtime.DetectFrom(mate.LiveLookup(mate.LiveEnvStorePath)).MateEnabled {
		return
	}
	status, err := mate.ReadStatus(mate.StatusFilePath())
	if err != nil || status.Copies == nil {
		return
	}
	for _, copy := range status.Copies.Leases {
		if copy.Alias == rec.Alias() && copy.AcquiredAt == rec.AcquiredAt && copy.Branch == rec.Branch && copy.State == mate.CopyParked {
			target := MateCopyTarget{Hostname: rec.Alias(), Pool: rec.PoolHostname, Branch: rec.Branch, AcquiredAt: rec.AcquiredAt}
			if err := StoreMateCopyEvent(d.StateDir, mate.StatusFilePath(), target, mate.CopyEvent{Kind: mate.CopyLinkLost}, d.now().UTC(), copy.StateAt); err != nil {
				fmt.Fprintf(os.Stderr, "[zcp] publish lease wake: %v\n", err)
			}
			return
		}
	}
}
