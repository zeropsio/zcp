package devsup

import "fmt"

// ownRun is what one copy runs for a declared server instead of its entry. It
// lives in that copy's state.json, never in the declaration its branch shares.
type ownRun struct {
	command, cwd, healthPath string
	// over is the entry the run was given for.
	over Server
}

// newOwnRun is run as entry's own run in this copy, nil when both run the
// same. The port stays the entry's: the branch's other copies reach it there.
func newOwnRun(run, entry Server) (*ownRun, error) {
	if run.Port != 0 && run.Port != entry.Port {
		at := "without a port"
		if entry.Port != 0 {
			at = fmt.Sprintf("on port %d", entry.Port)
		}
		return nil, fmt.Errorf("%s declares %q %s, where the branch's other copies expect it; change its port there, not with a run on port %d", DeclarationPath, entry.Name, at, run.Port)
	}
	own := &ownRun{command: run.Command, cwd: run.Cwd, healthPath: run.HealthPath, over: entry}
	if spec, _ := own.of(entry); spec.SameRun(entry) {
		own = nil
	}
	return own, nil
}

// of is entry as this copy runs it, and whether that is its own run. An entry
// edited since the run was given is the newer word, so it runs as declared.
func (o *ownRun) of(entry Server) (Server, bool) {
	if o == nil || !o.over.SameRun(entry) {
		return entry, false
	}
	entry.Command, entry.Cwd, entry.HealthPath = o.command, o.cwd, o.healthPath
	return entry, true
}
