//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
)

// ctlTimeout bounds one control call: a restart may wait for a stop's grace
// and a port.
const ctlTimeout = 60 * time.Second

func runSupervisor(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("zcp-devsup run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", "", "repo root holding .zcp/dev-servers.json (default: the working directory)")
	state := fs.String("state", "", "state directory (default: $HOME/.zcp/devsup)")
	service := fs.String("service", os.Getenv("hostname"), "this dev service's hostname (variant B)")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if *root == "" {
		wd, err := os.Getwd()
		if err != nil {
			fmt.Fprintln(stderr, "zcp-devsup:", err)
			return 1
		}
		*root = wd
	}
	dir, err := stateDir(*state)
	if err != nil {
		fmt.Fprintln(stderr, "zcp-devsup:", err)
		return 1
	}
	// One supervisor per state dir: a second (zenv's rerun of run.start beside the
	// one zcp started on a lease) waits for the first to exit (RL-ONE).
	release, err := devsup.HoldStateDir(dir, func() {
		fmt.Fprintf(stdout, "%s zcp-devsup: another zcp-devsup runs on %s; waiting for it to exit\n", time.Now().UTC().Format(time.RFC3339), dir)
	})
	if err != nil {
		fmt.Fprintln(stderr, "zcp-devsup:", err)
		return 1
	}
	defer release()
	sup, err := devsup.New(devsup.Config{
		Root: *root, StateDir: dir, Service: *service, Env: os.Environ(), Version: version, Log: stdout,
		LiveEnv: func() map[string]string { return devsup.ReadLiveEnv(devsup.LiveEnvStorePath) },
	})
	if err != nil {
		fmt.Fprintln(stderr, "zcp-devsup:", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := sup.Run(ctx); err != nil {
		fmt.Fprintln(stderr, "zcp-devsup:", err)
		return 1
	}
	return 0
}

func stateDir(flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	d, err := devsup.DefaultStateDir()
	if err != nil {
		return "", fmt.Errorf("state dir: %w", err)
	}
	return d, nil
}

// ctlArgs is a parsed `ctl` command line: flags may sit anywhere before `--`.
type ctlArgs struct {
	verb, name string
	json       bool
	state      string
	lines      int
	// since is --since's cursor; sinceSet tells an empty cursor (a first
	// read) from none.
	since        string
	sinceSet     bool
	cwd          string
	port         int
	healthPath   string
	timeout      int
	timeoutSet   bool
	after        string
	afterServers map[string]devsup.Status
	command      string
	// env holds the --set pairs; clear is --clear. Either makes `env`
	// replace the overlay with exactly the pairs.
	env   map[string]string
	clear bool
}

func parseCtl(args []string) (ctlArgs, error) {
	a := ctlArgs{lines: 50}
	var pos []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		value := func() (string, error) {
			if i+1 >= len(args) {
				return "", fmt.Errorf("%s needs a value", arg)
			}
			i++
			return args[i], nil
		}
		var err error
		switch arg {
		case "--":
			a.command = strings.Join(args[i+1:], " ")
			i = len(args)
		case "--json":
			a.json = true
		case "--clear":
			a.clear = true
		case "--set":
			var v string
			if v, err = value(); err == nil {
				err = a.setPair(v)
			}
		case "--after":
			a.after, err = value()
		case "--after-servers":
			var jsonStatuses string
			if jsonStatuses, err = value(); err == nil {
				err = json.Unmarshal([]byte(jsonStatuses), &a.afterServers)
				if err == nil && a.afterServers == nil {
					err = errors.New("--after-servers needs a JSON object")
				}
			}
		case "--state":
			a.state, err = value()
		case "--name":
			a.name, err = value()
		case "--cwd":
			a.cwd, err = value()
		case "--health-path":
			a.healthPath, err = value()
		case "--since":
			a.since, err = value()
			a.sinceSet = true
		case "--lines", "--port", "--timeout":
			var v string
			if v, err = value(); err == nil {
				n, cerr := strconv.Atoi(v)
				if cerr != nil || n < 0 {
					return a, fmt.Errorf("%s: %q is not a number", arg, v)
				}
				switch arg {
				case "--lines":
					a.lines = n
				case "--port":
					a.port = n
				case "--timeout":
					a.timeout, a.timeoutSet = n, true
				}
			}
		default:
			if strings.HasPrefix(arg, "--") {
				return a, fmt.Errorf("unknown flag %s", arg)
			}
			pos = append(pos, arg)
		}
		if err != nil {
			return a, err
		}
	}
	if len(pos) == 0 {
		return a, errors.New("a verb is required")
	}
	a.verb = pos[0]
	if len(pos) > 1 {
		if a.name != "" || len(pos) > 2 {
			return a, errors.New("too many arguments")
		}
		a.name = pos[1]
	}
	return a, nil
}

// setPair adds one --set NAME=VALUE; the value may hold `=` or be empty.
func (a *ctlArgs) setPair(pair string) error {
	name, value, ok := strings.Cut(pair, "=")
	if !ok {
		return fmt.Errorf("--set %q is not NAME=VALUE", pair)
	}
	if _, twice := a.env[name]; twice {
		return fmt.Errorf("--set: %s is set twice", name)
	}
	if a.env == nil {
		a.env = map[string]string{}
	}
	a.env[name] = value
	return nil
}

func runCtl(args []string, stdout, stderr io.Writer) int {
	a, err := parseCtl(args)
	if err != nil {
		fmt.Fprintln(stderr, "zcp-devsup ctl:", err)
		fmt.Fprintln(stderr, usage)
		return devsup.CodeFailed
	}
	dir, err := stateDir(a.state)
	if err != nil {
		return fail(a, stdout, stderr, devsup.CodeFailed, err)
	}
	if (a.clear || a.env != nil) && a.verb != devsup.VerbEnv {
		return fail(a, stdout, stderr, devsup.CodeFailed, errors.New("--set and --clear go with env only"))
	}
	if a.timeoutSet && a.verb != devsup.VerbWait {
		return fail(a, stdout, stderr, devsup.CodeFailed, errors.New("--timeout goes with wait only"))
	}
	if a.healthPath != "" && a.verb != devsup.VerbRun {
		return fail(a, stdout, stderr, devsup.CodeFailed, errors.New("--health-path goes with run only"))
	}
	if a.afterServers != nil && (a.verb != devsup.VerbCopyState || a.after == "") {
		return fail(a, stdout, stderr, devsup.CodeFailed, errors.New("--after-servers needs copy-state with --after"))
	}
	switch a.verb {
	case "version":
		return emit(a, stdout, versionAnswer(a, dir), version)
	case "logs":
		return ctlLogs(a, dir, stdout, stderr)
	}
	req := devsup.Request{Verb: a.verb, Name: a.name}
	switch a.verb {
	case devsup.VerbEnv:
		if !a.clear && a.env == nil {
			return fail(a, stdout, stderr, devsup.CodeFailed, errors.New("env needs --set NAME=VALUE or --clear; status shows the overlay"))
		}
		req.Env = a.env
	case devsup.VerbCopyState:
		req.After = devsup.Status(a.after)
		req.AfterServers = a.afterServers
	case devsup.VerbStatus, devsup.VerbReload:
	case devsup.VerbWait:
		if a.name == "" || !a.timeoutSet || a.timeout < 1 || a.timeout > int(devsup.ListenWait/time.Second) {
			return fail(a, stdout, stderr, devsup.CodeFailed, errors.New("wait needs a server name and --timeout from 1 to 600 seconds"))
		}
		req.TimeoutSeconds = a.timeout
	case devsup.VerbStart, devsup.VerbStop, devsup.VerbRestart, devsup.VerbRm:
		if a.name == "" {
			return fail(a, stdout, stderr, devsup.CodeFailed, fmt.Errorf("%s needs a server name", a.verb))
		}
	case devsup.VerbRun:
		if a.name == "" || a.command == "" {
			return fail(a, stdout, stderr, devsup.CodeFailed, errors.New("run needs --name and a command after --"))
		}
		req.Name = ""
		req.Server = &devsup.Server{Name: a.name, Cwd: a.cwd, Port: a.port, HealthPath: a.healthPath, Command: a.command}
	default:
		return fail(a, stdout, stderr, devsup.CodeFailed, fmt.Errorf("unknown verb %q", a.verb))
	}
	deadline := ctlTimeout
	if a.verb == devsup.VerbCopyState {
		deadline = 0
	}
	if a.verb == devsup.VerbWait {
		deadline += time.Duration(a.timeout) * time.Second
	}
	resp, err := devsup.Control(dir, req, deadline)
	if err != nil {
		return fail(a, stdout, stderr, resp.Code, err)
	}
	if resp.Code != devsup.CodeOK {
		return fail(a, stdout, stderr, resp.Code, errors.New(resp.Error))
	}
	if a.verb == devsup.VerbCopyState {
		return emit(a, stdout, resp.Copy, string(resp.Copy.Status))
	}
	return emit(a, stdout, resp.State, statusText(resp.State))
}

// runningTimeout bounds the read of the running supervisor for `ctl version`.
const runningTimeout = 2 * time.Second

// releaseFacts is one zcp-devsup's version and what it can do.
type releaseFacts struct {
	Version      string   `json:"version"`
	Formats      []int    `json:"formats"`
	Capabilities []string `json:"capabilities"`
}

// versionAnswer describes this file and, under "running", the supervisor that
// answers on dir. The two differ once the file is replaced under a running
// supervisor. "running" is absent when none answers or it does not report
// its formats.
func versionAnswer(a ctlArgs, dir string) any {
	answer := struct {
		releaseFacts
		Running *releaseFacts `json:"running,omitempty"`
	}{releaseFacts: releaseFacts{version, devsup.Formats, devsup.Capabilities}}
	if !a.json {
		return answer
	}
	resp, err := devsup.Control(dir, devsup.Request{Verb: devsup.VerbStatus}, runningTimeout)
	if sup := resp.State.Supervisor; err == nil && len(sup.Formats) > 0 {
		answer.Running = &releaseFacts{sup.Version, sup.Formats, sup.Capabilities}
	}
	return answer
}

func ctlLogs(a ctlArgs, dir string, stdout, stderr io.Writer) int {
	if a.name == "" {
		return fail(a, stdout, stderr, devsup.CodeFailed, errors.New("logs needs a server name"))
	}
	if a.sinceSet {
		read, err := devsup.LogSince(dir, a.name, a.since, a.lines)
		if err != nil {
			return fail(a, stdout, stderr, devsup.CodeUnknownName, err)
		}
		return emit(a, stdout, map[string]any{"name": a.name, "lines": read.Lines, "cursor": read.Cursor, "dropped": read.Dropped}, strings.Join(read.Lines, "\n"))
	}
	lines, err := devsup.LogTail(dir, a.name, a.lines)
	if err != nil {
		return fail(a, stdout, stderr, devsup.CodeUnknownName, err)
	}
	return emit(a, stdout, map[string]any{"name": a.name, "lines": lines}, strings.Join(lines, "\n"))
}

func emit(a ctlArgs, stdout io.Writer, v any, text string) int {
	if a.json {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return devsup.CodeFailed
		}
		fmt.Fprintln(stdout, string(b))
		return devsup.CodeOK
	}
	if text != "" {
		fmt.Fprintln(stdout, text)
	}
	return devsup.CodeOK
}

