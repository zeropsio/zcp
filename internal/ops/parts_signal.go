package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/ops/git"
	"github.com/zeropsio/zcp/internal/topology"
)

// partsSignalScript prints, from a dev service's repo root, what the
// multi-part signal reads: the root config file's name and content (zerops.yaml,
// else zerops.yml), the dev-server declaration,
// the workspace markers present, and the packages with a start or dev script
// one or two folders down (outside node_modules) — one SSH round trip. Each
// file is followed by a newline so a file without one cannot swallow the
// next section's marker.
const partsSignalScript = `cd ` + defaultWorkingDir + ` 2>/dev/null || exit 0
echo @@file
for f in zerops.yaml zerops.yml; do if [ -f "$f" ]; then echo "$f"; break; fi; done
echo @@yaml
for f in zerops.yaml zerops.yml; do if [ -f "$f" ]; then cat "$f"; printf '\n'; break; fi; done
echo @@declaration
cat .zcp/dev-servers.json 2>/dev/null; printf '\n'
echo @@markers
for f in pnpm-workspace.yaml turbo.json nx.json lerna.json go.work; do [ -f "$f" ] && echo "$f"; done
grep -qs '"workspaces"' package.json && echo package.json
echo @@packages
for p in */package.json */*/package.json; do case "$p" in node_modules/*|*/node_modules/*) continue;; esac; grep -qsE '"(start|dev)"[[:space:]]*:' "$p" && echo "$p"; done
for p in */go.mod */*/go.mod; do [ -f "$p" ] && echo "$p"; done
true`

// PartsSignal is what a dev service's repo says about its deployable parts.
type PartsSignal struct {
	// ConfigFile is the name of the repo's root config file — "zerops.yaml",
	// else "zerops.yml" — or "" when it has none.
	ConfigFile string
	// YAMLParts names the root zerops.yaml's setups other than the dev
	// setup, other than a base only `extends` names and other than
	// YAMLEnvironments, in file order.
	YAMLParts []string
	// YAMLEnvironments names the setups that build and start the code of an
	// earlier part (setupCode): that part in another environment — an app's
	// stage and prod are one part.
	YAMLEnvironments []string
	// YAMLSetups names every setup of the root zerops.yaml, in file order.
	YAMLSetups []string
	// RunParts names the YAMLParts that run a process: their setup, or a
	// setup it extends, names a run.start or run.startCommands. A part
	// without one (a static output) runs no dev server.
	RunParts []string
	// DeclaredServers names the servers in .zcp/dev-servers.json, in file
	// order.
	DeclaredServers []string
	// Workspace is true when a workspace marker (pnpm-workspace.yaml,
	// turbo.json, nx.json, lerna.json, go.work, package.json workspaces) is
	// present; Packages counts the packages with a start/dev script or a
	// go.mod one or two folders down.
	Workspace bool
	Packages  int
	// DeclaresBase is true when a setup of the root zerops.yaml names a
	// build.base or a run.base.
	DeclaresBase bool
	// environmentPart maps an alternate setup to the part whose code it runs.
	environmentPart map[string]string
}

// MultiPart is the mechanical multi-part signal: the repo's zerops.yaml
// declares more than one part, its declaration lists more than one dev
// server, or workspace markers name several deployable packages.
func (s PartsSignal) MultiPart() bool {
	return len(s.YAMLParts) > 1 || len(s.DeclaredServers) > 1 || (s.Workspace && s.Packages > 1)
}

// PartsWithoutDevServer names, in stage order, the parts a pair's stages
// build that run a process and have no dev server declared on the dev service
// devHostname — nil for a pair with one stage. A part's dev server is declared
// under the part's name; the pair's first part may also be served by the one
// named after the dev hostname, which a start without a name declares
// (docs/spec-mate.md §2.8a.1). A server named after no part may serve any
// part, so while those are as many as the unnamed parts, none is named.
func (s PartsSignal) PartsWithoutDevServer(stages []topology.StageRef, devHostname string) []string {
	if len(stages) < 2 {
		return nil
	}
	declared := map[string]bool{}
	for _, name := range s.DeclaredServers {
		declared[name] = true
	}
	parts := map[string]bool{}
	for _, st := range stages {
		parts[st.SetupName] = true
	}
	var missing []string
	for i, st := range stages {
		if !slices.Contains(s.RunParts, st.SetupName) || declared[st.SetupName] || slices.Contains(missing, st.SetupName) {
			continue
		}
		if i == 0 && declared[devHostname] {
			continue
		}
		missing = append(missing, st.SetupName)
	}
	unattributed := 0
	for name := range declared {
		if !parts[name] && name != devHostname {
			unattributed++
		}
	}
	if len(missing) <= unattributed {
		return nil
	}
	return missing
}

