package tools

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/ops/wiring"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// handoverCopy is what a hand-over reads of its copy beside the zerops.yaml,
// to ask what the Accept's build will ask.
type handoverCopy struct {
	pool        string
	declaration string // .zcp/dev-servers.json, "" where the copy holds none
	unread      error  // why it did not read
	// broughtIn: the change is the Draft the person's code was brought in on.
	broughtIn bool
	// repo is the copy's repository, branch the change's, and asked what says
	// which parts the change changes, as its build reads it.
	repo, branch string
	asked        ops.Affecting
	// before reads the copy's zerops.yaml as main held it where the branch left
	// main.
	before func(ctx context.Context, file string) (string, error)
	// status is the HTTP status a dev server of the copy answers, 0 for none.
	status func(ctx context.Context, port int, path string) int
	// addresses are the public addresses under a subdomain label the copy's
	// committed code holds, by file.
	addresses func(ctx context.Context, label string) (map[string][]string, error)
	// names says whether the copy's committed code holds word.
	names func(ctx context.Context, word string) (bool, error)
	// born is what brings a main's preview the project does not run yet, beside
	// this change's own files (readBornStage).
	born bornReader
}

type bornReader func(ctx context.Context, repo, stage string) (bornStage, error)

// bornStage is what brings a main's preview the project does not run yet: own,
// the variables of its tier entry; entry, that the recipe's main has one; and
// under, the zerops.yaml of base, the Draft the change starts on, "" for main.
type bornStage struct {
	own   []platform.ServiceEnvVar
	entry bool
	base  int
	under string
}

// stageGiven is what a main's preview reads beside its setup's: its service's
// own variables and the project's, each by name. unborn: the project does not
// run it yet, and own are the ones the merge gives it (bornStageValues).
// comesWith names what brings an unborn stage, "" for this change.
type stageGiven struct {
	own, shared map[string]string
	unborn      bool
	comesWith   string
}

func readHandoverCopy(ctx context.Context, deps ops.LeaseDeps, repo string, number int, held descriptionCopy, asked ops.Affecting, born bornReader) handoverCopy {
	declaration, unread := ops.ReadDevServerDeclaration(ctx, deps.SSH, held.name, held.root)
	return handoverCopy{
		pool:        held.pool,
		declaration: declaration,
		unread:      unread,
		broughtIn:   workflow.PairBornOnDraft(deps.StateDir, number) != nil,
		repo:        repo,
		branch:      held.branch,
		asked:       asked,
		born:        born,
		before: func(ctx context.Context, file string) (string, error) {
			return ops.ReadConfigFileBeforeBranch(ctx, deps, held.name, held.root, file)
		},
		status: func(ctx context.Context, port int, path string) int {
			return ops.LocalHTTPStatus(ctx, deps.SSH, held.name, port, path)
		},
		addresses: func(ctx context.Context, label string) (map[string][]string, error) {
			return ops.PublicAddressesInCode(ctx, deps, held.name, held.root, label)
		},
		names: func(ctx context.Context, word string) (bool, error) {
			return ops.CodeNames(ctx, deps, held.name, held.root, word)
		},
	}
}

// changes says whether the change changes part, whose main's preview is main,
// nil for a part it adds.
func (c handoverCopy) changes(part string, main *platform.ServiceStack) bool {
	ref, asked := hq.PartRef{Repo: c.repo, Part: part}, c.asked
	if main == nil {
		asked.Added = append(slices.Clone(asked.Added), ref)
	}
	return asked.Changed(ref)
}

