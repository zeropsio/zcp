// Package crossing moves a Mate container from zcp's in-place updater to the release loader
// (loader design section 10, section 20.1 rule 2, C10): it installs the bootstrap and the loader
// this zcp carries, leaves the loader what today's updater knows as import.json, enables the
// loader's units through mate-boot and only then retires today's units. Every step is idempotent,
// so a crossing cut short anywhere is finished by the next call; the loader's own state.json ends
// it.
package crossing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/release"
)

// Unit is the transient unit the crossing runs in, outside every unit it retires.
const Unit = "mate-cross"

// ImportSchema is import.json's schema (C10).
const ImportSchema = 1

// RetiredUnits are today's updater, keep job and server units: stopped and disabled, their regular
// files removed and masked once the loader's units are enabled and the loader's server serves. Today's
// server is not stopped here; the loader drains and stops it (section 10 step 3). The crossing's own drain
// before the install only proves it quiet and holds its admission barrier until then.
var RetiredUnits = []string{
	"zcp-update.timer", "zcp-update.service",
	"zcp-mate-fuse.timer", "zcp-mate-fuse@.service", "zcp-mate-fuse.service",
	"zerops@mate.service",
}

// TodayServer is today's server: drained by the crossing before the loader's install (a busy Mate
// changes nothing: lead 12-14, R-a/R-b), masked only at the retire, never stopped here (C12).
const TodayServer = "zerops@mate.service"

// TodayTimers start today's updater and keep job: stopped before import.json is written, so no run of
// today's updater starts while the crossing reads its stores, and started again when the crossing
// stops before the loader's install.
var TodayTimers = []string{"zcp-update.timer", "zcp-mate-fuse.timer"}

// DefaultImportWait bounds the wait for the loader's first run to fold import.json.
const DefaultImportWait = 3 * time.Minute

// DefaultServeWait bounds only the decision on a hung first start, once the loader folded the import:
// the gate's own prepared bound (60 s) and a margin. A failed start is seen at once (a failed slot unit).
const DefaultServeWait = 90 * time.Second

// importLook is how often the crossing looks whether the loader folded import.json.
const importLook = 500 * time.Millisecond

// Assets are the files this zcp carries across (C10, C12): the bootstrap, the loader and the
// loader release's release.json naming both (integrity, not trust: revision 6 embeds no root).
type Assets struct {
	Boot, Loader []byte
	Release      []byte // the loader release's release.json
	Repository   string // the loader's repository release.json must name
}

// Release asset names release.json lists (C12).
const (
	BootAsset   = "mate-boot-linux-amd64"
	LoaderAsset = "mate-loader-linux-amd64"
)

// ErrNoAssets is a zcp built without the files to cross with: it stays on today's updater.
var ErrNoAssets = errors.New("this zcp carries no loader to cross with")

// Verify checks both binaries' size and sha256 against the carried release.json. Nothing is
// installed from assets that do not verify.
func (a Assets) Verify() error {
	if len(a.Boot) == 0 || len(a.Loader) == 0 || len(a.Release) == 0 {
		return ErrNoAssets
	}
	r, err := release.Parse(a.Release)
	if err != nil {
		return fmt.Errorf("verify crossing: %w", err)
	}
	if r.Repository != a.Repository {
		return fmt.Errorf("verify crossing: %s names %s, not %s", release.File, r.Repository, a.Repository)
	}
	for _, f := range []struct {
		asset string
		body  []byte
	}{{BootAsset, a.Boot}, {LoaderAsset, a.Loader}} {
		entry, ok := r.Asset(f.asset)
		if !ok {
			return fmt.Errorf("verify crossing: %s names no %s", release.File, f.asset)
		}
		if err := entry.Check(f.body); err != nil {
			return fmt.Errorf("verify crossing: %w", err)
		}
	}
	return nil
}

