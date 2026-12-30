package ops

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
)

// LeaseDiscard is a release that gives up unsaved work: Asked is force=true,
// Named the mark of the work a refusal named before.
type LeaseDiscard struct {
	Asked bool
	Named string
}

// UnreadMark is the discard mark of a copy zcp could read nothing of.
const UnreadMark = "unread"

// copyRead is what one read of a copy found. content is what the work's paths
// hold (workContent); err says the read is not complete.
type copyRead struct {
	rec     leaseRecord
	work    unsavedWork
	content string
	err     error
}

// discardMark names what copies hold right now: another file, a file saved
// again, one more commit and another lease each make another mark. A read cut
// short says so in the mark, and what it did find still counts: a copy that
// can be read later never matches the mark of one that could not. It shows
// that zcp named the work, not that a person agreed to lose it.
func discardMark(copies []copyRead) string {
	var held []copyRead
	unread := false
	for _, c := range copies {
		if c.err != nil || c.work.any() {
			held = append(held, c)
		}
		unread = unread || c.err != nil
	}
	if len(copies) == 1 && unread && !copies[0].work.any() {
		return UnreadMark
	}
	slices.SortFunc(held, func(a, b copyRead) int { return cmp.Compare(a.rec.alias(), b.rec.alias()) })
	h := sha256.New()
	for _, c := range held {
		w := c.work
		fmt.Fprintf(h, "%q %q %t %q %q %q %d %q\n", c.rec.alias(), c.rec.AcquiredAt, c.err != nil,
			slices.Sorted(slices.Values(w.files)), slices.Sorted(slices.Values(w.ignored)), w.stashes, w.unpushed, c.content)
	}
	return markWord(h.Sum(nil), unread)
}

func markWord(sum []byte, unread bool) string {
	word := fmt.Sprintf("%x", sum[:6])
	if unread {
		return UnreadMark + "-" + word
	}
	return word
}

// decide answers a release whose reads found copies: nil releases them.
// refusal is why their work holds the release back, nil when nothing does.
// Work goes only by the mark of what is there now, so a refusal always carries
// that mark. call is the release to repeat, "" for a copy that call never
// releases.
func (d LeaseDiscard) decide(copies []copyRead, call string, refusal error) error {
	if refusal == nil || call == "" || len(copies) == 0 {
		return refusal
	}
	mark := discardMark(copies)
	if d.Asked && d.Named == mark {
		return nil
	}
	var pe *platform.PlatformError
	if !errors.As(refusal, &pe) {
		return refusal
	}
	out := *pe
	if d.Named != "" && d.Named != mark {
		out.Message = strings.TrimSuffix(out.Message, ".") + ". The work changed since the discard mark was given. If a running program keeps writing these files, stop it first"
	}
	say := "Tell the person what would be lost"
	if slices.ContainsFunc(copies, func(c copyRead) bool { return c.err != nil }) {
		say = "Tell the person what is named here and that zcp could not read everything"
	}
	out.Suggestion = strings.TrimSuffix(out.Suggestion, ".")
	if out.Suggestion != "" {
		out.Suggestion += ". "
	}
	out.Suggestion += say + ". Only if they agree to lose it: " + call + " force=true discard=" + mark
	return &out
}

// releaseTargetChanged is whether rec's alias names another lease by now: a
// release can wait for another release, and the pool gives the number out again.
func releaseTargetChanged(stateDir string, rec leaseRecord) bool {
	current, found, err := readLeaseRecord(stateDir, rec.alias())
	return err != nil || !found || current.AcquiredAt != rec.AcquiredAt || current.Lease != rec.Lease || current.ContainerID != rec.ContainerID
}

// replacedLeaseLost is why rec, whose alias names another lease by now, is no
// longer this Mate's, "" while the orchestrator does not say so.
func replacedLeaseLost(ctx context.Context, d LeaseDeps, rec leaseRecord) string {
	if verdict := readLeaseOwnership(ctx, d, rec); verdict.own.lost() {
		return verdict.why
	}
	return ""
}

