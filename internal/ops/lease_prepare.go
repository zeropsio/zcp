package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/state/leases"
	"github.com/zeropsio/zcp/internal/topology"
)

// A dev pool's image bakes the part's dependencies into /var/www through
// run.prepareCommands: they survive a reset, and the checkout's `git clean
// -fd` keeps them (they are ignored). A branch whose lockfile differs needs an
// incremental install on top: the repository's own, declared as `prepare` in
// .zcp/dev-servers.json (docs/spec-mate.md §2.8a.1), or its lock files'
// (lease_dependencies.go). After a successful checkout zcp runs it in /var/www as a call of
// its own, then starts or reloads the supervisor, which starts the declared
// servers. Its failure never hands the container back and is never a checkout
// failure: the lease holds the branch either way, and the acquire result
// reports it (docs/spec-workflows.md §8 DP-14).

// leasePrepareTimeout bounds what an acquire runs for the checkout's
// dependencies (leasePrepareStep); an incremental install takes seconds, a
// full one on a cold cache tens of seconds.
const leasePrepareTimeout = 5 * time.Minute

// leasePrepareOutputLines is how much of a failed prepare's output the result
// carries.
const leasePrepareOutputLines = 20

// leasePrepareSlow is how long a prepare command that succeeded may take
// before the acquire says the pool's image is behind: on an image that holds
// the branch's dependencies the incremental install takes seconds, so a
// minute of it means every acquire of the pool installs them again.
const leasePrepareSlow = time.Minute

// LeasePrepare is what the repository's prepare command, or zcp's install of
// the checkout's dependencies, did after an acquire's checkout.
type LeasePrepare struct {
	Command string `json:"command"`
	OK      bool   `json:"ok"`
	// ExitCode is the failed command's exit status (-1 when it has none: it
	// did not finish in time, or ssh failed).
	ExitCode int   `json:"exitCode,omitempty"`
	Millis   int64 `json:"ms"`
	// Output is the tail of a failed command's output.
	Output string `json:"output,omitempty"`
}

// leasePrepareStep is what an acquire runs before the dev servers start: the
// command it reports and the script that runs it; chosen: zcp chose it from
// the lock files, the repository declares none.
type leasePrepareStep struct {
	command string
	script  string
	chosen  bool
	// unbaked: the app is new, so no image can hold what the step installs yet.
	unbaked bool
}

func (s leasePrepareStep) named() string {
	if s.chosen {
		return "zcp's install of the checkout's dependencies"
	}
	return "the repository's prepare command"
}

// prepareStep is the repository's own prepare command, or the install of the
// checkout's lock files where it declares none; no command when there is
// nothing to run.
func (r leaseCheckoutRead) prepareStep(pool string) (leasePrepareStep, string) {
	if r.declaration != nil && strings.TrimSpace(r.declaration.Prepare) != "" {
		prepare := r.declaration.Prepare
		return leasePrepareStep{command: prepare, script: leasePrepareCommand(LeaseWorkDir, prepare)}, ""
	}
	installs, note := r.dependencies.installs(r.declaration, pool)
	if len(installs) == 0 {
		return leasePrepareStep{}, note
	}
	return leasePrepareStep{command: joinInstalls(installs), script: leaseInstallCommand(LeaseWorkDir, installs), chosen: true}, note
}

