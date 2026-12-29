// Tests for: ops/lease_branch_env.go — what a copy's own zerops.yaml sets
// otherwise than its container has it reaches that copy
// (docs/spec-workflows.md §8 DP-46).
package ops

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops/devservertest"
	"github.com/zeropsio/zcp/internal/platform"
)

// branchEnvValue is a connection string whose password no result may show.
const branchEnvValue = "postgresql://db:s3cret@db:5432"

// branchYAML is a zerops.yaml whose webpool setup holds lines.
func branchYAML(lines ...string) string {
	return "zerops:\n  - setup: webpool\n    run:\n      envVariables:\n        " + strings.Join(lines, "\n        ") + "\n"
}

// branchClient is overlayClient's project with webpool deployed as v2, a
// database, a queue pool and zcp itself.
func branchClient(v1, v2 []platform.ServiceEnvVar) *platform.Mock {
	service := func(id, name, typ string) platform.ServiceStack {
		return platform.ServiceStack{ID: id, Name: name, ProjectID: "p1", Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: typ}}
	}
	web := service("svc-web", "webpool", "nodejs@22")
	web.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "v2"}
	return overlayClient().WithServices([]platform.ServiceStack{web,
		service("svc-hq", "hqpool", "nodejs@22"), service("svc-api", "apipool", "nodejs@22"),
		service("stage-web", "webstage", "nodejs@22"), service("stage-hq", "hqstage", "nodejs@22"),
		service("svc-db", "db", "postgresql@16"), service("svc-q", "queue", "swarm@1"), service("svc-zcp", "zcp", "zcp@1"),
	}).WithProjectEnv([]platform.ProjectEnvVar{
		{Key: "APP_KEY_SECRET", Content: "shared-key"}, {Key: "HIDDEN", Content: platform.MaskedEnvValue}, {Key: "ZCP_LAUNCH_TOKEN", Content: "launch"}, {Key: "ZCP_LAUNCH_TOKEN_3F2A9C1E", Content: "launch"},
	}).WithAppVersionUserData("v1", v1).WithAppVersionUserData("v2", v2)
}

// branchLiveEnv is zcp's live env in that project.
func branchLiveEnv(key string) (string, bool, error) {
	v, ok := map[string]string{
		"db_connectionString": branchEnvValue, "db_dbName": "db", "db_later": "${other_key}",
		"queue_API_TOKEN": "pool-token", "zcp_ZCP_API_KEY": "zcp-key", "ZCP_API_KEY": "zcp-key", "HIDDEN": "hidden-key",
	}[key]
	return v, ok, nil
}

