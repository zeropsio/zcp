package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// witness: cmd/zcp/work_editor.go | if status == http.StatusNotFound { → if status == http.StatusFound {
func TestWorkEditor_WAEditor_MateReloadsOnlyTheEditorRoute(t *testing.T) {
	const editor = "mkdir install daemon-reload show stop reset-failed "
	for _, tt := range []struct {
		name, flag string
		replies    []int
		fail       bool
		want       string
	}{
		{"old config", "1", []int{502, 404}, false, editor + "GET render HUP GET"},
		{"current", "true", []int{404}, false, editor + "GET"},
		{"late", "1", []int{0, 302, 404}, false, editor + "refused GET render HUP GET"},
		{"render failed", "1", []int{200}, true, editor + "GET render"},
		{"off", "0", nil, false, ""},
		{"unchanged", "1", []int{200, 200, 200, 200, 200, 200}, false, editor + "GET render HUP" + strings.Repeat(" GET", 5)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ZCP_MATE_ENABLED", "1")
			path := filepath.Join(t.TempDir(), "store")
			if err := os.WriteFile(path, []byte(`{"ZCP_MATE_ENABLED":"`+tt.flag+`"}`), 0600); err != nil {
				t.Fatal(err)
			}
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				var calls []string
				d := workEditor{
					run: func(name string, args ...string) ([]byte, error) {
						if name == "systemctl" || args[0] == "mkdir" || args[0] == "install" {
							calls = append(calls, args[0])
							return []byte("42"), nil
						}
						if name == "sudo" && args[0] == "systemctl" {
							calls = append(calls, args[1])
							return nil, nil
						}
						if name != "sudo" || strings.Join(args, " ") != "env ZCP_MATE_ENABLED=1 "+self+" init nginx" {
							t.Errorf("unexpected command %s %v", name, args)
						}
						calls = append(calls, "render")
						if tt.fail {
							return nil, errors.New("render failed")
						}
						return nil, nil
					},
					probe: func(context.Context) (int, error) {
						if len(tt.replies) == 0 {
							t.Fatal("unexpected GET")
						}
						code := tt.replies[0]
						tt.replies = tt.replies[1:]
						if code == 0 {
							calls = append(calls, "refused")
							return 0, syscall.ECONNREFUSED
						}
						calls = append(calls, "GET")
						return code, nil
					},
					hup: func() error { calls = append(calls, "HUP"); return nil },
				}
				var log bytes.Buffer
				start := time.Now()
				probes := len(tt.replies)
				d.apply(path, &log)
				if probes > 0 && time.Since(start) != time.Duration(probes-1)*3*time.Second {
					t.Errorf("probe interval over %d calls: %v", probes, time.Since(start))
				}
				if (tt.fail || tt.name == "unchanged") && log.Len() == 0 {
					t.Error("missing nginx failure")
				}
				if got := strings.Join(calls, " "); got != tt.want {
					t.Errorf("got %q, want %q", got, tt.want)
				}
			})
		})
	}
}
