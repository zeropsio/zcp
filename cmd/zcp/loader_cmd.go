package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/service"
	"github.com/zeropsio/zcp/internal/update"
)

// In a container the release loader owns (its state.json exists), zcp writes no binary and starts no
// Mate: every update, restart, pin and maintenance stop is a request in the loader's inbox
// (loader design C4, C10), and the old entry points only wake the loader.

// loaderCrossed says the release loader owns this container.
func loaderCrossed() bool { return loader.Container().Crossed() }

// cliArgs is a command line split into its flags, flag values and positional arguments.
type cliArgs struct {
	flags      map[string]bool
	values     map[string]string
	positional []string
}

// splitArgs splits args by the known boolean flags and value flags; anything else starting with "-" is
// refused.
func splitArgs(args, bools, valued []string) (cliArgs, error) {
	out := cliArgs{flags: map[string]bool{}, values: map[string]string{}}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case slices.Contains(bools, a):
			out.flags[a] = true
		case slices.Contains(valued, a):
			if i+1 == len(args) {
				return cliArgs{}, fmt.Errorf("%s needs a value", a)
			}
			i++
			out.values[a] = args[i]
		case strings.HasPrefix(a, "-"):
			return cliArgs{}, fmt.Errorf("unknown argument %q", a)
		default:
			out.positional = append(out.positional, a)
		}
	}
	return out, nil
}

// requestID is the id the caller gave with --request (a person's Update carries the browser's), or a new one.
func requestID(a cliArgs) (string, error) {
	if id := a.values["--request"]; id != "" {
		return id, nil
	}
	return loader.NewID()
}

// loaderMateUpdate is `zcp mate update` in a crossed container: --automatic only wakes the loader (its own
// run asks HQ and drains on the policy); a dev tarball is a dev request; otherwise an update of the
// components named by --mate and --zcp ("" or "newest" is the newest the policy allows), both when neither
// is named. wakeOnly is true for --automatic.
func loaderMateUpdate(args []string) (req loader.Request, a cliArgs, wakeOnly bool, err error) {
	a, err = splitArgs(args, []string{"--json", "--automatic", "--force", "--wait"}, []string{"--request", "--mate", "--zcp"})
	if err != nil {
		return loader.Request{}, a, false, err
	}
	if a.flags["--automatic"] {
		if len(a.positional) > 0 || len(a.values) > 0 || a.flags["--force"] {
			return loader.Request{}, a, false, errors.New("--automatic takes nothing else: the loader's own run decides")
		}
		return loader.Request{}, a, true, nil
	}
	id, err := requestID(a)
	if err != nil {
		return loader.Request{}, a, false, err
	}
	switch len(a.positional) {
	case 0:
	case 1:
		abs, aerr := filepath.Abs(a.positional[0])
		if aerr != nil {
			return loader.Request{}, a, false, fmt.Errorf("dev Mate %s: %w", a.positional[0], aerr)
		}
		req, err = loader.Dev(id, map[string]string{loader.ComponentMate: abs})
		return req, a, false, err
	default:
		return loader.Request{}, a, false, errors.New("one dev Mate tarball at most")
	}
	targets := map[string]string{}
	for flag, component := range map[string]string{"--mate": loader.ComponentMate, "--zcp": loader.ComponentZCP} {
		if v, ok := a.values[flag]; ok {
			targets[component] = newestOr(v)
		}
	}
	if len(targets) == 0 {
		targets = map[string]string{loader.ComponentMate: "", loader.ComponentZCP: ""}
	}
	req, err = loader.Update(id, targets)
	return req, a, false, err
}

// newestOr is a target version; "newest" names the newest the policy allows, as "" does.
func newestOr(v string) string {
	if v == "newest" {
		return ""
	}
	return v
}

