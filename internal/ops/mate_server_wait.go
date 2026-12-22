package ops

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/topology"
)

type copyStateSSH interface {
	ExecSSHStdio(context.Context, string, string, io.Reader, io.Writer, io.Writer) (int, error)
}

// copyServerState is one read-only snapshot or one held supervisor wait.
// The wait uses the SSH transport without ExecSSH's five-minute ceiling.
func copyServerState(ctx context.Context, ssh SSHDeployer, host string, after devsup.Status, servers map[string]devsup.Status) (devsup.Status, error) {
	cmd := "zcp-devsup ctl copy-state"
	if after != "" {
		cmd += " --after " + shellQuote(string(after))
	}
	if servers != nil {
		raw, err := json.Marshal(servers)
		if err != nil {
			return "", fmt.Errorf("encode copy wait server statuses: %w", err)
		}
		cmd += " --after-servers " + shellQuote(string(raw))
	}
	cmd += " --json"
	var output []byte
	if after == "" {
		readCtx, cancel := context.WithTimeout(ctx, devsupCtlTimeout)
		defer cancel()
		out, err := ssh.ExecSSH(readCtx, host, cmd)
		if err != nil {
			return "", fmt.Errorf("copy state snapshot: %w", err)
		}
		output = out
	} else {
		stream, ok := ssh.(copyStateSSH)
		if !ok {
			return "", fmt.Errorf("copy state wait: ssh transport cannot hold a wait")
		}
		var stdout, stderr bytes.Buffer
		code, err := stream.ExecSSHStdio(ctx, host, cmd, nil, &stdout, &stderr)
		if err != nil {
			return "", fmt.Errorf("copy state wait: %w", err)
		}
		if code != 0 {
			return "", fmt.Errorf("copy state wait: supervisor exited %d", code)
		}
		output = stdout.Bytes()
	}
	var answer struct {
		Status devsup.Status `json:"status"`
	}
	if err := json.Unmarshal(output, &answer); err != nil {
		return "", fmt.Errorf("copy state answer: %w", err)
	}
	switch answer.Status {
	case devsup.StatusStarting, devsup.StatusRunning, devsup.StatusStopped, devsup.StatusCrashed:
		return answer.Status, nil
	default:
		return "", fmt.Errorf("copy state answer: invalid status %q", answer.Status)
	}
}

func copyWaitAfter(state mate.CopyState) devsup.Status {
	switch state {
	case mate.CopyStarting:
		return devsup.StatusStarting
	case mate.CopyRunning:
		return devsup.StatusRunning
	case mate.CopyStopped:
		return devsup.StatusStopped
	case mate.CopyFailed:
		return devsup.StatusCrashed
	case mate.CopyParked, mate.CopyGone, mate.CopyUnknown:
		return ""
	default:
		return ""
	}
}

// ReportMateCopy records one supervisor snapshot. Its start time prevents an
// older read from replacing a later event. A supervisor without the copy-state
// verb is reported from the status ds read. A read that holds no status means
// link lost.
func ReportMateCopy(ctx context.Context, d LeaseDeps, statusPath string, target MateCopyTarget, ds *DevServers) error {
	return reportMateCopy(ctx, d, statusPath, target, ds, nil)
}

// ReportMateLeaseCopy is ReportMateCopy for a held lease's read, its servers
// (with their addresses, read before) stored in the same write as its state.
// A write that does not land leaves the copy as it was, unknown after a lost
// link, so the observer reads it again; never running with servers it could
// not store.
func ReportMateLeaseCopy(ctx context.Context, d LeaseDeps, statusPath string, target MateCopyTarget, ds *DevServers, servers []topology.DevServerState) error {
	return reportMateCopy(ctx, d, statusPath, target, ds, &mateCopyServerRead{servers, ds.ReadAt})
}

func reportMateCopy(ctx context.Context, d LeaseDeps, statusPath string, target MateCopyTarget, ds *DevServers, servers *mateCopyServerRead) error {
	at := d.now().UTC()
	event := mate.CopyEvent{Kind: mate.CopyLinkLost}
	var readErr error
	switch {
	case ds == nil:
	case ds.Supervisor.Supports(devsup.CapabilityCopyState):
		var status devsup.Status
		status, readErr = copyServerState(ctx, d.SSH, target.Hostname, "", nil)
		if readErr == nil {
			event = mate.CopyEvent{Kind: mate.CopyReport, Report: string(status)}
		}
	default:
		if status, ok := statusCopyReport(ds, cmp.Or(target.Pool, target.Hostname)); ok {
			event = mate.CopyEvent{Kind: mate.CopyReport, Report: string(status)}
		}
	}
	if err := storeMateCopyEvent(d.StateDir, statusPath, target, event, at, "", servers); err != nil {
		return fmt.Errorf("publish copy report: %w", err)
	}
	if readErr != nil {
		return fmt.Errorf("read copy report: %w", readErr)
	}
	return nil
}

