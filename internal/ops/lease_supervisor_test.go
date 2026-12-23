// Tests for: ops/lease_supervisor.go, the lease cases of dev_server.go — a
// lease always has its supervisor (docs/spec-workflows.md §8 DP-13). A pool
// container released with reset=true comes back as its image and Zerops never
// runs its run.start again, so zcp starts `zcp-devsup run` itself: after an
// acquire's checkout, and once when a dev-server call on a lease finds none
// answering. A dev service is never started this way.
package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/zeropsio/zcp/internal/ops/devservertest"
	"github.com/zeropsio/zcp/internal/platform"
)

const (
	imageSupervisorVersion = "v9.300.0"
	hostSupervisorVersion  = "v9.301.0"
)

// supervisedContainer is a leased container with a zcp-devsup of its image
// (installed) and the one Zerops provides from its host (host, "" for none).
type supervisedContainer struct {
	installed      string
	host           string
	running        string
	pid            int
	busy           bool
	restartsOnExit bool
	renewErr       error
	renewed        bool
	probed         bool
	resumed        bool
	// boots is the version of the supervisor the container starts between the
	// renewal's read and its command, "" for none.
	boots string
}

// supervisedSSH answers for each container what is installed, what its host
// provides and what runs. Only a renewal's command changes them.
type supervisedSSH struct {
	leaseSSH
	mu    sync.Mutex
	hosts map[string]*supervisedContainer
}

func newSupervisedSSH(hosts map[string]*supervisedContainer) *supervisedSSH {
	ssh := &supervisedSSH{hosts: hosts}
	ssh.setHandler(ssh.answer)
	return ssh
}

func (c *supervisedContainer) status(marker string) []byte {
	if c.running == "" {
		return []byte("@@zcp-devsup " + marker + " 2\n")
	}
	servers := "{}"
	if c.busy {
		servers = `{"web":{"status":"running","desired":"running","pid":42,"pgid":42,"source":"declared"}}`
	}
	return fmt.Appendf(nil, "{\"supervisor\":{\"version\":%q,\"pid\":%d},\"servers\":%s}\n@@zcp-devsup %s 0\n", c.running, c.pid, servers, marker)
}

func (c *supervisedContainer) versions() []byte {
	c.probed = true
	out := fmt.Appendf(nil, "{\"version\":%q}\n@@zcp-devsup version 0\n", c.installed)
	if c.host == "" {
		out = append(out, "@@zcp-devsup host 127\n"...)
	} else {
		out = fmt.Appendf(out, "{\"version\":%q}\n@@zcp-devsup host 0\n", c.host)
	}
	return append(out, c.status("status")...)
}

// renew carries a renewal's command out as the container's shell would: the
// older supervisor's exit starts what is installed at that moment.
func (c *supervisedContainer) renew(command string) ([]byte, error) {
	if c.renewErr != nil {
		return nil, c.renewErr
	}
	if c.boots != "" {
		c.running, c.pid = c.boots, 31
		if strings.Contains(command, "a supervisor started meanwhile") {
			return nil, errors.New("a supervisor started meanwhile")
		}
	}
	c.renewed = true
	drop, stop := strings.Index(command, "rm -f -- "+imageDevsup), strings.Index(command, `kill -TERM "$pid"`)
	atExit := c.installed
	if drop >= 0 {
		c.installed = c.host
		if drop < stop {
			atExit = c.host
		}
	}
	switch {
	case stop < 0:
	case c.restartsOnExit:
		c.running, c.pid = atExit, c.pid+1
	default:
		c.running, c.pid = "", 0
	}
	return []byte(c.installed + "\n"), nil
}

