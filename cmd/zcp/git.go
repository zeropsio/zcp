package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/tools"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// `zcp git <host> <git args…>` runs one git command inside the dev service
// host, over ssh, in that service's checkout (ops.RunBrokeredGit): git's
// stdout and stderr pass through byte for byte, stdin too when the argv makes
// git read it (`commit -F -`, ops.BrokeredGitReadsStdin), and the exit code
// is git's. Ctrl-C or SIGTERM stop the call; there is no
// deadline of its own, since a push of a large repository takes as long as it
// takes. It is a passthrough of git's own streams, so it writes nothing to
// stdout itself and runs before CLI telemetry.

const gitUsage = "usage: zcp git <host> [-c <key>=<value>]... [-C <dir under /tmp/ or /var/www/>] <git subcommand> [<args>...]"

// Exit codes of `zcp git` that are not git's own.
const (
	// gitExitRefused: the call was refused before anything ran — by its
	// arguments, zcp's records, or, for a lease alias, the lease check
	// (docs/spec-workflows.md §8 DP-2): no lease record, a lease that is
	// lost, one the orchestrator did not answer about or this zcp cannot ask,
	// and a parked one. Each of those is the check's answer, not a failure to
	// read zcp's own records, and nothing reached the container — a refusal.
	gitExitRefused = 2
	// gitExitFailed: zcp's record of the host could not be read.
	gitExitFailed = 1
	// gitExitStopped: Ctrl-C or SIGTERM stopped the call.
	gitExitStopped = 130
	// gitExitSSHFailed: ssh failed, so git gave no answer.
	gitExitSSHFailed = 255
)

// hostVerb is the command a host is resolved for — `zcp git`, `zcp run` — as
// its refusals say it: one resolution of a host to a container and a
// directory (gitTargetOf), in each command's own words.
type hostVerb struct {
	// name is the subcommand: "git", "run".
	name string
	// usage is its usage line.
	usage string
	// elsewhere says where it runs instead, of a host that is this container.
	elsewhere string
	// what names what it runs, as in "run git in the lease it names".
	what string
}

// gitHostVerb is `zcp git`'s.
func gitHostVerb() hostVerb {
	return hostVerb{name: "git", usage: gitUsage, elsewhere: "zcp git runs git in another service's checkout", what: "git"}
}

// gitCmdDeps is what `zcp git` runs on: the container it runs in, the
// directory of zcp's records, the ssh seam and the caller's streams.
type gitCmdDeps struct {
	// verb is the command the host is resolved for; the zero value is
	// `zcp git`'s (hostVerb).
	verb     hostVerb
	rt       runtime.Info
	stateDir string
	ssh      ops.SSHStdioRunner
	// hqIdentity reads the Mate's HQ identity — only for a relayed call,
	// which answers from it and hqHTTP, the client that reaches HQ. nil
	// reads none.
	hqIdentity func() hq.Identity
	hqHTTP     hq.Doer
	// leaseDeps builds what the lease check of a lease alias asks the pool's
	// orchestrator with (resolveInitLeaseDeps), only once the alias has a
	// lease record; nil builds no orchestrator, so every lease is refused as
	// one this zcp cannot ask about.
	leaseDeps func(context.Context) (ops.LeaseDeps, error)
	// leaseEnv is `zcp run`'s ops.LeaseEnv; nil gives a lease nothing.
	leaseEnv func(context.Context, ops.LeaseDeps, string) (map[string]string, []string, error)
	// self is the lease alias of the pool container this process runs in, ""
	// anywhere else; a call to it runs with runHere (ranHere).
	self    string
	runHere func(argv []string) error
	stdin   io.Reader
	stdout  io.Writer
	stderr  io.Writer
	// observe reads host's checkout into the Mate's copies after a call that
	// moved it (a save among them); nil outside a Mate.
	observe func(ctx context.Context, host string)
	// callers runs the Draft's callers pass after a relayed push of a lease
	// (docs/spec-workflows.md §8 DP-44), a line for each copy it changed;
	// nil outside a Mate.
	callers func(ctx context.Context, host string) []string
}

// hostVerb is the command d resolves a host for: `zcp git` unless d names
// another.
func (d gitCmdDeps) hostVerb() hostVerb {
	if d.verb.name == "" {
		return gitHostVerb()
	}
	return d.verb
}

