package hq

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/testexec"
)

func TestRunGit_ConfigOutputDoesNotExposeTheProjectKey(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := RunGit(t.Context(), Identity{Origin: "https://hq.example", ProjectID: "project-1", Key: "runner-test-key"}, []string{"config", "--get", "http.https://hq.example/.extraHeader"}, nil, &stdout, &stderr)
	if code != 0 || stdout.String() != "Authorization: Project <redacted>\n" || stderr.Len() != 0 {
		t.Errorf("Git config did not redact authorization (exit %d)", code)
	}
}

func TestGitSecretWriter_RedactsEverySplitWithoutChangingOtherBytes(t *testing.T) {
	t.Parallel()
	const secret = "test-key"
	const input = "before test-key test-key after test-ke" //nolint:dupword // Adjacent secret values prove each occurrence is redacted.
	want := strings.ReplaceAll(input, secret, "<redacted>")
	for split := range len(input) + 1 {
		var out bytes.Buffer
		writer := &gitSecretWriter{dst: &out, secret: []byte(secret)}
		for _, part := range []string{input[:split], input[split:]} {
			if _, err := io.WriteString(writer, part); err != nil {
				t.Fatal(err)
			}
			if len(writer.pending) > len(secret)-1 {
				t.Fatalf("split %d kept %d bytes, want at most %d", split, len(writer.pending), len(secret)-1)
			}
		}
		writer.flush()
		if out.String() != want {
			t.Errorf("split %d changed non-secret output: %q, want %q", split, out.String(), want)
		}
	}
}

