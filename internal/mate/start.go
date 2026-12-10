package mate

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/zeropsio/zcp/internal/update"
)

// BootWindow is how long a Mate's boot may go without a receipt of progress
// before it counts as not coming up. Every receipt starts the window again, so
// a boot that keeps advancing is never judged by elapsed time.
const BootWindow = 2 * time.Minute

// StartStageTimeout bounds a start's release-list read, download, npm
// install and smoke test together when current exists: how long staging a
// newer version may delay starting the Mate. One that does not finish in it is
// left to the keep job, which has InstallTimeout, and the start runs current. Measured on
// a Mate container (2 vCPU, 0.16.179, 2026-11-12): tarball 0.2 s, npm install
// 5.9 s with npm's cache and 8.2 s without; a minute is seven times that.
const StartStageTimeout = time.Minute

// Start is one run of the start job, `zcp service start mate` (docs/spec-mate.md
// §2.1a): the version it launches and its hold on the install lock until it
// decided whether that version came up. The start job is the only installer
// and the only writer of current, last-good and the failed version.
type Start struct {
	version   string
	birth     bool
	candidate bool
	unlock    func()
}

// BeginStart readies the start job's launch. Under the install lock, taken
// without waiting, it makes current name the version to run: one bounded
// read of the release list from its source and a download of that version, and on
// any error it keeps current as it is. A lock held by a keep run means the
// keep job is asking or downloading: current launches as it is, the verdict
// is still this start's. It fails only when nothing is installed or what is
// installed is below MinimumMateVersion.
func BeginStart(logf func(format string, args ...any)) (*Start, error) {
	unlock, err := LockInstall(0)
	if err != nil {
		logf("%v; starting current as it is", err)
		unlock = func() {}
	}
	s := &Start{unlock: unlock}
	v := ReadVersions()
	switch {
	case err != nil:
	case v.LastGood == "":
		s.birth = true
		switchToVersionToRun(logf)
	case IsDevVersion(v.Current) && v.DevPin != nil:
	default:
		s.candidate = pointAtRecorded(v, logf)
	}
	v = ReadVersions()
	if v.Current == "" {
		unlock()
		return nil, errors.New("no Mate is installed, and none could be")
	}
	if BelowFloor(v.Current) {
		unlock()
		return nil, &BelowFloorError{Installed: v.Current, Minimum: MinimumMateVersion}
	}
	// Every boot receipt afterwards is this launch's server's.
	_ = os.Remove(BootFilePath())
	s.version = v.Current
	return s, nil
}

// pointAtRecorded points current at the version the updater's record chooses (INV-M): the Mate
// candidate it judges in this boot, otherwise last-good. Current is only its projection, read by the
// launch's binary path; the record and last-good alone decide. It says the launch is a candidate.
func pointAtRecorded(v Versions, logf func(format string, args ...any)) bool {
	run, candidate := v.LastGood, false
	rec, err := update.MateStore().ReadRecord()
	if err != nil {
		logf("update record: %v; starting last-good %s", err, v.LastGood)
	} else if to := update.ExecTarget(rec, update.WhatMate, update.BootID(), v.LastGood); to != "" {
		run, candidate = to, true
	}
	if run != v.Current {
		if err := activate(VersionDir(run)); err != nil {
			logf("switch to %s: %v; starting current %q", run, err, v.Current)
			return false
		}
		logf("switched current %q -> %s", v.Current, run)
	}
	return candidate
}

