package content

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/runtime"
)

// Managed-section markers — invisible HTML comments in rendered
// markdown but exact textual anchors for the upsert logic. Identical
// to internal/init's mdMarker* — duplicated here on purpose so
// content/ stays self-contained (the dependency rule is content/ <-
// init/ <- server/, never the other way).
const (
	agentMarkerBegin = "<!-- ZCP:BEGIN -->"
	agentMarkerEnd   = "<!-- ZCP:END -->"
)

// RepoRead is one read of the workspace's repositories (ReadRepos). Only a
// complete read replaces the imports the instructions hold; the zero value is
// not known, and every writer then keeps them.
type RepoRead struct {
	dirs     []string
	complete bool
}

// ReadRepos reads the repositories the workspace imports, where it imports any
// (WorkspaceImports). The error is the caller's to report: the RepoRead beside
// it is not known and goes to the writer all the same.
func ReadRepos(stateDir string, rt runtime.Info, read func(stateDir string) ([]string, error)) (RepoRead, error) {
	if !WorkspaceImports(rt) {
		return RepoRead{complete: true}, nil
	}
	dirs, err := read(stateDir)
	if err != nil {
		return RepoRead{}, err
	}
	return RepoRead{dirs: dirs, complete: true}, nil
}

// LogValue is the repositories of a complete read.
func (repos RepoRead) LogValue() slog.Value { return slog.AnyValue(repos.dirs) }

// imports is the repositories the instructions of the workspace at root import.
func (repos RepoRead) imports(root string, rt runtime.Info) ([]string, error) {
	if repos.complete {
		return repos.dirs, nil
	}
	return savedImports(root, rt)
}

// ClaudeWrapper is BuildClaudeWrapper for the workspace at root.
func (repos RepoRead) ClaudeWrapper(root string, rt runtime.Info) (string, error) {
	dirs, err := repos.imports(root, rt)
	if err != nil {
		return "", err
	}
	return BuildClaudeWrapper(rt, dirs), nil
}

// savedImports is the repositories zcp's own text on disk imports.
func savedImports(root string, rt runtime.Info) ([]string, error) {
	if UsesMateRules(rt) {
		path := MateRulesPath(root)
		old, err := readIfAny(path)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		if old != nil {
			return keptRepoImports(string(old), "@../"), nil
		}
		// The first migration replaces the wrapper's managed block.
	}
	path := filepath.Join(root, "CLAUDE.md")
	old, err := readIfAny(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	text := string(old)
	from, to, ok := managedBlock(text)
	if !ok {
		return nil, nil
	}
	return keptRepoImports(text[from:to], "@"), nil
}

// keptRepoImports is the repositories of the include lines in text.
func keptRepoImports(text, prefix string) []string {
	var dirs []string
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if dir, ok := strings.CutPrefix(line, prefix); ok {
			if dir, ok = strings.CutSuffix(dir, "/CLAUDE.md"); ok {
				dirs = append(dirs, dir)
			}
		}
	}
	return dirs
}

// RefreshAgentContext refreshes the ZCP-managed section in both
// AGENTS.md (canonical body) and CLAUDE.md (the @AGENTS.md wrapper with
// the repositories' imports, RefreshClaudeWrapper) to the current
// embedded template content. Idempotent on per-file
// basis: when the on-disk managed section already matches what would
// be freshly composed for rt, the file is left untouched.
//
// Returns (agentsChanged, claudeChanged, err). Used by the MCP server
// at startup in BOTH envs (local and container) so a long-lived
// install doesn't drift past the build's template version.
//
// Per-file semantics:
//
//   - File missing → returns false for that file (zcp init owns
//     first-write; this helper is incremental refresh only).
//   - File exists without ZCP:BEGIN/END markers → returns false
//     (legacy shape; zcp init's migration path handles in-place
//     upgrade, this helper has no anchor).
//   - Managed section already matches → returns false.
//   - Managed section rewritten → returns true.
//
// Content outside the markers (REFLOG entries, user additions) is
// preserved verbatim.
//
// Backward-compat safeguard: when AGENTS.md is MISSING (pre-upgrade
// install that hasn't yet run multi-agent `zcp init`), CLAUDE.md is
// left untouched. Without this, serve startup would rewrite the
// old full-body CLAUDE.md into a thin @AGENTS.md wrapper that points
// at a file that doesn't exist — Claude would silently lose all
// workflow doctrine until the operator runs `zcp init`. `zcp init`
// is the only place that owns the migration (writes AGENTS.md AND
// rewrites CLAUDE.md atomically), so serve never partially-migrates.
//
// In a Mate (UsesMateRules) zcp's text lives in its own file instead and
// AGENTS.md and CLAUDE.md are the person's (RefreshMateInstructions);
// agentsChanged then reports the rules file or AGENTS.md changed.
func RefreshAgentContext(agentsPath, claudePath string, rt runtime.Info, guided bool, repos RepoRead) (agentsChanged, claudeChanged bool, err error) {
	if UsesMateRules(rt) {
		rules, agents, claude, err := RefreshMateInstructions(filepath.Dir(agentsPath), rt, guided, repos)
		return rules || agents, claude, err
	}
	agentsChanged, err = refreshAgentsMD(agentsPath, rt, guided)
	if err != nil {
		return agentsChanged, false, err
	}
	claudeChanged, err = RefreshClaudeWrapper(agentsPath, claudePath, rt, repos)
	return agentsChanged, claudeChanged, err
}

