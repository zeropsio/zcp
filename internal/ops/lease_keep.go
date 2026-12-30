package ops

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/topology"
)

const (
	keptFileLimit int64 = 20_000_000
	keptCopyLimit int64 = 200_000_000
	keptMateLimit int64 = 2_000_000_000
	keptLifetime        = 14 * 24 * time.Hour
	// Each file is opened, hashed and sent on its own: more of them than this
	// would outlast the SSH call, and a return would fail instead of asking.
	keptCopyFiles = 5000
)

type keptFile struct {
	name   string
	size   int64
	digest string
}

type keptCopy struct {
	host, root, repo, branch, acquired string
	entries                            []*keptEntry
	files                              []keptFile
	excess                             []string
}

func keptScope(repo, branch string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.ToLower(topology.CanonicalRepoURL(repo))+"\x00"+branch)))
}

const (
	recoveryNames = 10
	keptNames     = 3 // of one save, where several are listed
)

func recoveryNote(names []string, count int, folder string, until time.Time) string {
	what := strings.Join(names, ", ")
	if more := count - len(names); more > 0 {
		if what != "" {
			what += ", and "
		}
		what += fmt.Sprintf("%d more", more)
	}
	return fmt.Sprintf("Saved %s in %s until %s at the latest (up to fourteen days, within the Mate's storage limit). Copy the files you need without overwriting existing files.", what, folder, until.UTC().Format(time.RFC3339))
}

type completedSave struct {
	name  string
	count int
	at    time.Time
	files []string
	size  int64
}

func keptDirectory(ctx context.Context, d LeaseDeps) (string, func(), error) {
	if d.StateDir == "" || !leaseKeyLocksHeld {
		return "", nil, errors.New("no private state directory with file locking")
	}
	dir := filepath.Join(d.StateDir, "kept")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", nil, fmt.Errorf("create %s: %w", dir, err)
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return "", nil, fmt.Errorf("%s is not a private directory", dir)
	}
	unlock, err := lockKey(ctx, filepath.Join(dir, ".lock"), "kept files", nil)
	if err != nil {
		return "", nil, fmt.Errorf("lock %s: %w", dir, err)
	}
	return dir, unlock, nil
}

// A writer holds the lock, so any partial save it finds is abandoned.
// An acquire reads only its own scope and leaves cleanup to writers.
func listSaves(dir, scope string, now time.Time) ([]completedSave, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("list saves: %w", err)
	}
	var saves []completedSave
	writer := scope == ""
	remaining := recoveryNames
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() {
			continue
		}
		folder := filepath.Join(dir, name)
		if writer && strings.HasPrefix(name, ".partial-") {
			if err := os.RemoveAll(folder); err != nil {
				return nil, fmt.Errorf("remove interrupted save: %w", err)
			}
			continue
		}
		parts := strings.Split(name, "-")
		if len(parts) != 5 || parts[0] != "save" || !writer && parts[2] != scope {
			continue
		}
		stamp, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("read completion time of %s: %w", name, err)
		}
		s := completedSave{name: name, at: time.Unix(0, stamp)}
		if !writer && !now.Before(s.at.Add(keptLifetime)) {
			continue
		}
		err = fs.WalkDir(os.DirFS(folder), ".", func(path string, e fs.DirEntry, err error) error {
			if err != nil {
				return fmt.Errorf("list %s: %w", path, err)
			}
			if e.IsDir() {
				return nil
			}
			s.count++
			if !writer {
				if len(s.files) < remaining {
					s.files = append(s.files, path)
				}
				return nil
			}
			info, err := e.Info()
			if err != nil {
				return fmt.Errorf("measure %s: %w", path, err)
			}
			s.size += info.Size()
			return nil
		})
		if !writer {
			if _, check := os.Lstat(folder); errors.Is(check, fs.ErrNotExist) || errors.Is(err, fs.ErrNotExist) || s.count == 0 {
				continue
			}
			remaining -= len(s.files)
		}
		if err != nil {
			return nil, fmt.Errorf("read save %s: %w", name, err)
		}

		saves = append(saves, s)
	}
	slices.SortStableFunc(saves, func(a, b completedSave) int { return a.at.Compare(b.at) })
	return saves, nil
}

