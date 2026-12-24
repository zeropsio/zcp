package hq

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// A repository's history in a file: a git bundle, or a zip whose folder still
// has its .git. The person attaches it, so what it holds is untrusted: of a
// zip only git's objects and refs are taken, never its config or hooks, which
// git would act on.

// HistoryFileKind is what a file that holds a history is.
type HistoryFileKind string

const (
	HistoryBundle HistoryFileKind = "bundle"
	HistoryZip    HistoryFileKind = "zip"
)

// Bounds of a history file: an attachment is at most 50 MiB
// (z3:packages/contracts PROVIDER_SEND_TURN_MAX_FILE_BYTES); the file may also
// be one the agent made, and a zip unpacks to more than it is.
const (
	historyFileMax     = 256 << 20
	historyUnpackedMax = 1 << 30
	historyEntriesMax  = 200_000
)

// HistoryFileError is a file no history can be taken from, in words that go
// after "the file". NoHistory: it reads, and holds none.
type HistoryFileError struct {
	Why       string
	NoHistory bool
}

func (e *HistoryFileError) Error() string { return e.Why }

func noHistory(format string, args ...any) error {
	return &HistoryFileError{Why: fmt.Sprintf(format, args...), NoHistory: true}
}

func badHistory(format string, args ...any) error {
	return &HistoryFileError{Why: fmt.Sprintf(format, args...)}
}

var bundleMagics = [][]byte{[]byte("# v2 git bundle\n"), []byte("# v3 git bundle\n")}

func isBundle(head []byte) bool {
	return slices.ContainsFunc(bundleMagics, func(magic []byte) bool { return bytes.HasPrefix(head, magic) })
}

// gitDirIn is the git directory of the project a zip's names hold (its
// trailing slash kept): .git at the zip's root or in a folder there, or a bare
// "<name>.git" at the root, the least deep; several at that depth are all
// returned. deep are the git directories further down, a dependency's or a
// test's as likely as the project's.
func gitDirIn(files []*zip.File) (dirs, deep []string) {
	depth := 0
	for _, f := range files {
		dir, isHead := strings.CutSuffix(f.Name, ".git/HEAD")
		if !isHead {
			continue
		}
		dir += ".git/"
		at := strings.Count(dir, "/")
		if at > 2 || (at == 2 && !strings.HasSuffix(dir, "/.git/")) {
			deep = append(deep, dir)
			continue
		}
		if len(dirs) == 0 || at < depth {
			dirs, depth = nil, at
		}
		if at == depth {
			dirs = append(dirs, dir)
		}
	}
	return dirs, deep
}

// backslashed is whether a zip names its files with backslashes, as some
// tools on Windows do, a git directory among them.
func backslashed(files []*zip.File) bool {
	return slices.ContainsFunc(files, func(f *zip.File) bool { return strings.HasSuffix(f.Name, `.git\HEAD`) })
}

// HoldsHistory is whether data is a git bundle or a zip with a repository's
// git directory anywhere in it: a person's code, not a page.
func HoldsHistory(data []byte) bool {
	if isBundle(data) {
		return true
	}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return false
	}
	dirs, deep := gitDirIn(archive.File)
	return len(dirs)+len(deep) > 0 || backslashed(archive.File)
}

// ReadHistoryFile is what kind of history file name is, read without git; a
// *HistoryFileError for a file that is none.
func ReadHistoryFile(name string) (HistoryFileKind, error) {
	info, err := os.Stat(name)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", badHistory("is not there")
	case err != nil:
		return "", badHistory("did not read (%v)", errors.Unwrap(err))
	case info.IsDir():
		return "", badHistory("is a folder")
	case !info.Mode().IsRegular():
		return "", badHistory("is no regular file")
	case info.Size() > historyFileMax:
		return "", badHistory("is over %d MiB", historyFileMax>>20)
	}
	f, err := os.Open(name)
	if err != nil {
		return "", badHistory("did not read (%v)", errors.Unwrap(err))
	}
	defer f.Close()
	head, _ := bufio.NewReader(f).Peek(len(bundleMagics[0]))
	if isBundle(head) {
		return HistoryBundle, nil
	}
	if !bytes.HasPrefix(head, []byte("PK")) {
		return "", badHistory("is neither a git bundle nor a zip")
	}
	archive, err := zip.NewReader(f, info.Size())
	if err != nil {
		return "", badHistory("is a zip that does not open (%v)", err)
	}
	dirs, deep := gitDirIn(archive.File)
	switch {
	case len(dirs) == 1:
		return HistoryZip, nil
	case len(dirs) > 1:
		return "", badHistory("holds several repositories (%s)", strings.Join(dirs, ", "))
	case backslashed(archive.File):
		return "", badHistory("is a zip that names its files with backslashes, which Mate does not unpack")
	case len(deep) > 0:
		return "", badHistory("is a zip with no .git of its project's own, only one deep inside it (%s) that may be another project's", deep[0])
	}
	return "", noHistory("is a zip without a .git folder, so it holds files and no history")
}

