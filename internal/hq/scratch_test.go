// Tests for: hq/scratch.go — git on this container against HQ carries the
// Mate credential in its environment only, scoped to HQ.
package hq

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/testexec"
)

// TestScratchPush_SCPush_SendsWholeHistory: a Draft's setups read main with
// FetchTip and push their commit on main's tip. HQ's git box refuses a
// shallow sender, which stock git accepts, so the case reads the scratch
// itself after the push.
// witness: internal/hq/scratch.go | if err != nil || shallow != "true" { → if err != nil || shallow != "never" {
func TestScratchPush_SCPush_SendsWholeHistory(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := t.Context()
	dir := t.TempDir()
	env := []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			env = append(env, entry)
		}
	}
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...) //nolint:gosec // G204: a test's own git
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	work, origin := filepath.Join(dir, "work"), filepath.Join(dir, "origin.git")
	run("init", "-q", "-b", "main", work)
	for _, message := range []string{"one", "two", "three"} {
		run("-C", work, "commit", "-q", "--allow-empty", "-m", message)
	}
	run("clone", "-q", "--bare", work, origin)

	c := Client{id: Identity{Origin: "https://hq.example.com", Key: "the-key", OrgID: "org-1"}}
	scratch, err := c.OpenScratch(ctx, "app-1", "docs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(scratch.Close)
	scratch.url = "file://" + origin
	head, found, err := scratch.FetchTip(ctx, "main")
	if err != nil || !found {
		t.Fatalf("FetchTip(main) = %q, %v, %v", head, found, err)
	}
	tree, err := scratch.Tree(ctx, head)
	if err != nil {
		t.Fatal(err)
	}
	commit, err := scratch.Commit(ctx, CommitSpec{Tree: tree, Parents: []string{head}, Message: "Add the api part", Name: "Mate", Email: "mate@example.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	if err := scratch.Push(ctx, commit, "mate/p1/1"); err != nil {
		t.Fatal(err)
	}
	if shallow, err := scratch.git(ctx, nil, "rev-parse", "--is-shallow-repository"); err != nil || shallow != "false" {
		t.Errorf("the scratch pushed from a shallow history (%q, %v); HQ refuses a shallow sender", shallow, err)
	}
	if got := run("-C", origin, "rev-parse", "refs/heads/mate/p1/1"); got != commit {
		t.Errorf("mate/p1/1 = %s, want %s", got, commit)
	}
}

// witness: internal/hq/checkout.go | w.hasPrivateKey(ctx, "refs/remotes/origin/main", spec) → w.hasPrivateKey(ctx, "--cached", spec)
func TestCheckoutSave_SCCertificate_AKeyAddedToACertificateStaysLocal(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const cert = "-----BEGIN CERTIFICATE-----\nx\n"
	const key = "-----BEGIN " + "PRIVATE KEY-----\ny\n"
	for _, tt := range []struct {
		name, main, committed, written, want string
	}{
		{"working copy", cert, "", cert + key, cert},
		{"committed", cert, cert + key, "", cert},
		{"removed later", cert, cert + key, "renewed\n" + cert, "renewed\n" + cert},
		{"key removed from main's file", cert + key, cert, "", cert},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			env := []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "PATH=" + os.Getenv("PATH"), "HOME=" + dir}
			w := &Checkout{dir: dir, git: &Scratch{dir: dir, env: env}}
			git := func(args ...string) string {
				t.Helper()
				out, err := w.git.git(t.Context(), nil, args...)
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			path := filepath.Join(dir, "bundle.pem")
			write := func(body string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			git("init", "-q", "-b", "main")
			git("config", "user.name", "t")
			git("config", "user.email", "t@example.invalid")
			write(tt.main)
			git("add", "bundle.pem")
			git("commit", "-qm", "Base")
			git("update-ref", "refs/remotes/origin/main", "HEAD")
			if tt.committed != "" {
				write(tt.committed)
				git("commit", "-qam", "Edit")
			}
			if tt.written != "" {
				write(tt.written)
			}
			head, _, err := w.Save(t.Context(), "Save")
			if err != nil {
				t.Fatal(err)
			}
			if git("show", head+":bundle.pem") != strings.TrimSpace(tt.want) {
				t.Error("saved the wrong certificate")
			}
			if tt.main == cert && git("log", "--format=%H", "-GPRIVATE KEY", "origin/main.."+head, "--", "bundle.pem") != "" {
				t.Error("saved history contains a private key")
			}
			if body, err := os.ReadFile(path); err != nil || string(body) != cmp.Or(tt.written, tt.committed) {
				t.Error("save changed the working copy")
			}
		})
	}
}

