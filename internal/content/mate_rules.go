package content

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/runtime"
)

// MateRulesRel is where a Mate's zcp keeps its own instructions, relative to
// the workspace: a file zcp alone writes, whole, with each release's text
// (docs/spec-mate.md, "The release owns zcp's rules").
const MateRulesRel = ".zcp/AGENTS.zcp.md"

// MateRulesPointer is the one line AGENTS.md carries for zcp's rules. Claude
// Code imports the file through it (CLAUDE.md imports AGENTS.md, which imports
// this); OpenCode's config lists the file and ~/.codex/AGENTS.md links to it
// (internal/init/adapters).
const MateRulesPointer = "zcp's rules for this Mate, kept current by zcp with each release (read them first): @" + MateRulesRel + "\n"

// claudeWrapperLine is CLAUDE.md's include of AGENTS.md.
const claudeWrapperLine = "@AGENTS.md\n"

// InstructionFiles are the instruction files zcp keeps in a workspace, by
// their real paths: OpenCode keys the files it loads by real path, so one its
// own lookup finds too loads once.
type InstructionFiles struct {
	agents, rules string
	// active: the container is a Mate, whose rules have a file of their own.
	active bool
}

// InstructionsFor resolves the paths that OpenCode lists and Codex links to.
// Both agents load AGENTS.md without following its imports.
func InstructionsFor(root string, rt runtime.Info) InstructionFiles {
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	return InstructionFiles{filepath.Join(root, "AGENTS.md"), MateRulesPath(root), usesMateRules(rt)}
}

// usesMateRules reports whether zcp's instructions live in their own file
// (MateRulesRel) and not in a managed block of AGENTS.md: in a Mate's
// container, where people and agents edit AGENTS.md and CLAUDE.md beside zcp.
func usesMateRules(rt runtime.Info) bool {
	return rt.InContainer && rt.MateEnabled
}

// Agents is AGENTS.md, the file of the person's own instructions.
func (f InstructionFiles) Agents() string { return f.agents }

// Rules is zcp's own rules file and whether agents have to read it.
func (f InstructionFiles) Rules() (path string, active bool) { return f.rules, f.active }

// Listed is what OpenCode's config has to name and what it must not name.
func (f InstructionFiles) Listed() (listed, unlisted []string) {
	if f.active {
		return []string{f.agents, f.rules}, nil
	}
	return []string{f.agents}, []string{f.rules}
}

// instructionUpdate is the moment zcp writes the instructions.
type instructionUpdate uint8

const (
	// initialize is `zcp init`, the only one that creates the files and adds a
	// block to a file without one.
	initialize instructionUpdate = iota
	// refresh is the server's start: it brings what is there to this version.
	refresh
	// afterTool runs after every tool call, because a call can add, move or
	// delete a pair whose repository the instructions import.
	afterTool
)

// ReconcileInstructions installs the workspace instructions at init.
// A server refresh only updates existing blocks or migrates a Mate's instructions.
func ReconcileInstructions(root string, rt runtime.Info, repos RepoRead) error {
	_, _, err := initialize.reconcile(filepath.Join(root, "AGENTS.md"), filepath.Join(root, "CLAUDE.md"), rt, GuidedEnabled(root), repos)
	if err != nil && usesMateRules(rt) {
		return fmt.Errorf("write zcp's rules: %w", err)
	}
	return err
}

