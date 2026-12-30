package ops

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// checkoutOnlyHere splits folders around linked checkouts. Only the linked
// checkout's own entries reach find under its absolute path.
const measureIgnored = envStandsElsewhere + `
for p do
 case "$p" in
 *'
'*) exit 1;;
 */.env|*/.env.*) if elsewhere "$p"; then printf 'known %s\n' "$p"; fi;;
 esac
 [ -r "$p" ] || printf 'unread %s\n' "$p"
done
if stat -c %s / >/dev/null 2>&1; then
 stat -c '%s %n' -- "$@"
else
 stat -f '%z %N' "$@"
fi`

func ignoredSizes() string {
	measure := " -exec sh -c " + shellQuote(measureIgnored) + " sh {} +"
	// xargs bounds the arguments to find even when git names thousands of entries.
	batch := `
scan() {
 mode=$1
 shift
 for item do
  shift
  case "$item" in "$mode"*) set -- "$@" "${item#?}";; esac
 done
 [ "$#" -gt 0 ] || return 0
 if [ "$mode" = L ]; then
  find "$@" -name .git -prune -o \( -name .env -o -name '.env.*' \) -type f` + measure + ` 2>/dev/null || :
 else
  find "$@" \( -name .git -prune -o -type f \)` + measure + `
 fi
}
scan U "$@" && scan L "$@"`
	return "xargs -0 sh -c " + shellQuote(batch) + " sh"
}