// witness: internal/hq/checkout.go | "--diff-filter=AMT", "-M100%", "-G" → "--diff-filter=AM", "-M100%", "-G"
func TestCheckoutSave_SCCertificateLink_AKeyThatReplacesALinkStaysLocal(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	for _, committed := range []bool{false, true} {
		dir := t.TempDir()
		env := []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "PATH=" + os.Getenv("PATH"), "HOME=" + dir}
		w := &Checkout{dir: dir, git: &Scratch{dir: dir, env: env}}
		git := func(args ...string) string {
			t.Helper()
			out, err := w.git.git(t.Context(), nil, args...)
			if err != nil {
				t.Fatal(err)
			}
			return out
		}
		path := filepath.Join(dir, "bundle.pem")
		git("init", "-q", "-b", "main")
		git("config", "user.name", "t")
		git("config", "user.email", "t@example.invalid")
		if err := os.Symlink("elsewhere", path); err != nil {
			t.Fatal(err)
		}
		git("add", "bundle.pem")
		git("commit", "-qm", "Base")
		git("update-ref", "refs/remotes/origin/main", "HEAD")
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("-----BEGIN "+"PRIVATE KEY-----\ny\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if committed {
			git("commit", "-qam", "Edit")
		}
		head, _, err := w.Save(t.Context(), "Save")
		if err != nil {
			t.Fatal(err)
		}
		if got := git("show", head+":bundle.pem"); got != "elsewhere" {
			t.Errorf("committed=%v: saved the key", committed)
		}
		if git("log", "--format=%H", "--text", "-GPRIVATE KEY", "origin/main.."+head, "--", "bundle.pem") != "" {
			t.Errorf("committed=%v: saved history contains a private key", committed)
		}
	}
}

func TestGitEnv_DoesNotExposeAuthorizationThroughInheritedTracing(t *testing.T) {
	// non-parallel: t.Setenv changes the process environment.
	for _, name := range []string{"GIT_TRACE", "GIT_TRACE_PACKET", "GIT_TRACE_CURL", "GIT_TRACE_CURL_NO_DATA", "GIT_TRACE2_EVENT", "GIT_TRACE2_ENV_VARS", "GIT_CURL_VERBOSE"} {
		t.Setenv(name, "trace-enabled")
	}
	t.Setenv("HQ_GIT_TEST_KEEP", "ordinary environment")
	c := Client{id: Identity{Origin: "https://hq.example", ProjectID: "project-1", Key: "trace-test-key"}}
	env := c.gitEnv()
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "GIT_TRACE") || name == "GIT_CURL_VERBOSE" {
			t.Errorf("Git inherits credential tracing through %s", name)
		}
	}
	if !slices.Contains(env, "HQ_GIT_TEST_KEEP="+os.Getenv("HQ_GIT_TEST_KEEP")) {
		t.Error("Git lost ordinary inherited environment")
	}
	if !slices.Contains(env, "GIT_CONFIG_VALUE_0=Authorization: Project trace-test-key") {
		t.Error("Git lost scoped project authorization")
	}
}

// TestGitEnv_CarriesTheCredentialScopedToHQ: the credential reaches git as an
// Authorization header for HQ's address alone, through the environment —
// never as an argument a process listing shows, nor in a URL.
func TestGitEnv_CarriesTheCredentialScopedToHQ(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		address string
		wantKey string
	}{
		{"HQ on 443", "https://hq.example.com", "http.https://hq.example.com/.extraHeader"},
		{"HQ on another port, trailing slash", "https://hq.example.com:8443/", "http.https://hq.example.com:8443/.extraHeader"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := Client{id: Identity{Origin: tt.address, Key: "the-key", OrgID: "org-1"}}
			env := c.gitEnv()
			want := []string{
				"GIT_CONFIG_COUNT=1",
				"GIT_CONFIG_KEY_0=" + tt.wantKey,
				"GIT_CONFIG_VALUE_0=Authorization: Project the-key",
				"GIT_TERMINAL_PROMPT=0",
			}
			for _, w := range want {
				if !slices.Contains(env, w) {
					t.Errorf("env lacks %q", w)
				}
			}
			if url, err := c.RepoURL("app-1", "group"); err != nil || strings.Contains(url, "the-key") {
				t.Errorf("the repository's URL %q (%v) is missing or carries the key", url, err)
			}
		})
	}
}

