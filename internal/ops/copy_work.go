package ops

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/zeropsio/zcp/internal/ops/git"
	"github.com/zeropsio/zcp/internal/platform"
)

// CopyWork is what deleting one copy's container would lose, read as its
// release reads it (DP-4). An empty Mark is a copy that holds nothing.
type CopyWork struct {
	Alias  string
	Branch string
	Text   string
	Mark   string
	// lost: the container is no longer the recorded lease's.
	lost bool
}

// Target is the copy as a confirmation names it: its alias, with the mark of
// its work once it holds any.
func (w CopyWork) Target() string { return MarkedTarget(w.Alias, w.Mark) }

// MarkedTarget is host as a confirmation of losing its work names it.
func MarkedTarget(host, mark string) string {
	if mark == "" {
		return host
	}
	return host + "@" + mark
}

// ReadPoolWork is what every copy of svc holds, for a delete of the pool. A
// container reserved without a record of zcp's counts as unread. A lease whose
// container is gone holds nothing any more.
func ReadPoolWork(ctx context.Context, d LeaseDeps, svc *platform.ServiceStack) ([]CopyWork, error) {
	records, err := readLeaseRecords(d.StateDir)
	if err != nil {
		return nil, fmt.Errorf("read the leases of %s: %w", svc.Name, err)
	}
	var aliases []string
	for _, r := range records {
		if r.PoolHostname == svc.Name && (r.PoolServiceID == "" || r.PoolServiceID == svc.ID) {
			aliases = append(aliases, r.alias())
		}
	}
	if len(aliases) > 0 {
		// A pool that does not wake leaves its copies unread below.
		_, _ = WakePool(ctx, d, svc.Name)
	}
	var reserved []string
	var unlisted error
	if d.Swarm != nil && (svc.IsLive() || len(aliases) > 0) {
		reserved, unlisted = reservedCopies(ctx, d, svc)
		for _, alias := range reserved {
			if !slices.Contains(aliases, alias) {
				aliases = append(aliases, alias)
			}
		}
	}
	copies := slices.DeleteFunc(ReadCopies(ctx, d, aliases), func(w CopyWork) bool {
		return w.lost && !slices.Contains(reserved, w.Alias)
	})
	if unlisted != nil && len(copies) == 0 {
		copies = []CopyWork{{Alias: svc.Name, Text: "zcp could not list its copies (" + errorNote(unlisted) + ")", Mark: UnreadMark}}
	}
	return copies, nil
}

func reservedCopies(ctx context.Context, d LeaseDeps, svc *platform.ServiceStack) ([]string, error) {
	rp, err := orchestratorFor(ctx, d, svc)
	if err != nil {
		return nil, err
	}
	containers, err := d.containers(ctx, rp)
	if err != nil {
		return nil, leaseOrchestratorError(ctx, d, rp, "list containers", err)
	}
	var aliases []string
	for _, c := range containers {
		if leasedContainer(c) {
			aliases = append(aliases, leaseAlias(svc.Name, c.Number))
		}
	}
	return aliases, nil
}

// ReadCopies reads the reserved copies at aliases as a release would, origin
// fetched and a parked one started for the read and stopped again. One zcp
// holds no lease of, or cannot read, is marked unread, never taken for clean.
func ReadCopies(ctx context.Context, d LeaseDeps, aliases []string) []CopyWork {
	copies := make([]CopyWork, len(aliases))
	if len(aliases) > 0 && d.SSH != nil {
		d.Host.refreshAliases(ctx, d)
	}
	indexes := make([]int, len(aliases))
	for i := range indexes {
		indexes[i] = i
	}
	runMembers(indexes, func(i int) { copies[i] = readCopy(ctx, d, aliases[i]) })
	// The copies share the Mate's limit, so what is saved is known after all.
	for i := range copies {
		if first := d.saves.savedFirst(aliases[i]); first != "" && copies[i].Mark != "" {
			copies[i].Text += "; " + first
		}
	}
	return copies
}

