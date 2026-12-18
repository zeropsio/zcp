package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/links"
)

const linksUsage = `usage: zcp links <verb> [--repo <checkout>]
  show [<service>] [--json]     the pages of every service, or of one
  check                         the file's problems; exit 1 when it has any
  set page <service> <key> [--path /…] [--label …] [--purpose app|admin|tool|api] [--port N [--server <dev server>]] [--stated "<instruction>"]
  set usual <service> <key> | set usual <service> --nowhere   [--stated "<instruction>"]
  set name <service> <name> [--stated "<instruction>"]
  drop page <service> <key> | drop usual <service> | drop name <service>
  merge                         resolve Git's conflict in the file
Writes only <checkout>/` + links.Path + `; the checkout is --repo or the Git checkout around the current folder.
One write runs at a time in a checkout; another waits up to 5 s.`

const (
	linksVerbSet   = "set"
	linksKindPage  = "page"
	linksKindUsual = "usual"
)

// linksFlagJSON asks show for its JSON answer.
const linksFlagJSON = "json"

// linksFlagNowhere sets the usual choice to open nowhere.
const linksFlagNowhere = "nowhere"

// linksValueFlags are the flags that take a value; --json and --nowhere take none.
var linksValueFlags = map[string]bool{"repo": true, "path": true, "label": true, "purpose": true, "port": true, "server": true, "stated": true}

func runLinksCmd(args []string, stdout, stderr io.Writer, cwd string, now time.Time) int {
	pos, flags, err := splitLinksArgs(args)
	if err != nil || len(pos) == 0 {
		if err != nil {
			fmt.Fprintln(stderr, "links:", err)
		}
		fmt.Fprintln(stderr, linksUsage)
		return 2
	}
	root, err := linksRoot(flags["repo"], cwd)
	if err != nil {
		fmt.Fprintln(stderr, "links:", err)
		return 1
	}
	file := filepath.Join(root, links.Path)
	data, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(stderr, "links: %s not read: %v\n", file, err)
		return 1
	}
	switch pos[0] {
	case "show":
		return linksShow(links.Parse(data), pos[1:], flags, stdout, stderr)
	case "check":
		f := links.Parse(data)
		for _, p := range f.Problems {
			fmt.Fprintln(stdout, p)
		}
		if len(f.Problems) > 0 {
			return 1
		}
		fmt.Fprintf(stdout, "%s: no problem; services described: %d\n", links.Path, len(links.Services(f)))
		return 0
	case linksVerbSet, "drop", "merge":
		unlock, err := lockLinks(root, linksLockWait)
		if err != nil {
			fmt.Fprintln(stderr, "links:", err)
			return 1
		}
		defer unlock()
		// Read again under the lock: the bytes read before it may predate another writer.
		if data, err = os.ReadFile(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(stderr, "links: %s not read: %v\n", file, err)
			return 1
		}
		if pos[0] == "merge" {
			return linksMerge(file, data, stdout, stderr)
		}
		f := links.Parse(data)
		if f.Unreadable() {
			fmt.Fprintf(stderr, "links: %s has lines zcp cannot read; fix them first (zcp links check, or zcp links merge for a Git conflict)\n", links.Path)
			return 1
		}
		next, err := linksEdit(f.Lines, pos, flags, now)
		if err != nil {
			fmt.Fprintln(stderr, "links:", err)
			return 2
		}
		return linksWrite(file, data, f.Lines, next, stdout, stderr)
	}
	fmt.Fprintln(stderr, linksUsage)
	return 2
}

func splitLinksArgs(args []string) ([]string, map[string]string, error) {
	var pos []string
	flags := map[string]string{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "--") {
			pos = append(pos, a)
			continue
		}
		name, value, inline := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		if (name == linksFlagJSON || name == linksFlagNowhere) && !inline {
			flags[name] = "true"
			continue
		}
		if !linksValueFlags[name] {
			return nil, nil, fmt.Errorf("unknown flag --%s", name)
		}
		if !inline {
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("--%s needs a value", name)
			}
			i++
			value = args[i]
		}
		if _, seen := flags[name]; seen {
			return nil, nil, fmt.Errorf("--%s given twice", name)
		}
		flags[name] = value
	}
	return pos, flags, nil
}

// linksRoot is the checkout the file belongs to: --repo, else the nearest folder up from cwd
// holding .git.
func linksRoot(repo, cwd string) (string, error) {
	if repo != "" {
		return filepath.Abs(repo)
	}
	for dir := cwd; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir, nil
		}
		if filepath.Dir(dir) == dir {
			return "", errors.New("no Git checkout around " + cwd + "; run it in the checkout or give --repo")
		}
	}
}

