// Tests for: ops/lease_checkout.go, ops/lease_sync.go, ops/hq_main_sync.go —
// what stands only in a copy stays there (docs/spec-workflows.md §8 DP-4, DP-24).

package ops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops/git"
)

// alikeBlocks is a file of two blocks whose lines around the limit are the same.
func alikeBlocks(first, second string) string {
	block := func(name, limit string) string {
		return name + "\n\n\nopen\nread\ncheck\nlimit = " + limit + "\nwrite\nclose\ndone\n\n\n"
	}
	return block("billing", first) + block("shipping", second)
}

// witness: internal/ops/lease_checkout.go | && cmp -s \"$tmp/merged\" \"$tmp/main\" → && true
// witness: internal/ops/lease_checkout.go | D) [ -z \"$at\" ] || exit 0; continue → D) continue
func TestLeaseReleaseGuard_LPSquashPlace_OnlyTheChangeInItsPlaceIsHeld(t *testing.T) {
	t.Parallel()
	put := func(file, body string) func(*testing.T, string) {
		return func(t *testing.T, dir string) { t.Helper(); putOwn(t, dir, file, body) }
	}
	remove := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.Remove(filepath.Join(dir, "limits")); err != nil {
			t.Fatal(err)
		}
	}
	move := func(second string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			t.Helper()
			remove(t, dir)
			putOwn(t, dir, "conf/limits", alikeBlocks("1", second))
		}
	}
	for name, tt := range map[string]struct {
		own  func(*testing.T, string)
		main []func(*testing.T, string)
		held bool
	}{
		"main changed the like lines of another block":   {put("limits", alikeBlocks("1", "2")), []func(*testing.T, string){put("limits", alikeBlocks("2", "1"))}, false},
		"main holds the change":                          {put("limits", alikeBlocks("1", "2")), []func(*testing.T, string){put("limits", alikeBlocks("1", "2"))}, true},
		"main went on elsewhere in the file":             {put("limits", alikeBlocks("1", "2")), []func(*testing.T, string){put("limits", alikeBlocks("1", "2")), put("limits", alikeBlocks("9", "2"))}, true},
		"main changed the lines again":                   {put("limits", alikeBlocks("1", "2")), []func(*testing.T, string){put("limits", alikeBlocks("1", "2")), put("limits", alikeBlocks("1", "3"))}, false},
		"main lacks a new file":                          {put("new.txt", "new\n"), []func(*testing.T, string){put("other.txt", "new\n")}, false},
		"main holds another version of a new file":       {put("new.txt", "new\n"), []func(*testing.T, string){put("new.txt", "other\n")}, false},
		"main holds a new file with a quote in its name": {put("a\"b.txt", "new\n"), []func(*testing.T, string){put("c.txt", "new\n")}, false},
		"main holds the removal":                         {remove, []func(*testing.T, string){remove}, true},
		"main lacks the removal":                         {remove, []func(*testing.T, string){put("other.txt", "new\n")}, false},
		"main holds the move and went on":                {move("2"), []func(*testing.T, string){move("2"), put("conf/limits", alikeBlocks("9", "2"))}, true},
		"main lacks the move":                            {move("1"), []func(*testing.T, string){put("other.txt", "new\n")}, false},
		"main holds a changed binary":                    {put("logo", "\x00two"), []func(*testing.T, string){put("logo", "\x00two")}, true},
		"main holds another binary":                      {put("logo", "\x00two"), []func(*testing.T, string){put("logo", "\x00three")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			deps, rec, work := guardFixture(t)
			land := filepath.Join(t.TempDir(), "land")
			gitIn(t, work, "clone", "-q", "-b", "main", gitIn(t, work, "remote", "get-url", "origin"), land)
			commit := func(dir, what string, change func(*testing.T, string)) {
				change(t, dir)
				gitIn(t, dir, "add", "-A")
				gitIn(t, dir, "commit", "-q", "-m", what)
			}
			commit(land, "start", func(t *testing.T, dir string) {
				t.Helper()
				putOwn(t, dir, "limits", alikeBlocks("1", "1"))
				putOwn(t, dir, "logo", "\x00one")
			})
			gitIn(t, land, "push", "-q", "origin", "main")
			gitIn(t, work, "fetch", "-q", "origin")
			gitIn(t, work, "checkout", "-q", "-B", "next", "--no-track", "origin/main")
			commit(work, "own", tt.own)
			for _, change := range tt.main {
				commit(land, "landed", change)
			}
			gitIn(t, land, "push", "-q", "origin", "main")

			_, err := guardLeaseRelease(context.Background(), deps, rec)
			if tt.held && err != nil {
				t.Errorf("guard = %v, want released", err)
			}
			if !tt.held && (err == nil || !strings.Contains(err.Error(), "1 commit(s)")) {
				t.Errorf("guard = %v, want a refusal naming 1 commit", err)
			}
		})
	}
}

