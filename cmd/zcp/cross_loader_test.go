package main

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/crossing"
	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/testexec"
	"github.com/zeropsio/zcp/internal/update"
)

func seedOldStores(t *testing.T) update.Store {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	store := update.StoreAt(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(store.Binary("9.427.0")), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := testexec.WriteFile(store.Binary("9.427.0"), []byte("zcp 9.427.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("versions", "9.427.0"), store.LastGoodLink()); err != nil {
		t.Fatal(err)
	}
	seedMate(t, "0.16.700", `{"version":"0.16.700","mate":{"contract":1}}`)
	return store
}

// seedRecord writes update.json as an older zcp's updater left it.
func seedRecord(store update.Store, rec update.Record) error {
	body, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return seedFile(store.RecordPath(), body)
}

// seedRequest leaves one request file in the old store's requests/.
func seedRequest(store update.Store, body string) error {
	return seedFile(filepath.Join(store.Dir, "requests", "1-1.json"), []byte(body))
}

func seedFile(path string, body []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, body, 0o600)
}

// seedMate installs a Mate version in today's Mate store as its last-good, with its package.json.
func seedMate(t *testing.T, v, pkg string) {
	t.Helper()
	dir := filepath.Join(mate.VersionDir(v), "node_modules", mate.PackageName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkg), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(mate.LastGoodLink())
	if err := os.Symlink(mate.VersionDir(v), mate.LastGoodLink()); err != nil {
		t.Fatal(err)
	}
}

// witness: cmd/zcp/cross_loader.go | 		o.PinReason, o.PinUntil = pin.Reason, pin.Until → 		_ = pin
func TestOldUpdater_LcrossOld_CarriesWhatTodayKnows(t *testing.T) {
	store := seedOldStores(t)
	at := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	if err := seedRecord(store, update.Record{Schema: 1, Phase: update.PhaseIdle, FailedMate: "0.17.0", At: at}); err != nil {
		t.Fatal(err)
	}
	now := at.Add(time.Minute)
	pin, err := mate.NewDevPin(now, time.Hour, "trying a build")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(mate.Prefix(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := mate.WriteDevPin(pin); err != nil {
		t.Fatal(err)
	}
	o, err := oldUpdater(store, now, store.Binary("9.427.0"))
	if err != nil {
		t.Fatal(err)
	}
	if o.ZCPVersion != "9.427.0" || o.ZCPPath != store.Binary("9.427.0") || len(o.ZCPSHA256) != 64 {
		t.Errorf("zcp %s %s %s", o.ZCPVersion, o.ZCPPath, o.ZCPSHA256)
	}
	if o.FailedMate != "0.17.0" || o.PinReason != "trying a build" || o.PinUntil.IsZero() {
		t.Errorf("failed %q pin %q until %v", o.FailedMate, o.PinReason, o.PinUntil)
	}
}

// seedTodayAtWork is a container where today's updater committed no zcp of its own yet (no zcp
// last-good), so today's updater may still run there.
func seedTodayAtWork(t *testing.T) update.Store {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	seedMate(t, "0.16.700", `{"version":"0.16.700","mate":{"contract":1}}`)
	return update.StoreAt(t.TempDir())
}

// witness: cmd/zcp/cross_loader.go | 	if rec.Attended || rec.Force || rec.Want != "" || rec.WantMate != "" { → 	if false {
func TestOldUpdater_LcrossRound_AttendedRoundRefused(t *testing.T) {
	store := seedTodayAtWork(t)
	if err := seedRecord(store, update.Record{Schema: 1, Phase: update.PhaseIdle, Attended: true, Postponed: "a turn runs", PostponedFor: "mate 0.17.1"}); err != nil {
		t.Fatal(err)
	}
	_, err := oldUpdater(store, time.Now(), filepath.Join(t.TempDir(), "zcp"))
	if err == nil || !strings.HasPrefix(err.Error(), "busy: ") {
		t.Fatalf("err %v, want a busy refusal while a person's postponed Update is open", err)
	}
}

// witness: cmd/zcp/cross_loader.go | 	if _, reqs := store.Requests(); len(reqs) > 0 { → 	if _, reqs := store.Requests(); len(reqs) > 99 {
func TestOldUpdater_LcrossRequest_RequestRefused(t *testing.T) {
	store := seedTodayAtWork(t)
	if err := seedRecord(store, update.Record{Schema: 1, Phase: update.PhaseIdle}); err != nil {
		t.Fatal(err)
	}
	if err := seedRequest(store, `{"schema":1,"force":true}`); err != nil {
		t.Fatal(err)
	}
	_, err := oldUpdater(store, time.Now(), filepath.Join(t.TempDir(), "zcp"))
	if err == nil || !strings.HasPrefix(err.Error(), "busy: ") {
		t.Fatalf("err %v, want a busy refusal while a plain Update request waits", err)
	}
}

// witness: cmd/zcp/cross_loader.go | 	if rec.Phase != "" && rec.Phase != update.PhaseIdle { → 	if false {
func TestOldUpdater_LcrossMidflight_Refused(t *testing.T) {
	store := seedTodayAtWork(t)
	if err := seedRecord(store, update.Record{Schema: 1, Phase: update.PhaseJudging, What: update.WhatZCP, To: "9.428.0"}); err != nil {
		t.Fatal(err)
	}
	if _, err := oldUpdater(store, time.Now(), filepath.Join(t.TempDir(), "zcp")); err == nil {
		t.Fatal("a crossing mid-transaction was not refused")
	}
}

// Once this zcp is last-good no updater is left: a commit cut short after its link (the container
// restarted while it judged), a round never closed and a request never taken carry on into the import
// instead of refusing every crossing forever (review 12-14).
// witness: cmd/zcp/cross_loader.go | 	} else if err := todayAtWork(store, rec); err != nil { → 	}; if err := todayAtWork(store, rec); err != nil {
func TestOldUpdater_LcrossLinked_SelfCarriesOn(t *testing.T) {
	store := seedOldStores(t)
	if err := seedRecord(store, update.Record{Schema: 1, Phase: update.PhaseJudging, What: update.WhatZCP, To: "9.427.0", Attended: true}); err != nil {
		t.Fatal(err)
	}
	if err := seedRequest(store, `{"schema":1,"force":true}`); err != nil {
		t.Fatal(err)
	}
	o, err := oldUpdater(store, time.Now(), store.Binary("9.427.0"))
	if err != nil || o.ZCPVersion != "9.427.0" || o.MateVersion != "0.16.700" {
		t.Fatalf("o %+v err %v, want the committed state carried on", o, err)
	}
}

// witness: cmd/zcp/cross_loader.go | 	if c < 1 { → 	if c < 0 {
func TestOldUpdater_LcrossContract_MateWithoutOneRefused(t *testing.T) {
	store := seedOldStores(t)
	seedMate(t, "0.16.600", `{"version":"0.16.600"}`)
	if _, err := oldUpdater(store, time.Now(), store.Binary("9.427.0")); err == nil || !strings.Contains(err.Error(), "mate.contract") {
		t.Fatalf("err %v, want a refusal naming mate.contract", err)
	}
}

// witness: cmd/zcp/cross_loader.go | 		if sum != selfSum { → 		if sum != selfSum && false {
func TestOldUpdater_LcrossSelf_OtherLastGoodRefused(t *testing.T) {
	store := seedOldStores(t)
	other := filepath.Join(t.TempDir(), "zcp")
	if err := testexec.WriteFile(other, []byte("zcp 9.430.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := oldUpdater(store, time.Now(), other); err == nil || !strings.Contains(err.Error(), "not this zcp") {
		t.Fatalf("err %v, want a refusal: last-good is not the crossing zcp", err)
	}
}

// A readiness read that fails but not for want of a server (its 2 s bound passed on a loaded Mate) is
// busy: a Mate that may be at work is never drained (review 12-14).
// witness: cmd/zcp/cross_loader.go | 	if err != nil && !errors.Is(err, mate.ErrNotAnswering) { → 	if false {
func TestDrainToday_LcrossNoAnswer_NoReadinessAnswerNotDrained(t *testing.T) {
	t.Parallel()
	drained := false
	err := drainTodayWith(context.Background(), todayDrain{
		readiness: func(context.Context) (mate.UpdateReadiness, error) {
			return mate.UpdateReadiness{}, context.DeadlineExceeded
		},
		drain: func(context.Context) (mate.UpdateReadiness, error) {
			drained = true
			return mate.UpdateReadiness{Drained: true}, nil
		},
		reopen: func(context.Context) error { return nil },
	})
	if err == nil || !strings.HasPrefix(err.Error(), "busy: ") || drained {
		t.Fatalf("err = %v, drained = %v; want busy and no drain", err, drained)
	}
}

// A Mate at work is busy at once: no drain asked, so no admission closed and nothing held (lead 12-14,
// R-b; env-3 a running turn).
// witness: cmd/zcp/cross_loader.go | 	if err == nil && !r.Ready { → 	if err == nil && false {
func TestDrainToday_LcrossBusy_WorkingMateNotDrained(t *testing.T) {
	t.Parallel()
	drained := false
	err := drainTodayWith(context.Background(), todayDrain{
		readiness: func(context.Context) (mate.UpdateReadiness, error) {
			return mate.UpdateReadiness{Protocol: 1, Blockers: []string{"turn running"}}, nil
		},
		drain: func(context.Context) (mate.UpdateReadiness, error) {
			drained = true
			return mate.UpdateReadiness{Drained: true}, nil
		},
		reopen: func(context.Context) error { return nil },
	})
	if err == nil || !strings.HasPrefix(err.Error(), "busy: turn running") {
		t.Fatalf("err = %v; want busy naming the turn", err)
	}
	if drained {
		t.Fatal("a working Mate was drained")
	}
}

// An idle Mate is drained, and a drain that proves quiet crosses.
// witness: cmd/zcp/cross_loader.go | 	if err == nil || errors.Is(err, mate.ErrNotAnswering) { → 	if errors.Is(err, mate.ErrNotAnswering) {
func TestDrainToday_LcrossQuiet_IdleMateDrained(t *testing.T) {
	t.Parallel()
	drained := false
	err := drainTodayWith(context.Background(), todayDrain{
		readiness: func(context.Context) (mate.UpdateReadiness, error) {
			return mate.UpdateReadiness{Protocol: 1, Ready: true}, nil
		},
		drain: func(context.Context) (mate.UpdateReadiness, error) {
			drained = true
			return mate.UpdateReadiness{Drained: true}, nil
		},
		reopen: func(context.Context) error { return nil },
	})
	if err != nil || !drained {
		t.Fatalf("err = %v, drained = %v; want nil, true", err, drained)
	}
}

// witness: internal/crossing/crossing.go | 	in.Requests = append(in.Requests, o.Requests...) → 	in.Requests = in.Requests[:0]
func TestOldUpdater_LcrossPending_PendingRequestsReachTheImport(t *testing.T) {
	store := seedOldStores(t)
	if err := seedRecord(store, update.Record{Schema: 1, Phase: update.PhaseIdle, WantMate: "0.17.2"}); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"1-1.json": `{"schema":1,"what":"mate","to":"0.17.3"}`,
		"1-2.json": `{"schema":1,"to":"v9.431.0"}`,
		"1-3.json": `{"schema":1,"force":true}`,
	} {
		if err := seedFile(filepath.Join(store.Dir, "requests", name), []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	o, err := oldUpdater(store, time.Now(), store.Binary("9.427.0"))
	if err != nil {
		t.Fatal(err)
	}
	got := crossing.BuildImport(o).Requests
	want := []map[string]string{
		{"mate": "0.17.2"},
		{"mate": "0.17.3"},
		{"zcp": "9.431.0"},
		{"mate": "", "zcp": ""},
	}
	if len(got) != len(want) {
		t.Fatalf("import requests %+v, want %d of them", got, len(want))
	}
	for i, r := range got {
		if r.Kind != loader.KindUpdate || r.ID == "" || !maps.Equal(r.Targets, want[i]) {
			t.Errorf("request %d = %+v, want an update with an id and targets %v", i, r, want[i])
		}
	}
}
