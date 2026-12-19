// Package mate holds everything shared by the pieces of ZCP that install,
// supervise and publish mate (Zerops Mate, a fork of T3 Code) inside a zcp
// container: the release manifest, the loopback port and public path prefix
// nginx serves it under, the filesystem paths, the `mate serve` argv, and the
// environment contract the mate server reads to recognise a Zerops project.
//
// mate rides in the zcp binary rather than in the platform's zcp@1 recipe: it is
// installed at birth by `zcp init` (a `run.init` command), supervised as
// zerops@mate.service, and reached through nginx on the container's existing
// 8080 origin. After birth zcp and the Mate update in place: the updater
// (internal/updater, `zcp-update.service`) installs, judges and commits or
// rolls back each new release while the container keeps running
// (docs/spec-mate.md §2.1e, §2.9 step 7).
//
// Kept to stdlib plus internal/runtime (the container's home rule),
// internal/schema (the canonical API host) and internal/hq (HQ identity and
// credential paths) on purpose: the init
// step, the process supervisor and the nginx renderer all read these values,
// and none of them should have to pull in the platform/ops stack for a port
// number.
package mate

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/update"
)

const (
	// PackageName is the published release asset's npm package name. The fork's
	// workspace package deliberately remains t3; that internal name does not
	// identify the artifact zcp downloads.
	PackageName = "zerops-mate"

	// BinName is the executable a release asset links under
	// node_modules/.bin — a property of the release (C-1), constant across
	// versions.
	BinName = "mate"
)

const (
	// ServePort is where the mate server listens. LoopbackHost, not 0.0.0.0:
	// the port is deliberately NOT a declared zcp@1 port, so the only way in
	// is nginx's BasePath location. One door (the Zerops-identity one the mate
	// server owns), never a second.
	ServePort = 3773

	// LoopbackHost is the interface ServePort binds.
	LoopbackHost = "127.0.0.1"

	// BasePath is the public path prefix nginx publishes mate under on the
	// container's 8080 origin, and the value the server reads from
	// EnvBasePath so the URLs it emits (assets, /ws, well-known) carry the
	// prefix. Both the nginx template and LaunchEnvLines read this constant,
	// so moving the prefix is one edit.
	BasePath = "/mate"

	// UnitName is the `zsc unit create` name; systemd renders it as
	// zerops@mate.service. Same primitive as the sshfs mounts.
	UnitName = "mate"

	// UnitFilePath is where `zsc unit create` writes the unit file. Its
	// presence is how `zcp init` tells "already registered" from "first boot"
	// — `zsc unit` has only create and remove, no idempotent upsert.
	UnitFilePath = "/usr/lib/systemd/system/zerops@" + UnitName + ".service"

	// UnitCommand is the ExecStart `zsc unit create` is handed: the zcp store's
	// last-good, the one zcp a judge passed (in-place updater design §2.1, INV2),
	// which execs a zcp candidate only while the update record judges it. A
	// unit's command is frozen at creation and units survive a container restart,
	// so everything else that can change between releases (the argv, the
	// environment) is resolved by this process at start time.
	UnitCommand = update.MateHome + "/.zcp/zcp/last-good/zcp service start " + UnitName

	// WorkspaceDir is the working directory mate bootstraps its project from:
	// the same /var/www every zcp agent already works in, with each mounted
	// dev service under /var/www/<hostname>. mate adapts to zcp's workspace,
	// never the other way round.
	WorkspaceDir = "/var/www"
)

// The environment contract the mate server reads to recognise a Zerops project.
// `zcp init` writes these to EnvFilePath while the full container environment
// is present; `zcp service start mate` merges the file over the unit's own
// environment. Only non-secret identifiers ever go in — never a token.
//
// EnvProjectID set and non-empty is THE signal that this server runs inside a
// Zerops project; nothing else votes. Without it the server keeps its upstream
// pairing behaviour.
const (
	EnvProjectID = "T3CODE_ZEROPS_PROJECT_ID"
	EnvAPIHost   = "T3CODE_ZEROPS_API_HOST"
)

