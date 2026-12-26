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
// nearest each server names, before the servers start; an app a start's
// checkout brings in (LeaseDeps.NewApp), or one whose manifest its branch
// changed, may have none yet and is installed from its manifest, which
// writes it. The package manager
// compares the lock file with what is installed, so the same one costs about
// a second; whether the install ended well is the copy's own fact
// (lease_installed.go, docs/spec-workflows.md §8 DP-14).

// lockInstall is a package manager's install from its lock file. It changes
// no tracked file, and takes the development dependencies whatever NODE_ENV
// the container has.
type lockInstall struct {
	manager string
	command string
	into    string
}

const (
	nodeModules    = "node_modules"
	composerVendor = "vendor"
	yarnLock       = "yarn.lock"

	packageManifest = "package.json"
	goManifest      = "go.mod"
	goSum           = "go.sum"
	// yarnModernInstall is the install of a lock file yarn 2 or later wrote:
	// it refuses the flags of yarn 1.
	yarnModernInstall = "yarn install --immutable"
	// unignoredMarker opens each line that names a dependency folder an
	// install wrote and git does not ignore.
	unignoredMarker = "@@zcp-unignored "
)

// lockInstalls is the install of each lock file zcp knows one for.
func lockInstalls() map[string]lockInstall {
	npm := lockInstall{"npm", "npm install --no-save --include=dev --prefer-offline --no-audit --no-fund", nodeModules}
	bun := lockInstall{"bun", "bun install --frozen-lockfile", nodeModules}
	return map[string]lockInstall{
		"package-lock.json":   npm,
		"npm-shrinkwrap.json": npm,
		"pnpm-lock.yaml":      {"pnpm", "CI=true pnpm install --frozen-lockfile --prod=false --prefer-offline", nodeModules},
		yarnLock:              {"yarn", "yarn install --frozen-lockfile --production=false --prefer-offline", nodeModules},
		"bun.lock":            bun,
		"bun.lockb":           bun,
		"composer.lock":       {"composer", "composer install --no-interaction --no-progress", composerVendor},
	}
}

// manifestInstalls is the install of a manifest no lock file goes with, which
// writes that lock file for the agent to commit.
func manifestInstalls() map[string]lockInstall {
	return map[string]lockInstall{
		packageManifest: {"npm", "npm install --include=dev --no-audit --no-fund", nodeModules},
		goManifest:      {"go", "go mod tidy", goSum},
	}
}

// writtenLocks is the lock files manifestInstalls write. Every copy of a
// branch writes its own until one of them is committed.
func writtenLocks() []string { return []string{goSum, "package-lock.json"} }

// checkoutDependencies is what a checkout's install is chosen from: the lock
// files by their folder, the manifests that still wait for theirs, those of them yarn 2 or later wrote, the folders of
// dependencies tracked in git, the manifests the branch changed since main, and
// the package managers the container has.
type checkoutDependencies struct {
	locks      map[string][]string
	manifests  map[string][]string
	changed    map[string]bool
	modernYarn map[string]bool
	tracked    map[string]bool
	managers   map[string]bool
}

