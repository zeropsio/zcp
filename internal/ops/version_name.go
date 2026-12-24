package ops

import (
	"context"
	"errors"
	"fmt"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// ErrVersionNotNamed is a version Zerops's name search, which lags, does not hold.
var ErrVersionNotNamed = errors.New("not yet in the name search")

// NamedVersion is a service's version: its id, the name its deploy gave it, ""
// for none, and the commit a commit deploy named it for, "" for every other.
type NamedVersion struct{ ID, Name, Commit string }

// VersionNames names one service's versions, which its version list does not.
// A name comes from the first read that holds it: the service's own, of the
// version it runs, unless a newer one builds or failed to deploy; the
// project's processes, while Zerops still lists one of the version; and the
// name search. The search's delay harms nobody: a version whose processes are
// no longer listed was named long before, and one the search does not hold yet
// is an error, never a version without a name.
type VersionNames struct {
	client               platform.Client
	projectID, serviceID string
	names                map[string]string
	searched             bool
	unread               error // why the search did not answer
}

// NewVersionNames is svc's versions as svc's own read and processes name them.
func NewVersionNames(client platform.Client, projectID string, svc *platform.ServiceStack, processes []platform.Process) *VersionNames {
	names := ProcessVersionNames(processes)
	if active := svc.ActiveAppVersion; active != nil && active.Name != nil {
		names[active.ID] = *active.Name
	}
	return &VersionNames{client: client, projectID: projectID, serviceID: svc.ID, names: names}
}

// Listed is the version id when a read made so far names it.
func (v *VersionNames) Listed(id string) (NamedVersion, bool) {
	name, ok := v.names[id]
	return NamedVersion{ID: id, Name: name, Commit: topology.AppVersionCommit(name)}, ok
}

// Of is the version id, asking the name search once for all of the service's
// versions when no other read names it.
func (v *VersionNames) Of(ctx context.Context, id string) (NamedVersion, error) {
	version, ok := v.Listed(id)
	if ok {
		return version, nil
	}
	if !v.searched {
		names, err := v.client.ListServiceAppVersionNames(ctx, v.projectID, v.serviceID)
		v.searched, v.unread = true, err
		for id, name := range names {
			if _, ok := v.names[id]; !ok {
				v.names[id] = name
			}
		}
		version, ok = v.Listed(id)
	}
	switch {
	case ok:
		return version, nil
	case v.unread != nil:
		return version, fmt.Errorf("read version names: %w", v.unread)
	}
	return version, fmt.Errorf("version %s is %w", id, ErrVersionNotNamed)
}

// RunningVersion is the version svc runs, with its commit: the one answer to
// which commit a service runs. It is zero when svc runs none.
func RunningVersion(ctx context.Context, client platform.Client, projectID string, svc *platform.ServiceStack) (NamedVersion, error) {
	active := svc.ActiveAppVersion
	if active == nil {
		return NamedVersion{}, nil
	}
	var processes []platform.Process
	if active.Name == nil {
		var err error
		if processes, err = client.GetProjectProcessesDirect(ctx, projectID); err != nil {
			return NamedVersion{ID: active.ID}, fmt.Errorf("read builds: %w", err)
		}
	}
	return NewVersionNames(client, projectID, svc, processes).Of(ctx, active.ID)
}

// ProcessVersionNames is the name of each version a process of the project
// carries, by the version's id.
func ProcessVersionNames(processes []platform.Process) map[string]string {
	names := map[string]string{}
	for _, process := range processes {
		if version := process.AppVersion; version != nil && version.Name != "" {
			names[version.ID] = version.Name
		}
	}
	return names
}