// witness: internal/ops/lease_checkout.go | " --branches --tags $heads --not " → " --branches $heads --not "
// witness: internal/ops/lease_checkout.go | rev-list --no-walk --branches --tags $copies → rev-list --no-walk --branches $copies
// witness: internal/ops/lease_checkout.go | "+refs/tags/*:refs/remotes/" → "+refs/none/*:refs/remotes/"
func TestLeaseReleaseGuard_LPTagged_ACommitOnlyATagHoldsIsWork(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		tag  []string
		push bool
	}{
		"a light tag":            {[]string{"tag", "keep"}, false},
		"an annotated tag":       {[]string{"tag", "-a", "-m", "keep", "keep"}, false},
		"a tag origin holds too": {[]string{"tag", "keep"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			deps, rec, work := guardFixture(t)
			gitIn(t, work, "checkout", "-q", "--detach")
			guardCommit(t, work, "tagged")
			gitIn(t, work, tt.tag...)
			gitIn(t, work, "checkout", "-q", "next")
			// A tag may also name a file.
			gitIn(t, work, "tag", "a-file", "HEAD:one")
			if tt.push {
				gitIn(t, work, "push", "-q", "origin", "keep")
			}
			_, err := guardLeaseRelease(context.Background(), deps, rec)
			if tt.push && err != nil {
				t.Errorf("guard = %v, want released", err)
			}
			if !tt.push && (err == nil || !strings.Contains(err.Error(), "1 commit(s)")) {
				t.Errorf("guard = %v, want a refusal naming 1 commit", err)
			}
		})
	}
}

// witness: internal/ops/lease_checkout.go | { [ -z "$known" ] || → { true ||
func TestLeaseReleaseGuard_LPTagGone_ATagOriginDroppedSavesNothing(t *testing.T) {
	t.Parallel()
	deps, rec, work := guardFixture(t)
	gitIn(t, work, "checkout", "-q", "--detach")
	guardCommit(t, work, "tagged")
	gitIn(t, work, "tag", "keep")
	gitIn(t, work, "checkout", "-q", "next")
	gitIn(t, work, "push", "-q", "origin", "keep")
	if _, err := guardLeaseRelease(context.Background(), deps, rec); err != nil {
		t.Fatalf("guard while origin holds the tag = %v, want released", err)
	}
	gitIn(t, work, "branch", "kept", "keep")
	gitIn(t, work, "push", "-q", "origin", ":refs/tags/keep")
	if _, err := guardLeaseRelease(context.Background(), deps, rec); err == nil || !strings.Contains(err.Error(), "1 commit(s)") {
		t.Errorf("guard after origin dropped the tag = %v, want a refusal naming 1 commit", err)
	}
}

// witness: internal/ops/lease_sync.go | `if [ -n "$lost" ]; → `if false;
// witness: internal/ops/git/own_secrets.go | != \"$(git rev-parse \"$t:$f\")\" → != x
func TestLeaseSync_LPSyncIgnored_AnIgnoredFileStopsTheFastForward(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		pushed, own, body string
		named             string // "" = fast-forwarded
	}{
		"another version":             {"uploads/logo", "uploads/logo", "own", "uploads/logo"},
		"the same version":            {"uploads/logo", "uploads/logo", "pushed", ""},
		"beside the pushed file":      {"uploads/logo", "uploads/photo", "own", ""},
		"in a folder the push fills":  {"uploads", "uploads/a/logo", "own", "uploads/a/logo"},
		"where the push has a folder": {"uploads/a/logo", "uploads", "own", "uploads"},
		"a name with a quote":         {"uploads/a\"b", "uploads/a\"b", "own", "uploads/a\"b"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sc := newSyncClones(t)
			web := sc.dirs["webpool-7"]
			putOwn(t, web, ".git/info/exclude", "uploads\n")
			putOwn(t, web, tt.own, tt.body)
			putOwn(t, web, "package-lock.json", "web's own")
			putOwn(t, sc.dirs["hqpool-3"], tt.pushed, "pushed")
			c1 := sc.commit(t, "hqpool-3", "package-lock.json", "pushed")

			m := syncMemberOf(t, sc.syncFromHQ(t), "webpool-7")
			if tt.named == "" {
				if m.Outcome != LeaseSyncFastForwarded || sc.head(t, "webpool-7") != c1 {
					t.Errorf("webpool-7 = %+v, want fast-forwarded", m)
				}
				assertLabFiles(t, web, map[string]string{tt.own: tt.body})
				return
			}
			if m.Outcome != LeaseSyncLocalChangesInTheWay || !strings.Contains(m.Note, tt.named) || sc.head(t, "webpool-7") != sc.mainSHA {
				t.Errorf("webpool-7 = %+v, want it left as it was, naming %s", m, tt.named)
			}
			assertLabFiles(t, web, map[string]string{tt.own: tt.body, "package-lock.json": "web's own"})
		})
	}
}

// witness: internal/ops/hq_main_sync.go | [ -z "$own$lost" ] → [ -z "$own" ]
func TestMainSync_LPSeedIgnored_AnIgnoredFileIsNotOverwritten(t *testing.T) {
	t.Parallel()
	pair := baseLabOn(t, landedBase, func(t *testing.T, dir string) {
		t.Helper()
		zcpSeedMain(t, dir)
		runGit(t, dir, "checkout", "-q", "main")
		putOwn(t, dir, ".git/info/exclude", "app.js\n")
		writeLabFile(t, filepath.Join(dir, "app.js"), "the person's own\n")
	})
	out, err := exec.CommandContext(t.Context(), "sh", "-c", BuildMainSyncCommand(pair, runGit(t, pair, "remote", "get-url", "origin"))).CombinedOutput() //nolint:gosec // zcp's own command over test paths
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if state, _ := MainSync(string(out)); state != MainSeedInTheWay {
		t.Errorf("MainSync = %q, want %q: %s", state, MainSeedInTheWay, out)
	}
	if named := git.ParseOwnSecrets(string(out)); len(named) != 1 || named[0] != "app.js" {
		t.Errorf("named %q, want app.js", named)
	}
	assertLabFiles(t, pair, map[string]string{"app.js": "the person's own\n"})
}
