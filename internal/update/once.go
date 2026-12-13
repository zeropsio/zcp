package update

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// OnceOpts configures the Once update function.
// BinaryPath and RecordDir override defaults for testing.
type OnceOpts struct {
	CurrentVersion string
	LogOutput      io.Writer
	BinaryPath     string // empty = use os.Executable()
	RecordDir      string // empty = the default directory of the last-read record
	// Root is the trust root this zcp carries (root.json); with one, only a release signed under it
	// is taken (design section 11). A build without one keeps the checksum-less path it had.
	Root []byte
}

// Once checks for an update and applies it (replaces the binary on disk).
// The new version takes effect on next natural server restart — the running
// process is NOT shut down. Completely transparent — no MCP tool, no
// notification to LLM. Skips "dev" builds. Errors logged to logOutput.
func Once(ctx context.Context, currentVersion string, root []byte, logOutput io.Writer) {
	OnceWithOpts(ctx, OnceOpts{
		CurrentVersion: currentVersion,
		Root:           root,
		LogOutput:      logOutput,
	})
}

// OnceWithOpts is the configurable version of Once (used by tests).
func OnceWithOpts(ctx context.Context, opts OnceOpts) {
	if opts.CurrentVersion == "dev" {
		return
	}

	checker := NewChecker(opts.CurrentVersion)
	if opts.RecordDir != "" {
		checker.RecordDir = opts.RecordDir
	}
	// An unknown latest release leaves the binary as it is: the server
	// starts regardless and says nothing about it.
	info, err := checker.Check(ctx)
	if err != nil || !info.Available {
		return
	}

	binary := opts.BinaryPath
	if binary == "" {
		var err error
		binary, err = os.Executable()
		if err != nil {
			fmt.Fprintf(opts.LogOutput, "zcp: auto-update: resolve executable: %v\n", err)
			return
		}
	}

	// Follow symlinks — update the real binary, not the symlink itself.
	// This ensures ~/.local/bin/zcp (symlink) → /usr/local/bin/zcp (real)
	// gets the real binary updated, avoiding stale-copy divergence.
	if resolved, err := filepath.EvalSymlinks(binary); err == nil {
		binary = resolved
	}

	if !CanWrite(filepath.Dir(binary)) {
		return
	}

	if err := checker.Take(ctx, info, binary, opts.Root); err != nil {
		fmt.Fprintf(opts.LogOutput, "zcp: auto-update: %v\n", err)
		return
	}

	fmt.Fprintf(opts.LogOutput, "zcp: updated %s → %s (active on next restart)\n",
		info.CurrentVersion, info.LatestVersion)
}