// isGit recognizes `zcp git` before CLI telemetry can add output to git's
// streams or delay its exit.
func isGit(args []string) bool {
	return len(args) >= 1 && args[0] == "git"
}

// runGit is `zcp git` in this container: the runtime read from the live env
// store (the process's own environment may be a unit's), zcp's records from
// their fixed directory, SIGPIPE handled by handleSIGPIPE, and the call
// stopped by Ctrl-C or SIGTERM.
func runGit(args []string) int {
	handleSIGPIPE()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	lookup := mate.LiveLookup(mate.LiveEnvStorePath)
	return runGitCmd(ctx, args, gitCmdDeps{
		self:       thisCopy(),
		runHere:    runHere,
		rt:         runtime.DetectFrom(lookup),
		stateDir:   brokeredGitStateDir(),
		ssh:        platform.NewSystemSSHDeployer(),
		hqIdentity: func() hq.Identity { return mate.HQIdentity(lookup) },
		hqHTTP:     httpc.ByContext(),
		leaseDeps:  resolveInitLeaseDeps,
		stdin:      os.Stdin,
		stdout:     os.Stdout,
		stderr:     os.Stderr,
		observe:    mateCheckoutObserver(runtime.DetectFrom(lookup)),
		callers:    mateDraftCallers(runtime.DetectFrom(lookup)),
	})
}

// mateDraftCallers leases the callers a pushed Draft branch gained
// (tools.DraftCallersAfterPush), in a Mate only.
func mateDraftCallers(rt runtime.Info) func(context.Context, string) []string {
	if !rt.MateEnabled {
		return nil
	}
	return func(ctx context.Context, host string) []string {
		deps, err := resolveLiveLeaseDeps(ctx)
		if err != nil {
			return []string{"the Draft's callers were not read: " + err.Error()}
		}
		return tools.DraftCallersAfterPush(ctx, deps, httpc.ByContext(), rt, host)
	}
}

// mateCheckoutObserver reads a copy's checkout into the Mate's status file
// (tools.ObserveMateCheckout), in a Mate only.
func mateCheckoutObserver(rt runtime.Info) func(context.Context, string) {
	if !rt.MateEnabled {
		return nil
	}
	return func(ctx context.Context, host string) {
		_ = tools.ObserveMateCheckout(ctx, platform.NewSystemSSHDeployer(), brokeredGitStateDir(), host)
	}
}

// handleSIGPIPE catches SIGPIPE, into a channel nobody reads: a relayed call
// writes git's stdout itself, and once SIGPIPE is caught a write to a stdout
// whose reader went away (`zcp git … | head -1`) fails with EPIPE — the copy
// ends, closes its pipe and the call revokes its tokens — instead of killing
// zcp. Caught, not ignored: an ignored disposition survives exec, a caught
// one is reset to the default in every child, so ssh still dies of SIGPIPE
// when it writes to a gone reader — and the remote git with its session —
// rather than keeping the session open and discarding what git goes on
// producing (on a partial clone, fetching every blob lazily).
func handleSIGPIPE() {
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
}

// brokeredGitStateDir is where zcp keeps its records in a zcp container —
// fixed, never the caller's working directory, which `zcp git` may be run
// from anywhere.
func brokeredGitStateDir() string {
	return runtime.ContainerStateDir
}

