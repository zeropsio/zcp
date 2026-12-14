package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	zcpinit "github.com/zeropsio/zcp/internal/init"
	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/server"
	"github.com/zeropsio/zcp/internal/update"
	"github.com/zeropsio/zcp/internal/updater"
)

// statusManifestTimeout bounds `zcp mate status`'s manifest fetch — a small
// JSON file, same budget as the manifest resolver's own internal timeout.
const statusManifestTimeout = 5 * time.Second

// runMateCmd implements `zcp mate status [--json] [--local]`,
// `zcp mate update [--json] [--automatic|--force]`, `zcp mate configure`,
// `zcp mate pin`, the dev pin's one writer, and `zcp mate fuse`, the keep job
// its systemd units run (mate_fuse.go). args is everything after "mate".
func runMateCmd(args []string) int {
	const usage = "usage: zcp mate <status|update> [--json] [--local] [--automatic|--force] | zcp mate update [--wait] [--request <id>] [--mate <v>] [--zcp <v>] | zcp mate restart | zcp mate force | zcp mate hold-local | zcp mate configure | zcp mate pin [--for <duration> --reason <text> | --end]"
	if len(args) == 0 {
		log.Print(usage)
		return 1
	}
	if isHelpArg(args[0]) {
		fmt.Fprintln(os.Stdout, usage)
		return 0
	}
	switch args[0] {
	case mateVerbStatus:
		return runMateStatus(args[1:])
	case "update":
		return runMateUpdate(args[1:])
	case "configure":
		return runMateConfigure(args[1:])
	case "pin":
		return runMatePin(args[1:])
	case "restart":
		return runMateRestart(args[1:])
	case "hold-local":
		return runMateHoldLocal(args[1:])
	case "force":
		return runMateForce(args[1:], os.Stdout, os.Stderr, liveForceDeps())
	case "fuse":
		return runMateFuse(args[1:])
	case "reconcile":
		return runMateReconcile(args[1:])
	default:
		log.Print(usage)
		return 1
	}
}

// mateVerbStatus names the `zcp mate status` subcommand as a constant rather
// than a repeated literal: cmd/zcp/capture.go and cmd/zcp/telemetry_cmd.go
// each already switch on their own unrelated "status" verb in this same
// package (goconst dedups per package, not per file).
const mateVerbStatus = "status"

// mateStatusResult is `zcp mate status --json`'s answer (spec-mate.md
// §2.1a, MD-17): where the container stands on its way to being a Mate, what
// zcp knows about the installed and latest mate release,
// from the same resolver DesiredRelease() (LastReadRelease() under --local) —
// never a fresh install — and about this zcp against its latest release, with
// whether a container restart would change either (§2.9).
type mateStatusResult struct {
	Stage           mate.Stage          `json:"stage"`
	LinkReason      string              `json:"linkReason,omitempty"`
	Installed       string              `json:"installed"`
	Minimum         string              `json:"minimum"`
	BelowFloor      bool                `json:"belowFloor"`
	Latest          string              `json:"latest"`
	Contract        int                 `json:"contract"`
	Capabilities    []string            `json:"capabilities"`
	UpdateAvailable bool                `json:"updateAvailable"`
	CheckedAt       string              `json:"checkedAt"`
	Error           string              `json:"error,omitempty"`
	LastRead        *mateLastRead       `json:"lastRead,omitempty"`
	Updater         *mate.UpdaterStatus `json:"updater,omitempty"`
	// Loader is state.json as the release loader wrote it, in a crossed container (C2).
	Loader *loader.State    `json:"loader,omitempty"`
	ZCP    zcpReleaseStatus `json:"zcp"`
	DevPin *mate.DevPin     `json:"devPin,omitempty"`
}

// mateLastRead is the release list's last good read: the version it named
// and when.
type mateLastRead struct {
	Version string    `json:"version"`
	At      time.Time `json:"at,omitzero"`
}

// runMateStatus answers what zcp knows about the installed and latest mate
// release. It never installs anything, and it always exits 0 — even when
// the manifest is unreachable, in which case Error names why and
// UpdateAvailable is false.
func runMateStatus(args []string) int { return runMateStatusFor(args, server.Version) }