func (s *supervisedSSH) answer(host, command string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.hosts[host]
	if c == nil {
		return nil, fmt.Errorf("unknown container %s", host)
	}
	switch {
	case command == leaseSupervisorRenewalRead:
		return c.versions(), nil
	case strings.Contains(command, "the installed supervisor changed meanwhile"):
		return c.renew(command)
	case command == leaseSupervisorStatusRead:
		return c.status("status"), nil
	case strings.Contains(command, "@@zcp-devsup declaration"):
		return []byte("@@zcp-devsup declaration 1\n"), nil
	case strings.Contains(command, "zcp-devsup run"):
		if strings.Contains(command, "flock -w ") {
			return nil, errors.New("flock: unrecognized option: w")
		}
		if c.running != "" {
			return c.status("check"), nil
		}
		c.running, c.pid = c.installed, 21
		return append([]byte("@@zcp-devsup check 2\n"), c.status("started")...), nil
	case strings.Contains(command, ctlCall):
		return c.status("ctl"), nil
	case c.resumed && strings.Contains(command, leaseResumedMarker):
		return []byte(leaseResumedMarker + "\n"), nil
	}
	return nil, nil
}

func acquireSupervised(t *testing.T, zcpRelease string, c *supervisedContainer) LeaseView {
	t.Helper()
	fx := newLeaseFixture(t)
	fx.swarm.acquired = acquiredAs(3)
	fx.deps.SSH = newSupervisedSSH(map[string]*supervisedContainer{"devpool-3": c})
	fx.deps.ZCPRelease = zcpRelease
	view, err := LeaseAcquire(t.Context(), fx.deps, testPoolHost, testRepo, "feature")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	return view
}

// witness: internal/ops/lease_supervisor.go | plan.version, plan.dropImage = provided, true → plan.version, plan.dropImage = provided, false
// witness: internal/ops/lease_supervisor.go | plan.pid, plan.status = state.Supervisor.Pid, status.body → plan.status = status.body
func TestLeaseAcquire_LPSupAcquire_RunsTheNewestTheContainerHas(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		c    supervisedContainer
	}{
		{name: "the image's older download shadows the host's file",
			c: supervisedContainer{installed: imageSupervisorVersion, host: hostSupervisorVersion, running: imageSupervisorVersion, pid: 11, restartsOnExit: true}},
		{name: "the host's file was replaced under the running supervisor",
			c: supervisedContainer{installed: hostSupervisorVersion, host: hostSupervisorVersion, running: imageSupervisorVersion, pid: 11, restartsOnExit: true}},
		{name: "none runs",
			c: supervisedContainer{installed: imageSupervisorVersion, host: hostSupervisorVersion}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := tc.c
			view := acquireSupervised(t, hostSupervisorVersion, &c)
			if view.State != LeaseStateHeld || view.SupervisorVersion != hostSupervisorVersion || c.installed != hostSupervisorVersion || c.running != hostSupervisorVersion || view.Note != "" {
				t.Errorf("acquire left %s reporting %q and container %+v, note %q; want the host's version running",
					view.State, view.SupervisorVersion, c, view.Note)
			}
		})
	}
}

// witness: internal/ops/lease_supervisor.go | update.IsRelease(installed) && update.Newer(provided, installed) → update.IsRelease(provided)
func TestLeaseAcquire_LPSupSame_KeepsTheSupervisor(t *testing.T) {
	t.Parallel()
	const own = "v9.300.0-3-gabcdef"
	for _, tc := range []struct{ name, installed, host string }{
		{name: "the host's version", installed: hostSupervisorVersion, host: hostSupervisorVersion},
		{name: "the image's is newer than the host's", installed: hostSupervisorVersion, host: imageSupervisorVersion},
		{name: "no file on the host", installed: imageSupervisorVersion},
		{name: "a build that is no release", installed: own, host: hostSupervisorVersion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &supervisedContainer{installed: tc.installed, host: tc.host, running: tc.installed, pid: 11}
			view := acquireSupervised(t, hostSupervisorVersion, c)
			if view.SupervisorVersion != tc.installed || c.renewed || c.pid != 11 {
				t.Errorf("acquire reported %q and left %+v; want the supervisor and its process kept", view.SupervisorVersion, c)
			}
		})
	}
}

