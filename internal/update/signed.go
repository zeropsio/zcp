package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/trust"
)

// Repository is the release repository zcp's own manifests name.
const Repository = "zeropsio/zcp"

// ManifestSuffix names a release asset's signed manifest: <asset>.manifest.json (C8).
const ManifestSuffix = ".manifest.json"

// ErrUnsigned is a release this zcp cannot take: it ships no signed manifest for this platform,
// or the manifest does not verify under the root this zcp carries.
var ErrUnsigned = errors.New("release is not signed for this zcp")

// ApplySigned is a standalone zcp's update (design section 11, C1). The release's signed manifest
// for this platform is verified under root (stable only, this repository, os and arch, the
// release's own version); the binary is written to a temp file in the target's own directory and
// checked by size and sha256; then, under a lock in that directory, the installed version is read
// again and the temp file is renamed over the target only when its version is higher, so two
// updates finishing in reverse order leave the higher one. installed reads the version of the
// binary at a path ("" for the default, which runs it with "version").
func (c *Checker) ApplySigned(ctx context.Context, info *Info, binaryPath string, rootEnvelope []byte, installed func(string) (string, error)) error {
	if !info.Available {
		return nil
	}
	if installed == nil {
		installed = InstalledVersion
	}
	var re trust.Envelope
	if err := json.Unmarshal(rootEnvelope, &re); err != nil {
		return fmt.Errorf("carried root: %w", err)
	}
	root, err := trust.Seed(re)
	if err != nil {
		return fmt.Errorf("carried root: %w", err)
	}
	const bound = 5 * time.Minute
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	client := *c.HTTPClient
	client.Timeout = bound

	tag := info.LatestVersion
	asset := assetName(runtime.GOOS, runtime.GOARCH)
	m, err := c.signedManifest(ctx, &client, root, tag, asset)
	if err != nil {
		return err
	}
	dir := filepath.Dir(binaryPath)
	tmp, err := c.fetchVerified(ctx, &client, c.assetURL(tag, asset), dir, m)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)

	unlock, err := lockDir(filepath.Join(dir, ".zcp-update.lock"))
	if err != nil {
		return fmt.Errorf("lock %s: %w", dir, err)
	}
	defer unlock()
	have, err := installed(binaryPath)
	if err != nil {
		return fmt.Errorf("read the installed version: %w", err)
	}
	if !isNewer(have, m.Version) {
		return fmt.Errorf("installed %s is not older than %s: left as it is", have, m.Version)
	}
	if err := os.Rename(tmp, binaryPath); err != nil {
		return fmt.Errorf("replace binary: %w", err)
	}
	return nil
}

// Take is the one way a standalone zcp replaces its binary: signed when it carries a root, else
// as before the signature existed.
func (c *Checker) Take(ctx context.Context, info *Info, binaryPath string, root []byte) error {
	if len(root) == 0 {
		return Apply(ctx, info, binaryPath, c.HTTPClient)
	}
	return c.ApplySigned(ctx, info, binaryPath, root, nil)
}

// signedManifest reads and verifies release tag's manifest of asset.
func (c *Checker) signedManifest(ctx context.Context, client *http.Client, root trust.Root, tag, asset string) (trust.Manifest, error) {
	body, err := openReleaseAsset(ctx, client, c.assetURL(tag, asset+ManifestSuffix))
	if err != nil {
		if errors.Is(err, ErrNoAsset) {
			return trust.Manifest{}, fmt.Errorf("%s ships no %s%s: %w", tag, asset, ManifestSuffix, ErrUnsigned)
		}
		return trust.Manifest{}, fmt.Errorf("read the manifest of %s: %w", tag, err)
	}
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, 64<<10))
	if err != nil {
		return trust.Manifest{}, fmt.Errorf("read the manifest of %s: %w", tag, err)
	}
	var e trust.Envelope
	if err := json.Unmarshal(raw, &e); err != nil {
		return trust.Manifest{}, fmt.Errorf("manifest of %s: %w: %w", tag, err, ErrUnsigned)
	}
	m, err := root.VerifyManifest(e, trust.Expect{Component: trust.RoleZcp, Repository: Repository, OS: runtime.GOOS, Arch: runtime.GOARCH})
	if err != nil {
		return trust.Manifest{}, fmt.Errorf("%w: %w", err, ErrUnsigned)
	}
	if m.Asset != asset || strings.TrimPrefix(m.Version, "v") != strings.TrimPrefix(tag, "v") {
		return trust.Manifest{}, fmt.Errorf("the manifest of %s names %s %s: %w", tag, m.Asset, m.Version, ErrUnsigned)
	}
	return m, nil
}

// fetchVerified downloads target into a temp file in dir and returns its path once its size and
// sha256 are the manifest's; a directory this process cannot write is the error.
func (c *Checker) fetchVerified(ctx context.Context, client *http.Client, target, dir string, m trust.Manifest) (string, error) {
	body, err := openReleaseAsset(ctx, client, target)
	if err != nil {
		return "", fmt.Errorf("download: %w", err)
	}
	defer body.Close()
	tmp, err := os.CreateTemp(dir, "zcp-update-*")
	if err != nil {
		return "", fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	hash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(body, m.Size+1))
	closeErr := tmp.Close()
	fail := func(err error) (string, error) {
		os.Remove(tmp.Name())
		return "", err
	}
	switch {
	case copyErr != nil:
		return fail(fmt.Errorf("write binary: %w", copyErr))
	case closeErr != nil:
		return fail(fmt.Errorf("close temp file: %w", closeErr))
	case n != m.Size || hex.EncodeToString(hash.Sum(nil)) != m.SHA256:
		return fail(fmt.Errorf("%s %s does not match its signed manifest (size %d, want %d)", m.Asset, m.Version, n, m.Size))
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return fail(fmt.Errorf("chmod: %w", err))
	}
	return tmp.Name(), nil
}

// InstalledVersion reads the version of the zcp at path by running it: "zcp <version> (...)".
func InstalledVersion(path string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version").Output()
	if err != nil {
		return "", err
	}
	f := strings.Fields(string(bytes.TrimSpace(out)))
	if len(f) < 2 || f[0] != "zcp" {
		return "", fmt.Errorf("%s version printed %q", path, out)
	}
	return f[1], nil
}