// runMateStatusFor is runMateStatus for a zcp of version zcpVersion. Every
// status reads both release sources; --local answers from the releases last
// read instead, without a network call, for the Mate server's read at its
// boot.
func runMateStatusFor(args []string, zcpVersion string) int {
	flags, code, done := commandFlags("usage: zcp mate status [--json] [--local]", args, "--json", "--local")
	if done {
		return code
	}
	printMateStatus(readMateStatus(zcpVersion, flags["--local"]), flags["--json"])
	return 0
}

// mateCapabilityPreviews says this zcp builds a change's previews in services
// of its own and keeps each stage on main (docs/spec-mate.md §2.8e Who builds
// previews): it keeps no stage lock and builds nothing onto a stage half.
const mateCapabilityPreviews = "previews"

// mateCapabilityPreviewsWake says this zcp sweeps a change's previews to
// sleep once nobody used them for an hour and wakes them on HQ's `wake`
// (docs/spec-mate.md §2.8e Sleep and wake, Who builds previews).
const mateCapabilityPreviewsWake = "previews-wake"

// mateCapabilityChangeNumbers says this zcp names a change by its
// application's number alone on HQ's change routes, in a preview's mark, in
// the runs value and in the state file's wakes (docs/spec-mate.md §2.8e Who
// reads a change across repositories): a Mate server that reads only this
// advertises changes protocol 1 and keeps its one-repository changes.
const mateCapabilityChangeNumbers = "change-numbers"

// mateCapabilityChangeRepos says this zcp also reads a change as touching
// several repositories: a head in each, a build's repositories in its take
// and finish, the part set's calls, an opening that joins its branch's
// change (docs/spec-mate.md §2.8e Who reads a change across repositories).
const mateCapabilityChangeRepos = "change-repos"

// mateCapabilityPoolsSleep says this zcp puts a Mate's dev pools to sleep
// once nobody used them for an hour, judged with the state file's `turn`, and
// wakes them on a use, a turn starting and HQ's `wake` of a Draft
// (docs/spec-mate.md §2.8f).
const mateCapabilityPoolsSleep = "pools-sleep"

// mateCapabilityPreviewsCheck says this zcp runs HQ's stage checks of a
// described revision (Preview builds of origin describe) and keeps no check
// of its own (docs/spec-mate.md §2.8a.6): HQ queues them only for a Mate
// that lists it.
const mateCapabilityPreviewsCheck = "previews-check"

// mateCapabilities is the one list of what this zcp offers the Mate and HQ:
// mate status reports it, and zcp capabilities gives it to the release
// workflow, which signs it into the zcp manifest (loader design C10, row L2).
func mateCapabilities() []string {
	return []string{inventoryVerb, mateCapabilityPreviews, mateCapabilityPreviewsWake, mateCapabilityChangeNumbers, mateCapabilityChangeRepos, mateCapabilityPoolsSleep, mateCapabilityPreviewsCheck}
}

// capabilitiesAnswer is zcp capabilities --json.
type capabilitiesAnswer struct {
	Contract     int      `json:"contract"`
	Capabilities []string `json:"capabilities"`
}

func runCapabilitiesCmd(args []string, w io.Writer) int {
	if len(args) != 1 || args[0] != jsonFlag {
		fmt.Fprintln(os.Stderr, "usage: zcp capabilities --json")
		return 2
	}
	body, err := json.Marshal(capabilitiesAnswer{Contract: mate.SupportedContract, Capabilities: mateCapabilities()})
	if err != nil {
		fmt.Fprintf(os.Stderr, "capabilities: %v\n", err)
		return 1
	}
	fmt.Fprintln(w, string(body))
	return 0
}

