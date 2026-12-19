package update

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/zeropsio/zcp/internal/testexec"

	"github.com/klauspost/compress/zstd"

	"github.com/zeropsio/zcp/internal/release"
)

const takeTag = "v9.500.0"

type takeRelease struct {
	binary []byte
	served []byte // the bytes the release serves (binary unless tampered)
	noMeta bool   // the release publishes no release.json
	packed []byte // the release also lists <asset>.zst of these bytes (nil: no packed asset)
	plain  bool   // the plain asset answers 404 when false and packed is set
	hits   map[string]int
}

func newTakeRelease() *takeRelease {
	bin := []byte("zcp 9.500.0 binary")
	return &takeRelease{binary: bin, served: bin}
}

// serve answers the release's binary and its release.json the way GitHub's download route does.
func (r *takeRelease) serve(t *testing.T) *Checker {
	t.Helper()
	asset := assetName(runtime.GOOS, runtime.GOARCH)
	s := sha256.Sum256(r.binary)
	assets := []release.Asset{{Name: asset, OS: runtime.GOOS, Arch: runtime.GOARCH, Size: int64(len(r.binary)), SHA256: hex.EncodeToString(s[:])}}
	if r.packed != nil {
		ps := sha256.Sum256(r.packed)
		assets = append(assets, release.Asset{Name: asset + ".zst", OS: runtime.GOOS, Arch: runtime.GOARCH, Size: int64(len(r.packed)),
			SHA256: hex.EncodeToString(ps[:]), Encoding: release.EncodingZstd, Of: asset})
	}
	meta, err := json.Marshal(release.Release{Schema: 1, Repository: Repository, Component: "zcp", Version: "9.500.0", Channel: "stable", Assets: assets})
	if err != nil {
		t.Fatal(err)
	}
	r.hits = map[string]int{}
	mux := http.NewServeMux()
	mux.HandleFunc("/download/"+takeTag+"/"+asset, func(w http.ResponseWriter, req *http.Request) {
		r.hits["plain"]++
		if r.packed != nil && !r.plain {
			http.NotFound(w, req)
			return
		}
		_, _ = w.Write(r.served)
	})
	mux.HandleFunc("/download/"+takeTag+"/"+asset+".zst", func(w http.ResponseWriter, _ *http.Request) {
		r.hits["packed"]++
		_, _ = w.Write(r.packed)
	})
	mux.HandleFunc("/download/"+takeTag+"/"+release.File, func(w http.ResponseWriter, req *http.Request) {
		if r.noMeta {
			http.NotFound(w, req)
			return
		}
		_, _ = w.Write(meta)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &Checker{CurrentVersion: "v9.400.0", ReleasesURL: srv.URL, HTTPClient: srv.Client()}
}

func target(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "zcp")
	if err := testexec.WriteFile(p, []byte("old zcp"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func installedAt(v string) func(string) (string, error) {
	return func(string) (string, error) { return v, nil }
}

func onlyTarget(t *testing.T, p string) {
	t.Helper()
	entries, _ := os.ReadDir(filepath.Dir(p))
	for _, e := range entries {
		if e.Name() != "zcp" && e.Name() != ".zcp-update.lock" {
			t.Errorf("left %s beside the target", e.Name())
		}
	}
}

var available = &Info{Available: true, CurrentVersion: "v9.400.0", LatestVersion: takeTag}

// witness: internal/update/take.go | 	if err := os.Rename(tmp, binaryPath); err != nil { → 	if err := error(nil); err != nil {
func TestTake_TakeChecked_RenamedOverTarget(t *testing.T) {
	t.Parallel()
	r := newTakeRelease()
	p := target(t)
	if err := r.serve(t).take(t.Context(), available, p, installedAt("v9.400.0")); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p); string(got) != string(r.binary) {
		t.Fatalf("target holds %q, want the release", got)
	}
	onlyTarget(t, p)
}

func packedOf(t *testing.T, b []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	return enc.EncodeAll(b, nil)
}

// A release listing the binary's zstd form is taken from it, decoded and checked: the plain asset is
// never fetched.
// witness: internal/update/take.go | 	if packed != nil { → 	if packed == nil {
func TestTake_TakePacked_DecodedOverTarget(t *testing.T) {
	t.Parallel()
	r := newTakeRelease()
	r.packed = packedOf(t, r.binary)
	p := target(t)
	if err := r.serve(t).take(t.Context(), available, p, installedAt("v9.400.0")); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p); string(got) != string(r.binary) || r.hits["plain"] != 0 || r.hits["packed"] != 1 {
		t.Fatalf("target holds %q, hits %v", got, r.hits)
	}
	onlyTarget(t, p)
}

// A packed asset decoding to other bytes than release.json names for the binary is dropped and the
// plain asset taken.
// witness: internal/update/take.go | 	case n != want.Size || hex.EncodeToString(hash.Sum(nil)) != want.SHA256: → 	case n != want.Size:
func TestTake_TakePackedFallback_OtherBytesToPlain(t *testing.T) {
	t.Parallel()
	r := newTakeRelease()
	r.packed = packedOf(t, []byte("zcp 9.500.0 bunary"))
	r.plain = true
	p := target(t)
	if err := r.serve(t).take(t.Context(), available, p, installedAt("v9.400.0")); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p); string(got) != string(r.binary) || r.hits["plain"] != 1 {
		t.Fatalf("target holds %q, hits %v", got, r.hits)
	}
	onlyTarget(t, p)
}

// witness: internal/update/take.go | 	case want != nil && (n != want.Size || hex.EncodeToString(hash.Sum(nil)) != want.SHA256): → 	case want != nil && (n != want.Size || hex.EncodeToString(hash.Sum(nil)) == ""):
func TestTake_TakeSHA_OtherBytesRefused(t *testing.T) {
	t.Parallel()
	r := newTakeRelease()
	r.served = []byte("zcp 9.500.0 binarX")
	p := target(t)
	if err := r.serve(t).take(t.Context(), available, p, installedAt("v9.400.0")); err == nil {
		t.Fatal("bytes that are not release.json's were taken")
	}
	if got, _ := os.ReadFile(p); string(got) != "old zcp" {
		t.Fatalf("target holds %q", got)
	}
	onlyTarget(t, p)
}

// witness: internal/update/take.go | 	if !isNewer(have, tag) { → 	if false {
func TestTake_TakeHigher_NewerInstalledKept(t *testing.T) {
	t.Parallel()
	r := newTakeRelease()
	p := target(t)
	if err := r.serve(t).take(t.Context(), available, p, installedAt("v9.600.0")); err == nil {
		t.Fatal("an update older than the installed zcp was renamed over it")
	}
	if got, _ := os.ReadFile(p); string(got) != "old zcp" {
		t.Fatalf("target holds %q, want the newer installed one kept", got)
	}
	onlyTarget(t, p)
}

// witness: internal/update/take.go | 	if errors.Is(err, ErrNoAsset) { → 	if errors.Is(err, nil) {
func TestTake_TakeNometa_TakenUnchecked(t *testing.T) {
	t.Parallel()
	r := newTakeRelease()
	r.noMeta = true
	p := target(t)
	if err := r.serve(t).take(t.Context(), available, p, installedAt("v9.400.0")); err != nil {
		t.Fatalf("a release from before release.json: %v", err)
	}
	if got, _ := os.ReadFile(p); string(got) != string(r.binary) {
		t.Fatalf("target holds %q", got)
	}
}

// witness: internal/update/take.go | 	if r.Repository != Repository || r.Channel != "stable" || strings.TrimPrefix(r.Version, "v") != strings.TrimPrefix(tag, "v") { → 	if r.Repository != Repository || strings.TrimPrefix(r.Version, "v") != strings.TrimPrefix(tag, "v") {
func TestTake_TakeStable_OtherChannelRefused(t *testing.T) {
	t.Parallel()
	asset := assetName(runtime.GOOS, runtime.GOARCH)
	s := sha256.Sum256([]byte("x"))
	meta, err := json.Marshal(release.Release{Repository: Repository, Component: "zcp", Version: "9.500.0", Channel: "dev",
		Assets: []release.Asset{{Name: asset, Size: 1, SHA256: hex.EncodeToString(s[:])}}})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/download/"+takeTag+"/"+release.File, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(meta) })
	mux.HandleFunc("/download/"+takeTag+"/"+asset, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("x")) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := &Checker{CurrentVersion: "v9.400.0", ReleasesURL: srv.URL, HTTPClient: srv.Client()}
	p := target(t)
	if err := c.take(t.Context(), available, p, installedAt("v9.400.0")); !errors.Is(err, release.ErrBad) {
		t.Fatalf("got %v, want a dev-channel release refused as bad-release", err)
	}
	if got, _ := os.ReadFile(p); string(got) != "old zcp" {
		t.Fatalf("target holds %q", got)
	}
}

// witness: internal/update/take.go | 	if !info.Available { → 	if info.Available {
func TestTake_IpApply_ReadOnlyDirKeepsTheBinary(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can write to any directory")
	}
	t.Parallel()
	r := newTakeRelease()
	p := target(t)
	dir := filepath.Dir(p)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if err := r.serve(t).take(t.Context(), available, p, installedAt("v9.400.0")); err == nil {
		t.Fatal("take into a read-only directory succeeded")
	}
	if got, err := os.ReadFile(p); err != nil || string(got) != "old zcp" {
		t.Errorf("binary = %q, %v; want it untouched", got, err)
	}
}
