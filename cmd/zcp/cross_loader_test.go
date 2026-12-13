package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/crossing"
	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/update"
)

type crossRig struct {
	deps            crossDeps
	log             bytes.Buffer
	handoffs, today int
	handoffErr      error
	cross           bool
	crossErr        error
}

func newCrossRig(present bool, verifyErr error) *crossRig {
	r := &crossRig{cross: true}
	a := crossing.Assets{}
	if present {
		a.Boot = []byte("boot")
	}
	r.deps = crossDeps{
		assets:   func() crossing.Assets { return a },
		verify:   func(crossing.Assets) error { return verifyErr },
		mayCross: func() (bool, error) { return r.cross, r.crossErr },
		handoff:  func() error { r.handoffs++; return r.handoffErr },
		today:    func() int { r.today++; return 0 },
		log:      &r.log,
	}
	return r
}

// witness: cmd/zcp/cross_loader.go | 	if !a.Present() { → 	if false {
func TestCrossOrToday_LcrossToday_QuietToday(t *testing.T) {
	r := newCrossRig(false, crossing.ErrNoAssets)
	crossOrToday("update run", r.deps)
	if r.today != 1 || r.handoffs != 0 || r.log.Len() != 0 {
		t.Fatalf("today %d handoffs %d log %q, want today's updater quietly", r.today, r.handoffs, r.log.String())
	}
}

// witness: cmd/zcp/cross_loader.go | 	if err := d.handoff(); err != nil { → 	if err := d.handoff(); err == nil {
func TestCrossOrToday_LcrossHandoff_NoTodayRun(t *testing.T) {
	r := newCrossRig(true, nil)
	if code := crossOrToday("update run", r.deps); code != 0 || r.handoffs != 1 || r.today != 0 {
		t.Fatalf("code %d handoffs %d today %d, want one hand-off and no run of today's updater", code, r.handoffs, r.today)
	}
}

// witness: cmd/zcp/cross_loader.go | 		fmt.Fprintf(d.log, "%s: the carried loader does not verify: %v; keeping today's updater\n", what, err) → 		return 0
func TestCrossOrToday_LcrossFallback_TodayRuns(t *testing.T) {
	r := newCrossRig(true, nil)
	r.handoffErr = errors.New("unit failed")
	crossOrToday("update run", r.deps)
	bad := newCrossRig(true, errors.New("signature refused"))
	crossOrToday("update run", bad.deps)
	if r.today != 1 || bad.today != 1 || bad.handoffs != 0 {
		t.Fatalf("failed hand-off: today %d; bad signature: today %d handoffs %d", r.today, bad.today, bad.handoffs)
	}
}

// witness: cmd/zcp/cross_loader.go | 	} else if !ok { → 	} else if !ok && ok {
func TestCrossOrToday_LcrossSwitch_OffOrUnknownKeepsToday(t *testing.T) {
	off := newCrossRig(true, nil)
	off.cross = false
	crossOrToday("update run", off.deps)
	unknown := newCrossRig(true, nil)
	unknown.crossErr = errors.New("HQ is not active")
	crossOrToday("update run", unknown.deps)
	if off.handoffs != 0 || off.today != 1 || off.log.Len() != 0 {
		t.Fatalf("switch off: handoffs %d today %d log %q, want today's updater quietly", off.handoffs, off.today, off.log.String())
	}
	if unknown.handoffs != 0 || unknown.today != 1 || unknown.log.Len() == 0 {
		t.Fatalf("no answer: handoffs %d today %d log %q, want today's updater and the reason", unknown.handoffs, unknown.today, unknown.log.String())
	}
}

func seedOldStores(t *testing.T) update.Store {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	store := update.StoreAt(t.TempDir())
	src := filepath.Join(t.TempDir(), "zcp")
	if err := os.WriteFile(src, []byte("zcp 9.427.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := store.Place("9.427.0", src); err != nil {
		t.Fatal(err)
	}
	if err := store.Link("9.427.0"); err != nil {
		t.Fatal(err)
	}
	return store
}

// witness: cmd/zcp/cross_loader.go | 		o.Requests = append(o.Requests, crossing.OldRequest{Component: c, To: r.To}) → 		_ = c
func TestOldUpdater_LcrossOld_CarriesWhatTodayKnows(t *testing.T) {
	store := seedOldStores(t)
	at := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	if err := store.WriteRecord(update.Record{Schema: 1, Phase: update.PhaseIdle, FailedMate: "0.17.0", At: at}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddRequest(update.WhatMate, "0.17.1", false); err != nil {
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
	o, err := oldUpdater(store, now)
	if err != nil {
		t.Fatal(err)
	}
	if o.ZCPVersion != "9.427.0" || o.ZCPPath != store.Binary("9.427.0") || len(o.ZCPSHA256) != 64 {
		t.Errorf("zcp %s %s %s", o.ZCPVersion, o.ZCPPath, o.ZCPSHA256)
	}
	if o.FailedMate != "0.17.0" || o.PinReason != "trying a build" || o.PinUntil.IsZero() {
		t.Errorf("failed %q pin %q until %v", o.FailedMate, o.PinReason, o.PinUntil)
	}
	if len(o.Requests) != 1 || o.Requests[0] != (crossing.OldRequest{Component: loader.ComponentMate, To: "0.17.1"}) {
		t.Errorf("requests %+v", o.Requests)
	}
}

// witness: cmd/zcp/cross_loader.go | 	if rec.Phase != "" && rec.Phase != update.PhaseIdle { → 	if false {
func TestOldUpdater_LcrossMidflight_Refused(t *testing.T) {
	store := seedOldStores(t)
	if err := store.WriteRecord(update.Record{Schema: 1, Phase: update.PhaseJudging, What: update.WhatZCP, To: "9.428.0"}); err != nil {
		t.Fatal(err)
	}
	if _, err := oldUpdater(store, time.Now()); err == nil {
		t.Fatal("a crossing mid-transaction was not refused")
	}
}
