package content

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/runtime"
)

var mateRT = runtime.Info{InContainer: true, MateEnabled: true, ServiceName: "zcp", ProjectName: "App - Tim"}

func mateRoot(t *testing.T, agents, claude string) string {
	t.Helper()
	root := t.TempDir()
	for name, text := range map[string]string{"AGENTS.md": agents, "CLAUDE.md": claude} {
		if text == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func readText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// MR-RULES: in a Mate zcp writes its text whole into its own file, with an
// include per repository relative to that file.
// witness: internal/content/mate_rules.go | b.WriteString("@../" + dir + "/CLAUDE.md\n") → b.WriteString("@" + dir + "/CLAUDE.md\n")
func TestRefreshMateInstructions_MrRules_OwnFileWithImports(t *testing.T) {
	t.Parallel()
	root := mateRoot(t, "", "")
	if err := ReconcileInstructions(root, mateRT, RepoRead{dirs: []string{"appdev", "apidev"}, complete: true}); err != nil {
		t.Fatal(err)
	}
	rules := readText(t, MateRulesPath(root))
	body, err := BuildAgentsMD(mateRT, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(rules, mateRulesHead+strings.TrimRight(body, "\n")) {
		t.Errorf("the rules file does not start with its head and the body BuildAgentsMD composes:\n%s", rules)
	}
	if !strings.HasSuffix(rules, "\n@../apidev/CLAUDE.md\n@../appdev/CLAUDE.md\n") {
		t.Errorf("the rules file lacks the repositories' includes:\n%s", rules)
	}
	if strings.Contains(rules, agentMarkerBegin) {
		t.Errorf("the rules file carries managed markers")
	}
}

// MR-READONLY: the rules file is read-only, so an agent that writes through the
// link ~/.codex/AGENTS.md is refused; a refresh still replaces the text.
// witness: internal/content/mate_rules.go | const ownedFileMode = 0o444 → const ownedFileMode = 0o644
func TestRefreshMateInstructions_MrReadonly_StillRefreshed(t *testing.T) {
	t.Parallel()
	root := mateRoot(t, "", "")
	path := MateRulesPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("an older release's text\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, repos := range [][]string{nil, {"appdev"}, {"appdev"}} {
		if err := ReconcileInstructions(root, mateRT, RepoRead{dirs: repos, complete: true}); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o444 {
			t.Errorf("mode = %o, want 444", info.Mode().Perm())
		}
	}
	if rules := readText(t, path); !strings.HasSuffix(rules, "\n@../appdev/CLAUDE.md\n") {
		t.Errorf("the refresh did not replace the read-only text:\n%s", rules)
	}
}

// MR-MIGRATE: a Mate's AGENTS.md and CLAUDE.md holding zcp's managed block
// get their one line in its place, once, every line outside it kept.
// witness: internal/content/mate_rules.go | []byte(text[:from] + line + text[to:]) → []byte(line + text[to:])
func TestMigrateMateInstructions_MrMigrate_BlockBecomesOneLine(t *testing.T) {
	t.Parallel()
	agents := "# Ours\n\n" + agentMarkerBegin + "\nDescribe each pushed revision.\n" + agentMarkerEnd + "\n\nKept below.\n"
	claude := agentMarkerBegin + "\n@AGENTS.md\n@appdev/CLAUDE.md\n" + agentMarkerEnd + "\nMine.\n"
	root := mateRoot(t, agents, claude)
	a, c, err := migrateMateInstructions(root)
	if err != nil || !a || !c {
		t.Fatalf("migrate = %v, %v, %v; want both moved", a, c, err)
	}
	if got, want := readText(t, filepath.Join(root, "AGENTS.md")), "# Ours\n\n"+MateRulesPointer+"\nKept below.\n"; got != want {
		t.Errorf("AGENTS.md =\n%s\nwant\n%s", got, want)
	}
	if got, want := readText(t, filepath.Join(root, "CLAUDE.md")), "@AGENTS.md\nMine.\n"; got != want {
		t.Errorf("CLAUDE.md =\n%s\nwant\n%s", got, want)
	}
	a, c, err = migrateMateInstructions(root)
	if err != nil || a || c {
		t.Errorf("second migrate = %v, %v, %v; want nothing written", a, c, err)
	}
}

// MR-ONCE: a Mate's AGENTS.md without the block is the person's: never
// written, even without the pointer; a missing one is created with it.
// witness: internal/content/mate_rules.go | _, werr := f.WriteString(line) → _, werr := f.WriteString("")
func TestMigrateMateInstructions_MrOnce_PersonsFileUntouched(t *testing.T) {
	t.Parallel()
	mine := "# Mine alone, pointer removed on purpose\n"
	root := mateRoot(t, mine, "")
	a, c, err := migrateMateInstructions(root)
	if err != nil || a || !c {
		t.Fatalf("migrate = %v, %v, %v; want only CLAUDE.md created", a, c, err)
	}
	if got := readText(t, filepath.Join(root, "AGENTS.md")); got != mine {
		t.Errorf("AGENTS.md written:\n%s", got)
	}
	if got := readText(t, filepath.Join(root, "CLAUDE.md")); got != "@AGENTS.md\n" {
		t.Errorf("CLAUDE.md = %q", got)
	}
	empty := mateRoot(t, "", "")
	if _, _, err := migrateMateInstructions(empty); err != nil {
		t.Fatal(err)
	}
	if got := readText(t, filepath.Join(empty, "AGENTS.md")); got != MateRulesPointer {
		t.Errorf("new AGENTS.md = %q", got)
	}
}

// The root is reached through a link, as init's "." is: the two texts of one
// path differ.
// witness: internal/content/mate_rules.go | OneFile(filepath.Dir(target), root) → filepath.Dir(target) == root
func TestMigrateMateInstructions_MRLINK_NewClaudeGetsThePointer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	www, root := filepath.Join(dir, "www"), filepath.Join(dir, "root")
	for name, target := range map[string]string{"by its name": "CLAUDE.md", "by its whole path": filepath.Join(www, "CLAUDE.md")} {
		if err := errors.Join(os.RemoveAll(www), os.RemoveAll(root), os.Mkdir(www, 0o755), os.Symlink(www, root),
			os.Symlink(target, filepath.Join(www, "AGENTS.md"))); err != nil {
			t.Fatal(err)
		}
		if _, _, err := migrateMateInstructions(root); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := readText(t, filepath.Join(www, "CLAUDE.md")); got != MateRulesPointer {
			t.Errorf("%s: CLAUDE.md = %q, want the pointer", name, got)
		}
	}
}

// MR-SAVED: a save made between zcp's read and its rename wins: the file is
// left as saved. Not parallel: it swaps writeManaged.
// witness: internal/content/refresh_agents.go | if !bytes.Equal(now, expect) { → if !bytes.Equal(now, expect) && false {
func TestMigrateMateInstructions_MrSaved_ConcurrentSaveWins(t *testing.T) {
	agents := agentMarkerBegin + "\nold\n" + agentMarkerEnd + "\n"
	root := mateRoot(t, agents, "@AGENTS.md\n")
	path := filepath.Join(root, "AGENTS.md")
	saved := agents + "A note saved meanwhile.\n"
	orig := writeManaged
	writeManaged = func(f *os.File, b []byte) error {
		if err := os.WriteFile(path, []byte(saved), 0o644); err != nil {
			return err
		}
		return orig(f, b)
	}
	t.Cleanup(func() { writeManaged = orig })
	if _, _, err := migrateMateInstructions(root); err == nil {
		t.Error("a rewrite over a save reported no error")
	}
	if got := readText(t, path); got != saved {
		t.Errorf("AGENTS.md =\n%s\nwant the saved text", got)
	}
}

// MR-KEEP: a refresh that could not read the pair records keeps the
// includes the rules file holds.
// witness: internal/content/refresh_agents.go | return keptRepoImports(string(old), "@../"), nil → return keptRepoImports(string(old), "@"), nil
func TestRefreshAgentsMD_MrKeep_KeepsIncludes(t *testing.T) {
	t.Parallel()
	root := mateRoot(t, "", "")
	if err := ReconcileInstructions(root, mateRT, RepoRead{dirs: []string{"appdev"}, complete: true}); err != nil {
		t.Fatal(err)
	}
	repos, err := ReadRepos(filepath.Join(root, ".zcp", "state"), mateRT, func(string) ([]string, error) {
		return nil, os.ErrNotExist
	})
	if err == nil {
		t.Fatal("a failed read of the records reported no error")
	}
	agents, claude := filepath.Join(root, "AGENTS.md"), filepath.Join(root, "CLAUDE.md")
	for _, on := range []bool{true, false, true} {
		rt := mateRT
		rt.MateEnabled = on
		if _, _, err := RefreshAgentContext(agents, claude, rt, false, repos); err != nil {
			t.Fatal(err)
		}
		path, want := claude, "@appdev/CLAUDE.md\n"
		if on {
			path, want = MateRulesPath(root), "@../appdev/CLAUDE.md\n"
		}
		if strings.Count(readText(t, path), want) != 1 {
			t.Errorf("%s lost the repository import", path)
		}
	}

	// A container can already have a newer wrapper beside the old Mate rules.
	off := mateRT
	off.MateEnabled = false
	wrapper := wrapManagedBlock(BuildClaudeWrapper(off, []string{"webdev"}))
	if err := os.WriteFile(claude, []byte(wrapper+"\n"+claudeWrapperLine), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := RefreshAgentContext(agents, claude, mateRT, false, repos); err != nil {
		t.Fatal(err)
	}
	rules := readText(t, MateRulesPath(root))
	if !strings.Contains(rules, "@../webdev/CLAUDE.md\n") || strings.Contains(rules, "@../appdev/CLAUDE.md\n") {
		t.Error("the old Mate list replaced the wrapper's current imports")
	}
}

// witness: internal/content/mate_rules.go | if line == "@AGENTS.md" { → if false {
func TestMigrateMateInstructions_MRSELF_IncludeOfItselfBecomesThePointer(t *testing.T) {
	t.Parallel()
	const agents, claude = "AGENTS.md", "CLAUDE.md"
	for _, tt := range []struct {
		name, link, before, want string
	}{
		{"the include alone", agents, "@AGENTS.md\n", MateRulesPointer},
		{"among a person's lines", agents, "mine\n@AGENTS.md\nmine too", "mine\n" + MateRulesPointer + "mine too"},
		{"without a newline at the end", agents, "mine\n@AGENTS.md", "mine\n" + MateRulesPointer},
		{"the rules are read already", agents, "@AGENTS.md\n@.zcp/AGENTS.zcp.md\n", "@AGENTS.md\n@.zcp/AGENTS.zcp.md\n"},
		{"a sentence that names the file", agents, "see @AGENTS.md\n", "see @AGENTS.md\n"},
		{"the link the other way", claude, "@AGENTS.md\n", "@AGENTS.md\n"},
	} {
		root := t.TempDir()
		file := map[string]string{agents: claude, claude: agents}[tt.link]
		if err := errors.Join(os.WriteFile(filepath.Join(root, file), []byte(tt.before), 0o600), os.Symlink(file, filepath.Join(root, tt.link))); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, _, err := migrateMateInstructions(root); err != nil {
				t.Fatalf("%s: %v", tt.name, err)
			}
			if got := readText(t, filepath.Join(root, file)); got != tt.want {
				t.Errorf("%s: the file holds %q, want %q", tt.name, got, tt.want)
			}
		}
	}
}

// witness: internal/content/mate_rules.go | reuseImport(text, from, to, line, line) → reuseImport(text, from, to, MateRulesPointer, line)
func TestRefreshAgentContext_MRReuse_OneImportBesideAnOldBlock(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		start, tool bool
	}{
		{true, false}, {false, false}, {true, true}, {false, true},
	} {
		root := mateRoot(t, "", "")
		agents, claude := filepath.Join(root, "AGENTS.md"), filepath.Join(root, "CLAUDE.md")
		repos := RepoRead{complete: true}
		if err := ReconcileInstructions(root, mateRT, repos); err != nil {
			t.Fatal(err)
		}
		lines := map[string]string{agents: MateRulesPointer, claude: claudeWrapperLine}
		for path, line := range lines {
			text := line + "\n" + readText(t, path) + "See " + line
			body := "old rules"
			if path == claude {
				body = claudeWrapperLine
			}
			if err := os.WriteFile(path, []byte(wrapManagedBlock(body)+"\n"+text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		for _, on := range []bool{tc.start, !tc.start, true} {
			rt := mateRT
			rt.MateEnabled = on
			var err error
			if tc.tool {
				_, err = RefreshClaudeWrapper(agents, claude, rt, repos)
			} else {
				_, _, err = RefreshAgentContext(agents, claude, rt, false, repos)
			}
			if err != nil {
				t.Fatal(err)
			}
			for path, line := range lines {
				got := readText(t, path)
				want := 1
				if !on && path == agents {
					want = 0
				}
				if !strings.HasSuffix(got, "See "+line) || strings.Count(got, line) != want+1 || strings.Contains(got, agentMarkerBegin) == on {
					t.Errorf("Mate %t, tool %t: %s lost a note or has the wrong number of imports", on, tc.tool, path)
				}
			}
		}
	}
}