// previewRefusal says why the Preview of the part whose main's preview is at,
// its setup declared in body and its dev half pool, would fail or show no app;
// "" when nothing says it would, or the change does not change
// the part. main is the part's main's preview, nil for a part the change adds.
func (c handoverCopy) previewRefusal(ctx context.Context, body string, at topology.StageRef, pool string, main *platform.ServiceStack) string {
	changed := c.changes(at.Hostname, main)
	setup := at.SetupName
	servers := c.serversOf(pool)
	runsApp := slices.ContainsFunc(servers, func(s devsup.Server) bool { return !ops.IsStaticPreviewServer(s) })
	if (c.broughtIn || changed && runsApp) && slices.Contains(ops.PlaceholderSetups(body), setup) {
		return fmt.Sprintf("setup %s in zerops.yaml still builds Mate's \"Not built yet\" page. Write its own build, files, port and start there, as the app runs in this Draft, and keep `cache: true` in its build.", setup)
	}
	if !changed {
		return ""
	}
	if main == nil {
		main = &platform.ServiceStack{}
	}
	own := previewBinding{part: hq.PreviewPart{Repo: c.repo, Part: at.Hostname, Setup: setup}, stage: main, pool: pool}.own(body)
	if !own.dynamic {
		return "" // it serves on a port of the platform's, and its dev server is another program
	}
	stage, err := own.reviewStage(body, c.declaration)
	if err != nil {
		return err.Error() + "."
	}
	if i := slices.IndexFunc(servers, func(s devsup.Server) bool { return ops.StartsAboveItsPart(body, setup, s.Command, s.Cwd) }); i >= 0 {
		dir := strings.Trim(servers[i].Cwd, "/")
		return fmt.Sprintf("setup %s starts %q in the repository's root, and dev server %s runs it in %s/. Ship that folder's contents with `deployFiles: %s/~`, or name the folder in run.start.",
			setup, servers[i].Command, servers[i].Name, dir, dir)
	}
	server, ok := devsup.PreviewServer(servers)
	if i := slices.IndexFunc(servers, func(s devsup.Server) bool { return s.Port == stage.HTTPPort }); i >= 0 {
		server, ok = servers[i], true
	}
	if stage.HTTPPort == 0 || !ok || pool == "" || pool != c.pool {
		return ""
	}
	if c.status(ctx, server.Port, stage.Path) != 404 {
		return ""
	}
	return fmt.Sprintf("its readiness check asks setup %s for %s, and dev server %s in this copy answers 404 there. Serve that path, or name one the app answers in deploy.readinessCheck.httpGet.path.",
		setup, stage.Path, server.Name)
}

// stageNamesRefusal refuses a changed part whose setup, in body kept as file,
// reaches a part of the application (names) by its name in this Mate's
// project: every Stage and Production runs the part under another name, so its
// caller would not reach it there, while the Draft and its Preview show nothing
// wrong. The value belongs on the stage's service instead: a running stage's is
// set there, and one the change adds, born not running, is created with those its
// dev pool's setup (dev) declares (stageCalls). What the setup held before the
// branch is no work of this change's, and a read of it that failed refuses
// nothing.
func (c handoverCopy) stageNamesRefusal(ctx context.Context, file, body, dev string, born bool, at topology.StageRef, names wiring.Names) error {
	if !c.asked.Changed(hq.PartRef{Repo: c.repo, Part: at.Hostname}) {
		return nil
	}
	setup, named := bundle.StageNamesInSetup(body, at.SetupName, names)
	if len(named) == 0 || c.before == nil {
		return nil
	}
	before, err := c.before(ctx, file)
	if err != nil {
		return nil //nolint:nilerr // the recipe pass says it once the change is merged
	}
	_, held := bundle.StageNamesInSetup(before, at.SetupName, names)
	named = slices.DeleteFunc(named, func(line string) bool { return slices.Contains(held, line) })
	if born {
		// The pool's setup gives the stage a value that points at a part, and no
		// other read of one (stageCalls), so only those have the way out below.
		run, build, _ := ops.SetupLists(body, setup)
		named = slices.DeleteFunc(named, func(line string) bool {
			at, _, _ := strings.Cut(line, " names ")
			name := at[strings.LastIndex(at, ".")+1:]
			return len(names.PointsAt(run[name])) == 0 && len(names.PointsAt(build[name])) == 0
		})
	}
	if len(named) == 0 {
		return nil
	}
	way := fmt.Sprintf("Give %s a variable holding the value the setup has now, under a name the setup does not use: zerops_env action=\"set\" serviceHostname=%q variables=[\"<NAME>=<that value>\"] sensitive=false. This Draft carries it: when it merges, every other Mate, Stage and Production gets it, with its own name for the part. In setup %s read it instead: ${<NAME>} in run.envVariables, ${RUNTIME_<NAME>} in build.envVariables. The dev pool's setup keeps its line.",
		at.Hostname, at.Hostname, setup)
	if born {
		way = fmt.Sprintf("Declare the value in run.envVariables of setup %s, the dev pool's, and take the line out of setup %s: zcp creates %s with the variable when this change merges, and gives its Preview, every other Mate, Stage and Production the same variable with their own address. The running app reads it from its environment; a build that needs it reads ${RUNTIME_<NAME>} in build.envVariables.",
			cmp.Or(dev, "<the part's dev pool>"), setup, at.Hostname)
	}
	return platform.NewPlatformError(platform.ErrInvalidZeropsYml,
		fmt.Sprintf("Not handed over: setup %s in %s on this branch calls a part by the name it has only in this Mate's project: %s. A Stage and a Production made from this application run every part under another name, so the call would fail there, and trying this Draft does not show it.",
			setup, file, strings.Join(named, "; ")),
		way+" Then commit, push and hand over again.")
}