// witness: internal/ops/lease_supervisor.go | if plan.pid == 0 { → if plan.pid < 0 {
func TestLeaseAcquire_LPSupAppears_KeepsTheFileOfASupervisorThatStartedMeanwhile(t *testing.T) {
	t.Parallel()
	c := &supervisedContainer{installed: imageSupervisorVersion, host: hostSupervisorVersion, boots: imageSupervisorVersion}
	view := acquireSupervised(t, hostSupervisorVersion, c)
	if view.State != LeaseStateHeld || c.installed != imageSupervisorVersion || c.pid != 31 || !strings.Contains(view.Note, "a supervisor started meanwhile") {
		t.Errorf("acquire left %s with %+v, note %q; want the image's file kept under its supervisor", view.State, c, view.Note)
	}
}

// witness: internal/ops/lease_group.go | if !m.checkedOut { → if m.reserved {
func TestLeaseAcquire_LPSupHeld_KeepsHeldSupervisor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		resumed bool
	}{{name: "reused checkout", resumed: true}, {name: "cut short checkout"}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := newLeaseFixture(t)
			fx.swarm.containers = []platform.SwarmContainer{reservedContainer("c-3", 3)}
			recordLeaseAt(t, fx.stateDir, testPoolHost, "svc-pool", 3, "feature", testRepo, parkNow)
			c := &supervisedContainer{installed: imageSupervisorVersion, host: hostSupervisorVersion, running: imageSupervisorVersion, pid: 11, resumed: tc.resumed}
			fx.deps.SSH = newSupervisedSSH(map[string]*supervisedContainer{"devpool-3": c})
			fx.deps.ZCPRelease = hostSupervisorVersion

			view, err := LeaseAcquire(t.Context(), fx.deps, testPoolHost, testRepo, "feature")
			if err != nil || view.State != LeaseStateHeld || view.Alias != "devpool-3" || view.Reused != tc.resumed {
				t.Fatalf("acquire of the held lease = %+v, %v", view, err)
			}
			if c.installed != imageSupervisorVersion || c.pid != 11 || c.renewed || c.probed {
				t.Errorf("held container changed: %+v", c)
			}
			if want := "runs zcp-devsup " + imageSupervisorVersion + ", older than this zcp's " + hostSupervisorVersion; !strings.Contains(view.Note, want) {
				t.Errorf("note %q: want %q", view.Note, want)
			}
		})
	}
}

// witness: internal/ops/lease_park.go | if restarted && d.ZCPRelease != "" { → if !restarted && d.ZCPRelease != "" {
func TestLeaseUnpark_LPSupUnpark_RunsTheNewestSupervisor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		parked bool
		want   string
	}{
		{name: "parked", parked: true, want: hostSupervisorVersion},
		{name: "already running", want: imageSupervisorVersion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pf := newParkFixture(t, tc.parked)
			c := &supervisedContainer{installed: imageSupervisorVersion, host: hostSupervisorVersion}
			if !tc.parked {
				c.running, c.pid = imageSupervisorVersion, 11
			}
			pf.deps.SSH = newSupervisedSSH(map[string]*supervisedContainer{"devpool-3": c})
			pf.deps.ZCPRelease = hostSupervisorVersion

			view, err := pf.unpark(t)
			if err != nil || view.State != LeaseStateHeld || view.SupervisorVersion != tc.want || c.running != tc.want || c.installed != tc.want {
				t.Errorf("unpark left %s reporting %q and container %+v; want %s running, note %q, err %v",
					view.State, view.SupervisorVersion, c, tc.want, view.Note, err)
			}
		})
	}
}

