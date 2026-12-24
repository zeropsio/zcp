//go:build linux || darwin

// Tests for: internal/devsup/own_run.go and the supervisor's use of it.
package devsup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// heldSupervisor decides what each server runs and starts none of them.
func heldSupervisor(t *testing.T, root, state string) *Supervisor {
	t.Helper()
	s, err := New(Config{Root: root, StateDir: state, PreviousRun: func() (string, bool) { return "", false }})
	if err != nil {
		t.Fatal(err)
	}
	s.closed = true
	s.Boot()
	return s
}

func declareWeb(t *testing.T, root, command string) string {
	t.Helper()
	text := `{"version":1,"servers":[{"name":"web","port":3000,"command":"` + command + `","cwd":"apps/web","watch":{"paths":["apps/web"]}}]}`
	file := filepath.Join(root, DeclarationPath)
	if err := os.MkdirAll(filepath.Join(root, "apps/web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return text
}

// witness: internal/devsup/supervisor_unix.go | sv.own = own → sv.own = nil
// witness: internal/devsup/supervisor_unix.go | } else if p.Replaces != nil { → } else if false {
func TestOwnRun_ORCopy_ADeclaredServersRunStaysInTheCopy(t *testing.T) {
	t.Parallel()
	root, state := t.TempDir(), t.TempDir()
	declared := declareWeb(t, root, "vite")
	s := heldSupervisor(t, root, state)
	if err := s.RunEntry(Server{Name: "web", Command: "vite --debug", Cwd: "apps/web", Port: 3000, HealthPath: "/ready"}); err != nil {
		t.Fatalf("run of a declared server: %v", err)
	}
	for _, tt := range []struct {
		when string
		s    *Supervisor
	}{{"after the run", s}, {"after a supervisor restart", heldSupervisor(t, root, state)}} {
		spec := tt.s.servers["web"].spec
		if spec.Command != "vite --debug" || spec.HealthPath != "/ready" || spec.Watch == nil {
			t.Errorf("%s the copy runs %+v, want its own command and the entry's watch", tt.when, spec)
		}
		got := tt.s.State().Servers["web"]
		if got.Source != SourceDeclared || got.Command != "vite --debug" || got.Replaces == nil || got.Replaces.Command != "vite" {
			t.Errorf("%s the state says %+v, want a declared server whose own command replaces vite", tt.when, got)
		}
	}
	if file, err := os.ReadFile(filepath.Join(root, DeclarationPath)); err != nil || string(file) != declared {
		t.Errorf("the declaration is now %s (%v), want it untouched", file, err)
	}
}

// witness: internal/devsup/own_run.go | !o.over.SameRun(entry) → false
// witness: internal/devsup/own_run.go | spec.SameRun(entry) { → spec.Name == "" {
func TestOwnRun_ORNewer_TheDeclarationComesBack(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		back func(t *testing.T, root string, s *Supervisor)
		want string
	}{
		{"the entry is edited", func(t *testing.T, root string, s *Supervisor) {
			t.Helper()
			declareWeb(t, root, "vite --host")
			s.Reload()
		}, "vite --host"},
		{"the entry's own command is run", func(t *testing.T, _ string, s *Supervisor) {
			t.Helper()
			if err := s.RunEntry(Server{Name: "web", Command: "vite", Cwd: "apps/web", Port: 3000}); err != nil {
				t.Fatal(err)
			}
		}, "vite"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			declareWeb(t, root, "vite")
			s := heldSupervisor(t, root, t.TempDir())
			if err := s.RunEntry(Server{Name: "web", Command: "vite --debug", Cwd: "apps/web", Port: 3000}); err != nil {
				t.Fatal(err)
			}
			tt.back(t, root, s)
			if got := s.servers["web"].spec.Command; got != tt.want {
				t.Errorf("the copy runs %q, want %q", got, tt.want)
			}
			if got := s.State().Servers["web"]; got.Replaces != nil || got.Command != "" {
				t.Errorf("the state still names an own run: %+v", got)
			}
		})
	}
}

// witness: internal/devsup/own_run.go | run.Port != 0 && run.Port != entry.Port → false
func TestOwnRun_ORPort_AnotherPortIsRefused(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	declareWeb(t, root, "vite")
	s := heldSupervisor(t, root, t.TempDir())
	err := s.RunEntry(Server{Name: "web", Command: "vite --port 4000", Cwd: "apps/web", Port: 4000})
	if err == nil || !strings.Contains(err.Error(), DeclarationPath) || !strings.Contains(err.Error(), "3000") {
		t.Errorf("run on port 4000 answered %v, want a refusal naming the declared port and its file", err)
	}
	if got := s.State().Servers["web"]; got.Replaces != nil || s.servers["web"].spec.Command != "vite" {
		t.Errorf("a refused run changed the copy: %+v", got)
	}
}