func refreshAgentsMD(agentsPath string, rt runtime.Info, guided bool) (bool, error) {
	agentsBody, err := BuildAgentsMD(rt, guided)
	if err != nil {
		return false, err
	}
	changed, err := refreshManagedFile(agentsPath, wrapManagedBlock(agentsBody))
	if err != nil {
		return changed, fmt.Errorf("refresh AGENTS.md: %w", err)
	}
	return changed, nil
}

// RefreshClaudeWrapper refreshes CLAUDE.md's ZCP-managed section alone:
// the @AGENTS.md include and, where WorkspaceImports holds, one include per
// repository in repos (BuildClaudeWrapper). zcp serve runs it at start
// (through RefreshAgentContext) and after every tool call — where pairs are
// bootstrapped, adopted, stood up, moved onto a pool or deleted — so the
// next session reads the list current (docs/spec-workflows.md §5.1). Same
// per-file semantics as RefreshAgentContext; content outside the markers is
// preserved verbatim.
//
// If AGENTS.md doesn't exist, CLAUDE.md is NOT refreshed — a pre-upgrade
// Claude user has the doctrine in CLAUDE.md's managed section, and
// rewriting it to a wrapper would orphan an @AGENTS.md include with no
// target file. `zcp init` migrates atomically.
//
// If both names lead to one file, it holds the rules already and an include of
// itself would replace them, so it is left alone.
func RefreshClaudeWrapper(agentsPath, claudePath string, rt runtime.Info, repos RepoRead) (bool, error) {
	if UsesMateRules(rt) {
		root := filepath.Dir(agentsPath)
		rules, _, claude, err := RefreshMateInstructions(root, rt, GuidedEnabled(root), repos)
		return rules || claude, err
	}
	if _, statErr := os.Stat(agentsPath); os.IsNotExist(statErr) {
		return false, nil
	}
	if OneFile(agentsPath, claudePath) {
		return false, nil
	}
	wrapper, err := repos.ClaudeWrapper(filepath.Dir(claudePath), rt)
	if err != nil {
		return false, fmt.Errorf("refresh CLAUDE.md: %w", err)
	}
	changed, err := refreshManagedFile(claudePath, wrapManagedBlock(wrapper))
	if err != nil {
		return changed, fmt.Errorf("refresh CLAUDE.md: %w", err)
	}
	return changed, nil
}

// wrapManagedBlock returns the body wrapped in ZCP:BEGIN/END markers
// with deterministic line endings.
func wrapManagedBlock(body string) string {
	return agentMarkerBegin + "\n" + strings.TrimRight(body, "\n") + "\n" + agentMarkerEnd + "\n"
}

// refreshManagedFile rewrites the ZCP:BEGIN/END section of path with
// block when it differs. Soft-fails (returns false, nil) on missing
// file or legacy/malformed marker shape — those are zcp init's job
// to migrate. Markers count only when they occupy an entire line
// (IndexMarkerLine) — a mid-line mention in prose is content.
func refreshManagedFile(path, block string) (bool, error) {
	existing, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("read %s: %w", path, err)
	}

	text := string(existing)
	from, to, ok := MarkerBlock(text, agentMarkerBegin, agentMarkerEnd)
	if !ok || text[from:to] == block {
		return false, nil
	}
	if err := ReplaceManagedFile(path, []byte(text[:from]+block+text[to:]), existing); err != nil {
		return false, err
	}
	return true, nil
}

// errChangedMeanwhile is a rewrite left undone because the file changed after
// zcp read it.
var errChangedMeanwhile = errors.New("changed while zcp rewrote it; left as saved")

// writeManaged writes the new text into the temporary file; a test fails it.
var writeManaged = func(f *os.File, b []byte) error {
	_, err := f.Write(b)
	return err
}

// rewriteTries is how often RewriteManagedFile starts over after a save.
const rewriteTries = 3

// RewriteManagedFile puts what change makes of the file at path in its place
// (ReplaceManagedFile). change gets nil when there is no file; its error leaves
// the file as it is. When a save comes in between, change runs again on what was
// saved, so both stay.
func RewriteManagedFile(path string, change func(old []byte) ([]byte, error)) error {
	return rewriteFile(path, 0o644, change)
}

