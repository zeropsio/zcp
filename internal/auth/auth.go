// Package auth resolves Zerops authentication from ZCP_API_KEY.
//
// # Layering exception — direct platform.Client access
//
// auth runs at process startup, BEFORE the engine and ops/ layer exist:
// the very purpose of this package is to produce the credentials those
// layers need. Calls into platform.Client (GetUserInfo, GetProject,
// ListProjects) for credential validation and project resolution are
// therefore intentional — there is no upstream wrapper for auth to defer
// to. Once auth has populated Info, the rest of the binary goes through
// ops/ as usual.
//
// Pin: any other package that needs platform.Client access for
// pre-engine reasons should document a similar exception here or in
// docs/spec-architecture.md, never silently bypass the layering.
package auth

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
	zruntime "github.com/zeropsio/zcp/internal/runtime"
)

const (
	defaultAPIHost = "api.app-prg1.zerops.io"
	defaultRegion  = "prg1"
)

// Info holds resolved authentication and project context.
type Info struct {
	// Key gives the key as its owner holds it now: asked at each use, so a
	// regenerated key is the one presented (liveKey).
	Key         func() string
	APIHost     string
	Region      string
	ClientID    string
	Email       string
	FullName    string
	ProjectID   string
	ProjectName string
}

// Resolve authenticates against Zerops and discovers the active project.
//
// The key comes from ZCP_API_KEY alone (AU-KEY). It is validated via
// client.GetUserInfo before the project is discovered.
//
// A transient answer (platform.IsTransient: the network, a timeout, the rate
// limit, Zerops' own 5xx) is asked again once after startupRetryWait, with
// one stderr line: a serve that fails here takes the zerops_* tools from its
// agent's whole conversation (AU-RETRY). A caller whose time ends before that
// is told at once, with no line: its second ask would never go out.
func Resolve(ctx context.Context, client platform.Client) (*Info, error) {
	return resolve(ctx, client, startupRetryWait, os.Stderr)
}

// startupRetryWait is the first step of the 10 s / 1 min / 5 min retry of a
// call to a service we do not own. Only that step fits: an agent gives its
// MCP server about 30 s to connect (Claude Code's default), and a serve still
// resolving after that is dropped as one that failed.
const startupRetryWait = 10 * time.Second

func endsWithin(ctx context.Context, wait time.Duration) bool {
	deadline, bounded := ctx.Deadline()
	return bounded && time.Until(deadline) <= wait
}

func resolve(ctx context.Context, client platform.Client, wait time.Duration, log io.Writer) (*Info, error) {
	creds, err := ResolveCredentials()
	if err != nil {
		return nil, err
	}

	userInfo, project, err := readIdentity(ctx, client)
	if err != nil && platform.IsTransient(err) && !endsWithin(ctx, wait) {
		fmt.Fprintf(log, "zcp: Zerops did not answer the start-up read (%v); asking again in %s\n", err, wait)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("start-up read: %w", ctx.Err())
		case <-timer.C:
		}
		userInfo, project, err = readIdentity(ctx, client)
		if err != nil {
			return nil, fmt.Errorf("start-up read, asked again after %s: %w", wait, err)
		}
	}
	if err != nil {
		return nil, err
	}
	client.BindOrg(project.ClientID)
	if bound, ok := client.(interface {
		BindProject(projectID, clientID string)
	}); ok {
		bound.BindProject(project.ID, project.ClientID)
	}

	return &Info{
		Key:         creds.Key,
		APIHost:     creds.APIHost,
		Region:      creds.Region,
		ClientID:    project.ClientID,
		Email:       userInfo.Email,
		FullName:    userInfo.FullName,
		ProjectID:   project.ID,
		ProjectName: project.Name,
	}, nil
}

// readIdentity validates the key (GetUserInfo) and discovers the project,
// both reads only, so the pair is safe to ask again. The client is bound to
// the org that owns the project afterwards: a token can belong to several
// orgs, and every clientId-filtered call (service, env, process searches)
// must target the project's.
func readIdentity(ctx context.Context, client platform.Client) (*platform.UserInfo, *platform.Project, error) {
	userInfo, err := client.GetUserInfo(ctx)
	if err != nil {
		return nil, nil, err
	}
	project, err := discoverProject(ctx, client, userInfo.Memberships)
	if err != nil {
		return nil, nil, err
	}
	return userInfo, project, nil
}

// Credentials holds raw connection info needed to create a platform client.
type Credentials struct {
	// Token is the key as it was when resolved, for a one-shot command.
	Token string
	// Key gives the key as its owner holds it now, for a long-lived client
	// (platform.NewKeyedZeropsClient).
	Key     func() string
	APIHost string
	Region  string
}

