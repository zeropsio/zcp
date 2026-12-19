package hq

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/testexec"
	"github.com/zeropsio/zcp/internal/testhttp"
)

// git asks the helper with the remote's protocol and host; only the HQ this
// Mate's key names is answered, with that project key under the user HQ's
// git reads (HQ asks Zerops about the key on the push), never the Git
// credential file the Mate's server keeps; a container without the key
// declines, so git never sends an empty password.
// witness: internal/hq/gitcredential.go | return GitAnswer{Username: GitUser, Password: id.Key}, nil → return GitAnswer{Username: GitUser, Password: id.ProjectID}, nil
func TestGitCredential_AnswersOnlyTheLinkedHQ(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		hq      string
		key     string
		request string
		want    string
		wantOK  bool
	}{
		{"the enrolled HQ", "https://hq.example", "the-key", "protocol=https\nhost=hq.example\npath=git/app/appdev.git\n\n", "the-key", true},
		{"https's own port named", "https://hq.example", "the-key", "protocol=https\nhost=hq.example:443\n\n", "the-key", true},
		{"an HQ on a port of its own", "http://127.0.0.1:8080/", "the-key", "protocol=http\nhost=127.0.0.1:8080\n\n", "the-key", true},
		{"the host in another case", "https://HQ.example", "the-key", "protocol=https\nhost=hq.EXAMPLE\n\n", "the-key", true},
		{"git's other attributes ignored", "https://hq.example", "the-key", "capability[]=authtype\nprotocol=https\nhost=hq.example\nwwwauth[]=Basic realm=\"hq\"\n\n", "the-key", true},
		{"another port on the HQ's host", "https://hq.example", "the-key", "protocol=https\nhost=hq.example:8443\n\n", "", false},
		{"the HQ's host over plain http", "https://hq.example", "the-key", "protocol=http\nhost=hq.example\n\n", "", false},
		{"another host", "https://hq.example", "the-key", "protocol=https\nhost=gitlab.com\npath=team/app.git\n\n", "", false},
		{"no host at all", "https://hq.example", "the-key", "protocol=https\n\n", "", false},
		{"no project key in the environment", "https://hq.example", "", "protocol=https\nhost=hq.example\n\n", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			id := Identity{Origin: tt.hq, ProjectID: "p1", Key: tt.key}
			got, err := AnswerGit(context.Background(), strings.NewReader(tt.request), id, testhttp.Own(t))
			if got.Password != tt.want || (err == nil) != tt.wantOK {
				t.Errorf("AnswerGit = %q, %v; want %q, ok %v", got.Password, err, tt.want, tt.wantOK)
			}
			if tt.wantOK && got.Username != GitUser {
				t.Errorf("username = %q, want %q", got.Username, GitUser)
			}
		})
	}
}

