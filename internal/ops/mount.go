package ops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
)

const mountBase = "/var/www"

// Mounter abstracts filesystem mount operations for testing.
type Mounter interface {
	CheckMount(ctx context.Context, path string) (platform.MountState, error)
	Mount(ctx context.Context, hostname, localPath string) error
	Unmount(ctx context.Context, hostname, path string) error
	ForceUnmount(ctx context.Context, hostname, path string) error
	IsWritable(ctx context.Context, path string) (bool, error)
	ListMountDirs(ctx context.Context, basePath string) ([]string, error)
	HasUnit(ctx context.Context, hostname string) (bool, error)
	CleanupUnit(ctx context.Context, hostname string) error
}

// MountResult is the result of a mount or unmount operation.
type MountResult struct {
	Status    string `json:"status"`
	Hostname  string `json:"hostname"`
	MountPath string `json:"mountPath"`
	Writable  bool   `json:"writable,omitempty"`
	Message   string `json:"message"`
}

// MountStatusResult is the result of a status query.
type MountStatusResult struct {
	Mounts []MountInfo `json:"mounts"`
}

// MountInfo describes the mount state of a single service.
type MountInfo struct {
	Hostname  string `json:"hostname"`
	MountPath string `json:"mountPath"`
	Mounted   bool   `json:"mounted"`
	Stale     bool   `json:"stale,omitempty"`
	Pending   bool   `json:"pending,omitempty"`
	Writable  bool   `json:"writable,omitempty"`
	Orphan    bool   `json:"orphan,omitempty"`
	Lease     bool   `json:"lease,omitempty"`
	Message   string `json:"message,omitempty"`
}

// MountService mounts a service's /var/www via SSHFS. Idempotent. The name
// is looked up as a service whatever its shape: one no service has is refused
// before sshfs runs. A lease's container is mounted through MountLease.
func MountService(
	ctx context.Context,
	client platform.Client,
	projectID string,
	mounter Mounter,
	hostname string,
) (*MountResult, error) {
	if hostname == "" {
		return nil, platform.NewPlatformError(
			platform.ErrServiceRequired,
			"Service hostname is required",
			"Provide serviceHostname parameter",
		)
	}
	if err := platform.ValidateMountName(hostname); err != nil {
		return nil, err
	}
	services, err := client.ListServicesDirect(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("list services: %w", err)
	}
	if _, err := FindUserVisibleService(services, hostname); err != nil {
		return nil, err
	}
	return mountDir(ctx, mounter, hostname)
}

// MountLease mounts a lease's container at /var/www/<alias> via SSHFS.
// Idempotent. A lease is not a service, so nothing is looked up: the caller
// holds zcp's record of the lease, whose orchestrator vouched for the
// container (docs/spec-workflows.md §8 DP-2) — a name's shape alone never
// makes it a lease.
func MountLease(ctx context.Context, mounter Mounter, alias string) (*MountResult, error) {
	if err := platform.ValidateLeaseAlias(alias); err != nil {
		return nil, err
	}
	return mountDir(ctx, mounter, alias)
}

