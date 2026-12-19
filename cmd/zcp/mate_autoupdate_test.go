package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zeropsio/zcp/internal/mate"
)

// non-parallel: the CLI reads process environment and writes os.Stdout.
// An uncrossed container has no updater after the loader's cut: status names none, offline.
func TestMateStatus_LocalStartup_CapabilityWithoutNetwork(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	seedInstalledBundle(t, home, "0.14.0")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer server.Close()
	t.Setenv("ZCP_MATE_MANIFEST_URL", server.URL)
	text := captureStdout(t, func() {
		if code := runMateStatus([]string{"--local", "--json"}); code != 0 {
			t.Fatalf("exit=%d", code)
		}
	})
	var result struct {
		Updater struct {
			Protocol int    `json:"protocol"`
			Phase    string `json:"phase"`
		} `json:"updater"`
	}
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatalf("startup made %d network calls", calls.Load())
	}
	if result.Updater.Protocol != 0 || result.Updater.Phase != "" {
		t.Fatalf("an uncrossed container named an updater: %+v", result.Updater)
	}
}

type capabilityTransport struct {
	status   int
	body     string
	err      error
	fallback http.RoundTripper
}

func (p capabilityTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path != "/api/mate/update/readiness" {
		return p.fallback.RoundTrip(req)
	}
	if p.err != nil {
		return nil, p.err
	}
	return &http.Response{StatusCode: p.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(p.body))}, nil
}

// non-parallel: the command reads process environment and writes os.Stdout.
// After the loader's cut a Mate container with no updater of its own (no zcp last-good) has none to start:
// the answer names the operator's crossing and starts nothing.
// witness: cmd/zcp/mate.go | return failMateUpdate(asJSON, notCrossedHint) → return 0
func TestMateUpdate_LcrossNoUpdater_NamesTheCrossing(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	containerEnv(t)
	bin := t.TempDir()
	launched := filepath.Join(t.TempDir(), "sudo-ran")
	writeFakeBin(t, filepath.Join(bin, "sudo"), "#!/bin/sh\necho \"$@\" > '"+launched+"'\n")
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	stdout, stderr := captureOutput(t, func() {
		if code := runMateUpdate([]string{"--automatic"}); code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
	})
	if !strings.Contains(stdout+stderr, "sudo zcp cross-loader") {
		t.Errorf("answer = %q %q, want the operator's crossing named", stdout, stderr)
	}
	if _, err := os.Stat(launched); err == nil {
		t.Error("nothing may be started")
	}
}

// A help request or a mistyped flag is answered before any action: no keep job
// runs, so the running Mate is never drained, replaced or restarted by
// `zcp mate update --help`.
func TestMateUpdate_HelpOrUnknownFlag_ChangesNothing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		status   int
		body     string
		wantCode int
		wantHelp bool
	}{
		{"--help with an updater-capable Mate", []string{"update", "--help"}, 200, `{"protocol":1}`, 0, true},
		{"-h with an updater-capable Mate", []string{"update", "-h"}, 200, `{"protocol":1}`, 0, true},
		{"unknown flag with an updater-capable Mate", []string{"update", "--bogus"}, 200, `{"protocol":1}`, 2, false},
		{"--help on the attended legacy path", []string{"update", "--help"}, 404, "not found", 0, true},
		{"unknown flag on the attended legacy path", []string{"update", "--bogus"}, 404, "not found", 2, false},
		{"unknown flag after a known one", []string{"update", "--json", "--bogus"}, 200, `{"protocol":1}`, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			containerEnv(t)
			seedInstalledBundle(t, home, "0.14.0")
			manifestAndTarballServer(t)
			writeFakeInstallTools(t)
			bin := t.TempDir()
			launched := filepath.Join(t.TempDir(), "sudo-ran")
			writeFakeBin(t, filepath.Join(bin, "sudo"), "#!/bin/sh\necho \"$@\" > '"+launched+"'\n")
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			old := http.DefaultTransport                                              // testhttp:shared mate's release reads use the defaults
			http.DefaultTransport = capabilityTransport{tc.status, tc.body, nil, old} // testhttp:shared mate's release reads use the defaults
			t.Cleanup(func() { http.DefaultTransport = old })                         // testhttp:shared mate's release reads use the defaults

			stdout, _ := captureOutput(t, func() {
				if code := runMateCmd(tc.args); code != tc.wantCode {
					t.Errorf("exit = %d, want %d", code, tc.wantCode)
				}
			})
			if _, err := os.Stat(launched); err == nil {
				t.Error("no keep job may be launched")
			}
			if version, err := mate.InstalledVersion(); err != nil || version != "0.14.0" {
				t.Errorf("installed = %q, %v; want 0.14.0 untouched", version, err)
			}
			if _, err := os.Stat(filepath.Join(home, ".zcp", "mate", "versions", manifestVersion)); err == nil {
				t.Errorf("version %s was staged", manifestVersion)
			}
			if gotHelp := strings.Contains(stdout, "usage: zcp mate update"); gotHelp != tc.wantHelp {
				t.Errorf("stdout = %q, usage printed = %v, want %v", stdout, gotHelp, tc.wantHelp)
			}
		})
	}
}