// switchToVersionToRun points current at the version to run, downloading it
// when keep has not; a failure leaves current as it was. The release list's
// read, the download and the smoke test share one deadline:
// StartStageTimeout when current exists, so staging delays a start only that
// long and what does not finish is left to the keep job; InstallTimeout for a
// first install.
func switchToVersionToRun(logf func(format string, args ...any)) {
	bound := StartStageTimeout
	if ReadVersions().Current == "" {
		bound = InstallTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	release, err := DesiredRelease(ctx, http.DefaultClient)
	if err != nil {
		logf("release list: %v", err)
	}
	v := ReadVersions()
	run := VersionToRun(v, release.Version)
	if run == "" || run == v.Current {
		return
	}
	if run != release.Version {
		release = Manifest{Version: run}
	}
	// With nothing installed there is no current to start instead, so a broken
	// download left by an interrupted first install is replaced, not kept.
	replacing := KeepFailing
	if v.Current == "" {
		replacing = ReplaceFailing
	}
	if err := StageRelease(ctx, release, replacing); err != nil {
		logf("install %s: %v; starting current %q", run, err, v.Current)
		return
	}
	if err := activate(VersionDir(run)); err != nil {
		logf("switch to %s: %v; starting current %q", run, err, v.Current)
		return
	}
	logf("switched current %q -> %s", v.Current, run)
}

// Version is the version this start launches.
func (s *Start) Version() string { return s.version }

// Candidate says this start launches a Mate candidate the updater judges.
func (s *Start) Candidate() bool { return s.candidate }

// Judge follows the launched server, child, until it is up or its boot ends,
// then records the verdict and lets go of the install lock. Up: last-good
// names the version. Not up: the server is ended; a version newer than
// last-good is remembered as failed and current returns to last-good, unless
// last-good is below MinimumMateVersion, which this zcp would not start;
// every release from 0.16.178 refuses to start on state a newer version wrote,
// so going back to one at or above the floor is safe. Last-good itself, a dev build, or a
// first install writes and switches nothing. The returned error says it did
// not come up, and the caller's process ends with it, so systemd starts the
// unit again. A stop the launcher was asked for is no verdict. exited
// delivers, once the child exited, whether a stop was asked.
func (s *Start) Judge(child *os.Process, exited <-chan bool) error {
	defer s.unlock()
	var ended, stopped bool
	observe := func(block bool) {
		if ended {
			return
		}
		if block {
			relayed, ok := <-exited
			ended, stopped = true, ok && relayed
			return
		}
		select {
		case relayed, ok := <-exited:
			ended, stopped = true, ok && relayed
		default:
		}
	}
	err := waitUp(s.version, child.Pid, BootWindow, func() bool {
		observe(false)
		return ended
	})
	if err == nil {
		return s.up()
	}
	if !ended {
		_ = child.Kill()
		observe(true)
	}
	if stopped {
		return nil
	}
	return s.down(err)
}

// up records a birth's version as last-good; after birth the updater alone moves last-good (its
// commit), so a later start writes nothing.
func (s *Start) up() error {
	if !s.birth || !canBeLastGood(s.version) {
		return nil
	}
	if err := replaceLink(LastGoodLink(), VersionDir(s.version)); err != nil {
		return fmt.Errorf("%s is up, last-good unchanged: %w", s.version, err)
	}
	pruneOldVersions(s.version)
	return nil
}

// down switches nothing: a birth retries its install on the next start, and a candidate that does not
// come up is the updater's to roll back (its judge reads the unit's restarts and deadline).
func (s *Start) down(cause error) error {
	return fmt.Errorf("%s did not come up: %w", s.version, cause)
}

// waitUp waits until the server process server answers on the local port with
// version. It fails once ended reports the process gone, once another version
// answers, once the server's boot file reports a failed boot, or once window
// passes without a receipt of progress (a boot-file progress that grew).
func waitUp(version string, server int, window time.Duration, ended func() bool) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	horizon := time.Now().Add(window)
	var progress int64
	for {
		if ended() {
			return errors.New("the server's process exited")
		}
		probeDeadline := time.Now().Add(time.Second)
		if horizon.Before(probeDeadline) {
			probeDeadline = horizon
		}
		ctx, cancel := context.WithDeadline(context.Background(), probeDeadline)
		var r UpdateReadiness
		answer := UpdateRequest(ctx, "readiness", nil, &r)
		cancel()
		if answer == nil && speaksUpdater(r.Protocol) {
			if r.Version == version {
				return nil
			}
			return fmt.Errorf("the server on the port runs %q", r.Version)
		}
		if f, ok := readBootFile(); ok && f.PID == server {
			if f.Error != "" {
				return fmt.Errorf("its boot reported: %s", f.Error)
			}
			if f.Progress > progress {
				progress = f.Progress
				horizon = time.Now().Add(window)
			}
		}
		if !time.Now().Before(horizon) {
			if answer != nil {
				return fmt.Errorf("no boot progress for %s: %w", window, answer)
			}
			return fmt.Errorf("no boot progress for %s", window)
		}
		<-ticker.C
	}
}

// ServerThere is the keep job's observation of the running server: there when
// it answers on the local port, with the version it runs, or when its boot
// file advances within window, with version "" (a booting server). Not there
// otherwise.
func ServerThere(window time.Duration) (version string, there bool) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	horizon := time.Now().Add(window)
	first, seen := readBootFile()
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		var r UpdateReadiness
		err := UpdateRequest(ctx, "readiness", nil, &r)
		cancel()
		if err == nil && speaksUpdater(r.Protocol) {
			return r.Version, true
		}
		if f, ok := readBootFile(); ok && (!seen || f.PID != first.PID || f.Progress > first.Progress) {
			return "", true
		}
		if !time.Now().Before(horizon) {
			return "", false
		}
		<-ticker.C
	}
}
