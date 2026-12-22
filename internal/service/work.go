package service

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
)

// workDeps are zcp work's seams to systemd and the side work.
type workDeps struct {
	notify func(state string) error
	lock   func() (release func(), err error)
	setup  func()
	log    func(string)
}

// Work is zcp-work.service: the side work the Mate's unit supervisor ran beside the server, without a
// server (loader design section 6). It takes the Mate's state lock, sets the side work up, tells
// systemd READY=1 and runs until a signal ends it; the loader restarts it after a zcp commit. A panic
// in any of its goroutines ends it whole, its stack on stderr, and systemd starts it again; what an
// agent or a person runs meanwhile goes on, their ssh commands on a master connection of their own.
func Work() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return work(ctx, workDeps{
		notify: sdNotify,
		lock:   func() (func(), error) { return hq.LockMateState(hq.MateStateLockPath()) },
		setup:  mateLaunchSetup,
		log:    func(line string) { fmt.Fprintf(os.Stderr, "[zcp] work: %s\n", line) },
	})
}

func work(ctx context.Context, d workDeps) error {
	// A Go panic exits 2, the one status zcp-work.service does not restart on (RestartPreventExitStatus=2,
	// a zcp without this verb); at "crash" it ends by SIGABRT instead, which Restart=always answers.
	debug.SetTraceback("crash")
	release, err := d.lock()
	if err != nil {
		return fmt.Errorf("zcp work: %w", err)
	}
	defer release()
	if err := platform.OwnSSHMasters(); err != nil {
		return fmt.Errorf("zcp work: %w", err)
	}
	d.setup()
	if err := d.notify("READY=1"); err != nil {
		d.log(fmt.Sprintf("tell systemd ready: %v", err))
	}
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
