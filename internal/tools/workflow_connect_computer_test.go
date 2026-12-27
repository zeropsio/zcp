package tools

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/testexec"
)

// The lines come from the Mate and are repeated verbatim: they are not what a
// real Mate prints, so a line zcp composed itself shows.
const (
	computerLineMac     = "curl -fsSL https://fixture.example/c/7Q/mac | sh"
	computerLineWindows = "irm https://fixture.example/c/7Q/windows | iex"
	computerLineLinux   = "curl -fsSL https://fixture.example/c/7Q/linux | sh"
)

func computerStatusFixture(computers ...string) []byte {
	return []byte(`{"connect":{"mac":"` + computerLineMac + `","windows":"` + computerLineWindows +
		`","linux":"` + computerLineLinux + `"},"computers":[` + strings.Join(computers, ",") + `]}`)
}

func computerFixture(name string, here bool, system, apps, missing string) string {
	return `{"name":"` + name + `","system":"` + system + `","version":"1.4.0","here":` + strconv.FormatBool(here) +
		`,"confined":true,"apps":"` + apps + `","missing":` + missing + `}`
}

// witness: internal/tools/workflow_connect_computer.go | connectLine(lines, c.System) → connectLine(lines, computerSystemMac)
func TestConnectComputer_WAComputer_GuidesEachComputerFromMateStatus(t *testing.T) {
	again := `action="connect-computer"`
	allLines := []string{computerLineMac, computerLineWindows, computerLineLinux}
	cases := []struct {
		name    string
		run     computerRun
		code    string // the error's code; empty for an answer
		want    []string
		notWant []string
	}{
		{
			name: "none: every system's line, to call again",
			run:  computerRun{stdout: computerStatusFixture()},
			want: append([]string{again, "only to a Mate they trust"}, allLines...),
		},
		{
			name:    "away: only its own system's line, to call again",
			run:     computerRun{stdout: computerStatusFixture(computerFixture("Studio", false, "windows", "none", "[]"))},
			want:    []string{computerLineWindows, again},
			notWant: []string{computerLineMac, computerLineLinux, "--on"},
		},
		{
			name:    "here with apps on: nothing to call again",
			run:     computerRun{stdout: computerStatusFixture(computerFixture("Studio", true, "mac", "on", "[]"))},
			want:    []string{"no lock on the person's other files", "never promise"},
			notWant: append([]string{again, "--on"}, allLines...),
		},
		{
			name: "apps blocked: each withheld permission, to call again",
			run:  computerRun{stdout: computerStatusFixture(computerFixture("Studio", true, "mac", "blocked", `["Accessibility","Screen Recording"]`))},
			want: []string{"Accessibility", "Screen Recording", again},
		},
		{
			name: "apps blocked: the person is asked for what the Mate says, never for `node`",
			run: computerRun{stdout: computerStatusFixture(strings.Replace(
				computerFixture("Studio", true, "mac", "blocked", `["Accessibility"]`), `"missing":`, `"allow":"turn on Fixture App under Switches.","missing":`, 1))},
			want:    []string{"Ask them to turn on Fixture App under Switches.", again},
			notWant: []string{"`node`"},
		},
		{
			name: "apps asking: to call again",
			run:  computerRun{stdout: computerStatusFixture(computerFixture("Studio", true, "mac", "asking", "[]"))},
			want: []string{again},
		},
		{
			name: "several: each by its name, the away one's line, and how a command names one",
			run: computerRun{stdout: computerStatusFixture(
				computerFixture("Studio", true, "linux", "none", "[]"), computerFixture("Desk", false, "windows", "none", "[]"))},
			want:    []string{"Studio is connected", "Desk is this Mate's", computerLineWindows, `--on "Studio"`, again},
			notWant: []string{computerLineMac, computerLineLinux},
		},
		{
			name: "computer fails: its stderr, no answer",
			run:  computerRun{stderr: []byte("computer: state file unreadable"), err: errors.New("exit status 3")},
			code: platform.ErrUnknown,
			want: []string{"computer: state file unreadable"},
		},
		{
			name: "output that is not the object is computer failing",
			run:  computerRun{stdout: []byte("Connected to Studio\n")},
			code: platform.ErrUnknown,
		},
		{
			name: "an object without the computers is computer failing, not none connected",
			run:  computerRun{stdout: []byte(strings.Replace(string(computerStatusFixture()), `"computers":[]`, `"stage":"none"`, 1))},
			code: platform.ErrUnknown,
		},
		{
			name: "an unknown apps value is computer failing",
			run:  computerRun{stdout: computerStatusFixture(computerFixture("Studio", true, "mac", "maybe", "[]"))},
			code: platform.ErrUnknown,
		},
		{
			name: "a missing connect line is computer failing",
			run:  computerRun{stdout: []byte(strings.Replace(string(computerStatusFixture()), computerLineLinux, "", 1))},
			code: platform.ErrUnknown,
		},
		{
			name: "computer hangs: reported as not answering",
			run:  computerRun{timedOut: true, err: errors.New("signal: killed")},
			code: platform.ErrUnknown,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := computerAnswer(tc.run, time.Second)
			assertComputerAnswer(t, res, tc.code, tc.want, tc.notWant)
		})
	}

	// Outside a Mate it refuses before looking for `computer`: the empty
	// file on PATH would fail to execute with another code.
	t.Run("outside a Mate: refused, computer never runs", func(t *testing.T) {
		dir := t.TempDir()
		if err := testexec.WriteFile(filepath.Join(dir, "computer"), nil, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir)
		// Through the tool itself: an action that is not dispatched answers with another code.
		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
		RegisterWorkflow(srv, platform.NewMock(), nil, "p1", nil, nil, nil, "", "", nil, nil, runtime.Info{InContainer: true}, "")
		res := callTool(t, srv, "zerops_workflow", map[string]any{"action": "connect-computer"})
		assertComputerAnswer(t, res, platform.ErrPrerequisiteMissing, nil, nil)
	})
	t.Run("no computer on PATH: arrives with a Mate update", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		res, _, _ := handleConnectComputer(context.Background(), runtime.Info{InContainer: true, MateEnabled: true})
		assertComputerAnswer(t, res, platform.ErrPrerequisiteMissing, nil, nil)
	})
}

func assertComputerAnswer(t *testing.T, res *mcp.CallToolResult, code string, want, notWant []string) {
	t.Helper()
	raw := getTextContent(t, res)
	var got struct {
		Code       string          `json:"code"`
		Error      string          `json:"error"`
		Diagnostic string          `json:"diagnostic"`
		Connect    computerConnect `json:"connect"`
		Message    string          `json:"message"`
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("result is not JSON: %v\n%s", err, raw)
	}
	if res.IsError != (code != "") || got.Code != code {
		t.Fatalf("isError=%v code=%q, want code %q:\n%s", res.IsError, got.Code, code, raw)
	}
	text := got.Message + "\n" + got.Error + "\n" + got.Diagnostic
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("missing %q in:\n%s", w, text)
		}
	}
	for _, w := range notWant {
		if strings.Contains(text, w) {
			t.Errorf("unexpected %q in:\n%s", w, text)
		}
	}
	if code != "" {
		return
	}
	if got.Connect != (computerConnect{Mac: computerLineMac, Windows: computerLineWindows, Linux: computerLineLinux}) {
		t.Errorf("the Mate's lines are not carried verbatim: %+v", got.Connect)
	}
}