// mountDir mounts hostname — a service or a lease alias, already resolved —
// at /var/www/<hostname>, clearing a stale mount or an orphan unit first.
func mountDir(ctx context.Context, mounter Mounter, hostname string) (*MountResult, error) {
	mountPath := filepath.Join(mountBase, hostname)

	state, err := mounter.CheckMount(ctx, mountPath)
	if err != nil {
		return nil, platform.NewPlatformError(
			platform.ErrMountFailed,
			fmt.Sprintf("Failed to check mount status for %s: %v", hostname, err),
			"Check if the service is accessible",
		)
	}

	switch state {
	case platform.MountStateActive:
		writable, wErr := mounter.IsWritable(ctx, mountPath)
		return &MountResult{
			Status:    "ALREADY_MOUNTED",
			Hostname:  hostname,
			MountPath: mountPath,
			Writable:  writable,
			Message:   fmt.Sprintf("Service %s is already mounted at %s%s", hostname, mountPath, writeCheckNote(wErr)),
		}, nil

	case platform.MountStateStale:
		if err := mounter.ForceUnmount(ctx, hostname, mountPath); err != nil {
			return nil, platform.NewPlatformError(
				platform.ErrMountFailed,
				fmt.Sprintf("Failed to clear stale mount for %s: %v", hostname, err),
				"Try: sudo zsc unit remove sshfs-"+hostname+" (a fusermount alone is undone: the unit restarts sshfs), then fusermount -uz "+mountPath+" if it is still mounted",
			)
		}
		removeMountDir(hostname, mountPath)

	case platform.MountStateNotMounted:
		// Clean up orphan unit if present, before creating a new mount.
		hasUnit, err := mounter.HasUnit(ctx, hostname)
		if err != nil {
			return nil, fmt.Errorf("check mount unit for %s: %w", hostname, err)
		}
		if hasUnit {
			if err := mounter.CleanupUnit(ctx, hostname); err != nil {
				return nil, fmt.Errorf("clean mount unit for %s: %w", hostname, err)
			}
			removeMountDir(hostname, mountPath)
		}
	}

	if err := mounter.Mount(ctx, hostname, mountPath); err != nil {
		return nil, &platform.PlatformError{
			Code:       platform.ErrMountFailed,
			Message:    fmt.Sprintf("Failed to mount %s%s: %v", hostname, platform.ClassOf(err).Note(), err),
			Suggestion: "The cause above is the last state zcp saw and the tail of the sshfs unit's log, which may hold only systemd's own lines. Check that the service is ACTIVE (zerops_discover) and that its sshIsolation admits this service.",
			Diagnostic: err.Error(),
			Cause:      err,
		}
	}

	writable, wErr := mounter.IsWritable(ctx, mountPath)
	return &MountResult{
		Status:    "MOUNTED",
		Hostname:  hostname,
		MountPath: mountPath,
		Writable:  writable,
		Message:   fmt.Sprintf("Mounted %s at %s%s", hostname, mountPath, writeCheckNote(wErr)),
	}, nil
}

// writeCheckNote states a write probe that failed, so writable=false is never
// read as a read-only mount when the probe itself did not answer.
func writeCheckNote(err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprintf("; the write check failed%s: %v", platform.ClassOf(err).Note(), err)
}