func fail(a ctlArgs, stdout, stderr io.Writer, code int, err error) int {
	if code == devsup.CodeOK {
		code = devsup.CodeFailed
	}
	if a.json {
		b, merr := json.Marshal(struct {
			Code  int    `json:"code"`
			Error string `json:"error"`
		}{code, err.Error()})
		if merr == nil {
			fmt.Fprintln(stdout, string(b))
		}
	} else {
		fmt.Fprintln(stderr, "zcp-devsup ctl:", err)
	}
	return code
}

// statusText is the human form of a state: one line per server.
func statusText(st devsup.State) string {
	names := make([]string, 0, len(st.Servers))
	for n := range st.Servers {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	fmt.Fprintf(&b, "zcp-devsup %s pid %d", st.Supervisor.Version, st.Supervisor.Pid)
	if st.Declaration.Error != "" {
		fmt.Fprintf(&b, "\ndeclaration: %s", st.Declaration.Error)
	}
	if len(st.Env) > 0 {
		pairs := make([]string, 0, len(st.Env))
		for n, v := range st.Env {
			pairs = append(pairs, n+"="+v)
		}
		sort.Strings(pairs)
		fmt.Fprintf(&b, "\nenv: %s", strings.Join(pairs, " "))
	}
	for _, n := range names {
		sv := st.Servers[n]
		fmt.Fprintf(&b, "\n%-20s %-9s pid %-7d restarts %d", n, sv.Status, sv.Pid, sv.Restarts)
		if sv.PreviewPort != 0 {
			fmt.Fprintf(&b, "  preview :%d", sv.PreviewPort)
		}
		if sv.Exit != nil {
			fmt.Fprintf(&b, "  exit %d %s at %s", sv.Exit.Code, sv.Exit.Signal, sv.Exit.At.Format(time.RFC3339))
		}
	}
	return b.String()
}
