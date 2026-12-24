// Tests for: ops/lease_dependencies.go — what an acquire installs where the
// repository declares no `prepare` (docs/spec-workflows.md §8 DP-14).
package ops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/testexec"
)

// checkoutHolding is a lease's checkout as the acquire's read answers it: the
// package managers of the container, the lock files and tracked dependency
// folders of the commit, and its declaration ("" for none).
func checkoutHolding(managers, locks, tracked, decl string) string {
	var b strings.Builder
	for kind, names := range map[string]string{"has": managers, "lock": locks, "tracked": tracked} {
		for name := range strings.FieldsSeq(names) {
			b.WriteString(kind + " " + name + "\n")
		}
	}
	b.WriteString("@@zcp-devsup dependencies 0\n")
	if decl == "" {
		return b.String() + "@@zcp-devsup declaration 1\n"
	}
	return b.String() + decl + "\n@@zcp-devsup declaration 0\n"
}

// acquireOf acquires a lease whose checkout answers read and returns its view.
func acquireOf(t *testing.T, read string) LeaseView {
	t.Helper()
	fx := newLeaseFixture(t)
	fx.swarm.acquired = acquiredAs(3)
	ssh := &leaseSSH{}
	container := acquireContainer("", "", nil, "@@zcp-devsup check 2\n@@zcp-devsup started 0\n")
	ssh.setHandler(func(host, command string) ([]byte, error) {
		if strings.Contains(command, "@@zcp-devsup declaration") {
			return []byte(read), nil
		}
		return container(host, command)
	})
	fx.deps.SSH = ssh
	view, err := LeaseAcquire(context.Background(), fx.deps, testPoolHost, testRepo, "feature")
	if err != nil {
		t.Fatal(err)
	}
	return view
}

// witness: internal/ops/lease_dependencies.go | servers = decl.ForService(pool) → servers = decl.Servers
func TestLeaseAcquire_LPDeps_InstallsTheLockFileNearestItsServersBeforeTheyStart(t *testing.T) {
	t.Parallel()
	const (
		managers = "npm pnpm yarn"
		npm      = "npm install --no-save --include=dev --prefer-offline --no-audit --no-fund"
		pnpm     = "CI=true pnpm install --frozen-lockfile --prod=false --prefer-offline"
		yarn     = "yarn install --frozen-lockfile --production=false --prefer-offline"
		bun      = "bun install --frozen-lockfile"
		composer = "composer install --no-interaction --no-progress"
	)
	server := func(name, more string) string { return `{"name":"` + name + `","command":"npm run dev"` + more + "}" }
	declares := func(servers ...string) string {
		return `{"version":1,"servers":[` + strings.Join(servers, ",") + "]}"
	}
	for name, tt := range map[string]struct {
		managers, locks, tracked, decl string
		want                           string
	}{
		"npm in the root":                  {managers, "package-lock.json", "", declares(server("web", "")), npm},
		"npm shrinkwrap beside its lock":   {managers, "npm-shrinkwrap.json package-lock.json", "", declares(server("web", "")), npm},
		"pnpm workspace, server in a part": {managers, "pnpm-lock.yaml", "", declares(server("web", `,"cwd":"apps/web"`)), pnpm},
		"yarn 1":                           {managers, "yarn.lock", "", declares(server("web", "")), yarn},
		"yarn 4":                           {managers, ".yarnrc.yml yarn.lock", "", declares(server("web", "")), "yarn install --immutable"},
		"bun":                              {"bun", "bun.lock", "", declares(server("web", "")), bun},
		"composer and npm":                 {"composer npm", "composer.lock package-lock.json", "", declares(server("web", "")), composer + " && " + npm},
		"the nearest of two":               {managers, "package-lock.json web/yarn.lock", "", declares(server("web", `,"cwd":"web/client"`)), "cd 'web' && " + yarn},
		"two folders": {
			managers, "api/package-lock.json web/package-lock.json", "",
			declares(server("api", `,"cwd":"api"`), server("web", `,"cwd":"web"`), server("docs", `,"cwd":"web/docs"`)),
			"(cd 'api' && " + npm + ") && (cd 'web' && " + npm + ")",
		},
		"no declaration: the root":        {managers, "package-lock.json web/yarn.lock", "", "", npm},
		"servers of another pool":         {managers, "package-lock.json", "", declares(server("api", `,"service":"otherpool"`)), ""},
		"no lock file":                    {managers, "web/yarn.lock", "", declares(server("web", "")), ""},
		"a manager the container lacks":   {"", "package-lock.json", "", declares(server("web", "")), ""},
		"only one of two is there":        {"npm", "bun.lock package-lock.json", "", declares(server("web", "")), npm},
		"dependencies tracked in git":     {managers, "package-lock.json", "node_modules", declares(server("web", "")), ""},
		"tracked elsewhere":               {managers, "package-lock.json", "web/node_modules", declares(server("web", "")), npm},
		"a declared prepare stands alone": {managers, "package-lock.json", "", `{"version":1,"prepare":"make deps","servers":[]}`, "make deps"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			view := acquireOf(t, checkoutHolding(tt.managers, tt.locks, tt.tracked, tt.decl))
			var got string
			if view.Prepare != nil {
				got = view.Prepare.Command
			}
			if got != tt.want {
				t.Errorf("installed with %q, want %q", got, tt.want)
			}
			if view.Note != "" {
				t.Errorf("note = %q, want none", view.Note)
			}
		})
	}
}

