// Tests for: ops/git/sha.go — resolving a sha and materializing its tree
// into a temp directory, both via a fake Runner recording the exact command
// sequence (docs/spec-workflows.md §4.9, P3: `git archive <sha> | tar -x`
// reproduces exactly what `git ls-files` would push, without a .tgz
// round-trip through zcli's own archive-output flag).
package git

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeRunner is a scripted Runner: each call consumes the next queued
// result, recording (dir, script) for assertions.
type fakeRunner struct {
	results []fakeResult
	calls   []fakeCall
	idx     int
}

type fakeResult struct {
	stdout, stderr string
	err            error
}

type fakeCall struct {
	dir, script string
}

func (f *fakeRunner) Run(_ context.Context, dir, script string) (string, string, error) {
	f.calls = append(f.calls, fakeCall{dir: dir, script: script})
	if f.idx >= len(f.results) {
		return "", "", nil
	}
	r := f.results[f.idx]
	f.idx++
	return r.stdout, r.stderr, r.err
}

func TestResolveSHA_ValidSHA_RunsRevParseVerifyCommit(t *testing.T) {
	r := &fakeRunner{results: []fakeResult{{stdout: "abc123def456\n"}}}
	got, err := ResolveSHA(context.Background(), r, "/repo", "abc123d")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "abc123def456" {
		t.Errorf("resolved = %q, want abc123def456", got)
	}
	if len(r.calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(r.calls))
	}
	if r.calls[0].dir != "/repo" {
		t.Errorf("dir = %q, want /repo", r.calls[0].dir)
	}
	if !strings.Contains(r.calls[0].script, "git rev-parse --verify") {
		t.Errorf("script = %q, want git rev-parse --verify", r.calls[0].script)
	}
	if !strings.Contains(r.calls[0].script, "^{commit}") {
		t.Errorf("script = %q, want the ^{commit} suffix (commit-only resolution)", r.calls[0].script)
	}
}

func TestResolveSHA_InvalidSHA_ReturnsError(t *testing.T) {
	r := &fakeRunner{results: []fakeResult{{stderr: "fatal: bad revision", err: errors.New("exit 128")}}}
	_, err := ResolveSHA(context.Background(), r, "/repo", "nope")
	if err == nil {
		t.Fatal("expected error for unresolvable sha")
	}
	if !strings.Contains(err.Error(), "bad revision") {
		t.Errorf("error = %v, want it to surface the git stderr", err)
	}
}

func TestHeadStatus_CleanRepo_ReturnsSHANotDirty(t *testing.T) {
	r := &fakeRunner{results: []fakeResult{{stdout: "abc123def456\n"}}}
	sha, _, dirty, ok, err := HeadStatus(context.Background(), r, "/repo")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatal("ok = false, want true")
	}
	if sha != "abc123def456" {
		t.Errorf("sha = %q, want abc123def456", sha)
	}
	if dirty {
		t.Error("dirty = true, want false (clean status)")
	}
	if len(r.calls) != 1 {
		t.Fatalf("calls = %d, want 1 (single combined round trip)", len(r.calls))
	}
	if !strings.Contains(r.calls[0].script, "git rev-parse --verify HEAD") || !strings.Contains(r.calls[0].script, "git status --porcelain") {
		t.Errorf("script = %q, want the combined rev-parse+status command", r.calls[0].script)
	}
}

func TestHeadStatus_DirtyRepo_ReturnsSHAAndDirty(t *testing.T) {
	r := &fakeRunner{results: []fakeResult{{stdout: "abc123def456\nM"}}}
	sha, _, dirty, ok, err := HeadStatus(context.Background(), r, "/repo")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatal("ok = false, want true")
	}
	if sha != "abc123def456" {
		t.Errorf("sha = %q, want abc123def456", sha)
	}
	if !dirty {
		t.Error("dirty = false, want true (non-empty porcelain byte)")
	}
}

func TestHeadStatus_NoRepoOrNoHead_ReturnsNotOkNoError(t *testing.T) {
	r := &fakeRunner{results: []fakeResult{{stderr: "fatal: not a git repository", err: errors.New("exit 128")}}}
	sha, _, dirty, ok, err := HeadStatus(context.Background(), r, "/repo")
	if err != nil {
		t.Fatalf("unexpected error: %v (no repo/no HEAD is not a failure)", err)
	}
	if ok {
		t.Error("ok = true, want false")
	}
	if sha != "" || dirty {
		t.Errorf("sha=%q dirty=%v, want both zero-value", sha, dirty)
	}
}