// leaseDependenciesRead lists workDir's lock files, its manifests that can be
// installed without one (a package.json with dependencies that names no other
// package manager, a go.mod without its go.sum), its tracked dependency
// folders and the container's package managers, a line each ("lock",
// "modern", "manifest", "changed", "tracked", "has"), closed by the dependencies section.
func leaseDependenciesRead(workDir string) string {
	locks := lockInstalls()
	managers := map[string]bool{}
	files := make([]string, 0, len(locks))
	for _, name := range slices.Sorted(maps.Keys(locks)) {
		files = append(files, shellQuote("*"+name))
		managers[locks[name].manager] = true
	}
	for _, in := range manifestInstalls() {
		managers[in.manager] = true
	}
	git := leaseGitRead + shellQuote(workDir) + " -c core.quotePath=false "
	return "for m in " + strings.Join(slices.Sorted(maps.Keys(managers)), " ") + `; do if command -v "$m" >/dev/null 2>&1; then echo "has $m"; fi; done; ` +
		git + "ls-files -- " + strings.Join(files, " ") + " | sed 's/^/lock /'; " +
		git + "grep -l '^__metadata:' -- " + shellQuote("*"+yarnLock) + " | sed 's/^/modern /'; " +
		git + "grep -lE '\"(d|devD)ependencies\"' -- " + shellQuote("*"+packageManifest) + " | while IFS= read -r f; do " +
		git + "grep -q '\"packageManager\"' -- \"$f\" || echo \"manifest $f\"; done; " +
		git + "ls-files -- " + shellQuote("*"+goManifest) + " | while IFS= read -r f; do " +
		"[ -e " + shellQuote(workDir) + "/\"${f%" + goManifest + "}" + goSum + "\" ] || echo \"manifest $f\"; done; " +
		git + "diff --name-only origin/" + leaseDefaultBranch + "...HEAD -- " + shellQuote("*"+packageManifest) + " " + shellQuote("*"+goManifest) + " 2>/dev/null | sed 's/^/changed /'; " +
		git + "ls-tree -rd --name-only HEAD | grep -E '(^|/)(" + nodeModules + "|" + composerVendor + ")$' | sed 's/^/tracked /'; " +
		"echo '@@zcp-devsup dependencies 0'"
}

func parseCheckoutDependencies(body string) checkoutDependencies {
	c := checkoutDependencies{locks: map[string][]string{}, manifests: map[string][]string{}, changed: map[string]bool{}, modernYarn: map[string]bool{}, tracked: map[string]bool{}, managers: map[string]bool{}}
	for line := range strings.SplitSeq(body, "\n") {
		kind, name, _ := strings.Cut(line, " ")
		switch kind {
		case "has":
			c.managers[name] = true
		case "lock":
			c.locks[path.Dir(name)] = append(c.locks[path.Dir(name)], path.Base(name))
		case "manifest":
			c.manifests[path.Dir(name)] = append(c.manifests[path.Dir(name)], path.Base(name))
		case "changed":
			c.changed[name] = true
		case "modern":
			c.modernYarn[name] = true
		case "tracked":
			c.tracked[name] = true
		}
	}
	return c
}

// ofBranch leaves the manifests this branch changed since main: the pool's
// image is built from main and cannot hold what they add.
func (c checkoutDependencies) ofBranch() map[string][]string {
	kept := map[string][]string{}
	for dir, names := range c.manifests {
		for _, name := range names {
			if c.changed[path.Join(dir, name)] {
				kept[dir] = append(kept[dir], name)
			}
		}
	}
	return kept
}

// installs are the commands that install what the servers pool runs need, or
// what the repository's root needs where nothing is declared: one for each
// folder and kind of dependencies, none when there is nothing to install
// from. note names a folder whose lock files leave the manager open.
func (c checkoutDependencies) installs(decl *devsup.Declaration, pool string) (commands []string, note string) {
	servers := []devsup.Server{{Cwd: "."}}
	if decl != nil {
		servers = decl.ForService(pool)
	}
	// A new app's declaration may still name no server, as its seed does.
	if len(servers) == 0 && len(c.manifests) != 0 {
		servers = []devsup.Server{{Cwd: "."}}
	}
	seen := map[string]bool{}
	var notes []string
	for _, server := range servers {
		for _, into := range []string{composerVendor, nodeModules, goSum} {
			dir, locks := c.nearestInstall(path.Clean(server.Cwd), into)
			folder := path.Join(dir, into)
			if len(locks) == 0 || seen[folder] || c.tracked[folder] {
				continue
			}
			seen[folder] = true
			if len(locks) > 1 {
				notes = append(notes, fmt.Sprintf("%s lie together in %s, so zcp installed neither's dependencies: remove the one nobody uses, or declare the install as `prepare` in %s",
					strings.Join(locks, " and "), path.Join(LeaseWorkDir, dir), devsup.DeclarationPath))
				continue
			}
			commands = append(commands, c.installIn(dir, locks[0]))
		}
	}
	return commands, joinNotes(notes...)
}