func makeRoom(dir string, now time.Time, incoming int64) error {
	saves, err := listSaves(dir, "", now)
	if err != nil {
		return fmt.Errorf("check saved files: %w", err)
	}
	total := incoming
	for _, s := range saves {
		total += s.size
	}
	for len(saves) > 0 {
		oldest := saves[0]
		if total <= keptMateLimit && now.Before(oldest.at.Add(keptLifetime)) {
			break
		}
		folder := filepath.Join(dir, oldest.name)
		partial := filepath.Join(dir, ".partial-"+oldest.name)
		if err := os.Rename(folder, partial); err != nil {
			return fmt.Errorf("retire save %s: %w", oldest.name, err)
		}
		if err := os.RemoveAll(partial); err != nil {
			return fmt.Errorf("remove save %s: %w", oldest.name, err)
		}
		total -= oldest.size
		saves = saves[1:]
	}
	return nil
}

func keptOnAcquire(d LeaseDeps, repo, branch string) string {
	if !d.MateEnabled || d.StateDir == "" {
		return ""
	}
	dir := filepath.Join(d.StateDir, "kept")
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return "Could not read the private save folder " + dir
	}
	now := d.now()
	saves, err := listSaves(dir, keptScope(repo, branch), now)
	if err != nil {
		return "Could not check saved files: " + err.Error()
	}
	var notes []string
	for _, s := range saves {
		until := s.at.Add(keptLifetime)
		notes = append(notes, fmt.Sprintf("%s Remaining time at most %s.", recoveryNote(s.files, s.count, filepath.Join(dir, s.name), until), until.Sub(now).Round(time.Second)))
	}
	return strings.Join(notes, " ")
}

// KeptSaves says what files of returned copies are still saved, newest first:
// up to shown saves by folder and the rest by count, "" where there are none.
// An automatic return tells nobody else where it put them.
func KeptSaves(stateDir string, now time.Time, shown int) string {
	dir := filepath.Join(stateDir, "kept")
	entries, err := os.ReadDir(dir)
	if stateDir == "" || errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil {
		return "Could not read the files saved from returned copies in " + dir + "."
	}
	var saves []completedSave
	for _, entry := range entries {
		parts := strings.Split(entry.Name(), "-")
		if !entry.IsDir() || len(parts) != 5 || parts[0] != "save" {
			continue
		}
		stamp, err := strconv.ParseInt(parts[1], 10, 64)
		if s := (completedSave{name: entry.Name(), at: time.Unix(0, stamp)}); err == nil && now.Before(s.at.Add(keptLifetime)) {
			saves = append(saves, s)
		}
	}
	if len(saves) == 0 {
		return ""
	}
	slices.SortStableFunc(saves, func(a, b completedSave) int { return b.at.Compare(a.at) })
	var notes []string
	for _, s := range saves[:min(shown, len(saves))] {
		folder := filepath.Join(dir, s.name)
		// A writer may remove the oldest save while it is listed.
		_ = fs.WalkDir(os.DirFS(folder), ".", func(path string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			if s.count++; s.count <= keptNames {
				s.files = append(s.files, path)
			}
			return nil
		})
		if s.count == 0 {
			continue
		}
		what := strings.Join(s.files, ", ")
		if more := s.count - len(s.files); more > 0 {
			what += fmt.Sprintf(" and %d more", more)
		}
		notes = append(notes, fmt.Sprintf("%s (%s) until %s at the latest", folder, what, s.at.Add(keptLifetime).UTC().Format(time.RFC3339)))
	}
	if more := len(saves) - shown; more > 0 {
		notes = append(notes, fmt.Sprintf("%d older in %s", more, dir))
	}
	if len(notes) == 0 {
		return ""
	}
	return "Files git ignores, saved from copies that were returned: " + strings.Join(notes, "; ") + ". Copy the files you need without overwriting existing files."
}

type savedCopy struct {
	folder, note string
	files        []keptFile
}

type savedCopies []savedCopy