// LiveEnvStorePath is the container's live service-environment snapshot: a
// root-owned, world-readable JSON object of string → string (~200 keys —
// PATH, ZCP_API_KEY, the ZEROPS_* ids, VSCODE_PASSWORD, the agent flags,
// …) that the platform rewrites on every service env change, a few seconds
// after the write (5–10 s measured, docs/spec-zerops-env-lifecycle.md §5), no
// restart. It is the SAME source a login shell is populated from.
//
// mate's process environment = this store + the T3CODE_* contract file, so the
// agents and `zcp` it spawns see what a login shell sees — the alternative,
// the unit's own os.Environ() under systemd, carries only HOME and PATH. The
// store is read once at unit start (`zcp service start mate`, see
// service.mateExtraEnv); a later service env change needs `sudo systemctl
// restart zerops@mate` (or a future re-read) to reach mate.
const LiveEnvStorePath = "/etc/zerops-zembed/env.json"

// LoadLiveEnv reads the container's live env store at path (see
// LiveEnvStorePath) and renders it as KEY=VALUE lines sorted by key, so a
// caller merging it into a child's environment gets a deterministic order.
// The store is a flat string-to-string object by contract; a value that is
// not a JSON string is rejected, same as a missing file or malformed JSON —
// all three are returned as an error, never silently dropped or coerced. The
// caller decides how to degrade (the mate supervisor logs one line and starts
// with the process environment only — see service.mateExtraEnv).
func LoadLiveEnv(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	values := make(map[string]string, len(raw))
	keys := make([]string, 0, len(raw))
	for key, val := range raw {
		var s string
		if err := json.Unmarshal(val, &s); err != nil {
			return nil, fmt.Errorf("%s: value for %q is not a string: %w", path, key, err)
		}
		values[key] = s
		keys = append(keys, key)
	}
	sort.Strings(keys)

	if len(keys) == 0 {
		return nil, nil
	}
	lines := make([]string, 0, len(keys))
	for _, key := range keys {
		lines = append(lines, key+"="+values[key])
	}
	return lines, nil
}

// InitMarkerRelPath is where `zcp init` records that it reached the end of its
// step list, relative to its baseDir — the .zcp/state/ convention the guided
// marker already uses. The file's CONTENT is the JSON body nginx serves at
// BasePath+"/healthz", so a client can tell "still initializing" from "broken" before it
// holds any credential.
const InitMarkerRelPath = ".zcp/state/init-complete"

// InitMarkerDir / InitMarkerPath are InitMarkerRelPath's ABSOLUTE production
// forms: the container's one state directory. nginx has no baseDir to join
// against, and `zcp init` always runs with baseDir "." from a WorkspaceDir cwd
// in production, so the two agree.
const (
	InitMarkerDir  = runtime.ContainerStateDir
	InitMarkerPath = InitMarkerDir + "/init-complete"
)

// InstallTimeout bounds one release download, npm install and smoke test
// where nothing else waits on it: the keep job, and a start with nothing
// installed yet. Measured live before release delivery: 55 s for the
// 198-package dependency install, 58 s cold end to end; three minutes leaves
// headroom for a slow registry. A start that has current uses
// StartStageTimeout instead.
const InstallTimeout = 3 * time.Minute

// Prefix is the npm prefix mate lives under. It lives under the service user's
// home so it survives a container restart (a redeploy replaces the container
// and loses it, which is the same fate as the server's own data).
//
// Everything below it is versioned (see VersionsDir/VersionDir/CurrentLink):
// Prefix() itself is never an npm prefix directly, only a version directory is.
func Prefix() string { return filepath.Join(runtime.HomeDir(), ".zcp", "mate") }

// VersionsDir holds one complete npm-install prefix per mate version ever
// activated on this container, each directory named for the npm package
// version it carries. StageRelease stages a new release into its own
// directory here before anything points at it — that is what keeps a failed
// or partial install from ever touching the version that was working.
func VersionsDir() string { return filepath.Join(Prefix(), "versions") }

// VersionDir is one version's complete npm prefix: everything
// `npm install --prefix` writes for that version, isolated from every other
// version so an update can stage, smoke-test and discard one without
// disturbing whichever version is currently live.
func VersionDir(version string) string { return filepath.Join(VersionsDir(), version) }

// CurrentLink is the symlink that names the version the unit starts. The start
// job repoints it atomically (build under a temp name, os.Rename onto this path),
// so an interrupted activation can never leave it dangling or half-written.
// It is the ONLY thing BinPath() resolves through — nothing outside this
// package should ever read a VersionDir() path directly.
func CurrentLink() string { return filepath.Join(Prefix(), "current") }