// RewriteSecretFile is RewriteManagedFile for a file that can hold a key or a
// password: one it creates is readable by its owner only.
func RewriteSecretFile(path string, change func(old []byte) ([]byte, error)) error {
	return rewriteFile(path, 0o600, change)
}

func rewriteFile(path string, created os.FileMode, change func(old []byte) ([]byte, error)) error {
	if target, _, err := writtenFile(path, created); err == nil {
		dropCrashedWrites(target)
	}
	for try := 1; ; try++ {
		old, err := readIfAny(path)
		if err != nil {
			return err
		}
		text, err := change(old)
		if err != nil {
			return err
		}
		if old != nil && bytes.Equal(old, text) {
			return nil
		}
		if err = replaceRead(path, text, old, created); !errors.Is(err, errChangedMeanwhile) || try == rewriteTries {
			return err
		}
	}
}

// ReplaceManagedFile is the one writer of a file a person owns (replaceFile).
// expect is what the caller read, nil when there was no file. The file is read
// again just before the rename and left as it is when it no longer holds
// expect: a save made meanwhile wins over the rewrite (errChangedMeanwhile).
func ReplaceManagedFile(path string, text, expect []byte) error {
	return replaceRead(path, text, expect, 0o644)
}

func replaceRead(path string, text, expect []byte, created os.FileMode) error {
	return replaceFile(path, text, created, func(target string) error {
		now, err := readIfAny(target)
		if err != nil {
			return err
		}
		if !bytes.Equal(now, expect) {
			return fmt.Errorf("%s %w", path, errChangedMeanwhile)
		}
		return nil
	})
}

// replaceFile puts text in place of path through a temporary file in the same
// directory and a rename, so a failed write (a full disk) leaves the file as it
// was. The file keeps its mode; a new one gets created. A link is written at the
// file it leads to and stands. A device (a link to /dev/null) is written as it
// is. check, if any, can still stop the rename.
func replaceFile(path string, text []byte, created os.FileMode, check func(target string) error) error {
	target, mode, err := writtenFile(path, created)
	if err != nil {
		return err
	}
	if mode&os.ModeDevice != 0 {
		return os.WriteFile(target, text, 0)
	}
	dir, name := filepath.Split(target)
	if dir == "" {
		dir = "."
	}
	tmp, err := os.CreateTemp(dir, writtenPrefix(name)+"*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	werr := writeManaged(tmp, text)
	serr := tmp.Sync()
	cerr := tmp.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	if check != nil {
		if err := check(target); err != nil {
			return err
		}
	}
	return os.Rename(tmp.Name(), target)
}

// writtenPrefix opens the name of the temporary file name is written through.
// A secret left by a crash must match the person's ignore rules: .env.tmp-1.
func writtenPrefix(name string) string { return "." + strings.TrimPrefix(name, ".") + ".tmp-" }

// crashedWriteAge is far over what a write takes, so a temporary file older
// than it has no writer.
const crashedWriteAge = time.Minute

// dropCrashedWrites removes the temporary files a crash left beside target. A
// file it cannot remove stays for the next write.
func dropCrashedWrites(target string) {
	dir, name := filepath.Split(target)
	if dir == "" {
		dir = "."
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		number, ours := strings.CutPrefix(entry.Name(), writtenPrefix(name))
		if !ours || number == "" || strings.Trim(number, "0123456789") != "" {
			continue
		}
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) > crashedWriteAge {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

// maxLinks bounds a chain of links, as the kernel does: a longer one is a circle.
const maxLinks = 40

// writtenFile is the file a write to path reaches, through every link, and its
// mode, created when there is none. The file may not exist yet, which filepath.EvalSymlinks refuses. The
// folder of a relative link stays unresolved: only the kernel knows what ".."
// means behind a linked folder.
func writtenFile(path string, created os.FileMode) (string, os.FileMode, error) {
	for range maxLinks {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return path, created, nil
		}
		if err != nil {
			return "", 0, err
		}
		kind := info.Mode().Type()
		if kind == 0 || kind == os.ModeIrregular { // Windows calls a file in OneDrive irregular.
			return path, info.Mode().Perm(), nil
		}
		if kind&os.ModeDevice != 0 {
			return path, os.ModeDevice, nil
		}
		if kind != os.ModeSymlink {
			return "", 0, fmt.Errorf("%s is no file", path)
		}
		to, err := os.Readlink(path)
		if err != nil {
			return "", 0, err
		}
		if !filepath.IsAbs(to) {
			dir, _ := filepath.Split(path)
			to = dir + to
		}
		path = to
	}
	return "", 0, fmt.Errorf("the links behind %s lead in a circle", path)
}

// readIfAny is the file at path, nil when there is none.
func readIfAny(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

// OneFile reports whether a and b are two names of one file.
func OneFile(a, b string) bool {
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	return err == nil && os.SameFile(first, second)
}