// loaderZCPUpdate is `zcp update [--wait] [--request <id>] [vX.Y.Z | <dev zcp binary>]` in a crossed
// container: a release version or the newest is an update of zcp, a file is a dev request.
func loaderZCPUpdate(args []string) (loader.Request, cliArgs, error) {
	a, err := splitArgs(args, []string{"--wait"}, []string{"--request"})
	if err != nil {
		return loader.Request{}, a, err
	}
	id, err := requestID(a)
	if err != nil {
		return loader.Request{}, a, err
	}
	switch {
	case len(a.positional) == 0:
		req, err := loader.Update(id, map[string]string{loader.ComponentZCP: ""})
		return req, a, err
	case len(a.positional) > 1:
		return loader.Request{}, a, errors.New("one version or dev binary at most")
	case update.IsRelease(a.positional[0]):
		req, err := loader.Update(id, map[string]string{loader.ComponentZCP: a.positional[0]})
		return req, a, err
	}
	abs, err := filepath.Abs(a.positional[0])
	if err != nil {
		return loader.Request{}, a, fmt.Errorf("dev zcp %s: %w", a.positional[0], err)
	}
	if !isFile(abs) {
		return loader.Request{}, a, fmt.Errorf("%s is neither a release version (vX.Y.Z) nor a file", a.positional[0])
	}
	req, err := loader.Dev(id, map[string]string{loader.ComponentZCP: abs})
	return req, a, err
}

// Bounds of a request's two waits: acceptance is the loader's next run taking the inbox, which follows any
// run already working (a stage may take minutes); the receipt follows the Mate's drain (10 min) and the
// judge.
const (
	acceptBound   = 2 * time.Minute
	receiptBound  = 20 * time.Minute
	loaderPollGap = 250 * time.Millisecond
)

// errBound is a wait that reached its bound: the request is durable in the inbox or the record, only
// undecided.
var errBound = errors.New("not yet")