func (c keptCopy) run(ctx context.Context, d LeaseDeps, command string, input *bytes.Buffer, out io.Writer) error {
	ssh, ok := d.SSH.(SSHStdioRunner)
	if !ok {
		return errors.New("SSH cannot stream ignored files on " + c.host)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	code, err := ssh.ExecSSHStdio(ctx, c.host, "cd "+shellQuote(c.root)+" || exit 1\n"+command, input, out, io.Discard)
	if err != nil || code != 0 {
		return fmt.Errorf("SSH could not read ignored files on %s", c.host)
	}
	return nil
}

type keptEntry struct {
	printed       string
	files         []keptFile
	size          int64
	large, listed bool
}

// inspect finds what a return can save. When the ignored files a release asks
// about cannot be listed, they stay the question they were: the person can
// still give them up. A failed look for env files alone has no such question.
func (c *keptCopy) inspect(ctx context.Context, d LeaseDeps, w unsavedWork) error {
	if !d.MateEnabled || len(w.ignored)+len(w.listed) == 0 {
		return nil
	}
	err := c.list(ctx, d, w)
	if err == nil || len(w.ignored) == 0 {
		return err
	}
	c.entries = nil
	if len(w.listed) > 0 {
		if err := c.list(ctx, d, unsavedWork{listed: w.listed}); err != nil {
			return err
		}
	}
	for _, entry := range w.ignored {
		c.entries = append(c.entries, &keptEntry{printed: entry, large: true})
	}
	return nil
}

func (c *keptCopy) list(ctx context.Context, d LeaseDeps, w unsavedWork) error {
	var input, out bytes.Buffer
	roots := make(map[string]*keptEntry)
	for i, entry := range slices.Concat(w.ignored, w.listed) {
		name := strings.TrimSuffix(statusPath(entry), "/")
		if !safeIgnoredName(name) {
			return fmt.Errorf("unsafe ignored path %q on %s", entry, c.host)
		}
		mode := "L"
		if i < len(w.ignored) {
			e := &keptEntry{printed: entry}
			roots[name] = e
			c.entries = append(c.entries, e)
			mode = "U"
		}
		input.WriteString(mode + name + "\x00")
	}
	if err := c.run(ctx, d, ignoredSizes(), &input, &out); err != nil {
		return fmt.Errorf("list sizes: %w", err)
	}
	known, unread := map[string]bool{}, map[string]bool{}
	var repos []*keptEntry
	for line := range strings.SplitSeq(strings.TrimSuffix(out.String(), "\n"), "\n") {
		if line == "" {
			continue
		}
		raw, name, _ := strings.Cut(line, " ")
		if raw == "known" {
			known[name] = true
			continue
		}
		if raw == "unread" {
			unread[name] = true
			continue
		}
		if known[name] {
			continue
		}
		size, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || size < 0 || !safeIgnoredName(name) {
			return fmt.Errorf("invalid ignored file listing on %s", c.host)
		}
		e := roots[name]
		for at := name; e == nil; {
			i := strings.LastIndexByte(at, '/')
			if i <= 0 {
				break
			}
			at = at[:i]
			e = roots[at]
		}
		if e != nil && path.Base(name) == ".git" {
			repos = append(repos, e)
			continue
		}

		if e == nil {
			if !isEnvFile(name) {
				return fmt.Errorf("unexpected ignored path on %s", c.host)
			}
			e = &keptEntry{listed: true, printed: name}
			c.entries = append(c.entries, e)
		}
		e.size += size
		// A file the copy's own user cannot read stays the person's question.
		if size > keptFileLimit || unread[name] {
			e.large = true
			continue
		}
		e.files = append(e.files, keptFile{name: name, size: size})
	}
	for _, repo := range repos {
		repo.large = true
		repo.files = nil
	}
	return nil
}

// A discard can give up a large file without losing its smaller siblings.
// An entry that exceeds the copy or group budget goes as a whole.
func planCopies(copies []keptCopy) {
	type candidate struct {
		index int
		entry *keptEntry
	}
	var all []candidate
	for i, c := range copies {
		for _, e := range c.entries {
			all = append(all, candidate{i, e})
		}
	}
	slices.SortStableFunc(all, func(a, b candidate) int {
		return cmp.Or(cmp.Compare(a.entry.size, b.entry.size), cmp.Compare(copies[a.index].host, copies[b.index].host), cmp.Compare(a.entry.printed, b.entry.printed))
	})
	total := keptMateLimit
	used := make([]int64, len(copies))
	for _, item := range all {
		i, e := item.index, item.entry
		if e.size > keptCopyLimit-used[i] || e.size > total || len(e.files) > keptCopyFiles-len(copies[i].files) {
			e.large = true
			continue
		}
		for _, f := range e.files {
			copies[i].files = append(copies[i].files, f)
			used[i] += f.size
			total -= f.size
		}
	}
	for i := range copies {
		c := &copies[i]
		for _, e := range c.entries {
			if e.large && !e.listed {
				c.excess = append(c.excess, e.printed)
			}
		}
		slices.SortFunc(c.files, func(a, b keptFile) int { return cmp.Compare(a.name, b.name) })
	}
}

// Check the opened descriptor too in case a parent became a symlink.
const openKeptFile = `
while IFS= read -r p; do
 [ -f "$p" ] && [ ! -L "$p" ] || exit 1
 case "$p" in /*) expected=$p;; *) expected="$(pwd -P)/${p#./}";; esac
 exec 3< "$p" || exit 1
 if [ -d /proc/self/fd ]; then
  [ "$(readlink /proc/self/fd/3)" = "$expected" ] || exit 1
 else
  [ "$(cd -P "${p%/*}" && pwd -P)" = "${expected%/*}" ] || exit 1
 fi
`

const hashKept = `if command -v sha256sum >/dev/null; then hash() { sha256sum; }; else hash() { shasum -a 256; }; fi
` + openKeptFile + `hash <&3 || exit 1
done`
const streamKept = openKeptFile + `cat <&3 || exit 1
done`

func (c keptCopy) readFiles(ctx context.Context, d LeaseDeps, command string, out io.Writer) error {
	var input bytes.Buffer
	for _, f := range c.files {
		input.WriteString(f.name + "\n")
	}
	return c.run(ctx, d, command, &input, out)
}

func (c keptCopy) hash(ctx context.Context, d LeaseDeps) error {
	if len(c.files) == 0 {
		return nil
	}
	var out bytes.Buffer
	if err := c.readFiles(ctx, d, hashKept, &out); err != nil {
		return fmt.Errorf("hash files: %w", err)
	}
	for i := range c.files {
		line, _ := out.ReadString('\n')
		digest, _, _ := strings.Cut(line, " ")
		if len(digest) != sha256.Size*2 {
			return fmt.Errorf("missing file hash on %s", c.host)
		}
		c.files[i].digest = digest
	}
	return nil
}

func (f keptFile) localName() string {
	if path.IsAbs(f.name) {
		return "linked" + f.name
	}
	return "checkout/" + strings.TrimPrefix(f.name, "./")
}

func safeIgnoredName(name string) bool {
	rel := strings.TrimPrefix(strings.TrimPrefix(name, "./"), "/")
	return rel != "" && rel != "." && rel != ".." && !strings.HasPrefix(rel, "../") && !path.IsAbs(rel) && path.Clean(rel) == rel && !strings.ContainsAny(rel, "\x00\r\n")
}

// stillHas reports whether next, a later read of the copy, lists every file of
// c. One a program writes to is still there; a read that failed lists none.
func (c keptCopy) stillHas(next keptCopy) bool {
	return !slices.ContainsFunc(c.files, func(f keptFile) bool {
		return !slices.ContainsFunc(next.files, func(n keptFile) bool { return n.name == f.name })
	})
}

func (c keptCopy) unchanged(ctx context.Context, d LeaseDeps, next keptCopy) error {
	samePaths := slices.Equal(c.excess, next.excess) && slices.EqualFunc(c.files, next.files, func(a, b keptFile) bool { return a.name == b.name && a.size == b.size })
	if samePaths {
		if err := next.hash(ctx, d); err != nil {
			return fmt.Errorf("check saved files: %w", err)
		}
	}
	if !samePaths || !slices.Equal(c.files, next.files) {
		return fmt.Errorf("ignored files changed on %s during the save. Stop the program that writes them, check the files and try again", c.host)
	}
	return nil
}
