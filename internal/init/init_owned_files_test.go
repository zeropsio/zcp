package init_test

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/content"
	zcpinit "github.com/zeropsio/zcp/internal/init"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// tree is files by their path. "0600 text" is a file and its mode, "-> x" a
// link, "= x" a second name of the file x. A path ending in "/" is a folder
// and its mode.
type tree map[string]string

const historyBlock = "<!-- ZEROPS:REFLOG -->\n### 2026-05-01\n<!-- /ZEROPS:REFLOG -->\n"

func managedBlock(begin, body, end string) string {
	return begin + "\n" + strings.TrimRight(body, "\n") + "\n" + end + "\n"
}

// shortNames are the long texts a tree writes as one word.
func shortNames(t *testing.T, rt runtime.Info) *strings.Replacer {
	t.Helper()
	rules, err := content.BuildAgentsMD(rt, false)
	if err != nil {
		t.Fatal(err)
	}
	ssh, err := content.GetTemplate("ssh-config")
	if err != nil {
		t.Fatal(err)
	}
	zshenv, err := content.GetTemplate("zshenv")
	if err != nil {
		t.Fatal(err)
	}
	const begin, end = "<!-- ZCP:BEGIN -->", "<!-- ZCP:END -->"
	return strings.NewReplacer(
		"{RULES}", managedBlock(begin, rules, end),
		"{INCLUDE}", managedBlock(begin, "@AGENTS.md", end),
		"{OLD}", managedBlock(begin, "old rules", end),
		"{BEGIN}", begin+"\n",
		"{POINTER}", content.MateRulesPointer,
		"{IMPORT}", "@AGENTS.md\n",
		"{HISTORY}", historyBlock,
		"{SSH}", managedBlock("# ZCP:BEGIN", ssh, "# ZCP:END"),
		"{ZSHENV}", managedBlock("# ZCP:BEGIN", zshenv, "# ZCP:END"),
		"{OLDBLOCK}", managedBlock("# ZCP:BEGIN", "old", "# ZCP:END"),
		"{BEGINBLOCK}", "# ZCP:BEGIN\n",
	)
}

func (files tree) layOut(t *testing.T, root string, names *strings.Replacer) {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	mode := func(text string) os.FileMode {
		n, err := strconv.ParseUint(text, 8, 32)
		check(err)
		return os.FileMode(n)
	}
	check(os.MkdirAll(filepath.Join(root, "ws"), 0o755))
	for rel, value := range files {
		path := filepath.Join(root, rel)
		check(os.MkdirAll(filepath.Dir(path), 0o755))
		if strings.HasSuffix(rel, "/") {
			check(os.MkdirAll(path, 0o755))
		} else if target, ok := strings.CutPrefix(value, "-> "); ok {
			check(os.Symlink(target, path))
		} else if !strings.HasPrefix(value, "= ") {
			perm, text, _ := strings.Cut(value, " ")
			check(os.WriteFile(path, []byte(names.Replace(text)), 0o600))
			check(os.Chmod(path, mode(perm)))
		}
	}
	for rel, value := range files {
		path := filepath.Join(root, rel)
		if of, ok := strings.CutPrefix(value, "= "); ok {
			check(os.Link(filepath.Join(root, of), path))
		} else if strings.HasSuffix(rel, "/") {
			check(os.Chmod(path, mode(value)))
			t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
		}
	}
}