func readCopy(ctx context.Context, d LeaseDeps, alias string) CopyWork {
	out := CopyWork{Alias: alias}
	unread := func(why string) CopyWork {
		out.Text, out.Mark = why, UnreadMark
		return out
	}
	rec, held, err := readLeaseRecord(d.StateDir, alias)
	switch {
	case err != nil:
		return unread("zcp could not read its lease")
	case !held:
		return unread("zcp holds no lease of it, so what it contains is not known")
	}
	out.Branch = recordBranch(rec)
	m := releaseMember{rec: rec}
	m.verdict = readLeaseOwnership(ctx, d, rec)
	lost := func(why string) CopyWork {
		out.lost = true
		return unread("it is no longer zcp's (" + why + "), so what it contains is not known")
	}
	switch {
	case m.verdict.own.lost():
		return lost(m.verdict.why)
	case m.verdict.own == leaseUnverified:
		return unread("zcp could not read it: the pool's orchestrator did not say whose it is")
	}
	m.wake, m.err = wakeParkedForGuard(ctx, d, rec, m.verdict)
	if why, ended := leaseEnded(m.err); m.err != nil && ended {
		return lost(why)
	}
	if m.wake.started {
		stop := func() { repark(context.WithoutCancel(ctx), d, rec) }
		if d.saves != nil {
			d.saves.addStop(stop)
		} else {
			defer stop()
		}
	}
	if m.err == nil {
		guard := m.readWork(ctx, d)
		if guard.lost != "" {
			return lost(guard.lost)
		}
		m.readLoss(ctx, d)
		if d.saves != nil && (m.err == nil || len(guard.keep.entries) > 0 || guard.keepErr != nil) {
			d.saves.add(guard.keep, guard.keepErr, &rec, m.work)
		}
	}
	switch {
	case m.err != nil:
		out.Text = "zcp could not read everything: " + guardFailureText(m.err)
	case m.work.any():
		out.Text = m.work.describe(m.held.Commits...)
	default:
		return out
	}
	out.Mark = discardMark([]copyRead{m.copyRead()})
	return out
}

// DevWork is what a dev service that is no pool holds: Census names it, Loose
// the files of a service with no repository, Unread why the read is not
// complete. An empty Mark is a service that holds nothing.
type DevWork struct {
	Census *PoolMigrateCensus
	Loose  []string
	Unread string
	// First is what the call saves of it before anything goes.
	First string
	mark  string
}

// Mark names what the read found, "" where blocking is nothing: the census
// decides what counts, its lists are cut short and the mark is not.
func (w DevWork) Mark(blocking bool) string {
	if w.Unread != "" || blocking {
		return w.mark
	}
	return ""
}

// atRoot runs the release guard's commands on a repository that stands at
// root, where a dev service keeps its code on a volume.
type atRoot struct {
	git.SSHExecutor
	root string
}

func (s atRoot) ExecSSH(ctx context.Context, host, command string) ([]byte, error) {
	out, err := s.SSHExecutor.ExecSSH(ctx, host, strings.ReplaceAll(command, shellQuote(LeaseWorkDir), shellQuote(s.root)))
	if err != nil {
		return out, fmt.Errorf("on %s: %w", host, err)
	}
	return out, nil
}

// devRepoCommand prints the origin of the repository, or the top names of a
// folder with none.
var devRepoCommand = "cd " + shellQuote(LeaseWorkDir) + " || exit 1\n" +
	"if [ -e .git ]; then echo repository; git remote get-url origin 2>/dev/null || :; else echo files; ls -A; fi"