// afterLeaseCheckout runs what follows a successful checkout: the
// repository's prepare command or the install of its lock files
// (prepareStep), then the supervisor's start when none
// answers, the servers' overlay when the supervisor takes it
// (sendCheckoutOverlay, under the group's lock), and — for a supervisor that
// answered before the checkout, whose boot may have started the declared
// servers on the files /var/www held then — a reload after that overlay, so
// the declared servers start under it, and a restart of each server the
// reload left running as it found it, so every server runs the checked-out
// files (restartPreCheckoutServers). It fills v's prepare report, the
// overlay the supervisor took, the supervisor step's time on a lease the
// acquire reserved (v.Timings) and the notes, and answers whether a supervisor
// answers on the lease now — one zcp found or started — whose dev servers the
// acquire then reads; nothing in it fails the acquire.
func afterLeaseCheckout(ctx context.Context, d LeaseDeps, alias string, v *LeaseView) bool {
	secrets := leaseSecrets(d, v.Pool)
	read, note := readLeaseCheckout(ctx, d.SSH, alias, "so zcp ran no prepare command and installed nothing")
	installed := false
	if !d.NewApp {
		read.dependencies.manifests = read.dependencies.ofBranch()
	}
	if note == "" {
		step, open := read.prepareStep(v.Pool)
		step.unbaked = len(read.dependencies.manifests) > 0
		if step.command != "" {
			v.Prepare, note = runLeasePrepare(ctx, d.SSH, alias, v.Pool, step, secrets)
		}
		note = joinNotes(open, note)
		installed = v.Prepare == nil || v.Prepare.OK
	}
	supervisorBegun := d.now()
	r, err := ensureLeaseSupervisor(ctx, d.SSH, alias)
	v.SupervisorVersion = r.version
	r.log = scrubSecrets(r.log, secrets)
	supervised := err == nil && (r.outcome == leaseSupervisorRunning || r.outcome == leaseSupervisorStarted)
	var wireNote, refused string
	if supervised {
		env, sent, wn, envErr := sendCheckoutOverlay(ctx, d, alias, read)
		wireNote = wn
		switch {
		case envErr != nil:
			refused = overlayRefusedNote(alias, env, envErr)
		case sent && env.reported():
			v.Reaches = &env
		}
		if r.outcome == leaseSupervisorRunning {
			reloaded, rerr := supervisorCtl(ctx, d.SSH, alias, "reload")
			if rerr != nil {
				r.reloadErr = rerr
			}
			v.PreCheckout = restartPreCheckoutServers(ctx, d.SSH, alias, r.found, reloaded, rerr)
		}
	} else {
		wireNote = checkoutOverlayNote(ctx, d, alias, read)
	}
	if v.Timings != nil {
		v.Timings.SupervisorMs = d.sinceMs(supervisorBegun)
	}
	v.Note = joinNotes(v.Note, note, wireNote, scrubSecrets(leaseSupervisorNote(alias, r, err), secrets), refused, preCheckoutNote(alias, v.PreCheckout), d.supervisorCurrencyNote(alias, r.version))
	// Last, so a zcp that ends before the servers start leaves the copy not
	// installed and the next acquire starts them too.
	if installed {
		markLeaseInstalled(ctx, d.SSH, alias)
	}
	return supervised
}

// restartPreCheckoutServers restarts, on the checked-out files, each server a
// supervisor that answered before the checkout ran then (found) and still
// runs as that same process after the reload: a reload restarts only a server
// whose declared run changed, so every other one would go on serving the
// files from before the checkout — those a warm container's boot started on
// the image's /var/www among them (DP-13). A refused reload restarts nothing
// (the supervisor did not take the checked-out declaration). A server that
// crashed on those files, for want of a dependency the prepare command
// installs, is started once too: a reload leaves it down. It answers, sorted, the servers left on the files from before the checkout:
// each the supervisor did not restart, every one it ran when the reload was
// refused.
func restartPreCheckoutServers(ctx context.Context, ssh SSHDeployer, alias string, found map[string]serverProcess, reloaded devsup.State, reloadErr error) []string {
	var left []string
	for _, name := range slices.Sorted(maps.Keys(found)) {
		before := found[name]
		if before.Status == devsup.StatusCrashed && reloadErr == nil && reloaded.Servers[name].Status == devsup.StatusCrashed {
			// Best effort: the acquire's dev server read names one still down.
			_, _ = supervisorCtl(ctx, ssh, alias, "restart", name)
			continue
		}
		if !before.live() {
			continue
		}
		if reloadErr == nil {
			now, ok := reloaded.Servers[name]
			if !ok || now.Pid != before.Pid || now.LeaderStart != before.LeaderStart {
				continue
			}
			if _, err := supervisorCtl(ctx, ssh, alias, "restart", name); err == nil {
				continue
			}
		}
		left = append(left, name)
	}
	return left
}

// preCheckoutNote names the servers an acquire left on the files from before
// its checkout and the call that restarts each on the branch's; "" for none.
func preCheckoutNote(alias string, left []string) string {
	if len(left) == 0 {
		return ""
	}
	calls := make([]string, 0, len(left))
	for _, name := range left {
		calls = append(calls, fmt.Sprintf("zerops_dev_server action=restart hostname=%q name=%q", alias, name))
	}
	return fmt.Sprintf("dev server(s) %s still run the files from before the checkout: the supervisor did not restart them on the checked-out ones; restart each: %s",
		strings.Join(left, ", "), strings.Join(calls, "; "))
}