// runGitCmd runs `zcp git` with args — everything after "git" — on d. A call
// is refused, with exit 2 and one line saying why, before any ssh call when
// the host is no other service of the project, the git arguments are not
// accepted (ops.ParseBrokeredGitArgs), it runs outside a container, or zcp's
// records say the host holds no checkout of its own: a stage (its dev's
// repository is the pair's) or either hostname of a pair keyed by its dev
// pool (a lease holds the checkout). A host the records name runs git in the
// directory its deploys run in (a variant-B dev service: the code volume's
// mount); a service they do not name — an unadopted one — in /var/www. A
// lease alias is asked about first (gitLeaseTarget), but the alias of the
// very container the call is made in runs git right there (ranHere).
//
// In a Mate container a call to an HQ-wired pair — or to a lease of a
// repository on the Mate's HQ, or of a pool pair wired to HQ — is relayed (ops.RunBrokeredGitRelayed): zcp answers
// git's credential requests over the ssh session from the Mate's identity,
// the record's HQ origin and the call's argv (brokeredGitRelayFor). Such a
// call is also refused, with exit 2, for git's own credential subcommands, a
// user -c that decides credentials or transport (ops.CheckRelayedGitArgs),
// and a stdin over the 1 MiB it forwards.
func runGitCmd(ctx context.Context, args []string, d gitCmdDeps) int {
	refuse := func(msg string) int { return gitRefuse(d, msg) }
	if len(args) == 0 {
		return refuse("no host given; " + gitUsage)
	}
	host := args[0]
	here := host == gitHere && !d.rt.InContainer
	if why := gitHostRefusal(host, d.hostVerb()); why != "" && !here {
		return refuse(why)
	}
	gitArgs, err := ops.ParseBrokeredGitArgs(args[1:])
	if err != nil {
		return refuse(err.Error() + "; " + gitUsage)
	}
	if here {
		return runGitHere(ctx, gitArgs, d)
	}
	if !d.rt.InContainer {
		return refuse("runs only in a Zerops container, the zcp service, which reaches " + host + " over the project's ssh")
	}
	if host == d.rt.ServiceName {
		return refuse(fmt.Sprintf("%q is this container itself; %s", host, d.hostVerb().elsewhere))
	}
	if gitChangesLeaseBranch(gitArgs) && platform.ValidateLeaseAlias(host) == nil && !gitReturnsToLeaseBranch(gitArgs, d.stateDir, host) {
		pool, _, _ := strings.Cut(host, "-")
		return refuse(fmt.Sprintf("Lease %s keeps the branch it was acquired for. For another branch, use zerops_lease action=acquire pool=%q branch=<branch>. To check out files, pass -- before the paths.", host, pool))
	}
	// HQ's git answers only from the Mate; the copy's own credential helper
	// says so to a call that needs it.
	if code, here := ranHere(host, append([]string{"env", "GIT_TERMINAL_PROMPT=0", "git"}, gitArgs.Argv()...), d); here {
		return code
	}
	target, stop, stopped := gitTargetOf(ctx, host, d)
	if stopped {
		return stop
	}
	meta, dir := target.meta, target.dir
	stderr := d.stderr
	var refusal *unrelatedWatch
	if gitArgs.Subcommand == gitPushSubcommand {
		refusal = &unrelatedWatch{w: d.stderr}
		stderr = refusal
	}
	var code int
	if isRelayedGit(d.rt, target) {
		if err := ops.CheckRelayedGitArgs(gitArgs); err != nil {
			return refuse(err.Error())
		}
		var id hq.Identity
		switch {
		case target.id != nil:
			id = *target.id
		case d.hqIdentity != nil:
			id = d.hqIdentity()
		}
		relay := brokeredGitRelayFor(meta, id, d.hqHTTP, gitArgs)
		code, err = ops.RunBrokeredGitRelayed(ctx, d.ssh, host, dir, gitArgs, relay, d.stdin, d.stdout, stderr)
		switch {
		case errors.Is(err, ops.ErrBrokeredGitStdinOverCap):
			return refuse(err.Error())
		case errors.Is(err, ops.ErrBrokeredGitStdinUnread), errors.Is(err, ops.ErrBrokeredGitSetup):
			fmt.Fprintf(d.stderr, "zcp git: %v\n", err)
			return gitExitFailed
		case errors.Is(err, ops.ErrBrokeredGitStdinStopped):
			fmt.Fprintf(d.stderr, "zcp git: stopped while reading stdin; nothing ran in %s\n", host)
			return gitExitStopped
		}
	} else {
		code, err = ops.RunBrokeredGit(ctx, d.ssh, host, dir, gitArgs, d.stdin, d.stdout, stderr)
	}
	if err == nil && code != 0 && refusal.seen() {
		fmt.Fprintln(d.stderr, "zcp git: "+topology.ExistingHistoryWay)
	}
	if err == nil {
		if code == 0 && d.observe != nil && gitMovesCheckout(gitArgs) {
			d.observe(ctx, host)
		}
		if code == 0 && d.callers != nil && gitArgs.Subcommand == gitPushSubcommand && isRelayedGit(d.rt, target) && platform.ValidateLeaseAlias(host) == nil {
			for _, line := range d.callers(ctx, host) {
				fmt.Fprintln(d.stderr, "zcp git: "+line)
			}
		}
		return code
	}
	if ctx.Err() != nil {
		fmt.Fprintf(d.stderr, "zcp git: stopped; git may still be running in %s, and any lock it holds there clears by itself when it finishes\n", host)
		return gitExitStopped
	}
	fmt.Fprintf(d.stderr, "zcp git: %v\n", err)
	return gitExitSSHFailed
}