// A repository on GitHub gets the token HQ mints for it at that moment — the
// Mate's own credential never leaves for GitHub, and nothing is kept between
// calls; HQ's refusal is said in words, never answered with a password.
func TestAnswerGit_AGitHubRepositoryGetsTheTokenHQMintsForIt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		request    string
		status     int
		body       string
		wantToken  string
		wantAsked  bool
		wantReason string
	}{
		{"a mounted repository gets HQ's token", "protocol=https\nhost=github.com\npath=acme/shop.git\n\n", 200,
			`{"username":"x-access-token","password":"ghs_write","expiresAt":"2026-10-21T13:00:00Z"}`, "ghs_write", true, ""},
		{"a followed repository gets HQ's read token", "protocol=https\nhost=github.com\npath=acme/lib\n\n", 200,
			`{"username":"x-access-token","password":"ghs_read","expiresAt":"2026-10-21T13:00:00Z"}`, "ghs_read", true, ""},
		{"a repository HQ does not mount", "protocol=https\nhost=github.com\npath=acme/other.git\n\n", 404,
			`{"reason":"not_mounted"}`, "", true, "mounts no repository github.com/acme/other.git"},
		{"a Mate whose project access is gone", "protocol=https\nhost=github.com\npath=acme/shop.git\n\n", 403,
			`{"reason":"no_access"}`, "", true, "no longer has access"},
		{"an installation that no longer reaches it", "protocol=https\nhost=github.com\npath=acme/shop.git\n\n", 409,
			`{"reason":"app_not_installed"}`, "", true, "GitHub App no longer reaches"},
		{"GitHub not answering HQ", "protocol=https\nhost=github.com\npath=acme/shop.git\n\n", 503,
			`{}`, "", true, "try again"},
		{"an answer with no password", "protocol=https\nhost=github.com\npath=acme/shop.git\n\n", 200,
			`{"username":"x-access-token","password":""}`, "", true, "no password"},
		{"git named no repository", "protocol=https\nhost=github.com\n\n", 200,
			`{}`, "", false, "credential.https://github.com.useHttpPath"},
		{"GitHub over plain http", "protocol=http\nhost=github.com\npath=acme/shop.git\n\n", 200,
			`{}`, "", false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var asked atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked.Store(true)
				if r.Method != http.MethodGet || r.URL.Path != "/api/mate/git-credential" || r.Header.Get("Authorization") != "Project secret" {
					t.Errorf("asked %s %s as %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
				}
				if got := r.URL.Query().Get("host"); got != "github.com" {
					t.Errorf("host = %q", got)
				}
				if got, want := r.URL.Query().Get("path"), requestPath(tt.request); got != want {
					t.Errorf("path = %q, want %q", got, want)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			t.Cleanup(srv.Close)
			id := Identity{Origin: srv.URL, ProjectID: "p1", Key: "secret"}

			got, err := AnswerGit(context.Background(), strings.NewReader(tt.request), id, srv.Client())
			if asked.Load() != tt.wantAsked {
				t.Errorf("HQ asked = %v, want %v", asked.Load(), tt.wantAsked)
			}
			if got.Password != tt.wantToken {
				t.Errorf("password = %q, want %q", got.Password, tt.wantToken)
			}
			if tt.wantToken != "" {
				if err != nil || got.Username != "x-access-token" {
					t.Errorf("answer = %q, %v", got.Username, err)
				}
				return
			}
			var declined *DeclinedError
			if !errors.As(err, &declined) {
				t.Fatalf("err = %v, want a decline", err)
			}
			if !strings.Contains(declined.Reason, tt.wantReason) {
				t.Errorf("reason = %q, want it to say %q", declined.Reason, tt.wantReason)
			}
			if strings.Contains(declined.Reason, "secret") {
				t.Errorf("reason %q carries the key", declined.Reason)
			}
		})
	}
}

// git waits on the helper: an HQ that never answers, once the call is given
// up, is said as "try again" and answered with nothing.
func TestAnswerGit_AnHQThatNeverAnswersIsGivenUp(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	id := Identity{Origin: srv.URL, ProjectID: "p1", Key: "secret"}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	_, err := AnswerGit(ctx, strings.NewReader("protocol=https\nhost=github.com\npath=acme/shop.git\n\n"), id, srv.Client())
	var declined *DeclinedError
	if !errors.As(err, &declined) || !strings.Contains(declined.Reason, "try again") {
		t.Fatalf("err = %v, want a decline saying to try again", err)
	}
}

// requestPath is the path attribute of a credential request, "" without one.
func requestPath(request string) string {
	for line := range strings.SplitSeq(request, "\n") {
		if value, ok := strings.CutPrefix(line, "path="); ok {
			return value
		}
	}
	return ""
}

// The checkout's GitHub helper is the only one git asks for github.com: a
// helper the machine or the person configured (`gh auth setup-git`, a
// credential store) never answers ahead of it with the person's own token,
// nor keeps the minted one.
func TestGitHubHelperConfig_OnlyZcpAnswersGitHub(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	repo := filepath.Join(root, "repo")
	global := filepath.Join(root, "gitconfig")
	for _, dir := range []string{bin, repo} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fakeZcp := "#!/bin/sh\ncat >/dev/null\necho username=x-access-token\necho password=minted\n"
	if err := testexec.WriteFile(filepath.Join(bin, "zcp"), []byte(fakeZcp), 0o755); err != nil {
		t.Fatal(err)
	}
	persons := "[credential]\n\thelper = \"!f() { echo username=person; echo password=persons-token; }; f\"\n"
	if err := os.WriteFile(global, []byte(persons), 0o600); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(),
		"HOME="+root, "GIT_CONFIG_GLOBAL="+global, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	run := func(stdin, script string) string {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), "sh", "-c", script)
		cmd.Dir, cmd.Env, cmd.Stdin = repo, env, strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", script, err, out)
		}
		return string(out)
	}
	run("", "git init -q && "+GitHubHelperConfig+" && "+GitHubHelperConfig) // a second run changes nothing

	got := run("protocol=https\nhost=github.com\npath=acme/app.git\n\n", "git credential fill")
	if !strings.Contains(got, "password=minted") || strings.Contains(got, "persons-token") {
		t.Errorf("git credential fill = %q, want only the minted token", got)
	}
}