// readMateStatus is the one reader behind `zcp mate status`: the installed
// and latest Mate, the version to run, and this zcp of version zcpVersion
// against its latest release.
func readMateStatus(zcpVersion string, local bool) mateStatusResult {
	result := mateStatusResult{
		Contract:     mate.SupportedContract,
		Capabilities: mateCapabilities(),
		Minimum:      mate.MinimumMateVersion,
		CheckedAt:    time.Now().UTC().Format(time.RFC3339),
	}
	flag := runtime.DetectFrom(mate.LiveLookup(mate.LiveEnvStorePath)).MateEnabled
	if store := loader.Container(); store.Crossed() {
		st, err := store.ReadState()
		link, reason := hq.ReadMateLink(hq.MateStatePath())
		result.Stage, result.LinkReason = loaderStage(flag, st, err, link, reason)
		return loaderMateStatus(result, st, err)
	}
	result.Stage, result.LinkReason = mate.ReadStage(flag)
	versions := mate.ReadVersions()
	result.Installed = versions.Current
	result.DevPin = versions.DevPin
	if result.Installed != "" {
		result.BelowFloor = mate.BelowFloor(result.Installed)
	}
	result.Updater = updater.Status(update.MateStore(), versions)

	ctx, cancel := context.WithTimeout(context.Background(), statusManifestTimeout)
	defer cancel()
	zcpRelease := startZCPReleaseLookup(ctx, zcpVersion, local, versions.DevPin != nil)
	if !local {
		// A failed read is recorded beside the last good one, which
		// LastReadRelease then names.
		_, _ = mate.DesiredRelease(ctx, http.DefaultClient)
	}
	read, good := mate.LastReadRelease()
	if good {
		result.LastRead = &mateLastRead{Version: read.Version, At: read.ReadAt}
	}
	switch {
	case read.Failure != "":
		result.Error = read.Failure
	case good:
		result.Latest = read.Version
		if result.Installed != "" {
			run := mate.VersionToRun(versions, read.Version)
			result.UpdateAvailable = run != "" && run != result.Installed
		}
	}

	result.ZCP = zcpRelease()
	return result
}

func printMateStatus(result mateStatusResult, asJSON bool) {
	if asJSON {
		data, err := json.Marshal(result)
		if err != nil {
			log.Printf("mate status: marshal result: %v", err)
			return
		}
		fmt.Fprintln(os.Stdout, string(data))
		return
	}

	if result.LinkReason != "" {
		fmt.Fprintf(os.Stdout, "stage: %s (%s)\n", result.Stage, result.LinkReason)
	} else {
		fmt.Fprintf(os.Stdout, "stage: %s\n", result.Stage)
	}
	installed := result.Installed
	if installed == "" {
		installed = "not installed"
	}
	switch {
	case result.Error != "" && result.LastRead != nil:
		fmt.Fprintf(os.Stdout, "mate: installed %s, %s; the last good read named %s at %s\n", installed, result.Error, result.LastRead.Version, result.LastRead.At.Format(time.RFC3339))
	case result.Error != "":
		fmt.Fprintf(os.Stdout, "mate: installed %s, %s\n", installed, result.Error)
	case result.UpdateAvailable:
		fmt.Fprintf(os.Stdout, "mate: installed %s, %s available\n", installed, result.Latest)
	default:
		fmt.Fprintf(os.Stdout, "mate: installed %s, latest %s\n", installed, result.Latest)
	}
	if u := result.Updater; u != nil && u.Phase != mate.PhaseIdle && u.Phase != mate.PhasePostponed {
		fmt.Fprintf(os.Stdout, "updater: %s%s%s\n", u.Phase, prefixed(" ", u.To), prefixed(" ", u.FailedVersion))
	}
	if u := result.Updater; u != nil && u.Phase == mate.PhasePostponed {
		why := ""
		if u.PostponedWhy != "" {
			why = ": " + u.PostponedWhy
		}
		fmt.Fprintf(os.Stdout, "mate: update to %s postponed since %s%s\n", u.PostponedFor, u.PostponedSince, why)
	}
	devZCP := !update.IsRelease(result.ZCP.Installed)
	switch {
	case result.ZCP.Behind:
		fmt.Fprintf(os.Stdout, "zcp: installed %s, %s available; the updater installs it once the Mate is idle\n", result.ZCP.Installed, result.ZCP.Latest)
	case devZCP:
		latest := result.ZCP.Latest
		if latest == "" {
			latest = "unknown"
		}
		fmt.Fprintf(os.Stdout, "zcp: installed %s (dev build), latest %s\n", result.ZCP.Installed, latest)
	}
	if devZCP || mate.IsDevVersion(result.Installed) {
		fmt.Fprintln(os.Stdout, devPinLine(result.DevPin))
	}
}