// ReadPartsSignal reads hostname's repo for the multi-part signal; devSetup
// is the dev service's own setup ("" when unknown: then a setup named "dev"
// or after the hostname is taken as it).
func ReadPartsSignal(ctx context.Context, ssh SSHDeployer, hostname, devSetup string) (PartsSignal, error) {
	out, err := ssh.ExecSSH(ctx, hostname, partsSignalScript)
	if err != nil {
		return PartsSignal{}, fmt.Errorf("read parts of %s: %w", hostname, err)
	}
	return parsePartsSignal(string(out), hostname, devSetup), nil
}

// ReadDraftParts reads the pinned draft's setup and compares it with the
// change's last passed head or, before its first pass, the merge base with
// HQ's main. A missing base is fetched from HQ through the Git relay.
func ReadDraftParts(ctx context.Context, exec git.SSHExecutor, hostname, root, head, main, repoURL string, lastPassedHead *string, devSetups []string) (PartsSignal, bool, error) {
	base, fetchRef, separator := main, baseBranch, "..."
	if lastPassedHead != nil {
		base, fetchRef, separator = *lastPassedHead, *lastPassedHead, ".."
	}
	if !topology.IsCommitID(head) || !topology.IsCommitID(base) {
		return PartsSignal{}, false, fmt.Errorf("the draft head or setup diff base is not a commit ID")
	}
	script := `export GIT_NO_LAZY_FETCH=1 GIT_NO_REPLACE_OBJECTS=1
git cat-file -e ` + shellQuote(base+"^{commit}") + ` 2>/dev/null || ` + hqGit("fetch -q --no-tags "+shellQuote(repoURL)+" "+shellQuote(fetchRef)) + ` || exit $?
changed=$(git diff --no-renames --no-ext-diff --no-textconv --name-only ` + shellQuote(base+separator+head) + ` -- zerops.yaml) || exit $?
if [ -n "$changed" ]; then printf 'changed\n'; else printf 'unchanged\n'; fi
files=$(git ls-tree --name-only ` + shellQuote(head) + ` -- zerops.yaml zerops.yml) || exit $?
case "$files" in
  *zerops.yaml*) git cat-file blob ` + shellQuote(head+":zerops.yaml") + ` ;;
  *zerops.yml*)  git cat-file blob ` + shellQuote(head+":zerops.yml") + ` ;;
esac`
	out, _, err := (git.SSHRunner{Executor: exec, Hostname: hostname}).Run(ctx, root, script)
	if err != nil {
		return PartsSignal{}, false, fmt.Errorf("read the draft setup from Git: %w", err)
	}
	standing, config, ok := strings.Cut(out, "\n")
	if !ok || (standing != "changed" && standing != "unchanged") {
		return PartsSignal{}, false, fmt.Errorf("read the draft's setup diff: invalid Git response")
	}
	var parts PartsSignal
	readYAMLSetups([]byte(config), func(setup string) bool { return slices.Contains(devSetups, setup) }, &parts)
	return parts, standing == "changed", nil
}

// HasPartWithoutStage reports a declared part no stage's setup matches. The
// caller fills every unrecorded setup first, from the Mate tier as Accept does.
func (s PartsSignal) HasPartWithoutStage(stages []topology.StageRef) bool {
	covered := make(map[string]bool, len(stages))
	for _, stage := range stages {
		setup := stage.SetupName
		if part := s.environmentPart[setup]; part != "" {
			setup = part
		}
		covered[setup] = true
	}
	return slices.ContainsFunc(s.YAMLParts, func(part string) bool { return !covered[part] })
}