// ReadDevWork reads the repository of service id at root on host after a fetch,
// so a branch deleted on origin no longer counts as a copy of its commits.
func ReadDevWork(ctx context.Context, d LeaseDeps, id, host, root string) DevWork {
	var w DevWork
	if d.SSH == nil {
		return DevWork{Unread: "this zcp has no ssh to it", mark: UnreadMark}
	}
	ssh := atRoot{SSHExecutor: d.SSH, root: root}
	out, err := ssh.ExecSSH(ctx, host, devRepoCommand)
	if err != nil {
		return DevWork{Unread: sshFailureText(err), mark: UnreadMark}
	}
	kind, rest, _ := strings.Cut(strings.TrimRight(string(out), "\n"), "\n")
	var held unsavedWork
	var failed error
	if kind == "repository" {
		if origin := strings.TrimSpace(rest); origin != "" {
			fetch := atRoot{SSHExecutor: d.gitSSH(IsHQRemote(origin, d.hqAddress())), root: root}
			if _, err := fetch.ExecSSH(ctx, host, leaseGuardFetchCommand()); err != nil {
				failed = fmt.Errorf("fetch origin: %w", err)
			}
		}
		census, err := ReadPoolMigrateCensus(ctx, d.SSH, host, root)
		failed = errors.Join(failed, err)
		w.Census = census
		held, err = readUnsavedWork(ctx, ssh, host)
		failed = errors.Join(failed, err)
		if d.saves != nil && (err == nil || len(held.ignored) > 0) {
			c := keptCopy{host: host, root: root, repo: strings.TrimSpace(rest), acquired: id}
			if census != nil && len(census.Trees) > 0 {
				c.branch = census.Trees[0].Branch
			}
			verifyErr := c.inspect(ctx, d, held)
			d.saves.add(c, verifyErr, nil, held)
			w.First = d.saves.savedFirst(host)
		}
	} else if rest != "" {
		w.Loose = strings.Split(rest, "\n")
		for _, name := range w.Loose {
			held.files = append(held.files, "?? "+name)
		}
	}
	content, err := workContent(ctx, ssh, host, held)
	failed = errors.Join(failed, err)
	if failed != nil {
		w.Unread = sshFailureText(failed)
		if w.Census == nil && !held.any() {
			w.mark = UnreadMark
			return w
		}
	}
	h := sha256.New()
	fmt.Fprintf(h, "%q %q %q %q %q %d %q\n", host, w.Loose, held.files, held.ignored, held.stashes, held.unpushed, content)
	if c := w.Census; c != nil {
		for _, b := range c.Branches {
			fmt.Fprintf(h, "%q %d\n", b.Name, b.Unpushed)
		}
		if c.ReflogOnly != nil {
			fmt.Fprintf(h, "%d %q\n", c.ReflogOnly.Count, c.ReflogOnly.Commits)
		}
		for _, t := range c.Trees {
			fmt.Fprintf(h, "%q %t %d %q\n", t.Path, t.Missing, t.DetachedCommits, t.InProgress)
		}
	}
	w.mark = markWord(h.Sum(nil), w.Unread != "")
	return w
}

// CopySaves holds the copies of one delete, replacement or scale until
// Save finishes the checks and parks the copies before submission. Sent takes
// the submission's own error and says where the files are.
type CopySaves struct {
	deps    LeaseDeps
	mu      sync.Mutex
	copies  []keptCopy
	records []*leaseRecord
	marks   []string
	stops   []func()
	saved   savedCopies
	err     error
}

func (s *CopySaves) ReadWith(d LeaseDeps) LeaseDeps {
	if d.MateEnabled {
		s.deps = d
		d.saves = s
	}
	return d
}

func (s *CopySaves) addStop(stop func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stops = append(s.stops, stop)
}

func (s *CopySaves) add(c keptCopy, err error, rec *leaseRecord, work unsavedWork) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = errors.Join(s.err, err)
	s.copies = append(s.copies, c)
	s.records = append(s.records, rec)
	// The second status read has no commit count.
	work.unpushed = 0
	s.marks = append(s.marks, discardMark([]copyRead{{work: work}}))
}

