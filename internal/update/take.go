package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

	"github.com/zeropsio/zcp/internal/release"
)

// Repository is zcp's release repository its release.json names.
const Repository = "zeropsio/zcp"

// maxBinary bounds a download whose release publishes no release.json.
const maxBinary = 512 << 20

// Take is a standalone zcp's update (design section 11): GitHub's latest stable release over TLS.
// The binary is written to a temp file in the target's own directory and checked by size and
// sha256 against the release's release.json when it publishes one; then, under a lock in that
// directory, the installed version is read again and the temp file is renamed over the target
// only when the release is higher, so two updates finishing in reverse order leave the higher one.
func (c *Checker) Take(ctx context.Context, info *Info, binaryPath string) error {
	return c.take(ctx, info, binaryPath, InstalledVersion)
}

// take is Take with the installed version's reader (tests).
func (c *Checker) take(ctx context.Context, info *Info, binaryPath string, installed func(string) (string, error)) error {
	if !info.Available {
		return nil
	}
	const bound = 5 * time.Minute
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	client := *c.HTTPClient
	client.Timeout = bound

	tag := info.LatestVersion
	asset := assetName(runtime.GOOS, runtime.GOARCH)
	want, named, err := c.releaseAsset(ctx, &client, tag, asset)
	if err != nil {
		return err
	}
	var check *release.Asset
	if named {
		check = &want
	}
	dir := filepath.Dir(binaryPath)
	tmp, err := fetchChecked(ctx, &client, c.assetURL(tag, asset), dir, check)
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
	if !isNewer(have, tag) {
		return fmt.Errorf("installed %s is not older than %s: left as it is", have, tag)
	}
	if err := os.Rename(tmp, binaryPath); err != nil {
		return fmt.Errorf("replace binary: %w", err)
	}
	return nil
}

// releaseAsset reads release tag's release.json and returns the entry of asset; named is false when
// the release publishes none (releases before C8). A release.json that is unreadable, names another
// repository, version or a channel other than stable, or lacks this asset refuses the update.
func (c *Checker) releaseAsset(ctx context.Context, client *http.Client, tag, asset string) (release.Asset, bool, error) {
	body, err := openReleaseAsset(ctx, client, c.assetURL(tag, release.File))
	if errors.Is(err, ErrNoAsset) {
		return release.Asset{}, false, nil
	}
	if err != nil {
		return release.Asset{}, false, fmt.Errorf("read %s of %s: %w", release.File, tag, err)
	}
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, 256<<10))
	if err != nil {
		return release.Asset{}, false, fmt.Errorf("read %s of %s: %w", release.File, tag, err)
	}
	r, err := release.Parse(raw)
	if err != nil {
		return release.Asset{}, false, fmt.Errorf("%s: %w", tag, err)
	}
	if r.Repository != Repository || r.Channel != "stable" || strings.TrimPrefix(r.Version, "v") != strings.TrimPrefix(tag, "v") {
		return release.Asset{}, false, fmt.Errorf("%s of %s names %s %s %s: %w", release.File, tag, r.Repository, r.Version, r.Channel, release.ErrBad)
	}
	a, ok := r.Asset(asset)
	if !ok {
		return release.Asset{}, false, fmt.Errorf("%s of %s names no %s: %w", release.File, tag, asset, release.ErrBad)
	}
	return a, true, nil
}

// fetchChecked downloads target into a temp file in dir and returns its path once its size and
// sha256 are want's (when there is one); a directory this process cannot write is the error.
func fetchChecked(ctx context.Context, client *http.Client, target, dir string, want *release.Asset) (string, error) {
	body, err := openReleaseAsset(ctx, client, target)
	if err != nil {
		return "", fmt.Errorf("download: %w", err)
	}
	defer body.Close()
	tmp, err := os.CreateTemp(dir, "zcp-update-*")
	if err != nil {
		return "", fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	limit := int64(maxBinary)
	if want != nil {
		limit = want.Size + 1
	}
	hash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(body, limit))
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
	case want == nil && n >= limit:
		return fail(fmt.Errorf("download exceeds %d bytes", limit))
	case want != nil && (n != want.Size || hex.EncodeToString(hash.Sum(nil)) != want.SHA256):
		return fail(fmt.Errorf("%s does not match its %s (size %d, want %d)", want.Name, release.File, n, want.Size))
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