// gitHere is the host that names the checkout in the current directory, on a
// person's own machine only.
const gitHere = "."

// runGitHere runs git in the current directory with the caller's own
// environment and streams, a merge and a pull with `zcp git`'s check.
func runGitHere(ctx context.Context, args ops.BrokeredGitArgs, d gitCmdDeps) int {
	cmd := exec.CommandContext(ctx, "git", args.Argv()...) //nolint:gosec // the caller's own git command
	cmd.Stdin, cmd.Stdout, cmd.Stderr = d.stdin, d.stdout, d.stderr
	// A killed git leaves its index.lock behind; asked to end, it takes it away.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return gitExitStopped
	case errors.As(err, &exit):
		return exit.ExitCode()
	case err != nil:
		fmt.Fprintf(d.stderr, "zcp git: %v\n", err)
		return gitExitFailed
	}
	return 0
}

// unrelatedWatch passes a push's stderr through whole and notes whether HQ
// refused a ref as unrelated_history, a history sharing no commit with main.
type unrelatedWatch struct {
	w    io.Writer
	tail string
	hit  bool
}

const (
	unrelatedHistoryCode = "(unrelated_history)"
	gitPushSubcommand    = "push"
)

func (u *unrelatedWatch) Write(p []byte) (int, error) {
	if !u.hit {
		s := u.tail + string(p)
		u.hit = strings.Contains(s, unrelatedHistoryCode)
		u.tail = s[max(0, len(s)-len(unrelatedHistoryCode)):]
	}
	return u.w.Write(p)
}

func (u *unrelatedWatch) seen() bool { return u != nil && u.hit }

// gitMovingSubcommands are the git subcommands that may move a checkout's
// commit or working tree.
const gitMovingSubcommands = "commit push merge pull checkout switch reset revert cherry-pick rebase stash am restore rm mv"

// gitMovesCheckout is whether a call that ran may have moved the checkout's
// commit or worktree: the Mate's copies then read it again.
func gitMovesCheckout(args ops.BrokeredGitArgs) bool {
	return !args.OtherCheckout() && slices.Contains(strings.Fields(gitMovingSubcommands), args.Subcommand)
}

// gitChangesLeaseBranch checks commands that can move HEAD in the lease's
// checkout. An explicit path checkout and a separate worktree can run there.
func gitChangesLeaseBranch(args ops.BrokeredGitArgs) bool {
	if args.OtherCheckout() {
		return false
	}
	if args.Subcommand == "switch" {
		return true
	}
	if args.Subcommand != "checkout" || len(args.Rest) == 0 {
		return false
	}
	separator := slices.Index(args.Rest, "--")
	return separator < 0 || separator == len(args.Rest)-1
}

// gitReturnsToLeaseBranch is a call that puts the lease's checkout back on
// the lease's own branch and names nothing else.
func gitReturnsToLeaseBranch(args ops.BrokeredGitArgs, stateDir, host string) bool {
	lease, held, err := ops.LeaseTarget(stateDir, host)
	return err == nil && held && lease.Branch != "" && slices.Equal(args.Rest, []string{lease.Branch})
}

// gitRefuse says why a call is refused, in one line, and is its exit code.
func gitRefuse(d gitCmdDeps, msg string) int {
	fmt.Fprintln(d.stderr, "zcp "+d.hostVerb().name+": "+msg)
	return gitExitRefused
}

// gitRecordUnread says zcp could not read its record of host, and is the
// exit code.
func gitRecordUnread(d gitCmdDeps, host string, err error) int {
	fmt.Fprintf(d.stderr, "zcp %s: read zcp's record of %s: %v\n", d.hostVerb().name, host, err)
	return gitExitFailed
}

// gitTarget is where a call runs git — the directory, in the container ssh
// reaches by the call's host — and the record a relayed call answers from,
// nil for none. hqLease: the host is a lease of a repository on the Mate's
// HQ, whose git only the relay answers — the pool stores no credential for
// it — whether or not a pair record names it; id is the Mate's identity that
// was read to tell, nil when none was.
type gitTarget struct {
	dir     string
	meta    *workflow.ServiceMeta
	hqLease bool
	id      *hq.Identity
}