func linksShow(f links.File, args []string, flags map[string]string, stdout, stderr io.Writer) int {
	services := args
	if len(services) == 0 {
		services = links.Services(f)
	}
	answers := map[string]links.ServicePages{}
	for _, s := range services {
		answers[s] = links.Project(f, s)
	}
	if flags[linksFlagJSON] != "" {
		data, err := json.Marshal(answers)
		if err != nil {
			fmt.Fprintln(stderr, "links:", err)
			return 1
		}
		fmt.Fprintln(stdout, string(data))
		return 0
	}
	if len(services) == 0 {
		fmt.Fprintln(stdout, "no service is described in "+links.Path)
	}
	for _, s := range services {
		fmt.Fprintln(stdout, answers[s].Summary(s))
	}
	for _, p := range f.Problems {
		fmt.Fprintln(stdout, "problem:", p)
	}
	return 0
}

func linksEdit(lines []links.Line, pos []string, flags map[string]string, now time.Time) ([]links.Line, error) {
	verb := pos[0]
	if len(pos) < 3 {
		return nil, errors.New("name the kind (page, usual or name) and the service")
	}
	kind, service := pos[1], pos[2]
	var stated *links.Stated
	if say, ok := flags["stated"]; ok {
		stated = &links.Stated{On: now.UTC().Format(time.DateOnly), Say: say}
	}
	var slot links.Slot
	switch kind {
	case linksKindPage:
		if len(pos) != 4 {
			return nil, errors.New(verb + " page takes <service> <key>")
		}
		slot = links.Slot{Service: service, Kind: links.KindPage, Key: pos[3]}
	case linksKindUsual:
		slot = links.Slot{Service: service, Kind: links.KindUsual}
	case "name":
		slot = links.Slot{Service: service, Kind: links.KindName}
	default:
		return nil, fmt.Errorf("unknown kind %q: page, usual or name", kind)
	}
	if verb == "drop" {
		if len(pos) != 3 && kind != linksKindPage {
			return nil, errors.New("drop " + kind + " takes <service>")
		}
		if kind == linksKindPage {
			for _, l := range lines {
				if l.Kind == links.KindUsual && l.Service == service && l.Usual == slot.Key {
					return nil, fmt.Errorf("%s opens on page %s: set or drop its usual choice first", service, slot.Key)
				}
			}
		}
		return links.Drop(lines, slot), nil
	}
	line := links.Line{Service: service, Kind: slot.Kind, Key: slot.Key, Stated: stated}
	switch kind {
	case linksKindPage:
		line = linksPage(lines, slot, stated)
		if err := applyPageFlags(&line, flags); err != nil {
			return nil, err
		}
	case linksKindUsual:
		nowhere := flags[linksFlagNowhere] != ""
		if valid := len(pos) == 4 && !nowhere || len(pos) == 3 && nowhere; !valid {
			return nil, errors.New("set usual takes <service> <key>, or <service> --nowhere")
		}
		if !nowhere {
			line.Usual = pos[3]
			if !linksHas(lines, links.Slot{Service: service, Kind: links.KindPage, Key: pos[3]}) {
				return nil, fmt.Errorf("%s has no page %s: set the page first", service, pos[3])
			}
		}
	case "name":
		if len(pos) != 4 {
			return nil, errors.New("set name takes <service> <name>")
		}
		line.Name = pos[3]
	}
	for name := range flags {
		if kind == linksKindPage && (name == linksFlagNowhere || name == linksFlagJSON) {
			return nil, fmt.Errorf("--%s is not for set page", name)
		}
	}
	if kind != linksKindPage {
		for name := range flags {
			if name != "stated" && name != "repo" && (name != linksFlagNowhere || kind != linksKindUsual) {
				return nil, fmt.Errorf("--%s is for set page", name)
			}
		}
	}
	if err := links.Validate(line); err != nil {
		return nil, err
	}
	return links.Set(lines, line), nil
}

// linksPage starts a set page from the page as the file holds it, so flags not given keep their
// values; a new page opens / as an app. A statement belongs to the values a person confirmed, so
// a set without --stated removes the one the page carried (and its change prints STATED).
func linksPage(lines []links.Line, slot links.Slot, stated *links.Stated) links.Line {
	line := links.Line{Service: slot.Service, Kind: links.KindPage, Key: slot.Key, Purpose: "app", Path: "/"}
	for _, l := range lines {
		if l.Slot() == slot {
			line = l
			break
		}
	}
	line.Stated = stated
	return line
}

func applyPageFlags(line *links.Line, flags map[string]string) error {
	for name, value := range flags {
		switch name {
		case "path":
			line.Path = value
		case "label":
			line.Label = value
		case "purpose":
			line.Purpose = value
		case "server":
			line.Server = value
		case "port":
			port, err := strconv.Atoi(value)
			if err != nil {
				return fmt.Errorf("--port %q is not a number", value)
			}
			line.Port = port
		}
	}
	return nil
}

func linksHas(lines []links.Line, slot links.Slot) bool {
	for _, l := range lines {
		if l.Slot() == slot {
			return true
		}
	}
	return false
}

