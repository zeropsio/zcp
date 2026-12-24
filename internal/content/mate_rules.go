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

// UsesMateRules reports whether zcp's instructions live in their own file
// (MateRulesRel) rather than in a managed block of AGENTS.md: in a Mate's
// container, where people and agents edit AGENTS.md and CLAUDE.md beside zcp.
func UsesMateRules(rt runtime.Info) bool {
	return rt.InContainer && rt.MateEnabled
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
	if imports := mateRepoImports(rt, repos); imports != "" {
		text += "\n" + imports
	}
	return text, nil
}

func mateRepoImports(rt runtime.Info, repos []string) string {
	if !WorkspaceImports(rt) {
		return ""
	}
	dirs := slices.Clone(repos)
	slices.Sort(dirs)
	var b strings.Builder
	for _, dir := range slices.Compact(dirs) {
		if importableRepoDir(dir) {
			b.WriteString("@../" + dir + "/CLAUDE.md\n")
		}
	}
	return b.String()
}

// keptRepoImports is the include lines a rules file already holds: what a
// refresh that could not read the pair records keeps.
func keptRepoImports(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var dirs []string
	for line := range strings.Lines(string(b)) {
		line = strings.TrimSpace(line)
		if dir, ok := strings.CutPrefix(line, "@../"); ok {
			if dir, ok = strings.CutSuffix(dir, "/CLAUDE.md"); ok {
				dirs = append(dirs, dir)
			}
		}
	}
	return dirs
}

// RefreshMateInstructions writes zcp's rules file for the workspace at root,
// whole, when it differs, and moves the workspace's AGENTS.md and CLAUDE.md
// onto it once (MigrateMateInstructions). repos nil with keepRepos keeps the
// includes the file already holds.
func RefreshMateInstructions(root string, rt runtime.Info, guided bool, repos []string, keepRepos bool) (rulesChanged, agentsChanged, claudeChanged bool, err error) {
	path := MateRulesPath(root)
	if keepRepos {
		repos = keptRepoImports(path)
	}
	text, err := BuildMateRules(rt, guided, repos)
	if err != nil {
		return false, false, false, err
	}
	if rulesChanged, err = writeOwnedFile(path, []byte(text)); err != nil {
		return rulesChanged, false, false, err
	}
	agentsChanged, claudeChanged, err = MigrateMateInstructions(root)
	return rulesChanged, agentsChanged, claudeChanged, err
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

// MigrateMateInstructions makes AGENTS.md and CLAUDE.md the person's, once:
// a file missing is created with its one line (AGENTS.md the pointer to
// zcp's rules, CLAUDE.md the include of AGENTS.md); a file still holding the
// ZCP managed block gets that line in the block's place, every line outside
// it kept; a file without the block is never written again. The one rewrite
// re-reads the file before it replaces it and leaves it when it changed.
// Where AGENTS.md is a link to CLAUDE.md, the include of AGENTS.md would include
// itself: a new CLAUDE.md gets the pointer, and so does the place of an include
// that an older zcp wrote.
func MigrateMateInstructions(root string) (agentsChanged, claudeChanged bool, err error) {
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
	if err := ReplaceManagedFile(path, []byte(text[:from]+line+text[to:]), existing); err != nil {
		return false, fmt.Errorf("write %s: %w", path, err)
	}
	return true, nil
}