// binIn is the bundle entry point npm links inside one already-installed
// prefix directory (a VersionDir(), or historically Prefix() itself) —
// `npm install --prefix <dir>` always lands it at the same relative spot.
func binIn(dir string) string { return filepath.Join(dir, "node_modules", ".bin", BinName) }

// packageIn is the installed package's own directory under a version
// directory: where the server's runtime imports resolve from. Its bundled
// dependencies (node-pty, since mate 0.8.1) live in the package's own
// node_modules, one level below the prefix's, and Node finds both from here.
func packageIn(dir string) string { return filepath.Join(dir, "node_modules", PackageName) }

// BinPath is the bundle's entry point — what a supervised `mate serve` runs.
// It always resolves through CurrentLink(), so it names whichever version
// the start job last activated, with no version check and no network in the
// common case: that is what keeps a warm restart off the network, and what
// makes a dev build placed under a dev pin (zcp mate update <tarball>, through
// the updater) and a fetched release one code path.
func BinPath() string { return binIn(CurrentLink()) }

// EnvFilePath is where `zcp init` writes the environment contract. Deliberately
// OUTSIDE Prefix(): `npm install --prefix` owns everything under a version
// directory, and the dev loop reinstalls the bundle there.
func EnvFilePath() string { return filepath.Join(runtime.HomeDir(), ".zcp", "mate.env") }

// BaseDir is the mate server's data directory (threads, sessions, auth), passed
// as `--base-dir`. Under the home directory rather than a mount, so a restart
// keeps the history.
func BaseDir() string { return filepath.Join(runtime.HomeDir(), ".t3") }

// InstallArgs is the argv for the npm invocation that installs a downloaded
// release tarball into prefix (argv[0] included).
func InstallArgs(prefix, tarballPath string) []string {
	return []string{
		"npm", "install",
		"--prefix", prefix,
		"--no-audit", "--no-fund", "--loglevel=error",
		tarballPath,
	}
}

// downloadVerified is the download+verify half of installing a release:
// fetch releaseURL into a temporary file and check it against expectedSHA256
// before anything else ever reads it. The caller owns removing the file via
// the returned cleanup, called whether or not err is nil (a mismatch still
// leaves the corrupt download behind unless cleaned up here).

func downloadVerified(ctx context.Context, client *http.Client, releaseURL, expectedSHA256 string) (tarballPath string, cleanup func(), err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releaseURL, nil)
	if err != nil {
		return "", nil, fmt.Errorf("build mate release request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("download %s: %w", releaseURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", nil, fmt.Errorf("download %s: HTTP %s", releaseURL, resp.Status)
	}

	tarball, err := os.CreateTemp("", PackageName+"-*.tgz")
	if err != nil {
		return "", nil, fmt.Errorf("create temporary mate tarball: %w", err)
	}
	path := tarball.Name()
	cleanup = func() { _ = os.Remove(path) }

	hash := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tarball, hash), resp.Body); err != nil {
		_ = tarball.Close()
		cleanup()
		return "", nil, fmt.Errorf("download %s: %w", releaseURL, err)
	}
	if err := tarball.Close(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("close downloaded %s: %w", releaseURL, err)
	}

	actualSHA256 := fmt.Sprintf("%x", hash.Sum(nil))
	if !strings.EqualFold(actualSHA256, expectedSHA256) {
		cleanup()
		return "", nil, fmt.Errorf("SHA-256 mismatch for %s: expected %s, got %s", releaseURL, expectedSHA256, actualSHA256)
	}
	return path, cleanup, nil
}

// npmInstallTarball is the npm-invocation half of installing a release, into
// prefix. npm still resolves the tarball's runtime dependencies from its
// registry; downloading the package itself does not make this install
// offline-capable.

func npmInstallTarball(ctx context.Context, prefix, tarballPath string) error {
	args := InstallArgs(prefix, tarballPath)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec // argv is built from package constants plus a caller-controlled prefix/tarball path
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("npm install %s: %w", tarballPath, err)
	}
	return nil
}

// nativeAddonProbe opens the native addons the server loads through a runtime
// import rather than a static one. Kept as an ESM snippet because one of the
// bundle's packages is ESM-only and refuses `require` outright.
const nativeAddonProbe = `await import("node-pty"); await import("msgpackr-extract");`