// TestRevokeGitHubToken_SendsDeleteWithTheToken: a token minted for one call
// is revoked as HQ revokes the tokens it mints — `DELETE /installation/token`
// at GitHub's API, authenticated by the token itself; GitHub's 204 and its
// 401 (already gone) end it, anything else is an error that never carries
// the token.
func TestRevokeGitHubToken_SendsDeleteWithTheToken(t *testing.T) {
	t.Parallel()
	const token = "ghs_FAKErevoke0001"
	for _, tc := range []struct {
		name    string
		status  int
		wantErr bool
	}{
		{"revoked", http.StatusNoContent, false},
		{"already gone", http.StatusUnauthorized, false},
		{"GitHub failing", http.StatusInternalServerError, true},
		{"forbidden", http.StatusForbidden, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var asked atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)
				if r.Method != http.MethodDelete || r.URL.Path != "/installation/token" {
					t.Errorf("asked %s %s, want DELETE /installation/token", r.Method, r.URL.Path)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer "+token {
					t.Errorf("Authorization = %q, want the token as a bearer", got)
				}
				if got := r.Header.Get("Accept"); got != "application/vnd.github+json" {
					t.Errorf("Accept = %q", got)
				}
				if got := r.Header.Get("X-GitHub-Api-Version"); got != "2022-11-28" {
					t.Errorf("X-GitHub-Api-Version = %q", got)
				}
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(srv.Close)
			err := RevokeGitHubToken(context.Background(), srv.Client(), srv.URL, token)
			if (err != nil) != tc.wantErr {
				t.Errorf("RevokeGitHubToken = %v, want error %v", err, tc.wantErr)
			}
			if err != nil && strings.Contains(err.Error(), token) {
				t.Errorf("the error carries the token: %v", err)
			}
			if asked.Load() != 1 {
				t.Errorf("GitHub asked %d times, want once", asked.Load())
			}
		})
	}
	t.Run("GitHub unreachable", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.NotFoundHandler())
		addr := srv.URL
		srv.Close()
		err := RevokeGitHubToken(context.Background(), testhttp.Own(t), addr, token)
		if err == nil || strings.Contains(err.Error(), token) {
			t.Errorf("RevokeGitHubToken against a closed server = %v, want an error without the token", err)
		}
	})
	if GitHubAPIOrigin != "https://api.github.com" {
		t.Errorf("GitHubAPIOrigin = %q, want GitHub's REST API", GitHubAPIOrigin)
	}
}

// accessHQ is an HQ minting GitHub tokens that records the access each mint
// asked for — "<none>" when the query carried no access at all — answering
// status and body.
func accessHQ(t *testing.T, status int, body string) (*httptest.Server, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/mate/git-credential" || r.Header.Get("Authorization") != "Project secret" {
			t.Errorf("asked %s as %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		access := "<none>"
		if values, ok := r.URL.Query()["access"]; ok {
			access = strings.Join(values, ",")
		}
		mu.Lock()
		asked = append(asked, access)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &asked
}

const githubShopRequest = "protocol=https\nhost=github.com\npath=acme/shop.git\n\n"

// TestAnswerGit_GitHubRepository_AsksHQForAReadToken: a GitHub repository's
// token is asked of HQ with access=read, once, whoever asks — the client, or
// AnswerGit for `zcp hq git-credential` and a relayed `zcp git` call — and
// never with none, which HQ once answered with a token that could push.
//
// witness: internal/hq/gitcredential.go | "access": {gitHubAccessRead} → "access": {"write"}
func TestAnswerGit_GitHubRepository_AsksHQForAReadToken(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ask  func(id Identity, httpClient Doer) (GitAnswer, error)
	}{
		{"the client", func(id Identity, httpClient Doer) (GitAnswer, error) {
			client, err := Open(httpClient, id)
			if err != nil {
				return GitAnswer{}, err
			}
			return client.GitHubCredential(context.Background(), "acme/shop.git")
		}},
		{"git's credential request", func(id Identity, httpClient Doer) (GitAnswer, error) {
			return AnswerGit(context.Background(), strings.NewReader(githubShopRequest), id, httpClient)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv, asked := accessHQ(t, http.StatusOK, `{"username":"x-access-token","password":"ghs_FAKEread"}`)
			got, err := tt.ask(Identity{Origin: srv.URL, ProjectID: "p1", Key: "secret"}, srv.Client())
			if err != nil || got.Password != "ghs_FAKEread" {
				t.Fatalf("answer = %q, %v; want HQ's token", got.Password, err)
			}
			if !slices.Equal(*asked, []string{"read"}) {
				t.Errorf("HQ was asked with access %q, want read, once", *asked)
			}
		})
	}
}
