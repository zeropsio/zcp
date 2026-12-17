package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/server"
)

// workAgentsTimeout bounds the identity read the release-start refresh makes:
// one start-up read and its one retry (auth.Resolve).
const workAgentsTimeout = 45 * time.Second

// workAgents is what the release-start refresh reads: the Mate's runtime as
// serve detects it, whether it is the Chief, and the project's name as serve
// resolves it.
type workAgents struct {
	rt          runtime.Info
	chief       func() bool
	projectName func(context.Context) (string, error)
	logger      *slog.Logger
}

// refreshAgentsAtWork rewrites the managed block of the Mate's AGENTS.md and
// its CLAUDE.md wrapper as zcp-work.service starts, which the release loader
// does with every zcp it commits: the instructions an agent loads before its
// serve starts are the release's, and what a person or an agent wrote outside
// the ZCP markers stays as it is. It renders what serve renders: the Chief's
// org block, or the project's block with its name and zcp's version. Without
// the name it writes nothing, so serve's own refresh is the only writer then.
func refreshAgentsAtWork(ctx context.Context, d workAgents) {
	rt := d.rt
	if !rt.MateEnabled {
		return
	}
	if d.chief() {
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
			chief:       func() bool { return chiefAccess(mate.HQIdentity(getenv), stderr) },
			projectName: func(ctx context.Context) (string, error) { return resolveProjectName(ctx, rt.ProjectID) },
			logger:      logger,
		})
	}()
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
