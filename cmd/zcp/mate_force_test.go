package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/mate"
)

type forceLog struct{ drained, woken, canceled int }

func fakeForce(waiting string, drainErr, wakeErr error) (forceDeps, *forceLog) {
	l := &forceLog{}
	return forceDeps{
		state: func() (loader.State, error) {
			return loader.State{Schema: loader.StateSchema, Waiting: map[string]string{"mate": waiting},
				Committed: map[string]loader.Committed{"mate": {Version: "1.0.0"}}}, nil
		},
		drain: func(context.Context, string) (mate.UpdateReadiness, error) {
			l.drained++
			if drainErr != nil {
				return mate.UpdateReadiness{Why: "a turn is running"}, drainErr
			}
			return mate.UpdateReadiness{Protocol: 1, Drained: true, BootID: "b1"}, nil
		},
		cancel: func(context.Context) error { l.canceled++; return nil },
		wake:   func(context.Context) error { l.woken++; return wakeErr },
	}, l
}

// R-ID: lead 12-14 (operator force is the Mate's drain's, then the loader's wake)
// witness: cmd/zcp/mate_force.go | 	if err := d.wake(ctx); err != nil { → 	if err := error(nil); err != nil {
func TestMateForce_ForceWaitingBusy_DrainsThenWakes(t *testing.T) {
	t.Parallel()
	d, l := fakeForce("busy: native resume binding is missing or disagrees", nil, nil)
	if _, err := mateForce(context.Background(), d); err != nil || l.drained != 1 || l.woken != 1 || l.canceled != 0 {
		t.Fatalf("err %v log %+v, want one forced drain and one wake", err, l)
	}
}

// R-ID: lead 12-14 (no Mate is left drained without a waiting handover)
// witness: cmd/zcp/mate_force.go | 	if busy == "" { → 	if busy == "x" {
func TestMateForce_ForceNoHandover_Refused(t *testing.T) {
	t.Parallel()
	for _, waiting := range []string{"", "held by the organisation", "at the switch: withdrawn", "the Mate is busy", "drain: timeout"} {
		d, l := fakeForce(waiting, nil, nil)
		if _, err := mateForce(context.Background(), d); err == nil || l.drained != 0 || l.woken != 0 {
			t.Errorf("waiting %q: err %v log %+v, want a refusal and no drain", waiting, err, l)
		}
	}
}

// R-ID: lead 12-14 (a failed wake reopens the Mate)
// witness: cmd/zcp/mate_force.go | 		if cerr := d.cancel(ctx); cerr != nil { → 		if cerr := error(nil); cerr != nil {
func TestMateForce_ForceWakeFails_Reopens(t *testing.T) {
	t.Parallel()
	d, l := fakeForce("busy: the Mate named no blocker", nil, errors.New("no sudo"))
	if _, err := mateForce(context.Background(), d); err == nil || l.canceled != 1 {
		t.Fatalf("err %v log %+v, want an error and the drain canceled", err, l)
	}
}

// R-ID: lead 12-14 (a Mate still busy forced is not woken over)
// witness: cmd/zcp/mate_force.go | 			return "", fmt.Errorf("the Mate stays busy even forced: %s", ans.Why) → 			_ = ans
func TestMateForce_ForceStillBusy_NoWake(t *testing.T) {
	t.Parallel()
	d, l := fakeForce("busy: a turn is running", errors.New("mate did not prove idle"), nil)
	_, err := mateForce(context.Background(), d)
	if err == nil || !strings.Contains(err.Error(), "a turn is running") || l.woken != 0 {
		t.Fatalf("err %v log %+v, want the blocker named and no wake", err, l)
	}
}