// reconcile writes the instructions the container's present mode needs, and
// clears the other mode's. Every line outside zcp's own text stays.
func (update instructionUpdate) reconcile(agentsPath, claudePath string, rt runtime.Info, guided bool, repos RepoRead) (agents, claude bool, err error) {
	root := filepath.Dir(agentsPath)
	mate := usesMateRules(rt)
	var prior []byte
	if rt.InContainer && (!mate || !repos.complete) {
		prior, err = ownedRules(root)
		if err != nil {
			return false, false, err
		}
	}
	dirs, err := repos.imports(claudePath, prior)
	if err != nil {
		return false, false, err
	}
	if update == afterTool {
		guided = GuidedEnabled(root)
	}
	if mate {
		text, err := BuildMateRules(rt, guided, dirs)
		if err != nil {
			return false, false, err
		}
		rules, err := writeOwnedFile(MateRulesPath(root), []byte(text))
		if err != nil {
			return rules, false, err
		}
		agents, claude, err = migrateMateInstructions(root)
		return rules || agents, claude, err
	}

	// After a tool call only the repository imports change, unless a switch
	// to the managed block still needs to finish.
	shared := OneFile(agentsPath, claudePath)
	if update != afterTool || prior != nil || shared {
		body, err := BuildAgentsMD(rt, guided)
		if err != nil {
			return false, false, err
		}
		// Where both names lead to one file, only this block can import the
		// repositories.
		withImports := strings.TrimRight(body, "\n") + "\n\n" + repoImports(rt, dirs, "@")
		if shared {
			body = withImports
		}
		agents, err = update.block(agentsPath, body, MateRulesPointer, prior != nil)
		// Links to a missing file became one file with this write.
		if err == nil && !shared && OneFile(agentsPath, claudePath) {
			_, err = update.block(agentsPath, withImports, MateRulesPointer, false)
		}
		if err != nil {
			return false, false, fmt.Errorf("write AGENTS.md: %w", err)
		}
	}
	// A CLAUDE.md from before AGENTS.md holds the full instructions: without
	// AGENTS.md an include would point at nothing and Claude would lose them.
	// Where both names lead to one file, the include would replace the rules.
	if _, err := os.Stat(agentsPath); !os.IsNotExist(err) && !OneFile(agentsPath, claudePath) {
		claude, err = update.block(claudePath, BuildClaudeWrapper(rt, dirs), claudeWrapperLine, prior != nil)
		if err != nil {
			return agents, false, fmt.Errorf("write CLAUDE.md: %w", err)
		}
	}
	// A personal import or link may still reach this file. Clear it only
	// after the wrapper has taken over the repository imports.
	if prior != nil {
		path := MateRulesPath(root)
		if err := ReplaceManagedFile(path, nil, prior); err != nil {
			return agents, claude, fmt.Errorf("clear %s: %w", path, err)
		}
		agents = true
	}
	return agents, claude, nil
}

// ownedRules is the rules file zcp wrote for a Mate; nil when there is none,
// it is cleared, or the file is a link or someone else's.
func ownedRules(root string) ([]byte, error) {
	path := MateRulesPath(root)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, nil
	}
	old, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if !bytes.HasPrefix(old, []byte(mateRulesHead)) {
		return nil, nil
	}
	return old, nil
}

// MateRulesPath is the rules file of the workspace at root.
func MateRulesPath(root string) string {
	return filepath.Join(root, filepath.FromSlash(MateRulesRel))
}

// mateRulesHead tells an agent that already has the file in its context not
// to follow the pointer in AGENTS.md and read it a second time.
const mateRulesHead = "zcp's rules for this Mate, the whole of `" + MateRulesRel + "`: you have them now, do not open the file.\n\n"

// BuildMateRules is the rules file's text: mateRulesHead, the body BuildAgentsMD
// composes, then one include per repository of the workspace where WorkspaceImports
// holds, relative to the file (it sits one directory below the workspace).
func BuildMateRules(rt runtime.Info, guided bool, repos []string) (string, error) {
	body, err := BuildAgentsMD(rt, guided)
	if err != nil {
		return "", err
	}
	text := mateRulesHead + strings.TrimRight(body, "\n") + "\n"
	if imports := repoImports(rt, repos, "@../"); imports != "" {
		text += "\n" + imports
	}
	return text, nil
}

// repoImports is one include per repository where WorkspaceImports holds; prefix
// leads from the including file to the workspace.
func repoImports(rt runtime.Info, repos []string, prefix string) string {
	if !WorkspaceImports(rt) {
		return ""
	}
	dirs := slices.Clone(repos)
	slices.Sort(dirs)
	var b strings.Builder
	for _, dir := range slices.Compact(dirs) {
		if importableRepoDir(dir) {
			b.WriteString(prefix + dir + "/CLAUDE.md\n")
		}
	}
	return b.String()
}