// gitTargetOf is the target of a call to host — `zcp git`'s or `zcp run`'s (d.hostVerb) — or — stopped true — the exit
// code of a call that ends here, its line said: refused (a pool pair, a
// stage, a lease gitLeaseTarget refuses) or a record zcp could not read.
func gitTargetOf(ctx context.Context, host string, d gitCmdDeps) (target gitTarget, code int, stopped bool) {
	if platform.ValidateLeaseAlias(host) == nil {
		return gitLeaseTarget(ctx, host, d)
	}
	verb := d.hostVerb()
	meta, err := workflow.FindServiceMeta(d.stateDir, host)
	if err != nil {
		return gitTarget{}, gitRecordUnread(d, host, err), true
	}
	target = gitTarget{dir: topology.CodeMountRoot, meta: meta}
	if meta == nil {
		return target, 0, false
	}
	if meta.DevIsPool() {
		return gitTarget{}, gitRefuse(d, fmt.Sprintf("%q belongs to the pair keyed by the dev pool %q, which holds no checkout of its own (its hostname reaches a random one of its containers); check the branch out in a lease, zerops_lease action=\"acquire\" pool=%q, and run %s in the lease it names: zcp %s %s-<n> ...", host, meta.Hostname, meta.Hostname, verb.what, verb.name, meta.Hostname)), true
	}
	if _, isStage := meta.StageFor(host); isStage {
		return gitTarget{}, gitRefuse(d, fmt.Sprintf("%q is the stage of %s and holds no checkout of the pair's repository; run %s in its dev service: zcp %s %s ...", host, meta.Hostname, verb.what, verb.name, meta.Hostname)), true
	}
	if wd := meta.WorkingDirFor(host); wd != "" {
		target.dir = wd
	}
	return target, 0, false
}

// gitLeaseTarget is the target of a call to the lease alias host. Only zcp's
// own lease records make an alias reachable, so one zcp holds no record of
// is refused, nobody asked. Every other is asked about before anything
// reaches its container (docs/spec-workflows.md §8 DP-2): through
// initLeaseCheck — ops.LeaseTargetChecked over the API client and
// orchestrators zcp init's lease restore builds — one renew of the record's
// lease. A lost lease is refused naming the release that drops its record,
// an unverified one — the orchestrator did not answer, or this zcp cannot ask
// it — naming why and the status that asks again, and a parked one (DP-28),
// which nothing answers on, naming the unpark: each a refusal, exit 2. A
// lease the orchestrator gives zcp runs git in its checkout,
// ops.LeaseWorkDir; a relayed call to it answers from the record of the pair
// keyed by its pool.
func gitLeaseTarget(ctx context.Context, host string, d gitCmdDeps) (target gitTarget, code int, stopped bool) {
	pool, _, _ := strings.Cut(host, "-")
	noLease := fmt.Sprintf("zerops_lease action=acquire pool=%s branch=<your branch> takes a lease; %q is no lease this zcp holds. Use the alias returned by acquire; zerops_lease action=status lists held leases", pool, host)
	if _, held, err := ops.LeaseTarget(d.stateDir, host); err != nil {
		return gitTarget{}, gitRecordUnread(d, host, err), true
	} else if !held {
		return gitTarget{}, gitRefuse(d, noLease), true
	}
	resolve := d.leaseDeps
	if resolve == nil {
		resolve = func(context.Context) (ops.LeaseDeps, error) { return ops.LeaseDeps{}, nil }
	}
	// What a refused lease check says the call would have done.
	command := "zcp " + d.hostVerb().name
	// In a Mate a sleeping pool wakes before the call reaches its lease
	// (docs/spec-mate.md §2.8f).
	if d.rt.MateEnabled {
		if deps, err := resolve(ctx); err == nil && deps.Client != nil {
			deps = tools.LeaseDepsFor(deps.Client, deps.ProjectID, d.stateDir, deps.Swarm, platform.NewSystemMounter(), platform.NewSystemSSHDeployer(), d.rt)
			if err := ops.WakeLeasePool(ctx, deps, host); err != nil {
				return gitTarget{}, gitRefuse(d, refusalLine(err)), true
			}
		}
	}
	lease, held, err := initLeaseCheck(resolve)(ctx, d.stateDir, host, "reached by "+command)
	var refusal *platform.PlatformError
	switch {
	case errors.As(err, &refusal):
		return gitTarget{}, gitRefuse(d, refusalLine(err)), true
	case err != nil:
		return gitTarget{}, gitRecordUnread(d, host, err), true
	case !held:
		return gitTarget{}, gitRefuse(d, noLease), true
	case lease.Parked:
		return gitTarget{}, gitRefuse(d, refusalLine(ops.LeaseParkedError(lease, command))), true
	}
	meta, err := workflow.FindServiceMeta(d.stateDir, lease.Pool)
	if err != nil {
		return gitTarget{}, gitRecordUnread(d, lease.Pool, err), true
	}
	if !meta.DevIsPool() || meta.Hostname != lease.Pool {
		meta = nil
	}
	target = gitTarget{dir: ops.LeaseWorkDir, meta: meta}
	// Only a Mate's git is relayed: outside one the identity is never read.
	if d.rt.MateEnabled && d.hqIdentity != nil {
		id := d.hqIdentity()
		target.id, target.hqLease = &id, ops.IsHQRemote(lease.Repo, id.Origin)
	}
	return target, 0, false
}