// ReportUnsupervisedCopy records one look at classic dev service target,
// whose dev setup runs no supervisor (ds read with *NoSupervisorError): no
// supervisor writes its state, so its listeners report it
// (UnsupervisedServerStates), running while one holds an HTTP port beyond
// loopback and unknown otherwise, in one write with them as its dev servers.
// A platform read that failed reports the link lost and stores no servers.
func ReportUnsupervisedCopy(ctx context.Context, d LeaseDeps, statusPath string, target MateCopyTarget, ds *DevServers) error {
	servers, readErr := UnsupervisedServerStates(ctx, d.Client, d.ProjectID, ds)
	event := mate.CopyEvent{Kind: mate.CopyLinkLost}
	var read *mateCopyServerRead
	if readErr == nil {
		read = &mateCopyServerRead{servers: servers, at: ds.ReadAt}
		if len(servers) > 0 {
			event = mate.CopyEvent{Kind: mate.CopyReport, Report: string(devsup.StatusRunning)}
		}
	}
	if err := storeMateCopyEvent(d.StateDir, statusPath, target, event, d.now().UTC(), "", read); err != nil {
		return fmt.Errorf("publish unsupervised copy: %w", err)
	}
	if readErr != nil {
		return fmt.Errorf("read unsupervised copy: %w", readErr)
	}
	return nil
}

// ErrNoSupervisorWait is AwaitMateServer's answer for a classic dev service
// whose dev setup runs no supervisor: nothing there answers a wait, so its
// copy keeps its state until its next look (ReportUnsupervisedCopy).
var ErrNoSupervisorWait = errors.New("no supervisor runs the dev service: it holds no wait")

// statusCopyReport is the copy state in an older supervisor's status answer:
// the status of the preview server it runs for service, stopped where it
// declares none or has not taken it up. ok is false where ds holds no status
// or no readable declaration.
func statusCopyReport(ds *DevServers, service string) (devsup.Status, bool) {
	if ds.State.Format == 0 || ds.DeclarationErr != nil {
		return "", false
	}
	server, ok := ds.Declared.PreviewForPool(service)
	if !ok {
		return devsup.StatusStopped, true
	}
	state, ok := ds.State.Servers[server.Name]
	if !ok {
		return devsup.StatusStopped, true
	}
	return state.Status, true
}

// AwaitMateServer holds one wait for a copy and refreshes the server list
// when the supervisor answers. A lost connection writes unknown once. A
// supervisor without copy-state holds no wait; a classic dev service whose
// dev setup runs none answers ErrNoSupervisorWait and records nothing. If publishing fails, next
// carries the observation to wait from without retrying the failed write.
func AwaitMateServer(ctx context.Context, d LeaseDeps, statusPath, root string, target MateCopyTarget) (next MateCopyTarget, err error) {
	if target.Pool != "" {
		lease, ok, err := LeaseTargetChecked(ctx, d, target.Hostname, "observed")
		if err != nil {
			return next, recordLostCopy(ctx, d, statusPath, target, err)
		}
		if !ok || lease.AcquiredAt != target.AcquiredAt || lease.Branch != target.Branch {
			return next, nil
		}
		if lease.Parked {
			if err := StoreMateCopyEvent(d.StateDir, statusPath, target, mate.CopyEvent{Kind: mate.CopyPark}, d.now().UTC(), target.StateAt); err != nil {
				return next, fmt.Errorf("store parked copy: %w", err)
			}
			return next, nil
		}
	}
	ds, err := readDevServers(ctx, d.SSH, target.Hostname, root, d.now)
	var noSupervisor *NoSupervisorError
	if target.Pool == "" && errors.As(err, &noSupervisor) {
		return next, fmt.Errorf("copy wait on %s: %w", target.Hostname, ErrNoSupervisorWait)
	}
	if err != nil {
		return next, recordLostCopy(ctx, d, statusPath, target, err)
	}
	if !ds.Supervisor.Supports(devsup.CapabilityCopyState) {
		return next, nil
	}
	after := copyWaitAfter(target.State)
	if after == "" {
		return next, nil
	}
	var statuses map[string]devsup.Status
	if ds.Supervisor.Supports(devsup.CapabilityCopyServers) {
		statuses = map[string]devsup.Status{}
		if target.DevServers != nil {
			for _, server := range *target.DevServers {
				statuses[server.Name] = devsup.Status(server.Status)
			}
		}
	}
	status, err := copyServerState(ctx, d.SSH, target.Hostname, after, statuses)
	if err != nil {
		return next, recordLostCopy(ctx, d, statusPath, target, err)
	}
	at := d.now().UTC()
	read, err := readDevServers(ctx, d.SSH, target.Hostname, root, d.now)
	if err != nil {
		return next, recordLostCopy(ctx, d, statusPath, target, err)
	}
	read.Service = target.Pool
	servers := DevServerStates(ctx, d.Client, d.ProjectID, &DevServerResult{Hostname: target.Hostname, Pool: target.Pool, Read: read})
	event := mate.CopyEvent{Kind: mate.CopyReport, Report: string(status)}
	if err := storeMateCopyEvent(d.StateDir, statusPath, target, event, at, target.StateAt, &mateCopyServerRead{servers, read.ReadAt}); err != nil {
		next = target
		next.State, _ = mate.NextCopyState(target.State, event)
		next.DevServers = &servers
		return next, fmt.Errorf("store waited copy: %w", err)
	}
	return next, nil
}

func recordLostCopy(ctx context.Context, d LeaseDeps, statusPath string, target MateCopyTarget, cause error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("copy wait stopped: %w", err)
	}
	if err := StoreMateCopyEvent(d.StateDir, statusPath, target, mate.CopyEvent{Kind: mate.CopyLinkLost}, d.now().UTC(), target.StateAt); err != nil {
		return fmt.Errorf("store lost copy link: %w", err)
	}
	return fmt.Errorf("copy link: %w", cause)
}
