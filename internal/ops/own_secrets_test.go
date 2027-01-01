// Tests for: ops/git/own_secrets.go at zcp's own switches: a lease's sync and
// its checkout (docs/spec-workflows.md §8 DP-6, DP-24).

package ops

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/topology"
)

// putOwn writes a file, with its folders, into the checkout at dir.
func putOwn(t *testing.T, dir, file, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o755); err != nil {
		t.Fatal(err)
	}
	writeLabFile(t, filepath.Join(dir, file), body)
}

// witness: internal/ops/lease_sync.go | git.UncommittedCommand(shellQuote(LeaseWorkDir)) → leaseCheckoutFilesCommand()
func TestLeaseSync_LPSyncKey_AnUntrackedKeyStaysBesideTheCommit(t *testing.T) {
	t.Parallel()
	sc := newSyncClones(t)
	const source = "hqpool-3"
	head := sc.commit(t, source, "app.txt", "change")
	putOwn(t, sc.dirs[source], "server.key", "local")
	sc.syncFromHQ(t)
	if got := sc.originHas(t); got != head {
		t.Errorf("origin has %q, want %q", got, head)
	}
	assertLabFiles(t, sc.dirs[source], map[string]string{"server.key": "local"})
}

// witness: internal/ops/lease_sync.go | `if [ -n "$own" ]; → `if false;
// witness: internal/ops/lease_sync.go | git.OwnSecretsRead("$h", "$t") → git.OwnSecretsRead("", "$t")
// witness: internal/ops/git/own_secrets.go | [ \"$(git hash-object -- \"$f\" 2>/dev/null)\" != \"$o\" ] → true
// witness: internal/ops/git/own_secrets.go | [ \"${e#* blob }\" != \"$e\" ] → false
// witness: internal/ops/git/own_secrets.go | [ \"$p\" != \"$f\" ] && [ \"${e#* tree }\" → [ \"${e#* tree }\"
func TestLeaseSync_LPSyncOwn_AnOwnSecretFileStopsTheFastForward(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		pushed, own, body string
		stops             bool
		removed           string // tracked in both copies until this one took it out
		module            bool   // pushed is a submodule
	}{
		"another version":                       {pushed: ".env", own: ".env", body: "OWN=1\n", stops: true},
		"the same version":                      {pushed: ".env", own: ".env", body: "PUSHED=1\n"},
		"in a folder git reads as a glob":       {pushed: "app/[id]/.env", own: "app/[id]/.env", body: "OWN=1\n", stops: true},
		"a file where the push has a folder":    {pushed: ".env/dev", own: ".env", body: "OWN=1\n", stops: true},
		"a folder where the push has a file":    {pushed: ".env", own: ".env/dev", body: "OWN=1\n", stops: true},
		"in a folder where the push has a file": {pushed: "config", own: "config/.env", body: "OWN=1\n", stops: true},
		"a submodule in its place":              {pushed: ".env", own: ".env", body: "OWN=1\n", module: true, stops: true},
		"in a folder that took a file's place":  {pushed: "main.ts", own: "config/.env", body: "OWN=1\n", removed: "config"},
		"in a folder with a $ in its name":      {pushed: "routes/$orgId/.env", own: "routes/$orgId/.env", body: "OWN=1\n", stops: true},
		"beside the pushed one":                 {pushed: "api/.env", own: ".env", body: "OWN=1\n"},
		"taken out of git, a push beside it":    {pushed: "main.ts", own: ".env", body: "OWN=1\n", removed: ".env"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sc := newSyncClones(t)
			web, hq := sc.dirs["webpool-7"], sc.dirs["hqpool-3"]
			if tt.removed != "" {
				putOwn(t, hq, tt.removed, "PUSHED=1\n")
				gitIn(t, hq, "add", "-f", tt.removed)
				gitIn(t, hq, "commit", "-q", "-m", "tracked")
				sc.syncFromHQ(t)
				gitIn(t, web, "rm", "-q", tt.removed)
			}
			putOwn(t, web, tt.own, tt.body)
			if tt.module {
				gitIn(t, hq, "update-index", "--add", "--cacheinfo", "160000,"+sc.mainSHA+","+tt.pushed)
				if err := os.Mkdir(filepath.Join(hq, tt.pushed), 0o755); err != nil {
					t.Fatal(err)
				}
			} else {
				putOwn(t, hq, tt.pushed, "PUSHED=1\n")
				gitIn(t, hq, "add", "-f", tt.pushed)
			}
			gitIn(t, hq, "commit", "-q", "-m", "settings")

			m := syncMemberOf(t, sc.syncFromHQ(t), "webpool-7")
			assertLabFiles(t, web, map[string]string{tt.own: tt.body})
			if !tt.stops {
				if m.Outcome != LeaseSyncFastForwarded {
					t.Errorf("webpool-7 = %+v, want it fast-forwarded", m)
				}
				return
			}
			if m.Outcome != LeaseSyncLocalChangesInTheWay || sc.head(t, "webpool-7") != sc.mainSHA {
				t.Errorf("webpool-7 = %+v (HEAD %s), want it left at %s", m, sc.head(t, "webpool-7"), sc.mainSHA)
			}
			for _, want := range []string{topology.KeepOutFiles("webpool-7", LeaseWorkDir, []string{tt.own}), LeaseSyncCall("hqpool-3")} {
				if !strings.Contains(m.Note, want) {
					t.Errorf("note %q lacks %q", m.Note, want)
				}
			}
		})
	}
}