// Old is what today's updater knows, read by the caller from its stores.
type Old struct {
	MateVersion, MatePath string
	ZCPVersion, ZCPPath   string
	ZCPSHA256             string
	FailedMate, FailedZCP string
	FailedAt              time.Time
	// Now is when the stores were read: a rollback mark kept without its time is dated by it,
	// since the loader reads every import time as RFC3339.
	Now       time.Time
	PinReason string
	PinUntil  time.Time // zero: no pin
	// Requests are today's pending update requests, already in the loader's shape: they reach
	// import.json, so a person's Update outlives the store the crossing retires.
	Requests []loader.Request
}

// Import is import.json (C10).
type Import struct {
	Schema    int                        `json:"schema"`
	From      string                     `json:"from"`
	Committed map[string]ImportedVersion `json:"committed"`
	Failed    []ImportedFailure          `json:"failed"`
	Pin       *loader.PinState           `json:"pin"`
	Requests  []loader.Request           `json:"requests"`
}

// ImportedVersion is one artifact today's updater runs.
type ImportedVersion struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	Path    string `json:"path"`
}

// ImportedFailure is a version today's updater rolled back.
type ImportedFailure struct {
	Component string `json:"component"`
	Version   string `json:"version"`
	Class     string `json:"class"`
	Why       string `json:"why"`
	At        string `json:"at"`
}

// BuildImport turns what today's updater knows into import.json. A rollback mark is the loader's
// bad-artifact: today's updater never offers a marked version again either. Today's updater keeps
// no policy of its own (it asks the drain with the organisation's), so none is imported.
func BuildImport(o Old) Import {
	in := Import{Schema: ImportSchema, From: "zcp-updater", Committed: map[string]ImportedVersion{}, Failed: []ImportedFailure{}, Requests: []loader.Request{}}
	if o.MateVersion != "" {
		in.Committed[loader.ComponentMate] = ImportedVersion{Version: loader.BareVersion(o.MateVersion), Path: o.MatePath}
	}
	if o.ZCPVersion != "" {
		in.Committed[loader.ComponentZCP] = ImportedVersion{Version: loader.BareVersion(o.ZCPVersion), SHA256: o.ZCPSHA256, Path: o.ZCPPath}
	}
	failedAt := o.FailedAt
	if failedAt.IsZero() {
		failedAt = o.Now
	}
	at := failedAt.UTC().Format(time.RFC3339)
	for c, v := range map[string]string{loader.ComponentMate: o.FailedMate, loader.ComponentZCP: o.FailedZCP} {
		if v != "" {
			in.Failed = append(in.Failed, ImportedFailure{Component: c, Version: loader.BareVersion(v), Class: "bad-artifact", Why: "rolled back by zcp's in-place updater", At: at})
		}
	}
	if len(in.Failed) == 2 && in.Failed[0].Component != loader.ComponentMate {
		in.Failed[0], in.Failed[1] = in.Failed[1], in.Failed[0]
	}
	if !o.PinUntil.IsZero() {
		in.Pin = &loader.PinState{Reason: o.PinReason, Until: o.PinUntil.UTC().Format(time.RFC3339)}
	}
	in.Requests = append(in.Requests, o.Requests...)
	return in
}

// Host is where the crossing acts: the loader's directory, systemd's unit directory, the
// directory the carried files are written to for mate-boot, and how a command runs.
type Host struct {
	Store    loader.Store
	UnitDir  string
	StageDir string
	// Home is the Mate user's home, whose old zcp paths are pointed at ZCPLink.
	Home string
	// ZCPLink is the loader's link to the committed zcp (/usr/local/bin/zcp).
	ZCPLink string
	Run     func(ctx context.Context, name string, args ...string) error
	Log     func(string)
	// Drain asks today's serving Mate to prove idle behind its admission barrier (its own drain, attended,
	// a short deadline): nil once idle or when nothing answers (no Mate to drain). A refusal reopens the
	// Mate and answers "busy: <blocker>…", so nothing changed.
	Drain func(ctx context.Context) error
	// Undrain reopens today's Mate after its drain said yes when the crossing stops short of the retire.
	Undrain func(ctx context.Context) error
	// ImportWait bounds the wait for the loader to fold import.json; zero is DefaultImportWait.
	ImportWait time.Duration
	// ServeWait bounds the wait for the loader's server to serve; zero is DefaultServeWait.
	ServeWait time.Duration
}

