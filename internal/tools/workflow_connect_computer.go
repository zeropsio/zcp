package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// computerStatusTimeout bounds one `computer status --json`, so a computer
// that stops answering mid-check cannot hold the call open.
const computerStatusTimeout = 30 * time.Second

// computerStatusWaitDelay bounds the wait for `computer`'s output pipes after
// it is killed, so a child it left running cannot hold the call.
const computerStatusWaitDelay = 2 * time.Second

// The systems a computer runs, as `computer status --json` names them.
const (
	computerSystemMac     = "mac"
	computerSystemWindows = "windows"
	computerSystemLinux   = "linux"
)

// What `apps` says about seeing and clicking apps on the computer.
const (
	computerAppsNone    = "none"
	computerAppsOff     = "off"
	computerAppsAsking  = "asking"
	computerAppsBlocked = "blocked"
	computerAppsOn      = "on"
)

// What `level` says the person allows on the computer. Another value comes from
// a newer Mate.
const (
	computerLevelBefore   = "before" // connected before the person could choose
	computerLevelFiles    = "files"
	computerLevelPrograms = "programs"
)

// computerRefusedExit is how `computer status --json` ends for a caller that may
// not use the person's computer. Its stderr says why and what to do.
const computerRefusedExit = 77

const connectComputerAgain = `When the person says they did it, call zerops_workflow action="connect-computer" again: it checks the computer and says the next step.`

// computerStatus is the object `computer status --json` prints
// (docs/spec-mate.md §2.10). Mate owns the shape; zcp only reads it.
type computerStatus struct {
	Connect   computerConnect   `json:"connect"`
	Computers []personsComputer `json:"computers"`
}

// computerConnect holds the one line a person pastes, per system.
type computerConnect struct {
	Mac     string `json:"mac"`
	Windows string `json:"windows"`
	Linux   string `json:"linux"`
}

type personsComputer struct {
	computerDetails
	SettingUp bool `json:"settingUp"`
}

type computerDetails struct {
	// ID names the computer to a command where another has its name; empty
	// from an older Mate.
	ID      string `json:"id,omitempty"`
	Name    string `json:"name"`
	System  string `json:"system"`
	Version string `json:"version"`
	Here    bool   `json:"here"`
	// Level is what the person allows there. Empty means computerLevelBefore.
	Level string `json:"level,omitempty"`
	// Stopped is set while the person has the Mate stopped there; its value
	// only names that Stop.
	Stopped *float64 `json:"stopped,omitempty"`
	// Loan is zero unless the time the person lent the computer for is over.
	Loan    computerLoan `json:"loan,omitzero"`
	Apps    string       `json:"apps"`
	Missing []string     `json:"missing"`
	// Allow is what to ask the person for while apps are blocked, in the
	// Mate's words: it knows the name and the lists their system shows.
	Allow string `json:"allow,omitempty"`
}

// computerLoan is what zcp reads of how long the person lent the computer.
type computerLoan struct {
	// Over is set once that time is over. Its value may be 0, when nobody
	// knows the hour, so only its presence counts.
	Over *float64 `json:"over,omitempty"`
}

// connectComputerResult is connect-computer's answer: the computers as read,
// and the next step in words the agent relays to the person. The status's
// lines stay out: only the one Your computers shows lets a computer in.
type connectComputerResult struct {
	Computers []computerDetails `json:"computers"`
	Message   string            `json:"message"`
}

// handleConnectComputer is zerops_workflow action="connect-computer": zcp's
// guidance for connecting a computer of the person's to this Mate, and for
// bringing back one that stopped answering. It keeps no state: every call
// re-reads the Mate's own `computer status --json`.
//
// The guidance is rendered here rather than in atoms: atoms are selected by
// the lifecycle envelope's axes, and a computer is probed per call,
// while every step names values only this call reads (the computer's name
// and the permissions its system withholds).
func handleConnectComputer(ctx context.Context, rt runtime.Info) (*mcp.CallToolResult, any, error) {
	if !rt.MateEnabled {
		return convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			"Connecting the person's computer is a Zerops Mate's: this is not a Mate, so there is no computer to connect here.",
			"Nothing else here depends on it.",
		)), nil, nil
	}
	path, found := computerOnPath()
	if !found {
		return convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			"This Mate has no `computer` command yet.",
			"Connecting the person's computer arrives with a Mate update: tell the person it is not available on this Mate until it is updated.",
		)), nil, nil
	}
	return computerAnswer(runComputerStatus(ctx, path, computerStatusTimeout), computerStatusTimeout), nil, nil
}

// computerOnPath finds the Mate's `computer` command. Its presence is the
// capability: a Mate that ships it answers `computer status --json`.
func computerOnPath() (string, bool) {
	path, err := exec.LookPath("computer")
	return path, err == nil
}

// computerRun is what one `computer status --json` did.
type computerRun struct {
	stdout, stderr []byte
	err            error
	timedOut       bool
}

