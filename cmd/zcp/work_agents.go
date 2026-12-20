package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/zeropsio/zcp/internal/auth"
	zcpinit "github.com/zeropsio/zcp/internal/init"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/server"
)

// workAgentsTimeout bounds the identity read the release-start refresh makes:
// one start-up read and its one retry (auth.Resolve).
const workAgentsTimeout = 3 * time.Minute

// agentsZCP is the zcp the Mate's agents start: the release loader points it
// at a zcp when it commits that zcp.
const agentsZCP = "/usr/local/bin/zcp"

// workAgentsRetry is the wait before the one retry of a transient project read.
const workAgentsRetry = 10 * time.Second

// workAgents is what the release-start refresh reads: the Mate's runtime as
// serve detects it, whether it is the Chief, and the project's name as serve
// resolves it.
type workAgents struct {
	rt runtime.Info
	// committed waits until the agents' zcp is this zcp: the loader starts a
	// candidate's zcp work before it commits the candidate, and a rules file
	// written then would be rewritten back by an old serve.
	committed func(context.Context) bool
	// agentConfig writes the agents' zcp server entries, the part of zcp
	// init's adapter step a running Mate takes (zcpinit.RunAgentAdapters).
	agentConfig func(runtime.Info)
	chief       func() (bool, error)
	projectName func(context.Context) (string, error)
	logger      *slog.Logger
}

// refreshAgentsAtWork rewrites the agents' zcp server entries and the managed
// block of the Mate's AGENTS.md and its CLAUDE.md wrapper as
// zcp-work.service starts, which the release loader does with every zcp it
// commits: the configuration an agent starts with and the instructions it
// loads before its serve starts are the release's, and what a person or an
// agent wrote outside zcp's keys and the ZCP markers stays as it is. It renders what serve renders: the Chief's
// org block, or the project's block with its name and zcp's version. Without
// the name it writes nothing, so serve's own refresh is the only writer then.
func refreshAgentsAtWork(ctx context.Context, d workAgents) {
	rt := d.rt
	if !rt.MateEnabled {
		return
	}
	if !d.committed(ctx) {
		d.logger.Warn("agent context refresh at release start skipped: this zcp is not the committed one")
		return
	}
	d.agentConfig(rt)
	chief, err := d.chief()
	if err != nil {
		d.logger.Warn("agent context refresh at release start skipped: Chief or not unknown", "err", err)
		return
	}
	if chief {
		rt.Chief = true
		server.RefreshAgentContext(rt, d.logger)
		return
	}
	name, err := d.projectName(ctx)
	if err != nil {
		d.logger.Warn("agent context refresh at release start skipped: no project name", "err", err)
		return
	}
	rt.ProjectName = name
	rt.ZCPVersion = server.Version
	server.RefreshAgentContext(rt, d.logger)
}

// startWorkAgents runs the release-start refresh beside zcp work, off the
// unit's readiness: a slow Zerops answer delays no release.
func startWorkAgents(stderr io.Writer) {
	getenv := mate.LiveLookup(mate.LiveEnvStorePath)
	logger := slog.New(slog.NewTextHandler(stderr, nil))
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), workAgentsTimeout)
		defer cancel()
		rt := runtime.DetectFrom(getenv)
		refreshAgentsAtWork(ctx, workAgents{
			rt:          rt,
			committed:   func(ctx context.Context) bool { return waitCommitted(ctx, agentsZCP) },
			agentConfig: func(rt runtime.Info) { zcpinit.RunAgentAdapters(ctx, mate.WorkspaceDir, rt, getenv) },
			chief:       func() (bool, error) { return chiefOf(mate.HQIdentity(getenv)) },
			projectName: func(ctx context.Context) (string, error) { return resolveProjectName(ctx, rt.ProjectID) },
			logger:      logger,
		})
	}()
}

// waitCommitted reports, once it holds or ctx ends, whether agents resolves
// to this very binary.
func waitCommitted(ctx context.Context, agents string) bool {
	self, err := os.Executable()
	if err != nil {
		return false
	}
	for {
		if a, err := os.Stat(agents); err == nil {
			if s, err := os.Stat(self); err == nil && os.SameFile(a, s) {
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(2 * time.Second):
		}
	}
}

// resolveProjectName is the project name serve's start resolves: the project
// the live env store names (zcp-work.service's own environment carries no
// projectId, so auth.Resolve would search for it), else auth.Resolve's.
func resolveProjectName(ctx context.Context, projectID string) (string, error) {
	creds, err := auth.ResolveCredentials()
	if err != nil {
		return "", err
	}
	client, err := platform.NewKeyedZeropsClient(creds.Key, creds.APIHost)
	if err != nil {
		return "", fmt.Errorf("create platform client: %w", err)
	}
	if projectID != "" {
		proj, err := client.GetProject(ctx, projectID)
		if err != nil && platform.IsTransient(err) {
			// The one retry serve's start-up read makes (auth.Resolve).
			timer := time.NewTimer(workAgentsRetry)
			select {
			case <-ctx.Done():
				timer.Stop()
				return "", fmt.Errorf("get project: %w", ctx.Err())
			case <-timer.C:
			}
			proj, err = client.GetProject(ctx, projectID)
		}
		if err != nil {
			return "", fmt.Errorf("get project: %w", err)
		}
		return proj.Name, nil
	}
	info, err := auth.Resolve(ctx, client)
	if err != nil {
		return "", err
	}
	return info.ProjectName, nil
}
