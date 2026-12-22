package ops

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// observe records a later supervisor answer of the same call.
func (ds *DevServers) observe(st devsup.State) {
	ds.State = st
	ds.ReadAt = time.Now()
}

// DevServerStates projects a call's read of a dev service's dev servers onto
// the envelope's devServers[] (docs/spec-mate.md §2.8a.3): every server the
// supervisor reports, declared ones in declaration order, with its status
// verbatim, its port's public URL while the service's subdomain serves that
// port, and — for the server result reports — this call's probe of it.
func DevServerStates(ctx context.Context, client platform.Client, projectID string, result *DevServerResult) []topology.DevServerState {
	ds := result.Read
	if ds == nil {
		return nil
	}
	urls, urlsErr := devServerPublicURLs(ctx, client, projectID, ds)
	type preview struct {
		url    string
		unread bool
	}
	previews := map[int]preview{}
	previewOf := func(port int) preview {
		if port == result.PreviewPort && result.PreviewURL != "" {
			return preview{url: result.PreviewURL} // built by the caller, who has just enabled the subdomain
		}
		if _, ok := previews[port]; !ok {
			url, err := leasePreviewAddress(ctx, client, projectID, result.Pool, port, !result.subdomainOn)
			previews[port] = preview{url: url, unread: err != nil}
		}
		return previews[port]
	}
	reported := result.Name
	if reported == "" {
		reported = result.Hostname
	}
	names := make([]string, 0, len(ds.State.Servers))
	for _, s := range ds.Servers() {
		if _, ok := ds.State.Servers[s.Name]; ok {
			names = append(names, s.Name)
		}
	}
	var extra []string
	for name := range ds.State.Servers {
		if !slices.Contains(names, name) {
			extra = append(extra, name)
		}
	}
	slices.Sort(extra)
	names = append(names, extra...)

	out := make([]topology.DevServerState, 0, len(names))
	for _, name := range names {
		st := ds.State.Servers[name]
		declared, _ := ds.Server(name)
		entry := topology.DevServerState{
			Name:      name,
			Port:      max(declared.Port, st.Port),
			URL:       urls[max(declared.Port, st.Port)],
			URLUnread: urlsErr != nil,
			Status:    string(st.Status),
			ReadAt:    ds.ReadAt.UTC(),
		}
		if result.Pool != "" && st.PreviewPort > 0 {
			// A lease's server is public on its preview port, at its pool's
			// subdomain; the alias is no service to look the address up by.
			address := previewOf(st.PreviewPort)
			entry.URL, entry.URLUnread = address.url, address.unread
		}
		if name == reported && result.HealthPath != "" {
			entry.Verify = &topology.DevServerProbe{OK: result.HealthOK, HTTPStatus: result.HealthStatus, At: ds.ReadAt.UTC()}
		}
		if e := st.Exit; e != nil {
			exit := &topology.DevServerExit{Signal: e.Signal, At: e.At.UTC(), OutOfMemory: e.OutOfMemory}
			if e.Signal == "" {
				code := e.Code
				exit.Code = &code
			}
			entry.LastExit = exit
		}
		out = append(out, entry)
	}
	return out
}

// devServerPublicURLs maps each declared port to its public subdomain URL —
// while the subdomain is on, the port has HTTP support, and its listener
// can be reached outside loopback. err says a read it needs failed, so the
// addresses are unknown rather than absent.
func devServerPublicURLs(ctx context.Context, client platform.Client, projectID string, ds *DevServers) (map[int]string, error) {
	if client == nil {
		return nil, errNoPlatformClient
	}
	services, err := client.ListServices(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("list services: %w", err)
	}
	urls := map[int]string{}
	svc := findServiceByHostname(services, ds.Hostname)
	if svc == nil || !svc.SubdomainAccess {
		return urls, nil
	}
	proj, err := client.GetProject(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("read project: %w", err)
	}
	if proj.SubdomainHost == "" {
		return urls, nil
	}
	for _, s := range ds.Servers() {
		if s.Port == 0 || ds.LoopbackOnly[s.Port] || !slices.ContainsFunc(svc.Ports, func(p platform.Port) bool { return p.Port == s.Port && (p.HTTPSupport || IsHTTPScheme(p)) }) {
			continue
		}
		u, err := subdomainURLForPort(ctx, client, proj.SubdomainHost, svc, s.Port, nil)
		if err != nil {
			return nil, err
		}
		if u != "" {
			urls[s.Port] = u
		}
	}
	return urls, nil
}