// staleImageNote is what an acquire says when what it ran for the
// dependencies (named) succeeded but took leasePrepareSlow or longer: the
// pool's image most likely holds older dependencies than the branch, so each
// acquire pays the install again, and a deploy of the pool from main followed by a rollout
// bakes the current ones (DP-14). "" for a prepare that failed or was quick.
func staleImageNote(pool, alias, named string, p *LeasePrepare) string {
	if p == nil || !p.OK || p.Millis < leasePrepareSlow.Milliseconds() {
		return ""
	}
	took := (time.Duration(p.Millis) * time.Millisecond).Round(time.Second)
	return fmt.Sprintf("%s took %s — pool %s's image most likely holds older dependencies than this branch, so every acquire installs them again. "+
		"Tell the person the wait was that install and carry on with the work. Once its change is open, bake main's dependencies into the image: "+
		"zerops_deploy sourceService=%q targetService=%q sha=\"origin/main\", then zerops_lease action=rollout pool=%q — "+
		"a held lease keeps its version, the next acquire starts on the new image. "+
		"A pool whose run.prepareCommands install no dependencies needs that install added there first. "+
		"When the pool was already deployed from the main this branch was cut from, the command itself is what takes long: say that instead and deploy nothing",
		named, took, pool, alias, pool, pool)
}

// leaseSecrets are the secrets zcp holds that every process of a pool
// container reads in the pool's service env, and so a repository's prepare
// or a supervisor that prints its env prints: the pool's orchestrator bearer
// as zcp's live env names it (liveBearer). The person's GIT_TOKEN zcp never
// holds, so it cannot take it out (review R4-6).
func leaseSecrets(d LeaseDeps, pool string) []string {
	if pool == "" {
		return nil
	}
	// A live env zcp cannot read gives no bearer to take out; the call that
	// reads the bearer reports that read's error itself.
	if bearer, _, err := liveBearer(d, pool); err == nil && bearer != "" {
		return []string{bearer}
	}
	return nil
}

// scrubSecrets is text with every one of secrets replaced by [redacted].
func scrubSecrets(text string, secrets []string) string {
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	return text
}

// acquiredDevServers reads the dev servers of the lease behind rec once, as
// the acquire left them, and projects them as the envelope does
// (DevServerStates): each server's status verbatim — a server whose port does
// not answer yet is starting; nothing here waits for it — and the preview
// server's preview URL, as zerops_dev_server status reports it. A read that
// found none is the empty slice, which the envelope sends as [] (the client
// replaces its last read with it). A read that fails leaves them unread
// (nil): the acquire's notes already say what is wrong with the supervisor,
// and zerops_dev_server action=status reads it. Beside them it answers the
// lease's Draft (LeaseDraft) from the same read's previewPortBase.
func acquiredDevServers(ctx context.Context, d LeaseDeps, rec leases.Record, subdomainOn bool) ([]topology.DevServerState, *LeaseDraft) {
	ds, err := ReadDevServers(ctx, d.SSH, rec.Alias(), "")
	if err != nil {
		return nil, nil
	}
	var draft *LeaseDraft
	if base := ds.Declared.PreviewPortBase; base > 0 {
		draft = &LeaseDraft{From: base + 1, To: base + devsup.PoolContainerCeiling}
		if rec.StableNumber > 0 {
			draft.URL = leasePreviewURL(ctx, d.Client, d.ProjectID, rec.PoolHostname, base+rec.StableNumber, false)
		}
	}
	ds.Service = rec.PoolHostname
	servers := DevServerStates(ctx, d.Client, d.ProjectID, &DevServerResult{Hostname: rec.Alias(), Pool: rec.PoolHostname, Read: ds, subdomainOn: subdomainOn})
	if runtime.DetectFrom(mate.LiveLookup(mate.LiveEnvStorePath)).MateEnabled {
		target := MateCopyTarget{Hostname: rec.Alias(), Pool: rec.PoolHostname, Branch: rec.Branch, AcquiredAt: rec.AcquiredAt}
		if err := ReportMateCopy(ctx, d, mate.StatusFilePath(), target, ds); err != nil {
			fmt.Fprintf(os.Stderr, "[zcp] report acquired copy: %v\n", err)
		}
		if err := StoreMateLeaseServers(d.StateDir, mate.StatusFilePath(), leaseTargetInfo(rec), servers, ds.ReadAt); err != nil {
			fmt.Fprintf(os.Stderr, "[zcp] publish lease servers: %v\n", err)
		}
	}
	return servers, draft
}

// leaseCheckoutRead is what an acquire reads in the container after its
// checkout: the checked-out declaration — nil when there is none or zcp could
// not read it — the version of the image's zcp-devsup, empty without one, and
// what an install is chosen from.
type leaseCheckoutRead struct {
	declaration  *devsup.Declaration
	supervisor   SupervisorVersion
	dependencies checkoutDependencies
}

