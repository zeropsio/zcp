package service

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/loader"
)

// EnvWorkHold names the unit setting that keeps zcp work's effects off
// until the loader releases it (loader design section 6, C9).
const EnvWorkHold = "ZCP_WORK_HOLD"

// workReleaseGap is how often a held zcp work looks for the release mark.
const workReleaseGap = time.Second

// workDeps are zcp work's seams to systemd, the loader and the side work.
type workDeps struct {
	hold     bool
	notify   func(state string) error
	released func() bool
	// waitRelease returns once released() holds or ctx ends.
	waitRelease func(ctx context.Context) error
	lock        func() (release func(), err error)
	setup       func()
	log         func(string)
}

// Work is zcp-work.service: the side work the Mate's unit supervisor ran
// beside the server, without a server (loader design section 6). It tells
// systemd READY=1 once constructed; held, it starts nothing until the loader
// releases this zcp; then it runs the side work until a signal ends it.
func Work() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	released := func() bool {
		_, err := os.Stat(loader.ZCPReleaseMark)
		return err == nil
	}
	return work(ctx, workDeps{
		hold:     os.Getenv(EnvWorkHold) == "1",
		notify:   sdNotify,
		released: released,
		waitRelease: func(ctx context.Context) error {
			t := time.NewTicker(workReleaseGap)
			defer t.Stop()
			for !released() {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-t.C:
				}
			}
			return nil
		},
		lock:  func() (func(), error) { return hq.LockMateState(hq.MateStateLockPath()) },
		setup: mateLaunchSetup,
		log:   func(line string) { fmt.Fprintf(os.Stderr, "[zcp] work: %s\n", line) },
	})
}

func work(ctx context.Context, d workDeps) error {
	if err := d.notify("READY=1"); err != nil {
		d.log(fmt.Sprintf("tell systemd ready: %v", err))
	}
	if d.hold && !d.released() {
		d.log("held until the loader releases this zcp")
		if d.waitRelease(ctx) != nil {
			return nil // a stop while held is a clean end: nothing ran
		}
	}
	release, err := d.lock()
	if err != nil {
		return fmt.Errorf("zcp work: %w", err)
	}
	defer release()
	d.setup()
	<-ctx.Done()
	return nil
}

// sdNotify sends state to systemd's notify socket; outside a notify unit
// there is none and it does nothing.
func sdNotify(state string) error {
	path := os.Getenv("NOTIFY_SOCKET")
	if path == "" {
		return nil
	}
	if path[0] == '@' {
		path = "\x00" + path[1:]
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		return fmt.Errorf("notify: %w", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(state)); err != nil {
		return fmt.Errorf("notify: %w", err)
	}
	return nil
}