// devPinLine says what keeps the installed dev builds (docs/spec-mate.md
// §2.1a): the active pin, or the rule that replaces them without one.
func devPinLine(pin *mate.DevPin) string {
	if pin == nil {
		return "no dev pin: the updater replaces a dev build with the newest release"
	}
	return fmt.Sprintf("dev builds pinned until %s (since %s): %s", pin.Until.Format(time.RFC3339), pin.Since.Format(time.RFC3339), pin.Reason)
}

// runMateConfigure implements `zcp mate configure`: the steps of a Mate's
// container that need its owner's key (zcpinit.Configure), which `zcp init`
// runs when the key is there at the start, and which a Mate started without
// it runs once its key is written (docs/spec-mate.md §2.1). Safe to run
// again. Container-only, with ZCP_MATE_ENABLED on; both read from the live
// env store, as the key is.
func runMateConfigure(args []string) int {
	if _, code, done := commandFlags("usage: zcp mate configure", args); done {
		return code
	}
	rt := runtime.DetectFrom(mate.LiveLookup(mate.LiveEnvStorePath))
	if !rt.InContainer {
		fmt.Fprintln(os.Stderr, "zcp mate configure only runs inside a Zerops container")
		return 1
	}
	if !rt.MateEnabled {
		fmt.Fprintln(os.Stderr, "ZCP_MATE_ENABLED is off — mate is not managed on this container")
		return 1
	}
	if err := zcpinit.Configure(rt, initOptions()...); err != nil {
		fmt.Fprintf(os.Stderr, "mate configure: %v\n", err)
		return 1
	}
	fmt.Fprintln(os.Stderr, "mate: configured")
	return 0
}

// runMatePin implements `zcp mate pin`, the dev pin's one writer
// (docs/spec-mate.md §2.1a): with --reason (and --for, DevPinDefault without
// it) it places the pin in place of any earlier one, with --end it removes it,
// and with neither it shows the active one. A refused pin exits 1 and writes
// nothing. Container-only, with ZCP_MATE_ENABLED on.
func runMatePin(args []string) int {
	const usage = "usage: zcp mate pin [--for <duration> --reason <text> | --end]"
	if slices.ContainsFunc(args, isHelpArg) {
		fmt.Fprintln(os.Stdout, usage)
		return 0
	}
	values := map[string]string{}
	end := false
	for rest := args; len(rest) > 0; rest = rest[1:] {
		switch arg := rest[0]; arg {
		case "--end":
			end = true
		case "--for", "--reason":
			if len(rest) == 1 {
				fmt.Fprintf(os.Stderr, "%s needs a value\n%s\n", arg, usage)
				return 2
			}
			rest = rest[1:]
			values[arg] = rest[0]
		default:
			fmt.Fprintf(os.Stderr, "unknown argument %q\n%s\n", arg, usage)
			return 2
		}
	}
	if end && len(values) > 0 {
		fmt.Fprintf(os.Stderr, "--end takes no --for or --reason\n%s\n", usage)
		return 2
	}
	if loaderCrossed() {
		return runLoaderPin(end, values)
	}

	rt := runtime.Detect()
	if !rt.InContainer {
		fmt.Fprintln(os.Stderr, "zcp mate pin only runs inside a Zerops container")
		return 1
	}
	if !rt.MateEnabled {
		fmt.Fprintln(os.Stderr, "ZCP_MATE_ENABLED is off — mate is not managed on this container")
		return 1
	}

	switch {
	case end:
		if err := mate.RemoveDevPin(); err != nil {
			fmt.Fprintf(os.Stderr, "mate pin: %v\n", err)
			return 1
		}
		// Ending the pin is the way back (docs/spec-mate.md §2.1a): the updater runs now and installs the newest
		// release over every dev build through its own drain, judge and commit.
		if err := startUpdater(); err != nil {
			fmt.Fprintf(os.Stderr, "mate pin: dev pin ended, but %v; the updater's next timer run returns the release\n", err)
			return 1
		}
		fmt.Fprintln(os.Stdout, "dev pin ended: the updater is installing the newest release over every dev build")
		return 0
	case len(values) == 0:
		if pin, ok := mate.ActiveDevPin(time.Now()); ok {
			fmt.Fprintln(os.Stdout, devPinLine(&pin))
		} else {
			fmt.Fprintln(os.Stdout, "no dev pin")
		}
		return 0
	}
	d := mate.DevPinDefault
	if raw, ok := values["--for"]; ok {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			fmt.Fprintf(os.Stderr, "mate pin: --for %q is not a duration (e.g. 24h, 90m)\n", raw)
			return 1
		}
		d = parsed
	}
	pin, err := mate.NewDevPin(time.Now(), d, values["--reason"])
	if err == nil {
		err = mate.WriteDevPin(pin)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "mate pin: %v\n", err)
		return 1
	}
	fmt.Fprintln(os.Stdout, devPinLine(&pin))
	return 0
}