// witness: internal/ops/lease_park.go | renewLeaseSupervisor(ctx, d, alias, true) → renewLeaseSupervisor(ctx, d, alias, false)
func TestLeaseUnpark_LPSupWoken_EndsTheImageSupervisorItsBootStartedServersUnder(t *testing.T) {
	t.Parallel()
	pf := newParkFixture(t, true)
	// The container's run.start booted the image supervisor, and it started
	// the declared servers, before zcp's renewal reads it.
	c := &supervisedContainer{installed: imageSupervisorVersion, host: hostSupervisorVersion, running: imageSupervisorVersion, pid: 11, busy: true, restartsOnExit: true}
	pf.deps.SSH = newSupervisedSSH(map[string]*supervisedContainer{"devpool-3": c})
	pf.deps.ZCPRelease = hostSupervisorVersion

	view, err := pf.unpark(t)
	if err != nil || view.State != LeaseStateHeld || view.SupervisorVersion != hostSupervisorVersion || c.running != hostSupervisorVersion || c.installed != hostSupervisorVersion {
		t.Errorf("unpark left %s reporting %q and container %+v, note %q, err %v; want the newest supervisor running",
			view.State, view.SupervisorVersion, c, view.Note, err)
	}
}

// witness: internal/ops/lease_warm_clone.go | if d.ZCPRelease != "" { → if d.ZCPRelease == "" {
func TestLeaseAcquire_LPSupWarm_RenewsTheWarmTopUp(t *testing.T) {
	t.Parallel()
	orch := newWarmOrch(4)
	orch.add(3, "", true, false, 1)
	wf := newWarmFixture(t, orch)
	wf.collect = true
	warmHost := nodeHostname(4)
	warm := &supervisedContainer{installed: imageSupervisorVersion, host: hostSupervisorVersion, running: imageSupervisorVersion, pid: 12}
	wf.deps.SSH = newSupervisedSSH(map[string]*supervisedContainer{
		"devpool-3": {installed: imageSupervisorVersion, host: hostSupervisorVersion},
		warmHost:    warm,
	})
	wf.deps.ZCPRelease = hostSupervisorVersion

	wf.acquire(t, "feature")
	wf.runSpawned()

	free, err := orch.Container(t.Context(), "c-4")
	if err != nil || !isWarm(free) || warm.installed != hostSupervisorVersion || warm.running != "" {
		t.Errorf("new warm container = %+v, %v, executable and process = %+v; want a free warm container on the host's zcp-devsup", free, err, warm)
	}
}

// witness: internal/ops/lease_warm.go | w.recordSupervisor(d, rp.svc.Name, LeaseWarmOutcome{Outcome: LeaseWarmSupervisorOlder, → w.recordSupervisor(d, rp.svc.Name, LeaseWarmOutcome{Outcome: LeaseWarmSupervisorCurrent,
func TestLeaseAcquire_LPSupWarmRecord_FailedWarmRenewalReachesStatus(t *testing.T) {
	t.Parallel()
	orch := newWarmOrch(4)
	orch.add(3, "", true, false, 1)
	wf := newWarmFixture(t, orch)
	wf.collect = true
	warmHost := nodeHostname(4)
	warm := &supervisedContainer{installed: imageSupervisorVersion, host: hostSupervisorVersion, running: imageSupervisorVersion, pid: 12, renewErr: errors.New("disk full")}
	wf.deps.SSH = newSupervisedSSH(map[string]*supervisedContainer{
		"devpool-3": {installed: imageSupervisorVersion, host: hostSupervisorVersion},
		warmHost:    warm,
	})
	wf.deps.ZCPRelease = hostSupervisorVersion

	wf.acquire(t, "feature")
	wf.runSpawned()

	status, err := LeaseStatus(t.Context(), wf.deps, testPoolHost)
	if err != nil {
		t.Fatal(err)
	}
	sup := poolWarmOf(t, status).Supervisor
	if sup == nil || sup.Outcome != LeaseWarmSupervisorOlder || !strings.Contains(sup.Note, "disk full") {
		t.Errorf("warm supervisor = %+v; want older, naming the failure", sup)
	}
}