// NativeAddonProbeArgs is the argv that runs nativeAddonProbe (argv[0]
// included). It resolves from the working directory the caller sets, which must
// be the installed package's directory (packageIn), the same place the server
// resolves its own runtime imports from.
func NativeAddonProbeArgs() []string {
	return []string{"node", "--input-type=module", "-e", nativeAddonProbe}
}

// smokeTestInstall confirms a freshly staged install both executes and can open
// its native addons, before it may go live.
//
// `<bin> --version` proves the entry point runs and everything it imports
// STATICALLY resolves. It says nothing about node-pty — the PTY behind every
// agent terminal — or msgpackr's native encoder, which the bundle reaches
// through a runtime import. The release manifest declares exactly those addons
// and nothing else (everything else is inlined into the bundle), so a manifest
// that stopped declaring one would install cleanly, answer `--version`, go live,
// and fail the first time somebody opened a terminal. Both halves run here so
// that failure lands on the staging directory, which is discarded, instead of on
// CurrentLink().
//
// It runs under the caller's deadline, never a clock of its own: how long it
// takes says nothing about the install. Zerops throttles a container whose
// memory is over its cgroup's memory.high (the granted RAM less the minimum
// free RAM, raised by the autoscaler in steps about 10-20 s apart), and then
// every process in it stalls. Measured on a 2-core Mate container
// (2026-11-12): `mate --version` takes 1.2-3.1 s unthrottled and made no
// progress in 60 s over memory.high; on a first boot memory.high started at
// 128 MiB and took 36 s to reach 896 MiB.

