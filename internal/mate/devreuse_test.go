package mate

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// writePackage writes a package.json declaring deps at version into dir.
func writePackage(t *testing.T, dir, version, deps string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"name":"` + PackageName + `","version":"` + version + `","bin":{"zerops-mate":"dist/bin.mjs"},"dependencies":` + deps + `}`
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// devTarball packs a package declaring deps at version the way npm pack lays it out (package/...).
func devTarball(t *testing.T, version, deps string) string {
	t.Helper()
	src := t.TempDir()
	writePackage(t, filepath.Join(src, "package"), version, deps)
	if err := os.WriteFile(filepath.Join(src, "package", "bin.mjs"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "mate.tgz")
	if b, err := exec.CommandContext(context.Background(), "tar", "-czf", out, "-C", src, "package").CombinedOutput(); err != nil {
		t.Fatalf("tar: %v: %s", err, b)
	}
	return out
}

// installedBase is an installed prefix: the package at version with deps, and one resolved dependency beside it.
func installedBase(t *testing.T, version, deps string) string {
	t.Helper()
	base := t.TempDir()
	writePackage(t, packageIn(base), version, deps)
	if err := os.WriteFile(filepath.Join(packageIn(base), "old.mjs"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	dep := filepath.Join(base, "node_modules", "yaml")
	if err := os.MkdirAll(dep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dep, "index.js"), []byte("dep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../zerops-mate/dist/bin.mjs", filepath.Join(base, "node_modules", ".bin-link")); err != nil {
		t.Fatal(err)
	}
	return base
}

// witness: internal/mate/devreuse.go | if err := linkTree(base, staging); err != nil { → if err := error(nil); err != nil {
func TestStageFromInstalled_DevreuseSame_SameDependenciesReuseTheInstalledOnes(t *testing.T) {
	deps := `{"yaml":"2.8.1"}`
	base := installedBase(t, "0.16.600", deps)
	staging := filepath.Join(t.TempDir(), "staging")
	reused, err := stageFromInstalled(context.Background(), base, staging, devTarball(t, "0.16.600-dev.abc", deps))
	if err != nil || !reused {
		t.Fatalf("reused %v, err %v", reused, err)
	}
	if v, err := installedVersionIn(staging); err != nil || v != "0.16.600-dev.abc" {
		t.Fatalf("staged version %q, %v", v, err)
	}
	if _, err := os.Stat(filepath.Join(packageIn(staging), "old.mjs")); !os.IsNotExist(err) {
		t.Fatalf("the old package's files stay in the staged package: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(staging, "node_modules", "yaml", "index.js")); err != nil || string(b) != "dep" {
		t.Fatalf("the installed dependency is not staged: %q, %v", b, err)
	}
	if v, _ := installedVersionIn(base); v != "0.16.600" {
		t.Fatalf("the installed prefix changed: %q", v)
	}
}

// witness: internal/mate/devreuse.go | !reflect.DeepEqual(was, now) → !reflect.DeepEqual(was.Bin, now.Bin)
func TestStageFromInstalled_DevreuseOther_OtherDependenciesLeaveItToNpm(t *testing.T) {
	base := installedBase(t, "0.16.600", `{"yaml":"2.8.1"}`)
	staging := filepath.Join(t.TempDir(), "staging")
	reused, err := stageFromInstalled(context.Background(), base, staging, devTarball(t, "0.16.600-dev.abc", `{"yaml":"2.8.2"}`))
	if err != nil || reused {
		t.Fatalf("reused %v, err %v", reused, err)
	}
	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Fatalf("staging made: %v", err)
	}
}
