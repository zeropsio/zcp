package tools

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

const (
	commitServesHTTP = "zerops:\n  - setup: prod\n    build:\n      deployFiles: [.]\n    run:\n      start: node app.js\n      ports:\n        - port: 3000\n"
	draftWorker      = "zerops:\n  - setup: stage\n    build:\n      deployFiles: [.]\n    run:\n      start: node app.js\n"
	namesItself      = commitServesHTTP + "      envVariables:\n        DB_HOST: ${DB_HOST}\n"
	halfWritten      = "zerops:\n  - setup: [\n"
	notHere          = "a commit of another checkout"
)

// checkoutShell is a source container whose working dir is dir on this
// machine: git runs there, and a push is only written down.
type checkoutShell struct {
	dir    string
	mu     sync.Mutex
	pushed []string
}

func (s *checkoutShell) ExecSSH(ctx context.Context, _, command string) ([]byte, error) {
	if strings.Contains(command, "zcli") {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.pushed = append(s.pushed, command)
		return nil, nil
	}
	out, err := exec.CommandContext(ctx, "sh", "-c", strings.ReplaceAll(command, "/var/www", s.dir)).CombinedOutput() //nolint:gosec // the test's own checkout
	if err != nil {
		return out, &platform.SSHExecError{Hostname: "appdev", Output: string(out), Err: err}
	}
	return out, nil
}

func (s *checkoutShell) ExecSSHStdin(ctx context.Context, hostname, command string, _ []byte) ([]byte, error) {
	return s.ExecSSH(ctx, hostname, command)
}

func (s *checkoutShell) ExecSSHBackground(ctx context.Context, hostname, command string, _ time.Duration) ([]byte, error) {
	return s.ExecSSH(ctx, hostname, command)
}

// LookPath and Run are the machine of a deploy run on a laptop.
func (s *checkoutShell) LookPath(string) (string, error) { return "/usr/local/bin/zcli", nil }

func (s *checkoutShell) Run(_ context.Context, _ []string, name string, args ...string) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pushed = append(s.pushed, name+" "+strings.Join(args, " "))
	return "", "", nil
}

var pushedSetup = regexp.MustCompile(`--setup[= ]'?([a-z]+)`)

// deployedCommit deploys sha of a checkout to its stage through one door and
// says what came of it: the setup pushed and what the pair recorded, or the
// refusal.
func deployedCommit(t *testing.T, door, committed, draft string) string {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, ".zcp", "state")
	checkout := filepath.Join(root, "appdev")
	run := func(args ...string) string {
		cmd := exec.CommandContext(context.Background(), "git", append([]string{"-C", checkout, "-c", "user.name=zcp-test", "-c", "user.email=zcp-test@example.com"}, args...)...) //nolint:gosec // the test's own checkout
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	save := func(name, body string) {
		if err := os.WriteFile(filepath.Join(checkout, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{stateDir, checkout} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q", "-b", "main")
	save("app.js", "")
	if committed != "" {
		save("zerops.yaml", committed)
	}
	run("add", "-A")
	run("commit", "-q", "-m", "main")
	sha := run("rev-parse", "HEAD")
	save("zerops.yaml", draft)
	if committed == notHere {
		sha = "0123456789abcdef0123456789abcdef01234567"
	}
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
		Hostname: "appdev", Stages: []topology.StageRef{{Hostname: "appstage"}}, Mode: "standard",
		BootstrapSession: "s1", BootstrappedAt: "2026-04-01T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}

	client := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-dev", Name: "appdev"}, {ID: "svc-stage", Name: "appstage"}}).
		WithAppVersionEvents([]platform.AppVersionEvent{{ID: "av-1", ProjectID: "proj-1", ServiceStackID: "svc-stage", Status: platform.AppVersionStatusActive.Status(), Sequence: 1}})
	account := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}
	shell := &checkoutShell{dir: checkout}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	target := map[string]any{"sourceService": "appdev", "targetService": "appstage", "sha": sha}
	var result *mcp.CallToolResult
	switch door {
	case "one":
		RegisterDeploySSH(srv, client, okHTTP, "proj-1", shell, account, nil, runtime.Info{InContainer: true}, stateDir, testDeployEngine(t), nil, DevsupSource{}, withVouchHeld())
		result = callTool(t, srv, "zerops_deploy", target)
	case "batch":
		RegisterDeployBatch(srv, client, okHTTP, "proj-1", shell, account, nil, runtime.Info{InContainer: true}, stateDir, testDeployEngine(t), nil, DevsupSource{}, withVouchHeld())
		result = callTool(t, srv, "zerops_deploy_batch", map[string]any{"targets": []map[string]any{target}})
	case "laptop":
		defer ops.OverrideRunnerForTest(shell)()
		RegisterDeployLocal(srv, client, okHTTP, "proj-1", account, nil, stateDir, testDeployEngine(t), nil)
		result = callTool(t, srv, "zerops_deploy", map[string]any{"targetService": "appstage", "workingDir": checkout, "sha": sha})
	}

	meta, err := workflow.FindServiceMeta(stateDir, "appstage")
	if err != nil {
		t.Fatal(err)
	}
	recorded := "records nothing"
	if serves := meta.ServesHTTPFor("appstage"); serves != nil {
		recorded = "records " + meta.SetupNameFor("appstage")
		if *serves {
			recorded += " with a port"
		}
	}
	for _, command := range shell.pushed {
		if m := pushedSetup.FindStringSubmatch(command); m != nil {
			return "ships " + m[1] + ", " + recorded
		}
		if strings.Contains(command, "push") {
			return "ships no setup, " + recorded
		}
	}
	text := getTextContent(t, result)
	for _, why := range []string{"invalid YAML", "DB_HOST", "has no zerops.yaml", "zerops.yaml not found in", "did not resolve to a commit"} {
		if strings.Contains(text, why) {
			return "refused: " + strings.Replace(why, "zerops.yaml not found in", "has no zerops.yaml", 1) + ", " + recorded
		}
	}
	return "refused: " + text
}

// witness: internal/tools/deploy_preflight.go | doc, parseErr = commit.read(ctx) → doc, parseErr = findAndParseZeropsYml(projectRoot, sourceHostname, workingDir)
func TestDeployPreFlight_PCCommit_ACommitIsJudgedByItsOwnFile(t *testing.T) {
	drafts := map[string]string{"good": draftWorker, "half-written": halfWritten}
	commits := []struct{ name, file, want string }{
		{"good", commitServesHTTP, "ships prod, records prod with a port"},
		{"naming itself", namesItself, "refused: DB_HOST, records prod with a port"},
		{"half-written", halfWritten, "refused: invalid YAML, records nothing"},
		{"without the file", "", "refused: has no zerops.yaml, records nothing"},
		{"not in the checkout", notHere, "refused: did not resolve to a commit, records nothing"},
	}
	for _, door := range []string{"one", "batch", "laptop"} {
		for draft, body := range drafts {
			for _, commit := range commits {
				if got := deployedCommit(t, door, commit.file, body); got != commit.want {
					t.Errorf("%s: a commit %s under a draft %s: %s, want %s", door, commit.name, draft, got, commit.want)
				}
			}
		}
	}
}