// UnmountService unmounts a service's SSHFS mount. Idempotent.
func UnmountService(
	ctx context.Context,
	client platform.Client,
	projectID string,
	mounter Mounter,
	hostname string,
) (*MountResult, error) {
	if hostname == "" {
		return nil, platform.NewPlatformError(
			platform.ErrServiceRequired,
			"Service hostname is required",
			"Provide serviceHostname parameter",
		)
	}
	if err := platform.ValidateMountName(hostname); err != nil {
		return nil, err
	}

	mountPath := filepath.Join(mountBase, hostname)

	// Check mount state FIRST, before API call.
	state, err := mounter.CheckMount(ctx, mountPath)
	if err != nil {
		// A mount whose path cannot be read (a deleted service's sshfs
		// answers "Input/output error") is still removed when asked: its
		// unit goes, then a lazy unmount, as for a stale one.
		if forceErr := mounter.ForceUnmount(ctx, hostname, mountPath); forceErr != nil {
			return nil, &platform.PlatformError{
				Code:       platform.ErrUnmountFailed,
				Message:    fmt.Sprintf("Failed to unmount %s, whose mount could not be read (%v): %v", hostname, err, forceErr),
				Suggestion: "Try: sudo zsc unit remove sshfs-" + hostname + ", then fusermount -uz " + mountPath + " if it is still mounted",
				Cause:      forceErr,
			}
		}
		removeMountDir(hostname, mountPath)
		return &MountResult{
			Status:    "UNMOUNTED",
			Hostname:  hostname,
			MountPath: mountPath,
			Message:   fmt.Sprintf("Force unmounted %s from %s; its mount could not be read: %v", hostname, mountPath, err),
		}, nil
	}

	if state == platform.MountStateNotMounted {
		// Check for orphan systemd unit (unit exists but no FUSE mount).
		hasUnit, err := mounter.HasUnit(ctx, hostname)
		if err != nil {
			return nil, fmt.Errorf("check mount unit for %s: %w", hostname, err)
		}
		if hasUnit {
			if err := mounter.CleanupUnit(ctx, hostname); err != nil {
				return nil, platform.NewPlatformError(
					platform.ErrUnmountFailed,
					fmt.Sprintf("Failed to clean up orphan unit for %s: %v", hostname, err),
					"Try: sudo zsc unit remove sshfs-"+hostname,
				)
			}
			removeMountDir(hostname, mountPath)
			return &MountResult{
				Status:    "UNIT_CLEANED",
				Hostname:  hostname,
				MountPath: mountPath,
				Message:   fmt.Sprintf("Cleaned up orphan systemd unit for %s (no FUSE mount was active)", hostname),
			}, nil
		}
		return &MountResult{
			Status:    "NOT_MOUNTED",
			Hostname:  hostname,
			MountPath: mountPath,
			Message:   fmt.Sprintf("Service %s is not mounted", hostname),
		}, nil
	}

	// Stale mount — force unmount directly (service may be deleted).
	if state == platform.MountStateStale {
		if err := mounter.ForceUnmount(ctx, hostname, mountPath); err != nil {
			return nil, platform.NewPlatformError(
				platform.ErrUnmountFailed,
				fmt.Sprintf("Failed to force unmount stale %s: %v", hostname, err),
				"Try: sudo zsc unit remove sshfs-"+hostname+" (a fusermount alone is undone: the unit restarts sshfs), then fusermount -uz "+mountPath+" if it is still mounted",
			)
		}
		removeMountDir(hostname, mountPath)
		return &MountResult{
			Status:    "UNMOUNTED",
			Hostname:  hostname,
			MountPath: mountPath,
			Message:   fmt.Sprintf("Force unmounted stale %s from %s", hostname, mountPath),
		}, nil
	}

	// Active mount — try API lookup, fall back to force unmount if service deleted.
	// A lease alias is not a service, so it is never looked up (and never
	// mistaken for a deleted one).
	var resolveErr error
	if !isLeaseAlias(hostname) {
		services, err := client.ListServicesDirect(ctx, projectID)
		if err != nil {
			return nil, fmt.Errorf("list services: %w", err)
		}
		_, resolveErr = FindService(services, hostname)
	}
	if resolveErr != nil {
		// Service deleted but mount still active — force unmount.
		var pe *platform.PlatformError
		if errors.As(resolveErr, &pe) && pe.Code == platform.ErrServiceNotFound {
			if err := mounter.ForceUnmount(ctx, hostname, mountPath); err != nil {
				return nil, platform.NewPlatformError(
					platform.ErrUnmountFailed,
					fmt.Sprintf("Failed to force unmount %s: %v", hostname, err),
					"Try: sudo zsc unit remove sshfs-"+hostname+" (a fusermount alone is undone: the unit restarts sshfs), then fusermount -uz "+mountPath+" if it is still mounted",
				)
			}
			removeMountDir(hostname, mountPath)
			return &MountResult{
				Status:    "UNMOUNTED",
				Hostname:  hostname,
				MountPath: mountPath,
				Message:   fmt.Sprintf("Force unmounted %s (service deleted) from %s", hostname, mountPath),
			}, nil
		}
		return nil, resolveErr
	}

	if err := mounter.Unmount(ctx, hostname, mountPath); err != nil {
		return nil, platform.NewPlatformError(
			platform.ErrUnmountFailed,
			fmt.Sprintf("Failed to unmount %s: %v", hostname, err),
			"Try fusermount -u manually",
		)
	}

	removeMountDir(hostname, mountPath)
	return &MountResult{
		Status:    "UNMOUNTED",
		Hostname:  hostname,
		MountPath: mountPath,
		Message:   fmt.Sprintf("Unmounted %s from %s", hostname, mountPath),
	}, nil
}

// MountStatus reports mount status for one or all services.
func MountStatus(
	ctx context.Context,
	client platform.Client,
	projectID string,
	mounter Mounter,
	hostname string,
) (*MountStatusResult, error) {
	services, err := client.ListServicesDirect(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("list services: %w", err)
	}

	if hostname != "" {
		if err := platform.ValidateMountName(hostname); err != nil {
			return nil, err
		}
		if isLeaseAlias(hostname) {
			info, err := leaseMountInfo(ctx, mounter, hostname)
			if err != nil {
				return nil, err
			}
			return &MountStatusResult{Mounts: []MountInfo{info}}, nil
		}
		svc, err := FindService(services, hostname)
		if err != nil {
			return nil, err
		}
		info, err := checkMountInfo(ctx, mounter, svc.Name, false, true)
		if err != nil {
			return nil, err
		}
		return &MountStatusResult{Mounts: []MountInfo{info}}, nil
	}

	serviceNames := make(map[string]bool, len(services))
	mounts := make([]MountInfo, 0, len(services))
	for _, svc := range services {
		serviceNames[svc.Name] = true
		info, err := checkMountInfo(ctx, mounter, svc.Name, false, true)
		if err != nil {
			return nil, err
		}
		mounts = append(mounts, info)
	}

	// Detect orphan mount directories from deleted services.
	// Only report dirs that are actual SSHFS mounts (active or stale).
	// Plain directories (e.g. .claude, .zcp) are silently skipped.
	dirs, err := mounter.ListMountDirs(ctx, mountBase)
	if err != nil {
		return nil, fmt.Errorf("list mount directories: %w", err)
	}
	for _, dir := range dirs {
		if isLeaseAlias(dir) {
			// A lease mount, not a deleted service's leftover.
			info, err := leaseMountInfo(ctx, mounter, dir)
			if err != nil {
				return nil, err
			}
			if info.Mounted || info.Stale || info.Pending {
				mounts = append(mounts, info)
			}
			continue
		}
		if !serviceNames[dir] {
			info, err := checkMountInfo(ctx, mounter, dir, true, true)
			if err != nil {
				return nil, err
			}
			if info.Mounted || info.Stale || info.Pending {
				mounts = append(mounts, info)
			}
		}
	}

	return &MountStatusResult{Mounts: mounts}, nil
}

