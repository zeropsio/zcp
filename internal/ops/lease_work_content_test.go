package ops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// LP-DISCARD-CONTENT: the mark is of what the files hold, so a change the list of
// names does not show asks again. A real shell and a real git read them.
// witness: internal/ops/lease_work_content.go | [ $# = 0 ] || git hash-object --no-filters -- "$@" → :
// witness: internal/ops/lease_work_content.go | commands = append(commands, leaseUnsavedCommits("rev-list")) → _ = leaseUnsavedCommits
// witness: internal/ops/lease_work_content.go | elif [ -d "$p" ]; then folder "$p" → elif [ -d "$p" ]; then :
// witness: internal/ops/lease_work_content.go | contentCommands(w.ignoredPaths(), ignoredContent) → contentCommands(nil, ignoredContent)
// witness: internal/ops/lease_work_content.go | diff --cached --raw --no-abbrev → diff --cached --name-only
// witness: internal/ops/lease_work_content.go | eachCheckout(shellQuote(LeaseWorkDir), stagedContent) → "tree="+shellQuote(LeaseWorkDir)+stagedContent
func TestLeaseRelease_LPDiscardContent_ASaveUnderTheSameNamesAsksAgain(t *testing.T) {
	t.Parallel()
	deps, rec, work := guardFixture(t)
	guardCommit(t, work, "read me.txt")
	gitIn(t, work, "push", "-q", "origin", "HEAD")
	if err := os.WriteFile(filepath.Join(work, ".git", "info", "exclude"), []byte("/dev.db\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mark := func() string {
		t.Helper()
		_, _, err := guardRelease(t.Context(), deps, rec, LeaseDiscard{Asked: true})
		word := refusedMark(err)
		if word == "" || strings.HasPrefix(word, UnreadMark) {
			t.Fatalf("guard = %v, want the work named with a mark", err)
		}
		return word
	}
	put := func(name, content string) func() {
		return func() { putIn(t, work, name, content) }
	}
	linked := filepath.Join(t.TempDir(), "linked")
	gitIn(t, work, "worktree", "add", "-q", "--detach", linked)
	// The file on disk reads the same before and after.
	stage := func(tree, content string) func() {
		return func() {
			putIn(t, tree, "read me.txt", content)
			gitIn(t, tree, "add", "read me.txt")
			putIn(t, tree, "read me.txt", "on disk")
		}
	}
	put("read me.txt", "two")()
	last := mark()
	if again := mark(); again != last {
		t.Fatalf("two reads of the same work: %s, %s", last, again)
	}
	for _, change := range []struct {
		name string
		make func()
	}{
		{"the changed file saved again", put("read me.txt", "three")},
		{"a new folder", put("new/a.txt", "a")},
		{"a file in that folder saved again", put("new/a.txt", "a longer one")},
		{"an ignored file", put("dev.db", "rows")},
		{"the ignored file written again", put("dev.db", "more rows")},
		{"a commit", func() { guardCommit(t, work, "third.txt") }},
		{"the commit written anew", func() { gitIn(t, work, "commit", "-q", "--amend", "-m", "second, again") }},
		{"a version staged that differs from the file", stage(work, "staged")},
		{"another version staged, the file as it was", stage(work, "staged anew")},
		{"a version staged in a linked checkout", stage(linked, "staged")},
		{"another version staged there", stage(linked, "staged anew")},
		{"a staged version whose file is gone", func() {
			if err := os.Remove(filepath.Join(work, "read me.txt")); err != nil {
				t.Fatal(err)
			}
		}},
		{"another version staged, the file still gone", func() {
			stage(work, "staged last")()
			if err := os.Remove(filepath.Join(work, "read me.txt")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		change.make()
		next := mark()
		if next == last {
			t.Errorf("%s: the old mark still covers it", change.name)
		}
		if _, _, err := guardRelease(t.Context(), deps, rec, LeaseDiscard{Asked: true, Named: last}); err == nil || !strings.Contains(err.Error(), "changed since") {
			t.Errorf("%s: release by the old mark = %v, want it refused", change.name, err)
		}
		last = next
	}
	if _, _, err := guardRelease(t.Context(), deps, rec, LeaseDiscard{Asked: true, Named: last}); err != nil {
		t.Errorf("release by the present mark = %v", err)
	}
}

// LR-DEV-WORK: a dev service's folder is read the same way, wherever its
// code stands, and a branch gone from origin no longer keeps its commits.
// witness: internal/ops/copy_work.go | if _, err := fetch.ExecSSH(ctx, host, leaseGuardFetchCommand()); err != nil { → if _, err := fetch, error(nil); err != nil {
// witness: internal/ops/copy_work.go | held.files = append(held.files, "?? "+name) → _ = name
// witness: internal/ops/lease_work_content.go | commands = append(commands, unsavedTags) → _ = unsavedTags
// witness: internal/ops/lease_checkout.go | fetch -q --prune origin --no-tags → fetch -q --prune origin
// witness: internal/ops/lease_checkout.go |  --refmap= " + shellQuote("+refs/heads/*:refs/remotes/origin/*") → "
// witness: internal/ops/lease_checkout.go | --prune --no-tags --refmap= origin → --prune --no-tags origin
func TestReadDevWork_LRDevWork_NamesWhatOnlyTheServiceHolds(t *testing.T) {
	t.Parallel()
	deps, _, work := guardFixture(t)
	guardCommit(t, work, "a.txt")
	gitIn(t, work, "push", "-q", "origin", "HEAD:side")
	read := func() DevWork { return ReadDevWork(t.Context(), deps, "svc-dev", "dev", work) }
	before := read()
	if before.Unread != "" || before.Census == nil {
		t.Fatalf("read = %+v, want a whole one", before)
	}
	gitIn(t, work, "push", "-q", "origin", ":side")
	gitIn(t, work, "update-ref", "refs/remotes/origin/side", "HEAD")
	gone := read()
	if len(gone.Census.Branches) == 0 || gone.Census.Branches[0].Unpushed == 0 {
		t.Errorf("commits of a branch deleted on origin read as saved: %+v", gone.Census)
	}
	putIn(t, work, "b.txt", "one")
	first := read().Mark(true)
	putIn(t, work, "b.txt", "two")
	if second := read().Mark(true); first == "" || first == second {
		t.Errorf("a file saved again keeps the mark %q", first)
	}

	held := read().Mark(true)
	gitIn(t, gitIn(t, work, "remote", "get-url", "origin"), "tag", "released", "main")
	if again := read().Mark(true); again != held {
		t.Errorf("a tag put on origin changes the mark: %s, %s", held, again)
	}

	gitIn(t, work, "checkout", "-q", "--detach")
	guardCommit(t, work, "tagged.txt")
	gitIn(t, work, "tag", "v1")
	gitIn(t, work, "checkout", "-q", "next")
	gitIn(t, work, "config", "fetch.pruneTags", "true")
	gitIn(t, work, "config", "--add", "remote.origin.fetch", "+refs/tags/*:refs/tags/*")
	if tags := read().Census.Tags; len(tags) != 1 || tags[0].Name != "v1" {
		t.Errorf("tags = %+v, want v1, whose commit no branch holds", tags)
	}
	tagged := read().Mark(true)
	gitIn(t, work, "checkout", "-q", "v1")
	gitIn(t, work, "commit", "-q", "--amend", "-m", "tagged anew")
	gitIn(t, work, "tag", "-f", "v1")
	gitIn(t, work, "checkout", "-q", "next")
	if moved := read().Mark(true); tagged == "" || moved == tagged {
		t.Errorf("a tag moved to another commit keeps the mark %q", tagged)
	}
	moved := read().Mark(true)
	gitIn(t, work, "tag", "-f", "-a", "-m", "what v1 brings", "v1", "v1^{}")
	if again := read().Mark(true); again == moved {
		t.Errorf("a tag written anew on the same commit keeps the mark %q", moved)
	}
	gitIn(t, work, "push", "-q", "origin", "v1")
	if tags := read().Census.Tags; len(tags) != 0 {
		t.Errorf("tags = %+v, want none: origin has v1", tags)
	}

	// A branch another remote had when it was last fetched saves nothing, nor
	// does another commit origin has under the tag's name.
	gitIn(t, gitIn(t, work, "remote", "get-url", "origin"), "tag", "v2", "main")
	gitIn(t, work, "checkout", "-q", "v1")
	guardCommit(t, work, "upstream.txt")
	gitIn(t, work, "tag", "v2")
	gitIn(t, work, "update-ref", "refs/remotes/upstream/side", "HEAD")
	gitIn(t, work, "checkout", "-q", "next")
	if tags := read().Census.Tags; len(tags) != 1 || tags[0].Name != "v2" {
		t.Errorf("tags = %+v, want v2, which no branch of origin holds", tags)
	}

	loose := t.TempDir()
	if w := ReadDevWork(t.Context(), deps, "svc-dev", "dev", loose); w.Unread != "" || len(w.Loose) != 0 {
		t.Errorf("an empty folder = %+v, want nothing", w)
	}
	putIn(t, loose, "notes.txt", "one")
	one := ReadDevWork(t.Context(), deps, "svc-dev", "dev", loose)
	putIn(t, loose, "notes.txt", "two")
	two := ReadDevWork(t.Context(), deps, "svc-dev", "dev", loose)
	if len(one.Loose) != 1 || one.Unread != "" || one.Mark(true) == two.Mark(true) {
		t.Errorf("a folder with no repository = %+v then %+v, want its file named and each save another mark", one, two)
	}
}
