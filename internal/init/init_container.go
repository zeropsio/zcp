package init

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/zeropsio/zcp/internal/init/adapters"
	"github.com/zeropsio/zcp/internal/runtime"
)

// commandRunner + vsCodeWorkDir are package-level for test affordances
// (export_test.go's Set/Reset* — see preserved API there). The init
// dispatcher reads these and threads them through adapters.Env so the
// adapter implementations stay stateless. commandOutput is commandRunner's
// twin for the steps that read what a command prints — the mate step's
// systemd queries and every adapter's `<agent> --version` probe.
var (
	commandRunner = adapters.DefaultCommandRunner
	commandOutput = adapters.DefaultCommandOutput
	vsCodeWorkDir = adapters.DefaultVSCodeWorkDir
)

// defaultCommandRunner + defaultCommandOutput + defaultVSCodeWorkDir are the
// production values the test resetters restore. Aliased to adapters
// package's exported defaults so there's one source of truth.
var (
	defaultCommandRunner = adapters.DefaultCommandRunner
	defaultCommandOutput = adapters.DefaultCommandOutput
	defaultVSCodeWorkDir = adapters.DefaultVSCodeWorkDir
)

// registeredAdapters returns the per-agent adapters tried at container
// init. Order = log emission order; no functional dependency.
//
// Backward compat: every non-Claude adapter's Detect() probes a binary
// (codex / gemini / agy / grok / opencode) and returns false when
// absent. Containers that only ship Claude — every container before
// the multi-agent template — see the other adapters skip silently;
// behavior is identical to pre-multi-agent ZCP.
func registeredAdapters() []adapters.Adapter {
	return []adapters.Adapter{
		adapters.NewClaude(),
		adapters.NewCodex(),
		adapters.NewGemini(),
		adapters.NewAntigravity(),
		adapters.NewGrok(),
		adapters.NewOpenCode(),
	}
}

// runContainerAdapters dispatches each registered adapter through
// Detect → Validate → ContainerInit. One adapter never breaks the others:
// a failure at any of the three stages is reported and that adapter is
// skipped, exactly as an undetected binary is.
//
// ContainerInit failures are skipped rather than fatal for the same reason
// the init steps are classified (see step.degraded): `zcp init` runs as a
// run.init command, so returning an error here fails the container start.
// These adapters write into HOME paths the operator owns — a ~/.claude
// symlinked into persistent storage that mounts after run.init is a
// dangling symlink at exactly this moment — and a service that refuses to
// boot denies the operator the shell they would fix it from. The write
// safety this used to protect does not live in the exit code: the merge
// helpers already refuse to overwrite unexpected user content, and a
// skipped adapter is recovered by re-running `zcp init`.
//
// GLC-4 invariant preserved: this function performs NO git setup.
// Container Claude install is pure file writes; git initialization for
// mounted dev services is ops.InitServiceGit's job at bootstrap time.
func runContainerAdapters(baseDir string, rt runtime.Info) error {
	dispatchAdapters(adapters.Env{
		BaseDir:       baseDir,
		Home:          runtime.HomeDir(),
		RT:            rt,
		VSCodeWorkDir: vsCodeWorkDir,
		CommandRunner: commandRunner,
		CommandOutput: commandOutput,
		LookPath:      adapters.DefaultLookPath,
	}, false)
	return nil
}

// RunAgentAdapters writes the agents' shell section (generateAgentsShell),
// zcp's shell file (generateAliases) and the agents' zcp server entries in a running container: zcp work's start runs it with every zcp the release loader
// commits, so an entry a release changes (OpenCode's mcp.zerops, Codex's and
// Claude's zerops server) reaches a Mate without its restart. It runs only
// each adapter's RefreshServer, never its ContainerInit, whose project and
// settings files belong to the container start. getenv is the container's
// environment (the live env store): the agents' binaries are found and run on
// its PATH, which the unit's own PATH does not carry.
func RunAgentAdapters(ctx context.Context, baseDir string, rt runtime.Info, getenv func(string) string) {
	if err := generateAgentsShell(baseDir, rt); err != nil {
		fmt.Fprintf(os.Stderr, "  ! Agents' shell: %v\n", err)
	}
	if err := generateAliases(baseDir, rt); err != nil {
		fmt.Fprintf(os.Stderr, "  ! Shell aliases: %v\n", err)
	}
	path := getenv("PATH")
	look := func(name string) (string, error) { return lookPathIn(path, name) }
	resolved := func(name string) *exec.Cmd {
		if bin, err := look(name); err == nil {
			name = bin
		}
		return exec.CommandContext(ctx, name)
	}
	dispatchAdapters(adapters.Env{
		BaseDir:       baseDir,
		Home:          runtime.HomeDir(),
		RT:            rt,
		VSCodeWorkDir: vsCodeWorkDir,
		CommandRunner: func(name string, args ...string) error {
			cmd := resolved(name)
			cmd.Args = append(cmd.Args, args...)
			cmd.Env = append(os.Environ(), "PATH="+path)
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
			return cmd.Run()
		},
		CommandOutput: func(name string, args ...string) ([]byte, error) {
			cmd := resolved(name)
			cmd.Args = append(cmd.Args, args...)
			cmd.Env = append(os.Environ(), "PATH="+path)
			return cmd.Output()
		},
		LookPath: look,
	}, true)
}

// lookPathIn is exec.LookPath over the directories of path: the first
// executable regular file named name.
func lookPathIn(path, name string) (string, error) {
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		bin := filepath.Join(dir, name)
		if info, err := os.Stat(bin); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return bin, nil
		}
	}
	return "", fmt.Errorf("%s: not on PATH %q", name, path)
}

// dispatchAdapters runs each detected, valid adapter's ContainerInit, or with
// refresh only the RefreshServer of those that have one.
func dispatchAdapters(env adapters.Env, refresh bool) {
	// `zcp init` runs with "."; the agents keep these paths in their own
	// configs and links, where a relative path means another directory.
	if abs, err := filepath.Abs(env.BaseDir); err == nil {
		env.BaseDir = abs
	}
	for _, a := range registeredAdapters() {
		refresher, ok := a.(adapters.ServerRefresher)
		if refresh && !ok {
			continue
		}
		if !a.Detect(env) {
			fmt.Fprintf(os.Stderr, "  → %s: not detected, skip\n", a.Name())
			continue
		}
		warnings, err := a.Validate(env)
		for _, w := range warnings {
			fmt.Fprintf(os.Stderr, "  → %s warning: %s\n", a.Name(), w)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "  → %s validate failed: %v (skip)\n", a.Name(), err)
			continue
		}
		fmt.Fprintf(os.Stderr, "  → %s configs\n", a.Name())
		write := a.ContainerInit
		if refresh {
			write = refresher.RefreshServer
		}
		if err := write(env); err != nil {
			fmt.Fprintf(os.Stderr, "  ! %s config failed: %v (skipped; fix it and run `zcp init` again)\n", a.Name(), err)
		}
	}
}