// mateUpdateResult is `zcp mate update --json`'s answer (MD-17).
type mateUpdateResult struct {
	Action    string `json:"action"`
	From      string `json:"from,omitempty"`
	Restarted bool   `json:"restarted"`
	Error     string `json:"error,omitempty"`
	Started   bool   `json:"started,omitempty"`
}

// runMateUpdate asks the in-place updater for a run now (design §2.0.2): a request, then a start of
// zcp-update.service, so the Mate server that may be calling it gets its answer at once while the
// updater asks it to drain. Without --automatic the drain asks without the organization's policy (a
// person's or an operator's update); --force is an operator's forced update, whose drain does not
// wait for the Mate's work to end. Container-only, with ZCP_MATE_ENABLED on.
func runMateUpdate(args []string) int {
	const usage = "usage: zcp mate update [--json] [--automatic|--force] | zcp mate update [--wait] <dev Mate tarball>"
	// A crossed container hands the whole command line to the loader: its dev tarball is a dev request
	// there, never dropped into an update of the newest.
	if loaderCrossed() {
		return loaderMateUpdateRun(args, usage)
	}
	var tarball string
	// --wait (with a dev tarball): return the updater's verdict once its run ends (requestUpdate).
	wait := false
	if rest := slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == "--wait" }); len(rest) == 1 && isFile(rest[0]) {
		tarball, wait, args = rest[0], len(rest) < len(args), nil
	}
	flags, code, done := commandFlags(usage, args, "--json", "--automatic", "--force")
	if done {
		return code
	}
	if flags["--force"] && flags["--automatic"] {
		fmt.Fprintf(os.Stderr, "--force takes no --automatic: a forced update is an operator's, never the policy's\n%s\n", usage)
		return 1
	}
	asJSON := flags["--json"]
	rt := runtime.Detect()
	if !rt.InContainer {
		return failMateUpdate(asJSON, "zcp mate update only runs inside a Zerops container")
	}
	if !rt.MateEnabled {
		return failMateUpdate(asJSON, "ZCP_MATE_ENABLED is off — mate is not managed on this container")
	}
	if tarball != "" {
		return requestDevMate(tarball, wait)
	}
	if !flags["--automatic"] {
		if err := update.MateStore().AddRequest(update.WhatZCP, "", flags["--force"]); err != nil {
			return failMateUpdate(asJSON, err.Error())
		}
	}
	if err := startUpdater(); err != nil {
		return failMateUpdate(asJSON, err.Error())
	}
	installed, _ := mate.InstalledVersion()
	printMateUpdateResult(mateUpdateResult{Action: "none", From: installed, Started: true}, asJSON)
	return 0
}

func failMateUpdate(asJSON bool, reason string) int {
	printMateUpdateResult(mateUpdateResult{Action: "none", Error: reason}, asJSON)
	return 1
}

// printMateUpdateResult prints the result exactly once: --json emits it as one
// JSON line to stdout, otherwise one human line goes to stderr.
func printMateUpdateResult(result mateUpdateResult, asJSON bool) {
	if asJSON {
		data, err := json.Marshal(result)
		if err != nil {
			log.Printf("mate update: marshal result: %v", err)
			return
		}
		fmt.Fprintln(os.Stdout, string(data))
		return
	}
	if result.Error != "" {
		log.Printf("mate update: %s", result.Error)
		return
	}
	fmt.Fprintln(os.Stderr, "mate: updater started; it updates once the Mate is idle (zcp mate status)")
}

// prefixed is s after p, "" for an empty s.
func prefixed(p, s string) string {
	if s == "" {
		return ""
	}
	return p + s
}