// ResolveCredentials reads the key and connection info from the environment
// without contacting the API. Use this to bootstrap a platform.Client before
// calling Resolve for full validation.
func ResolveCredentials() (*Credentials, error) {
	key := liveKey()
	if key == "" {
		return nil, platform.NewPlatformError(
			platform.ErrAuthRequired,
			"No authentication found: set ZCP_API_KEY",
			"Set ZCP_API_KEY to an access token with access to this one project only. For an agent, put it in the env block of its MCP config. zcp does not use a zcli login.",
		)
	}
	host, region := containerAPIDefaults()
	return &Credentials{
		Token:   key,
		Key:     liveKey,
		APIHost: envOrDefault("ZCP_API_HOST", host),
		Region:  envOrDefault("ZCP_REGION", region),
	}, nil
}

// liveKey reads ZCP_API_KEY from the container's live env store as it is now,
// falling back to the process environment off a container or when the store
// cannot be read: the platform rewrites the store a few seconds after the
// owner writes a regenerated key, and this process's environment never
// changes (docs/spec-mate.md §6.6). The store is read at each call.
func liveKey() string {
	return strings.TrimSpace(mate.LiveLookup(mate.LiveEnvStorePath)(hq.EnvKey))
}

// discoverProject finds the active project for the authenticated user.
//
// Identity before inference. The `projectId` the platform injects into every
// container is the project, whatever else the token can see. Only without it
// does this fall back to inferring identity from reach, which is a guess that
// happens to be right when a token holds exactly one project.
//
// That fallback was the only path in a container until 2026-09-06, and it
// broke the moment a Mate's token was widened to READ_ONLY on the rest of its
// group so the agent could see where its work ships to: two reachable projects,
// `ErrTokenMultiProject`, and every `zerops_*` tool refusing to operate on a
// perfectly healthy container. A container's identity is a fact the platform
// states; it was never a thing to count.
func discoverProject(ctx context.Context, client platform.Client, memberships []platform.ClientMembership) (*platform.Project, error) {
	// In a container the platform states which project this is.
	if injected := zruntime.Detect().ProjectID; injected != "" {
		proj, err := client.GetProject(ctx, injected)
		if err != nil {
			return nil, fmt.Errorf("get injected project: %w", err)
		}
		return proj, nil
	}

	// Otherwise list projects in every org the token belongs to and require
	// exactly one.
	projects, err := platform.ListProjectsInEveryOrg(ctx, client, memberships)
	if err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}

	switch len(projects) {
	case 0:
		return nil, platform.NewPlatformError(
			platform.ErrTokenNoProject,
			"Token has no project access",
			"Use a project-scoped token or grant project access",
		)
	case 1:
		return &projects[0], nil
	default:
		return nil, platform.NewPlatformError(
			platform.ErrTokenMultiProject,
			fmt.Sprintf("Token accesses %d projects; use project-scoped token", len(projects)),
			"Set ZCP_API_KEY to an access token with access to this one project only",
		)
	}
}

// envOrDefault returns the env var value or the fallback if empty.
func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// containerAPIDefaults derives the API host + region from the Zerops-injected
// `zeropsSubdomain` env var (a full service URL, e.g.
// https://svc-abcd-8080.app-tatami.zerops.dev), present only inside a Zerops
// container. It falls back to the production defaults when the var is absent
// or its host is unrecognized, so production, local dev, and any non-matching
// host stay byte-identical to the prior behavior. Explicit ZCP_API_HOST/
// ZCP_REGION still override this (handled by the caller via envOrDefault).
//
// Only internal/devel instances (`.zerops.dev`) need derivation: production
// (`.zerops.app`) already resolves to the correct default
// (api.app-prg1.zerops.io). A devel service subdomain mirrors its API host
// with the leading service label swapped for "api":
//
//	<svc>-<sub>-<port>.<region>.zerops.dev → api.<region>.zerops.dev
//
// Verified live: tatami subdomain `….app-tatami.zerops.dev` → API host
// `api.app-tatami.zerops.dev`. (Production's `.zerops.app` region label lacks
// the `app-` prefix its API host carries, so the same swap does NOT hold there
// — hence the devel-only scope.)
func containerAPIDefaults() (apiHost, region string) {
	return containerAPIDefaultsFrom(os.Getenv)
}

// containerAPIDefaultsFrom is containerAPIDefaults over a given environment.
func containerAPIDefaultsFrom(getenv func(string) string) (apiHost, region string) {
	raw := strings.TrimSpace(getenv("zeropsSubdomain"))
	if raw == "" {
		return defaultAPIHost, defaultRegion
	}
	host := raw
	if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
		host = u.Hostname()
	}

	const develBase = ".zerops.dev"
	if !strings.HasSuffix(host, develBase) {
		return defaultAPIHost, defaultRegion
	}
	// rest is "<region>.zerops.dev" after dropping the leading service label.
	_, rest, found := strings.Cut(host, ".")
	region = strings.TrimSuffix(rest, develBase)
	if !found || region == "" || strings.Contains(region, ".") {
		return defaultAPIHost, defaultRegion
	}
	return "api." + rest, region
}
