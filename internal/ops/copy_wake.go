package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/zeropsio/zcp/internal/devsup"
)

// copyServersToWake are the declared servers a press on a Draft starts on
// one of its copies so the copy reads running again, by the copy state its
// supervisor derives (docs/spec-mate.md §2.8a copy state): its stopped
// preview server; with no preview server and no ported one, its declared
// processes when none is wanted running — those that start by themselves,
// else all of them, since a copy of manual servers alone would otherwise
// never read running after a press. It reads the servers the supervisor
// runs as devsup.copyStatusLocked does (RunnableForService): keep the two
// together. None for a supervisor without copy-processes (it keeps
// today's wake) and none while the copy is wanted running already: an agent's
// or a person's stop leaves a copy asleep, and the press is the person's
// asking it awake. pool is whether the copy is a pool's: a standalone dev
// service keeps no port for a preview forward.
func copyServersToWake(ds *DevServers, pool bool) []string {
	if ds == nil || !ds.Supervisor.Supports(devsup.CapabilityCopyProcesses) {
		return nil
	}
	declared := func(name string) (devsup.ServerState, bool) {
		st, ok := ds.State.Servers[name]
		return st, ok && st.Source == devsup.SourceDeclared
	}
	runnable, _ := ds.Declared.RunnableForService(ds.Service, pool)
	if preview, ok := devsup.PreviewServer(runnable); ok {
		if st, ok := declared(preview.Name); ok && st.Desired == devsup.DesiredStopped {
			return []string{preview.Name}
		}
		return nil
	}
	var auto, all []string
	for _, s := range runnable {
		st, ok := declared(s.Name)
		switch {
		case s.Port != 0:
			return nil // the copy reads stopped whatever runs
		case !ok:
			continue
		case st.Desired != devsup.DesiredStopped:
			return nil
		}
		all = append(all, s.Name)
		if s.FirstDesired() == devsup.DesiredRunning {
			auto = append(auto, s.Name)
		}
	}
	if len(auto) > 0 {
		return auto
	}
	return all
}

// wakeCopyServers starts on alias, a lease of pool a press brought back, the
// servers its copy needs to read running (copyServersToWake): note says what
// it started, err which start failed, so the wake reads not started and the
// preview pass works it again. A copy zcp cannot read starts nothing.
func wakeCopyServers(ctx context.Context, d LeaseDeps, alias, pool string) (note string, err error) {
	var names []string
	if ds, rerr := ReadDevServers(ctx, d.SSH, alias, ""); rerr == nil {
		ds.Service = pool
		names = copyServersToWake(ds, true)
	}
	return startServersAwake(ctx, d, alias, names)
}

// WakeDevService starts on standalone dev service host, whose checkout holds
// the Draft a press asks awake, the servers it needs to read running
// (copyServersToWake), its declaration under root ("" is /var/www): note says
// what it started, err which start failed or why its servers could not be
// read. Its asleep is its supervisor's word, so the service itself runs, and
// one without a supervisor has nothing to wake.
func WakeDevService(ctx context.Context, d LeaseDeps, host, root string) (note string, err error) {
	ds, err := ReadDevServers(ctx, d.SSH, host, root)
	if none := (*NoSupervisorError)(nil); errors.As(err, &none) && !none.Installed {
		return "", nil // no zcp-devsup: a server it runs by itself no stop put to sleep
	}
	if err != nil {
		return "", fmt.Errorf("%s: its dev servers could not be read: %w", host, err)
	}
	if ds.DeclarationErr != nil {
		return "", fmt.Errorf("%s: its dev servers could not be read: %w", host, ds.DeclarationErr)
	}
	ds.Service = host
	names := copyServersToWake(ds, false)
	return startServersAwake(ctx, d, host, names)
}

// startServersAwake starts names, dev servers a stop left stopped, on alias.
func startServersAwake(ctx context.Context, d LeaseDeps, alias string, names []string) (note string, err error) {
	var started, failed []string
	for _, name := range names {
		if _, err := supervisorCtl(ctx, d.SSH, alias, "start", name); err != nil {
			failed = append(failed, fmt.Sprintf("%s (%v)", name, err))
			continue
		}
		started = append(started, name)
	}
	if len(started) > 0 {
		note = alias + ": the wake started its stopped dev server " + strings.Join(started, ", ")
	}
	if len(failed) > 0 {
		err = fmt.Errorf("%s: the wake could not start its dev server %s", alias, strings.Join(failed, ", "))
	}
	return note, err
}