func TestReadFileAtCommit_Success_RunsGitShowShaPath(t *testing.T) {
	r := &fakeRunner{results: []fakeResult{{stdout: "zerops:\n  - setup: app\n"}}}
	got, err := ReadFileAtCommit(context.Background(), r, "/repo", "abc123", "zerops.yaml")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "zerops:\n  - setup: app\n" {
		t.Errorf("got = %q, want the file content", got)
	}
	if len(r.calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(r.calls))
	}
	if !strings.Contains(r.calls[0].script, "git show 'abc123:./zerops.yaml'") {
		t.Errorf("script = %q, want git show 'abc123:./zerops.yaml'", r.calls[0].script)
	}
}

func TestReadFileAtCommit_MissingFile_ReturnsError(t *testing.T) {
	r := &fakeRunner{results: []fakeResult{{stderr: "fatal: path 'zerops.yaml' does not exist in 'abc123'", err: errors.New("exit 128")}}}
	_, err := ReadFileAtCommit(context.Background(), r, "/repo", "abc123", "zerops.yaml")
	if err == nil {
		t.Fatal("expected error for a commit missing the file")
	}
	if !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("error = %v, want it to surface the git stderr", err)
	}
}

func TestExtractCommitToTemp_RunsArchivePipedToTar(t *testing.T) {
	r := &fakeRunner{results: []fakeResult{{}}}
	err := ExtractCommitToTemp(context.Background(), r, "/repo", "abc123", "/tmp/zcp-1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(r.calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(r.calls))
	}
	if r.calls[0].dir != "/repo" {
		t.Errorf("dir = %q, want /repo", r.calls[0].dir)
	}
	script := r.calls[0].script
	if !strings.Contains(script, "git archive --format=tar") {
		t.Errorf("script = %q, want git archive --format=tar", script)
	}
	if !strings.Contains(script, "abc123") {
		t.Errorf("script = %q, want the sha", script)
	}
	if strings.Contains(script, "| tar") || !strings.Contains(script, "-o '/tmp/zcp-1.tar'") || !strings.Contains(script, "&& tar -xf") {
		t.Errorf("script = %q, want git archive to a file, then tar -xf of it: a pipe reports tar's exit, never git's", script)
	}
	if !strings.Contains(script, "/tmp/zcp-1") {
		t.Errorf("script = %q, want the tmp dir as the tar extract target", script)
	}
}

func TestExtractCommitToTemp_ArchiveFails_ReturnsError(t *testing.T) {
	r := &fakeRunner{results: []fakeResult{{stderr: "fatal: not a valid object name", err: errors.New("exit 128")}}}
	err := ExtractCommitToTemp(context.Background(), r, "/repo", "deadbeef", "/tmp/zcp-1")
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "not a valid object name") {
		t.Errorf("error = %v, want it to surface git stderr", err)
	}
}

// TestResolveSHA_WarningLineInOutput_Rejected: over SSH rev-parse's
// warnings share the combined stream with the hash; anything but a bare
// hex hash is refused so a warning never becomes part of a tag name or
// --version-name.
func TestResolveSHA_WarningLineInOutput_Rejected(t *testing.T) {
	r := &fakeRunner{results: []fakeResult{{stdout: "warning: refname 'main' is ambiguous.\nabc123abc123\n"}}}
	_, err := ResolveSHA(context.Background(), r, "/var/www", "main")
	if err == nil {
		t.Fatal("expected an error for non-hash rev-parse output")
	}
	if !strings.Contains(err.Error(), "did not print a single full commit hash") {
		t.Errorf("error = %q, want it to name the malformed output", err)
	}
}

// HeadStatus reads the branch HEAD is on in the same round trip; none when
// HEAD is detached.
func TestHeadStatus_Branch(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, stdout, wantBranch string
		wantDirty                bool
	}{
		{"on a branch, clean", "abc123\nZCP:BRANCH:main\n", "main", false},
		{"on a branch, dirty", "abc123\nZCP:BRANCH:mate/mate-p1\nM", "mate/mate-p1", true},
		{"detached", "abc123\nZCP:BRANCH:\n", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := &fakeRunner{results: []fakeResult{{stdout: tt.stdout}}}
			sha, branch, dirty, ok, err := HeadStatus(context.Background(), r, "/repo")
			if err != nil || !ok || sha != "abc123" {
				t.Fatalf("HeadStatus = %q, %v, %v", sha, ok, err)
			}
			if branch != tt.wantBranch || dirty != tt.wantDirty {
				t.Errorf("branch, dirty = %q, %v, want %q, %v", branch, dirty, tt.wantBranch, tt.wantDirty)
			}
		})
	}
}
