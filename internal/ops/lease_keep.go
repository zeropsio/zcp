package ops

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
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
	holding string
	name    string
	count   int
	at      time.Time
	files   []string
	size    int64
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

// dropPartials removes what a dead writer left half written: its lock is held
// here, so nobody still writes it. It is nobody's save and takes the disk.
func dropPartials(dir string) error {
	partials, err := filepath.Glob(filepath.Join(dir, ".partial-*"))
	if err != nil {
		return fmt.Errorf("find interrupted saves: %w", err)
	}
	for _, partial := range partials {
		if err := os.RemoveAll(partial); err != nil {
			return fmt.Errorf("remove interrupted save: %w", err)
		}
	}
	return nil
}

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
		parts := strings.Split(name, "-")
		if len(parts) != 5 || parts[0] != "save" || !writer && parts[2] != scope {
			continue
		}
		stamp, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("read completion time of %s: %w", name, err)
		}
		s := completedSave{name: name, holding: parts[2] + "-" + parts[3], at: savedAt(folder, stamp)}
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

// savedAt is when the save was made, or last found to hold what a copy holds
// (reuse), which only its folder's own time says.
func savedAt(folder string, stamp int64) time.Time {
	at := time.Unix(0, stamp)
	if info, err := os.Lstat(folder); err == nil && info.ModTime().After(at) {
		return info.ModTime()
	}
	return at
}

// makeRoom removes the saves past their time, then over limit the earlier ones
// of a holding that has several, then the last ones, each oldest first: a copy
// whose files keep changing pushes out nobody else's only save. It stops at the
// first of own: a newer one is another return's, which makes its own room.
func makeRoom(dir string, now time.Time, own map[string]bool, limit int64) error {
	saves, err := listSaves(dir, "", now)
	if err != nil {
		return fmt.Errorf("check saved files: %w", err)
	}
	var total int64
	last := map[string]string{}
	for _, s := range saves {
		total += s.size
		last[s.holding] = s.name
	}
	if i := slices.IndexFunc(saves, func(s completedSave) bool { return own[s.name] }); i >= 0 {
		saves = saves[:i]
	}
	isLast := func(s completedSave) bool { return last[s.holding] == s.name }
	lasts := slices.DeleteFunc(slices.Clone(saves), func(s completedSave) bool { return !isLast(s) })
	for _, s := range append(slices.DeleteFunc(slices.Clone(saves), isLast), lasts...) {
		if total <= limit && now.Before(s.at.Add(keptLifetime)) {
			continue
		}
		if err := dropSave(dir, s.name); err != nil {
			return err
		}
		total -= s.size
	}
	return nil
}

