package workflow

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// HQChangeHolder is the kind of step that holds a change (HoldHQChange).
type HQChangeHolder string

const (
	// HQChangeHeldByPass: a pass learning what became of the change, which
	// holds it only while it writes the ledger and reads at most one checkout.
	HQChangeHeldByPass HQChangeHolder = "pass"
	// HQChangeHeldByDescribe: a describe of the change, across its calls to HQ.
	HQChangeHeldByDescribe HQChangeHolder = "describe"
	// HQChangeHeldByClose: a close of the change, across its call to HQ.
	HQChangeHeldByClose HQChangeHolder = "close"
)

// HQChangeHeldError is HoldHQChange's answer when another step holds the
// change and the holder does not wait for it: By names that step, "" when
// its record could not be read.
type HQChangeHeldError struct{ By HQChangeHolder }

func (e *HQChangeHeldError) Error() string {
	if e.By == "" {
		return "another step holds the change"
	}
	return fmt.Sprintf("a %s holds the change", e.By)
}

// waitsForHolder is whether a step of kind by that finds the change held by
// holder waits for the holder to let go. A pass waits for nobody: a change
// held elsewhere is left to the next pass. A describe or a close waits only
// for a pass, whose hold ends within its own short step, and for a holder it
// cannot name (one that has not written its kind yet); another describe or
// close of the change is answered at once, since its end is that step's own
// answer to give.
func waitsForHolder(by, holder HQChangeHolder) bool {
	if by == HQChangeHeldByPass {
		return false
	}
	return holder == HQChangeHeldByPass || holder == ""
}

// HoldHQChange holds appID's change number for one step at a time, by the
// step of kind by: a describe holds it across its calls to HQ, so a pass
// never learns the change merged and forgets it — words and all — while the
// describe writes onto it. The holder's kind is written into the hold, so a
// step that finds the change held knows by whom: one that waits for that
// holder (waitsForHolder) waits for its release, the lock's own event, with
// no timer, until ctx ends; one that does not gets *HQChangeHeldError at
// once. It is not the write lock: a holder writes the change as any writer
// does.
func HoldHQChange(ctx context.Context, stateDir, appID string, number int, by HQChangeHolder) (release func(), err error) {
	path, err := hqChangePath(stateDir, appID, number)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("hq change ledger mkdir: %w", err)
	}
	holdPath := hqChangeLockPath(path, "hold")
	f, err := os.OpenFile(holdPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("hq change hold open: %w", err)
	}
	held, err := tryLockExclusive(f)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("hq change hold: %w", err)
	}
	if !held {
		holder := readHQChangeHolder(holdPath)
		if !waitsForHolder(by, holder) {
			_ = f.Close()
			return nil, &HQChangeHeldError{By: holder}
		}
		if err := awaitHQChangeHold(ctx, f); err != nil {
			return nil, err
		}
	}
	// The kind is written once the hold is ours and cleared before it goes,
	// so a step that finds the change held reads its holder's kind.
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteAt([]byte(by), 0)
	}
	return func() {
		_ = f.Truncate(0)
		unlockFile(f)
		_ = f.Close()
	}, nil
}

// awaitHQChangeHold waits on f's lock until its holder lets it go, or ctx
// ends; f is closed when the wait gives up, and a lock taken after that is
// let go at once.
func awaitHQChangeHold(ctx context.Context, f *os.File) error {
	got := make(chan error, 1)
	go func() { got <- lockExclusiveBlocking(f) }()
	select {
	case err := <-got:
		if err != nil {
			_ = f.Close()
			return fmt.Errorf("hq change hold: %w", err)
		}
		return nil
	case <-ctx.Done():
		go func() {
			<-got
			_ = f.Close()
		}()
		return fmt.Errorf("hq change hold: %w", ctx.Err())
	}
}

// readHQChangeHolder is the kind the step holding the change wrote, "" when
// it cannot be read or names no kind.
func readHQChangeHolder(holdPath string) HQChangeHolder {
	data, err := os.ReadFile(holdPath)
	if err != nil {
		return ""
	}
	switch holder := HQChangeHolder(strings.TrimSpace(string(data))); holder {
	case HQChangeHeldByPass, HQChangeHeldByDescribe, HQChangeHeldByClose:
		return holder
	}
	return ""
}
