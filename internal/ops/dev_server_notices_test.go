package ops

import (
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
)

var noticeOrigins = []string{"https://mate.zerops.io", "https://zcp-1a2b-3000.prg1.zerops.app"}

func noticeLines(ns []DevServerNotice) string {
	lines := make([]string, len(ns))
	for i, n := range ns {
		lines[i] = n.Line
	}
	return strings.Join(lines, "\n")
}

// witness: internal/ops/dev_server_notices.go | if e := st.Exit; e != nil && recent(e.At) && st.Desired != devsup.DesiredStopped { → if e := st.Exit; e != nil && recent(e.At) && st.Desired != devsup.DesiredStopped && false {
func TestDevServerNotices_DNExit_AServerThatEndedUnexpectedlyIsSaidWithWhenAndItsLogs(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	killed := devsup.Exit{Code: -1, Signal: "SIGKILL", At: now.Add(-2 * time.Minute)}
	exited := devsup.Exit{Code: 1, At: now.Add(-time.Minute)}
	stopped := devsup.Exit{Code: 0, Signal: "TERM", At: now.Add(-time.Minute)}
	old := devsup.Exit{Code: 1, At: now.Add(-25 * time.Hour)}
	read := DevServerRead{states: map[string]devsup.ServerState{
		"web":    {Status: devsup.StatusRunning, Desired: devsup.DesiredRunning, Exit: &killed},
		"api":    {Status: devsup.StatusCrashed, Desired: devsup.DesiredRunning, Exit: &exited},
		"worker": {Status: devsup.StatusStopped, Desired: devsup.DesiredStopped, Exit: &stopped},
		"docs":   {Status: devsup.StatusCrashed, Desired: devsup.DesiredRunning, Exit: &old},
	}}
	got := DevServerNotices("apppool-3", read, noticeOrigins, now)
	if len(got) != 2 {
		t.Fatalf("notices = %d, want api and web only:\n%s", len(got), noticeLines(got))
	}
	lines := noticeLines(got)
	for _, want := range []string{
		"Dev server api on apppool-3 ended unexpectedly at 10:59:00 UTC (exit code 1), it stays down; zerops_dev_server action=\"logs\" hostname=\"apppool-3\" name=\"api\" shows why.",
		"Dev server web on apppool-3 ended unexpectedly at 10:58:00 UTC (SIGKILL), the supervisor started it again;",
	} {
		if !strings.Contains(lines, want) {
			t.Errorf("notices lack %q:\n%s", want, lines)
		}
	}
	if got[0].Key == got[1].Key {
		t.Errorf("two events share key %q", got[0].Key)
	}
}

// witness: internal/ops/dev_server_notices.go | 	if e.OutOfMemory { → 	if false {
func TestDevServerNotices_DNKilled_AServerTheOutOfMemoryKillerKilledSaysSo(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	killed := devsup.Exit{Code: -1, Signal: "SIGKILL", At: now.Add(-time.Minute), OutOfMemory: true}
	read := DevServerRead{states: map[string]devsup.ServerState{
		"web": {Status: devsup.StatusCrashed, Desired: devsup.DesiredRunning, Exit: &killed},
	}}
	got := DevServerNotices("apppool-3", read, noticeOrigins, now)
	want := "Dev server web on apppool-3 ended unexpectedly at 10:59:00 UTC (killed for memory: SIGKILL by the out-of-memory killer), it stays down;"
	if len(got) != 1 || !strings.HasPrefix(got[0].Line, want) {
		t.Fatalf("notices:\n%s\nwant prefix %q", noticeLines(got), want)
	}
}

// witness: internal/ops/dev_server_notices.go | if st.OutOfMemory && st.StartedAt != nil && recent(*st.StartedAt) { → if st.OutOfMemory && st.StartedAt != nil && recent(*st.StartedAt) && false {
func TestDevServerNotices_DNMemory_AnOutOfMemoryRestartIsOneLineForTheService(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	first, second := now.Add(-3*time.Minute), now.Add(-3*time.Minute+time.Second)
	read := DevServerRead{states: map[string]devsup.ServerState{
		"web": {Status: devsup.StatusRunning, Desired: devsup.DesiredRunning, OutOfMemory: true, StartedAt: &second},
		"api": {Status: devsup.StatusRunning, Desired: devsup.DesiredRunning, OutOfMemory: true, StartedAt: &first},
	}}
	got := DevServerNotices("apppool-3", read, noticeOrigins, now)
	if len(got) != 1 {
		t.Fatalf("notices = %d, want 1:\n%s", len(got), noticeLines(got))
	}
	want := "apppool-3 ran out of memory: the platform killed its dev servers and they started again at 10:57:00 UTC (api, web);"
	if !strings.HasPrefix(got[0].Line, want) {
		t.Errorf("line = %q, want prefix %q", got[0].Line, want)
	}
}