// witness: internal/ops/lease_supervisor.go | running == "" || !update.Newer(d.ZCPRelease, running) → running == "" || update.Newer(d.ZCPRelease, running)
func TestLeaseAcquire_LPSupCurrent_KeptOlderSupervisorNamesBothVersions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		c    *supervisedContainer
		want string
	}{
		{name: "kept for its running servers", c: &supervisedContainer{installed: imageSupervisorVersion, host: hostSupervisorVersion, running: imageSupervisorVersion, pid: 11, busy: true},
			want: "runs zcp-devsup " + imageSupervisorVersion + ", older than this zcp's " + hostSupervisorVersion},
		{name: "already current", c: &supervisedContainer{installed: hostSupervisorVersion, host: hostSupervisorVersion, running: hostSupervisorVersion, pid: 11}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			view := acquireSupervised(t, hostSupervisorVersion, tc.c)
			if tc.want == "" {
				if strings.Contains(view.Note, "older than this zcp") {
					t.Errorf("note %q: a current supervisor is not called older", view.Note)
				}
				return
			}
			if !strings.Contains(view.Note, tc.want) {
				t.Errorf("note %q: want %q", view.Note, tc.want)
			}
		})
	}
}

// witness: internal/ops/lease_group.go | scrubSecrets(leaseSupervisorRenewNote(err), leaseSecrets(d, m.pool)) → ""
func TestLeaseAcquire_LPSupFallback_KeepsTheSupervisorAndExplainsTheFailure(t *testing.T) {
	t.Parallel()
	const cause = "cannot remove the older zcp-devsup"
	c := &supervisedContainer{installed: imageSupervisorVersion, host: hostSupervisorVersion, running: imageSupervisorVersion, pid: 11, renewErr: errors.New(cause)}
	view := acquireSupervised(t, hostSupervisorVersion, c)
	if view.State != LeaseStateHeld || view.SupervisorVersion != imageSupervisorVersion || c.pid != 11 || !strings.Contains(view.Note, cause) {
		t.Errorf("acquire left %s reporting %q with %+v, note %q; want held on the image's supervisor with %q",
			view.State, view.SupervisorVersion, c, view.Note, cause)
	}
}

// witness: internal/ops/lease_supervisor.go | if !woken && (server.Status != devsup.StatusStopped || server.Desired != devsup.DesiredStopped || server.Pid != 0 || server.Pgid != 0) { → if !woken && (server.Status == devsup.StatusStopped && server.Pgid != 0) {
func TestLeaseAcquire_LPSupActive_LeavesDeclaredServersRunning(t *testing.T) {
	t.Parallel()
	c := &supervisedContainer{installed: imageSupervisorVersion, host: hostSupervisorVersion, running: imageSupervisorVersion, pid: 11, busy: true}
	view := acquireSupervised(t, hostSupervisorVersion, c)
	if view.State != LeaseStateHeld || view.SupervisorVersion != imageSupervisorVersion || c.pid != 11 || c.renewed ||
		!strings.Contains(view.Note, "existing supervisor has active dev servers") {
		t.Errorf("acquire left %s reporting %q with %+v and note %q; want its declared server left running",
			view.State, view.SupervisorVersion, c, view.Note)
	}
}

// witness: internal/ops/lease_supervisor.go | if d.ZCPRelease == "" { → if false {
func TestLeaseAcquire_LPSupDev_LeavesTheSupervisor(t *testing.T) {
	t.Parallel()
	c := &supervisedContainer{installed: imageSupervisorVersion, host: hostSupervisorVersion}
	view := acquireSupervised(t, "", c)
	if view.State != LeaseStateHeld || view.SupervisorVersion != imageSupervisorVersion || c.probed || c.renewed {
		t.Errorf("development acquire left %s reporting %q with %+v; want the image's supervisor without a renewal read",
			view.State, view.SupervisorVersion, c)
	}
}