// FetchFile takes the whole history of ref (its HEAD for "", else its only
// branch, main or master) from the history file name into the scratch and
// answers its head. A *HistoryFileError says what the file lacks.
func (s *Scratch) FetchFile(ctx context.Context, name, ref string) (string, error) {
	kind, err := ReadHistoryFile(name)
	if err != nil {
		return "", err
	}
	from := name
	if kind == HistoryZip {
		dir, err := os.MkdirTemp("", "zcp-history-")
		if err != nil {
			return "", fmt.Errorf("unpack the history: %w", err)
		}
		defer os.RemoveAll(dir)
		if err := unpackGitDir(ctx, name, dir); err != nil {
			return "", err
		}
		from = dir
	}
	listed, err := s.git(ctx, nil, "ls-remote", from)
	if err != nil {
		return "", badHistory("does not read as a repository (%v)", err)
	}
	take, err := historyRef(listed, ref)
	if err != nil {
		return "", err
	}
	if _, err := s.git(ctx, nil, "fetch", "-q", "--no-tags", from, take); err != nil {
		if strings.Contains(err.Error(), "prerequisite") {
			return "", badHistory("holds only a part of the history: it builds on commits it does not carry")
		}
		return "", badHistory("does not give its history whole (%v)", err)
	}
	return s.git(ctx, nil, "rev-parse", "--verify", "FETCH_HEAD^{commit}")
}

// historyRef is the ref to take of those git listed: the one asked for, else
// HEAD, the only branch, main or master.
func historyRef(listed, ask string) (string, error) {
	var refs, branches []string
	for line := range strings.SplitSeq(listed, "\n") {
		if _, ref, ok := strings.Cut(line, "\t"); ok {
			refs = append(refs, ref)
			if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
				branches = append(branches, branch)
			}
		}
	}
	if len(refs) == 0 {
		return "", noHistory("holds a repository without a commit")
	}
	want := []string{"HEAD"}
	if ask != "" {
		want = []string{"refs/heads/" + ask, "refs/tags/" + ask}
	} else {
		if len(branches) == 1 {
			want = append(want, "refs/heads/"+branches[0])
		}
		want = append(want, "refs/heads/main", "refs/heads/master")
	}
	for _, ref := range want {
		if slices.Contains(refs, ref) {
			return ref, nil
		}
	}
	if len(branches) > 20 {
		branches = append(branches[:20], "…")
	}
	if ask != "" {
		return "", badHistory("has no branch or tag %q; it has %s", ask, strings.Join(branches, ", "))
	}
	return "", badHistory("does not say which branch is its main one: it has %s", strings.Join(branches, ", "))
}

// unpackGitDir writes the objects and refs of the zip's git directory to dir,
// a bare repository. Its config, hooks and alternates stay out: git runs what
// a config names and reads other repositories through alternates.
func unpackGitDir(ctx context.Context, name, dir string) error {
	archive, err := zip.OpenReader(name)
	if err != nil {
		return badHistory("is a zip that does not open (%v)", err)
	}
	defer archive.Close()
	from, _ := gitDirIn(archive.File)
	if len(from) != 1 {
		return badHistory("changed while it was read")
	}
	for _, need := range []string{"objects", "refs"} {
		if err := os.MkdirAll(filepath.Join(dir, need), 0o700); err != nil {
			return fmt.Errorf("unpack the history: %w", err)
		}
	}
	left, entries := int64(historyUnpackedMax), 0
	for _, f := range archive.File {
		rel, inside := strings.CutPrefix(f.Name, from[0])
		if !inside || !f.Mode().IsRegular() {
			continue
		}
		if rel == "shallow" && f.UncompressedSize64 > 0 {
			return badHistory("holds only a part of the history: it is a shallow clone")
		}
		if strings.HasPrefix(rel, "reftable/") {
			return badHistory("keeps its branches as a reftable, which Mate does not read from a zip")
		}
		if !gitDirKeeps(rel) {
			continue
		}
		if entries++; entries > historyEntriesMax {
			return badHistory("holds more than %d git objects outside packs", historyEntriesMax)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		wrote, err := unpackEntry(f, filepath.Join(dir, filepath.FromSlash(rel)), left)
		if err != nil {
			return err
		}
		left -= wrote
	}
	return nil
}

// gitDirKeeps is whether rel, a path within a git directory, is of its
// history: its HEAD, refs and objects.
func gitDirKeeps(rel string) bool {
	if rel != path.Clean(rel) || !filepath.IsLocal(filepath.FromSlash(rel)) || strings.Contains(rel, "\\") {
		return false
	}
	return rel == "HEAD" || rel == "packed-refs" || strings.HasPrefix(rel, "refs/") ||
		(strings.HasPrefix(rel, "objects/") && !strings.HasPrefix(rel, "objects/info/"))
}

func unpackEntry(f *zip.File, to string, left int64) (int64, error) {
	in, err := f.Open()
	if err != nil {
		return 0, badHistory("is a zip that does not unpack (%v)", err)
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return 0, fmt.Errorf("unpack the history: %w", err)
	}
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, badHistory("is a zip that does not unpack (%s twice)", f.Name)
	}
	wrote, copyErr := io.Copy(out, io.LimitReader(in, left+1))
	if err := errors.Join(copyErr, out.Close()); err != nil {
		return 0, badHistory("is a zip that does not unpack (%v)", err)
	}
	if wrote > left {
		return 0, badHistory("unpacks to a history over %d MiB", historyUnpackedMax>>20)
	}
	return wrote, nil
}