func branchReach(t *testing.T, client platform.Client, body, version string) LeaseReach {
	t.Helper()
	o := overlayReads{ssh: zeropsYamlSSH{body: body}, client: client, projectID: "p1", stateDir: wiringState(t), poolParts: overlayParts, env: branchLiveEnv}
	lease := LeaseTargetInfo{Alias: "webpool-3", Pool: "webpool", PoolServiceID: "svc-web", ContainerHostname: "node-id-3.runtime.webpool.zerops", Branch: "feat-x", AppVersionID: version}
	values, err := o.leaseValues(t.Context(), lease)
	if err != nil {
		t.Fatal(err)
	}
	r, err := o.leaseReach(t.Context(), lease, values, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// BE-BUILDING — While the pool builds a version from main, a copy still gets the values its branch sets: Zerops lists the coming version's variables on the pool from the build's start, and no container has them yet.
// witness: internal/ops/env_effective.go | if row.Key == "appVersionId" && row.IsSystem() { → if row.Key == "" && row.IsSystem() {
func TestLeaseBranchEnv_BEBuilding_TheBuildingVersionsVariablesAreNotThePools(t *testing.T) {
	t.Parallel()
	const ref = "${db_connectionString}/${db_dbName}"
	coming := []platform.ServiceEnvVar{{Key: "DATABASE_URL", Content: ref, Type: platform.ServiceEnvUser}}
	client := branchClient(nil, nil).WithAppVersionUserData("v3", coming).WithServiceEnv("svc-web", []platform.ServiceEnvVar{
		{Key: "appVersionId", Content: "v3", Type: platform.ServiceEnvSystem}, coming[0],
	})
	r := branchReach(t, client, branchYAML("DATABASE_URL: "+ref), "v2")
	if want := map[string]string{"DATABASE_URL": branchEnvValue + "/db"}; !maps.Equal(r.overlay, want) {
		t.Errorf("the copy's servers start with %v while its pool builds, want its branch's values", slices.Sorted(maps.Keys(r.overlay)))
	}
}

// BE-SET — A copy gets each run variable its own zerops.yaml sets otherwise
// than the version its container was created from, resolved from the services
// and the Shared values of its project; what the two set alike is not set, so
// a copy of an existing pool goes on unchanged.
// witness: internal/ops/lease_branch_env.go | ours, theirs := expandedOver(rows, own), expandedOver(rows, deployed) → ours, theirs := own, deployed
func TestLeaseBranchEnv_BESet_WhatTheCopysOwnZeropsYamlSetsReachesTheCopy(t *testing.T) {
	t.Parallel()
	const url = "DATABASE_URL: ${db_connectionString}/${db_dbName}"
	deployed := []platform.ServiceEnvVar{{Key: "DATABASE_URL", Content: "${db_connectionString}/${db_dbName}"}, {Key: "MODE", Content: "dev"}}
	set := map[string]string{"DATABASE_URL": branchEnvValue + "/db"}
	for _, tc := range []struct {
		name    string
		yaml    string
		v1, v2  []platform.ServiceEnvVar
		version string
		want    map[string]string
	}{
		{name: "a first app's database", yaml: branchYAML(url), want: set},
		{name: "a changed value", yaml: branchYAML(url, "MODE: test"), v2: deployed, want: map[string]string{"MODE": "test"}},
		{name: "the pool's own setup", yaml: branchYAML(url, "MODE: dev"), v2: deployed, want: map[string]string{}},
		{name: "a container older than the pool's version", yaml: branchYAML(url), v2: deployed, version: "v1", want: set},
		{name: "a value built from another of the setup", yaml: branchYAML("NAME: ${db_dbName}", "URL: x/${NAME}"), want: map[string]string{"NAME": "db", "URL": "x/db"}},
		{name: "a value that reads a changed one", yaml: branchYAML("NAME: next", "URL: x/${NAME}"),
			v2:   []platform.ServiceEnvVar{{Key: "NAME", Content: "first"}, {Key: "URL", Content: "x/${NAME}"}},
			want: map[string]string{"NAME": "next", "URL": "x/next"}},
		{name: "Shared values", yaml: branchYAML("APP_KEY: ${APP_KEY_SECRET:-none}", "OTHER: ${HIDDEN}"), want: map[string]string{"APP_KEY": "shared-key", "OTHER": "hidden-key"}},
		{name: "a default and a modifier", yaml: branchYAML("A: ${db_missing:-none}", "B: ${db_dbName|upper}"), want: map[string]string{"A": "none", "B": "DB"}},
		{name: "beside a part the branch leases", yaml: branchYAML("HQ: http://hqstage/${db_dbName}"), want: map[string]string{"HQ": "http://node-id-7.runtime.hqpool.zerops/db"}},
		{name: "a part the branch does not lease", yaml: branchYAML("API: http://apistage:3000"), want: map[string]string{"API": "http://apistage:3000"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := branchReach(t, branchClient(tc.v1, tc.v2), tc.yaml, tc.version)
			if !maps.Equal(r.overlay, tc.want) || !slices.Equal(r.FromBranch, slices.Sorted(maps.Keys(tc.want))) {
				t.Errorf("overlay = %v, from the branch %v, left %v; want %v", r.overlay, r.FromBranch, r.why, tc.want)
			}
		})
	}
}

// BE-COMMAND — A command run in a copy gets the variables its dev servers get,
// an address moved to the branch's own copy among them though the branch sets
// none; one it cannot move there is named with why, one of a part the branch
// does not lease is not.
// witness: internal/ops/lease_branch_env.go | return reach.overlay, left, nil → return map[string]string{}, left, nil
func TestLeaseEnv_BECommand_ACommandReachesTheCopyItsServersReach(t *testing.T) {
	t.Parallel()
	lines := []string{"HQ_URL: http://hqstage:3000", "PUBLIC: ${HQ_URL}/v1", "API_URL: http://apistage:3000", "KEYED: ${HQ_URL}?key=${POOL_KEY}"}
	deployed := make([]platform.ServiceEnvVar, 0, len(lines))
	for _, line := range lines {
		name, value, _ := strings.Cut(line, ": ")
		deployed = append(deployed, platform.ServiceEnvVar{Key: name, Content: value})
	}
	client := branchClient(nil, deployed).WithServiceEnv("svc-web", []platform.ServiceEnvVar{
		{Key: "POOL_KEY", Content: "pool-key", Type: platform.ServiceEnvUser, Sensitive: true},
	})
	copies := devservertest.NewSupervised(siblingDeclaration)
	copies.YAML = branchYAML(lines...)
	deps := LeaseDeps{SSH: copies, Client: client, ProjectID: "p1", StateDir: wiringState(t), PoolParts: overlayParts}
	env, left, err := LeaseEnv(t.Context(), deps, "webpool-3")
	if err != nil {
		t.Fatal(err)
	}
	const hq = "http://node-id-7.runtime.hqpool.zerops:3000"
	if want := map[string]string{"HQ_URL": hq, "PUBLIC": hq + "/v1"}; !maps.Equal(env, want) {
		t.Errorf("env = %v, want %v", env, want)
	}
	if len(left) != 1 || !strings.Contains(left[0], "KEYED") || strings.Contains(left[0], "pool-key") {
		t.Errorf("left = %q, want one line naming KEYED and no value", left)
	}
}

// BE-UNREAD — A command whose project could not be read is told that an
// address may still be main's.
// witness: internal/ops/lease_branch_env.go | if len(reach.unread) > 0 { → if false {
func TestLeaseEnv_BEUnread_AFailedReadIsSaidBesideTheCommand(t *testing.T) {
	t.Parallel()
	client := branchClient(nil, []platform.ServiceEnvVar{{Key: "HQ_URL", Content: "http://hqstage:3000"}}).WithError("GetProject", errors.New("the platform does not answer"))
	copies := devservertest.NewSupervised(siblingDeclaration)
	copies.YAML = branchYAML("HQ_URL: http://hqstage:3000")
	deps := LeaseDeps{SSH: copies, Client: client, ProjectID: "p1", StateDir: wiringState(t), PoolParts: overlayParts}
	_, left, err := LeaseEnv(t.Context(), deps, "webpool-3")
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || !strings.Contains(left[0], "could not read the project") {
		t.Errorf("left = %q, want one line saying the project was not read", left)
	}
}

// BE-REFUSE — A reference to zcp's own service, a credential of zcp's or a
// pool's, the pool's own value, itself, a name nothing gives or a value the
// platform has not resolved sets nothing: the variable is named with why.
// witness: internal/ops/lease_branch_env.go | strings.HasPrefix(serviceType, zcpTypePrefix) || →
func TestLeaseBranchEnv_BERefuse_AReferenceNoCopyGetsSetsNothing(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"${zcp_ZCP_API_KEY}", "${queue_API_TOKEN}", "${ZCP_API_KEY}", "${ZCP_LAUNCH_TOKEN}", "${ZCP_LAUNCH_TOKEN_3F2A9C1E}", "${hostname}", "${KEY}", "${db_later}", "${db_missing}"} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			r := branchReach(t, branchClient(nil, nil), branchYAML("KEY: "+value), "")
			if len(r.overlay) != 0 || !slices.Equal(r.LeftToContainerEnv, []string{"KEY"}) || !strings.Contains(r.why["KEY"], value) {
				t.Errorf("overlay = %v, left %v; want KEY left naming %s", r.overlay, r.why, value)
			}
		})
	}
}