// supervisorAnswer is a leaseSSH handler: the start of the supervisor answers
// answer (or fails with err), the declaration read finds no file, and every
// other command (the checkout) succeeds.
func supervisorAnswer(answer string, err error) func(host, command string) ([]byte, error) {
	return func(_, command string) ([]byte, error) {
		switch {
		case strings.Contains(command, "zcp-devsup run"):
			return []byte(answer), err
		case strings.Contains(command, "@@zcp-devsup declaration"):
			return []byte("@@zcp-devsup declaration 1\n"), nil
		case strings.Contains(command, ctlCall):
			return []byte(ctlTook), nil
		}
		return nil, nil
	}
}

func TestLeaseAcquire_EnsuresTheSupervisorAfterTheCheckout(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		answer   string
		err      error
		wantNote []string // empty: no note
	}{
		{name: "a reused container: none runs, zcp starts it", answer: "@@zcp-devsup check 2\n@@zcp-devsup started 0\n"},
		{name: "a fresh container: run.start's supervisor answers and is reloaded", answer: "@@zcp-devsup check 0\n"},
		{
			name: "a container older than Zerops' zcp-devsup", answer: "@@zcp-devsup check 127\n",
			wantNote: []string{"zcp-devsup", "created before", "no dev servers"},
		},
		{
			name: "the started supervisor does not come up", answer: "@@zcp-devsup check 2\n@@zcp-devsup started 2\nzcp-devsup: boom\n@@zcp-devsup log 0\n",
			wantNote: []string{"boom", "zerops_dev_server"},
		},
		{
			name: "a supervisor holds the socket but does not answer", answer: "@@zcp-devsup check 5\n",
			wantNote: []string{"did not answer"},
		},
		{
			name: "ssh fails", err: sshFailure("kex_exchange_identification: read: Connection reset", exitError(t, 255)),
			wantNote: []string{"could not", "Connection reset", "zerops_dev_server"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fx := newLeaseFixture(t)
			fx.swarm.acquired = acquiredAs(3)
			ssh := &leaseSSH{}
			ssh.setHandler(supervisorAnswer(tt.answer, tt.err))
			fx.deps.SSH = ssh

			view, err := LeaseAcquire(context.Background(), fx.deps, testPoolHost, testRepo, "feature")
			if err != nil {
				t.Fatalf("acquire: %v (a supervisor that is missing or will not start never fails the acquire)", err)
			}
			if view.State != LeaseStateHeld {
				t.Errorf("state = %q, want held", view.State)
			}
			cmds := ssh.commands()
			starts, checkout := -1, -1
			for i, c := range cmds {
				switch {
				case strings.Contains(c, "zcp-devsup run"):
					if starts >= 0 {
						t.Errorf("the supervisor was ensured twice: %v", cmds)
					}
					starts = i
				case strings.Contains(c, "fetch -q --prune origin"):
					checkout = i
				}
			}
			if starts < 0 || checkout < 0 || starts < checkout {
				t.Fatalf("commands = %v, want the checkout, then the supervisor ensured", cmds)
			}
			if ssh.calls[starts].hostname != "devpool-3" {
				t.Errorf("the supervisor was ensured on %q, want the alias devpool-3", ssh.calls[starts].hostname)
			}
			if len(tt.wantNote) == 0 && view.Note != "" {
				t.Errorf("note = %q, want none", view.Note)
			}
			for _, want := range tt.wantNote {
				if !strings.Contains(view.Note, want) {
					t.Errorf("note %q lacks %q", view.Note, want)
				}
			}
			if strings.Contains(view.Note, testLease) {
				t.Errorf("note leaks the lease: %q", view.Note)
			}
			if _, err := loadLeaseRecord(fx.stateDir, "devpool-3"); err != nil {
				t.Errorf("the lease record is gone: %v", err)
			}
		})
	}
}

