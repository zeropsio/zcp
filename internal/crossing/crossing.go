// Package crossing moves a Mate container from zcp's in-place updater to the release loader
// (loader design section 10, section 20.1 rule 2, C10): it installs the bootstrap and the loader
// this zcp carries, leaves the loader what today's updater knows as import.json, enables the
// loader's units through mate-boot and only then retires today's units. Every step is idempotent,
// so a crossing cut short anywhere is finished by the next call; the loader's own state.json ends
// it.
package crossing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/trust"
)

// Unit is the transient unit the crossing runs in, outside every unit it retires.
const Unit = "mate-cross"

// ImportSchema is import.json's schema (C10).
const ImportSchema = 1

// RetiredUnits are today's updater, keep job and server units: stopped and disabled, their regular
// files removed and masked once the loader's units are enabled. Today's server is not stopped; the
// loader drains and stops it (section 10 step 3).
var RetiredUnits = []string{
	"zcp-update.timer", "zcp-update.service",
	"zcp-mate-fuse.timer", "zcp-mate-fuse@.service", "zcp-mate-fuse.service",
	"zerops@mate.service",
}

// keepRunning is today's server: masked only, never stopped here (C12).
const keepRunning = "zerops@mate.service"

// Assets are the files this zcp carries across (C12): the bootstrap and the loader, each with its
// manifest signed by the loader's key, and the root that names that key.
type Assets struct {
	Boot, BootManifest     []byte
	Loader, LoaderManifest []byte
	Root                   []byte // trust envelope, JSON
	Repository             string // the loader's repository the manifests must name
}

// Release asset names the manifests bind (C12).
const (
	BootAsset   = "mate-boot-linux-amd64"
	LoaderAsset = "mate-loader-linux-amd64"
)

// ErrNoAssets is a zcp built without the files to cross with: it stays on today's updater.
var ErrNoAssets = errors.New("this zcp carries no loader to cross with")

// Verify checks both manifests under the carried root and each binary against its manifest.
// Nothing is installed from assets that do not verify.
func (a Assets) Verify() error {
	if len(a.Boot) == 0 || len(a.Loader) == 0 || len(a.BootManifest) == 0 || len(a.LoaderManifest) == 0 || len(a.Root) == 0 {
		return ErrNoAssets
	}
	var rootEnv trust.Envelope
	if err := json.Unmarshal(a.Root, &rootEnv); err != nil {
		return fmt.Errorf("verify crossing: root: %w", err)
	}
	root, err := trust.Seed(rootEnv)
	if err != nil {
		return fmt.Errorf("verify crossing: %w", err)
	}
	for _, f := range []struct {
		asset    string
		body     []byte
		manifest []byte
	}{{BootAsset, a.Boot, a.BootManifest}, {LoaderAsset, a.Loader, a.LoaderManifest}} {
		var env trust.Envelope
		if err := json.Unmarshal(f.manifest, &env); err != nil {
			return fmt.Errorf("verify crossing: %s manifest: %w", f.asset, err)
		}
		m, err := root.VerifyManifest(env, trust.Expect{Component: trust.RoleLoader, Repository: a.Repository, OS: "linux", Arch: "amd64"})
		if err != nil {
			return fmt.Errorf("verify crossing: %s: %w", f.asset, err)
		}
		if m.Asset != f.asset {
			return fmt.Errorf("verify crossing: manifest binds %s, not %s", m.Asset, f.asset)
		}
		if got := digest(f.body); got != m.SHA256 || int64(len(f.body)) != m.Size {
			return fmt.Errorf("verify crossing: %s sha256 %s size %d, manifest names %s size %d", f.asset, got, len(f.body), m.SHA256, m.Size)
		}
	}
	return nil
}

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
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
	// Requests are today's pending update requests: component and the version it named ("" newest).
	Requests []OldRequest
}

// OldRequest is one pending request of today's updater.
type OldRequest struct{ Component, To string }

// Import is import.json (C10).
type Import struct {
	Schema    int                        `json:"schema"`
	From      string                     `json:"from"`
	Committed map[string]ImportedVersion `json:"committed"`
	Failed    []ImportedFailure          `json:"failed"`
	Pin       *loader.PinState           `json:"pin"`
	Requests  []loader.Request           `json:"requests"`
	Policy    *ImportPolicy              `json:"policy"`
}

