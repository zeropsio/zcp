package tools

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

type branchFailureSSH struct {
	stubSSHDeployer
	output string
	status int
}

func (s *branchFailureSSH) ExecSSHStdio(_ context.Context, _, _ string, _ io.Reader, stdout, _ io.Writer) (int, error) {
	return fakeRelayedSession([]byte(s.output), platform.ExitStatusError(s.status), stdout)
}

// witness: internal/tools/hq_wiring.go | status += ": " + detail → status = branchErr.Error()
func TestWireHQPair_HWBranch_ReportsGitFailureOrNamedRefusal(t *testing.T) {
	t.Parallel()
	const (
		prefix     = `repository "appdev" is ready in HQ, but appdev could not be put on "main"`
		exited     = ` (ssh appdev: exit status 128`
		retry      = `) — a branch cut from it could not land on "main"; retrying on the next pass.`
		gitFailure = `fatal: expected 'acknowledgments', received 'packfile'`
		remedy     = "\"main\" already exists and the working copy is on another branch: run `zcp git appdev checkout 'main'`."
		projectKey = "fixture-project-key"
	)
	for _, tc := range []struct {
		name       string
		output     string
		status     int
		wantLine   string
		wantRemedy string
	}{
		{
			name:     "last non-empty line follows the exit status",
			output:   "remote: counting objects\r\n  " + gitFailure + "\r\n\t\r\n",
			status:   128,
			wantLine: prefix + exited + ": " + gitFailure + retry,
		},
		{
			name:     "URL userinfo is redacted before the cap",
			output:   `fatal: unable to access 'https://git:` + strings.Repeat("fixture@", 30) + `@repo.example/app.git/': access denied`,
			status:   128,
			wantLine: prefix + exited + `: fatal: unable to access 'https://***@repo.example/app.git/': access denied` + retry,
		},
		{
			name:     "an echoed project key is redacted",
			output:   "fatal: remote refused " + projectKey,
			status:   128,
			wantLine: prefix + exited + ": fatal: remote refused [redacted]" + retry,
		},
		{
			name:     "200 characters include the ellipsis",
			output:   "fatal: " + strings.Repeat("é", 201),
			status:   128,
			wantLine: prefix + exited + ": fatal: " + strings.Repeat("é", 192) + "…" + retry,
		},
		{
			name:     "no output leaves the status alone",
			status:   128,
			wantLine: prefix + exited + retry,
		},
		{
			name:       "a named refusal retains its line and remedy",
			output:     "ZCP_BRANCH_REFUSED:ZCP_BRANCH_ELSEWHERE\n" + gitFailure,
			status:     5,
			wantLine:   prefix + " (ZCP_BRANCH_ELSEWHERE): in appdev's dev service, " + remedy,
			wantRemedy: "In appdev's dev service, " + remedy,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			meta := &workflow.ServiceMeta{Hostname: "appdev", Mode: topology.PlanModeStandard}
			if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
				t.Fatal(err)
			}
			rt := runtime.Info{InContainer: true, MateEnabled: true, OrgID: "org", HQ: &runtime.HQLink{
				Origin: "https://hq.example", ProjectID: "project", Key: projectKey,
			}}
			httpClient := refusingDoer{status: http.StatusOK, body: `{"appId":"app","name":"appdev"}`}
			hqc, ok := openHQ(httpClient, rt)
			if !ok {
				t.Fatal("could not open the HQ client")
			}
			ssh := &branchFailureSSH{output: tc.output, status: tc.status}

			got := wireHQPair(t.Context(), httpClient, ssh, rt, stateDir, hqc, lazySelf(hqc), meta, "appdev")

			if got.line != tc.wantLine {
				t.Errorf("line = %q, want %q", got.line, tc.wantLine)
			}
			if got.remedy != tc.wantRemedy || got.wired {
				t.Errorf("remedy = %q, wired = %t, want remedy %q and wired false", got.remedy, got.wired, tc.wantRemedy)
			}
		})
	}
}