func TestDevServer_SupervisorStartedByZcpOnlyInALease(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		lease   bool
		running bool // a supervisor answers already
		action  string
		wantErr bool
	}{
		{name: "lease start", lease: true, action: "start"},
		// One that answers never gets a second beside it.
		{name: "lease whose supervisor answers", lease: true, running: true, action: "status"},
		{name: "lease restart", lease: true, action: "restart"},
		{name: "lease status", lease: true, action: "status"},
		{name: "lease stop", lease: true, action: "stop"},
		{name: "lease logs", lease: true, action: "logs"},
		// A dev service keeps today's behaviour: its supervisor is its dev
		// setup's run.start, so a start answers NoSupervisorError (the move
		// onto the supervisor) and nothing is started over ssh.
		{name: "dev service start", lease: false, action: "start", wantErr: true},
		{name: "dev service status", lease: false, action: "status"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := &devservertest.Container{Installed: true, SupervisorVersion: "v9.300.0", Formats: []int{1}, Declaration: previewDeclaration}
			if tt.running {
				c = devservertest.NewSupervised(previewDeclaration)
			}
			c.Logs = map[string][]string{"web": {"ready"}}
			p := DevServerParams{Action: tt.action, Hostname: "appdev", Name: "web", Command: "pnpm dev", Port: 3000}
			client := devPoolProjectClient()
			if tt.lease {
				p.Hostname, p.StateDir = "devpool-3", leaseState(t)
			}

			result, err := ExecuteDevServer(context.Background(), c, client, "p1", p)

			if !tt.lease {
				if c.SupervisorStarts != 0 || sentWith(c, "zcp-devsup run") != 0 {
					t.Errorf("zcp started a supervisor on a dev service: %v", c.Sent())
				}
				var noSup *NoSupervisorError
				if tt.wantErr && !errors.As(err, &noSup) {
					t.Errorf("err = %v, want NoSupervisorError (the move onto the supervisor)", err)
				}
				if !tt.wantErr && (err != nil || result.Reason != reasonNoSupervisor) {
					t.Errorf("result = %+v, %v; want the no-supervisor answer", result, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("%s on a lease whose supervisor is gone: %v", tt.action, err)
			}
			wantStarts := 1
			if tt.running {
				wantStarts = 0
			}
			if c.SupervisorStarts != wantStarts || sentWith(c, "zcp-devsup run") != wantStarts {
				t.Errorf("supervisors started = %d (%d start commands), want %d", c.SupervisorStarts, sentWith(c, "zcp-devsup run"), wantStarts)
			}
			if result.Reason == reasonNoSupervisor {
				t.Errorf("result = %+v, want the supervisor's answer after zcp started it", result)
			}
			if result.Pool != "devpool" {
				t.Errorf("pool = %q, want devpool", result.Pool)
			}
		})
	}
}

// devPoolProjectClient holds the pool devpool and a dev service appdev.
func devPoolProjectClient() *platform.Mock {
	return poolClient(0).WithServices([]platform.ServiceStack{
		{
			ID: "svc-pool", Name: "devpool", ProjectID: "p1", Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeCategoryName: "USER", ServiceStackTypeVersionName: "swarm@1"},
		},
		{
			ID: "svc-app", Name: "appdev", ProjectID: "p1", Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeCategoryName: "USER", ServiceStackTypeVersionName: "nodejs@22"},
		},
	})
}