// callerRefusal refuses a changed part whose dev pool's setup (dev), in body
// kept as file, calls another part of the application (names) that nothing its
// stage reads names: neither its setup nor given, the variables of the stage's
// service and of the project; one whose key the setup declares never reaches
// it, since the setup's value beats the service's. The Draft works, since zcp moves the pool's value
// to the branch's own copy, and the change's Preview, Stage and Production have
// no address of that part. An address the stage's service has and its build
// misses reaches no page either (buildReadError). What the pool's setup called
// before the branch is no work of this change's; a read that failed refuses
// nothing.
func (c handoverCopy) callerRefusal(ctx context.Context, file, body, dev string, at topology.StageRef, names wiring.Names, given func(ctx context.Context, before string) (stageGiven, error)) error {
	if !c.asked.Changed(hq.PartRef{Repo: c.repo, Part: at.Hostname}) || c.before == nil {
		return nil
	}
	calls := setupCalls(body, dev, names)
	delete(calls, at.Hostname)
	drop := func(called map[string]setupCall) {
		for part := range called {
			delete(calls, part)
		}
	}
	drop(setupCalls(body, at.SetupName, names))
	if len(calls) == 0 {
		return nil
	}
	before, err := c.before(ctx, file)
	if err != nil {
		return nil //nolint:nilerr // the Preview itself shows it
	}
	drop(setupCalls(before, dev, names))
	values, err := given(ctx, before)
	if err != nil {
		return nil //nolint:nilerr // the Preview itself shows it
	}
	run, _, err := ops.SetupLists(body, at.SetupName)
	if err != nil {
		return nil //nolint:nilerr // the check a deploy runs says it
	}
	missed := map[string]string{} // the variable of the stage's service its build misses, by part
	for _, name := range slices.Sorted(maps.Keys(values.own)) {
		if _, declared := run[name]; declared {
			continue
		}
		for _, part := range names.PointsAt(values.own[name]) {
			if _, called := calls[part]; called && c.buildMisses(ctx, body, at.SetupName, name) {
				missed[part] = name
				continue
			}
			delete(calls, part)
		}
	}
	for name, value := range values.shared {
		if _, declared := run[name]; declared {
			continue
		}
		for _, part := range names.PointsAt(value) {
			delete(calls, part)
		}
	}
	if len(calls) == 0 {
		return nil
	}
	for _, part := range slices.Sorted(maps.Keys(calls)) {
		if name := missed[part]; name != "" {
			return buildReadError(file, part, name, at)
		}
	}
	var said, set []string
	taken := ""
	for _, part := range slices.Sorted(maps.Keys(calls)) {
		call := calls[part]
		said = append(said, fmt.Sprintf("%s by %s", part, call.name))
		name := call.name
		if _, declared := run[name]; declared {
			name = "<NAME>"
			taken = fmt.Sprintf(" Setup %s declares %s itself, and its value beats the service's, so choose a <NAME> it does not declare and read that one.", at.SetupName, call.name)
		}
		if line := fmt.Sprintf("%q", name+"="+call.value); !slices.Contains(set, line) {
			set = append(set, line)
		}
	}
	way := fmt.Sprintf("Set it on the stage: zerops_env action=\"set\" serviceHostname=%q variables=[%s] sensitive=false.%s zcp writes each Preview, Stage and Production its own address there, which it cannot do in a hidden value.",
		at.Hostname, strings.Join(set, ", "), taken)
	switch {
	case values.comesWith == defaultTrackedRef:
		way = fmt.Sprintf("%s does not run yet: its code is on main, and it is created once a person merges the change of %q that adds its entry. Where none is open, zerops_workflow action=\"group-recipe\" proposes one. Hand this change over once %s runs, and the check then names the variable to set there.",
			at.Hostname, hq.RecipeRepo, at.Hostname)
	case values.comesWith != "":
		way = fmt.Sprintf("%s does not run yet: it comes with %s and is created without a call this change adds. Hand this change over once %s runs, and the check then names the variable to set there.",
			at.Hostname, values.comesWith, at.Hostname)
	case values.unborn:
		way = fmt.Sprintf("%s runs once this change merges, and zcp gives it, its Preview, Stage and Production each their own address of every part setup %s calls, by the variable declared there, unless setup %s declares one of that name in run.envVariables or its entry in %q holds one. So take %s out of there; or, where it holds something else, declare the address in setup %s under a name neither uses and read that one.",
			at.Hostname, dev, at.SetupName, hq.RecipeRepo, strings.Join(callNames(calls), ", "), dev)
	}
	return platform.NewPlatformError(platform.ErrInvalidZeropsYml,
		fmt.Sprintf("Not handed over: setup %s in %s calls %s, and nothing gives %s, which the Preview, Stage and Production run as, that address. The Draft works, and the Preview could not reach the part.",
			dev, file, strings.Join(said, ", "), at.Hostname),
		fmt.Sprintf("%s A running app reads the variable from its environment; a build that bakes it into the page reads it through build.envVariables of setup %s, as <NAME>: ${RUNTIME_<NAME>}. Then commit and push what you changed and hand over again.",
			way, at.SetupName))
}