// removeMountDir removes an unmounted service's directory. A lease alias's
// directory stays, empty: an agent's shell whose working directory it was
// (a Bash tool keeps one) still runs its next command after a release, which
// with the directory gone it refuses, as a customer's did on cd into the next
// lease (2026-12-13). Mount reuses the empty directory.
func removeMountDir(hostname, mountPath string) {
	if keepsMountDir(hostname) {
		return
	}
	_ = os.Remove(mountPath)
}

// keepsMountDir reports whether an unmount keeps hostname's directory: a
// lease alias's, which an agent's shell may stand in.
func keepsMountDir(hostname string) bool { return isLeaseAlias(hostname) }

// isLeaseAlias reports whether name is a dev-pool lease alias. An alias carries
// a hyphen, which no platform hostname may, so it never names a service.
func isLeaseAlias(name string) bool { return platform.ValidateLeaseAlias(name) == nil }

// leaseMountInfo is the mount state of a lease's directory. It is never an
// orphan; the lease's own state (held, lost, unmounted) is zerops_lease's.
// It writes no probe file through the mount: sshfs reconnects to the
// container's hostname, which a lease that ended outside zcp hands to the
// pool's next holder, and a status asks no orchestrator whose it is (DP-2).
func leaseMountInfo(ctx context.Context, mounter Mounter, alias string) (MountInfo, error) {
	info, err := checkMountInfo(ctx, mounter, alias, false, false)
	if err != nil {
		return MountInfo{}, err
	}
	info.Lease = true
	lease := "Lease mount; zerops_lease action=status reports the lease's state."
	if info.Message != "" {
		lease += " " + info.Message
	}
	info.Message = lease
	return info, nil
}

// checkMountInfo is the mount state of /var/www/<hostname>; probe writes a
// probe file through an active mount to tell it writable.
func checkMountInfo(ctx context.Context, mounter Mounter, hostname string, orphan, probe bool) (MountInfo, error) {
	mountPath := filepath.Join(mountBase, hostname)
	info := MountInfo{
		Hostname:  hostname,
		MountPath: mountPath,
		Orphan:    orphan,
	}
	state, err := mounter.CheckMount(ctx, mountPath)
	if err != nil {
		return MountInfo{}, fmt.Errorf("check mount for %s: %w", hostname, err)
	}
	switch state {
	case platform.MountStateActive:
		info.Mounted = true
		if probe {
			var wErr error
			info.Writable, wErr = mounter.IsWritable(ctx, mountPath)
			info.Message = strings.TrimPrefix(writeCheckNote(wErr), "; ")
		}
	case platform.MountStateStale:
		info.Stale = true
		if orphan {
			info.Message = "Service was deleted but mount is stale. Use unmount to clean up."
		} else {
			info.Message = "Mount is stale (transport disconnected). Will auto-reconnect when service is running. If service is stopped, start it first."
		}
	case platform.MountStateNotMounted:
		// Check for orphan systemd unit (unit exists but FUSE never connected).
		hasUnit, err := mounter.HasUnit(ctx, hostname)
		if err != nil {
			return MountInfo{}, fmt.Errorf("check mount unit for %s: %w", hostname, err)
		}
		if hasUnit {
			info.Pending = true
			if orphan {
				info.Message = "Orphan systemd unit exists but FUSE mount never connected. Use unmount to clean up."
			} else {
				info.Message = "Systemd unit exists but FUSE mount is not active. Use unmount to clean up, or mount to recreate."
			}
		}
	}
	return info, nil
}