func changedTargetRefusal(alias string) error {
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		"Nothing was released. The lease record for "+alias+" changed or could not be read",
		"Check zerops_lease action=status before releasing a copy")
}

// readWork is the release guard's read of m: its work and what of it zcp can
// save. m.err says the read is not complete. readLoss adds what a refusal says.
func (m *releaseMember) readWork(ctx context.Context, d LeaseDeps) leaseGuardResult {
	var guard leaseGuardResult
	guard, m.work, m.err = inspectUnsavedWork(ctx, d, m.rec)
	m.held, m.content = LeaseUnsavedWork{}, ""
	if guard.lost != "" {
		m.work = unsavedWork{}
		return guard
	}
	guard.keep = keptCopy{host: m.rec.alias(), root: LeaseWorkDir, repo: recordRepo(m.rec), branch: recordBranch(m.rec), acquired: m.rec.AcquiredAt}
	guard.keepErr = guard.keep.inspect(ctx, d, m.work)
	return guard
}

// The group budget decides which entries still need a discard mark.
func finishReleaseReads(ctx context.Context, d LeaseDeps, members []*releaseMember) []keptCopy {
	copies := make([]keptCopy, len(members))
	for i, m := range members {
		copies[i] = m.guard.keep
	}
	planCopies(copies)
	for i, m := range members {
		m.guard.keep = copies[i]
		if d.MateEnabled {
			m.work.ignored = copies[i].excess
		}
	}
	runMembers(members, func(m *releaseMember) { m.readLoss(ctx, d) })
	return copies
}

func (m *releaseMember) readLoss(ctx context.Context, d LeaseDeps) {
	if !m.work.any() {
		return
	}
	m.held = unsavedWorkOf(ctx, d, m.rec.alias(), m.work)
	if m.err != nil && m.work.unpushed > 0 {
		commits := slices.DeleteFunc(slices.Clone(m.held.Commits), func(s string) bool { return strings.HasPrefix(s, "stash@{") })
		if len(commits) > 0 {
			m.err = withNote(m.err, "the checkout lists "+strings.Join(commits, ", "))
		}
	}
	content, err := workContent(ctx, d.SSH, m.rec.alias(), m.work)
	m.content = content
	if err != nil && m.err == nil {
		m.err = withNote(m.refusal(d), "zcp could not read what it contains ("+sshFailureText(err)+")")
	}
}

func (m *releaseMember) copyRead() copyRead {
	return copyRead{rec: m.rec, work: m.work, content: m.content, err: m.err}
}

func (m *releaseMember) refusal(d LeaseDeps) error {
	if m.err != nil {
		return m.err
	}
	if !m.work.any() {
		return nil
	}
	return unsavedWorkRefusal(m.rec.alias(), m.work, IsHQRemote(m.rec.Repo, d.hqAddress()), m.held.Commits...)
}

func singleDiscardCall(rec leaseRecord) string {
	if rec.HolderID != "" {
		return ""
	}
	return rec.releaseCall()
}

func guardRelease(ctx context.Context, d LeaseDeps, rec leaseRecord, discard LeaseDiscard) (leaseGuardResult, []LeaseUnsavedWork, error) {
	m := releaseMember{rec: rec}
	m.guard = m.readWork(ctx, d)
	if m.guard.lost != "" || m.guard.keepErr != nil {
		return m.guard, nil, m.guard.keepErr
	}
	finishReleaseReads(ctx, d, []*releaseMember{&m})
	var held []LeaseUnsavedWork
	if m.held.Alias != "" && m.err == nil {
		held = []LeaseUnsavedWork{m.held}
	}
	return m.guard, held, discard.decide([]copyRead{m.copyRead()}, singleDiscardCall(rec), m.refusal(d))
}