// BE-SILENT — No sentence, result or error of the overlay's way to the
// supervisor holds a value.
// witness: internal/ops/dev_server_supervisor.go | said = args[0] → _ = args[0]
func TestLeaseBranchEnv_BESilent_NothingSaysAValue(t *testing.T) {
	t.Parallel()
	r := branchReach(t, branchClient(nil, nil), branchYAML("DATABASE_URL: ${db_connectionString}"), "")
	_, err := supervisorCtl(t.Context(), refusingSSH{}, "webpool-3", r.ctlArgs()...)
	if err == nil {
		t.Fatal("want the ssh failure")
	}
	failure := sshFailureText(err)
	if !strings.Contains(failure, "connection reset") {
		t.Errorf("failure %q lost ssh's own words", failure)
	}
	said := r.sentence("webpool-3")
	if !strings.Contains(said, "DATABASE_URL") {
		t.Errorf("sentence %q does not name DATABASE_URL", said)
	}
	if strings.Contains(said+failure, "s3cret") {
		t.Errorf("a value is said: %q, %q", said, failure)
	}
}

type refusingSSH struct{ zeropsYamlSSH }

// ExecSSH loses the connection after the supervisor printed its state.
func (refusingSSH) ExecSSH(context.Context, string, string) ([]byte, error) {
	out := "{\n  \"env\": {\n    \"DATABASE_URL\": \"" + branchEnvValue + "\"\n  }\n}\nconnection reset"
	return []byte(out), &platform.SSHExecError{Hostname: "webpool-3", Output: out, Err: errors.New("exit status 255")}
}

