package ops

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// Every Node the command starts gets the service's heap, and the service's
// other NODE_OPTIONS stay; a heap size already there, or one the command sets
// itself, stands, and with the maximum unknown nothing is set.
// witness: internal/ops/node_heap.go | *max[-_]old[-_]space[-_]size*|*max[-_]heap[-_]size*) ;; → *max[-_]old[-_]space[-_]size*) ;;
func TestNodeHeap_NhFollows_TheServiceUnlessASizeIsSet(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	writeFakeSudo(t, bin, filepath.Join(t.TempDir(), "sudo-args"), 0)
	show := []string{"/bin/sh", "-c", `echo "$NODE_OPTIONS"`}
	two := NodeHeap{MaxRAMGB: 2, LimitMB: 1536}
	for _, tc := range []struct {
		name string
		heap NodeHeap
		argv []string
		env  string
		want string
	}{
		{"nothing set", two, show, "NODE_ENV=x", "--max-old-space-size=1536"},
		{"other options", two, show, "NODE_OPTIONS=--enable-source-maps", "--enable-source-maps --max-old-space-size=1536"},
		{"the service's own", two, show, "NODE_OPTIONS=--max-old-space-size=300", "--max-old-space-size=300"},
		{"its other spelling", two, show, "NODE_OPTIONS=--max_old_space_size=300", "--max_old_space_size=300"},
		{"its whole heap", two, show, "NODE_OPTIONS=--max-heap-size=384 --max-semi-space-size=8", "--max-heap-size=384 --max-semi-space-size=8"},
		{"the command's own", two, []string{"/bin/sh", "-c", `NODE_OPTIONS=--max-old-space-size=9; echo "$NODE_OPTIONS"`}, "NODE_ENV=x", "--max-old-space-size=9"},
		{"maximum unknown", NodeHeap{}, show, "NODE_ENV=x", ""},
	} {
		stdout, stderr, code := runScoped(t, BuildServiceRunCommand(t.TempDir(), tc.argv, tc.heap, ""), bin, "", tc.env)
		if got := strings.TrimSpace(stdout); code != 0 || got != tc.want {
			t.Errorf("%s: exit %d, NODE_OPTIONS %q, stderr %q; want %q", tc.name, code, got, stderr, tc.want)
		}
	}
}

// witness: internal/ops/lease_overlay.go | r.overlay[nodeOptions] = values.nodeOptions → _ = values.nodeOptions
func TestLeaseOverlay_NhDevServer_AServerGetsThePoolsHeap(t *testing.T) {
	t.Parallel()
	const plain = "zerops:\n  - setup: webpool\n    run:\n      base: nodejs@22\n"
	const heap = "--max-old-space-size=1536"
	row := func(value string) []platform.ServiceEnvVar {
		return []platform.ServiceEnvVar{{Key: "NODE_OPTIONS", Content: value, Type: platform.ServiceEnvUser}}
	}
	masked := row("")
	masked[0].Masked, masked[0].Sensitive = true, true
	for _, tc := range []struct {
		name    string
		yaml    string
		service []platform.ServiceEnvVar
		shared  string
		maxRAM  float64
		want    string
	}{
		{name: "nothing set", yaml: plain, maxRAM: 2, want: heap},
		{name: "options its setup sets", yaml: branchYAML("NODE_OPTIONS: --enable-source-maps"), maxRAM: 2, want: "--enable-source-maps " + heap},
		{name: "options its service sets", yaml: plain, service: row("--no-warnings"), shared: "--trace-gc", maxRAM: 2, want: "--no-warnings " + heap},
		{name: "options the project sets", yaml: plain, shared: "--trace-gc", maxRAM: 2, want: "--trace-gc " + heap},
		{name: "a size its service sets", yaml: plain, service: row("--max-heap-size=300"), maxRAM: 2},
		{name: "a size the project sets", yaml: plain, shared: "--max_old_space_size=300", maxRAM: 2},
		{name: "options zcp cannot read", yaml: plain, service: masked, maxRAM: 2},
		{name: "a size only the build sets", yaml: plain + "    build:\n      envVariables:\n        NODE_OPTIONS: --max-old-space-size=4096\n", maxRAM: 2, want: heap},
		{name: "maximum unknown", yaml: plain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			web := platform.ServiceStack{ID: "svc-web", Name: "webpool", ProjectID: "p1", CustomAutoscaling: &platform.CustomAutoscaling{MaxRAM: tc.maxRAM},
				ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: "v2"}}
			client := branchClient(nil, nil).WithServices([]platform.ServiceStack{web}).WithServiceEnv("svc-web", tc.service)
			if tc.shared != "" {
				client.WithProjectEnv([]platform.ProjectEnvVar{{Key: "NODE_OPTIONS", Content: tc.shared}})
			}
			if got := branchReach(t, client, tc.yaml, "").overlay["NODE_OPTIONS"]; got != tc.want {
				t.Errorf("NODE_OPTIONS = %q, want %q", got, tc.want)
			}
		})
	}
}
