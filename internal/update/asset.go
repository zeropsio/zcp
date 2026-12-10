package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// HoldAsset installs an asset of the running release at dest. Only verified
// bytes are published, so a later boot can use the finished file offline.
func (c *Checker) HoldAsset(ctx context.Context, name, dest string) error {
	if _, err := os.Stat(dest); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read held %s: %w", name, err)
	}

	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	client := *c.HTTPClient
	client.Timeout = downloadTimeout
	target := c.assetURL(c.CurrentVersion, name)
	sum, err := assetChecksum(ctx, &client, target+".sha256")
	if err != nil {
		return fmt.Errorf("read %s checksum: %w", name, err)
	}
	body, err := openReleaseAsset(ctx, &client, target)
	if err != nil {
		return fmt.Errorf("download %s: %w", name, err)
	}
	defer body.Close()

	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create release directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, name+"-*")
	if err != nil {
		return fmt.Errorf("stage %s: %w", name, err)
	}
	defer os.Remove(tmp.Name())
	hash := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(tmp, hash), body)
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close staged %s: %w", name, err)
	}
	if copyErr != nil {
		return fmt.Errorf("write %s: %w", name, copyErr)
	}
	if !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), sum) {
		return fmt.Errorf("SHA-256 mismatch for %s of %s", name, c.CurrentVersion)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return fmt.Errorf("set %s permissions: %w", name, err)
	}
	if err := os.Rename(tmp.Name(), dest); err != nil {
		return fmt.Errorf("hold %s: %w", name, err)
	}
	return nil
}

// StageBinary downloads release tag's binary for this platform to dst (temp, rename), checked against
// the release's .sha256; a release without one is refused (every release since R1 ships one).
func (c *Checker) StageBinary(ctx context.Context, tag, dst string) error {
	const bound = 5 * time.Minute
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	client := *c.HTTPClient
	client.Timeout = bound
	target := c.downloadURL(tag)
	sum, err := assetChecksum(ctx, &client, target+".sha256")
	if err != nil {
		return fmt.Errorf("read zcp %s checksum: %w", tag, err)
	}
	body, err := openReleaseAsset(ctx, &client, target)
	if err != nil {
		return fmt.Errorf("download zcp %s: %w", tag, err)
	}
	defer body.Close()
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("stage zcp %s: %w", tag, err)
	}
	tmp, err := os.CreateTemp(dir, ".zcp-*")
	if err != nil {
		return fmt.Errorf("stage zcp %s: %w", tag, err)
	}
	defer os.Remove(tmp.Name())
	hash := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(tmp, hash), body)
	syncErr := tmp.Sync()
	if err := errors.Join(copyErr, syncErr, tmp.Close()); err != nil {
		return fmt.Errorf("write zcp %s: %w", tag, err)
	}
	if sum != "" && !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), sum) {
		return fmt.Errorf("SHA-256 mismatch for zcp %s", tag)
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return fmt.Errorf("stage zcp %s: %w", tag, err)
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return fmt.Errorf("stage zcp %s: %w", tag, err)
	}
	return syncDir(dir)
}

func assetChecksum(ctx context.Context, client *http.Client, target string) (string, error) {
	body, err := openReleaseAsset(ctx, client, target)
	if err != nil {
		return "", fmt.Errorf("open release checksum: %w", err)
	}
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, 1024))
	if err != nil {
		return "", fmt.Errorf("read checksum body: %w", err)
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return "", errors.New("empty release checksum")
	}
	if sum, err := hex.DecodeString(fields[0]); err != nil || len(sum) != sha256.Size {
		return "", errors.New("invalid release SHA-256 checksum")
	}
	return fields[0], nil
}

// ErrNoAsset is a release asset that is not there (HTTP 404): the release, or its build for this
// platform, does not exist, so asking again changes nothing.
var ErrNoAsset = errors.New("release asset not found")

func openReleaseAsset(ctx context.Context, client *http.Client, target string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("make release asset request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch release asset: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, fmt.Errorf("release asset answered HTTP 404: %w", ErrNoAsset)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("release asset answered HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}