// pollUntil asks done every loaderPollGap until it answers true, fails, ctx ends or bound passes (errBound).
func pollUntil(ctx context.Context, bound time.Duration, done func() (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	tick := time.NewTicker(loaderPollGap)
	defer tick.Stop()
	for {
		ok, err := done()
		if err != nil || ok {
			return err
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return errBound
			}
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// requestAnswer is a loader request's answer on stdout under --json.
type requestAnswer struct {
	Request  string `json:"request"`
	Kind     string `json:"kind"`
	Accepted bool   `json:"accepted"`
	Done     bool   `json:"done,omitempty"`
	Verdict  string `json:"verdict,omitempty"`
	Error    string `json:"error,omitempty"`
}

// submitLoaderRequest writes req into the loader's inbox and returns once the loader took it (C4: a
// retry with the same id finds the same request); with wait it then waits for its receipt and exits
// with the verdict's code. Lines go to w, one JSON answer under asJSON.
func submitLoaderRequest(req loader.Request, wait, asJSON bool, w io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	store := loader.Container()
	answer := requestAnswer{Request: req.ID, Kind: req.Kind}
	say := func(code int, line string) int {
		if asJSON {
			body, err := json.Marshal(answer)
			if err != nil {
				fmt.Fprintf(os.Stderr, "marshal answer: %v\n", err)
				return 1
			}
			fmt.Fprintln(w, string(body))
		} else {
			fmt.Fprintln(w, line)
		}
		return code
	}
	if err := store.Submit(req); err != nil {
		answer.Error = err.Error()
		return say(1, err.Error())
	}
	err := pollUntil(ctx, acceptBound, func() (bool, error) { return store.Accepted(req.ID) })
	switch {
	case errors.Is(err, errBound):
		answer.Error = "queued: the loader takes it after the run it is in"
		return say(loader.ExitUndecided, fmt.Sprintf("queued %s %s: the loader takes it after the run it is in (journalctl -u %s)", req.Kind, req.ID, loader.WakeUnit))
	case err != nil:
		answer.Error = err.Error()
		return say(1, err.Error())
	}
	answer.Accepted = true
	if !wait {
		return say(0, fmt.Sprintf("accepted %s %s", req.Kind, req.ID))
	}
	code, line := loader.ExitUndecided, ""
	err = pollUntil(ctx, receiptBound, func() (bool, error) {
		st, rerr := store.ReadState()
		if rerr != nil {
			return false, rerr
		}
		var done bool
		code, line, done = loader.Verdict(st, req.ID)
		answer.Done = done
		return done, nil
	})
	if err != nil && !errors.Is(err, errBound) {
		answer.Error = err.Error()
		return say(1, err.Error())
	}
	answer.Verdict = line
	return say(code, line)
}

// wakeLoader is every old entry point in a crossed container (`update run`, `service start mate`, `mate
// fuse`, `mate update --automatic`): a start of the loader's wake, nothing else (C10).
func wakeLoader(what string) int {
	if err := loader.Wake(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", what, err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "%s: the release loader owns this container; woke it (journalctl -u %s)\n", what, loader.WakeUnit)
	return 0
}

// loaderUpdaterStatus is `zcp mate status`'s "updater" key read from the loader's projection, in the shape
// the Mate server reads (protocol 2) until it reads state.json itself: an attempt in flight is updating, a
// component the loader left waiting is postponed with its reason, and the newest receipt with a failed
// outcome is rolled back.
func loaderUpdaterStatus(st loader.State) *mate.UpdaterStatus {
	mateV, zcpV := st.Committed[loader.ComponentMate].Version, st.Committed[loader.ComponentZCP].Version
	if mateV == "" {
		return nil
	}
	s := &mate.UpdaterStatus{Protocol: 2, Phase: mate.PhaseIdle, RunningVersion: mateV, ZCPVersion: zcpV}
	if st.Phase != loader.PhaseIdle && st.Phase != "" {
		s.Phase = mate.PhaseUpdating
		return s
	}
	for _, c := range []string{loader.ComponentMate, loader.ComponentZCP} {
		if why := st.Waiting[c]; why != "" {
			s.Phase, s.PostponedFor, s.PostponedWhy = mate.PhasePostponed, c, why
			return s
		}
	}
	if len(st.Receipts) == 0 {
		return s
	}
	newest := st.Receipts[len(st.Receipts)-1]
	if o, ok := newest.Outcomes[loader.ComponentMate]; ok && o.State == loader.OutcomeFailed {
		s.Phase, s.FailedVersion = mate.PhaseRolledBack, o.Version
	} else if o, ok := newest.Outcomes[loader.ComponentZCP]; ok && o.State == loader.OutcomeFailed {
		s.Phase, s.FailedVersion = mate.PhaseRolledBack, "zcp "+o.Version
	}
	return s
}

// runLoaderMateUpdate is `zcp mate update` in a crossed container.
func runLoaderMateUpdate(args []string, usage string) int {
	if slices.ContainsFunc(args, isHelpArg) {
		fmt.Fprintln(os.Stdout, usage)
		return 0
	}
	req, a, wakeOnly, err := loaderMateUpdate(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mate update: %v\n%s\n", err, usage)
		return 2
	}
	if wakeOnly {
		return wakeLoader("mate update --automatic")
	}
	return submitLoaderRequest(req, a.flags["--wait"], a.flags["--json"], os.Stdout)
}

// runMateRestart is `zcp mate restart [--wait] [--json] [--request <id>]`: a handover onto the committed
// Mate, the loader's like any other start (row D5).
func runMateRestart(args []string) int {
	const usage = "usage: zcp mate restart [--wait] [--json] [--request <id>]"
	if slices.ContainsFunc(args, isHelpArg) {
		fmt.Fprintln(os.Stdout, usage)
		return 0
	}
	a, err := splitArgs(args, []string{"--wait", "--json"}, []string{"--request"})
	if err == nil && len(a.positional) > 0 {
		err = errors.New("no positional arguments")
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "mate restart: %v\n%s\n", err, usage)
		return 2
	}
	if !loaderCrossed() {
		fmt.Fprintf(os.Stderr, "mate restart: the release loader does not own this container yet; restart the Mate with sudo systemctl restart %s\n", mate.UnitName)
		return 1
	}
	id, err := requestID(a)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mate restart: %v\n", err)
		return 1
	}
	return submitLoaderRequest(loader.Restart(id), a.flags["--wait"], a.flags["--json"], os.Stdout)
}

// runMateHoldLocal is `zcp mate hold-local --for <duration> --reason <text> | --end`: a maintenance stop
// every wake respects, at most 30 minutes (C4).
func runMateHoldLocal(args []string) int {
	const usage = "usage: zcp mate hold-local --for <duration> --reason <text> | zcp mate hold-local --end"
	if slices.ContainsFunc(args, isHelpArg) {
		fmt.Fprintln(os.Stdout, usage)
		return 0
	}
	a, err := splitArgs(args, []string{"--end", "--wait"}, []string{"--for", "--reason", "--request"})
	if err != nil || len(a.positional) > 0 || (a.flags["--end"] == (a.values["--for"] != "")) {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	if !loaderCrossed() {
		fmt.Fprintln(os.Stderr, "mate hold-local: the release loader does not own this container yet")
		return 1
	}
	id, err := requestID(a)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mate hold-local: %v\n", err)
		return 1
	}
	req := loader.ReleaseLocal(id)
	if !a.flags["--end"] {
		d, perr := time.ParseDuration(a.values["--for"])
		if perr != nil {
			fmt.Fprintf(os.Stderr, "mate hold-local: --for %q is not a duration (e.g. 20m)\n", a.values["--for"])
			return 1
		}
		if req, err = loader.HoldLocal(id, a.values["--reason"], time.Now(), d); err != nil {
			fmt.Fprintf(os.Stderr, "mate hold-local: %v\n", err)
			return 1
		}
	}
	return submitLoaderRequest(req, a.flags["--wait"], false, os.Stdout)
}

// runLoaderPin is `zcp mate pin` in a crossed container: the pin is a loader request (row B4).
func runLoaderPin(end bool, values map[string]string) int {
	id, err := loader.NewID()
	if err != nil {
		fmt.Fprintf(os.Stderr, "mate pin: %v\n", err)
		return 1
	}
	switch {
	case end:
		return submitLoaderRequest(loader.PinEnd(id), false, false, os.Stdout)
	case len(values) == 0:
		fmt.Fprintln(os.Stdout, "the dev pin is the release loader's: its receipts are in zcp mate status --json")
		return 0
	}
	var d time.Duration
	if raw, ok := values["--for"]; ok {
		if d, err = time.ParseDuration(raw); err != nil {
			fmt.Fprintf(os.Stderr, "mate pin: --for %q is not a duration (e.g. 24h, 90m)\n", raw)
			return 1
		}
	}
	req, err := loader.Pin(id, values["--reason"], time.Now(), d)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mate pin: %v\n", err)
		return 1
	}
	return submitLoaderRequest(req, false, false, os.Stdout)
}

// loaderMateStatus fills `zcp mate status` from the loader's projection: the committed pair, the
// updater key, no release lookup (the loader asks HQ and the index; zcp asks nobody).
func loaderMateStatus(result mateStatusResult, st loader.State, err error) mateStatusResult {
	if err != nil {
		result.Error = err.Error()
		return result
	}
	result.Installed = st.Committed[loader.ComponentMate].Version
	if result.Installed != "" {
		result.BelowFloor = mate.BelowFloor(result.Installed)
	}
	result.Updater = loaderUpdaterStatus(st)
	result.Latest, result.UpdateAvailable = loaderLatest(st, loader.ComponentMate)
	result.ZCP = zcpReleaseStatus{Installed: st.Committed[loader.ComponentZCP].Version}
	result.ZCP.Latest, result.ZCP.Behind = loaderLatest(st, loader.ComponentZCP)
	return result
}

// loaderStage is the stage in a crossed container: the loader says whether a server serves (a committed
// Mate and no attempt failed to start one), not today's boot file, which no loader-run server writes. A
// "stopped" in the link file is the drain of a server the loader replaced, so it is not read.
func loaderStage(flag bool, st loader.State, err error, link, reason string) (mate.Stage, string) {
	up := err == nil && st.Committed[loader.ComponentMate].Version != "" && st.Phase != loader.PhaseStarting
	if reason == linkReasonStopped {
		link, reason = "", ""
	}
	return mate.StageOf(flag, up, link, reason), reason
}

// linkReasonStopped is the link file's reason a server writes as it stops (docs/mate-contract.md).
const linkReasonStopped = "stopped"

// loaderLatest is a component's latest as the loader last found it: the version it offers (available)
// when there is one, which is then an update, else the committed one.
func loaderLatest(st loader.State, component string) (latest string, offered bool) {
	committed := st.Committed[component].Version
	if v := st.Available[component]; v != "" && v != committed {
		return v, true
	}
	return committed, false
}

// runWorkCmd is zcp-work.service's ExecStart (loader design C9, C11).
func runWorkCmd(args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "usage: zcp work")
		return 2
	}
	if err := service.Work(); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	return 0
}