// Cross runs the crossing's steps in order (loader design rev 7, Astra #8/#9): quiesce today's
// updater, import once, drain today's server (it keeps serving behind its admission barrier), install
// the loader (mate-boot install enables and wakes it; its first run starts the committed Mate), wait until
// the loader has folded the import and its server serves, and only then retire today's units, relink and
// wake. A busy Mate refuses the crossing with nothing changed. A failure before the retire starts today's
// updater again where the import was not folded and reopens today's server, and a later call resumes
// from what is on disk (state.json, import.json).
func Cross(ctx context.Context, h Host, a Assets, old func() (Old, error)) error {
	// A crossed container is imported once only (the loader deleted the folded import); the rest
	// is idempotent and runs again, so a store whose loader/good went missing gets one back.
	crossed := h.Store.Crossed()
	if err := a.Verify(); err != nil {
		return err
	}
	boot, err := h.stage(a)
	if err != nil {
		return err
	}
	// A crossing run again after a failed first start finds the loader's own copy of the committed
	// Mate, imported with npm's 0644 bin, which an import may not copy again: made executable here.
	pkgs, _ := filepath.Glob(filepath.Join(h.Store.Dir, "versions", "mate", "*", "package"))
	for _, pkg := range pkgs {
		if err := ExecBins(pkg); err != nil {
			return fmt.Errorf("cross: the loader's copy of the Mate: %w", err)
		}
	}
	if !crossed {
		h.quiesce(ctx)
		if err := h.writeImport(old); err != nil {
			h.resume(ctx)
			return err
		}
	}
	drained, err := h.drainToday(ctx)
	if err != nil {
		if !crossed {
			h.undoImport(ctx)
		}
		return err
	}
	// A slot failed by an earlier crossing must not read as this one's failed start.
	_ = h.Run(ctx, "systemctl", append([]string{"reset-failed"}, slotUnits...)...)
	if err := h.Run(ctx, boot, "install", "--from", h.StageDir); err != nil {
		h.undoImport(ctx)
		h.undrain(ctx, drained)
		return fmt.Errorf("cross: mate-boot install: %w", err)
	}
	if err := h.awaitImport(ctx); err != nil {
		if !h.Store.Crossed() {
			h.undrain(ctx, drained)
		}
		return err
	}
	if err := h.awaitServing(ctx); err != nil {
		// No rollback (maintainer 12-14): the failure is reported loudly with the loader's own lines, today's
		// units stay as they are, and the Mate is fixed forward.
		_ = h.Run(ctx, "journalctl", "--no-pager", "-n", "12", "-u", "mate-server@a.service", "-u", "mate-server@b.service", "-u", "mate-loader.service")
		h.undrain(ctx, drained)
		return err
	}
	if err := h.retire(ctx); err != nil {
		return err
	}
	if err := h.relink(); err != nil {
		return err
	}
	if err := h.Run(ctx, "systemctl", "start", "--no-block", loader.WakeUnit); err != nil {
		return fmt.Errorf("cross: wake the loader: %w", err)
	}
	if crossed {
		h.Log("the release loader already owns this container: its install ran again (idempotent)")
		return nil
	}
	h.Log("crossed: the release loader owns this container from its first run")
	return nil
}

// ErrNotUnborn is a birth asked of a container that holds a Mate already: the loader's or today's.
var ErrNotUnborn = errors.New("this container holds a Mate already: the release loader is installed only into a container with none (an existing Mate is crossed by an operator's zcp cross-loader)")

