package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops"
)

// BE-ASK — `zcp run` in a lease asks for its branch's variables, says on
// stderr which are left out and why, and never a value; a failed read runs the
// command without them, and a service that is no lease is not asked about.
// witness: cmd/zcp/run_env.go | platform.ValidateLeaseAlias(host) != nil → false
func TestRunRunCmd_BEAsk_ALeaseGetsItsBranchsVariables(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, host string
		err        error
		calls      int
		says       string
	}{
		{name: "a lease", host: "apppool-3", calls: 2, says: "MAIL_URL"},
		{name: "a failed read", host: "apppool-3", err: errors.New("no answer"), calls: 1, says: "no answer"},
		{name: "a service", host: "appdev", calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ssh := &fakeGitSSH{}
			deps, _, stderr := runTestDeps(t, ssh)
			writeGitLeaseRecord(t, deps.stateDir, false)
			built := 0
			deps.leaseDeps = gitLeaseDeps(&gitLeaseOrch{renew: ownedLease}, &built)
			deps.leaseEnv = func(context.Context, ops.LeaseDeps, string) (map[string]string, []string, error) {
				if tc.err != nil {
					return nil, nil, tc.err
				}
				return map[string]string{"DATABASE_URL": "s3cret"}, []string{"MAIL_URL"}, nil
			}
			if code := runRunCmd(t.Context(), []string{tc.host, "node", "seed.mjs"}, "/tmp", deps); code != 0 {
				t.Fatalf("exit %d, stderr %q", code, stderr.String())
			}
			if len(ssh.calls) != tc.calls || !strings.Contains(stderr.String(), tc.says) || strings.Contains(stderr.String(), "s3cret") {
				t.Errorf("%d ssh calls, want %d; stderr %q, want it to say %q", len(ssh.calls), tc.calls, stderr.String(), tc.says)
			}
		})
	}
}