// ownedFileMode is read-only for its owner too: ~/.codex/AGENTS.md links to
// the rules file, so an agent that writes its own instructions there would
// otherwise change the rules of every agent of the Mate.
const ownedFileMode = 0o444

// writeOwnedFile writes a file zcp alone owns, atomically, when it differs,
// and keeps it read-only.
func writeOwnedFile(path string, text []byte) (bool, error) {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, text) {
		return false, keepOwned(path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, fmt.Errorf("write %s: %w", path, err)
	}
	if err := replaceFile(path, text, ownedFileMode, nil); err != nil {
		return false, fmt.Errorf("write %s: %w", path, err)
	}
	return true, keepOwned(path)
}

func keepOwned(path string) error {
	info, err := os.Stat(path)
	if err == nil && info.Mode().Perm() != ownedFileMode {
		err = os.Chmod(path, ownedFileMode)
	}
	if err != nil {
		return fmt.Errorf("make %s read-only: %w", path, err)
	}
	return nil
}

// migrateMateInstructions makes AGENTS.md and CLAUDE.md the person's: a
// missing file gets its one line, and zcp's block is replaced by that line.
// Once the block is gone zcp does not write the file again. If AGENTS.md links
// to CLAUDE.md, the import would include itself, so the pointer takes its place.
func migrateMateInstructions(root string) (agentsChanged, claudeChanged bool, err error) {
	agents, claude := filepath.Join(root, "AGENTS.md"), filepath.Join(root, "CLAUDE.md")
	agentsChanged, err = settleOnce(agents, MateRulesPointer, managedBlock)
	if err != nil {
		return agentsChanged, false, err
	}
	line, place := claudeWrapperLine, managedBlock
	if target, _, err := writtenFile(agents, 0); err == nil && filepath.Base(target) == "CLAUDE.md" && OneFile(filepath.Dir(target), root) {
		line, place = MateRulesPointer, selfInclude
	}
	claudeChanged, err = settleOnce(claude, line, place)
	return agentsChanged, claudeChanged, err
}

func managedBlock(text string) (from, to int, ok bool) {
	return MarkerBlock(text, agentMarkerBegin, agentMarkerEnd)
}

// selfInclude is the line that includes AGENTS.md, in a CLAUDE.md that AGENTS.md
// links to and that does not lead to zcp's rules.
func selfInclude(text string) (from, to int, ok bool) {
	if strings.Contains(text, "@"+MateRulesRel) {
		return 0, 0, false
	}
	for line := range strings.Lines(text) {
		to = from + len(line)
		line = strings.TrimRight(line, "\r\n")
		if line == "@AGENTS.md" {
			return from, to, true
		}
		from = to
	}
	return 0, 0, false
}

// reuseImport drops the text between from and to and every whole line that is
// line, and puts replacement in the place of the first such line; false when
// there was none. A workspace can hold both after Mate was switched by
// an older zcp.
func reuseImport(text string, from, to int, line, replacement string) ([]byte, bool) {
	line = strings.TrimSuffix(line, "\n")
	var b strings.Builder
	found := false
	for part := range strings.Lines(text[:from] + text[to:]) {
		if strings.TrimRight(part, "\r\n") != line {
			b.WriteString(part)
		} else if !found {
			b.WriteString(replacement)
			found = true
		}
	}
	return []byte(b.String()), found
}

func settleOnce(path, line string, place func(text string) (from, to int, ok bool)) (bool, error) {
	existing, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		f, cerr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(cerr, os.ErrExist) {
			return false, nil
		}
		if cerr != nil {
			return false, fmt.Errorf("write %s: %w", path, cerr)
		}
		_, werr := f.WriteString(line)
		if err := errors.Join(werr, f.Close()); err != nil {
			return false, fmt.Errorf("write %s: %w", path, err)
		}
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	text := string(existing)
	from, to, ok := place(text)
	if !ok {
		return false, nil
	}
	next, reused := reuseImport(text, from, to, line, line)
	if !reused {
		next = []byte(text[:from] + line + text[to:])
	}
	if err := ReplaceManagedFile(path, next, existing); err != nil {
		return false, fmt.Errorf("write %s: %w", path, err)
	}
	return true, nil
}