// Unborn says the container holds no Mate yet (section 8): the loader owns nothing (no state.json)
// and none of today's paths exists (today's updater's last-good, its timer, a Mate today's updater
// installed, today's server unit). A path that cannot be read counts as there.
func Unborn(store loader.Store, today ...string) bool {
	if store.Crossed() {
		return false
	}
	for _, p := range today {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

// Birth installs the release loader into a container with no Mate yet (section 8, zcp init): it
// verifies and stages the carried files and runs mate-boot install --from them, which seeds
// loader/good, enables the units and wakes the loader, whose first run installs the Mate and zcp
// from the catalog. Nothing is imported, retired or relinked. A container that is not Unborn is
// refused before any command, so init never crosses an existing Mate (D1). Idempotent: a birth cut
// short leaves no state.json, and the next container start runs it again.
func Birth(ctx context.Context, h Host, a Assets, today ...string) error {
	if !Unborn(h.Store, today...) {
		return ErrNotUnborn
	}
	if verr := a.Verify(); verr != nil {
		return fmt.Errorf("birth: %w", verr)
	}
	boot, err := h.stage(a)
	if err != nil {
		return err
	}
	if err := h.Run(ctx, boot, "install", "--from", h.StageDir); err != nil {
		return fmt.Errorf("birth: mate-boot install: %w", err)
	}
	h.Log("installed the release loader from this zcp's carried files: its first run installs the Mate")
	return nil
}

// ErrNotCrossed is a reinstall asked of a container the loader does not own yet.
var ErrNotCrossed = errors.New("the release loader does not own this container (no state.json): cross it first")

// Reinstall re-runs mate-boot install --from the carried files on a crossed container (section 10a):
// the bootstrap, its units and a newer loader good, with the serving slot untouched; then it wakes
// the loader. Nothing is imported, retired or relinked; mate-boot never regresses a newer good.
func Reinstall(ctx context.Context, h Host, a Assets) error {
	if !h.Store.Crossed() {
		return ErrNotCrossed
	}
	if err := a.Verify(); err != nil {
		return err
	}
	boot, err := h.stage(a)
	if err != nil {
		return err
	}
	if err := h.Run(ctx, boot, "install", "--from", h.StageDir); err != nil {
		return fmt.Errorf("reinstall: mate-boot install: %w", err)
	}
	if err := h.Run(ctx, "systemctl", "start", "--no-block", loader.WakeUnit); err != nil {
		return fmt.Errorf("reinstall: wake the loader: %w", err)
	}
	h.Log("reinstalled mate-boot and the loader from this zcp's carried files")
	return nil
}

// drainToday asks today's server, when it runs, to prove idle behind its admission barrier; true once
// its drain said yes. Today's server keeps serving behind that barrier until the retire, once the loader's
// server serves, stops it; a crossing that stops short before the retire reopens it (undrain). A server that
// does not run is left as it is (a crossed container's is masked already).
func (h Host) drainToday(ctx context.Context) (bool, error) {
	if h.Run(ctx, "systemctl", "is-active", "--quiet", TodayServer) != nil {
		return false, nil //nolint:nilerr // is-active's non-zero exit: today's server does not run
	}
	if h.Drain == nil {
		return false, errors.New("cross: no drain for today's server")
	}
	if err := h.Drain(ctx); err != nil {
		return false, err
	}
	h.Log("today's server drained: it takes no new turn until the loader's server serves")
	return true, nil
}

// undrain reopens today's server after its drain said yes and the crossing then stopped short.
func (h Host) undrain(ctx context.Context, drained bool) {
	if !drained || h.Undrain == nil {
		return
	}
	if err := h.Undrain(ctx); err != nil {
		h.Log(fmt.Sprintf("reopen today's Mate: %v", err))
	}
}

func (h Host) quiesce(ctx context.Context) {
	for _, u := range TodayTimers {
		if err := h.Run(ctx, "systemctl", "stop", u); err != nil {
			h.Log(fmt.Sprintf("systemctl stop %s: %v (continuing)", u, err))
		}
	}
}

func (h Host) resume(ctx context.Context) {
	for _, u := range TodayTimers {
		if err := h.Run(ctx, "systemctl", "start", u); err != nil {
			h.Log(fmt.Sprintf("systemctl start %s: %v", u, err))
		}
	}
}

// undoImport is a failed install on a container the loader never ran on: the import goes, so the
// next crossing reads today's stores afresh, and today's updater runs again meanwhile.
func (h Host) undoImport(ctx context.Context) {
	if h.Store.Crossed() {
		return
	}
	if err := os.Remove(h.Store.ImportPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		h.Log(fmt.Sprintf("remove %s: %v", h.Store.ImportPath(), err))
	}
	h.resume(ctx)
}

// awaitImport waits until the loader's first run has folded import.json (state.json there, the import
// gone). Until then today's server stays enabled: the old owner stays bootable.
func (h Host) awaitImport(ctx context.Context) error {
	wait := h.ImportWait
	if wait == 0 {
		wait = DefaultImportWait
	}
	deadline := time.Now().Add(wait)
	for {
		if h.Store.Crossed() {
			if _, err := os.Stat(h.Store.ImportPath()); errors.Is(err, fs.ErrNotExist) {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("cross: the loader has not folded import.json within %s; today's server starts again: run zcp cross-loader again (journalctl -u %s)", wait, loader.WakeUnit)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("cross: waiting for the loader's import: %w", ctx.Err())
		case <-time.After(importLook):
		}
	}
}

// slotUnits are the loader's server units; a failed one is the loader's gate refusing its first start.
var slotUnits = []string{"mate-server@a.service", "mate-server@b.service"}

// awaitServing decides whether the crossing worked: the loader's server serves (state.json names a
// serving version). A failed first start or a hang is reported as a failed crossing; nothing is rolled
// back (maintainer 12-14), today's units are not retired, and the Mate is fixed forward.
func (h Host) awaitServing(ctx context.Context) error {
	wait := h.ServeWait
	if wait == 0 {
		wait = DefaultServeWait
	}
	deadline := time.Now().Add(wait)
	for {
		if st, err := h.Store.ReadState(); err == nil && st.Serving != nil && *st.Serving != "" {
			return nil
		}
		// The loader leaves a failed cold start in no record (a committed Mate is never marked failed),
		// but its slot unit fails at once ("gate: the server ended before prepared"): point back then.
		if h.Run(ctx, "systemctl", append([]string{"is-failed", "--quiet"}, slotUnits...)...) == nil {
			return fmt.Errorf("crossing failed: the loader's server failed its first start; the Mate serves nothing until it is fixed forward (journalctl -u mate-server@a -u %s)", loader.WakeUnit)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("crossing failed: the loader's server has not served within %s (a hang); the Mate serves nothing until it is fixed forward (journalctl -u mate-server@a -u %s)", wait, loader.WakeUnit)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("cross: waiting for the loader's server: %w", ctx.Err())
		case <-time.After(importLook):
		}
	}
}

// Carried file names in StageDir.
const (
	BootFile    = "mate-boot"
	LoaderFile  = "mate-loader"
	ReleaseFile = release.File
)

func (h Host) stage(a Assets) (string, error) {
	if err := os.MkdirAll(h.StageDir, 0o755); err != nil {
		return "", fmt.Errorf("cross: %w", err)
	}
	for _, f := range []struct {
		name string
		body []byte
		mode os.FileMode
	}{{BootFile, a.Boot, 0o755}, {LoaderFile, a.Loader, 0o755}, {ReleaseFile, a.Release, 0o644}} {
		if err := writeAtomic(filepath.Join(h.StageDir, f.name), f.body, f.mode); err != nil {
			return "", fmt.Errorf("cross: stage %s: %w", f.name, err)
		}
	}
	return filepath.Join(h.StageDir, BootFile), nil
}

// writeImport leaves import.json once: a file already there is the same crossing's, and the
// loader folds it whole or not at all.
func (h Host) writeImport(old func() (Old, error)) error {
	path := h.Store.ImportPath()
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	o, err := old()
	if err != nil {
		return fmt.Errorf("cross: read today's updater: %w", err)
	}
	body, err := json.Marshal(BuildImport(o))
	if err != nil {
		return fmt.Errorf("cross: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("cross: %w", err)
	}
	if err := writeAtomic(path, body, 0o644); err != nil {
		return fmt.Errorf("cross: import: %w", err)
	}
	return nil
}

// retire disables, removes and masks today's units. mask refuses a name whose regular file is in
// the unit directory, so the file goes first; a unit that never existed is masked all the same,
// so no later install can bring it back.
func (h Host) retire(ctx context.Context) error {
	for _, u := range RetiredUnits {
		args := []string{"disable", "--now", u}
		if u == TodayServer {
			args = []string{"disable", u}
		}
		if err := h.Run(ctx, "systemctl", args...); err != nil {
			h.Log(fmt.Sprintf("systemctl disable %s: %v (continuing)", u, err))
		}
		path := filepath.Join(h.UnitDir, u)
		if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() {
			if err := os.Remove(path); err != nil {
				return fmt.Errorf("cross: remove %s: %w", path, err)
			}
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("cross: %w", err)
		}
		if err := h.Run(ctx, "systemctl", "mask", u); err != nil {
			return fmt.Errorf("cross: mask %s: %w", u, err)
		}
	}
	if err := h.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("cross: daemon-reload: %w", err)
	}
	return nil
}

// OldZCPPaths are today's zcp paths on a shell's PATH under the Mate user's home: each one present is
// pointed at the loader's link, so no PATH order picks an old zcp (C13). ~/.zcp/zcp/last-good is no
// PATH entry and stays as it is: it is a directory link today's updater and install.sh read.
var OldZCPPaths = []string{".local/bin/zcp"}

func (h Host) relink() error {
	for _, rel := range OldZCPPaths {
		p := filepath.Join(h.Home, rel)
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("cross: %w", err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			if to, err := os.Readlink(p); err == nil && to == h.ZCPLink {
				continue
			}
		}
		if fi.IsDir() {
			// A real directory is no zcp of today's; leave it.
			continue
		}
		tmp := p + ".cross-tmp"
		_ = os.Remove(tmp)
		if err := os.Symlink(h.ZCPLink, tmp); err != nil {
			return fmt.Errorf("cross: relink %s: %w", p, err)
		}
		if parent, err := os.Stat(filepath.Dir(p)); err == nil {
			if st, ok := ownerOf(parent); ok {
				_ = os.Lchown(tmp, st.uid, st.gid)
			}
		}
		if err := os.Rename(tmp, p); err != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("cross: relink %s: %w", p, err)
		}
	}
	return nil
}

func writeAtomic(path string, body []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ExecBins sets the executable bits on the files in a Mate package's bin/ (the loader execs bin/mate)
// and on those its package.json names as "bin" (a string or a map), as npm's install does for its link: today's npm tree keeps the package's bin/mate at
// the mode the npm pack carried (0644), and the loader's import copies modes as they are (lead 12-14,
// Skye: exit 126 at the loader's first start). A package with no package.json or no bin is left alone.
func ExecBins(pkgDir string) error {
	// bin/* first: the loader's gate execs package/bin/mate, a launcher package.json need not name.
	var paths []string
	if entries, err := os.ReadDir(filepath.Join(pkgDir, "bin")); err == nil {
		for _, e := range entries {
			paths = append(paths, filepath.Join("bin", e.Name()))
		}
	}
	raw, err := os.ReadFile(filepath.Join(pkgDir, "package.json"))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		var p struct {
			Bin json.RawMessage `json:"bin"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return fmt.Errorf("%s/package.json: %w", pkgDir, err)
		}
		var one string
		var many map[string]string
		switch {
		case len(p.Bin) == 0:
		case json.Unmarshal(p.Bin, &one) == nil:
			paths = append(paths, one)
		case json.Unmarshal(p.Bin, &many) == nil:
			for _, v := range many {
				paths = append(paths, v)
			}
		}
	}
	for _, rel := range paths {
		path := filepath.Join(pkgDir, filepath.Clean("/"+rel))
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if err := os.Chmod(path, info.Mode().Perm()|0o111); err != nil {
			return err
		}
	}
	return nil
}