// dropSave takes the save out of the readers' sight before its files go.
func dropSave(dir, name string) error {
	partial := filepath.Join(dir, ".partial-"+name)
	if err := os.Rename(filepath.Join(dir, name), partial); err != nil {
		return fmt.Errorf("retire save %s: %w", name, err)
	}
	if err := os.RemoveAll(partial); err != nil {
		return fmt.Errorf("remove save %s: %w", name, err)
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

// KeptSaves says what files saved before a copy's return are still there, newest first:
// up to shown saves by folder and the rest by count, "" where there are none.
// An automatic return tells nobody else where it put them.
func KeptSaves(stateDir string, now time.Time, shown int) string {
	dir := filepath.Join(stateDir, "kept")
	entries, err := os.ReadDir(dir)
	if stateDir == "" || errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil {
		return "Could not read the files saved from copies before their return in " + dir + "."
	}
	var saves []completedSave
	for _, entry := range entries {
		parts := strings.Split(entry.Name(), "-")
		if !entry.IsDir() || len(parts) != 5 || parts[0] != "save" {
			continue
		}
		stamp, err := strconv.ParseInt(parts[1], 10, 64)
		if s := (completedSave{name: entry.Name(), at: savedAt(filepath.Join(dir, entry.Name()), stamp)}); err == nil && now.Before(s.at.Add(keptLifetime)) {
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
	return "Files git ignores, saved from copies before their return: " + strings.Join(notes, "; ") + ". They may belong to another change: copy only those of your own work, without overwriting existing files."
}

// savedCopy is one copy's save. No answer takes it back: the call that made it
// never removes it. gone is the one fact kept of the copy, that its own return
// is confirmed or its own reading in that return found it no longer ours, and
// only then do the oldest saves make room.
type savedCopy struct {
	folder, note string
	until        time.Time
	files        []keptFile
	gone         bool
}

func (s *savedCopy) isGone() {
	if s != nil {
		s.gone = true
	}
}

// KeptIn begins what follows a refusal's own reason: the folder and the time
// after it change with every attempt.
const KeptIn = "The files git ignores are saved in"

// recovery says where the files are, shortly while the copy may have them too.
func (s *savedCopy) recovery() string {
	switch {
	case s == nil || s.folder == "":
		return ""
	case s.gone:
		return s.note
	default:
		return fmt.Sprintf("%s %s until %s at the latest, in case the copy loses them.", KeptIn, s.folder, s.until.UTC().Format(time.RFC3339))
	}
}

type savedCopies []savedCopy

// keptSettleWait bounds the wait for another return that is writing its save.
const keptSettleWait = time.Minute

// keptDiskLeft is the Mate's disk no save takes. Attempts that end in no return
// keep a save of each content and remove none, so the disk is their bound.
const keptDiskLeft int64 = 1_000_000_000

func (d LeaseDeps) keptDiskFree(dir string) (int64, error) {
	if d.diskFree != nil {
		return d.diskFree(dir)
	}
	return diskFree(dir)
}

// roomFor refuses a save the disk has no room for beside the older ones.
func roomFor(d LeaseDeps, dir string, copies []keptCopy) error {
	var need int64
	for _, c := range copies {
		for _, f := range c.files {
			need += f.size
		}
	}
	if need == 0 {
		return nil
	}
	free, err := d.keptDiskFree(dir)
	if err != nil {
		return fmt.Errorf("read the free disk of %s: %w", dir, err)
	}
	if free-need < keptDiskLeft {
		return fmt.Errorf("zcp's disk has %d MB free, and saving %d MB must leave %d MB, so the copy stays. The files saved from earlier copies are in %s: take out what is needed there, delete the rest and return the copy again", free/1e6, need/1e6, keptDiskLeft/1_000_000, dir)
	}
	return nil
}

// settle makes room once a copy is gone. The return is over by then, so what
// cannot be removed waits for a later one.
func (s savedCopies) settle(ctx context.Context, d LeaseDeps) {
	returned := func(c savedCopy) bool { return c.folder != "" && c.gone }
	if !slices.ContainsFunc(s, returned) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), keptSettleWait)
	defer cancel()
	dir, unlock, err := keptDirectory(ctx, d)
	if err != nil {
		return
	}
	defer unlock()
	own := map[string]bool{}
	for _, c := range s {
		if c.folder != "" {
			own[filepath.Base(c.folder)] = true
		}
	}
	_ = makeRoom(dir, d.now(), own, keptMateLimit)
}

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

// saveCopies saves the copies' files beside every older save, or takes the save
// that already holds them. Only saves past their time go first: nobody is told
// of them any more.
func saveCopies(ctx context.Context, d LeaseDeps, copies []keptCopy) (savedCopies, error) {
	saves := make(savedCopies, len(copies))
	have := false
	for _, c := range copies {
		if err := c.hash(ctx, d); err != nil {
			return nil, fmt.Errorf("verify ignored files: %w", err)
		}
		have = have || len(c.files) > 0
	}
	if !have {
		return saves, nil
	}
	dir, unlock, err := keptDirectory(ctx, d)
	if err != nil {
		return nil, fmt.Errorf("keep ignored files: %w", err)
	}
	defer unlock()
	if err := errors.Join(dropPartials(dir), makeRoom(dir, d.now(), nil, math.MaxInt64)); err != nil {
		return nil, fmt.Errorf("keep ignored files: %w", err)
	}
	at := d.now()
	before := make([]string, len(copies))
	var fresh []keptCopy
	for i, c := range copies {
		if before[i] = c.savedBefore(dir, at); before[i] == "" {
			fresh = append(fresh, c)
		}
	}
	if err := roomFor(d, dir, fresh); err != nil {
		return nil, fmt.Errorf("keep ignored files: %w", err)
	}
	remaining := recoveryNames
	for i, c := range copies {
		if len(c.files) == 0 {
			continue
		}
		folder := before[i]
		if folder == "" {
			if folder, err = c.save(ctx, d, dir, at); err != nil {
				err = fmt.Errorf("keep ignored files on %s: %w", c.host, err)
				for j := range saves[:i] {
					err = withNote(err, saves[j].recovery())
				}
				return saves, err
			}
		}
		var names []string
		for _, f := range c.files[:min(len(c.files), remaining)] {
			names = append(names, f.localName())
		}
		remaining -= len(names)
		until := at.Add(keptLifetime)
		saves[i] = savedCopy{folder: folder, note: recoveryNote(names, len(c.files), folder, until), until: until, files: c.files}
	}
	return saves, nil
}

// holding is the middle of its saves' names: the change and the lease, or the
// service where there is no lease.
func (c keptCopy) holding() string {
	lease := sha256.Sum256([]byte(c.host + "\x00" + c.acquired))
	return fmt.Sprintf("%s-%x", keptScope(c.repo, c.branch), lease[:16])
}

// savedBefore is an earlier save of the same holding with exactly the files the
// copy has now, by their hashes, its time started anew; "" where there is none.
func (c keptCopy) savedBefore(dir string, now time.Time) string {
	if len(c.files) == 0 {
		return ""
	}
	folders, err := filepath.Glob(filepath.Join(dir, "save-*-"+c.holding()+"-*"))
	if err != nil {
		return ""
	}
	slices.Reverse(folders)
	for _, folder := range folders {
		if c.sameAs(folder) == nil && os.Chtimes(folder, now, now) == nil {
			return folder
		}
	}
	return ""
}

func (c keptCopy) sameAs(folder string) error {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return fmt.Errorf("open save: %w", err)
	}
	defer root.Close()
	left := map[string]keptFile{}
	for _, f := range c.files {
		left[f.localName()] = f
	}
	other := errors.New("the save holds other files")
	err = fs.WalkDir(root.FS(), ".", func(name string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		f, ok := left[name]
		if !ok || !e.Type().IsRegular() {
			return other
		}
		delete(left, name)
		file, err := root.Open(name)
		if err != nil {
			return fmt.Errorf("open %s: %w", name, err)
		}
		defer file.Close()
		if !f.is(file) {
			return other
		}
		return nil
	})
	if err == nil && len(left) > 0 {
		return other
	}
	return err
}

func (c keptCopy) save(ctx context.Context, d LeaseDeps, dir string, at time.Time) (string, error) {
	tmp, err := os.MkdirTemp(dir, ".partial-")
	if err != nil {
		return "", fmt.Errorf("start save: %w", err)
	}
	defer os.RemoveAll(tmp)
	folderRoot, err := os.OpenRoot(tmp)
	if err != nil {
		return "", fmt.Errorf("open save: %w", err)
	}
	defer folderRoot.Close()
	r, w := io.Pipe()
	go func() { _ = w.CloseWithError(c.readFiles(ctx, d, streamKept, w)) }()
	defer r.Close()
	for _, f := range c.files {
		if err := f.save(r, folderRoot); err != nil {
			return "", fmt.Errorf("save %q: %w", f.name, err)
		}
	}
	if n, err := io.Copy(io.Discard, r); err != nil || n != 0 {
		return "", errors.New("SSH delivered an incomplete or oversized save")
	}
	if err := os.Chtimes(tmp, at, at); err != nil {
		return "", fmt.Errorf("date save: %w", err)
	}
	name := fmt.Sprintf("save-%d-%s-%s", at.UnixNano(), c.holding(), strings.TrimPrefix(filepath.Base(tmp), ".partial-"))
	folder := filepath.Join(dir, name)
	if err := os.Rename(tmp, folder); err != nil {
		return "", fmt.Errorf("finish save: %w", err)
	}
	return folder, nil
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
	if f.is(file) {
		return nil
	}
	return errors.New("the saved file differs from the original")
}

func (f keptFile) is(file io.ReaderAt) bool {
	h := sha256.New()
	n, err := io.Copy(h, io.NewSectionReader(file, 0, f.size+1))
	return err == nil && n == f.size && fmt.Sprintf("%x", h.Sum(nil)) == f.digest
}
