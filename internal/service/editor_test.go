package service

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/testexec"
)

// witness: internal/service/service.go | name == "vscode" && editor.disabled() → name == "nginx" && editor.disabled()
func TestStart_MLEditor_MateWaitsForStop(t *testing.T) {
	for _, tt := range []struct {
		name, process, store string
		crossed, off         bool
	}{
		{"process", "1", "{}", false, true},
		{"store", "", `{"ZCP_MATE_ENABLED":"true"}`, false, true},
		{"off", "", `{"ZCP_MATE_ENABLED":"0"}`, true, false},
		{"unreadable", "", "", false, false},
		{"loader", "", "", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			t.Setenv("ZCP_MATE_ENABLED", tt.process)
			SetMateStorePath(filepath.Join(dir, "store"))
			t.Cleanup(ResetMateStorePath)
			if tt.store != "" {
				if err := os.WriteFile(mateStorePath, []byte(tt.store), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := testexec.WriteFile(filepath.Join(dir, "code-server"), []byte("#!/bin/sh\n"), 0755); err != nil {
				t.Fatal(err)
			}
			var calls, argv []string
			old := tuneFunc
			SetTuneFunc(func(string, int) error { calls = append(calls, "tune"); return nil })
			SetRunFunc(func(_ string, args, _ []string) error { argv = args; return nil })
			t.Cleanup(func() { tuneFunc = old; ResetRunFunc() })
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := context.WithCancel(context.Background())
				defer stop()
				editor := editorLaunch{
					crossed: func() bool { return tt.crossed },
					notify:  func() (context.Context, context.CancelFunc) { calls = append(calls, "notify"); return ctx, stop },
					run: func(name string, args ...string) ([]byte, error) {
						if name == "sudo" && args[0] == "install" {
							calls = append(calls, "install")
							return nil, nil
						}
						calls = append(calls, name+" "+strings.Join(args, " "))
						return []byte("42"), nil
					},
				}
				done := make(chan error, 1)
				go func() { done <- start("vscode", editor) }()
				synctest.Wait()
				if tt.off {
					select {
					case err := <-done:
						t.Fatalf("returned before stop: %v, calls %v, argv %v", err, calls, argv)
					default:
					}
					want := []string{
						"notify",
						"sudo mkdir -p /etc/systemd/system/zerops@vscode.service.d",
						"install",
						"sudo systemctl daemon-reload",
						"systemctl show -p MainPID --value zerops@vscode.service",
						"sudo systemctl stop --no-block zerops@vscode.service",
						"sudo systemctl reset-failed zerops@vscode.service",
					}
					if len(argv) != 0 || !slices.Equal(calls, want) {
						t.Errorf("calls %v, argv %v", calls, argv)
					}
					stop()
				} else if !slices.Equal(calls, []string{"tune"}) || strings.Join(argv, " ") != "code-server --auth none --host 127.0.0.1 --port 8081 --disable-workspace-trust /var/www" {
					t.Errorf("calls %v, argv %v", calls, argv)
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

// ML-LOADER-OFF — a Mate turned off at the loader does not keep the editor away.
//
// witness: internal/service/service.go | return st.Enabled == nil || *st.Enabled → return st.Enabled != nil || true
func TestLoaderKeepsMate_MLLoaderOff_LoaderWasAsked(t *testing.T) {
	for _, tt := range []struct {
		name, state string
		want        bool
	}{
		{"absent", "", false},
		{"unreadable", "{", true},
		{"on", `{"schema":1}`, true},
		{"off", `{"schema":1,"enabled":false}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := loader.Store{Dir: t.TempDir()}
			if tt.state != "" {
				if err := os.WriteFile(s.StatePath(), []byte(tt.state), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if got := loaderKeepsMate(s); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}
