// Tests for: ops/lease_dependencies.go — what an acquire installs where the
// repository declares no `prepare` (docs/spec-workflows.md §8 DP-14).
package ops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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
	return acquireIn(t, newLeaseFixture(t), read)
}

func acquireIn(t *testing.T, fx *leaseFixture, read string) LeaseView {
	t.Helper()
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
		"npm in the root":                   {managers, "package-lock.json", "", declares(server("web", "")), npm},
		"npm shrinkwrap beside its lock":    {managers, "npm-shrinkwrap.json package-lock.json", "", declares(server("web", "")), npm},
		"pnpm workspace, server in a part":  {managers, "pnpm-lock.yaml", "", declares(server("web", `,"cwd":"apps/web"`)), pnpm},
		"yarn 1":                            {managers, "yarn.lock", "", declares(server("web", "")), yarn},
		"a lock file of yarn 4":             {managers, "yarn.lock", "", declares(server("web", "")), "yarn install --immutable"},
		"bun":                               {"bun", "bun.lock", "", declares(server("web", "")), bun},
		"composer and npm":                  {"composer npm", "composer.lock package-lock.json", "", declares(server("web", "")), "(" + composer + "); (" + npm + ")"},
		"each kind from its nearest folder": {"composer pnpm", "api/composer.lock pnpm-lock.yaml", "", declares(server("api", `,"cwd":"api"`)), "(cd 'api' && " + composer + "); (" + pnpm + ")"},
		"the nearest of two":                {managers, "package-lock.json web/yarn.lock", "", declares(server("web", `,"cwd":"web/client"`)), "cd 'web' && " + yarn},
		"two folders": {
			managers, "api/package-lock.json web/package-lock.json", "",
			declares(server("api", `,"cwd":"api"`), server("web", `,"cwd":"web"`), server("docs", `,"cwd":"web/docs"`)),
			"(cd 'api' && " + npm + "); (cd 'web' && " + npm + ")",
		},
		"no declaration: the root":        {managers, "package-lock.json web/yarn.lock", "", "", npm},
		"servers of another pool":         {managers, "package-lock.json", "", declares(server("api", `,"service":"otherpool"`)), ""},
		"no lock file":                    {managers, "web/yarn.lock", "", declares(server("web", "")), ""},
		"a manager the container lacks":   {"", "package-lock.json", "", declares(server("web", "")), ""},
		"nor the folder above's instead":  {"npm", "package-lock.json web/yarn.lock", "", declares(server("web", `,"cwd":"web"`)), ""},
		"only one of two is there":        {"npm", "bun.lock package-lock.json", "", declares(server("web", "")), npm},
		"dependencies tracked in git":     {managers, "package-lock.json", "node_modules", declares(server("web", "")), ""},
		"tracked elsewhere":               {managers, "package-lock.json", "web/node_modules", declares(server("web", "")), npm},
		"a declared prepare stands alone": {managers, "package-lock.json", "", `{"version":1,"prepare":"make deps","servers":[]}`, "make deps"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			read := checkoutHolding(tt.managers, tt.locks, tt.tracked, tt.decl)
			if strings.Contains(name, "yarn 4") {
				read = "modern yarn.lock\n" + read
			}
			view := acquireOf(t, read)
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

// witness: internal/ops/lease_dependencies.go | if !found { → if !found && false {
// witness: internal/ops/lease_dependencies.go | len(servers) == 0 && len(c.manifests) != 0 → false
// witness: internal/ops/lease_dependencies.go | if c.changed[path.Join(dir, name)] { → if false {
// witness: internal/ops/lease_dependencies.go | if c.changed[path.Join(dir, name)] { → if true {
func TestLeaseAcquire_LPDepsNew_InstallsAnAppWithoutALockFileFromItsManifest(t *testing.T) {
	t.Parallel()
	const (
		npm = "npm install --include=dev --no-audit --no-fund"
		tid = "go mod tidy"
	)
	for name, tt := range map[string]struct {
		managers, locks, manifests, cwd, want string
		older                                 bool
		changed                               string
	}{
		"npm":                                 {"npm", "", "package.json", ".", npm, false, ""},
		"go":                                  {"go", "", "go.mod", ".", tid, false, ""},
		"the server's own folder":             {"npm", "", "package.json web/package.json", "web", "cd 'web' && " + npm, false, ""},
		"a lock file goes first":              {"npm", "package-lock.json", "web/package.json", "web", "npm install --no-save --include=dev --prefer-offline --no-audit --no-fund", false, ""},
		"a lock file of a manager it has not": {"npm", "yarn.lock", "package.json", ".", "", false, ""},
		"no server declared yet":              {"npm", "", "package.json", "", npm, false, ""},
		"an app that stands":                  {"npm", "", "package.json", ".", "", true, ""},
		"a second part, acquired later":       {"npm", "", "package.json web/package.json", "web", "cd 'web' && " + npm, true, "web/package.json"},
		"a branch that changed another part":  {"npm", "", "package.json web/package.json", "web", "", true, "api/package.json"},
		"no npm in the container":             {"", "", "package.json", ".", "", false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var manifests strings.Builder
			for m := range strings.FieldsSeq(tt.manifests) {
				manifests.WriteString("manifest " + m + "\n")
			}
			if tt.changed != "" {
				manifests.WriteString("changed " + tt.changed + "\n")
			}
			fx := newLeaseFixture(t)
			fx.deps.NewApp = !tt.older
			servers := `{"name":"web","command":"x","cwd":"` + tt.cwd + `"}`
			if tt.cwd == "" {
				servers = ""
			}
			view := acquireIn(t, fx, manifests.String()+checkoutHolding(tt.managers, tt.locks, "", `{"version":1,"servers":[`+servers+`]}`))
			var got string
			if view.Prepare != nil {
				got = view.Prepare.Command
			}
			if got != tt.want {
				t.Errorf("installed with %q, want %q", got, tt.want)
			}
		})
	}
}

// witness: internal/ops/lease_dependencies.go | "}" + goSum + → "}" + goManifest +
// witness: internal/ops/lease_dependencies.go | sed 's/^/changed /' → sed 's/^/kept /'
func TestLeaseDependenciesRead_LPDepsName_NamesTheManifestsWithoutALockFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"web/package.json":    `{"dependencies":{"pg":"8"}}`,
		"tools/package.json":  `{"devDependencies":{"vite":"8"}}`,
		"plain/package.json":  `{"scripts":{"start":"node ."}}`,
		"pinned/package.json": `{"packageManager":"pnpm@11","dependencies":{"pg":"8"}}`,
		"api/go.mod":          "module api\n",
		"done/go.mod":         "module done\n",
		"done/go.sum":         "",
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-qm", "main")
	gitIn(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, "web", "package.json"), []byte(`{"dependencies":{"pg":"9"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "commit", "-qam", "branch")
	out, err := exec.CommandContext(context.Background(), "sh", "-c", leaseDependenciesRead(dir)).Output() //nolint:gosec // running the composed command is the test
	if err != nil {
		t.Fatal(err)
	}
	read := parseCheckoutDependencies(string(out))
	if changed := read.ofBranch(); !reflect.DeepEqual(changed, map[string][]string{"web": {"package.json"}}) {
		t.Errorf("the branch's own manifests = %v, want web's alone", changed)
	}
	got := read.manifests
	want := map[string][]string{"web": {"package.json"}, "tools": {"package.json"}, "api": {"go.mod"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("manifests = %v, want %v", got, want)
	}
}

// witness: internal/ops/lease_dependencies.go | if len(locks) > 1 { → if len(locks) > 2 {
func TestLeaseAcquire_LPDepsTwo_AsksWhichPackageManagerIsMeant(t *testing.T) {
	t.Parallel()
	view := acquireOf(t, checkoutHolding("composer npm yarn", "composer.lock package-lock.json yarn.lock", "", ""))
	if view.Prepare == nil || strings.Contains(view.Prepare.Command, "npm") || !strings.Contains(view.Prepare.Command, "composer") {
		t.Errorf("installed with %+v, want Composer alone", view.Prepare)
	}
	for _, want := range []string{"package-lock.json", "yarn.lock", "`prepare`"} {
		if !strings.Contains(view.Note, want) {
			t.Errorf("note %q lacks %q", view.Note, want)
		}
	}
}

// installedCheckout runs the acquire's read and install for real in a
// repository whose web part's npm fails, whose api part has a lock file of
// yarn 4 and whose php part has Composer's; none ignores its dependencies.
func installedCheckout(t *testing.T) (dir string, p *LeasePrepare, note string, ssh *leaseSSH) {
	t.Helper()
	bin := t.TempDir()
	dir = t.TempDir()
	for name, content := range map[string]string{
		filepath.Join(bin, "npm"):                       "#!/bin/sh\nmkdir -p node_modules/ms part/node_modules/ms && echo x > node_modules/ms/index.js && echo x > part/node_modules/ms/index.js\necho half >&2\nexit 1\n",
		filepath.Join(bin, "yarn"):                      "#!/bin/sh\nmkdir node_modules && echo \"$@\" > node_modules/ran\necho whole\n",
		filepath.Join(bin, "composer"):                  "#!/bin/sh\nmkdir vendor && echo x > vendor/autoload.php\n",
		filepath.Join(dir, "php", "composer.json"):      "{}",
		filepath.Join(dir, "php", "composer.lock"):      "{}",
		filepath.Join(dir, "web", "package-lock.json"):  "{}",
		filepath.Join(dir, "web", "part", "index.js"):   "x",
		filepath.Join(dir, "api", "yarn.lock"):          "__metadata:\n  version: 8\n",
		filepath.Join(dir, "docs", "vendor", "note.md"): "x",
	} {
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
	ignore := exec.CommandContext(t.Context(), "sh", "-c", leaseIgnoreCommand()) //nolint:gosec // running the composed command is the test
	ignore.Dir = dir
	if out, err := ignore.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	ssh = &leaseSSH{}
	ssh.setHandler(func(host, command string) ([]byte, error) {
		cmd := exec.CommandContext(context.Background(), "sh", "-c", strings.ReplaceAll(command, shellQuote(LeaseWorkDir), shellQuote(dir))) //nolint:gosec // running the composed command is the test
		cmd.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			return out, &platform.SSHExecError{Hostname: host, Output: string(out), Err: err}
		}
		return out, nil
	})
	read, open := readLeaseCheckout(context.Background(), ssh, "devpool-3", "")
	if !read.dependencies.tracked["docs/vendor"] {
		t.Errorf("tracked = %v, want docs/vendor", read.dependencies.tracked)
	}
	read.declaration = &devsup.Declaration{Servers: []devsup.Server{{Name: "web", Cwd: "web/part"}, {Name: "api", Cwd: "api"}, {Name: "php", Cwd: "php"}}}
	step, two := read.prepareStep("devpool")
	if open != "" || two != "" || !step.chosen {
		t.Fatalf("step = %+v, notes %q %q", step, open, two)
	}
	p, note = runLeasePrepare(context.Background(), ssh, "devpool-3", "devpool", step, nil)
	return dir, p, note, ssh
}

// witness: internal/ops/lease_dependencies.go | { zcp_failed=$?; → { exit $?;
func TestLeaseInstall_LPDepsEach_AFailedInstallStopsNoOther(t *testing.T) {
	t.Parallel()
	dir, p, note, _ := installedCheckout(t)
	if p.OK || p.ExitCode != 1 || p.Output != "half" {
		t.Errorf("reported %+v, want exit 1 and the failed install's output alone", p)
	}
	if !strings.Contains(note, "`prepare`") {
		t.Errorf("note %q does not say how to declare another command", note)
	}
	if ran, err := os.ReadFile(filepath.Join(dir, "api", "node_modules", "ran")); err != nil || string(ran) != "install --immutable\n" {
		t.Errorf("the other install ran %q (%v), want yarn 4's", ran, err)
	}
}

// witness: internal/ops/lease_dependencies.go | --exclude-per-directory=.gitignore → --exclude-standard
// witness: internal/ops/lease_dependencies.go | printf '/%s\n' "$zcp_dir" >> → printf '#%s\n' "$zcp_dir" >>
func TestLeaseInstall_LPDepsClean_LeavesNoUnsavedWork(t *testing.T) {
	t.Parallel()
	_, _, note, ssh := installedCheckout(t)
	out, err := ssh.ExecSSH(context.Background(), "devpool-3", leaseUnsavedFilesCommand())
	if unsaved := parseUnsavedWork(string(out)); err != nil || unsaved.any() {
		t.Errorf("unsaved work = %+v (%v), want none", unsaved, err)
	}
	for _, want := range []string{"api/node_modules", "web/node_modules", "web/part/node_modules", "php/vendor", ".gitignore"} {
		if !strings.Contains(note, want) {
			t.Errorf("note %q lacks %q", note, want)
		}
	}
}
