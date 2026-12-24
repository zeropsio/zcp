package ops

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/devsup"
)

// A pool's image holds the dependencies of the commit it was built from, or
// none, and a copy's dev servers start on the checked-out commit's. Where the
// repository declares no prepare, an acquire installs what the lock file
// nearest each server names, before the servers start. The package manager
// compares the lock file with what is installed, so the same one costs about
// a second and zcp keeps no record of its own (docs/spec-workflows.md §8
// DP-14).

// lockInstall is a package manager's install from its lock file. It changes
// no tracked file, and takes the development dependencies whatever NODE_ENV
// the container has.
type lockInstall struct {
	manager string
	command string
	into    string
}

const (
	nodeModules     = "node_modules"
	composerVendor  = "vendor"
	yarnModernFile  = ".yarnrc.yml"
	yarnModernSetup = "yarn install --immutable"
)

// lockInstalls is the install of each lock file zcp knows one for.
func lockInstalls() map[string]lockInstall {
	npm := lockInstall{"npm", "npm install --no-save --include=dev --prefer-offline --no-audit --no-fund", nodeModules}
	bun := lockInstall{"bun", "bun install --frozen-lockfile", nodeModules}
	return map[string]lockInstall{
		"package-lock.json":   npm,
		"npm-shrinkwrap.json": npm,
		"pnpm-lock.yaml":      {"pnpm", "CI=true pnpm install --frozen-lockfile --prod=false --prefer-offline", nodeModules},
		"yarn.lock":           {"yarn", "yarn install --frozen-lockfile --production=false --prefer-offline", nodeModules},
		"bun.lock":            bun,
		"bun.lockb":           bun,
		"composer.lock":       {"composer", "composer install --no-interaction --no-progress", composerVendor},
	}
}

// checkoutDependencies is what a checkout's install is chosen from: the lock
// files by their folder, the folders of dependencies tracked in git, and the
// package managers the container has.
type checkoutDependencies struct {
	locks    map[string][]string
	tracked  map[string]bool
	managers map[string]bool
}

// leaseDependenciesRead lists workDir's lock files, its tracked dependency
// folders and the container's package managers, a line each ("lock",
// "tracked", "has"), closed by the dependencies section.
func leaseDependenciesRead(workDir string) string {
	locks := lockInstalls()
	managers := map[string]bool{}
	files := make([]string, 0, len(locks)+1)
	files = append(files, shellQuote("*"+yarnModernFile))
	for _, name := range slices.Sorted(maps.Keys(locks)) {
		files = append(files, shellQuote("*"+name))
		managers[locks[name].manager] = true
	}
	git := leaseGitRead + shellQuote(workDir) + " -c core.quotePath=false "
	return "for m in " + strings.Join(slices.Sorted(maps.Keys(managers)), " ") + `; do if command -v "$m" >/dev/null 2>&1; then echo "has $m"; fi; done; ` +
		git + "ls-files -- " + strings.Join(files, " ") + " | sed 's/^/lock /'; " +
		git + "ls-tree -rd --name-only HEAD | grep -E '(^|/)(" + nodeModules + "|" + composerVendor + ")$' | sed 's/^/tracked /'; " +
		"echo '@@zcp-devsup dependencies 0'"
}

func parseCheckoutDependencies(body string) checkoutDependencies {
	c := checkoutDependencies{locks: map[string][]string{}, tracked: map[string]bool{}, managers: map[string]bool{}}
	for line := range strings.SplitSeq(body, "\n") {
		kind, name, _ := strings.Cut(line, " ")
		switch kind {
		case "has":
			c.managers[name] = true
		case "lock":
			c.locks[path.Dir(name)] = append(c.locks[path.Dir(name)], path.Base(name))
		case "tracked":
			c.tracked[name] = true
		}
	}
	return c
}

// install is the command that installs what the servers pool runs need, or
// what the repository's root needs where nothing is declared. It is empty
// when there is nothing to install from; note names a folder whose lock files
// leave the package manager open.
func (c checkoutDependencies) install(decl *devsup.Declaration, pool string) (command, note string) {
	servers := []devsup.Server{{Cwd: "."}}
	if decl != nil {
		servers = decl.ForService(pool)
	}
	seen := map[string]bool{}
	var steps, notes []string
	for _, server := range servers {
		dir, ok := c.lockFolder(path.Clean(server.Cwd))
		if !ok || seen[dir] {
			continue
		}
		seen[dir] = true
		step, open := c.folderInstall(dir)
		if open != "" {
			notes = append(notes, open)
		}
		if step != "" {
			steps = append(steps, step)
		}
	}
	if len(steps) > 1 {
		for i, step := range steps {
			steps[i] = "(" + step + ")"
		}
	}
	return strings.Join(steps, " && "), joinNotes(notes...)
}

// lockFolder is the nearest folder from dir up to the repository's root that
// holds a lock file.
func (c checkoutDependencies) lockFolder(dir string) (string, bool) {
	locks := lockInstalls()
	for {
		if slices.ContainsFunc(c.locks[dir], func(name string) bool { return locks[name].manager != "" }) {
			return dir, true
		}
		if dir == "." || dir == "/" {
			return "", false
		}
		dir = path.Dir(dir)
	}
}

// folderInstall is the install of dir's lock files whose package manager the
// container has and whose dependencies git does not track.
func (c checkoutDependencies) folderInstall(dir string) (command, note string) {
	locks := lockInstalls()
	var commands, js []string
	for _, name := range c.locks[dir] {
		in := locks[name]
		if !c.managers[in.manager] || c.tracked[path.Join(dir, in.into)] {
			continue
		}
		if in.manager == "yarn" && slices.Contains(c.locks[dir], yarnModernFile) {
			in.command = yarnModernSetup
		}
		if slices.Contains(commands, in.command) {
			continue
		}
		commands = append(commands, in.command)
		if in.into == nodeModules {
			js = append(js, name)
		}
	}
	if len(js) > 1 {
		return "", fmt.Sprintf("%s lie together in %s, so zcp installed neither's dependencies: remove the one nobody uses, or declare the install as `prepare` in %s",
			strings.Join(js, " and "), path.Join(LeaseWorkDir, dir), devsup.DeclarationPath)
	}
	command = strings.Join(commands, " && ")
	if command != "" && dir != "." {
		command = "cd " + shellQuote(dir) + " && " + command
	}
	return command, ""
}

// leaseInstallCommand runs an install zcp chose as leasePrepareCommand does,
// then adds the dependency folders git does not ignore to the copy's own
// exclude file: what zcp wrote is no unsaved work.
func leaseInstallCommand(workDir, install string) string {
	return leasePrepareCommand(workDir, install) + "; zcp_exit=$?; " +
		"git -c core.quotePath=false ls-files --others --directory --exclude-standard | grep -E '(^|/)(" + nodeModules + "|" + composerVendor + ")/$' | sed 's|^|/|' | { " +
		`mkdir -p "$(git rev-parse --git-path info)" && cat >>"$(git rev-parse --git-path info/exclude)"; }; exit $zcp_exit`
}