func parsePartsSignal(out, hostname, devSetup string) PartsSignal {
	sections := map[string][]string{}
	current := ""
	for line := range strings.SplitSeq(out, "\n") {
		if name, ok := strings.CutPrefix(line, "@@"); ok && !strings.Contains(name, " ") {
			current = name
			continue
		}
		sections[current] = append(sections[current], line)
	}
	var sig PartsSignal
	for _, l := range sections["file"] {
		if name := strings.TrimSpace(l); name != "" {
			sig.ConfigFile = name
		}
	}
	yamlDoc := []byte(strings.Join(sections["yaml"], "\n"))
	readYAMLSetups(yamlDoc, func(setup string) bool {
		if devSetup != "" {
			return setup == devSetup
		}
		return setup == devSetupName || setup == hostname
	}, &sig)
	var decl struct {
		Servers []struct {
			Name string `json:"name"`
		} `json:"servers"`
	}
	if json.Unmarshal([]byte(strings.Join(sections["declaration"], "\n")), &decl) == nil {
		for _, s := range decl.Servers {
			sig.DeclaredServers = append(sig.DeclaredServers, s.Name)
		}
	}
	for _, l := range sections["markers"] {
		if strings.TrimSpace(l) != "" {
			sig.Workspace = true
		}
	}
	for _, l := range sections["packages"] {
		if strings.TrimSpace(l) != "" {
			sig.Packages++
		}
	}
	return sig
}

// readYAMLSetups reads zerops.yaml once into sig, with extends resolved as
// the platform resolves it (decodeResolved): its parts (docs/spec-mate.md
// §2.8a.4) — setups other than the dev setup, other than a base only `extends`
// names and other than another environment of an earlier part —, those
// environments, every setup, the parts that run a process (a run.start or
// run.startCommands, their own or inherited) and whether a setup names a
// build.base or a run.base.
func readYAMLSetups(data []byte, isDev func(string) bool, sig *PartsSignal) {
	var doc ZeropsYmlDoc
	if yaml.Unmarshal(data, &doc) != nil {
		return
	}
	extended := map[string]bool{}
	for _, e := range doc.Zerops {
		for _, base := range extendsNames(e.Extends) {
			extended[base] = true
		}
	}
	if doc.extends() && decodeResolved(data, &doc) != nil {
		return
	}
	partCodes := map[string]string{}
	for _, e := range doc.Zerops {
		if e.Build.Base != nil || e.Run.Base != "" {
			sig.DeclaresBase = true
		}
		if e.Setup == "" {
			continue
		}
		sig.YAMLSetups = append(sig.YAMLSetups, e.Setup)
		if isDev(e.Setup) || extended[e.Setup] {
			continue
		}
		if code := setupCode(e); code != "" {
			if part := partCodes[code]; part != "" {
				sig.YAMLEnvironments = append(sig.YAMLEnvironments, e.Setup)
				if sig.environmentPart == nil {
					sig.environmentPart = make(map[string]string)
				}
				sig.environmentPart[e.Setup] = part
				continue
			}
			partCodes[code] = e.Setup
		}
		sig.YAMLParts = append(sig.YAMLParts, e.Setup)
		if strings.TrimSpace(e.Run.Start) != "" || e.Run.StartCommands != nil {
			sig.RunParts = append(sig.RunParts, e.Setup)
		}
	}
}

// setupCode is what a setup builds and starts — its build commands, deploy
// files, start and document root —, the code a part is: a setup with the code
// of an earlier part is that part in another environment, whatever its
// variables, ports or bases. "" for a setup that names none of them, which
// nothing shows to be another's environment.
func setupCode(e ZeropsYmlEntry) string {
	startCommands := ""
	if e.Run.StartCommands != nil {
		startCommands = fmt.Sprint(e.Run.StartCommands)
	}
	code := []string{
		strings.Join(yamlStrings(e.Build.BuildCommands), "\n"),
		strings.Join(e.DeployFilesList(), "\n"),
		strings.TrimSpace(e.Run.Start),
		startCommands,
		strings.TrimSpace(e.Run.DocumentRoot),
	}
	if strings.Join(code, "") == "" {
		return ""
	}
	return strings.Join(code, "\x00")
}
