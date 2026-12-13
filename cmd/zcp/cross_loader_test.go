package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/crossing"
	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/update"
)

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