// TestScratch_File: a file is read as rev holds it, byte for byte; a path rev
// does not hold is absent, not an error; a directory, or a rev the scratch
// does not hold, is an error, never an absent file.
// witness: internal/hq/scratch.go | if kind != "tree" { → if false {
// witness: internal/hq/scratch.go | case kind != "blob": → case false:
func TestScratch_File(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := t.Context()
	c := Client{id: Identity{Origin: "https://hq.example.com", Key: "the-key", OrgID: "org-1"}}
	scratch, err := c.OpenScratch(ctx, "app-1", RecipeRepo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(scratch.Close)
	empty, err := scratch.git(ctx, strings.NewReader(""), "mktree")
	if err != nil {
		t.Fatal(err)
	}
	const body = "services:\n  - hostname: search\n"
	tree, err := scratch.TreeWith(ctx, empty, map[string]string{"3 — Stage/import.yaml": body})
	if err != nil {
		t.Fatal(err)
	}
	rev, err := scratch.Commit(ctx, CommitSpec{Tree: tree, Message: "tiers", Name: "t", Email: "t@example.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name      string
		rev       string
		path      string
		wantBody  string
		wantFound bool
		wantErr   bool
	}{
		{"a file rev holds", rev, "3 — Stage/import.yaml", body, true, false},
		{"a path rev does not hold", rev, "4 — Small Production/import.yaml", "", false, false},
		{"a directory rev holds", rev, "3 — Stage", "", false, true},
		{"a rev the scratch does not hold", strings.Repeat("ab", 20), "3 — Stage/import.yaml", "", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, found, err := scratch.File(t.Context(), tt.rev, tt.path)
			if (err != nil) != tt.wantErr || found != tt.wantFound || got != tt.wantBody {
				t.Errorf("File(%q) = %q, %v, %v; want %q, %v, error %v", tt.path, got, found, err, tt.wantBody, tt.wantFound, tt.wantErr)
			}
		})
	}
}

// TestProcessGit_SCHung_EndsWithinItsBoundAfterAStop: a git stopped by its
// caller whose child (a credential helper, ssh, a hook) keeps the output
// pipe open returns once the bound after the stop passes, not when the
// child ends. The stand-in git is a shell script, so no git runs.
// witness: internal/hq/scratch.go | cmd.WaitDelay = cmp.Or(p.wait, GitWaitDelay) → cmd.WaitDelay = 0
func TestProcessGit_SCHung_EndsWithinItsBoundAfterAStop(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin, pidFile := filepath.Join(dir, "git"), filepath.Join(dir, "child.pid")
	script := "#!/bin/sh\nsleep 30 &\necho $! > \"$CHILD_PID\"\nwait\n"
	if err := testexec.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := ProcessGit{bin: bin, wait: 100 * time.Millisecond}.RunGit(ctx, dir, []string{"CHILD_PID=" + pidFile}, nil, []string{"fetch"})
		done <- err
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if raw, err := os.ReadFile(pidFile); err == nil && len(raw) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the stand-in git never started its child")
		}
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a stopped git returned no error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a stopped git still holds its caller 3 s after the stop")
	}
}

