package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/crossing"
)

type selfCrossLog struct{ started int }

func fakeSelfCross(mateContainer, crossed, today bool, carried, start error) (selfCrossDeps, *selfCrossLog) {
	l := &selfCrossLog{}
	return selfCrossDeps{
		mateContainer: func() bool { return mateContainer },
		crossed:       func() bool { return crossed },
		today:         func() bool { return today },
		carried:       func() error { return carried },
		start:         func() error { l.started++; return start },
	}, l
}

// R-ID: Karel 12-14 (an uncrossed Mate crosses itself the first time the cut zcp runs there, no operator)
// witness: cmd/zcp/update_cross.go | 	if err := d.start(); err != nil { → 	if err := error(nil); err != nil {
func TestSelfCross_UncrossedMate_StartsTheCrossing(t *testing.T) {
	t.Parallel()
	d, l := fakeSelfCross(true, false, true, nil, nil)
	var out bytes.Buffer
	if !selfCross("mate reconcile", d, &out) || l.started != 1 || !strings.Contains(out.String(), crossing.Unit) {
		t.Fatalf("started %d out %q, want one crossing started and its unit named", l.started, out.String())
	}
}

// R-ID: Karel 12-14 (a zcp without loader files that verify starts nothing and names the operator's crossing)
// witness: cmd/zcp/update_cross.go | 	if err := d.carried(); err != nil { → 	if err := error(nil); err != nil {
func TestSelfCross_NoCarriedFiles_StartsNothing(t *testing.T) {
	t.Parallel()
	d, l := fakeSelfCross(true, false, true, crossing.ErrNoAssets, nil)
	var out bytes.Buffer
	if selfCross("update run", d, &out) || l.started != 0 || !strings.Contains(out.String(), "sudo zcp cross-loader") {
		t.Fatalf("started %d out %q, want nothing started and the operator's crossing named", l.started, out.String())
	}
}

// R-ID: Karel 12-14 (a container with no committed zcp of today's updater is no crossing's: the import has nothing to carry)
// witness: cmd/zcp/update_cross.go | 	if !d.today() { → 	if false {
func TestSelfCross_NoLastGood_StartsNothing(t *testing.T) {
	t.Parallel()
	d, l := fakeSelfCross(true, false, false, nil, nil)
	if selfCross("init", d, &bytes.Buffer{}) || l.started != 0 {
		t.Fatalf("started %d, want nothing started without today's last-good", l.started)
	}
}

// R-ID: Karel 12-14 (a crossed container or one without a Mate is left alone, quietly)
// witness: cmd/zcp/update_cross.go | 	if !d.mateContainer() || d.crossed() { → 	if !d.mateContainer() {
func TestSelfCross_CrossedContainer_Quiet(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ mate, crossed bool }{{true, true}, {false, false}} {
		d, l := fakeSelfCross(c.mate, c.crossed, true, nil, nil)
		var out bytes.Buffer
		if selfCross("mate fuse", d, &out) || l.started != 0 || out.Len() != 0 {
			t.Errorf("%+v: started %d out %q, want nothing", c, l.started, out.String())
		}
	}
}

// R-ID: Karel 12-14 (a crossing that does not start is reported and retried by the next verb)
// witness: cmd/zcp/update_cross.go | 		fmt.Fprintf(stderr, "%s: crossing to the release loader did not start: %v; the next start or update tries again\n", verb, err) → 		_ = err
func TestSelfCross_StartFails_Reported(t *testing.T) {
	t.Parallel()
	d, l := fakeSelfCross(true, false, true, nil, errors.New("Unit mate-cross.service already exists"))
	var out bytes.Buffer
	if selfCross("update run", d, &out) || l.started != 1 || !strings.Contains(out.String(), "tries again") {
		t.Fatalf("started %d out %q, want a reported failure", l.started, out.String())
	}
}

// R-ID: review 12-14 (a person's verb or the old fuse timer starts no crossing while today's updater's run is under way; its own tick does)
// witness: cmd/zcp/update_cross.go | 	if verb != crossRunTick && d.updaterRuns != nil && d.updaterRuns() { → 	if false {
func TestSelfCross_UpdaterRuns_OnlyItsTickCrosses(t *testing.T) {
	t.Parallel()
	d, l := fakeSelfCross(true, false, true, nil, nil)
	d.updaterRuns = func() bool { return true }
	var out bytes.Buffer
	if selfCross("mate update", d, &out) || l.started != 0 || !strings.Contains(out.String(), "zcp-update.service") {
		t.Fatalf("started %d out %q, want nothing started beside today's updater's run", l.started, out.String())
	}
	if !selfCross(crossRunTick, d, &bytes.Buffer{}) || l.started != 1 {
		t.Fatalf("started %d, want today's updater's own tick to cross", l.started)
	}
}

// R-ID: review 12-14 (a zcp that cannot cross an uncrossed container fails today's updater's judge, which rolls it back and stays the update owner)
// witness: cmd/zcp/update_cross.go | 	return d.mateContract() → 	return nil
func TestCrossBlocker_CannotCross_Named(t *testing.T) {
	t.Parallel()
	d, _ := fakeSelfCross(true, false, true, nil, nil)
	d.mateContract = func() error { return errors.New("the committed Mate 0.16.1 declares no mate.contract") }
	if err := crossBlocker(d); err == nil || !strings.Contains(err.Error(), "mate.contract") {
		t.Fatalf("err %v, want the pre-contract Mate named", err)
	}
	d, _ = fakeSelfCross(true, false, true, crossing.ErrNoAssets, nil)
	if err := crossBlocker(d); err == nil {
		t.Fatal("a zcp without loader files passed the judge")
	}
	d, _ = fakeSelfCross(true, true, true, crossing.ErrNoAssets, nil)
	if err := crossBlocker(d); err != nil {
		t.Fatalf("a crossed container: %v, want no blocker", err)
	}
}
