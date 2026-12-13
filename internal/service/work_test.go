package service

import (
	"context"
	"errors"
	"slices"
	"testing"
)

type workTrace struct{ events []string }

func (w *workTrace) deps(hold, released bool) workDeps {
	return workDeps{
		hold:     hold,
		notify:   func(s string) error { w.events = append(w.events, "notify "+s); return nil },
		released: func() bool { return released },
		waitRelease: func(ctx context.Context) error {
			w.events = append(w.events, "wait")
			<-ctx.Done()
			return ctx.Err()
		},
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

// witness: internal/service/work.go | if d.hold && !d.released() { → if false {
func TestWork_WorkHold_NothingBeforeRelease(t *testing.T) {
	var w workTrace
	if err := work(stopped(), w.deps(true, false)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"notify READY=1", "wait"}; !slices.Equal(w.events, want) {
		t.Fatalf("events %v, want %v", w.events, want)
	}
}

// witness: internal/service/work.go | if err := d.notify("READY=1"); err != nil { → if err := error(nil); err != nil {
func TestWork_WorkReady_BeforeTheWait(t *testing.T) {
	var w workTrace
	_ = work(stopped(), w.deps(true, false))
	if len(w.events) == 0 || w.events[0] != "notify READY=1" {
		t.Fatalf("events %v, want READY=1 first", w.events)
	}
}

// witness: internal/service/work.go | 	d.setup() → 	_ = d.setup
func TestWork_WorkReleased_RunsSideWork(t *testing.T) {
	for _, c := range []struct{ hold, released bool }{{true, true}, {false, false}} {
		var w workTrace
		if err := work(stopped(), w.deps(c.hold, c.released)); err != nil {
			t.Fatal(err)
		}
		if want := []string{"notify READY=1", "lock", "setup", "unlock"}; !slices.Equal(w.events, want) {
			t.Errorf("hold=%v released=%v: events %v, want %v", c.hold, c.released, w.events, want)
		}
	}
	var w workTrace
	d := w.deps(false, false)
	d.lock = func() (func(), error) { return nil, errors.New("held by another") }
	if err := work(stopped(), d); err == nil || slices.Contains(w.events, "setup") {
		t.Fatalf("a held lock: err %v events %v, want an error and no side work", err, w.events)
	}
}
