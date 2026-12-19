package ops

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
)

// SubdomainURLForPort is the subdomain address of one port of svc: Zerops
// gives every HTTP port its own address, so a caller names the port it
// reports. "" when the project has no subdomain host or the address is not
// known yet.
func SubdomainURLForPort(ctx context.Context, client platform.Client, projectID string, svc *platform.ServiceStack, port int) string {
	proj, err := client.GetProject(ctx, projectID)
	if err != nil || proj.SubdomainHost == "" {
		return ""
	}
	address, _ := subdomainURLForPort(ctx, client, proj.SubdomainHost, svc, port, nil)
	return address
}

// ProjectSubdomainHost is the project's subdomain host as an address is
// written with it, label and domain ("a012.prg1.zerops.app"). Zerops names
// some projects' host by its bare label ("8a"): the domain then comes from
// the address one of services advertises, and the label stays bare while
// none does.
func ProjectSubdomainHost(ctx context.Context, client platform.Client, subdomainHost string, services []platform.ServiceStack) string {
	if subdomainHost == "" || strings.Contains(subdomainHost, ".") {
		return subdomainHost
	}
	for _, svc := range services {
		if !svc.SubdomainAccess {
			continue
		}
		envs, err := client.GetServiceEnv(ctx, svc.ID)
		if err != nil {
			continue
		}
		for _, env := range envs {
			if domain := ParseSubdomainDomain(env.Content); env.Key == envKeyZeropsSubdomain && domain != "" {
				return subdomainHost + "." + domain
			}
		}
	}
	return subdomainHost
}

// SubdomainAddress is svc's subdomain address on port given the project's
// subdomain host as GetProject answers it: built from a full host, else read
// from the service's advertised list (a bare host prefix, or none). Port 0
// takes a single advertised address. "" while none is known.
func SubdomainAddress(ctx context.Context, client platform.Client, subdomainHost string, svc *platform.ServiceStack, port int) string {
	address, _ := subdomainURLForPort(ctx, client, subdomainHost, svc, port, nil)
	return address
}

// subdomainURLForPort is the public-address projection for a selected port.
// Full project hosts can be built without reading envs. Bare hosts and env-only
// discovery use the same platform URL-list projection. A missing cached key
// is refetched because the platform injects zeropsSubdomain asynchronously.
// err: that refetch failed, so the address is unread, never absent.
func subdomainURLForPort(ctx context.Context, client platform.Client, subdomainHost string, svc *platform.ServiceStack, port int, rawEnvs []platform.ServiceEnvVar) (string, error) {
	if built := BuildSubdomainURL(svc.Name, subdomainHost, port); built != "" {
		return built, nil
	}
	for _, env := range rawEnvs {
		if env.Key == envKeyZeropsSubdomain {
			return projectSubdomainURL(svc.Name, subdomainHost, port, env.Content), nil
		}
	}
	envs, err := client.GetServiceEnv(ctx, svc.ID)
	if err != nil {
		return "", fmt.Errorf("read %s's advertised addresses: %w", svc.Name, err)
	}
	for _, env := range envs {
		if env.Key == envKeyZeropsSubdomain {
			return projectSubdomainURL(svc.Name, subdomainHost, port, env.Content), nil
		}
	}
	return "", nil
}

// projectSubdomainURL projects an advertised list onto the selected HTTP port.
// Port 80 omits its suffix. A bare project prefix can still reconstruct a
// declared port during propagation from the domain of an advertised URL.
func projectSubdomainURL(hostname, subdomainHost string, port int, content string) string {
	urls := parseSubdomainURLs(content)
	for _, u := range urls {
		label, _, _ := strings.Cut(u.Hostname(), ".")
		prefix, matches := strings.CutPrefix(label, hostname+"-")
		if !matches || hostname == "" {
			continue
		}
		if port == 80 && !strings.Contains(prefix, "-") || port != 0 && port != 80 && strings.HasSuffix(prefix, "-"+strconv.Itoa(port)) {
			return u.String()
		}
	}
	if subdomainHost != "" {
		if domain := ParseSubdomainDomain(content); domain != "" {
			return BuildSubdomainURL(hostname, subdomainHost+"."+domain, port)
		}
	}
	// An env-only caller without port metadata can use a single advertised URL;
	// a list cannot truthfully select an endpoint without that context.
	if port == 0 && len(urls) == 1 {
		return urls[0].String()
	}
	return ""
}

// parseSubdomainURLs validates each newline-delimited address independently.
// No consumer receives the raw list as a URI or a domain suffix.
func parseSubdomainURLs(content string) []*url.URL {
	var urls []*url.URL
	for line := range strings.SplitSeq(content, "\n") {
		u, err := url.Parse(strings.TrimSpace(line))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
			continue
		}
		urls = append(urls, u)
	}
	return urls
}