func (s savedCopies) check() error {
	for _, c := range s {
		for _, f := range c.files {
			info, err := os.Lstat(filepath.Join(c.folder, f.localName()))
			if err != nil || !info.Mode().IsRegular() || info.Size() != f.size {
				return fmt.Errorf("the save in %s changed or disappeared. Try the return again", c.folder)
			}
		}
	}
	return nil
}

func saveCopies(ctx context.Context, d LeaseDeps, copies []keptCopy) (savedCopies, error) {
	saves := make(savedCopies, len(copies))
	var incoming int64
	have := false
	for _, c := range copies {
		if err := c.hash(ctx, d); err != nil {
			return nil, fmt.Errorf("verify ignored files: %w", err)
		}
		for _, f := range c.files {
			incoming += f.size
			have = true
		}
	}
	if !have {
		return saves, nil
	}
	dir, unlock, err := keptDirectory(ctx, d)
	if err != nil {
		return nil, fmt.Errorf("keep ignored files: %w", err)
	}
	defer unlock()
	if err := makeRoom(dir, d.now(), incoming); err != nil {
		return nil, fmt.Errorf("make room for ignored files: %w", err)
	}
	remaining := recoveryNames
	for i, c := range copies {
		if len(c.files) == 0 {
			continue
		}

		folder, at, err := c.save(ctx, d, dir)
		if err != nil {
			return nil, fmt.Errorf("keep ignored files on %s: %w", c.host, err)
		}
		var names []string
		for _, f := range c.files[:min(len(c.files), remaining)] {
			names = append(names, f.localName())
		}
		remaining -= len(names)
		saves[i] = savedCopy{folder, recoveryNote(names, len(c.files), folder, at.Add(keptLifetime)), c.files}
	}
	return saves, nil
}

func (c keptCopy) save(ctx context.Context, d LeaseDeps, dir string) (string, time.Time, error) {
	tmp, err := os.MkdirTemp(dir, ".partial-")
	if err != nil {
		return "", time.Time{}, fmt.Errorf("start save: %w", err)
	}
	defer os.RemoveAll(tmp)
	folderRoot, err := os.OpenRoot(tmp)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("open save: %w", err)
	}
	defer folderRoot.Close()
	r, w := io.Pipe()
	go func() { _ = w.CloseWithError(c.readFiles(ctx, d, streamKept, w)) }()
	defer r.Close()
	for _, f := range c.files {
		if err := f.save(r, folderRoot); err != nil {
			return "", time.Time{}, fmt.Errorf("save %q: %w", f.name, err)
		}
	}
	if n, err := io.Copy(io.Discard, r); err != nil || n != 0 {
		return "", time.Time{}, errors.New("SSH delivered an incomplete or oversized save")
	}
	at := d.now()
	holding := sha256.Sum256([]byte(c.host + "\x00" + c.acquired))
	name := fmt.Sprintf("save-%d-%s-%x-%s", at.UnixNano(), keptScope(c.repo, c.branch), holding[:16], strings.TrimPrefix(filepath.Base(tmp), ".partial-"))
	folder := filepath.Join(dir, name)
	if err := os.Rename(tmp, folder); err != nil {
		return "", time.Time{}, fmt.Errorf("finish save: %w", err)
	}
	return folder, at, nil
}

func (f keptFile) save(r io.Reader, tmp *os.Root) error {
	local := f.localName()
	if !safeIgnoredName(f.name) || !filepath.IsLocal(local) || filepath.Clean(local) != local {
		return errors.New("unsafe save path")
	}
	if err := tmp.MkdirAll(filepath.Dir(local), 0700); err != nil {
		return fmt.Errorf("create folder: %w", err)
	}
	file, err := tmp.OpenFile(local, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("create file: %w", err)
	}
	defer file.Close()
	if _, err := io.CopyN(file, r, f.size); err != nil {
		return errors.New("SSH did not deliver the complete file")
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("flush file: %w", err)
	}
	h := sha256.New()
	n, err := io.Copy(h, io.NewSectionReader(file, 0, f.size+1))
	if err != nil || n != f.size || fmt.Sprintf("%x", h.Sum(nil)) != f.digest {
		return errors.New("the saved file differs from the original")
	}
	return nil
}