// The advice, run by a shell, hands cp and rm the very file of the checkout.
//
// witness: internal/topology/lease_activity.go | strings.TrimPrefix(dir, CodeMountRoot), f) → f)
func TestKeepOutFiles_LPKeepOutFile_TheCommandTakesTheNamedFile(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct{ dir, file, want string }{
		"at the root":                 {dir: "/var/www", file: ".env", want: ".env"},
		"in a checkout of the volume": {dir: "/var/www/ws", file: ".env", want: "ws/.env"},
		"with a dollar and a quote":   {dir: "/var/www", file: "routes/$orgId/it's/.env", want: "routes/$orgId/it's/.env"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			putOwn(t, root, "appdev/keep", "")
			_, cmd, _ := strings.Cut(topology.KeepOutFiles("appdev", tt.dir, []string{tt.file}), "`")
			cmd, _, _ = strings.Cut(cmd, "`")
			out, err := exec.CommandContext(t.Context(), "sh", "-c", //nolint:gosec // zcp's own command over test paths
				"cp() { printf 'cp %s\\n' \"$5\"; }; rm() { printf 'rm %s\\n' \"$2\"; }; "+strings.ReplaceAll(cmd, topology.CodeMountRoot, root)).CombinedOutput()
			if want := "cp " + tt.want + "\nrm " + tt.want + "\n"; err != nil || string(out) != want {
				t.Errorf("the command moves %q (%v), want %q", out, err, want)
			}
		})
	}
}

// ownEnvOrigin is originWithBranches with a `main` that ignores .env and three
// branches: one and two track a .env of their own, plain does not.
func ownEnvOrigin(t *testing.T) (origin string, heads map[string]string) {
	t.Helper()
	origin, _, _ = originWithBranches(t)
	work := t.TempDir()
	gitIn(t, work, "clone", "-q", "-b", "main", origin, ".")
	putOwn(t, work, ".gitignore", ".env\n")
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "-q", "-m", "ignore")
	heads = map[string]string{}
	for _, branch := range []string{"one", "plain"} {
		gitIn(t, work, "checkout", "-q", "-B", branch, "main")
		putOwn(t, work, branch+".txt", branch)
		if branch == "one" {
			putOwn(t, work, ".env", "PUSHED=1\n")
			gitIn(t, work, "add", "-f", ".env")
		}
		gitIn(t, work, "add", "-A")
		gitIn(t, work, "commit", "-q", "-m", branch)
		heads[branch] = gitIn(t, work, "rev-parse", "HEAD")
	}
	gitIn(t, work, "push", "-q", "origin", "main", "one", "plain")
	return origin, heads
}

// witness: internal/ops/lease_checkout.go | git.OwnIgnoredRead("HEAD", `"$target"`, "") → git.OwnIgnoredRead(`"$target"`, `"$target"`, "")
func TestLeaseCheckout_LPResumeIgnored_AnIgnoredFileSurvivesTheSwitch(t *testing.T) {
	t.Parallel()
	origin, _, feat := originWithBranches(t)
	for name, tt := range map[string]struct {
		branch, from, file, body string
		rec                      leaseRecord
		warm, stops              bool
	}{
		"existing branch":          {branch: "feat", file: "feat.txt", body: "local", stops: true},
		"new branch":               {branch: "new", from: "feat", file: "feat.txt/upload", body: "local", stops: true},
		"merge source":             {branch: "new", rec: leaseRecord{Combine: []leaseStartHead{{Branch: "feat", Head: feat}}}, file: "feat.txt", body: "local", stops: true},
		"same content":             {branch: "feat", file: "feat.txt", body: "f"},
		"beside the incoming file": {branch: "feat", file: "other.txt", body: "local"},
		"warm clone":               {branch: "feat", file: "feat.txt", body: "image", warm: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			work := t.TempDir()
			runCheckout(t, work, origin, "main")
			gitIn(t, work, "checkout", "-q", "--detach")
			gitIn(t, work, "branch", "-q", "-D", "main")
			putOwn(t, work, ".git/info/exclude", "*.txt\n")
			putOwn(t, work, tt.file, tt.body)
			if tt.warm {
				putOwn(t, work, ".git/"+leaseWarmStateFile, "repo "+leaseWarmRepoKey(origin)+"\ndone\n")
			}

			command := leaseResumeCommandFrom(work, origin, tt.branch, "", tt.from, "", "", tt.rec, false)
			cmd := exec.CommandContext(t.Context(), "sh", "-c", command)
			cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
			out, err := cmd.CombinedOutput()
			if !tt.warm {
				assertLabFiles(t, work, map[string]string{tt.file: tt.body})
			}
			if tt.stops {
				if exitStatus(err) != leaseOwnFileExit || !strings.Contains(string(out), tt.file) || gitIn(t, work, "for-each-ref", "refs/heads") != "" {
					t.Errorf("resume = %v, want exit %d naming %s and no branch: %s", err, leaseOwnFileExit, tt.file, out)
				}
			} else if err != nil || gitIn(t, work, "symbolic-ref", "--short", "HEAD") != tt.branch {
				t.Errorf("resume = %v, want branch %s: %s", err, tt.branch, out)
			}
		})
	}
}

