package ops

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/runtime"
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

// PublishMatePreview replaces the status file's Preview set with what observe
// reads. The lock spans the read, so a set read earlier never lands over one
// read later. Where observe cannot name the stages, no stored id is kept.
func PublishMatePreview(ctx context.Context, stateDir, statusPath string, observe func(context.Context) ([]mate.PreviewStage, error)) error {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return fmt.Errorf("publish the Preview set: create the state directory: %w", err)
	}
	release, err := lockKey(ctx, filepath.Join(stateDir, "mate-preview.lock"), "Preview set", nil)
	if err != nil {
		return fmt.Errorf("publish the Preview set: %w", err)
	}
	defer release()
	set, readErr := observe(ctx)
	if err := mate.UpdatePreview(statusPath, func(stored []mate.PreviewStage) []mate.PreviewStage {
		if readErr == nil {
			return set
		}
		var unread []mate.PreviewStage
		for _, stage := range stored {
			unread = append(unread, mate.PreviewStage{Repo: stage.Repo, Part: stage.Part})
		}
		return unread
	}); err != nil {
		return fmt.Errorf("publish the Preview set: %w", err)
	}
	if readErr != nil {
		return fmt.Errorf("name the Preview stages: %w", readErr)
	}
	return nil
}

// PublishMateLeasesAtBoot discovers held records without first publishing
// their previous state as current. A report newer than boot remains newer.
func PublishMateLeasesAtBoot(stateDir, statusPath string, at time.Time) error {
	return publishMateLeaseRecords(stateDir, statusPath, at)
}

func publishMateVersionRuns(stateDir, statusPath string) error {
	if statusPath == "" {
		return nil
	}
	if err := mate.UpdateStatusChecked(statusPath, func(s *mate.Status) error {
		return projectMateVersionRuns(stateDir, s)
	}); err != nil {
		return fmt.Errorf("publish run status: %w", err)
	}
	return nil
}

func projectMateVersionRuns(stateDir string, s *mate.Status) error {
	records, err := readVersionRuns(stateDir)
	if err != nil {
		return fmt.Errorf("read the run ledger: %w", err)
	}
	runs := []topology.VersionRun{}
	active := map[string]bool{}
	for _, record := range records {
		if versionRunActive(record.Run) {
			active[record.Run.Person] = true
		}
	}
	seen := map[string]bool{}
	for _, record := range records {
		run := record.Run
		if versionRunActive(run) || (run.State == topology.VersionRunFailed && !active[run.Person] && !seen[run.Person]) {
			runs = append(runs, run)
		}
		seen[run.Person] = true
	}
	s.Runs = &runs
	return nil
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
			v := mate.LeaseCopyStatus{Alias: rec.alias(), Pool: rec.PoolHostname, ContainerHostname: rec.ContainerHostname,
				Branch: rec.Branch, Repo: topology.RepoIdentity(rec.Repo), AcquiredAt: rec.AcquiredAt}
			for _, old := range previous {
				if old.Alias == v.Alias && old.AcquiredAt == v.AcquiredAt && old.Branch == v.Branch {
					v.DevServers, v.DevServersReadAt = old.DevServers, old.DevServersReadAt
					v.State, v.StateAt = old.State, old.StateAt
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
		if !bootAt.IsZero() {
			return projectMateVersionRuns(stateDir, s)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("publish lease records: %w", err)
	}
	return nil
}

// StoreMateLeaseServers keeps a supervisor read only while the record is the
// same lease. It holds the record lock in the same order as its writers.
func StoreMateLeaseServers(stateDir, statusPath string, target LeaseTargetInfo, servers []topology.DevServerState, readAt time.Time) error {
	unlock, err := lockLeaseRecord(stateDir, target.Alias)
	if err != nil {
		return fmt.Errorf("lock lease observation: %w", err)
	}
	defer unlock()
	rec, ok, err := readLeaseRecord(stateDir, target.Alias)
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
		*servers, *at = &read.servers, read.at.UTC().Format(time.RFC3339Nano)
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
		unlock, err := lockLeaseRecord(stateDir, target.Hostname)
		if err != nil {
			return fmt.Errorf("lock copy event: %w", err)
		}
		defer unlock()
		rec, ok, err := readLeaseRecord(stateDir, target.Hostname)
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

func publishMateLeaseEvent(d LeaseDeps, rec leaseRecord, event mate.CopyEvent) {
	if !runtime.DetectFrom(mate.LiveLookup(mate.LiveEnvStorePath)).MateEnabled {
		return
	}
	target := MateCopyTarget{Hostname: rec.alias(), Pool: rec.PoolHostname, Branch: rec.Branch, AcquiredAt: rec.AcquiredAt}
	if err := StoreMateCopyEvent(d.StateDir, mate.StatusFilePath(), target, event, d.now().UTC(), ""); err != nil {
		fmt.Fprintf(os.Stderr, "[zcp] publish lease copy event: %v\n", err)
	}
}

// publishMateLeaseWake marks a lost link while a stopped container wakes.
// An already-running container loses no link unless its projection was parked.
func publishMateLeaseWake(d LeaseDeps, rec leaseRecord, restarted bool) {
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
		if copy.Alias == rec.alias() && copy.AcquiredAt == rec.AcquiredAt && copy.Branch == rec.Branch && copy.State == mate.CopyParked {
			target := MateCopyTarget{Hostname: rec.alias(), Pool: rec.PoolHostname, Branch: rec.Branch, AcquiredAt: rec.AcquiredAt}
			if err := StoreMateCopyEvent(d.StateDir, mate.StatusFilePath(), target, mate.CopyEvent{Kind: mate.CopyLinkLost}, d.now().UTC(), copy.StateAt); err != nil {
				fmt.Fprintf(os.Stderr, "[zcp] publish lease wake: %v\n", err)
			}
			return
		}
	}
}