// BE-START — A dev server's start hands the supervisor the branch's variables
// first, though no value names a part.
// witness: internal/ops/lease_wiring.go | return draftTable{}.reach(values, branch), nil → return draftTable{}.reach(leaseValues{}, branch), nil
func TestDevServer_BEStart_TheBranchsVariablesReachTheServerBeforeItStarts(t *testing.T) {
	t.Parallel()
	c := devservertest.NewSupervised(siblingDeclaration)
	c.YAML = branchYAML("MODE: test")
	result, err := ExecuteDevServer(t.Context(), c, branchClient(nil, nil), "p1", DevServerParams{
		Action: "start", Name: "web", Hostname: "webpool-3", StateDir: wiringState(t), PoolParts: overlayParts})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"MODE": "test"}; !maps.Equal(c.Env, want) {
		t.Errorf("the supervisor's overlay = %v, want %v", c.Env, want)
	}
	if result.Reaches == nil || !slices.Equal(result.Reaches.FromBranch, []string{"MODE"}) {
		t.Errorf("reaches = %+v, want MODE from the branch", result.Reaches)
	}
}

// BE-RUN — A command of `zcp run` gets the branch's variables from a file
// only its user reads, which the command's script removes; no command line
// holds a value. A container that cannot hold the file runs it without them.
// witness: internal/ops/service_run.go | "umask 077 && cat > " → "cat > "
func TestRunInService_BERun_VariablesReachTheCommandByAFileItRemoves(t *testing.T) {
	t.Parallel()
	ssh := &shellSSH{}
	var out strings.Builder
	exit, err := RunInService(t.Context(), ssh, "webpool-3", t.TempDir(), []string{"/bin/sh", "-c", "printf %s \"$DATABASE_URL\""}, NodeHeap{},
		map[string]string{"DATABASE_URL": "it's " + branchEnvValue}, strings.NewReader(""), &out, io.Discard)
	if err != nil || exit != 0 || out.String() != "it's "+branchEnvValue {
		t.Fatalf("exit %d, %v, out %q", exit, err, out.String())
	}
	if len(ssh.commands) != 2 || strings.Contains(strings.Join(ssh.commands, ""), "s3cret") {
		t.Errorf("commands %q hold a value", ssh.commands)
	}
	file := strings.TrimPrefix(ssh.commands[0], "umask 077 && cat > ")
	if _, err := os.Stat(strings.Trim(file, "'")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file %s stayed: %v", file, err)
	}
	if !strings.HasPrefix(ssh.commands[0], "umask 077 && cat > /tmp/") && !strings.HasPrefix(ssh.commands[0], "umask 077 && cat > '/tmp/") {
		t.Errorf("the variables' file is not its user's alone: %q", ssh.commands[0])
	}
	var said strings.Builder
	full := &shellSSH{full: true}
	exit, err = RunInService(t.Context(), full, "webpool-3", t.TempDir(), []string{"/bin/sh", "-c", "exit 3"}, NodeHeap{},
		map[string]string{"DATABASE_URL": branchEnvValue}, strings.NewReader(""), io.Discard, &said)
	if err != nil || exit != 3 || !strings.Contains(said.String(), "container's own") {
		t.Errorf("on a full disk: exit %d, %v, stderr %q; want the command run and the lack said", exit, err, said.String())
	}
}

// shellSSH runs each command in a local shell; full fails the first, as a full
// disk fails a write.
type shellSSH struct {
	commands []string
	full     bool
}

func (s *shellSSH) ExecSSHStdio(ctx context.Context, _, command string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	s.commands = append(s.commands, command)
	if s.full && len(s.commands) == 1 {
		return 1, nil
	}
	return runLocalShell(ctx, command, stdin, stdout, stderr)
}