// witness: internal/ops/lease_checkout.go | own := keepOwn( → own := "true "+keepOwn("HEAD")[:0]+keepOwn(
// witness: internal/ops/lease_checkout.go | 2>&1 || mine=1 → 2>&1 || mine=
// witness: internal/ops/lease_checkout.go | || ! git rev-parse -q --verify HEAD >/dev/null 2>&1 || mine=1 → || mine=1
// witness: internal/ops/lease_checkout.go | "{ mine=; [ → "mine=; { [
func TestLeaseCheckout_LPCheckoutOwn_AnOwnSecretFileStopsTheSwitch(t *testing.T) {
	t.Parallel()
	origin, heads := ownEnvOrigin(t)
	elsewhere := t.TempDir()
	putOwn(t, elsewhere, "main.ts", "own")
	gone := exec.CommandContext(t.Context(), "sh", "-c", leaseCheckoutCommand(filepath.Join(elsewhere, "gone"), origin, "one", "", "")) //nolint:gosec // zcp's own command over test paths
	gone.Dir = elsewhere
	if out, err := gone.CombinedOutput(); err == nil {
		t.Errorf("a checkout went on without its work dir: %s", out)
	}
	assertLabFiles(t, elsewhere, map[string]string{"main.ts": "own"})
	combine := leaseRecord{Combine: []leaseStartHead{{Branch: "plain", Head: heads["plain"]}, {Branch: "one", Head: heads["one"]}}}
	for name, tt := range map[string]struct {
		branch, from, own string
		rec               leaseRecord
		image, stops      bool
	}{
		"a branch origin has":             {branch: "one", own: "OWN=1\n", stops: true},
		"a new branch cut from one":       {branch: "new", from: "one", own: "OWN=1\n", stops: true},
		"a merge of two changes":          {branch: "new", rec: combine, own: "OWN=1\n", stops: true},
		"the same content":                {branch: "one", own: "PUSHED=1\n"},
		"a branch without the file":       {branch: "plain", own: "OWN=1\n"},
		"what the image left in the copy": {branch: "one", own: "OWN=1\n", image: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			work := t.TempDir()
			if !tt.image {
				// The copy of a checkout that was cut short after its first switch.
				runCheckout(t, work, origin, "main")
				gitIn(t, work, "checkout", "-q", "--detach")
				gitIn(t, work, "branch", "-q", "-D", "main")
			}
			putOwn(t, work, ".env", tt.own)

			cmd := exec.CommandContext(t.Context(), "sh", "-c", leaseResumeCommandFrom(work, origin, tt.branch, "", tt.from, "", "", tt.rec, false)) //nolint:gosec // zcp's own command over test paths
			cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
			out, err := cmd.CombinedOutput()
			if !tt.stops {
				if err != nil || gitIn(t, work, "symbolic-ref", "--short", "HEAD") != tt.branch {
					t.Errorf("checkout = %v, want branch %s: %s", err, tt.branch, out)
				}
				return
			}
			assertLabFiles(t, work, map[string]string{".env": tt.own})
			if exitStatus(err) != leaseOwnFileExit || gitIn(t, work, "for-each-ref", "refs/heads") != "" {
				t.Errorf("checkout = %v, want exit %d and no branch: %s", err, leaseOwnFileExit, out)
			}
			if why := ownFileRefusal("webpool-7", tt.branch, string(out)); !strings.Contains(why.Message, "holds its own .env") || !strings.Contains(why.Suggestion, topology.KeepOutFiles("webpool-7", LeaseWorkDir, []string{".env"})) {
				t.Errorf("refusal %q does not name the file and the way on (%q)", why.Message, why.Suggestion)
			}
		})
	}
}
