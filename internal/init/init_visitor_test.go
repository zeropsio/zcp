package init_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	zcpinit "github.com/zeropsio/zcp/internal/init"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/testexec"
)

// VV-WHO: a shell that a person opens on a terminal through Zerops's daemon
// asks for the visitor's line once; no other shell gets a byte of it.
// witness: internal/content/templates/visitor | && [ -t 0 ] && [ -t 1 ] → && true
// witness: internal/content/templates/visitor | zerops-zembed:*c*) ;; → zerops-zembed:*C*) ;;
// witness: internal/content/templates/visitor | [ -z "${ZSH_EXECUTION_STRING+set}" ] → true
// witness: internal/content/templates/visitor | zerops-zembed:*i*) → *:*i*)
// witness: internal/content/templates/visitor | export ZCP_VISITOR_TOLD=1 → true
// witness: internal/init/init.go | if rt.MateEnabled && rt.InContainer { → if rt.InContainer {
// witness: internal/init/init_container.go | if err := generateAliases(baseDir, rt); err != nil { → if err := error(nil); err != nil {
func TestVisitorShell_VVWho_OnlyAPersonsFirstShellAsks(t *testing.T) {
	const person = "zerops-zembed"
	for name, tc := range map[string]struct {
		parent   string
		mateOff  bool
		terminal bool
		shell    []string
		// inner is a second shell that the first one starts.
		inner bool
		typed string
		want  int
	}{
		"a person's shell":           {parent: person, terminal: true, shell: []string{"bash", "-i"}, want: 1},
		"a shell inside that shell":  {parent: person, terminal: true, shell: []string{"bash", "-i"}, inner: true, want: 1},
		"one command on a terminal":  {parent: person, terminal: true, shell: []string{"bash", "-i", "-c", "echo only"}},
		"one command in zsh":         {parent: person, terminal: true, shell: []string{"zsh", "-i", "-c", "echo only"}},
		"one command":                {parent: person, shell: []string{"bash", "-i", "-c", "echo only"}},
		"a script on stdin":          {parent: person, shell: []string{"bash", "-i"}, typed: "echo only\n"},
		"a tmux pane":                {parent: "tmux: server", terminal: true, shell: []string{"bash", "-i"}},
		"the Mate's own terminal":    {parent: "node", terminal: true, shell: []string{"bash", "-i"}},
		"a parent that has ended":    {terminal: true, shell: []string{"bash", "-i"}},
		"a server with Mate off":     {parent: person, mateOff: true, terminal: true, shell: []string{"bash", "-i"}},
		"a person's zsh, if present": {parent: person, terminal: true, shell: []string{"zsh", "-i"}, want: 1},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := exec.LookPath(tc.shell[0]); err != nil {
				t.Skip(tc.shell[0] + " is not installed")
			}
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("ZDOTDIR", home)
			t.Setenv("ZCP_VISITOR_TOLD", "")
			if err := os.WriteFile(filepath.Join(home, ".zshrc"), []byte("# mine\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			zcpinit.RunAgentAdapters(t.Context(), t.TempDir(), runtime.Info{InContainer: true, MateEnabled: !tc.mateOff}, func(string) string { return "" })

			// The block names the container's own paths; here they are the case's.
			comm, zcp := filepath.Join(home, "comm"), filepath.Join(home, "zcp")
			if tc.parent != "" {
				if err := os.WriteFile(comm, []byte(tc.parent+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := testexec.WriteFile(zcp, []byte("#!/bin/sh\necho \"TOLD $*\"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			aliases := filepath.Join(home, ".config", "zerops", "aliases")
			block, err := os.ReadFile(aliases)
			if err != nil {
				t.Fatal(err)
			}
			placed := strings.NewReplacer("/proc/$PPID/comm", comm, "/usr/local/bin/zcp", zcp).Replace(string(block))
			if err := os.WriteFile(aliases, []byte(placed), 0o600); err != nil {
				t.Fatal(err)
			}

			if tc.inner {
				rc := filepath.Join(home, ".bashrc")
				lines, err := os.ReadFile(rc)
				if err != nil {
					t.Fatal(err)
				}
				lines = append(lines, "[ -z \"$INNER\" ] || exit 0\nINNER=1 bash -i\n"...)
				if err := os.WriteFile(rc, lines, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			argv := tc.shell
			if tc.terminal {
				argv = append([]string{"script", "-q", "/dev/null"}, tc.shell...)
				if goruntime.GOOS == "linux" {
					argv = []string{"script", "-qec", "'" + strings.Join(tc.shell, "' '") + "'", "/dev/null"}
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // G204: the case's own command
			cmd.Stdin = strings.NewReader(tc.typed + "exit\n")
			var stdout strings.Builder
			cmd.Stdout = &stdout
			if err := cmd.Run(); err != nil {
				t.Fatalf("%v: %v\n%s", argv, err, stdout.String())
			}
			if got := strings.Count(stdout.String(), "TOLD visitor"); got != tc.want {
				t.Errorf("the line was asked for %d times, want %d:\n%s", got, tc.want, stdout.String())
			}
			if !tc.terminal && stdout.String() != "only\n" {
				t.Errorf("stdout = %q, want the command's bytes alone", stdout.String())
			}
		})
	}
}