// savedFirst says what Save will keep of the copy on host, by Save's own plan
// over every copy read so far; "" where there is nothing to say.
func (s *CopySaves) savedFirst(host string) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	plan := make([]keptCopy, len(s.copies))
	for i, c := range s.copies {
		plan[i].host = c.host
		for _, e := range c.entries {
			entry := *e
			plan[i].entries = append(plan[i].entries, &entry)
		}
	}
	planCopies(plan)
	i := slices.IndexFunc(plan, func(c keptCopy) bool { return c.host == host })
	if i < 0 {
		return ""
	}
	left := plan[i].excess
	rest := strings.Join(left[:min(len(left), leaseGuardFileLimit)], ", ")
	if more := len(left) - leaseGuardFileLimit; more > 0 {
		rest += fmt.Sprintf(" and %d more", more)
	}
	switch {
	case len(plan[i].files) == 0 && rest == "":
		return ""
	case len(plan[i].files) == 0:
		return "zcp cannot save " + rest
	}
	words := "zcp first saves its ignored files, for up to fourteen days"
	if rest != "" {
		words += ", but only part or nothing of " + rest
	}
	return words
}

func (s *CopySaves) Save(ctx context.Context) (err error) {
	defer s.stopAll()
	defer func() {
		if err != nil {
			for i := range s.saved {
				err = withNote(err, s.saved[i].recovery())
			}
			s.saved = nil
		}
	}()
	if s.err != nil {
		return fmt.Errorf("check ignored files: %w", s.err)
	}
	if len(s.copies) == 0 {
		return nil
	}
	for _, rec := range s.records {
		if rec != nil && releaseTargetChanged(s.deps.StateDir, *rec) {
			return changedTargetRefusal(rec.alias())
		}
	}
	planCopies(s.copies)
	saves, err := saveCopies(ctx, s.deps, s.copies)
	if err != nil {
		return fmt.Errorf("keep copies: %w", err)
	}
	s.saved = saves
	next := make([]keptCopy, len(s.copies))
	var readErr error
	for i := range s.copies {
		if next[i], err = s.readAgain(ctx, i); err != nil && readErr == nil {
			readErr = err
		}
	}
	planCopies(next)
	if readErr != nil {
		return readErr
	}
	for i, c := range s.copies {
		if err := c.unchanged(ctx, s.deps, next[i]); err != nil {
			return fmt.Errorf("keep copy: %w", err)
		}
	}
	return saves.check()
}

// readAgain reads copy i after its save, right before the submission.
func (s *CopySaves) readAgain(ctx context.Context, i int) (keptCopy, error) {
	c := s.copies[i]
	if rec := s.records[i]; rec != nil && releaseTargetChanged(s.deps.StateDir, *rec) {
		return keptCopy{}, changedTargetRefusal(c.host)
	}
	ssh := atRoot{SSHExecutor: s.deps.SSH, root: c.root}
	out, err := ssh.ExecSSH(ctx, c.host, leaseUnsavedFilesCommand())
	if err != nil {
		return keptCopy{}, fmt.Errorf("cannot check ignored files again on %s", c.host)
	}
	w := parseUnsavedWork(string(out))
	next := keptCopy{host: c.host, root: c.root}
	if err := next.inspect(ctx, s.deps, w); err != nil {
		return keptCopy{}, fmt.Errorf("check saved files: %w", err)
	}
	again := copyRead{work: w}
	if discardMark([]copyRead{again}) != s.marks[i] {
		return next, fmt.Errorf("work changed on %s during the save. Stop the program that writes there, check the files and try again", c.host)
	}
	return next, nil
}

// Sent takes the submission's error, nil for an accepted one, and says where the
// saved files are, in the error when there is one. An accepted call can still
// fail in Zerops, so no older save makes room for it: the next return does that.
func (s *CopySaves) Sent(err error) (string, error) {
	var notes []string
	for i := range s.saved {
		note := s.saved[i].recovery()
		if err == nil {
			note = s.saved[i].note
		}
		if note != "" {
			notes = append(notes, note)
		}
	}
	note := strings.Join(notes, " ")
	return note, withNote(err, note)
}

// Close parks what a call that never saved had woken.
func (s *CopySaves) Close() { s.stopAll() }

func (s *CopySaves) stopAll() {
	for _, stop := range s.stops {
		stop()
	}
	s.stops = nil
}