func smokeTestInstall(ctx context.Context, versionDir string) error {
	bin := binIn(versionDir)
	if err := exec.CommandContext(ctx, bin, "--version").Run(); err != nil {
		return fmt.Errorf("%s --version: %w", bin, err)
	}

	args := NativeAddonProbeArgs()
	probe := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec // argv is package constants only; the staged directory is the working directory, never an argument
	// node resolves a bare specifier passed to -e from the working directory.
	// Probing from the package directory, not the prefix, sees what the server
	// sees: a bundled dependency sits in the package's own node_modules and is
	// invisible from the prefix root (0.8.1 failed its smoke test that way).
	probe.Dir = packageIn(versionDir)
	if out, err := probe.CombinedOutput(); err != nil {
		return fmt.Errorf("native addons in %s: %w: %s", versionDir, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// InstallRelease downloads one release tarball, verifies its SHA-256, then
// npm-installs it into prefix. The caller owns ctx; the production caller
// bounds the download, npm and the smoke test together (InstallTimeout,
// StartStageTimeout).
func InstallRelease(ctx context.Context, client *http.Client, releaseURL, expectedSHA256, prefix string) error {
	if err := os.MkdirAll(prefix, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", prefix, err)
	}

	tarballPath, cleanup, err := downloadVerified(ctx, client, releaseURL, expectedSHA256)
	if err != nil {
		return err
	}
	defer cleanup()

	return npmInstallTarball(ctx, prefix, tarballPath)
}

// IsDevVersion reports whether v is a semver PRERELEASE — any version
// carrying a "-", e.g. "0.1.0-dev.ga1b2c3.20261214215710" (a dev build: <package
// version>-dev.g<git sha>.<build time>). That is what distinguishes a dev build from a
// tagged release: it stays only under an active dev pin (update.Due).
func IsDevVersion(v string) bool { return strings.Contains(v, "-") }

// BelowFloor reports whether v, a release or a dev build, is older than
// MinimumMateVersion. A dev build is judged by the release it was cut from
// (its version without the prerelease suffix), so one cut at or above the floor
// stays and one cut below it is no longer a build this zcp drives.
func BelowFloor(v string) bool {
	core, _, _ := strings.Cut(v, "-")
	return VersionOlder(core, MinimumMateVersion)
}

// BelowFloorError reports an installed bundle older than MinimumMateVersion.
type BelowFloorError struct {
	Installed string
	Minimum   string
}

func (e *BelowFloorError) Error() string {
	return fmt.Sprintf("installed mate %s is below the minimum %s this zcp drives", e.Installed, e.Minimum)
}

// InstalledVersion reads the version CurrentLink() resolves to, from npm's
// own package.json record for the installed package — never a side file zcp
// would have to keep honest itself. A missing link, a missing package.json,
// or an unparsable/empty version field is all reported as an error: there is
// no "no version" case that is not also "no usable install".
func InstalledVersion() (string, error) { return installedVersionIn(CurrentLink()) }

// RunningVersion is the Mate this container runs: on a crossed one the loader's committed Mate (npm's
// current link is no longer moved there), else InstalledVersion (review 12-13: two authorities).
func RunningVersion() (string, error) { return runningVersionIn(loader.Container(), CurrentLink()) }

func runningVersionIn(store loader.Store, link string) (string, error) {
	if st, err := store.ReadState(); err == nil {
		if c := st.Committed[loader.ComponentMate]; c.Version != "" {
			return c.Version, nil
		}
	}
	return installedVersionIn(link)
}

func installedVersionIn(dir string) (string, error) {
	pkg, path, err := installedPackageIn(dir)
	if err != nil {
		return "", err
	}
	if pkg.Version == "" {
		return "", fmt.Errorf("%s: version field is empty", path)
	}
	return pkg.Version, nil
}

// installedPackage is what zcp reads from the installed package's own
// package.json.
type installedPackage struct {
	Version string `json:"version"`
}

func installedPackageIn(dir string) (installedPackage, string, error) {
	path := filepath.Join(dir, "node_modules", PackageName, "package.json")
	var pkg installedPackage
	data, err := os.ReadFile(path)
	if err != nil {
		return pkg, path, fmt.Errorf("read %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return pkg, path, fmt.Errorf("parse %s: %w", path, err)
	}
	return pkg, path, nil
}

// DeclaredContract is mate.contract in the package.json of the Mate installed in dir (a VersionDir);
// 0 when the package declares none, as every Mate that predates the release loader does.
func DeclaredContract(dir string) (int, error) {
	path := filepath.Join(dir, "node_modules", PackageName, "package.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", path, err)
	}
	var pkg struct {
		Mate struct {
			Contract int `json:"contract"`
		} `json:"mate"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return 0, fmt.Errorf("parse %s: %w", path, err)
	}
	return pkg.Mate.Contract, nil
}

// HQIdentity is the identity hq.IdentityFrom reads from getenv, with HQ's
// origin resolved the one way every zcp process resolves it (spec-mate §3.5).
func HQIdentity(getenv func(string) string) hq.Identity {
	return hq.IdentityFrom(getenv, func() string { return defaultOrigin(LiveEnvStorePath) })
}

// defaultOrigin is HQ's origin when getenv names none: production when the
// live environment store reads and names none, nobody when it does not read,
// so a key meant for another HQ is never presented to production and a
// container outside Zerops asks no HQ unless told one.
func defaultOrigin(storePath string) string {
	if _, err := LoadLiveEnv(storePath); err != nil {
		return ""
	}
	return hq.ProductionOrigin
}

// Replacing says what StageRelease does with a directory that holds the
// version but fails its smoke test.
type Replacing bool

const (
	// ReplaceFailing downloads it afresh: the keep job and a first install,
	// which have the time.
	ReplaceFailing Replacing = true
	// KeepFailing leaves it as it is and fails: the start job with a current,
	// which leaves the download to the keep job and starts current.
	KeepFailing Replacing = false
)

// StageRelease makes versions/<version> a complete, smoke-tested install of
// release, without moving current. A directory that already holds the version
// and passes the smoke test is kept, so the keep job's download and the start
// job's share one; one that fails it is replaced only under ReplaceFailing.
// Otherwise the release's tarball is downloaded into it afresh, which needs
// release.URL; ctx bounds the download, the npm install and every smoke test
// together. The directory current or last-good names is never replaced. Any
// failure removes the half-built directory.
//
// Only a smoke test that ran to its end and failed makes an install failing.
// One ctx ended says nothing about it, and nothing is downloaded on the
// expired ctx. An install just downloaded is left as it is, because its smoke
// test had only what the download left of ctx. An existing directory, whose
// smoke test had all of ctx, is left as it is under KeepFailing and removed
// under ReplaceFailing for the next run to download afresh: an install whose
// smoke test hangs on every run is replaced on the second run, and a slow
// download never turns into a download on every run.
func StageRelease(ctx context.Context, release Manifest, replace Replacing) error {
	versionDir := VersionDir(release.Version)
	if version, err := installedVersionIn(versionDir); err == nil && version == release.Version {
		err := smokeTestInstall(ctx, versionDir)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return smokeCut(ctx, versionDir, replace)
		}
		if replace == KeepFailing {
			return fmt.Errorf("%s fails its smoke test: %w; left for the keep job", versionDir, err)
		}
	}
	if link := linkNaming(versionDir); link != "" {
		return fmt.Errorf("%s fails its smoke test and is what %s names; not replaced", versionDir, link)
	}
	if release.URL == "" {
		return fmt.Errorf("mate %s is not downloaded, and the release list does not name it", release.Version)
	}
	if err := os.RemoveAll(versionDir); err != nil {
		return fmt.Errorf("clear partial %s: %w", versionDir, err)
	}

	if err := InstallRelease(ctx, httpc.ByContext(), release.URL, release.SHA256, versionDir); err != nil {
		_ = os.RemoveAll(versionDir)
		return err
	}

	if err := smokeTestInstall(ctx, versionDir); err != nil {
		if ctx.Err() != nil {
			return smokeCut(ctx, versionDir, KeepFailing)
		}
		_ = os.RemoveAll(versionDir)
		return fmt.Errorf("smoke test %s: %w", versionDir, err)
	}

	return nil
}

// PrefoldRelease runs a staged version's `mate prefold` on the Mate's database while the running
// Mate serves: the staged build folds every engine record into snapshots of its own state shape,
// beside the running build's, so its boot after the restart folds only what came since. Without
// it, a release that changes a state shape folds each record's whole history at boot: 18 s of
// engine start on the largest Mates (0.16.554, two of them), growing with their history. On a
// seed of that size (200k events, 277 KB state) the prefold took 2.5-3.5 s and the boot after it
// 9 ms; its heap is capped at 256 MiB (552 MiB resident uncapped, 345 MiB at 192, the same time)
// and it runs at nice 19 behind the serving Mate.
//
// It only saves the boot time: the staged build reports `skipped` when the database's engine
// migrations are not its own (its boot migrates first), and a bundle without the command, an
// error or ctx's end leave the fold to the boot as before. The caller logs the error and goes on.
// It returns the command's last line, its JSON report.
func PrefoldRelease(ctx context.Context, version string) (string, error) {
	bin := binIn(VersionDir(version))
	cmd := exec.CommandContext(ctx, "nice", "-n", "19", bin, "prefold", "--base-dir", BaseDir())
	cmd.Env = append(os.Environ(), "NODE_OPTIONS=--max-old-space-size=256")
	out, err := cmd.CombinedOutput()
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	last := lines[len(lines)-1]
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("prefold %s: the deadline ended it: %w", version, context.Cause(ctx))
		}
		return "", fmt.Errorf("prefold %s: %w: %s", version, err, last)
	}
	return last, nil
}

// smokeCut ends StageRelease after a smoke test ctx ended before it finished:
// under ReplaceFailing the install is removed for the next run to download
// afresh, unless current or last-good names it; under KeepFailing, which is
// also how an install just downloaded is treated, it is left as it is. Its
// error names the deadline, not the kill os/exec reports for the child (the
// same words an out-of-memory kill produces).
func smokeCut(ctx context.Context, versionDir string, replace Replacing) error {
	left := "left as it is"
	if replace == ReplaceFailing && linkNaming(versionDir) == "" {
		if err := os.RemoveAll(versionDir); err != nil {
			return fmt.Errorf("the deadline ended the smoke test of %s before it finished; remove it: %w", versionDir, err)
		}
		left = "removed, the next run downloads it afresh"
	}
	return fmt.Errorf("the deadline ended the smoke test of %s before it finished; %s: %w", versionDir, left, context.Cause(ctx))
}

// linkNaming is the name of the link, current or last-good, that names
// versionDir, or "" when neither does.
func linkNaming(versionDir string) string {
	for _, link := range []string{CurrentLink(), LastGoodLink()} {
		if dir, err := linkedVersionDir(link); err == nil && filepath.Clean(dir) == filepath.Clean(versionDir) {
			return filepath.Base(link)
		}
	}
	return ""
}

// activate atomically repoints CurrentLink() at versionDir: build a
// relative-target symlink under a temporary name in Prefix(), then
// os.Rename it onto CurrentLink(). A crash or failure between those two
// steps leaves either the old link (rename never happened) or the new one
// (rename is atomic on the same filesystem) — never a partially written
// link. A relative target keeps the layout portable if Prefix() itself ever
// moves.
func activate(versionDir string) error {
	return replaceLink(CurrentLink(), versionDir)
}

// versionEntry names one VersionsDir() entry for pruneOldVersions' sort.
type versionEntry struct {
	name    string
	modTime time.Time
}

// pruneOldVersions removes every VersionsDir() entry except the live one
// (liveVersion, never removed regardless of age) and the single most
// recently modified OTHER release — two kept in the common case. A dev
// build's directory is never that other one: once a release replaced it as
// last-good nothing runs it again, and it is removed. Best-effort: a listing or removal failure is
// silently skipped, never fatal to the install that just succeeded.
func pruneOldVersions(liveVersion string) {
	entries, err := os.ReadDir(VersionsDir())
	if err != nil {
		return
	}

	var versions []versionEntry
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		versions = append(versions, versionEntry{name: e.Name(), modTime: info.ModTime()})
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i].modTime.After(versions[j].modTime) })

	keep := map[string]bool{liveVersion: true}
	if lastGood, err := os.Readlink(LastGoodLink()); err == nil {
		keep[filepath.Base(lastGood)] = true
	}
	for _, v := range versions {
		if len(keep) >= 2 {
			break
		}
		if _, err := parseSemver(v.name); err == nil && !IsDevVersion(v.name) {
			keep[v.name] = true
		}
	}
	for _, v := range versions {
		if !keep[v.name] {
			_ = os.RemoveAll(filepath.Join(VersionsDir(), v.name))
		}
	}
}

// ServeArgv is the supervised command (argv[0] included) for the mate server.
//
// It carries no flag whose support depends on the installed bundle: the mate
// CLI treats an unknown flag as a fatal parse error, and a launch may start a
// bundle nothing has vetted — a kept dev build, or what is installed after an
// install failed. The public prefix rides EnvBasePath instead
// (LaunchEnvLines), which every mate release since v0.1.0 reads.
//
// The working directory is a POSITIONAL argument and
// --auto-bootstrap-project-from-cwd is a boolean flag (apps/server/src/cli/
// config.ts): the directory must never be written as that flag's value.
func ServeArgv(bin string) []string {
	return []string{
		bin, "serve",
		"--mode", "web",
		"--host", LoopbackHost,
		"--port", strconv.Itoa(ServePort),
		"--base-dir", BaseDir(),
		"--no-browser",
		"--auto-bootstrap-project-from-cwd",
		WorkspaceDir,
	}
}

// EnvBasePath is the server's public prefix as its environment states it —
// the same setting as the CLI's --base-path, which zcp does not pass. Both
// arrived in one mate release, before v0.1.0.
const EnvBasePath = "T3CODE_BASE_PATH"

// LaunchEnvLines is what a mate launch adds to the server's environment on
// top of the live env store and the identity contract: its public prefix, the
// status file it reads a new Mate's setup from (status.go), the file it reports
// its boot progress in (BootFilePath), and the file it writes its link and
// the builds to take in (docs/mate-contract.md).
func LaunchEnvLines() []string {
	return []string{
		EnvBasePath + "=" + BasePath,
		"ZCP_MATE_BOOT_FILE=" + BootFilePath(),
		EnvStatusFile + "=" + DefaultStatusFilePath(),
		"ZCP_MATE_STATE_FILE=" + hq.MateStatePath(),
	}
}

// EnvLines renders the environment contract as KEY=VALUE entries.
func EnvLines(projectID, apiHost string) []string {
	return []string{
		EnvProjectID + "=" + projectID,
		EnvAPIHost + "=" + apiHost,
	}
}

// ParseEnvFile reads the KEY=VALUE entries `zcp init` wrote, skipping blank
// lines and comments. A read failure is returned, not swallowed: the caller
// decides (the supervisor logs it and starts mate anyway).
func ParseEnvFile(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			continue
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return lines, nil
}

// ResolveAPIHost normalizes ZCP_API_KEY's companion ZCP_API_HOST into the bare
// host the mate server joins its API base from (https://<host>/api/rest/public):
// empty falls back to the canonical host, a scheme and a trailing slash are
// stripped, an explicit port is kept.
func ResolveAPIHost(raw string) string {
	host := strings.TrimSpace(raw)
	if host == "" {
		return schema.CanonicalAPIHost
	}
	host = strings.TrimSuffix(host, "/")
	if idx := strings.Index(host, "://"); idx >= 0 {
		host = host[idx+len("://"):]
	}
	if host == "" {
		return schema.CanonicalAPIHost
	}
	return host
}