// refusalLine is a refusal's message and, for a platform refusal, what to do
// about it, on one line.
func refusalLine(err error) string {
	line := err.Error()
	var pe *platform.PlatformError
	if errors.As(err, &pe) && pe.Suggestion != "" {
		line = pe.Message + "; " + pe.Suggestion
	}
	return strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(line)
}

// isRelayedGit reports whether a call to target is relayed: in a Mate
// container, every subcommand of a lease of a repository on HQ, and of a pair
// its record — the record naming the host, or for a lease the pair keyed by
// its pool — names wired to an HQ repository, wired through or not, since its
// checkout is a partial clone whose lazy fetches ask for a credential on any
// of them.
func isRelayedGit(rt runtime.Info, target gitTarget) bool {
	if !rt.MateEnabled {
		return false
	}
	return target.hqLease || (target.meta != nil && target.meta.HQ != nil && target.meta.HQ.Repo != "")
}

// brokeredGitRelayFor is what a relayed call to meta's pair answers from:
// the Mate's identity — HQ's host, any path — the record's HQ origin, which
// zcp writes from HQ's own state, or, while the record names none, the origin
// of its repository in the Mate's state HQ answers; and the URLs args write literally.
// A record's origin the person keeps the code on is the relay's Mirror, the
// one GitHub repository a refused push is pointed to origin for.
// Never the record's RemoteURL, written from the checkout's live origin. A
// lease no wired pair's record names (meta nil, or one wired to no HQ
// repository) answers from the identity and args alone.
func brokeredGitRelayFor(meta *workflow.ServiceMeta, id hq.Identity, httpClient hq.Doer, args ops.BrokeredGitArgs) ops.BrokeredGitRelay {
	relay := ops.BrokeredGitRelay{Identity: id, HTTPClient: httpClient}
	switch {
	case meta == nil || meta.HQ == nil || meta.HQ.Repo == "":
	case meta.HQ.Origin != nil && meta.HQ.Origin.URL != "":
		relay.Repos = append(relay.Repos, meta.HQ.Origin.URL)
		if meta.HQ.Origin.Mode == hq.OriginOnGitHub {
			relay.Mirror = meta.HQ.Origin.URL
		}
	default:
		relay.LiveOrigin = &ops.BrokeredGitHQRepo{AppID: meta.HQ.AppID, Repo: meta.HQ.Repo}
	}
	relay.Repos = append(relay.Repos, ops.BrokeredGitArgvURLs(args, id.Origin)...)
	return relay
}

// gitHostRefusal says why host is no service verb may run in — a loopback
// name or address, or no service hostname or lease alias at all — and "" when
// it may be one. The container's own hostname is refused by the caller, which
// knows it.
func gitHostRefusal(host string, verb hostVerb) string {
	switch host {
	case "localhost", "localhost4", "localhost6":
		return fmt.Sprintf("%q is this container itself; %s", host, verb.elsewhere)
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return fmt.Sprintf("%q is this container itself; %s", host, verb.elsewhere)
	}
	if platform.ValidateMountName(host) != nil {
		return fmt.Sprintf("%q is no service hostname or lease alias; %s", host, verb.usage)
	}
	return ""
}