func TestRunGit_HTTPKeyRefusal_RechecksOnlyTheActualHQTarget(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		code       string
		basic      bool
		external   bool
		wantChecks int32
	}{
		{"refused key", "key_refused", false, false, 1},
		{"refused key with Basic challenge", "key_refused", true, false, 1},
		{"missing key", "project_key_required", true, false, 0},
		{"external origin", "key_refused", true, true, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var checks atomic.Int32
			var selves atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/project/self" {
					selves.Add(1)
				}
				if r.URL.Path == "/api/project/key-recheck" {
					if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Project runner-test-key" {
						t.Error("recheck did not present the project authorization via POST")
					}
					checks.Add(1)
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if tt.basic {
					w.Header().Set("WWW-Authenticate", `Basic realm="HQ"`)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"code":"`+tt.code+`"}`)
			}))
			t.Cleanup(srv.Close)
			origin := srv.URL
			if tt.external {
				origin = "https://hq.example"
			}
			var stdout, stderr bytes.Buffer
			status := RunGit(t.Context(), Identity{Origin: origin, ProjectID: "project-1", Key: "runner-test-key"}, []string{"-c", "credential.helper=", "ls-remote", srv.URL + "/git/org/app/web.git"}, nil, &stdout, &stderr)
			if status != 128 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "fatal:") {
				t.Fatalf("failed Git exit = %d, stdout = %q, stderr = %q", status, stdout.String(), stderr.String())
			}
			if got := checks.Load(); got != tt.wantChecks {
				t.Fatalf("project key rechecks = %d, want %d; stderr = %q", got, tt.wantChecks, stderr.String())
			}
			wantSelf := int32(1)
			if tt.external {
				wantSelf = 0
			}
			if got := selves.Load(); got != wantSelf {
				t.Errorf("project self reads = %d, want %d", got, wantSelf)
			}
			if tt.wantChecks == 1 && !strings.Contains(stderr.String(), "401 key_refused") {
				t.Errorf("exact HQ refusal absent from stderr: %q", stderr.String())
			}
		})
	}
}

func TestRunGit_DoesNotFollowRedirectsWithTheProjectKey(t *testing.T) {
	t.Parallel()
	var redirected atomic.Int32
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(external.Close)
	hq := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, external.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	t.Cleanup(hq.Close)
	var stderr bytes.Buffer
	status := RunGit(t.Context(), Identity{Origin: hq.URL, ProjectID: "project-1", Key: "runner-test-key"}, []string{"ls-remote", hq.URL + "/git/org/app/web.git"}, nil, io.Discard, &stderr)
	if status != 128 || redirected.Load() != 0 {
		t.Fatalf("Git exit = %d, redirected requests = %d; stderr = %q", status, redirected.Load(), stderr.String())
	}
}

func TestRunGit_EveryHQRequestPresentsTheProjectKey(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var headers []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		headers = append(headers, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/plain")
		switch {
		case strings.HasSuffix(r.URL.Path, "/info/refs"):
			_, _ = io.WriteString(w, strings.Repeat("a", 40)+"\trefs/heads/main\n")
		case strings.HasSuffix(r.URL.Path, "/HEAD"):
			_, _ = io.WriteString(w, "ref: refs/heads/main\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	var stdout, stderr bytes.Buffer
	id := Identity{Origin: srv.URL, ProjectID: "project-1", Key: "runner-test-key"}
	code := RunGit(t.Context(), id, []string{"ls-remote", srv.URL + "/git/org/app/web.git"}, nil, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), strings.Repeat("a", 40)+"\trefs/heads/main") {
		t.Fatalf("git exit = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(headers) == 0 {
		t.Fatal("git never reached HQ")
	}
	for _, header := range headers {
		if header != "Project runner-test-key" {
			t.Error("an HQ Git request did not present the project key")
		}
	}
}

func TestRunGit_PreservesArgumentsInputOutputAndExitCode(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "checkout with spaces")
	init := exec.CommandContext(t.Context(), "git", "init", "-q", dir)
	if out, err := init.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	id := Identity{Origin: "https://hq.example", ProjectID: "project-1", Key: "runner-test-key"}
	var stdout, stderr bytes.Buffer
	if code := RunGit(t.Context(), id, []string{"-C", dir, "hash-object", "--stdin"}, strings.NewReader("hello\n"), &stdout, &stderr); code != 0 || stdout.String() != "ce013625030ba8dba906f756967f9e9ca394464a\n" || stderr.Len() != 0 {
		t.Fatalf("hash-object exit = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := RunGit(t.Context(), id, []string{"-C", filepath.Join(dir, "missing"), "status"}, nil, &stdout, &stderr); code != 128 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "cannot change to") {
		t.Fatalf("failed git exit = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
	config := exec.CommandContext(t.Context(), "git", "-C", dir, "config", "--local", "--get-regexp", "extraheader")
	if out, err := config.CombinedOutput(); err == nil || len(out) != 0 {
		t.Fatalf("Git authorization was persisted: %q, %v", out, err)
	}
}

func TestRunGit_AnotherOriginReceivesNoProjectKey(t *testing.T) {
	t.Parallel()
	var headers []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		headers = append(headers, r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	var stderr bytes.Buffer
	_ = RunGit(t.Context(), Identity{Origin: "https://hq.example", ProjectID: "project-1", Key: "runner-test-key"}, []string{"ls-remote", srv.URL + "/external.git"}, nil, io.Discard, &stderr)
	mu.Lock()
	defer mu.Unlock()
	if len(headers) == 0 {
		t.Fatal("git never reached the external origin")
	}
	for _, header := range headers {
		if header != "" {
			t.Error("external origin received authorization")
		}
	}
}

func TestRunGit_PreservesTheCallersWorkingDirectory(t *testing.T) {
	// non-parallel: t.Chdir changes the process's working directory.
	dir := t.TempDir()
	if out, err := exec.CommandContext(t.Context(), "git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	t.Chdir(dir)
	var stdout, stderr bytes.Buffer
	code := RunGit(t.Context(), Identity{Origin: "https://hq.example", ProjectID: "project-1", Key: "runner-test-key"}, []string{"rev-parse", "--show-toplevel"}, nil, &stdout, &stderr)
	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 || strings.TrimSpace(stdout.String()) != want {
		t.Fatalf("git exit = %d, directory = %q, want %q; stderr = %q", code, stdout.String(), want, stderr.String())
	}
	// os.Getwd answers $PWD, which t.Chdir sets to dir as given; on macOS the
	// temp directory is behind a symlink (/var → /private/var), so compare
	// the directory itself, resolved.
	got, err := os.Getwd()
	if err == nil {
		got, err = filepath.EvalSymlinks(got)
	}
	if err != nil || got != want {
		t.Fatalf("caller directory changed: %q, %v; want %q", got, err, want)
	}
}

func TestGitSecretWriter_StreamsCompleteLinesBeforeExit(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	w := &gitSecretWriter{dst: &out, secret: []byte("test-key")}
	for _, line := range []string{"ready\n", "test-key\n", "next response\n"} {
		if _, err := io.WriteString(w, line); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := out.String(), "ready\n<redacted>\nnext response\n"; got != want {
		t.Fatalf("live output = %q, want %q before flush", got, want)
	}
}

type gitReadyWriter struct {
	bytes.Buffer
	ready chan struct{}
	once  sync.Once
}

func (w *gitReadyWriter) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	if bytes.Contains(w.Bytes(), []byte("ready\n")) {
		w.once.Do(func() { close(w.ready) })
	}
	return n, err
}

func TestRunGit_CancellationLetsGitCleanUp(t *testing.T) {
	// non-parallel: PATH selects the test's Git process.
	dir := t.TempDir()
	script := "#!/bin/sh\ntrap 'echo cleaned; exit 0' TERM\necho ready\necho padding\nread input\n"
	if err := testexec.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	input, keepOpen, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer keepOpen.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out := &gitReadyWriter{ready: make(chan struct{})}
	done := make(chan int, 1)
	go func() {
		done <- RunGit(ctx, Identity{Origin: "https://hq.example", ProjectID: "p", Key: "key"}, nil, input, out, io.Discard)
	}()
	select {
	case <-out.ready:
		cancel()
	case <-t.Context().Done():
		cancel()
		t.Fatal("Git did not announce readiness")
	}
	<-done
	if !strings.Contains(out.String(), "cleaned\n") {
		t.Fatalf("Git was killed before cleanup: %q", out.String())
	}
}

type gitProbeTransport struct {
	deadline  time.Time
	bounded   bool
	remaining time.Duration
}

func (p *gitProbeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	p.deadline, p.bounded = r.Context().Deadline()
	p.remaining = time.Until(p.deadline)
	return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(`{"code":"unavailable"}`)), Header: make(http.Header)}, nil
}

func TestRunGit_AuthenticationVerdictHasABoundedDeadline(t *testing.T) {
	// non-parallel: observes the default HTTP transport used by the CLI.
	previous := http.DefaultTransport // testhttp:shared the CLI's default transport is the subject
	probe := &gitProbeTransport{}
	http.DefaultTransport = probe                          // testhttp:shared the CLI's default transport is the subject
	t.Cleanup(func() { http.DefaultTransport = previous }) // testhttp:shared the CLI's default transport is the subject
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	t.Cleanup(srv.Close)
	code := RunGit(t.Context(), Identity{Origin: srv.URL, ProjectID: "p", Key: "key"}, []string{"ls-remote", srv.URL + "/git/org/app/web.git"}, nil, io.Discard, io.Discard)
	if code != 128 || !probe.bounded || probe.remaining <= 0 || probe.remaining > 15*time.Second {
		t.Fatalf("verdict probe: exit=%d, bounded=%v, deadline=%v", code, probe.bounded, probe.deadline)
	}
}

func TestRunGit_BatchReaderReceivesAResponseBeforeSendingAnotherRequest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if out, err := exec.CommandContext(t.Context(), "git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("init: %v %s", err, out)
	}
	hash := exec.CommandContext(t.Context(), "git", "-C", dir, "hash-object", "-w", "--stdin")
	hash.Stdin = strings.NewReader("hello\n")
	object, err := hash.Output()
	if err != nil {
		t.Fatal(err)
	}
	input, requests, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer requests.Close()
	responses, output, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer responses.Close()
	defer output.Close()
	done := make(chan int, 1)
	go func() {
		done <- RunGit(t.Context(), Identity{Origin: "https://hq.example", ProjectID: "p", Key: "test-key"}, []string{"-C", dir, "cat-file", "--batch"}, input, output, io.Discard)
	}()
	if _, err := requests.Write(object); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(responses)
	header, err := reader.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.TrimSpace(string(object)) + " blob 6\n"; header != want {
		t.Fatalf("batch header=%q, want %q", header, want)
	}
	body := make([]byte, 7)
	if _, err := io.ReadFull(reader, body); err != nil {
		t.Fatal(err)
	}
	if string(body) != "hello\n\n" {
		t.Fatalf("batch body=%q", body)
	}
	if err := requests.Close(); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != 0 {
		t.Fatalf("batch exit=%d", code)
	}
}