// diff is where root differs from files, a line each; empty when it does not.
func (files tree) diff(t *testing.T, root string, names *strings.Replacer) string {
	t.Helper()
	got := tree{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if d.IsDir() {
			if rel == filepath.Join("ws", ".zcp") {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type() == fs.ModeSymlink {
			target, err := os.Readlink(path)
			got[filepath.ToSlash(rel)] = "-> " + target
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		text, err := os.ReadFile(path)
		got[filepath.ToSlash(rel)] = "0" + strconv.FormatUint(uint64(info.Mode().Perm()), 8) + " " + string(text)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for rel, value := range files {
		if strings.HasSuffix(rel, "/") {
			continue
		}
		if want := names.Replace(value); got[rel] != want {
			b.WriteString(rel + "\n  is   " + strconv.Quote(got[rel]) + "\n  want " + strconv.Quote(want) + "\n")
		}
		delete(got, rel)
	}
	for rel, value := range got {
		b.WriteString(rel + " is new: " + strconv.Quote(value) + "\n")
	}
	return b.String()
}

// contextRow is one state of a workspace. alone and mate name only the files
// that differ after zcp ran there; the rest stays as laid out.
type contextRow struct {
	name        string
	files       tree
	alone, mate tree
	aloneFails  bool
	mateFails   bool
}

func runContextRows(t *testing.T, rows []contextRow) {
	t.Helper()
	for _, row := range rows {
		for _, env := range []struct {
			name    string
			rt      runtime.Info
			changes tree
			fails   bool
		}{
			{"alone", runtime.Info{}, row.alone, row.aloneFails},
			{"in a Mate", runtime.Info{InContainer: true, MateEnabled: true, ServiceName: "zcp"}, row.mate, row.mateFails},
		} {
			t.Run(row.name+"/"+env.name, func(t *testing.T) {
				t.Parallel()
				if row.files["ws/"] == "0555" && os.Geteuid() == 0 {
					t.Skip("root writes into any folder")
				}
				root, names := t.TempDir(), shortNames(t, env.rt)
				row.files.layOut(t, root, names)
				want := maps.Clone(row.files)
				if want == nil {
					want = tree{}
				}
				maps.Copy(want, env.changes)
				ws := filepath.Join(root, "ws")
				for _, run := range []string{"first init", "second init"} {
					if err := zcpinit.GenerateAgentContext(ws, env.rt); (err != nil) != env.fails {
						t.Errorf("%s: error %v, want one: %v", run, err, env.fails)
					}
					if diff := want.diff(t, root, names); diff != "" {
						t.Fatalf("after the %s:\n%s", run, diff)
					}
				}
				_, _, err := content.RefreshAgentContext(filepath.Join(ws, "AGENTS.md"), filepath.Join(ws, "CLAUDE.md"), env.rt, false, content.RepoRead{})
				if err != nil && !env.fails {
					t.Errorf("server start: %v", err)
				}
				if diff := want.diff(t, root, names); diff != "" {
					t.Errorf("after the server start:\n%s", diff)
				}
			})
		}
	}
}

// witness: internal/content/refresh_agents.go | return []byte(block + "\n" + text) → return []byte(block)
func TestAgentContext_OFKEEPS_OnlyZcpsPartChanges(t *testing.T) {
	t.Parallel()
	const agents, claude = "ws/AGENTS.md", "ws/CLAUDE.md"
	runContextRows(t, []contextRow{
		{
			name:  "neither file",
			alone: tree{agents: "0644 {RULES}", claude: "0644 {INCLUDE}"},
			mate:  tree{agents: "0644 {POINTER}", claude: "0644 {IMPORT}"},
		},
		{
			name:  "no block",
			files: tree{agents: "0644 mine\n", claude: "0600 mine\n"},
			alone: tree{agents: "0644 {RULES}\nmine\n", claude: "0600 {INCLUDE}\nmine\n"},
		},
		{
			name:  "no newline at the end",
			files: tree{agents: "0644 mine", claude: "0644 mine"},
			alone: tree{agents: "0644 {RULES}\nmine", claude: "0644 {INCLUDE}\nmine"},
		},
		{
			name:  "an old block",
			files: tree{agents: "0600 above\n{OLD}below\n", claude: "0600 above\n{OLD}below\n"},
			alone: tree{agents: "0600 above\n{RULES}below\n", claude: "0600 above\n{INCLUDE}below\n"},
			mate:  tree{agents: "0600 above\n{POINTER}below\n", claude: "0600 above\n{IMPORT}below\n"},
		},
		{
			name:  "read-only",
			files: tree{agents: "0444 mine\n", claude: "0444 above\n{OLD}"},
			alone: tree{agents: "0444 {RULES}\nmine\n", claude: "0444 above\n{INCLUDE}"},
			mate:  tree{claude: "0444 above\n{IMPORT}"},
		},
		{
			name:  "links",
			files: tree{agents: "-> ../else/a.md", claude: "-> ../else/c.md", "else/a.md": "0600 above\n{OLD}", "else/c.md": "0600 mine\n"},
			alone: tree{"else/a.md": "0600 above\n{RULES}", "else/c.md": "0600 {INCLUDE}\nmine\n"},
			mate:  tree{"else/a.md": "0600 above\n{POINTER}"},
		},
		{
			name:  "links to nothing",
			files: tree{agents: "-> ../else/a.md", claude: "-> ../else/c.md", "else/": "0755"},
			alone: tree{"else/a.md": "0644 {RULES}", "else/c.md": "0644 {INCLUDE}"},
		},
		{
			name:  "CLAUDE.md turned off by a link to a device",
			files: tree{agents: "0644 mine\n", claude: "-> " + os.DevNull},
			alone: tree{agents: "0644 {RULES}\nmine\n"},
		},
		{
			name:       "links to nothing in no folder",
			files:      tree{agents: "-> ../else/a.md", claude: "-> ../else/c.md"},
			aloneFails: true,
		},
		{
			name:       "links in a circle",
			files:      tree{agents: "-> CLAUDE.md", claude: "-> AGENTS.md"},
			aloneFails: true,
			mateFails:  true,
		},
		{
			name:  "a begin marker without an end",
			files: tree{agents: "0644 mine\n{BEGIN}old\nmine too\n", claude: "0644 mine\n"},
			alone: tree{agents: "0644 {RULES}\nmine\n{BEGIN}old\nmine too\n", claude: "0644 {INCLUDE}\nmine\n"},
		},
		{
			name:  "a begin marker without an end above a whole block",
			files: tree{agents: "0644 {BEGIN}old\nmine\n{OLD}", claude: "0644 {BEGIN}old\nmine\n{OLD}"},
			alone: tree{agents: "0644 {BEGIN}old\nmine\n{RULES}", claude: "0644 {BEGIN}old\nmine\n{INCLUDE}"},
			mate:  tree{agents: "0644 {BEGIN}old\nmine\n{POINTER}", claude: "0644 {BEGIN}old\nmine\n{IMPORT}"},
		},
		{
			name:  "an old history in CLAUDE.md",
			files: tree{claude: "0644 {OLD}\n{HISTORY}"},
			alone: tree{agents: "0644 {RULES}", claude: "0644 {INCLUDE}\n{HISTORY}"},
			mate:  tree{agents: "0644 {POINTER}", claude: "0644 {IMPORT}\n{HISTORY}"},
		},
		{
			name:       "a folder that cannot be written",
			files:      tree{agents: "0644 mine\n", claude: "0644 {OLD}", "ws/": "0555"},
			aloneFails: true,
			mateFails:  true,
		},
	})
}

// witness: internal/content/mate_rules.go | !OneFile(agentsPath, claudePath) → update == initialize || !OneFile(agentsPath, claudePath)
func TestAgentContext_OFONEFILE_RulesOnceAndNoInclude(t *testing.T) {
	t.Parallel()
	const agents, claude = "ws/AGENTS.md", "ws/CLAUDE.md"
	runContextRows(t, []contextRow{
		{
			name:  "CLAUDE.md links to AGENTS.md",
			files: tree{agents: "0600 mine\n", claude: "-> AGENTS.md"},
			alone: tree{agents: "0600 {RULES}\nmine\n"},
		},
		{
			name:  "CLAUDE.md links to AGENTS.md with an old block",
			files: tree{agents: "0644 above\n{OLD}below\n", claude: "-> AGENTS.md"},
			alone: tree{agents: "0644 above\n{RULES}below\n"},
			mate:  tree{agents: "0644 above\n{POINTER}below\n"},
		},
		{
			name:  "CLAUDE.md links to AGENTS.md that lost the rules to the include",
			files: tree{agents: "0644 above\n{INCLUDE}below\n", claude: "-> AGENTS.md"},
			alone: tree{agents: "0644 above\n{RULES}below\n"},
			mate:  tree{agents: "0644 above\n{POINTER}below\n"},
		},
		{
			name:  "CLAUDE.md links to no AGENTS.md",
			files: tree{claude: "-> AGENTS.md"},
			alone: tree{agents: "0644 {RULES}"},
			mate:  tree{agents: "0644 {POINTER}"},
		},
		{
			name:  "AGENTS.md links to CLAUDE.md",
			files: tree{agents: "-> CLAUDE.md", claude: "0644 above\n{OLD}"},
			alone: tree{claude: "0644 above\n{RULES}"},
			mate:  tree{claude: "0644 above\n{POINTER}"},
		},
		{
			name:  "AGENTS.md links to no CLAUDE.md",
			files: tree{agents: "-> CLAUDE.md"},
			alone: tree{claude: "0644 {RULES}"},
			mate:  tree{claude: "0644 {POINTER}"},
		},
		{
			name:  "both link to one file",
			files: tree{agents: "-> ../else/one.md", claude: "-> ../else/one.md", "else/one.md": "0600 mine\n"},
			alone: tree{"else/one.md": "0600 {RULES}\nmine\n"},
		},
		{
			name:  "both link to one that does not exist",
			files: tree{agents: "-> ../else/one.md", claude: "-> ../else/one.md", "else/": "0755"},
			alone: tree{"else/one.md": "0644 {RULES}"},
		},
		{
			name:  "two hard names, which a rewrite parts",
			files: tree{agents: "0644 mine\n", claude: "= ws/AGENTS.md"},
			alone: tree{agents: "0644 {RULES}\nmine\n", claude: "0644 {INCLUDE}\nmine\n"},
			mate:  tree{claude: "0644 mine\n"},
		},
	})
}

// witness: internal/content/mate_rules.go | if prior != nil { → if prior != nil && update != initialize {
// witness: internal/content/mate_rules.go | if shared { → if false {
// witness: internal/content/mate_rules.go | if err == nil && !shared && OneFile( → if err == nil && shared && OneFile(
func TestAgentContext_OFSwitch_OnlyTheCurrentReleaseRoute(t *testing.T) {
	t.Parallel()
	for _, start := range []struct {
		link string
		mate bool
	}{{"", true}, {"AGENTS.md", true}, {"CLAUDE.md", true}, {"AGENTS.md", false}, {"CLAUDE.md", false}} {
		link, root := start.link, t.TempDir()
		writePairs(t, root, workflow.NewServiceMeta("appdev", topology.PlanModeDev))
		agents, claude := filepath.Join(root, "AGENTS.md"), filepath.Join(root, "CLAUDE.md")
		wantImports := 1
		if link != "" {
			wantImports = 0
			target := map[string]string{"AGENTS.md": "CLAUDE.md", "CLAUDE.md": "AGENTS.md"}[link]
			if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
				t.Fatal(err)
			}
		}
		for _, on := range []bool{start.mate, false, true, false, false, true, true} {
			rt := runtime.Info{InContainer: true, MateEnabled: on, ServiceName: "zcp"}
			if err := zcpinit.GenerateAgentContext(root, rt); err != nil {
				t.Fatal(err)
			}
			a, err := os.ReadFile(agents)
			if err != nil {
				t.Fatal(err)
			}
			rules, err := os.ReadFile(content.MateRulesPath(root))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			n := strings.Count(string(a), content.MateRulesPointer)
			if on && (n != 1 || !strings.Contains(string(rules), `action="release"`) || strings.Contains(string(a), beginMarker)) {
				t.Errorf("link %q, Mate on: %d pointers, want one and only the Mate rules", link, n)
			}
			if !on && (n != 0 || len(rules) != 0 || !strings.Contains(string(a), `workflow="launch-production"`)) {
				t.Errorf("link %q, Mate off: %d pointers, %d bytes of Mate rules beside launch-production", link, n, len(rules))
			}
			if got := strings.Count(readCLAUDEMD(t, root), "@AGENTS.md\n"); got != wantImports {
				t.Errorf("link %q, Mate %t: %d imports of AGENTS.md", link, on, got)
			}
			loaded, repo := readCLAUDEMD(t, root), "@appdev/CLAUDE.md\n"
			if on {
				loaded, repo = string(rules), "@../appdev/CLAUDE.md\n"
			}
			if got := strings.Count(loaded, repo); got != 1 {
				t.Errorf("link %q, Mate %t: %d imports of the repository, want 1", link, on, got)
			}
			if link != "" && !content.OneFile(agents, claude) {
				t.Fatalf("lost link %s", link)
			}
		}
	}
}

// witness: internal/init/init.go | return upsertManagedSection(path, block, shellMarkerBegin, shellMarkerEnd) → return errors.Join(os.Remove(path), os.WriteFile(path, []byte(block), 0o644))
func TestSSHConfig_OFSSH_PersonsPartStays(t *testing.T) {
	personsPartStays(t, "home/.ssh/config", "../../else/file", "{SSH}", zcpinit.GenerateSSHConfig)
}

// witness: internal/init/init.go | filepath.Join(runtime.HomeDir(), ".zshenv") → filepath.Join(runtime.HomeDir(), ".zshrc")
func TestAgentsShell_OFZSHENV_PersonsPartStays(t *testing.T) {
	personsPartStays(t, "home/.zshenv", "../else/file", "{ZSHENV}", zcpinit.GenerateAgentsShell)
}

// personsPartStays runs write twice over the file config in each state a person
// can leave it in. link leads from config's folder to else/file, and section is
// zcp's section of the file.
func personsPartStays(t *testing.T, config, link, section string, write func(string, runtime.Info) error) {
	t.Helper()
	rows := []struct {
		name    string
		files   tree
		changes tree
	}{
		{"none", nil, tree{config: "0644 " + section}},
		{"no block", tree{config: "0600 mine"}, tree{config: "0600 mine\n\n" + section}},
		{"an old block", tree{config: "0600 mine\n{OLDBLOCK}below\n"}, tree{config: "0600 mine\n" + section + "below\n"}},
		{"a link", tree{config: "-> " + link, "else/file": "0600 {OLDBLOCK}mine\n"}, tree{"else/file": "0600 " + section + "mine\n"}},
		{"a link to nothing", tree{config: "-> " + link, "else/": "0755"}, tree{"else/file": "0644 " + section}},
		{"a begin marker without an end", tree{config: "0644 {BEGINBLOCK}old\nmine\n"}, tree{config: "0644 {BEGINBLOCK}old\nmine\n\n" + section}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			root, names := t.TempDir(), shortNames(t, runtime.Info{})
			row.files.layOut(t, root, names)
			if err := os.MkdirAll(filepath.Dir(filepath.Join(root, config)), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", filepath.Join(root, "home"))
			want := maps.Clone(row.files)
			if want == nil {
				want = tree{}
			}
			maps.Copy(want, row.changes)
			for _, run := range []string{"first", "second"} {
				if err := write("", runtime.Info{InContainer: true}); err != nil {
					t.Fatalf("%s init: %v", run, err)
				}
				if diff := want.diff(t, root, names); diff != "" {
					t.Fatalf("after the %s init:\n%s", run, diff)
				}
			}
		})
	}
}

// witness: internal/init/init.go | adapters.EnsureArrayContains(data, rule, "permissions", "allow") → data["permissions"] = map[string]any{"allow": []any{rule}}
func TestSettingsLocal_OFLOCAL_PersonsPermissionsStay(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // the start also writes the shell's aliases
	const own = "{\n  \"permissions\": {\n    \"allow\": [\n      \"mcp__zerops__*\"\n    ]\n  }\n}\n"
	for _, tt := range []struct{ name, before, want string }{
		{"no file", "", own},
		{"zcp's own file", `{"permissions":{"allow":["mcp__zerops__*"]}}`, `{"permissions":{"allow":["mcp__zerops__*"]}}`},
		{
			"a person's permissions and settings",
			`{"model":"opus","permissions":{"allow":["Bash(a && b)"],"deny":["Read(./.env)"]}}`,
			"{\n  \"model\": \"opus\",\n  \"permissions\": {\n    \"allow\": [\n      \"Bash(a && b)\",\n      \"mcp__zerops__*\"\n    ],\n    \"deny\": [\n      \"Read(./.env)\"\n    ]\n  }\n}\n",
		},
		{"a person's no to zcp", `{"permissions":{"allow":["mcp__zerops__*"],"deny":["mcp__zerops__*"]}}`, `{"permissions":{"allow":["mcp__zerops__*"],"deny":["mcp__zerops__*"]}}`},
		{"a comment", "{} // mine", "{} // mine"},
		{"another shape", `{"permissions":["Bash"]}`, `{"permissions":["Bash"]}`},
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, ".claude", "settings.local.json")
		if tt.before != "" {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tt.before), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		for start := 1; start <= 2; start++ {
			if err := zcpinit.Run(dir, runtime.Info{}); err != nil {
				t.Fatalf("%s: %v", tt.name, err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%s: %v", tt.name, err)
			}
			if string(got) != tt.want {
				t.Errorf("%s, start %d: %s\nwant %s", tt.name, start, got, tt.want)
			}
		}
	}
}

// witness: internal/init/init.go | return adapters.EditSecretJSONFile(path, → return adapters.EditJSONFile(path,
func TestRun_OFKEY_NewFileForTheKeyIsPrivate(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // the start also writes the shell's aliases
	for _, before := range []os.FileMode{0, 0o644} {
		dir := t.TempDir()
		want := map[string]os.FileMode{".mcp.json": 0o600, ".cursor/mcp.json": 0o600, ".cursor/cli.json": 0o644}
		if before != 0 {
			for path := range want {
				want[path] = before
				full := filepath.Join(dir, path)
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte("{}"), before); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := zcpinit.Run(dir, runtime.Info{}); err != nil {
			t.Fatal(err)
		}
		for path, mode := range want {
			info, err := os.Stat(filepath.Join(dir, path))
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != mode {
				t.Errorf("%s was %o, is %o, want %o", path, before, info.Mode().Perm(), mode)
			}
		}
	}
}