func TestDevServer_LeaseSupervisorMissingOrNotComingUp_SaysWhy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		installed bool
		action    string
		want      []string
	}{
		{name: "no zcp-devsup: start refused", installed: false, action: "start", want: []string{"devpool", "zcp-devsup", "created before", "action=rollout"}},
		{name: "no zcp-devsup: status", installed: false, action: "status", want: []string{"devpool", "created before"}},
		{name: "will not come up: start refused", installed: true, action: "start", want: []string{"permission denied", "supervisor.log"}},
		{name: "will not come up: status", installed: true, action: "status", want: []string{"permission denied"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := &devservertest.Container{
				Installed: tt.installed, SupervisorVersion: "v9.300.0", Formats: []int{1}, Declaration: previewDeclaration,
				FailStart: true, StartOutput: "zcp-devsup: control socket: permission denied",
			}

			result, err := ExecuteDevServer(context.Background(), c, poolClient(0), "p1",
				DevServerParams{Action: tt.action, Hostname: "devpool-3", StateDir: leaseState(t), Command: "pnpm dev", Port: 3000})

			var text string
			switch {
			case tt.action == "start":
				var pe *platform.PlatformError
				if !errors.As(err, &pe) {
					t.Fatalf("err = %v, want a refusal", err)
				}
				text = pe.Message + " " + pe.Suggestion
			case err != nil:
				t.Fatalf("status: %v", err)
			default:
				if result.Reason != reasonNoSupervisor {
					t.Errorf("reason = %q, want %q", result.Reason, reasonNoSupervisor)
				}
				text = result.Message
			}
			for _, want := range tt.want {
				if !strings.Contains(text, want) {
					t.Errorf("answer %q lacks %q", text, want)
				}
			}
			wantStarts := 0
			if tt.installed {
				wantStarts = 1
			}
			if c.SupervisorStarts != wantStarts {
				t.Errorf("supervisors started = %d, want %d (once per call, never retried in a loop)", c.SupervisorStarts, wantStarts)
			}
		})
	}
}

func TestLeaseDevServerChecks_NoSupervisor_SaysWhatALeaseNeeds(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		installed bool
		want      []string
	}{
		{name: "a container without zcp-devsup", installed: false, want: []string{"created before"}},
		{name: "installed, nothing runs it", installed: true, want: []string{"devpool-3", `zerops_dev_server action=status hostname="devpool-3"`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := &devservertest.Container{Installed: tt.installed, SupervisorVersion: "v9.300.0", Formats: []int{1}, Declaration: previewDeclaration}

			checks := leaseDevServerChecks(context.Background(), c, "devpool-3", "devpool", LeasePreviewProbe{})

			if len(checks) != 1 || checks[0].Name != "dev_servers" {
				t.Fatalf("checks = %+v, want one dev_servers note", checks)
			}
			for _, want := range tt.want {
				if !strings.Contains(checks[0].Detail, want) {
					t.Errorf("detail %q lacks %q", checks[0].Detail, want)
				}
			}
			// A lease's supervisor is never a matter of its run.start.
			if strings.Contains(checks[0].Detail, "run.start is not") {
				t.Errorf("detail %q blames run.start", checks[0].Detail)
			}
			// Verify reads; it starts nothing.
			if c.SupervisorStarts != 0 || sentWith(c, "zcp-devsup run") != 0 {
				t.Errorf("verify started a supervisor: %v", c.Sent())
			}
		})
	}
}

func TestVerifyLease_ReadsItsPoolsEntries(t *testing.T) {
	t.Parallel()
	// The repository's declaration holds every part's servers; the lease's
	// supervisor runs those naming its pool, so verify checks web, never hq.
	c := devservertest.NewSupervised(`{"version":1,"servers":[` +
		`{"name":"web","port":3000,"command":"pnpm dev","service":"devpool"},` +
		`{"name":"hq","port":8080,"command":"go run .","service":"hqpool"}]}`)
	lease := LeaseTargetInfo{Alias: "devpool-3", Pool: "devpool", ContainerHostname: "node-id-3.runtime.devpool.zerops", Branch: "feat-x"}

	result := VerifyLease(context.Background(), c, lease, "")

	var servers []string
	for _, check := range result.Checks {
		if check.Name == "dev_server" {
			servers = append(servers, check.Server)
		}
	}
	if len(servers) != 1 || servers[0] != "web" {
		t.Errorf("checked servers = %v, want web, devpool's one entry (checks %+v)", servers, result.Checks)
	}
}