// nearestInstall is the folder dir's dependencies kept in into are installed
// in, and the lock files there; the manifest where no folder up to the root
// has a lock file.
func (c checkoutDependencies) nearestInstall(dir, into string) (string, []string) {
	from, locks, found := c.nearest(dir, into, c.locks, lockInstalls())
	if !found {
		from, locks, _ = c.nearest(dir, into, c.manifests, manifestInstalls())
	}
	return from, locks
}

// nearest are those of files known installs into into, one for each package
// manager the container has, in the nearest folder from dir up to the
// repository's root that holds any: a folder whose manager the container
// lacks does not hand its servers to the folder above.
func (c checkoutDependencies) nearest(dir, into string, files map[string][]string, known map[string]lockInstall) (string, []string, bool) {
	for {
		var locks []string
		found, managers := false, map[string]bool{}
		for _, name := range files[dir] {
			in := known[name]
			if in.into != into {
				continue
			}
			found = true
			if !c.managers[in.manager] || managers[in.manager] {
				continue
			}
			managers[in.manager] = true
			locks = append(locks, name)
		}
		if found || dir == "." || dir == "/" {
			return dir, locks, found
		}
		dir = path.Dir(dir)
	}
}

// installIn is the command that installs dir's lock file, or its manifest,
// from the repository's root.
func (c checkoutDependencies) installIn(dir, lock string) string {
	command := lockInstalls()[lock].command
	if in, ok := manifestInstalls()[lock]; ok {
		command = in.command
	}
	if c.modernYarn[path.Join(dir, lock)] {
		command = yarnModernInstall
	}
	if dir == "." {
		return command
	}
	return "cd " + shellQuote(dir) + " && " + command
}

// joinInstalls is commands as one an agent can run again, each whatever the
// other's exit, as the acquire runs them.
func joinInstalls(commands []string) string {
	if len(commands) == 1 {
		return commands[0]
	}
	return "(" + strings.Join(commands, "); (") + ")"
}

// leaseInstallCommand runs the installs zcp chose as leasePrepareCommand
// does. Several do not depend on each other: each runs, only a failed one's
// output is printed, and its exit is the answer. The dependency folders no
// .gitignore names then go to the copy's own exclude file, since what zcp
// wrote is no unsaved work, and are named to zcp (cutUnignored).
func leaseInstallCommand(workDir string, commands []string) string {
	script := commands[0]
	if len(commands) > 1 {
		script = "zcp_failed=0; "
		for _, command := range commands {
			script += "zcp_out=$( (" + command + ") 2>&1) || { zcp_failed=$?; printf '%s\\n' \"$zcp_out\"; }; "
		}
		script += "exit $zcp_failed"
	}
	return leasePrepareCommand(workDir, script) + "; zcp_exit=$?; " +
		"git -c core.quotePath=false ls-files --others --directory --exclude-per-directory=.gitignore | grep -E '(^|/)(" + nodeModules + "|" + composerVendor + ")/$' | while IFS= read -r zcp_dir; do " +
		`x="$(git rev-parse --git-path info/exclude)"; grep -qxF -- "/$zcp_dir" "$x" 2>/dev/null || { mkdir -p "${x%/*}" && printf '/%s\n' "$zcp_dir" >>"$x"; }; ` +
		"printf '\\n" + unignoredMarker + "%s\\n' \"$zcp_dir\"; done; exit $zcp_exit"
}

// cutUnignored takes the folders leaseInstallCommand names out of its output.
func cutUnignored(out string) (rest string, folders []string) {
	var kept []string
	for line := range strings.SplitSeq(out, "\n") {
		if folder, ok := strings.CutPrefix(line, unignoredMarker); ok {
			folders = append(folders, strings.TrimSuffix(folder, "/"))
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n"), folders
}

// unignoredNote is what an acquire says of the dependency folders git does
// not ignore: each checkout clears them, so no image's install lasts.
func unignoredNote(folders []string) string {
	if len(folders) == 0 {
		return ""
	}
	return fmt.Sprintf("git does not ignore %s, so every new copy installs from nothing: add it to the repository's .gitignore (this copy hides it in its own .git/info/exclude)",
		strings.Join(folders, ", "))
}
