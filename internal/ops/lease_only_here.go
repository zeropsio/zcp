package ops

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

// The lines that frame the only-here part of a checkout read
// (leaseOnlyHereCommand). The second carries the part's exit status.
const (
	leaseOnlyHereMarker = "@@zcp-lease only-here"
	leaseOnlyHereRead   = "@@zcp-lease only-here-read "
)

// ignoredNamesShown is how many of a copy's ignored files a text names.
const ignoredNamesShown = 3

// ignoredNotChecked stands in a list for a copy whose answer did not come.
const ignoredNotChecked = "files git ignores not checked"

// installedOrBuilt are the folders an install or a build writes again. An
// ignored file or folder that is neither here nor named by zerops.yaml
// (builtPaths) counts as somebody's data.
var installedOrBuilt = []string{
	"node_modules", "vendor", ".venv", "venv", "deps", "__pycache__",
	"dist", "build", "out", "bin", "obj", "target", "_build",
	".next", ".nuxt", ".output", ".svelte-kit", ".astro", ".vite", ".turbo", ".cache",
}

// typedByNext is the one file Next.js writes again beside an app's code.
const typedByNext = "next-env.d.ts"

// onlyHere is what a copy holds that its branch does not, and that the release
// guard does not read: a release deletes it for good. nil is a copy whose
// answer did not come, never one that holds nothing.
type onlyHere struct {
	stash bool
	// ignored are the files and folders git ignores that no install and no
	// build writes again.
	ignored []string
}

// none reports a copy that was read and holds nothing of its own.
func (o *onlyHere) none() bool {
	return o != nil && !o.stash && len(o.ignored) == 0
}

// text names what the copy holds: a few names and how many more. It is "" for
// a copy that holds nothing of its own or was not read.
func (o *onlyHere) text() string {
	if o == nil {
		return ""
	}
	var parts []string
	if o.stash {
		parts = append(parts, "a git stash")
	}
	if n := len(o.ignored); n > 0 {
		what := "1 file or folder git ignores: "
		if n > 1 {
			what = fmt.Sprintf("%d files or folders git ignores: ", n)
		}
		names := o.ignored
		if n > ignoredNamesShown {
			names = append(slices.Clone(names[:ignoredNamesShown]), fmt.Sprintf("%d more", n-ignoredNamesShown))
		}
		parts = append(parts, what+joinAnd(names))
	}
	return joinAnd(parts)
}

// beside is a copy's unsaved work as a list of copies says it, unsaved being
// the counts the release guard reads ("" for none), and what only the copy
// holds.
func (o *onlyHere) beside(unsaved string) string {
	parts := slices.DeleteFunc([]string{unsaved, o.text()}, func(p string) bool { return p == "" })
	if len(parts) == 0 {
		parts = append(parts, "nothing unsaved")
	}
	if o == nil {
		parts = append(parts, ignoredNotChecked)
	}
	return strings.Join(parts, ", ")
}

// releaseCost is what a release deletes for good beside the work the release
// guard reads, as a clause; "" when that is nothing.
func (o *onlyHere) releaseCost() string {
	switch {
	case o == nil:
		return "zcp could not check the copy for files git ignores and stashes, which a release deletes for good"
	case o.none():
		return ""
	}
	return "a release deletes for good what only this copy holds: " + o.text()
}

// leaseOnlyHereCommand reads what git ignores in the checkout, its stash and
// its zerops.yaml. The last line says whether every read ran.
func leaseOnlyHereCommand() string {
	g := leaseGitRead + shellQuote(LeaseWorkDir)
	return "echo " + shellQuote(leaseOnlyHereMarker) + "; " +
		g + " for-each-ref --format='%(refname)' refs/stash 2>/dev/null && " +
		g + " -c core.quotePath=false status --porcelain --untracked-files=all --ignored=matching 2>/dev/null && " +
		"( " + readZeropsYAMLCmd(LeaseWorkDir) + " ); c=$?; echo; echo \"" + leaseOnlyHereRead + "$c\""
}

// parseOnlyHere reads leaseOnlyHereCommand's answer. It is nil when the answer
// was cut or one of its reads failed.
func parseOnlyHere(part string) *onlyHere {
	at := strings.LastIndex(part, leaseOnlyHereRead)
	if at < 0 || strings.TrimSpace(part[at+len(leaseOnlyHereRead):]) != "0" {
		return nil
	}
	facts, config, _ := strings.Cut(part[:at], "@@zcp-file ")
	_, config, _ = strings.Cut(config, "\n")
	built := builtPaths(config)
	o := &onlyHere{}
	for line := range strings.SplitSeq(facts, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "refs/stash") {
			o.stash = true
		}
		if entry, ok := strings.CutPrefix(line, "!! "); ok && !madeAgain(entry, built) {
			o.ignored = append(o.ignored, entry)
		}
	}
	return o
}

// madeAgain reports whether an install or a build writes the ignored entry
// again.
func madeAgain(entry string, built []string) bool {
	p := strings.TrimSuffix(strings.Trim(entry, `"`), "/")
	return path.Base(p) == typedByNext || slices.Contains(built, p) ||
		slices.ContainsFunc(strings.Split(p, "/"), func(name string) bool { return slices.Contains(installedOrBuilt, name) })
}

// writtenTo finds the file a shell command writes its output to, as the
// config.js zcp's own advice has a build write.
var writtenTo = regexp.MustCompile(`>\s*["']?([\w./-]+)`)

// builtPaths are the paths any setup of zerops.yaml's body keeps as build
// cache, deploys as build output or writes in a build command, never the whole
// checkout. A body that does not parse names none.
func builtPaths(body string) []string {
	doc, err := ParseZeropsYmlContent([]byte(body), "")
	if err != nil {
		return nil
	}
	var paths []string
	for _, setup := range doc.Zerops {
		names := append(yamlStrings(setup.Build.Cache), setup.DeployFilesList()...)
		for _, command := range yamlStrings(setup.Build.BuildCommands) {
			for _, file := range writtenTo.FindAllStringSubmatch(command, -1) {
				names = append(names, file[1])
			}
		}
		for _, named := range names {
			named, _, _ = strings.Cut(named, "~")
			if named = path.Clean(strings.TrimRight(named, "/*")); named != "." && !path.IsAbs(named) {
				paths = append(paths, named)
			}
		}
	}
	return paths
}