// leaseDeclarationCommand reads the image's zcp-devsup version, what an
// install is chosen from (leaseDependenciesRead) and the checked-out
// declaration, each closed by a devsup section: version with
// `ctl version`'s exit (127 without the binary); declaration 0 with the file
// above it, 1 when there is none.
func leaseDeclarationCommand(workDir string) string {
	f := shellQuote(devDeclarationFile(workDir))
	return leaseSupervisorVersionRead + "; " + leaseDependenciesRead(workDir) + "; " +
		`if [ -f ` + f + ` ]; then cat ` + f + `; echo; echo '@@zcp-devsup declaration 0'; else echo '@@zcp-devsup declaration 1'; fi`
}

// leasePrepareCommand runs the repository's prepare command in workDir, with
// the ssh session's env and no stdin (a prompt fails instead of waiting), in
// a scope of its own (ownScopeStep): an install starts as many processes as
// a repository's checks. Both are shell-quoted.
func leasePrepareCommand(workDir, prepare string) string {
	return ownScopeStep(ownScopePrepare) + "cd " + shellQuote(workDir) + " || exit; " + leaseBeginInstall() + "/bin/sh -c " + shellQuote(prepare) + " </dev/null 9>&-"
}

// readLeaseCheckout reads the checked-out declaration and the supervisor's
// version. note says why the declaration could not be read, then what that
// means (unread: "so no prepare command ran"), "" when it could or there is
// none.
func readLeaseCheckout(ctx context.Context, ssh SSHDeployer, alias, unread string) (leaseCheckoutRead, string) {
	readCtx, cancel := context.WithTimeout(ctx, containerIdentityTimeout)
	out, err := ssh.ExecSSH(readCtx, alias, leaseDeclarationCommand(LeaseWorkDir))
	cancel()
	if err != nil {
		return leaseCheckoutRead{}, fmt.Sprintf("zcp could not read the checked-out %s, %s (%s)", devsup.DeclarationPath, unread, sshFailureText(err))
	}
	sections, err := splitDevsupSections(string(out))
	decl, ok := sections["declaration"]
	if err != nil || !ok {
		return leaseCheckoutRead{}, fmt.Sprintf("zcp could not read the checked-out %s, %s (unreadable answer %q)", devsup.DeclarationPath, unread, boundedText(string(out)))
	}
	var read leaseCheckoutRead
	if version, ok := sections["version"]; ok && version.code == devsupCodeOK {
		_ = json.Unmarshal([]byte(version.body), &read.supervisor)
	}
	read.dependencies = parseCheckoutDependencies(sections["dependencies"].body)
	if decl.code != 0 {
		return read, ""
	}
	d, err := devsup.ParseDeclaration([]byte(decl.body))
	if err != nil {
		return read, fmt.Sprintf("the checked-out %s cannot be read, %s: %v", devsup.DeclarationPath, unread, err)
	}
	read.declaration = &d
	return read, ""
}

// runLeasePrepare runs step in the lease's work dir and reports it, a
// failed one's output with secrets taken out before its tail is bounded, so
// no fragment of one survives the cut.
func runLeasePrepare(ctx context.Context, ssh SSHDeployer, alias, pool string, step leasePrepareStep, secrets []string) (*LeasePrepare, string) {
	runCtx, cancel := context.WithTimeout(ctx, leasePrepareTimeout)
	defer cancel()
	begun := time.Now()
	answer, err := ssh.ExecSSH(runCtx, alias, step.script)
	p := &LeasePrepare{Command: step.command, OK: err == nil, Millis: time.Since(begun).Milliseconds()}
	out, unignored := cutUnignored(string(answer))
	ignore := unignoredNote(unignored)
	if err == nil {
		if ignore == "" && !step.unbaked {
			return p, staleImageNote(pool, alias, step.named(), p)
		}
		return p, ignore
	}
	p.ExitCode = exitStatus(err)
	p.Output = boundedTail(lastLines(scrubSecrets(out, secrets), leasePrepareOutputLines))
	switch {
	case p.Output != "":
	case len(unignored) > 0:
		p.Output = "it printed nothing"
	default:
		p.Output = boundedText(scrubSecrets(sshFailureText(err), secrets))
	}
	rerun := shellQuote("cd " + LeaseWorkDir + " && " + step.command)
	note := fmt.Sprintf("%s failed (exit %d) — the branch is checked out and the lease is held, but its dev servers may miss what the command installs; run it again over SSH: ssh %s %s",
		step.named(), p.ExitCode, alias, rerun)
	if step.chosen {
		note += " (a repository that needs another command declares it as `prepare` in " + devsup.DeclarationPath + ")"
	}
	return p, joinNotes(note+supervisorOutputClause(p.Output), ignore)
}
