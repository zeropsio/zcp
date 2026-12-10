// Tests for: what `zcp mate status` says about a restart (cmd/zcp/mate.go) —
// the zcp release this container runs against the one install.sh installs,
// and whether a restart is needed: zcp behind, or a Mate without updater
// protocol 1 that a restart moves onto it (docs/spec-mate.md §2.1d, §2.9).
//
// NOT parallel — every test redirects HOME, ZCP_UPDATE_URL, the
// container-detection env vars and http.DefaultTransport, all process-global.
package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// zcpReleaseServer is the zcp release source (GitHub's releases/latest, as
// ZCP_UPDATE_URL overrides it) redirecting to tag; an empty tag answers 403,
// as a refusing GitHub does. It counts the asks.
func zcpReleaseServer(t *testing.T, tag string) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/latest" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		if tag == "" {
			http.Error(w, "API rate limit exceeded", http.StatusForbidden)
			return
		}
		http.Redirect(w, r, "/tag/"+tag, http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZCP_UPDATE_URL", srv.URL)
	return &calls
}

// mateStatusJSON is the part of `zcp mate status --json` these tests read, with
// the raw keys so an absent key is told from a zero one.
type mateStatusJSON struct {
	ZCP *struct {
		Installed string `json:"installed"`
		Latest    string `json:"latest"`
		Behind    bool   `json:"behind"`
	} `json:"zcp"`
	raw map[string]json.RawMessage
}

func decodeStatus(t *testing.T, stdout string) mateStatusJSON {
	t.Helper()
	var got mateStatusJSON
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &got); err != nil {
		t.Fatalf("status JSON %q: %v", stdout, err)
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &got.raw); err != nil {
		t.Fatalf("status JSON %q: %v", stdout, err)
	}
	return got
}

// TestRunMateStatus_ZCPRelease_BehindFromTheCachedLatest: status always
// reports this zcp, against the release install.sh installs, read from its
// source on every status; --local answers from the release an earlier status
// read. An unknown release reads latest "" and behind false, and a dev build
// with no dev pin is behind any release newer than its base.
func TestRunMateStatus_ZCPRelease_BehindFromTheCachedLatest(t *testing.T) {
	type zcpWant struct {
		installed, latest string
		behind            bool
	}
	tests := []struct {
		name      string
		installed string   // this zcp's version
		lastRead  string   // the release an earlier status read ("" = none)
		source    string   // what the release source answers now ("" = it fails)
		args      []string // after "status"
		wantZCP   zcpWant
		wantCalls int32 // asks of the release source by this status
	}{
		{"latest unknown", "v9.220.0", "", "", []string{"--json"},
			zcpWant{"v9.220.0", "", false}, 1},
		{"local reads only the last read", "v9.220.0", "v9.226.0", "v9.227.0", []string{"--json", "--local"},
			zcpWant{"v9.220.0", "v9.226.0", true}, 0},
		{"local with nothing read is unknown", "v9.220.0", "", "v9.227.0", []string{"--json", "--local"},
			zcpWant{"v9.220.0", "", false}, 0},
		{"unpinned dev build is behind a release", "dev", "v9.226.0", "v9.227.0", []string{"--json"},
			zcpWant{"dev", "v9.227.0", true}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("serviceId", "")
			manifestAndTarballServer(t)
			if tt.lastRead != "" {
				zcpReleaseServer(t, tt.lastRead)
				captureStdout(t, func() { runMateStatusFor([]string{"--json"}, "v1.0.0") })
			}
			calls := zcpReleaseServer(t, tt.source)

			stdout := captureStdout(t, func() {
				if code := runMateStatusFor(tt.args, tt.installed); code != 0 {
					t.Errorf("exit %d, want 0", code)
				}
			})
			got := decodeStatus(t, stdout)
			switch {
			case got.ZCP == nil:
				t.Errorf("zcp absent, want %+v: the key is always present", tt.wantZCP)
			case got.ZCP.Installed != tt.wantZCP.installed || got.ZCP.Latest != tt.wantZCP.latest || got.ZCP.Behind != tt.wantZCP.behind:
				t.Errorf("zcp = %+v, want %+v", *got.ZCP, tt.wantZCP)
			}
			var zcpKeys map[string]json.RawMessage
			_ = json.Unmarshal(got.raw["zcp"], &zcpKeys)
			for _, key := range []string{"installed", "latest", "behind"} {
				if _, ok := zcpKeys[key]; !ok {
					t.Errorf("zcp = %s has no %q key; installed, latest and behind are always present", got.raw["zcp"], key)
				}
			}
			if n := calls.Load(); n != tt.wantCalls {
				t.Errorf("release source asked %d times, want %d", n, tt.wantCalls)
			}
		})
	}
}

// TestRunMateStatus_Text_ZCPBehind_OneAddedLine: the text status says what
// the JSON says — one line naming the newer zcp and the restart that installs
// it, and nothing about zcp when it is current.
func TestRunMateStatus_Text_ZCPBehind_OneAddedLine(t *testing.T) {
	tests := []struct {
		name      string
		installed string
		release   string
		want      string // the zcp line ("" = none)
	}{
		{"behind", "v9.220.0", "v9.226.0", "zcp: installed v9.220.0, v9.226.0 available; the updater installs it once the Mate is idle"},
		{"current", "v9.226.0", "v9.226.0", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("serviceId", "")
			manifestAndTarballServer(t)
			zcpReleaseServer(t, tt.release)
			stdout := captureStdout(t, func() {
				if code := runMateStatusFor(nil, tt.installed); code != 0 {
					t.Errorf("exit %d, want 0", code)
				}
			})
			var zcpLines []string
			for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
				if strings.HasPrefix(line, "zcp") || strings.Contains(line, "restart") {
					zcpLines = append(zcpLines, line)
				}
			}
			switch {
			case tt.want == "" && len(zcpLines) != 0:
				t.Errorf("text status %q names zcp or a restart: %q", stdout, zcpLines)
			case tt.want != "" && (len(zcpLines) != 1 || zcpLines[0] != tt.want):
				t.Errorf("text status %q, want exactly one line %q", stdout, tt.want)
			}
		})
	}
}