func runComputerStatus(ctx context.Context, path string, timeout time.Duration) computerRun {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, path, "status", "--json")
	cmd.WaitDelay = computerStatusWaitDelay
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return computerRun{
		stdout:   stdout.Bytes(),
		stderr:   stderr.Bytes(),
		err:      err,
		timedOut: errors.Is(runCtx.Err(), context.DeadlineExceeded),
	}
}

// computerAnswer is connect-computer's answer from one `computer status
// --json`. computerRefusedExit is a refusal that another try does not change.
// Anything else but a zero exit with one readable object is `computer`
// failing, reported with what it printed and never guessed into an answer.
func computerAnswer(run computerRun, timeout time.Duration) *mcp.CallToolResult {
	stderr := strings.TrimSpace(string(run.stderr))
	failed := func(msg string) *mcp.CallToolResult {
		pe := platform.NewPlatformError(platform.ErrUnknown, msg,
			"This is the Mate's own `computer` command failing, not a step for the person: say so, with what it printed, and call zerops_workflow action=\"connect-computer\" again later.")
		pe.Diagnostic = stderr
		return convertError(pe)
	}
	if run.timedOut {
		return failed(fmt.Sprintf("`computer status --json` did not answer within %s.", timeout))
	}
	var exit interface{ ExitCode() int }
	if errors.As(run.err, &exit) && exit.ExitCode() == computerRefusedExit {
		pe := platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"This call may not use the person's computer: "+stderr,
			"Do what this says, and do not try again before it allows it. If it names no step, the person asks for it in Mate.")
		return convertError(pe)
	}
	if run.err != nil {
		return failed(fmt.Sprintf("`computer status --json` failed (%v): %s", run.err, stderr))
	}
	var status computerStatus
	if err := json.Unmarshal(bytes.TrimSpace(run.stdout), &status); err != nil {
		return failed(fmt.Sprintf("`computer status --json` printed something that is not its status object (%v).", err))
	}
	if problem := computerStatusProblem(status); problem != "" {
		return failed(fmt.Sprintf("`computer status --json` printed a status zcp cannot read: %s.", problem))
	}
	computers := make([]computerDetails, len(status.Computers))
	for i := range status.Computers {
		computers[i] = status.Computers[i].computerDetails
	}
	return jsonResult(connectComputerResult{
		Computers: computers,
		Message:   connectComputerMessage(status),
	})
}

// computerStatusProblem names what makes a status object unusable for
// guidance.
func computerStatusProblem(s computerStatus) string {
	if s.Connect.Mac == "" || s.Connect.Windows == "" || s.Connect.Linux == "" {
		return "a connect line is missing"
	}
	if s.Computers == nil {
		return "no list of computers"
	}
	for _, c := range s.Computers {
		switch c.System {
		case computerSystemMac, computerSystemWindows, computerSystemLinux:
		default:
			return fmt.Sprintf("unknown system %q", c.System)
		}
		switch c.Apps {
		case computerAppsNone, computerAppsOff, computerAppsAsking, computerAppsOn:
		case computerAppsBlocked:
			if len(c.Missing) == 0 {
				return "apps blocked without the missing permissions"
			}
		default:
			return fmt.Sprintf("unknown apps value %q", c.Apps)
		}
	}
	return ""
}

// connectComputerMessage is the next step, written for the agent to relay to
// a person who may not be a developer.
func connectComputerMessage(s computerStatus) string {
	if len(s.Computers) == 0 {
		return "No computer is connected to this Mate yet. Ask the person to open Your computers, in the side panel: they choose there what you may do on their computer, only exchange files or also use its programs, files and accounts, and paste the line it shows on that computer. " +
			"Do not give them a line yourself: the one there carries their choice. " +
			"That page leads them through the rest. For more than files the computer asks them to confirm there, and they should allow that only to a Mate they trust.\n" +
			connectComputerAgain
	}
	var parts []string
	runs, files, waits := false, false, false
	for i := range s.Computers {
		c := &s.Computers[i]
		parts = append(parts, computerMessage(c))
		ready := c.Here && c.Stopped == nil && !c.loanOver()
		runs = runs || ready && (c.level() == computerLevelBefore || c.level() == computerLevelPrograms)
		files = files || ready && c.level() == computerLevelFiles
		waits = waits || !c.Here || ready && c.level() != computerLevelFiles && (c.Apps == computerAppsAsking && !c.SettingUp || c.Apps == computerAppsBlocked)
	}
	switch {
	case runs:
		parts = append(parts, "Work there with `computer`: `computer copy` copies the current directory there (it leaves out what .gitignore names), "+
			"`computer run --as \"<a few plain words>\" <command>` runs a command in that copy, named so for the person, who sees it and can stop it, and goes on if the connection drops, `computer get <path> [to]` brings a file or folder back, "+
			"`computer runs`, `computer wait <id>` and `computer stop <id>` follow and stop runs, and `computer help` lists the rest.")
	case files:
		parts = append(parts, "Exchange files with `computer`: `computer copy` copies the current directory there (it leaves out what .gitignore names), `computer get <path> [to]` brings a file or folder back and `computer list` says what is there, also what the person put in for you.")
	}
	if len(s.Computers) > 1 {
		parts = append(parts, computersNamedBy(s.Computers))
	}
	if waits {
		parts = append(parts, connectComputerAgain)
	}
	return strings.Join(parts, "\n")
}