// ImportPolicy is a policy today's updater knew (C10); today's keeps none, so it is always null.
type ImportPolicy struct {
	State    string `json:"state"`
	Revision int    `json:"revision"`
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
func BuildImport(o Old, newID func() string) Import {
	in := Import{Schema: ImportSchema, From: "zcp-updater", Committed: map[string]ImportedVersion{}, Failed: []ImportedFailure{}, Requests: []loader.Request{}}
	if o.MateVersion != "" {
		in.Committed[loader.ComponentMate] = ImportedVersion{Version: o.MateVersion, Path: o.MatePath}
	}
	if o.ZCPVersion != "" {
		in.Committed[loader.ComponentZCP] = ImportedVersion{Version: o.ZCPVersion, SHA256: o.ZCPSHA256, Path: o.ZCPPath}
	}
	failedAt := o.FailedAt
	if failedAt.IsZero() {
		failedAt = o.Now
	}
	at := failedAt.UTC().Format(time.RFC3339)
	for c, v := range map[string]string{loader.ComponentMate: o.FailedMate, loader.ComponentZCP: o.FailedZCP} {
		if v != "" {
			in.Failed = append(in.Failed, ImportedFailure{Component: c, Version: v, Class: "bad-artifact", Why: "rolled back by zcp's in-place updater", At: at})
		}
	}
	if len(in.Failed) == 2 && in.Failed[0].Component != loader.ComponentMate {
		in.Failed[0], in.Failed[1] = in.Failed[1], in.Failed[0]
	}
	if !o.PinUntil.IsZero() {
		in.Pin = &loader.PinState{Reason: o.PinReason, Until: o.PinUntil.UTC().Format(time.RFC3339)}
	}
	for _, r := range o.Requests {
		if r.Component != loader.ComponentMate && r.Component != loader.ComponentZCP {
			continue
		}
		in.Requests = append(in.Requests, loader.Request{ID: newID(), Kind: loader.KindUpdate, Targets: map[string]string{r.Component: r.To}})
	}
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
}

// Cross runs the crossing's steps in order; a step that fails stops it with today's units still
// in place, so today's updater keeps the container and a later call finishes the crossing.
func Cross(ctx context.Context, h Host, a Assets, old func() (Old, error), newID func() string) error {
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
	if !crossed {
		if err := h.writeImport(old, newID); err != nil {
			return err
		}
	}
	if err := h.Run(ctx, boot, "install", "--from", h.StageDir); err != nil {
		return fmt.Errorf("cross: mate-boot install: %w", err)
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

// Carried file names in StageDir.
const (
	BootFile     = "mate-boot"
	LoaderFile   = "mate-loader"
	ManifestFile = "mate-loader.manifest.json"
	RootFile     = "root.json"
)

func (h Host) stage(a Assets) (string, error) {
	if err := os.MkdirAll(h.StageDir, 0o755); err != nil {
		return "", fmt.Errorf("cross: %w", err)
	}
	for _, f := range []struct {
		name string
		body []byte
		mode os.FileMode
	}{{BootFile, a.Boot, 0o755}, {LoaderFile, a.Loader, 0o755}, {ManifestFile, a.LoaderManifest, 0o644}, {RootFile, a.Root, 0o644}} {
		if err := writeAtomic(filepath.Join(h.StageDir, f.name), f.body, f.mode); err != nil {
			return "", fmt.Errorf("cross: stage %s: %w", f.name, err)
		}
	}
	return filepath.Join(h.StageDir, BootFile), nil
}

// writeImport leaves import.json once: a file already there is the same crossing's, and the
// loader folds it whole or not at all.
func (h Host) writeImport(old func() (Old, error), newID func() string) error {
	path := h.Store.ImportPath()
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	o, err := old()
	if err != nil {
		return fmt.Errorf("cross: read today's updater: %w", err)
	}
	body, err := json.Marshal(BuildImport(o, newID))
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
		if u == keepRunning {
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

// OldZCPPaths are where today's zcp lives under the Mate user's home: each one present is pointed
// at the loader's link, so no PATH order picks an old zcp (C13).
var OldZCPPaths = []string{".local/bin/zcp", ".zcp/zcp/last-good", ".zcp/zcp/current"}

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