// linksWrite writes the file in its canonical form, by rename, and prints what changed; a
// change touching a person's stated choice is marked STATED.
func linksWrite(file string, data []byte, was, now []links.Line, stdout, stderr io.Writer) int {
	changes := links.Diff(was, now)
	if len(changes) == 0 && bytes.Equal(links.Canonical(now), data) {
		fmt.Fprintln(stdout, "no change")
		return 0
	}
	if err := writeLinksFile(file, links.Canonical(now)); err != nil {
		fmt.Fprintln(stderr, "links:", err)
		return 1
	}
	stated := false
	for _, c := range changes {
		fmt.Fprintln(stdout, c)
		stated = stated || c.Stated() != nil
	}
	if stated {
		fmt.Fprintln(stdout, "A person's stated choice changed: say so in your reply if they asked for it; otherwise put it back and ask.")
	}
	return 0
}

func writeLinksFile(file string, data []byte) error {
	// An emptied file stays, read as undescribed: a removal would meet another side's edit as a
	// modify/delete conflict, which carries no lines to merge.
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(file), err)
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil { //nolint:gosec // a repository file, read by everyone with the checkout
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, file); err != nil {
		return fmt.Errorf("replace %s: %w", file, err)
	}
	return nil
}

func linksMerge(file string, data []byte, stdout, stderr io.Writer) int {
	base, ours, theirs, found, err := links.SplitConflict(data)
	if errors.Is(err, links.ErrNoBase) {
		fmt.Fprintf(stderr, "links: %v; write it with its base, then merge again: git checkout --conflict=diff3 -- %s (zcp git <host> … for a dev service)\n", err, links.Path)
		return 1
	}
	if err != nil {
		fmt.Fprintln(stderr, "links:", err)
		return 1
	}
	if !found {
		// Git can merge cleanly yet leave a usual choice whose page the other side removed.
		f := links.Parse(data)
		if len(f.Problems) > 0 {
			for _, p := range f.Problems {
				fmt.Fprintln(stdout, p)
			}
			fmt.Fprintln(stdout, "no Git conflict in "+links.Path+", but the merged file has the problems above: ask the person, then fix them with zcp links set or drop")
			return 1
		}
		fmt.Fprintln(stdout, "no Git conflict in "+links.Path)
		return 0
	}
	sides := [3]links.File{links.Parse(base), links.Parse(ours), links.Parse(theirs)}
	for i, f := range sides {
		if f.Unreadable() {
			fmt.Fprintf(stderr, "links: the %s side has lines zcp cannot read: %v\n", [3]string{"base", "ours", "theirs"}[i], f.Problems)
			return 1
		}
	}
	merged, questions := links.Merge3(sides[0].Lines, sides[1].Lines, sides[2].Lines)
	if err := writeLinksFile(file, links.Canonical(merged)); err != nil {
		fmt.Fprintln(stderr, "links:", err)
		return 1
	}
	fmt.Fprintln(stdout, "merged "+links.Path+"; against ours:")
	for _, c := range links.Diff(sides[1].Lines, merged) {
		fmt.Fprintln(stdout, "  "+c.String())
	}
	problems := links.Check(merged)
	for _, q := range questions {
		fmt.Fprintln(stdout, "ask: "+q.String())
	}
	for _, p := range problems {
		fmt.Fprintln(stdout, "ask: "+p.Text+"; ask the person, then fix it with zcp links set or drop")
	}
	fmt.Fprintln(stdout, "Mark it resolved with git add "+links.Path+".")
	if len(problems) > 0 {
		return 1
	}
	return 0
}

// errLinksWritesNeedLinux refuses a write where no lock serialises writers (Windows).
var errLinksWritesNeedLinux = errors.New("zcp links writes run in a Mate's Linux container; here show and check work")

// linksLockWait bounds how long a write waits for another in the same checkout.
const linksLockWait = 5 * time.Second

// lockLinks serialises the file's writers in one checkout: an exclusive lock on its .zcp folder
// from read to rename, so two conversations' edits cannot overwrite each other.
func lockLinks(root string, wait time.Duration) (func(), error) {
	dir := filepath.Join(root, filepath.Dir(links.Path))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %w", dir, err)
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", dir, err)
	}
	return holdLinksDir(f, dir, wait)
}

// holdLinksDir takes the lock on f, the open folder dir, waiting at most wait; it owns f from here.
func holdLinksDir(f *os.File, dir string, wait time.Duration) (func(), error) {
	deadline := time.Now().Add(wait)
	for {
		ok, err := tryLockLinksDir(f)
		if errors.Is(err, errLinksWritesNeedLinux) {
			f.Close()
			return nil, err
		}
		if err != nil {
			f.Close()
			return nil, fmt.Errorf("lock %s: %w", dir, err)
		}
		if ok {
			return func() { unlockLinksDir(f); f.Close() }, nil
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, errors.New("another zcp links write is running in this checkout; run it again")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