// TestScratchTreeWith_SCWriteMany_EachFileAtItsPathByteForByte: files
// written over a base land each at its own path, byte for byte, beside what
// the base held, however many are written at once; a file named gone is not.
// witness: internal/hq/scratch.go | 	if len(gone) > 0 { → 	if false {
// witness: internal/hq/scratch.go | entries.WriteString("100644 " + blobs[i] + "\t" + path + "\x00") → entries.WriteString("100644 " + blobs[len(blobs)-1-i] + "\t" + path + "\x00")
func TestScratchTreeWith_SCWriteMany_EachFileAtItsPathByteForByte(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := t.Context()
	c := Client{id: Identity{Origin: "https://hq.example.com", Key: "the-key", OrgID: "org-1"}}
	scratch, err := c.OpenScratch(ctx, "app-1", RecipeRepo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(scratch.Close)
	base, err := scratch.TreeWith(ctx, unborn, map[string]string{"README.md": "kept\n", "2 — Dev/import.yaml": "dropped\n"})
	if err != nil {
		t.Fatal(err)
	}
	written := map[string]string{
		"3 — Stage/import.yaml":            "services:\r\n  - hostname: api\r\n",
		"4 — Small Production/import.yaml": "services: []\n",
		"zerops.yaml":                      "",
	}
	tree, err := scratch.TreeWith(ctx, base, written, "2 — Dev/import.yaml")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"README.md": "kept\n"}
	maps.Copy(want, written)
	for path, body := range want {
		got, found, err := scratch.File(ctx, tree, path)
		if err != nil || !found || got != body {
			t.Errorf("File(%q) = %q, %v, %v; want %q", path, got, found, err, body)
		}
	}
	if _, found, err := scratch.File(ctx, tree, "2 — Dev/import.yaml"); err != nil || found {
		t.Errorf("the file taken out: found %v, %v; want it gone", found, err)
	}
}