// UnsupervisedServerStates are the dev servers of a dev service whose dev
// setup runs no supervisor (ds read with *NoSupervisorError), from its
// listeners alone (docs/spec-mate.md §1.0a): one entry, running, per HTTP
// port of the service a listener holds beyond loopback, named after the
// service (`<hostname>:<port>` when several), with the port's public URL
// while the subdomain serves it; none when no such port listens. err says a
// platform read failed, so which ports are routed is unknown.
func UnsupervisedServerStates(ctx context.Context, client platform.Client, projectID string, ds *DevServers) ([]topology.DevServerState, error) {
	if client == nil {
		return nil, errNoPlatformClient
	}
	services, err := client.ListServices(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("list services: %w", err)
	}
	svc := findServiceByHostname(services, ds.Hostname)
	var ports []int
	if svc != nil {
		for _, p := range svc.Ports {
			if IsHTTPPort(p) && ds.Reachable[p.Port] && !slices.Contains(ports, p.Port) {
				ports = append(ports, p.Port)
			}
		}
	}
	slices.Sort(ports)
	subdomainHost := ""
	if len(ports) > 0 && svc.SubdomainAccess {
		proj, err := client.GetProject(ctx, projectID)
		if err != nil {
			return nil, fmt.Errorf("read project: %w", err)
		}
		subdomainHost = proj.SubdomainHost
	}
	out := make([]topology.DevServerState, 0, len(ports))
	for _, port := range ports {
		entry := topology.DevServerState{Name: ds.Hostname, Port: port, Status: string(devsup.StatusRunning), ReadAt: ds.ReadAt.UTC()}
		if len(ports) > 1 {
			entry.Name = fmt.Sprintf("%s:%d", ds.Hostname, port)
		}
		if subdomainHost != "" {
			if entry.URL, err = subdomainURLForPort(ctx, client, subdomainHost, svc, port, nil); err != nil {
				return nil, err
			}
		}
		out = append(out, entry)
	}
	return out, nil
}

var errNoPlatformClient = errors.New("no platform client")

// LeasePreviewURL is a lease's public address: the pool's subdomain on the
// lease's preview port (docs/spec-mate.md §2.8a.1 previewPortBase). The pool,
// not the lease alias, is the service that has the subdomain. It is "" while
// the pool's subdomain is off or the pool does not declare port, and for a
// lease with no preview port. A declared port is enough: port is the lease's
// preview port — previewPortBase + its container's stable number, a port of
// the declaration's preview range — and a pool reports its ports without
// httpSupport while its subdomain is off and for a while after it went on
// (the flag follows the subdomain, docs/spec-workflows.md §8 PS-17).
func LeasePreviewURL(ctx context.Context, client platform.Client, projectID, pool string, port int) string {
	return leasePreviewURL(ctx, client, projectID, pool, port, true)
}

// leasePreviewURL builds the address from the pool's REST-authoritative
// detail. requireOn false trusts a caller that has just enabled the subdomain
// (the flag takes a moment to show).
func leasePreviewURL(ctx context.Context, client platform.Client, projectID, pool string, port int, requireOn bool) string {
	url, _ := leasePreviewAddress(ctx, client, projectID, pool, port, requireOn)
	return url
}

// leasePreviewAddress is leasePreviewURL with why it is "": err when a read
// it needs failed, so the address is unknown rather than absent.
func leasePreviewAddress(ctx context.Context, client platform.Client, projectID, pool string, port int, requireOn bool) (string, error) {
	if port <= 0 {
		return "", nil
	}
	if client == nil {
		return "", errNoPlatformClient
	}
	services, err := client.ListServices(ctx, projectID)
	if err != nil {
		return "", fmt.Errorf("list services: %w", err)
	}
	svc := findServiceByHostname(services, pool)
	if svc == nil {
		return "", nil
	}
	detail, err := client.GetService(ctx, svc.ID)
	if err != nil {
		return "", fmt.Errorf("read pool %s: %w", pool, err)
	}
	if requireOn && !detail.SubdomainAccess {
		return "", nil
	}
	if !slices.ContainsFunc(detail.Ports, func(p platform.Port) bool { return p.Port == port }) {
		return "", nil
	}
	proj, err := client.GetProject(ctx, projectID)
	if err != nil {
		return "", fmt.Errorf("read project: %w", err)
	}
	if proj.SubdomainHost == "" {
		return "", nil
	}
	return subdomainURLForPort(ctx, client, proj.SubdomainHost, svc, port, nil)
}
