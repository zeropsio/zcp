package ops

import (
	"context"
	"fmt"
	"strings"

	"github.com/zeropsio/zcp/internal/devsup"
)

// copyServersToWake are the declared servers a press on a Draft starts on
// one of its copies so the copy reads running again, by the copy state its
// supervisor derives (docs/spec-mate.md §2.8a copy state): its stopped
// preview server; with no preview server and no ported one, its declared
// processes when none is wanted running — those that start by themselves,
// else all of them. None for a supervisor without copy-processes (it keeps
// today's wake) and none while the copy is wanted running already: an agent's
// or a person's stop leaves a copy asleep, and the press is the person's
// asking it awake.
func copyServersToWake(ds *DevServers) []string {
	if ds == nil || !ds.Supervisor.Supports(devsup.CapabilityCopyProcesses) {
		return nil
	}
	declared := func(name string) (devsup.ServerState, bool) {
		st, ok := ds.State.Servers[name]
		return st, ok && st.Source == devsup.SourceDeclared
	}
	if preview, ok := ds.Declared.PreviewForPool(ds.Service); ok {
		if st, ok := declared(preview.Name); ok && st.Desired == devsup.DesiredStopped {
			return []string{preview.Name}
		}
		return nil
	}
	var auto, all []string
	for _, s := range ds.Servers() {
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
// servers its copy needs to read running (copyServersToWake), and says what
// it did ("" when nothing). A start that fails is said, not retried: the
// card shows the copy asleep still, and its next press starts it again.
func wakeCopyServers(ctx context.Context, d LeaseDeps, alias, pool string) string {
	ds, err := ReadDevServers(ctx, d.SSH, alias, "")
	if err != nil {
		return ""
	}
	ds.Service = pool
	var started, failed []string
	for _, name := range copyServersToWake(ds) {
		if _, err := supervisorCtl(ctx, d.SSH, alias, "start", name); err != nil {
			failed = append(failed, fmt.Sprintf("%s (%v)", name, err))
			continue
		}
		started = append(started, name)
	}
	var notes []string
	if len(started) > 0 {
		notes = append(notes, "the wake started its stopped dev server "+strings.Join(started, ", "))
	}
	if len(failed) > 0 {
		notes = append(notes, "the wake could not start its dev server "+strings.Join(failed, ", "))
	}
	return joinNotes(notes...)
}
