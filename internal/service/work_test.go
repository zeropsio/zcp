package service

import (
	"context"
	"errors"
	"slices"
	"testing"
)

type workTrace struct{ events []string }

func (w *workTrace) deps() workDeps {
	return workDeps{
		notify: func(s string) error { w.events = append(w.events, "notify "+s); return nil },
		lock: func() (func(), error) {
			w.events = append(w.events, "lock")
			return func() { w.events = append(w.events, "unlock") }, nil
		},
		setup: func() { w.events = append(w.events, "setup") },
		log:   func(string) {},
	}
}

func stopped() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// witness: internal/service/work.go | 	d.setup() → 	_ = d.setup
func TestWork_WorkReady_AfterConstruction(t *testing.T) {
	var w workTrace
	if err := work(stopped(), w.deps()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"lock", "setup", "notify READY=1", "unlock"}; !slices.Equal(w.events, want) {
		t.Fatalf("events %v, want %v", w.events, want)
	}
}

// witness: internal/service/work.go | 	release, err := d.lock() → 	release, err := d.lock(); err = nil
func TestWork_WorkLock_HeldLockNoReady(t *testing.T) {
	var w workTrace
	d := w.deps()
	d.lock = func() (func(), error) { return func() {}, errors.New("held by another") }
	if err := work(stopped(), d); err == nil || len(w.events) != 0 {
		t.Fatalf("a held lock: err %v events %v, want an error, no side work and no READY", err, w.events)
	}
}
