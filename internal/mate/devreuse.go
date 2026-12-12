package mate

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
)

// packageDeps is what an installed package needs from npm beside itself: what it declares to resolve, and where
// npm links its entry point.
type packageDeps struct {
	Dependencies         map[string]string `json:"dependencies"`
	OptionalDependencies map[string]string `json:"optionalDependencies"`
	PeerDependencies     map[string]string `json:"peerDependencies"`
	BundleDependencies   any               `json:"bundleDependencies"`
	Bin                  any               `json:"bin"`
}

// readDeps reads data's declarations; false when it is no package.json.
func readDeps(data []byte, err error) (packageDeps, bool) {
	var d packageDeps
	if err != nil {
		return d, false
	}
	return d, json.Unmarshal(data, &d) == nil
}

// stageFromInstalled stages a dev Mate whose package declares what the installed prefix base's package declares:
// base's prefix, hard-linked into staging, with the package directory replaced by the tarball's. npm's install of a
// dev tarball resolves the same dependencies again (6-16 s on a Mate, measured 12-12 on env-4), the longest step of a
// dev Mate push. false, with nothing staged, when the declarations differ or base cannot be read: npm installs then.
// The links are safe because nothing writes into an installed version directory: a version is replaced whole and
// pruned whole, and the package directory, the one part that changes, is a fresh copy.
func stageFromInstalled(ctx context.Context, base, staging, tarball string) (bool, error) {
	was, ok := readDeps(os.ReadFile(filepath.Join(packageIn(base), "package.json")))
	if !ok {
		return false, nil
	}
	newJSON, err := exec.CommandContext(ctx, "tar", "-xzOf", tarball, "package/package.json").Output()
	if err != nil {
		return false, fmt.Errorf("read package.json of %s: %w", tarball, err)
	}
	if now, ok := readDeps(newJSON, nil); !ok || !reflect.DeepEqual(was, now) {
		return false, nil
	}
	if err := linkTree(base, staging); err != nil {
		_ = os.RemoveAll(staging)
		return false, err
	}
	pkg := packageIn(staging)
	if err := os.RemoveAll(pkg); err != nil {
		_ = os.RemoveAll(staging)
		return false, fmt.Errorf("clear %s: %w", pkg, err)
	}
	_ = os.Remove(filepath.Join(staging, devTarballSum))
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		_ = os.RemoveAll(staging)
		return false, err
	}
	if out, err := exec.CommandContext(ctx, "tar", "-xzf", tarball, "-C", pkg, "--strip-components=1").CombinedOutput(); err != nil {
		_ = os.RemoveAll(staging)
		return false, fmt.Errorf("unpack %s: %w: %s", tarball, err, out)
	}
	return true, nil
}

// linkTree copies the tree at src to dst as hard links (directories made, symbolic links copied as links).
func linkTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			info, err := d.Info()
			if err != nil {
				return err
			}
			return os.MkdirAll(to, info.Mode().Perm())
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(target, to)
		default:
			return os.Link(path, to)
		}
	})
}