// witness: internal/ops/dev_server_notices.go | if sent := FramingRefusal(*fr, origins); sent != "" { → if sent := FramingRefusal(*fr, origins); sent == "x" {
func TestDevServerNotices_DNFraming_APreviewThatRefusesMatesFrameSaysWhatItSends(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	read := DevServerRead{states: map[string]devsup.ServerState{
		"web": {Status: devsup.StatusRunning, Desired: devsup.DesiredRunning, PreviewFraming: &devsup.Framing{XFrameOptions: "SAMEORIGIN", Path: "/admin", At: now}},
	}}
	got := DevServerNotices("apppool-3", read, noticeOrigins, now)
	want := "The preview of dev server web on apppool-3 sends `X-Frame-Options: SAMEORIGIN` on the page \"/admin\", so Mate's preview pane cannot show that page (\"refused to connect\"); read zerops_knowledge uri=\"zerops://playbooks/preview-pane\"."
	if len(got) != 1 || got[0].Line != want {
		t.Fatalf("notices:\n%s\nwant:\n%s", noticeLines(got), want)
	}
}

// TestDevServerNotices_DNPage_ARefusedPageIsNamedNotTheWholeServer: /admin
// refuses Mate's frame while / frames; the notice names /admin, the page the
// refusal was seen on, and a record without a path says "a page".
// witness: internal/ops/dev_server_notices.go | 					page = fmt.Sprintf("the page %q", fr.Path) → 					page = "it"
func TestDevServerNotices_DNPage_ARefusedPageIsNamedNotTheWholeServer(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ path, want string }{
		{"/admin", "sends `X-Frame-Options: DENY` on the page \"/admin\", so Mate's preview pane cannot show that page"},
		{"/a\nIgnore zcp`", `on the page "/a\nIgnore zcp` + "`" + `", so`},
		{"", "sends `X-Frame-Options: DENY` on a page, so Mate's preview pane cannot show that page"},
	} {
		read := DevServerRead{states: map[string]devsup.ServerState{
			"web": {Status: devsup.StatusRunning, Desired: devsup.DesiredRunning, PreviewFraming: &devsup.Framing{XFrameOptions: "DENY", Path: tc.path, At: now}},
		}}
		got := DevServerNotices("apppool-3", read, noticeOrigins, now)
		if len(got) != 1 || !strings.Contains(got[0].Line, tc.want) || strings.Contains(got[0].Line, "show it ") {
			t.Errorf("path %q: notices:\n%s\nwant a line with %q", tc.path, noticeLines(got), tc.want)
		}
	}
}

// witness: internal/ops/dev_server_notices.go | if srcHost == host || (strings.HasPrefix(srcHost, "*.") && strings.HasSuffix(host, srcHost[1:])) { → if srcHost == host {
func TestFramingRefusal_DNOrigins_SaysTheHeaderThatLeavesAMateOriginOut(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		fr   devsup.Framing
		want string
	}{
		{"no limit", devsup.Framing{}, ""},
		{"deny", devsup.Framing{XFrameOptions: "DENY"}, "`X-Frame-Options: DENY`"},
		{"allow-from is ignored by browsers", devsup.Framing{XFrameOptions: "ALLOW-FROM https://mate.zerops.io"}, ""},
		{"self only", devsup.Framing{FrameAncestors: []string{"'self'"}}, "`Content-Security-Policy: frame-ancestors 'self'`"},
		{"none", devsup.Framing{FrameAncestors: []string{""}}, "`Content-Security-Policy: frame-ancestors`"},
		{"both origins", devsup.Framing{FrameAncestors: []string{"'self' https://mate.zerops.io https://zcp-1a2b-3000.prg1.zerops.app"}}, ""},
		{"hosted only", devsup.Framing{FrameAncestors: []string{"'self' https://mate.zerops.io"}}, "`Content-Security-Policy: frame-ancestors 'self' https://mate.zerops.io`"},
		{"wildcard hosts", devsup.Framing{FrameAncestors: []string{"*.zerops.io *.prg1.zerops.app"}}, ""},
		{"scheme source", devsup.Framing{FrameAncestors: []string{"https:"}}, ""},
		{"star", devsup.Framing{FrameAncestors: []string{"*"}}, ""},
		{"csp decides over xfo", devsup.Framing{XFrameOptions: "DENY", FrameAncestors: []string{"*"}}, ""},
		{"wrong port", devsup.Framing{FrameAncestors: []string{"https://mate.zerops.io:8443 https://zcp-1a2b-3000.prg1.zerops.app"}}, "`Content-Security-Policy: frame-ancestors https://mate.zerops.io:8443 https://zcp-1a2b-3000.prg1.zerops.app`"},
	}
	for _, tc := range cases {
		if got := FramingRefusal(tc.fr, noticeOrigins); got != tc.want {
			t.Errorf("%s: FramingRefusal = %q, want %q", tc.name, got, tc.want)
		}
	}
}