// witness: internal/ops/lease_dependencies.go | if len(js) > 1 { → if len(js) > 2 {
func TestLeaseAcquire_LPDepsTwo_AsksWhichPackageManagerIsMeant(t *testing.T) {
	t.Parallel()
	view := acquireOf(t, checkoutHolding("npm yarn", "package-lock.json yarn.lock", "", ""))
	if view.Prepare != nil {
		t.Errorf("installed with %q, want nothing", view.Prepare.Command)
	}
	for _, want := range []string{"package-lock.json", "yarn.lock", "`prepare`"} {
		if !strings.Contains(view.Note, want) {
			t.Errorf("note %q lacks %q", view.Note, want)
		}
	}
}

// witness: internal/ops/lease_dependencies.go | sed 's|^|/|' | { → sed 's|^|#|' | {
func TestLeaseInstall_LPDepsClean_LeavesNoUnsavedWork(t *testing.T) {
	t.Parallel()
	bin, dir := t.TempDir(), t.TempDir()
	npm := "#!/bin/sh\nmkdir -p node_modules/ms part/node_modules/ms && echo x > node_modules/ms/index.js && echo x > part/node_modules/ms/index.js\necho half >&2\nexit 1\n"
	files := map[string]string{
		filepath.Join(bin, "npm"):                       npm,
		filepath.Join(dir, "web", "package-lock.json"):  "{}",
		filepath.Join(dir, "web", "part", "index.js"):   "x",
		filepath.Join(dir, "docs", "vendor", "note.md"): "x",
	}
	for name, content := range files {
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := testexec.WriteFile(name, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-qm", "main")
	ssh := &leaseSSH{}
	ssh.setHandler(func(host, command string) ([]byte, error) {
		cmd := exec.CommandContext(context.Background(), "sh", "-c", strings.ReplaceAll(command, shellQuote(LeaseWorkDir), shellQuote(dir))) //nolint:gosec // running the composed command is the test
		cmd.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			return out, &platform.SSHExecError{Hostname: host, Output: string(out), Err: err}
		}
		return out, nil
	})

	read, note := readLeaseCheckout(context.Background(), ssh, "devpool-3", "")
	if note != "" {
		t.Fatal(note)
	}
	if !read.dependencies.tracked["docs/vendor"] {
		t.Errorf("tracked = %v, want docs/vendor", read.dependencies.tracked)
	}
	read.declaration = &devsup.Declaration{Servers: []devsup.Server{{Name: "web", Cwd: "web/part"}}}
	step, note := read.prepareStep("devpool")
	if note != "" {
		t.Fatal(note)
	}
	p, _ := runLeasePrepare(context.Background(), ssh, "devpool-3", step, nil)
	if p.OK || p.ExitCode != 1 || p.Output != "half" {
		t.Errorf("the failed install reports %+v, want exit 1 and its output", p)
	}
	if _, err := os.Stat(filepath.Join(dir, "web", "node_modules", "ms", "index.js")); err != nil {
		t.Error(err)
	}
	unsaved, err := ssh.ExecSSH(context.Background(), "devpool-3", leaseUnsavedFilesCommand())
	if err != nil || len(unsaved) != 0 {
		t.Errorf("unsaved work = %q (%v), want none", unsaved, err)
	}
}