// callNames are the variables of calls, each once, sorted.
func callNames(calls map[string]setupCall) []string {
	names := make([]string, 0, len(calls))
	for _, call := range calls {
		names = append(names, call.name)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// buildMisses says that the build of setup in body misses name, a variable of
// its service, and that no file of the copy, a script say, reads it by the name
// a build has it under; a read that failed says neither.
func (c handoverCopy) buildMisses(ctx context.Context, body, setup, name string) bool {
	if c.names == nil || !ops.BuildMissesVariable(body, setup, name) {
		return false
	}
	named, err := c.names(ctx, "RUNTIME_"+name)
	return err == nil && !named
}

// buildReadError says that the build of the stage at misses name, its address
// of part, and the lines that give it.
func buildReadError(file, part, name string, at topology.StageRef) error {
	return platform.NewPlatformError(platform.ErrInvalidZeropsYml,
		fmt.Sprintf("Not handed over: %s has the address of %s in %s, and the build of setup %s in %s does not get it. A build has a variable of its service only as RUNTIME_%s; $%s is empty there and ${%s} stays as text. The Draft works, and the page of the Preview could not reach the part.",
			at.Hostname, part, name, at.SetupName, file, name, name, name),
		fmt.Sprintf("In setup %s add to build.envVariables the line %s: ${RUNTIME_%s}. Its buildCommands and the scripts they run then read $%s, and one of them has to write it into the page. Then commit, push and hand over again.",
			at.SetupName, name, name, name))
}

// codeAddressRefusal refuses a branch whose code holds the public address of a
// part of the application in this Mate's project: the change's Preview, every
// Stage and Production run the part at another address, so a page there calls
// this project's copy or nothing. pools maps each dev pool to its stages, and
// body, then services, says a stage's port; an address of a part neither says one
// of refuses nothing. An address the file held where the branch left main is no
// work of this change's, and a read that failed refuses nothing.
func (c handoverCopy) codeAddressRefusal(ctx context.Context, body string, stages []topology.StageRef, names wiring.Names, pools map[string][]string, services []platform.ServiceStack) error {
	if c.addresses == nil || c.before == nil {
		return nil
	}
	label, _, _ := strings.Cut(names.SubdomainHost, ".")
	held, err := c.addresses(ctx, label)
	if err != nil {
		return nil //nolint:nilerr // the Preview itself shows it
	}
	names.Parts = slices.Concat(names.Parts, slices.Collect(maps.Keys(pools)))
	for _, file := range slices.Sorted(maps.Keys(held)) {
		for _, address := range held[file] {
			parts := names.PointsAt(address)
			if len(parts) == 0 {
				continue
			}
			before, err := c.before(ctx, file)
			if err != nil || strings.Contains(before, address) {
				continue
			}
			called := parts[0]
			if served := pools[called]; len(served) > 0 {
				called = served[0]
			}
			callers := slices.DeleteFunc(slices.Clone(stages), func(stage topology.StageRef) bool { return stage.Hostname == called })
			if len(callers) == 0 {
				callers = slices.Clone(stages) // the part's own code holds its own address
			}
			running := func(host string) bool {
				return slices.ContainsFunc(services, func(s platform.ServiceStack) bool { return s.Name == host })
			}
			if !running(called) && !slices.ContainsFunc(stages, func(stage topology.StageRef) bool { return stage.Hostname == called }) {
				continue
			}
			all := len(callers)
			callers = slices.DeleteFunc(callers, func(stage topology.StageRef) bool { return !running(stage.Hostname) })
			_, domain, _ := strings.Cut(address, ".")
			value := ops.PublicAddressValue(called, stagePort(called, body, stages, services), domain)
			return codeAddressError(file, address, called, value, callers, all > len(callers))
		}
	}
	return nil
}

// stagePort is the first HTTP port of the stage called: its setup's in body,
// else, for a part of another repository, its running service's; 80 where
// neither says one.
func stagePort(called, body string, stages []topology.StageRef, services []platform.ServiceStack) int {
	var runs platform.ServiceStack // zero while the stage does not run
	if i := slices.IndexFunc(services, func(s platform.ServiceStack) bool { return s.Name == called }); i >= 0 {
		runs = services[i]
	}
	for _, stage := range stages {
		if ports := ops.SetupHTTPPorts(body, stage.SetupName, runs.ServiceStackTypeInfo.ServiceStackTypeVersionName); stage.Hostname == called && len(ports) > 0 {
			return ports[0]
		}
	}
	for _, port := range runs.Ports {
		if ops.IsHTTPPort(port) {
			return port.Port
		}
	}
	return 80
}

// codeAddressError says a file's address of the part called and the way out: a
// variable every place gets with its own address of the part, value here.
// callers are the running stages that may call it, and born says that one the
// change adds may too, which gets the variable from its dev pool's setup
// (stageCalls).
func codeAddressError(file, address, called, value string, callers []topology.StageRef, born bool) error {
	caller := "<the stage of the part that calls>"
	if len(callers) == 1 && !born {
		caller = callers[0].Hostname
	}
	places := fmt.Sprintf("in two places: run.envVariables of the calling part's dev pool setup, and zerops_env action=\"set\" serviceHostname=%q variables=[%q].", caller, "API_URL="+value)
	switch {
	case born && len(callers) > 0:
		places = strings.TrimSuffix(places, ".") + ". A stage this change adds needs the first alone: it is created with it when the change merges."
	case len(callers) == 0:
		places = "in run.envVariables of the calling part's dev pool setup, which its stage is created with when this change merges."
	}
	return platform.NewPlatformError(platform.ErrInvalidZeropsYml,
		fmt.Sprintf("Not handed over: %s holds %s, an address only this Mate's project has. The change's Preview, every Stage and Production run %s at another address, so the app there would call this copy or nothing. The Draft does not show it.",
			file, address, called),
		fmt.Sprintf("Take the address out of the code, and never work it out from the page's own host. Give it as a variable, for example API_URL, with the value %s, %s zcp writes each Draft, Preview, Stage and Production its own address there. A server reads the variable from its environment. A page without a server gets it from a file written by a command, for example `echo \"window.API_URL='$API_URL'\" > config.js` in the page's folder: in buildCommands of the stage's setup, with build.envVariables API_URL: ${RUNTIME_API_URL}, and in front of the dev server's command in .zcp/dev-servers.json, joined with &&. Take that file out of git and add it to .gitignore. Then commit, push and hand over again.",
			value, places))
}

// setupCall is a variable of a setup whose value points at a part.
type setupCall struct{ name, value string }

// setupCalls is each part of names setup calls in body, by the first of its
// variables that does; none for a body that does not hold setup.
func setupCalls(body, setup string, names wiring.Names) map[string]setupCall {
	run, build, err := ops.SetupLists(body, setup)
	if err != nil {
		return nil
	}
	calls := map[string]setupCall{}
	for _, list := range []map[string]string{run, build} {
		for _, name := range slices.Sorted(maps.Keys(list)) {
			for _, part := range names.PointsAt(list[name]) {
				if _, ok := calls[part]; !ok {
					calls[part] = setupCall{name, list[name]}
				}
			}
		}
	}
	return calls
}

// serversOf are the declared dev servers of pool that listen.
func (c handoverCopy) serversOf(pool string) []devsup.Server {
	declaration, err := devsup.ParseDeclaration([]byte(c.declaration))
	if err != nil || strings.TrimSpace(pool) == "" {
		return nil
	}
	return slices.DeleteFunc(declaration.Servers, func(s devsup.Server) bool { return s.Service != pool || s.Port == 0 })
}
