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

// Lines of the Mate's status that no answer may carry: the person copies theirs
// from Your computers.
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

// witness: internal/tools/workflow_connect_computer.go | waits = waits || !c.Here || → waits = waits ||
// witness: internal/tools/workflow_connect_computer.go | return c.Loan.Over != nil → return c.Loan.Over != nil && *c.Loan.Over != 0
// witness: internal/tools/workflow_connect_computer.go | c.Stopped == nil && !c.loanOver() → c.Stopped == nil
// witness: internal/tools/workflow_connect_computer.go | exit.ExitCode() == computerRefusedExit → exit.ExitCode() == computerRefusedExit+1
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
			name:    "none: the person chooses in Your computers, where the line is, to call again",
			run:     computerRun{stdout: computerStatusFixture()},
			want:    []string{"open Your computers", "only to a Mate they trust", again},
			notWant: allLines,
		},
		{
			name:    "away: connected again in Your computers, never by a line, to call again",
			run:     computerRun{stdout: computerStatusFixture(computerFixture("Studio", false, "windows", "none", "[]"))},
			want:    []string{"connect it again in Your computers", again},
			notWant: append([]string{"--on", "VPN"}, allLines...),
		},
		{
			name:    "here with apps on: nothing to call again",
			run:     computerRun{stdout: computerStatusFixture(computerFixture("Studio", true, "mac", "on", "[]"))},
			want:    []string{"no lock on the person's other files", "never promise"},
			notWant: append([]string{again, "--on"}, allLines...),
		},
		{
			name: "only files allowed: they go in and out, nothing runs or opens",
			run: computerRun{stdout: computerStatusFixture(strings.Replace(
				computerFixture("Studio", true, "mac", "off", "[]"), `"confined":true`, `"confined":true,"level":"files"`, 1))},
			want:    []string{"only exchange files", "`computer get", "They allow it at that computer"},
			notWant: []string{"computer run", "computer open", "See and use apps", again},
		},
		{
			name: "programs allowed: used as the person, apps allowed at that computer",
			run: computerRun{stdout: computerStatusFixture(strings.Replace(
				computerFixture("Studio", true, "mac", "off", "[]"), `"confined":true`, `"confined":false,"level":"programs"`, 1))},
			want:    []string{"runs as them", "Documents, Desktop or Downloads", "computer run", "they allow it at that computer"},
			notWant: []string{"See and use apps", again},
		},
		{
			name: "a level of a newer Mate: nothing is guessed",
			run: computerRun{stdout: computerStatusFixture(strings.Replace(
				computerFixture("Studio", true, "mac", "on", "[]"), `"confined":true`, `"confined":true,"level":"folders"`, 1))},
			want:    []string{"newer than this guidance", "`computer status`"},
			notWant: []string{"computer run", "computer open", "only exchange files"},
		},
		{
			name: "stopped by the person: no way to work there, whatever is allowed",
			run: computerRun{stdout: computerStatusFixture(strings.Replace(
				computerFixture("Studio", true, "mac", "asking", "[]"), `"confined":true`, `"confined":false,"level":"programs","stopped":1798000000000`, 1))},
			want:    []string{"the person stopped you there"},
			notWant: []string{"computer run", "computer copy", "computer open", again},
		},
		{
			name: "lent for a time that is over, nobody knows when: no way to work there, never to try again",
			run: computerRun{stdout: computerStatusFixture(strings.Replace(
				computerFixture("Studio", true, "mac", "asking", "[]"), `"confined":true`, `"confined":false,"level":"programs","loan":{"kind":"work","over":0}`, 1))},
			want:    []string{"the time the person lent it to you for is over", "Do not try again", "lend it again at that computer"},
			notWant: []string{"lets you use", "computer run", "computer copy", "computer get", "computer open", again},
		},
		{
			name: "lent for a time that still runs: used as any other",
			run: computerRun{stdout: computerStatusFixture(strings.Replace(
				computerFixture("Studio", true, "mac", "on", "[]"), `"confined":true`, `"confined":false,"level":"programs","loan":{"kind":"work","until":1798000000000}`, 1))},
			want:    []string{"lets you use its programs", "computer run"},
			notWant: []string{"is over"},
		},
		{
			name: "two of one name: each is named by its id",
			run: computerRun{stdout: computerStatusFixture(
				strings.Replace(computerFixture("Studio", true, "mac", "on", "[]"), `{`, `{"id":"a1b2c3",`, 1),
				strings.Replace(computerFixture("studio", true, "linux", "none", "[]"), `{`, `{"id":"d4e5f6",`, 1))},
			want: []string{`--on "a1b2c3"`, `--on "d4e5f6"`},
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
			name: "several: each by its name, the away one's way back, and how a command names one",
			run: computerRun{stdout: computerStatusFixture(
				computerFixture("Studio", true, "linux", "none", "[]"), computerFixture("Desk", false, "windows", "none", "[]"))},
			want:    []string{"Studio is connected", "Desk is this Mate's", `--on "Studio"`, again},
			notWant: allLines,
		},
		{
			name: "computer fails: its stderr, no answer",
			run:  computerRun{stderr: []byte("computer: state file unreadable"), err: errors.New("exit status 3")},
			code: platform.ErrUnknown,
			want: []string{"computer: state file unreadable", again},
		},
		{
			name:    "refused with no step: the person asks for it in Mate, never to call again",
			run:     computerRun{stderr: []byte("not this Mate's own work"), err: platform.ExitStatusError(77)},
			code:    platform.ErrPrerequisiteMissing,
			want:    []string{"not this Mate's own work", "do not try again before it allows it", "asks for it in Mate"},
			notWant: []string{again},
		},
		{
			name:    "refused for a reason the Mate names: that reason and its step, no other",
			run:     computerRun{stderr: []byte("Ask its person to open Your computers and connect Studio again.\n"), err: platform.ExitStatusError(77)},
			code:    platform.ErrPrerequisiteMissing,
			want:    []string{"may not use the person's computer: Ask its person to open Your computers and connect Studio again."},
			notWant: []string{again, "came from elsewhere"},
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

// witness: internal/tools/workflow_connect_computer.go | if c.SettingUp { → if !c.SettingUp {
// witness: internal/tools/workflow_connect_computer.go | if c.Stopped != nil { → if c.Stopped != nil && !c.loanOver() {
func TestConnectComputer_WASteps_OnlyNamesStepsStillNeeded(t *testing.T) {
	for _, tc := range []struct {
		name          string
		fields        string
		want, notWant []string
	}{
		{
			name:    "app control is still being prepared",
			fields:  `"settingUp":true`,
			want:    []string{"still preparing", "computer run"},
			notWant: []string{"asking the person", connectComputerAgain},
		},
		{
			name:    "the permission prompt is ready",
			fields:  `"settingUp":false`,
			want:    []string{"asking the person", connectComputerAgain},
			notWant: []string{"still preparing"},
		},
		{
			name:    "the person stopped work and the loan expired",
			fields:  `"stopped":1,"loan":{"over":0}`,
			want:    []string{"person stopped you", "loan has expired", "let you go on in Your computers", "lend it again at that computer"},
			notWant: []string{"computer run", "computer copy", "asking the person", connectComputerAgain},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			computer := `{"here":true,"system":"mac","level":"programs","apps":"asking",` + tc.fields + `}`
			run := computerRun{stdout: computerStatusFixture(computer)}
			assertComputerAnswer(t, computerAnswer(run, time.Second), "", tc.want, tc.notWant)
		})
	}
}

func assertComputerAnswer(t *testing.T, res *mcp.CallToolResult, code string, want, notWant []string) {
	t.Helper()
	raw := getTextContent(t, res)
	var got struct {
		Code       string `json:"code"`
		Error      string `json:"error"`
		Diagnostic string `json:"diagnostic"`
		Suggestion string `json:"suggestion"`
		Message    string `json:"message"`
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("result is not JSON: %v\n%s", err, raw)
	}
	if res.IsError != (code != "") || got.Code != code {
		t.Fatalf("isError=%v code=%q, want code %q:\n%s", res.IsError, got.Code, code, raw)
	}
	text := got.Message + "\n" + got.Error + "\n" + got.Diagnostic + "\n" + got.Suggestion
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
}