// TestScratch_History: who wrote what a file holds is read off the history
// of the rev a scratch fetched — each commit that changed the path, newest
// first, by its author's address and its subject — so the recipe can tell a
// tier only this Mate's recipe proposals ever wrote (Core's squash of a
// Mate's change is authored SquashAuthorEmail) from one anyone else touched.
func TestScratch_History(t *testing.T) {
	// non-parallel: isolate fixture identities from the caller's Git hook environment.
	for _, name := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := t.Context()
	c := Client{id: Identity{Origin: "https://hq.example.com", Key: "the-key", OrgID: "org-1"}}
	scratch, err := c.OpenScratch(ctx, "app-1", RecipeRepo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(scratch.Close)
	empty, err := scratch.git(ctx, strings.NewReader(""), "mktree")
	if err != nil {
		t.Fatal(err)
	}
	commit := func(parent string, files map[string]string, email, subject string) string {
		t.Helper()
		base := empty
		var parents []string
		if parent != "" {
			base, parents = parent, []string{parent}
		}
		tree, err := scratch.TreeWith(ctx, base, files)
		if err != nil {
			t.Fatal(err)
		}
		rev, err := scratch.Commit(ctx, CommitSpec{Tree: tree, Parents: parents, Message: subject, Name: "Mate", Email: email})
		if err != nil {
			t.Fatal(err)
		}
		return rev
	}
	first := commit("", map[string]string{"3 — Stage/import.yaml": "a\n", "README.md": "r\n"}, SquashAuthorEmail("p-mate"), RecipeProposalTitle+" (#1)")
	second := commit(first, map[string]string{"README.md": "s\n"}, "person@example.invalid", "Words (#2)")
	third := commit(second, map[string]string{"3 — Stage/import.yaml": "b\n"}, SquashAuthorEmail("p-other"), "More memory (#3)")

	got, err := scratch.History(ctx, third, "3 — Stage/import.yaml")
	if err != nil {
		t.Fatal(err)
	}
	want := []Commit{
		{AuthorEmail: "p-other@mate.hq.invalid", Subject: "More memory (#3)"},
		{AuthorEmail: "p-mate@mate.hq.invalid", Subject: RecipeProposalTitle + " (#1)"},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("History = %+v, want %+v", got, want)
	}
	if none, err := scratch.History(ctx, third, "4 — Small Production/import.yaml"); err != nil || len(none) != 0 {
		t.Errorf("History of a path no commit touched = %+v, %v; want none", none, err)
	}
}

// TestScratch_MergeBase: the common ancestor of two revs, which tells what a
// change's branch holds beyond the main it last took in; none for an unborn
// rev or two histories that share no commit.
func TestScratch_MergeBase(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := t.Context()
	c := Client{id: Identity{Origin: "https://hq.example.com", Key: "the-key", OrgID: "org-1"}}
	scratch, err := c.OpenScratch(ctx, "app-1", RecipeRepo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(scratch.Close)
	empty, err := scratch.git(ctx, strings.NewReader(""), "mktree")
	if err != nil {
		t.Fatal(err)
	}
	commit := func(subject string, parents ...string) string {
		t.Helper()
		tree, err := scratch.TreeWith(ctx, empty, map[string]string{"README.md": subject + "\n"})
		if err != nil {
			t.Fatal(err)
		}
		rev, err := scratch.Commit(ctx, CommitSpec{Tree: tree, Parents: parents, Message: subject, Name: "t", Email: "t@example.invalid"})
		if err != nil {
			t.Fatal(err)
		}
		return rev
	}
	main := commit("main")
	change := commit("change", main)
	moved := commit("moved", main)
	unrelated := commit("unrelated")
	tests := []struct {
		name string
		a, b string
		want string
	}{
		{"a change on main", change, main, main},
		{"a change behind a moved main", change, moved, main},
		{"unrelated histories", change, unrelated, ""},
		{"an unborn main", change, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got, err := scratch.MergeBase(t.Context(), tt.a, tt.b); err != nil || got != tt.want {
				t.Errorf("MergeBase = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

// TestScratchFetchAddress_SCFetchAddress_EmptyAndDotGit: an address outside
// HQ answers its head; one served only at its path with .git is asked there
// too (fetchAddresses, since local git finds .git by itself); one that
// answers holding no commit is ErrAddressEmpty, never a failure to read.
// witness: internal/hq/scratch.go | 	return []string{address, address + ".git"} → 	return []string{address}
// witness: internal/hq/scratch.go | 		if refs, lsErr := s.git(ctx, nil, "ls-remote", at); lsErr == nil && refs == "" { → 		if refs, lsErr := s.git(ctx, nil, "ls-remote", at); lsErr == nil && refs == "never" {
func TestScratchFetchAddress_SCFetchAddress_EmptyAndDotGit(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := t.Context()
	dir := t.TempDir()
	env := []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			env = append(env, entry)
		}
	}
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...) //nolint:gosec // G204: a test's own git
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	work := filepath.Join(dir, "work")
	run("init", "-q", "-b", "main", work)
	run("-C", work, "commit", "-q", "--allow-empty", "-m", "one")
	tip := run("-C", work, "rev-parse", "HEAD")
	run("clone", "-q", "--bare", work, filepath.Join(dir, "shop.git"))
	run("init", "-q", "--bare", filepath.Join(dir, "empty"))

	for address, want := range map[string][]string{
		"https://git.example.com/team/shop":     {"https://git.example.com/team/shop", "https://git.example.com/team/shop.git"},
		"https://git.example.com/team/shop.git": {"https://git.example.com/team/shop.git"},
	} {
		if got := fetchAddresses(address); !slices.Equal(got, want) {
			t.Errorf("fetchAddresses(%q) = %q, want %q", address, got, want)
		}
	}
	c := Client{id: Identity{Origin: "https://hq.example.com", Key: "the-key", OrgID: "org-1"}}
	tests := []struct {
		name    string
		address string
		want    string
		empty   bool
	}{
		{name: "served only with .git", address: filepath.Join(dir, "shop"), want: tip},
		{name: "named with .git", address: filepath.Join(dir, "shop.git"), want: tip},
		{name: "no commit", address: filepath.Join(dir, "empty"), empty: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			scratch, err := c.OpenScratch(t.Context(), "app-1", "docs")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(scratch.Close)
			got, err := scratch.FetchAddress(t.Context(), tt.address, "")
			if tt.empty {
				if !errors.Is(err, ErrAddressEmpty) {
					t.Fatalf("err = %v, want ErrAddressEmpty", err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("FetchAddress = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

// A branch's commits are read apart from main's, and a name counts only as a
// whole word of a text file.
// witness: internal/hq/scratch.go | "--format=%H %P%n%B", main+".."+rev) → "--format=%H %P%n%B", rev)
// witness: internal/hq/scratch.go | !beside(line[end])) { → line[end] != 0) {
func TestScratch_SCBranchReads_MessagesAndNames(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := t.Context()
	c := Client{id: Identity{Origin: "https://hq.example.com", Key: "the-key", OrgID: "org-1"}}
	scratch, err := c.OpenScratch(ctx, "app-1", RecipeRepo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(scratch.Close)
	commit := func(message string, files map[string]string, parents ...string) string {
		t.Helper()
		base := unborn
		if len(parents) > 0 {
			base = parents[0]
		}
		tree, err := scratch.TreeWith(ctx, base, files)
		if err != nil {
			t.Fatal(err)
		}
		rev, err := scratch.Commit(ctx, CommitSpec{Tree: tree, Parents: parents, Message: message, Name: "Mate", Email: "mate@example.invalid"})
		if err != nil {
			t.Fatal(err)
		}
		return rev
	}
	main := commit("main's", map[string]string{"src/a b.ts": "use(API_URL_OLD)\n"})
	branch := commit("first\n\nZcp-Carries: web/API_URL", map[string]string{"src/a b.ts": "use(API_URL, API_URL)\nAPI_URL\n", "ř.yaml": "API_URL_OLD: ${TOKEN}\n", "logo.png": "TOKEN\x00\x01"}, main)
	head := commit("second", nil, branch)

	commits, err := scratch.CommitsSince(ctx, main, head)
	if err != nil || len(commits) != 2 || commits[0].SHA != head || strings.TrimSpace(commits[0].Message) != "second" ||
		!slices.Equal(commits[0].Parents, []string{branch}) || commits[1].SHA != branch || !strings.Contains(commits[1].Message, "\nZcp-Carries: web/API_URL") {
		t.Errorf("CommitsSince = %q, %v", commits, err)
	}
	if none, err := scratch.CommitsSince(ctx, head, head); err != nil || len(none) != 0 {
		t.Errorf("CommitsSince of itself = %q, %v", none, err)
	}
	// Files that come and go: one main had and the branch took out, one a merge
	// took out, one a merge put in and another took out, and main's own, which none did.
	join := func(files map[string]string, parents ...string) string {
		t.Helper()
		tree, err := scratch.TreeWith(ctx, unborn, files)
		if err != nil {
			t.Fatal(err)
		}
		rev, err := scratch.Commit(ctx, CommitSpec{Tree: tree, Parents: parents, Message: "m", Name: "Mate", Email: "mate@example.invalid"})
		if err != nil {
			t.Fatal(err)
		}
		return rev
	}
	begun := join(map[string]string{"had": "x\n", "mains": "x\n"})
	first := join(map[string]string{"mains": "x\n", "own": "x\n"}, begun)
	without := join(map[string]string{"new": "x\n"}, begun)
	second := join(map[string]string{"new": "x\n", "met": "x\n"}, first, without)
	last := join(map[string]string{"new": "x\n", "later": "x\n"}, without)
	tip := join(map[string]string{"new": "x\n", "later": "x\n"}, second, last)
	for since, want := range map[string][]string{last: {"had", "met", "own"}, unborn: {"had", "later", "mains", "met", "new", "own"}} {
		passed, err := scratch.CameOrWent(ctx, since, tip)
		slices.Sort(passed)
		if passed = slices.Compact(passed); err != nil || !slices.Equal(passed, want) {
			t.Errorf("CameOrWent since %q = %q, %v, want %q", since, passed, err, want)
		}
	}
	naming, err := scratch.Naming(ctx, head, []string{"API_URL", "TOKEN", "NOBODY"})
	if err != nil || len(naming) != 2 || !maps.Equal(naming["API_URL"], map[Line]bool{{"src/a b.ts", "use(API_URL, API_URL)"}: true, {"src/a b.ts", "API_URL"}: true}) || !maps.Equal(naming["TOKEN"], map[Line]bool{{"ř.yaml", "API_URL_OLD: ${TOKEN}"}: true}) {
		t.Errorf("Naming = %v, %v", naming, err)
	}
	for _, rev := range []string{main, unborn} {
		if naming, err = scratch.Naming(ctx, rev, []string{"API_URL"}); err != nil || len(naming) != 0 {
			t.Errorf("Naming at %q = %v, %v", rev, naming, err)
		}
	}
}