// computerMessage says how one computer is and what the person does about it.
func computerMessage(c *personsComputer) string {
	if !c.Here {
		return computerName(c) + " is this Mate's but does not answer now: it is asleep, off, signed out or offline. " +
			"Ask the person to wake it and sign in; it comes back by itself. " +
			"If it still does not answer, they connect it again in Your computers, in the side panel, which shows how. Do not give them a line yourself. " +
			"Go on with work that does not need it meanwhile."
	}
	if c.Stopped != nil {
		if c.loanOver() {
			return computerName(c) + " is connected, but the person stopped you there and the loan has expired. " +
				"If you need this computer, tell them why. Ask them to let you go on in Your computers in the side panel " +
				"and lend it again at that computer. Do not try again until they do both."
		}
		return computerName(c) + " is connected, but the person stopped you there: nothing goes in, comes out or runs until they let you go on in Your computers, in the side panel. Do not try again meanwhile."
	}
	if c.loanOver() {
		return computerName(c) + " is connected, but the time the person lent it to you for is over: nothing goes in, comes out or starts there, files too. Do not try again meanwhile. " +
			"What you still run there goes on, and its result waits for you. " +
			"If the work needs the computer, tell them what for and ask them to lend it again at that computer: Your computers, in the side panel, shows how."
	}
	switch c.level() {
	case computerLevelFiles:
		return computerName(c) + " is connected, and the person lets you only exchange files with it, in one folder: nothing can run or open there, so do not try. " +
			"If the work needs more, tell them what for. They allow it at that computer: Your computers, in the side panel, shows how."
	case computerLevelPrograms:
		work := computerName(c) + " is connected, and the person lets you use its programs, files and accounts. " +
			"What you run there runs as them and starts in this Mate's folder: do only what they asked for, leave their other files as they are, and ask before anything that sends, buys, publishes or deletes in their name. "
		if c.System == computerSystemMac {
			work += "The Mac asks them the first time a command needs their Documents, Desktop or Downloads, and the command waits: tell them so. "
		}
		return work + computerAppsMessage(c)
	case computerLevelBefore:
		return computerName(c) + " is connected and ready. " +
			"What you run there works in this Mate's folder, which is no lock on the person's other files: leave those alone, and never promise that they are out of reach. " +
			computerAppsMessage(c)
	default:
		return computerName(c) + " is connected, and what the person lets you do there is newer than this guidance: `computer status` says it."
	}
}

func (c *personsComputer) loanOver() bool {
	return c.Loan.Over != nil
}

func (c *personsComputer) level() string {
	if c.Level == "" {
		return computerLevelBefore
	}
	return c.Level
}

// computersNamedBy says what a command takes for each of several computers.
func computersNamedBy(all []personsComputer) string {
	names := make([]string, 0, len(all))
	for i := range all {
		on := all[i].Name
		for j := range all {
			if j != i && all[i].ID != "" && strings.EqualFold(all[j].Name, on) {
				on = all[i].ID
			}
		}
		names = append(names, "`--on \""+on+"\"` for "+computerName(&all[i])+" ("+all[i].System+")")
	}
	return "With more than one computer, every command names the one it is for right after its first word: " + strings.Join(names, ", ") + "."
}

// computerAppsMessage says whether the agent may see and click apps on a
// ready computer, and the person's one step when they can change it.
func computerAppsMessage(c *personsComputer) string {
	noNeed := "Running things needs none of this: renders, builds and a headless browser work as they are."
	switch c.Apps {
	case computerAppsOn:
		return "You may also see and click apps there: `computer open <app>` launches one (never through `computer run`), " +
			"`computer device` drives it (`computer device help` lists its commands) and `computer screenshot` brings a picture back."
	case computerAppsNone:
		return "Seeing and clicking apps is not available on this system. " + noNeed
	case computerAppsOff:
		if c.level() == computerLevelPrograms {
			return "The person has not allowed you to see and click apps there. When the work needs it, tell them what for: they allow it at that computer, and Your computers, in the side panel, shows how. " + noNeed
		}
		return "The person has not allowed you to see and click apps there. When the work needs it, ask them to turn on \"See and use apps\" in Your computers, in the side panel; the Mac then asks them once more itself. " + noNeed
	case computerAppsAsking:
		if c.SettingUp {
			return "The computer is still preparing to let you see and click apps. The person does not need to do anything yet. " + noNeed
		}
		return "The computer is asking the person whether you may see and click apps there. " + noNeed
	default: // blocked
		allow := c.Allow
		if allow == "" { // a Mate from before it said this
			allow = "open System Settings > Privacy & Security and, under " + strings.Join(c.Missing, " and under ") + ", turn on `node`."
		}
		return "The person allowed you to see and click apps, but the system has not let you yet. Ask them to " + allow + " " + noNeed
	}
}

func computerName(c *personsComputer) string {
	if c.Name == "" {
		return "The computer"
	}
	return c.Name
}
